package c2j

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/joblist"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
)

// Connection describes one explicitly configured remote tenant.
type Connection struct {
	URI      string
	TokenEnv string
}

// Embedded uses c2j discovery and JobDB's public remote lease API. Once constructed it is
// immutable and safe for concurrent calls. Call contexts bound HTTP work.
type Embedded struct {
	tenants  map[string]string
	runtimes map[string]*remote.Runtime
}

func NewEmbedded(connections []Connection) (*Embedded, error) {
	e := &Embedded{tenants: make(map[string]string), runtimes: make(map[string]*remote.Runtime)}
	tokens := map[string]string{}
	for _, c := range connections {
		if _, exists := e.tenants[c.URI]; exists {
			if tokens[c.URI] != c.TokenEnv {
				return nil, fmt.Errorf("conflicting authentication settings for JobDB target")
			}
			continue
		}
		if c.TokenEnv != "" && os.Getenv(c.TokenEnv) == "" {
			return nil, fmt.Errorf("missing JobDB token environment %s", c.TokenEnv)
		}
		httpClient := &http.Client{
			Transport:     tokenTransport{base: http.DefaultTransport, env: c.TokenEnv},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		_, err := joblist.New(joblist.Config{JobDBURI: c.URI, HTTPClient: httpClient})
		if err != nil {
			return nil, err
		}
		tokens[c.URI] = c.TokenEnv
		u, _ := url.Parse(c.URI) // Already validated by joblist.New.
		e.tenants[c.URI] = strings.Trim(u.Path, "/")
		runtime, err := remote.New((&url.URL{Scheme: u.Scheme, Host: u.Host}).String(), httpClient)
		if err != nil {
			return nil, err
		}
		e.runtimes[c.URI] = runtime
	}
	return e, nil
}

// Claim acquires a currently supported route before any compute is submitted. It
// starts no heartbeat: the receiver takes over before this capability expires.
func (e *Embedded) Claim(ctx context.Context, uri string, job Job, worker string, duration time.Duration, routes []Route) (*Claimed, error) {
	runtime, ok := e.runtimes[uri]
	if !ok || len(routes) == 0 {
		return nil, fmt.Errorf("invalid lease target")
	}
	lease, err := runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{
		JobKey: jobdb.JobKey{TenantId: job.Tenant, JobId: job.ID}, WorkerID: worker,
		Routes: availableRoutes(routes), LeaseDuration: duration,
	})
	if err != nil {
		return nil, errors.New("JobDB lease acquisition failed; any acquired lease will expire")
	}
	if lease == nil {
		return nil, nil
	}
	claimed := &Claimed{Lease: lease, Job: job}
	route := lease.Route()
	claimed.Job.Next = &Route{JobType: route.JobType, TaskType: route.TaskType}
	// The listing contains the immutable submission hints. Current execution
	// demand, when present, must come from the leased snapshot instead.
	metadata := job.Metadata
	if len(metadata) == 0 && job.Execution != nil && job.Execution.Initial != nil {
		metadata, _ = json.Marshal(map[string]any{"execution": job.Execution.Initial})
	}
	payload := lease.ClientPayload()
	view := execution.Inspect(metadata, payload)
	claimed.Job.Execution = &view
	claimed.Packages = packageAdvice(payload)
	capability, err := remote.ExportLease(lease)
	if err != nil {
		return claimed, errors.New("JobDB lease cannot be exported")
	}
	claimed.Encoded, err = capability.Encode()
	if err != nil {
		return claimed, errors.New("JobDB lease cannot be encoded")
	}
	return claimed, nil
}

type Claimed struct {
	Lease    jobdb.ExecutionLease
	Job      Job
	Encoded  []byte
	Packages *packages.Block
}

func packageAdvice(payload json.RawMessage) *packages.Block {
	var namespaces, c2jFields map[string]json.RawMessage
	if json.Unmarshal(payload, &namespaces) != nil || json.Unmarshal(namespaces["c2j"], &c2jFields) != nil {
		return nil
	}
	return packages.DecodeAdvice(c2jFields["package_advice"])
}

func (*Claimed) String() string     { return "claimed job (capability redacted)" }
func (c *Claimed) GoString() string { return c.String() }

// Release is only used after confirmed non-submission. Preserve coordinates for
// task routes and let JobDB persist backoff across controller instances.
func (c *Claimed) Release(ctx context.Context, backoff time.Duration) error {
	_, err := c.ReleaseWithReceipt(ctx, backoff)
	return err
}

type ReleaseReceipt struct {
	RequestedUntil time.Time
	Acknowledged   bool
}

// ReleaseWithReceipt returns the exact deadline passed to Reschedule.
func (c *Claimed) ReleaseWithReceipt(ctx context.Context, backoff time.Duration) (ReleaseReceipt, error) {
	until := time.Now().Add(backoff).UTC()
	receipt := ReleaseReceipt{RequestedUntil: until}
	route := c.Lease.Route()
	var taskWait *jobdb.TaskWait
	if route.TaskType != "" {
		taskWait = c.Lease.ExecutionState().TaskWait
	}
	// A due job-only alternate can retain the original input's task state in
	// the acquired snapshot. Job-only rescheduling must omit task coordinates.
	err := c.Lease.Reschedule(ctx, jobdb.RescheduleExecutionRequest{NextRoute: route, TaskWait: taskWait, WaitUntil: &until})
	if err != nil {
		return receipt, errors.New("JobDB lease release failed; lease will expire")
	}
	receipt.Acknowledged = true
	return receipt, nil
}

// List discovers runnable c2j jobs across the entire tenant, without a repository filter.
func (e *Embedded) List(ctx context.Context, uri, token string, routes []Route) (Page, error) {
	tenant, ok := e.tenants[uri]
	if !ok {
		return Page{}, fmt.Errorf("unconfigured JobDB target")
	}
	if len(routes) == 0 {
		return Page{}, fmt.Errorf("discovery requires supported routes")
	}
	p, err := joblist.ListExecutionJobs(ctx, e.runtimes[uri], jobdb.ListJobsRequest{
		TenantIds: []string{tenant}, AvailableRoutes: availableRoutes(routes),
		PageSize: 100, PageToken: token,
	}, nil)
	if err != nil {
		return Page{}, err
	}
	out := Page{Jobs: make([]Job, 0, len(p.Jobs)), Next: p.NextPageToken}
	for _, summary := range p.Jobs {
		j := joblist.JobFromSummary(summary)
		view := j.Execution
		job := Job{Tenant: j.TenantID, ID: j.JobID, Repository: j.RepositorySource,
			Status: string(j.Status), AvailableAt: j.AvailableAt,
			CancelRequested: j.CancelRequested, Execution: &view, Metadata: summary.Metadata}
		if j.NextRoute != nil {
			job.Next = &Route{JobType: j.NextRoute.JobType, TaskType: j.NextRoute.TaskType}
		}
		out.Jobs = append(out.Jobs, job)
	}
	return out, nil
}

func availableRoutes(routes []Route) []jobdb.Route {
	out := make([]jobdb.Route, len(routes))
	for i, route := range routes {
		out[i] = jobdb.Route{JobType: route.JobType, TaskType: route.TaskType}
	}
	return out
}

type tokenTransport struct {
	base http.RoundTripper
	env  string
}

func (t tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.env == "" {
		return t.base.RoundTrip(req)
	}
	token := os.Getenv(t.env)
	if token == "" {
		return nil, fmt.Errorf("missing JobDB token environment %s", t.env)
	}
	copy := req.Clone(req.Context())
	copy.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(copy)
}
