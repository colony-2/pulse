package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"
	provider "github.com/colony-2/pulse-provider-api"
	sdk "github.com/colony-2/pulse-provider-api/plugin"
	"github.com/colony-2/pulse/internal/c2j"
	"github.com/colony-2/pulse/internal/config"
	"github.com/colony-2/pulse/internal/providers"
	"github.com/colony-2/pulse/internal/scheduler"
	"gopkg.in/yaml.v3"
)

const (
	preinstalledReportEnv = "PULSE_PREINSTALLED_PACKAGES"
	adviceFixtureLimitEnv = "PULSE_TEST_ADVICE_FIXTURE_LIMIT"
	leasedAdviceBase      = "ubuntu-26.04-amd64"
)

type adviceFixture struct {
	Status    provider.Status   `json:"status"`
	Report    *string           `json:"report"`
	Output    string            `json:"output"`
	WorkerEnv map[string]string `json:"-"`
}

type adviceObservation struct {
	Base      string
	HasLease  bool
	Packages  *packages.Block
	Report    *string
	Inherited bool
}

func (fixture adviceFixture) GetCapabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Bases: []provider.BaseCapabilities{{Name: leasedAdviceBase}}, BasesComplete: true}, nil
}

func (adviceFixture) List(context.Context, provider.ListRequest) (provider.ListResponse, error) {
	return provider.ListResponse{Items: []provider.Instance{}}, nil
}

func (fixture adviceFixture) Submit(ctx context.Context, launches []provider.Launch, _ provider.SubmitOptions) ([]provider.Submission, provider.LogSubscription, error) {
	if len(launches) != 1 {
		return nil, nil, fmt.Errorf("expected one launch, got %d", len(launches))
	}
	launch := launches[0]
	observation := adviceObservation{Base: launch.Base, HasLease: launch.Lease != "", Packages: launch.Packages}
	_, observation.Inherited = fixture.WorkerEnv[preinstalledReportEnv]
	result := provider.Submission{LaunchID: launch.LaunchID, Status: fixture.Status}
	if result.Status == provider.Accepted {
		executable, err := os.Executable()
		if err != nil {
			return nil, nil, err
		}
		worker := exec.CommandContext(ctx, executable, "-test.run=^TestPackageAdviceWorkerFixture$")
		worker.Env = []string{"PULSE_ADVICE_WORKER_FIXTURE=1"}
		for key, value := range fixture.WorkerEnv {
			worker.Env = append(worker.Env, key+"="+value)
		}
		if fixture.Report != nil {
			worker.Env = append(worker.Env, preinstalledReportEnv+"="+*fixture.Report)
		}
		out, err := worker.Output()
		if err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(out, &observation.Report); err != nil {
			return nil, nil, err
		}
	} else {
		result.Reason = "fixture outcome"
	}
	file, err := os.OpenFile(fixture.Output, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, err
	}
	if err := errors.Join(json.NewEncoder(file).Encode(observation), file.Close()); err != nil {
		return nil, nil, err
	}
	return []provider.Submission{result}, nil, nil
}

