package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/joblist"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	jobremote "github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	provider "github.com/colony-2/pulse-provider-api"
	"github.com/colony-2/pulse/pkg/compute"
	"gopkg.in/yaml.v3"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestCLIThroughListingAndProviderProtocols(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "pulse")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	pluginBinary := filepath.Join(dir, "provider")
	buildPlugin := exec.Command("go", "build", "-o", pluginBinary, ".")
	buildPlugin.Dir = "../../examples/provider-plugin"
	if b, e := buildPlugin.CombinedOutput(); e != nil {
		t.Fatalf("plugin build: %s %v", b, e)
	}
	fixture, err := os.ReadFile("../../internal/c2j/testdata/list-v0.0.52.json")
	if err != nil {
		t.Fatal(err)
	}
	var page joblist.Page
	if err = json.Unmarshal(fixture, &page); err != nil {
		t.Fatal(err)
	}
	job := page.Jobs[0]
	base := "ubuntu-26*arm64"
	initial, err := execution.Initial(&job.Execution.Demand.Effective, true, execution.Requirements{Base: &base})
	if err != nil {
		t.Fatal(err)
	}
	metadata, _ := json.Marshal(map[string]any{"execution": initial, "repo": "https://github.com/acme/first.git"})
	metadata2, _ := json.Marshal(map[string]any{"execution": initial, "repo": "https://github.com/acme/second.git"})
	for _, source := range []string{"file", "environment", "plugin-file", "plugin-environment", "http-plugin-file", "http-plugin-environment", "http-plugin-exclude-environment"} {
		t.Run(source, func(t *testing.T) {
			isPlugin := strings.HasPrefix(source, "plugin-")
			isHTTPPlugin := strings.HasPrefix(source, "http-plugin-")
			if isPlugin && runtime.GOOS != "linux" {
				t.Skip("the shared process SDK supports Linux")
			}
			exclude := source == "http-plugin-exclude-environment"
			firstMetadata, secondMetadata := metadata, metadata2
			wantBase, wantSubmitted := base, 2
			catalog := provider.Capabilities{BasesComplete: true, Bases: []provider.BaseCapabilities{{Name: "ubuntu-26.04-arm64"}}}
			if exclude {
				withBase := func(base string) []byte {
					demand, err := execution.Initial(&job.Execution.Demand.Effective, true, execution.Requirements{Base: &base})
					if err != nil {
						t.Fatal(err)
					}
					data, err := json.Marshal(map[string]any{"execution": demand})
					if err != nil {
						t.Fatal(err)
					}
					return data
				}
				firstMetadata, secondMetadata = withBase("ubuntu*"), withBase("macos*")
				wantBase, wantSubmitted = "ubuntu-26.04-arm64", 1
				catalog.Bases = append([]provider.BaseCapabilities{{Name: "ubuntu-26.04-amd64"}, {Name: "macos-17.0-arm64"}}, catalog.Bases...)
			}
			backend := toy.New(toy.WithProjects(celltest.UnrestrictedProjects{}))
			_, err := celltest.Submit(backend, celltest.Context(t.Context()), jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{Cell: "first", CellRepo: "github.com/acme/first", TenantId: job.TenantID, JobID: job.JobID, JobType: "recipe", Metadata: firstMetadata, Data: jobdb.NewTaskDataOrPanic(1)}})
			if err != nil {
				t.Fatal(err)
			}
			second, err := celltest.Submit(backend, celltest.Context(t.Context()), jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{Cell: "second", CellRepo: "github.com/acme/second", TenantId: job.TenantID, JobID: "second-job", JobType: "recipe", Metadata: secondMetadata, Data: jobdb.NewTaskDataOrPanic(1)}})
			if err != nil {
				t.Fatal(err)
			}
			db := httptest.NewServer(celltest.Handler(jobremote.NewServer(leasedListRuntime{Runtime: backend, list: func(ctx context.Context, req jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
				if req.MetadataFilter != nil || len(req.TenantIds) != 1 || req.TenantIds[0] != job.TenantID {
					t.Errorf("incorrect tenant query: %+v", req)
				}
				return backend.ListJobs(ctx, req)
			}})))
			defer db.Close()
			var mu sync.Mutex
			submitted := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("missing auth")
				}
				w.Header().Set("Content-Type", "application/json")
				if isPlugin && r.URL.Path == "/health" {
					json.NewEncoder(w).Encode(map[string]bool{"ready": true})
					return
				}
				if (isPlugin && r.URL.Path == "/capabilities") || (isHTTPPlugin && r.URL.Path == "/v1/capabilities") {
					json.NewEncoder(w).Encode(catalog)
					return
				}
				checkLease := func(lease, jobID string) {
					capability, err := jobremote.DecodeLeaseCapability([]byte(lease))
					if err != nil {
						t.Error("missing lease capability")
						return
					}
					runtime, err := jobremote.New(db.URL, db.Client())
					if err != nil {
						t.Error(err)
						return
					}
					imported, err := runtime.ImportLease(context.Background(), capability)
					if err != nil || imported.Job().JobKey.JobId != jobID {
						t.Error("invalid handed-off lease", err)
					}
				}
				if r.URL.Path != "/v1/submit" && !(isPlugin && r.URL.Path == "/submit") {
					t.Error(r.URL.Path)
					w.WriteHeader(404)
					return
				}
				results := []map[string]any{}
				if isPlugin || isHTTPPlugin {
					var in struct {
						Items []provider.Launch `json:"items"`
					}
					var target any = &in
					if isPlugin {
						target = &in.Items
					}
					if err := json.NewDecoder(r.Body).Decode(target); err != nil {
						t.Error(err)
						return
					}
					for _, item := range in.Items {
						checkLease(string(item.Lease), item.Job.JobID)
						if item.Base != wantBase || item.CPUMillis != 1000 || item.TimeoutSeconds != 0 || item.Job.JobDB != db.URL+"/acme" || item.Job.TenantID != "acme" || item.Job.InstanceID == "" {
							t.Error("incorrect structured assignment", item)
						}
						results = append(results, map[string]any{"launch_id": item.LaunchID, "status": "accepted"})
					}
				} else {
					var in struct {
						Items []compute.Launch `json:"items"`
					}
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						t.Error(err)
						return
					}
					for _, item := range in.Items {
						checkLease(string(item.Process.Stdin), item.Metadata["pulse_job_id"])
						args := strings.Join(item.Process.Args, " ")
						if !strings.Contains(args, "run with-lease") || !strings.Contains(args, "--lease-file -") || strings.Contains(args, "--worker-id") || strings.Contains(args, "--on-not-ready") {
							t.Error("incorrect lease command", args)
						}
						if item.TimeoutSeconds != 0 || item.CPUMillis != 1000 || item.Image != "ghcr.io/colony-2/base2:latest" || item.Metadata["pulse_job_id"] == "" || item.Process.Env["C2J_EXECUTION_CPU"] != "1000m" || item.Process.Env["C2J_EXECUTION_BASE"] != "ubuntu-26.04-arm64" || item.Process.Env["PULSE_JOB_ID"] == "" || item.Process.Env["PULSE_CONFIG"] != "" {
							t.Error(item)
						}
						results = append(results, map[string]any{"launch_id": item.LaunchID, "status": "accepted"})
					}
				}
				mu.Lock()
				submitted += len(results)
				mu.Unlock()
				if isPlugin {
					json.NewEncoder(w).Encode(results)
				} else {
					json.NewEncoder(w).Encode(map[string]any{"results": results})
				}
			}))
			defer server.Close()
			cfg := map[string]any{
				"providers": map[string]any{"remote": map[string]any{"type": "remote", "endpoint": server.URL, "allow_http": true, "token_env": "PULSE_TEST_PROVIDER_TOKEN"}},
				"targets":   []any{map[string]any{"launch_services": []any{map[string]any{"name": "remote", "priority": 1}}}},
			}
			if isPlugin {
				cfg["defaults"] = map[string]any{"base": "ubuntu-26.04-arm64"}
				cfg["providers"] = map[string]any{"remote": map[string]any{"type": "plugin", "plugin": map[string]any{"command": pluginBinary, "pass_env": []string{"PULSE_TEST_PROVIDER_TOKEN"}, "config": map[string]any{"endpoint": server.URL, "token_env": "PULSE_TEST_PROVIDER_TOKEN"}}}}
			}
			if isHTTPPlugin {
				cfg["providers"] = map[string]any{"remote": map[string]any{"type": "plugin", "plugin": map[string]any{"endpoint": server.URL, "allow_http": true, "token_env": "PULSE_TEST_PROVIDER_TOKEN"}}}
			}
			data, _ := yaml.Marshal(cfg)
			cmd := exec.Command(binary, "run", "--once")
			if exclude {
				cmd.Args = append(cmd.Args, "--exclude", "ubuntu*amd64", "--exclude", "macos*17*arm64")
			}
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + t.TempDir(), "PULSE_TEST_PROVIDER_TOKEN=test-token", "C2J_JOBDB=" + db.URL + "/acme"}
			if strings.HasSuffix(source, "file") {
				path := filepath.Join(dir, "pulse.yaml")
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				cmd.Args = append(cmd.Args, "--config", path)
			} else {
				cmd.Env = append(cmd.Env, "PULSE_CONFIG="+string(data))
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("CLI: %s %v", out, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if submitted != wantSubmitted {
				t.Fatalf("submitted %d, want %d", submitted, wantSubmitted)
			}
			if exclude {
				info, err := backend.GetJob(celltest.Context(t.Context()), second.JobKey)
				if err != nil || info.Status != jobdb.JobStatusReady {
					t.Fatalf("excluded job was not left ready: %v, %v", info.Status, err)
				}
			}
		})
	}
}

