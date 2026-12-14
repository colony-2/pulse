package c2j

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/toy"

	provider "github.com/colony-2/pulse-provider-api"
)

func TestClaimExportSnapshotAndRelease(t *testing.T) {
	ctx := celltest.Context(context.Background())
	backend := toy.New(toy.WithProjects(celltest.UnrestrictedProjects{}))
	memory, base := "8Gi", "macos*arm64"
	demand, err := execution.Initial(nil, true, execution.Requirements{Base: &base, Resources: execution.Resources{Memory: &memory}})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := execution.PayloadWithDemand(nil, demand.Demand)
	if err != nil {
		t.Fatal(err)
	}
	job, err := celltest.Submit(backend, ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{Cell: "test", CellRepo: "example.test/test", TenantId: "tenant", JobType: "recipe", Data: jobdb.NewTaskDataOrPanic(1), ClientPayloadUpdate: &jobdb.ClientPayloadUpdate{Mode: "reset", Value: payload}}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(celltest.Handler(remote.NewServer(backend)))
	defer server.Close()
	uri := server.URL + "/tenant"
	client, err := NewEmbedded([]Connection{{URI: uri}})
	if err != nil {
		t.Fatal(err)
	}
	listed := Job{Tenant: "tenant", ID: job.JobKey.JobId, Next: &Route{JobType: "recipe"}, Execution: &View{Status: "unresolved"}}
	claimed, err := client.Claim(ctx, uri, listed, "launch-owner", time.Minute, []Route{{JobType: "recipe"}})
	if err != nil || claimed == nil {
		t.Fatal(err)
	}
	a, err := claimed.Job.Allocation(provider.Allocation{CPUMillis: 1000, MemoryBytes: 1024, ScratchBytes: 1024, Base: "ubuntu-26.04-amd64"})
	if err != nil || a.MemoryBytes != 8<<30 || a.Base != base {
		t.Fatal("did not use leased demand", a, err)
	}
	if another, err := client.Claim(ctx, uri, listed, "other-owner", time.Minute, []Route{{JobType: "recipe"}}); err != nil || another != nil {
		t.Fatal("duplicate lease", err)
	}
	capability, err := remote.DecodeLeaseCapability(claimed.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := remote.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	imported, err := runtime.ImportLease(ctx, capability)
	if err != nil {
		t.Fatal(err)
	}
	if imported.LeaseID() != claimed.Lease.LeaseID() || imported.(interface{ LeaseWorkerID() string }).LeaseWorkerID() != "launch-owner" {
		t.Fatal("handoff changed ownership")
	}
	if strings.Contains(fmt.Sprintf("%+v", claimed), string(claimed.Encoded)) {
		t.Fatal("credential leaked in diagnostics")
	}
	if err := claimed.Release(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	if another, err := client.Claim(ctx, uri, listed, "retry", time.Minute, []Route{{JobType: "recipe"}}); err != nil || another != nil {
		t.Fatal("persistent backoff ignored", err)
	}
	if _, err := runtime.ImportLease(ctx, capability); err == nil {
		t.Fatal("released capability still authorized")
	}
}

func TestDiscoveredClaimCapabilityExpires(t *testing.T) {
	ctx := celltest.Context(t.Context())
	backend := toy.New(toy.WithProjects(celltest.UnrestrictedProjects{}))
	_, err := celltest.Submit(backend, ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{Cell: "test", CellRepo: "example.test/test", TenantId: "tenant", JobType: "recipe", Data: jobdb.NewTaskDataOrPanic(nil)}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(celltest.Handler(remote.NewServer(backend)))
	defer server.Close()
	uri := server.URL + "/tenant"
	client, err := NewEmbedded([]Connection{{URI: uri}})
	if err != nil {
		t.Fatal(err)
	}
	routes := []Route{{JobType: "recipe"}}
	page, err := client.List(ctx, uri, "", routes)
	if err != nil || len(page.Jobs) != 1 || page.Jobs[0].Execution.Status != "unresolved" {
		t.Fatal("discovery", err)
	}
	claimed, err := client.Claim(ctx, uri, page.Jobs[0], "launch", time.Second, routes)
	if err != nil || claimed == nil {
		t.Fatal("claim", err)
	}
	capability, err := remote.DecodeLeaseCapability(claimed.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	expiring, ok := claimed.Lease.(interface{ LeaseExpiry() time.Time })
	if !ok {
		t.Fatal("remote lease does not expose expiry")
	}
	timer := time.NewTimer(time.Until(expiring.LeaseExpiry()) + time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	runtime, err := remote.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.ImportLease(ctx, capability); err == nil {
		t.Fatal("expired capability remained authorized")
	}
	if err := claimed.Release(ctx, time.Minute); err == nil {
		t.Fatal("expired capability could reschedule work")
	}
}

type receiptLease struct {
	jobdb.ExecutionLease
	route   jobdb.Route
	state   jobdb.ExecutionState
	request jobdb.RescheduleExecutionRequest
	err     error
}

func (l *receiptLease) Route() jobdb.Route                   { return l.route }
func (l *receiptLease) ExecutionState() jobdb.ExecutionState { return l.state }
func (l *receiptLease) Reschedule(_ context.Context, r jobdb.RescheduleExecutionRequest) error {
	l.request = r
	return l.err
}
func TestReleaseReceiptMatchesAppliedDeadline(t *testing.T) {
	for _, task := range []bool{false, true} {
		l := &receiptLease{route: jobdb.Route{JobType: "recipe"}, state: jobdb.ExecutionState{TaskWait: &jobdb.TaskWait{}}}
		if task {
			l.route.TaskType = "operation"
		}
		c := &Claimed{Lease: l}
		receipt, err := c.ReleaseWithReceipt(t.Context(), time.Minute)
		if err != nil || !receipt.Acknowledged || l.request.WaitUntil == nil || !receipt.RequestedUntil.Equal(*l.request.WaitUntil) || l.request.NextRoute != l.route {
			t.Fatal(receipt, err, l.request)
		}
		if (l.request.TaskWait != nil) != task {
			t.Fatal("wrong task coordinates", l.request)
		}
		l.err = fmt.Errorf("release failed")
		receipt, err = c.ReleaseWithReceipt(t.Context(), time.Minute)
		if err == nil || receipt.Acknowledged || !receipt.RequestedUntil.Equal(*l.request.WaitUntil) {
			t.Fatal(receipt, err)
		}
	}
}