func TestPackageAdviceWorkerFixture(t *testing.T) {
	if os.Getenv("PULSE_ADVICE_WORKER_FIXTURE") != "1" {
		return
	}
	var report *string
	if value, ok := os.LookupEnv(preinstalledReportEnv); ok {
		report = &value
	}
	if json.NewEncoder(os.Stdout).Encode(report) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestPackageAdvicePluginFixture(t *testing.T) {
	if os.Getenv("PULSE_PLUGIN_COOKIE") == "" {
		return
	}
	maxMessage, _ := strconv.Atoi(os.Getenv(adviceFixtureLimitEnv))
	err := sdk.Serve(func(_ context.Context, init sdk.Init) (provider.Provider, sdk.Cleanup, error) {
		var fixture adviceFixture
		if err := yaml.Unmarshal(init.ConfigYAML, &fixture); err != nil {
			return nil, nil, err
		}
		fixture.WorkerEnv = init.ExecutorEnv
		return fixture, nil, nil
	}, sdk.ServeOptions{Implementation: "package-advice-fixture", Version: "1.0.0", MaxMessageBytes: maxMessage})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestPackageAdviceFromAcquiredLeaseThroughSDK(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process SDK safeguards require Linux at this pin")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const refs = `["uv:ruff","nix:nixpkgs#jq","uv:ruff"]`
	omittedPython := `{"refs":` + refs + `}`
	emptyPython := `{"refs":` + refs + `,"python":{}}`
	ordered := &packages.Block{Refs: []string{"uv:ruff", "nix:nixpkgs#jq", "uv:ruff"}}
	empty := &packages.Block{Refs: ordered.Refs, Python: &packages.Python{Dependencies: []string{}}}
	noneReport, exactReport := `[]`, `["nix:nixpkgs#jq","uv:ruff"]`
	oversized := `{"refs":[` + strings.Repeat(`"uv:ruff",`, 600) + `"uv:ruff"]}`
	for _, test := range []struct {
		name, advice, opts, fallbackOpts string
		status                           provider.Status
		maxMessage                       int
		wantFirst, wantFallback          *packages.Block
		report                           *string
	}{
		{name: "opted_in_exact_refs_omitted_python", advice: omittedPython, opts: "true", wantFirst: ordered, report: &exactReport},
		{name: "opted_in_empty_python_and_empty_report", advice: emptyPython, opts: "true", wantFirst: empty, report: &noneReport},
		{name: "ignoring_provider_reports_nothing", advice: emptyPython, opts: "true", wantFirst: empty},
		{name: "sdk_protocol_without_opt_in", advice: omittedPython},
		{name: "explicit_opt_out", advice: omittedPython, opts: "false"},
		{name: "missing", opts: "true"},
		{name: "malformed", advice: `{"refs":"uv:ruff"}`, opts: "true"},
		{name: "unsupported_ref", advice: `{"refs":["pnpm:prettier"]}`, opts: "true"},
		{name: "too_large_for_sdk_envelope", advice: oversized, opts: "true", maxMessage: 4096},
		{name: "uncertain_does_not_fall_back", advice: omittedPython, opts: "true", status: provider.Unknown, wantFirst: ordered},
		{name: "opted_in_fallback", advice: omittedPython, status: provider.NoCapacity, fallbackOpts: "true", wantFallback: ordered},
		{name: "opted_out_fallback", advice: emptyPython, opts: "true", status: provider.NoCapacity, wantFirst: empty},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := celltest.Context(t.Context())
			uri, client, lister := acquiredAdviceSnapshot(t, ctx, test.advice)
			firstPath, fallbackPath := filepath.Join(t.TempDir(), "first.json"), filepath.Join(t.TempDir(), "fallback.json")
			status := test.status
			if status == "" {
				status = provider.Accepted
			}
			cfg, err := config.Parse([]byte(fmt.Sprintf(`defaults:
  base: ubuntu-26*
call_timeout: 10s
batch_timeout: 20s
providers:
%s%stargets:
  - instance_id: test-db
    jobdb: %s
    launch_services: [{name: first, priority: 1}, {name: fallback, priority: 2}]
`, adviceProviderYAML(t, executable, "first", test.opts, test.maxMessage, adviceFixture{
				Status: status, Report: test.report, Output: firstPath,
			}), adviceProviderYAML(t, executable, "fallback", test.fallbackOpts, 0, adviceFixture{
				Status: provider.Accepted, Output: fallbackPath,
			}), uri)))
			if err != nil {
				t.Fatal(err)
			}
			backends, closeProviders, err := providers.Build(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeProviders)
			var logs bytes.Buffer
			ctl := Controller{Config: cfg, Lister: lister, Claimer: client, Providers: backends,
				Scheduler: scheduler.New(time.Minute, cfg.Call), Log: slog.New(slog.NewTextHandler(&logs, nil))}
			if err := ctl.Once(ctx); err != nil {
				t.Fatal(err)
			}
			checkAdviceObservation(t, firstPath, test.wantFirst, test.report)
			winner := "first"
			if status == provider.NoCapacity {
				checkAdviceObservation(t, fallbackPath, test.wantFallback, nil)
				status, winner = provider.Accepted, "fallback"
			} else if _, err := os.Stat(fallbackPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fallback dispatch after %s (stat: %v)", status, err)
			}
			if !strings.Contains(logs.String(), fmt.Sprintf("service=%s status=%s", winner, status)) {
				t.Fatalf("wrong final disposition: %s", logs.String())
			}
		})
	}
}