func TestCLIRejectsInvalidBaseExclusions(t *testing.T) {
	t.Setenv("PULSE_CONFIG", "{}")
	for _, pattern := range []string{"", "ubuntu *", "oci:linux/amd64:alpine"} {
		cmd := newRootCmd()
		cmd.SetArgs([]string{"--jobdb=https://example.com/tenant", "--exclude", pattern, "check"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "invalid --exclude pattern") {
			t.Errorf("accepted invalid exclusion %q: %v", pattern, err)
		}
	}
}

type leasedListRuntime struct {
	*toy.Runtime
	list func(context.Context, jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error)
}

func (r leasedListRuntime) ListJobs(ctx context.Context, req jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
	return r.list(ctx, req)
}

type listOnlyRuntime struct {
	*toy.Runtime
	list func(context.Context, jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error)
}

func (r listOnlyRuntime) ListJobs(ctx context.Context, req jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
	return r.list(ctx, req)
}

func TestCLIHTTPAndShutdown(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "pulse")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	db := httptest.NewServer(jobremote.NewServer(listOnlyRuntime{Runtime: toy.New(), list: func(context.Context, jobdb.ListJobsRequest) (jobdb.ListJobsResponse, error) {
		return jobdb.ListJobsResponse{Jobs: []jobdb.JobSummary{}}, nil
	}}))
	defer db.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/launches" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(compute.ListResponse{Items: []compute.Instance{{ID: "queued-one", LaunchID: "launch-one", State: "queued", Metadata: map[string]string{"pulse_launch_id": "launch-one", "pulse_jobdb_instance_id": "test", "pulse_tenant_id": "acme", "pulse_job_id": "job-one"}, Refs: []string{}}}})
	}))
	defer provider.Close()
	cfg := map[string]any{
		"http":      map[string]any{"listen": "127.0.0.1:0"},
		"defaults":  map[string]any{"base": "ubuntu-26.04-amd64", "cpu": "1", "memory": "1Gi", "scratch": "1Gi"},
		"providers": map[string]any{"pool": map[string]any{"type": "remote", "endpoint": provider.URL, "allow_http": true, "token_env": "PULSE_TEST_PROVIDER_TOKEN"}},
		"targets":   []any{map[string]any{"instance_id": "test", "jobdb": db.URL + "/acme", "launch_services": []any{map[string]any{"name": "pool", "priority": 1}}}},
	}
	data, _ := yaml.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + t.TempDir(), "PULSE_TEST_PROVIDER_TOKEN=test-token", "PULSE_CONFIG=" + string(data)}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	address := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			var record struct {
				Address string `json:"address"`
			}
			if json.Unmarshal(scanner.Bytes(), &record) == nil && record.Address != "" {
				select {
				case address <- record.Address:
				default:
				}
			}
		}
	}()
	var base string
	select {
	case addr := <-address:
		base = "http://" + addr
	case err := <-done:
		t.Fatalf("controller exited before listening: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, endpoint := range []string{"/status", "/config", "/instances", "/providers/pool/instances", "/scheduler/cooldowns", "/scheduler/round-robin"} {
		res, err := client.Get(base + endpoint) // Public: no Authorization header.
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		err = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %d %v", endpoint, res.StatusCode, err)
		}
		if endpoint == "/instances" && (body["complete"] != true || len(body["items"].([]any)) != 1) {
			t.Fatal(body)
		}
		if endpoint == "/config" && body["http"].(map[string]any)["listen"] != "127.0.0.1:0" {
			t.Fatal("empty config")
		}
	}
	if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("controller did not shut down")
	}
	if res, err := client.Get(base + "/status"); err == nil {
		res.Body.Close()
		t.Fatal("HTTP listener remained open after shutdown")
	}
}