func adviceProviderYAML(t *testing.T, executable, name, optIn string, maxMessage int, fixture adviceFixture) string {
	t.Helper()
	data, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	optInLine := ""
	if optIn != "" {
		optInLine = fmt.Sprintf("    accept_package_advice: %s\n", optIn)
	}
	passEnv := ""
	if maxMessage > 0 {
		t.Setenv(adviceFixtureLimitEnv, strconv.Itoa(maxMessage))
		passEnv = fmt.Sprintf("      pass_env: [%s]\n", adviceFixtureLimitEnv)
	}
	return fmt.Sprintf(`  %s:
    type: plugin
%s    plugin:
      protocol: %d
      command: %q
      args: [-test.run=^TestPackageAdvicePluginFixture$]
%s      start_timeout: 15s
      config: %s
`, name, optInLine, sdk.Protocol, executable, passEnv, data)
}

func acquiredAdviceSnapshot(t *testing.T, ctx context.Context, advice string) (string, *c2j.Embedded, Lister) {
	t.Helper()
	backend := toy.New(toy.WithProjects(celltest.UnrestrictedProjects{}))
	job, err := celltest.Submit(backend, ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
		Cell: "test", CellRepo: "example.test/test", TenantId: "tenant", JobType: "recipe",
		Metadata: json.RawMessage(`{"c2j":{"package_advice":{"refs":["uv:never-from-listing"]}}}`), Data: jobdb.NewTaskDataOrPanic(nil),
	}})
	if err != nil {
		t.Fatal(err)
	}
	wantBase := leasedAdviceBase
	current, err := execution.Initial(nil, true, execution.Requirements{Base: &wantBase})
	if err != nil {
		t.Fatal(err)
	}
	var payload json.RawMessage
	if advice != "" {
		payload = json.RawMessage(`{"c2j":{"package_advice":` + advice + `}}`)
	}
	payload, err = execution.PayloadWithDemand(payload, current.Demand)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(celltest.Handler(remote.NewServer(backend)))
	t.Cleanup(server.Close)
	uri := server.URL + "/tenant"
	client, err := c2j.NewEmbedded([]c2j.Connection{{URI: uri}})
	if err != nil {
		t.Fatal(err)
	}
	lister := listFunc(func(ctx context.Context, uri, token string, routes []c2j.Route) (c2j.Page, error) {
		page, err := client.List(ctx, uri, token, routes)
		if err != nil {
			return page, err
		}
		lease, err := backend.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: job.JobKey, WorkerID: "simulate-c2j", Routes: []jobdb.Route{{JobType: "recipe"}}})
		if err != nil {
			return page, err
		}
		if lease == nil {
			return page, errors.New("fixture could not acquire the pre-Pulse lease")
		}
		revision := lease.ClientPayloadRevision()
		return page, lease.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: lease.Route(), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{Mode: "reset", ExpectedRevision: &revision, Value: payload}})
	})
	return uri, client, lister
}

func checkAdviceObservation(t *testing.T, path string, want *packages.Block, report *string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got adviceObservation
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("expected exactly one dispatch: %v", err)
	}
	if got.Base != leasedAdviceBase || !got.HasLease || !reflect.DeepEqual(got.Packages, want) {
		t.Fatalf("wrong leased launch: base=%q exported_lease=%t advice=%s; want advice=%s", got.Base, got.HasLease, adviceJSON(got.Packages), adviceJSON(want))
	}
	if got.Inherited || !reflect.DeepEqual(got.Report, report) {
		t.Fatalf("worker report=%s inherited=%t; want provider-owned %s", adviceJSON(got.Report), got.Inherited, adviceJSON(report))
	}
}

func adviceJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestPackageAdviceUnsupportedTransportsStayOff(t *testing.T) {
	backends := map[string]provider.Provider{"native": &accept{}}
	ctl := Controller{Config: &config.Config{Providers: map[string]config.Provider{"native": {AcceptPackageAdvice: true}}}, Providers: backends}
	target := config.Target{Services: []config.Service{{Name: "native", Priority: 1}}, DynamicProviderPriority: 2}
	_, services := ctl.LaunchServices(target, map[string]provider.Provider{"native": backends["native"], "dynamic": &accept{}})
	if len(services) != 2 || services[0].AcceptPackageAdvice || services[1].AcceptPackageAdvice {
		t.Fatal("native and dynamically registered providers should be present with advice off")
	}
}