func TestCLIConfigurationSources(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "pulse")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	data, err := os.ReadFile("../../examples/container.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "pulse.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		args, env []string
		wantError string
	}{
		{name: "default file", args: []string{"check"}},
		{name: "explicit file overrides invalid env", args: []string{"--config", "pulse.yaml", "check"}, env: []string{"PULSE_CONFIG=[invalid"}},
		{name: "missing explicit file does not fall back", args: []string{"--config", "missing.yaml", "check"}, env: []string{"PULSE_CONFIG=" + string(data)}, wantError: "missing.yaml"},
		{name: "invalid env does not fall back", args: []string{"check"}, env: []string{"PULSE_CONFIG=[invalid"}, wantError: "PULSE_CONFIG"},
		{name: "empty env does not fall back", args: []string{"check"}, env: []string{"PULSE_CONFIG="}, wantError: "PULSE_CONFIG"},
		{name: "empty explicit path", args: []string{"--config=", "check"}, env: []string{"PULSE_CONFIG=" + string(data)}, wantError: "nonempty file path"},
		{name: "version ignores config", args: []string{"version"}, env: []string{"PULSE_CONFIG=[invalid"}},
		{name: "VZ runner handles private invocation", args: []string{"__pulse-vm"}, wantError: "VZ runner: missing runner operation"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(binary, tt.args...)
			cmd.Dir = dir
			cmd.Env = append([]string{"PATH=" + t.TempDir(), "PULSE_PROVIDER_TOKEN=test-token"}, tt.env...)
			out, err := cmd.CombinedOutput()
			if tt.wantError != "" {
				if err == nil || !strings.Contains(string(out), tt.wantError) {
					t.Fatalf("expected %q failure, got %s %v", tt.wantError, out, err)
				}
			} else if err != nil {
				t.Fatalf("CLI: %s %v", out, err)
			}
		})
	}
}

func TestCobraCommands(t *testing.T) {
	t.Setenv("PULSE_CONFIG", "[invalid")
	for _, tt := range []struct {
		args []string
		want string
		fail bool
	}{
		{[]string{"version"}, "pulse version dev\n", false},
		{[]string{"--help"}, "Available Commands:", false},
		{[]string{"run", "--help"}, "--once", false},
		{[]string{"vz", "setup", "--help"}, "pulse vz setup", false},
		{[]string{"vz", "upgrade", "--help"}, "--c2j-version", false},
		{[]string{"vz", "upgrade", "--config", filepath.Join(t.TempDir(), "missing-provider.json")}, "read configuration:", true},
		{[]string{"check", "extra"}, "unknown command", true},
		{[]string{"version", "extra"}, "unknown command", true},
		{[]string{"--jobdb=", "run", "--once"}, "nonempty tenant URI", true},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			cmd := newRootCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.fail {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), tt.want) {
				t.Fatal(out.String(), err)
			}
		})
	}
}

func TestCLIDefaultProviderFlags(t *testing.T) {
	t.Setenv("PULSE_CONFIG", "providers: {}")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"check", "--docker=false", "--vz=false"}, "no default providers enabled"},
		{[]string{"--docker=false", "--docker-config={}", "run", "--once"}, "--docker-config cannot be used with --docker=false"},
		{[]string{"--vz=false", "--vz-config={}", "check"}, "--vz-config cannot be used with --vz=false"},
		{[]string{"check", "--docker-config="}, "--docker-config requires one YAML mapping"},
		{[]string{"--docker", "--docker-config={capacity: {max_containers: -1}}", "--vz=false"}, "max_containers must be nonnegative"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			cmd := newRootCmd()
			cmd.SetArgs(append([]string{"--jobdb=https://example.com/tenant"}, tt.args...))
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
		})
	}
}
