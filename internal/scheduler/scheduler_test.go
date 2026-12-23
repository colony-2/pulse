package scheduler

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	compute "github.com/colony-2/pulse-provider-api"
)

type fake struct {
	calls  *[][]string
	name   string
	submit func([]compute.Launch) ([]compute.Submission, error)
}

func (f *fake) Submit(_ context.Context, ls []compute.Launch, _ compute.SubmitOptions) ([]compute.Submission, compute.LogSubscription, error) {
	ids := []string{f.name}
	for _, l := range ls {
		ids = append(ids, l.Job.JobID)
	}
	*f.calls = append(*f.calls, ids)
	if f.submit != nil {
		out, err := f.submit(ls)
		return out, nil, err
	}
	out := []compute.Submission{}
	for _, l := range ls {
		out = append(out, compute.Submission{LaunchID: l.LaunchID, Status: compute.Accepted})
	}
	return out, nil, nil
}
func jobs(n int) []Job {
	out := []Job{}
	for i := 0; i < n; i++ {
		id := string(rune('a' + i))
		out = append(out, Job{Key: Key{"db", "tenant", id}, Request: compute.Launch{Allocation: compute.Allocation{CPUMillis: 1000, MemoryBytes: 1024, ScratchBytes: 1024, Base: "ubuntu-26.04-amd64"}, TimeoutSeconds: 60, Job: compute.JobRef{JobDB: "https://db/tenant", InstanceID: "db", TenantID: "tenant", JobID: id}, Lease: "test-lease"}})
	}
	return out
}
func TestPartialFallbackPreservesAssignment(t *testing.T) {
	calls := [][]string{}
	var fallback compute.Launch
	a := &fake{calls: &calls, name: "a", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		fallback = ls[1]
		return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.Accepted}, {LaunchID: ls[1].LaunchID, Status: compute.NoCapacity, Reason: "full"}}, nil
	}}
	b := &fake{calls: &calls, name: "b", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		if len(ls) != 1 || !reflect.DeepEqual(ls[0], fallback) || ls[0].CPUMillis != 1000 {
			t.Fatalf("wrong fallback: %+v", ls)
		}
		return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.Accepted}}, nil
	}}
	s := New(time.Minute, time.Second)
	batch := jobs(2)
	for i := range batch {
		batch[i].Request.Lease = compute.Lease("lease-secret-" + batch[i].Key.Job)
	}
	r, e := s.Run(context.Background(), "scope", []Service{{Name: "a", Priority: 1, Provider: a}, {Name: "b", Priority: 2, Provider: b}}, batch)
	if e != nil || len(r) != 2 {
		t.Fatal(r, e)
	}
	if !reflect.DeepEqual(calls, [][]string{{"a", "a", "b"}, {"b", "b"}}) {
		t.Fatal(calls)
	}
	if !s.Eligible(batch[0].Key) || len(s.Cooldowns()) != 0 {
		t.Fatal("accepted launch retained cooldown")
	}
}
func TestUnknownPartialAndDuplicateResultsDoNotFallThrough(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "duplicate"}[duplicate], func(t *testing.T) {
			calls := [][]string{}
			a := &fake{calls: &calls, name: "a", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
				r := []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.NoCapacity, Reason: "full"}}
				if duplicate {
					r = append(r, compute.Submission{LaunchID: ls[0].LaunchID, Status: compute.Accepted})
				}
				return r, errors.New("lost reply")
			}}
			b := &fake{calls: &calls, name: "b"}
			s := New(time.Minute, time.Second)
			r, _ := s.Run(context.Background(), "x", []Service{{Name: "a", Priority: 1, Provider: a}, {Name: "b", Priority: 2, Provider: b}}, jobs(2))
			if r[1].Submission.Status != compute.Unknown {
				t.Fatal(r)
			}
			if duplicate && len(calls) != 1 {
				t.Fatal(calls)
			}
			if !duplicate && len(calls) != 2 {
				t.Fatal(calls)
			}
		})
	}
}
func TestTiersRoundRobin(t *testing.T) {
	s := New(time.Minute, time.Second)
	calls := [][]string{}
	decline := func(ls []compute.Launch) ([]compute.Submission, error) {
		out := []compute.Submission{}
		for _, l := range ls {
			out = append(out, compute.Submission{LaunchID: l.LaunchID, Status: compute.NoCapacity, Reason: "full"})
		}
		return out, nil
	}
	services := []Service{{Name: "b", Priority: 1, Provider: &fake{calls: &calls, name: "b", submit: decline}}, {Name: "a", Priority: 1, Provider: &fake{calls: &calls, name: "a", submit: decline}}, {Name: "c", Priority: 2, Provider: &fake{calls: &calls, name: "c"}}}
	now := time.Now()
	s.Now = func() time.Time { return now }
	for range 2 {
		_, err := s.Run(context.Background(), "scope", services, jobs(1))
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	got := []string{}
	for _, c := range calls {
		got = append(got, c[0])
	}
	if !reflect.DeepEqual(got, []string{"a", "b", "c", "b", "a", "c"}) {
		t.Fatal(got)
	}
}

type blocking struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blocking) Submit(ctx context.Context, r []compute.Launch, _ compute.SubmitOptions) ([]compute.Submission, compute.LogSubscription, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil, nil, errors.New("stop")
}
func TestInFlightExclusion(t *testing.T) {
	s := New(time.Minute, time.Second)
	b := &blocking{entered: make(chan struct{}), release: make(chan struct{})}
	services := []Service{{Name: "p", Priority: 1, Provider: b}}
	done := make(chan struct{})
	go func() { defer close(done); s.Run(context.Background(), "x", services, jobs(1)) }()
	<-b.entered
	r, err := s.Run(context.Background(), "x", services, jobs(1))
	if err != nil || len(r) != 0 {
		t.Fatal(r, err)
	}
	close(b.release)
	<-done
}

func TestSubmissionErrorDoesNotFallThrough(t *testing.T) {
	calls := [][]string{}
	b := &blocking{entered: make(chan struct{}), release: make(chan struct{})}
	close(b.release)
	s := New(time.Minute, time.Second)
	r, err := s.Run(context.Background(), "scope", []Service{
		{Name: "unavailable", Priority: 1, Provider: b},
		{Name: "fallback", Priority: 2, Provider: &fake{calls: &calls, name: "fallback"}},
	}, jobs(2))
	if err != nil || len(r) != 2 || len(calls) != 0 {
		t.Fatal(r, calls, err)
	}
	for _, result := range r {
		if result.Submission.Status != compute.Unknown || result.Service != "unavailable" {
			t.Fatal(result)
		}
	}
}

func TestInvalidJobDoesNotReachProvider(t *testing.T) {
	for _, invalidLease := range []bool{false, true} {
		batch := jobs(1)
		if invalidLease {
			batch[0].Request.Lease = ""
		} else {
			batch[0].Request.MemoryBytes = -1
		}
		calls := [][]string{}
		s := New(time.Minute, time.Second)
		r, err := s.Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls, name: "p"}}}, batch)
		if err != nil || len(r) != 1 || r[0].Submission.Status != compute.Rejected || len(calls) != 0 {
			t.Fatal(r, calls, err)
		}
	}
}

func (p *fake) List(context.Context, compute.ListRequest) (compute.ListResponse, error) {
	return compute.ListResponse{Items: []compute.Instance{}}, nil
}

func (p *blocking) List(context.Context, compute.ListRequest) (compute.ListResponse, error) {
	return compute.ListResponse{Items: []compute.Instance{}}, nil
}

func TestCooldownInspectionDoesNotChangeEligibility(t *testing.T) {
	s := New(time.Minute, time.Second)
	now := time.Now()
	s.Now = func() time.Time { return now }
	calls := [][]string{}
	decline := &fake{calls: &calls, name: "p", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.NoCapacity, Reason: "full"}}, nil
	}}
	if _, err := s.Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: decline}}, jobs(1)); err != nil {
		t.Fatal(err)
	}
	before := s.Cooldowns()
	if len(before) != 1 || s.Eligible(jobs(1)[0].Key) || before[0].InFlight {
		t.Fatal(before)
	}
	for range 3 {
		if !reflect.DeepEqual(before, s.Cooldowns()) {
			t.Fatal("snapshot mutated")
		}
	}
	now = now.Add(time.Minute)
	if len(s.Cooldowns()) != 0 || !s.Eligible(jobs(1)[0].Key) {
		t.Fatal("expired cooldown visible")
	}
	if len(s.entries) != 1 {
		t.Fatal("inspection pruned storage")
	}
}

func TestCancellationBeforeSubmissionReleasesWithLiveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	batch := jobs(1)
	released := false
	batch[0].Prepare = func(_ context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
		cancel()
		return r, func(cleanup context.Context) error {
			released = true
			if cleanup.Err() != nil {
				t.Fatal("cleanup inherited cancelled context")
			}
			if _, ok := cleanup.Deadline(); !ok {
				t.Fatal("cleanup missing deadline")
			}
			return nil
		}, nil
	}
	calls := [][]string{}
	_, err := New(time.Minute, time.Second).Run(ctx, "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls}}}, batch)
	if !errors.Is(err, context.Canceled) || !released || len(calls) != 0 {
		t.Fatal("incorrect cancelled handoff", err, released, calls)
	}
}

func TestNoLeaseSkipsSubmissionAndCooldown(t *testing.T) {
	batch := jobs(1)
	batch[0].Prepare = func(context.Context, compute.Launch) (compute.Launch, func(context.Context) error, error) {
		return compute.Launch{}, nil, ErrNotEligible
	}
	calls := [][]string{}
	s := New(time.Minute, time.Second)
	_, err := s.Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls}}}, batch)
	if err != nil || len(calls) != 0 || !s.Eligible(batch[0].Key) {
		t.Fatal("stale listing submitted or backed off", err, calls)
	}
}

func TestLeaseCleanupOnlyAfterDefiniteNonStart(t *testing.T) {
	for _, status := range []compute.Status{compute.Accepted, compute.Unknown, compute.NoCapacity, compute.Rejected, compute.Unsupported, compute.Unavailable} {
		t.Run(string(status), func(t *testing.T) {
			calls := [][]string{}
			prepared, released := 0, 0
			batch := jobs(1)
			batch[0].Prepare = func(ctx context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
				prepared++
				return r, func(ctx context.Context) error { released++; return ctx.Err() }, nil
			}
			p := &fake{calls: &calls, name: "p", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
				if prepared != 1 {
					t.Fatal("submitted before acquiring lease")
				}
				return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: status, Reason: reasonFor(status)}}, nil
			}}
			s := New(time.Minute, time.Second)
			if _, err := s.Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: p}}, batch); err != nil {
				t.Fatal(err)
			}
			definite := status != compute.Accepted && status != compute.Unknown
			if (released == 1) != definite || s.Eligible(batch[0].Key) == definite {
				t.Fatal("incorrect release or backoff", released, status)
			}
		})
	}
}

func TestCancelledSubmissionRetainsLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := [][]string{}
	released := false
	batch := jobs(1)
	batch[0].Prepare = func(ctx context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
		return r, func(context.Context) error { released = true; return nil }, nil
	}
	p := &fake{calls: &calls, submit: func([]compute.Launch) ([]compute.Submission, error) { cancel(); return nil, ctx.Err() }}
	r, _ := New(time.Minute, time.Second).Run(ctx, "scope", []Service{{Name: "p", Priority: 1, Provider: p}}, batch)
	if released || r[0].Submission.Status != compute.Unknown {
		t.Fatal("released potentially used lease")
	}
}

func TestPreparationFailureReleasesWithoutSubmitting(t *testing.T) {
	calls := [][]string{}
	batch := jobs(1)
	released := false
	batch[0].Prepare = func(ctx context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
		return compute.Launch{}, func(context.Context) error { released = true; return nil }, errors.New("invalid leased allocation")
	}
	_, err := New(time.Minute, time.Second).Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls}}}, batch)
	if err != nil || !released || len(calls) != 0 {
		t.Fatal("unsafe preparation failure", err)
	}
}

func TestClaimsRunConcurrentlyWithinLimit(t *testing.T) {
	s := New(time.Minute, time.Second)
	s.ClaimConcurrency = 2
	batch := jobs(6)
	entered := make(chan string, len(batch))
	permits := make(chan struct{})
	for i := range batch {
		job := batch[i]
		batch[i].Prepare = func(ctx context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
			entered <- job.Key.Job
			select {
			case <-permits:
				return r, nil, nil
			case <-ctx.Done():
				return compute.Launch{}, nil, ctx.Err()
			}
		}
	}
	calls := [][]string{}
	p := &fake{calls: &calls, submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		if len(ls) != len(batch) {
			t.Error("batch was split", len(ls))
		}
		out := make([]compute.Submission, len(ls))
		for i, l := range ls {
			if l.Job.JobID != batch[i].Key.Job {
				t.Error("completion order changed placement order")
			}
			out[i] = compute.Submission{LaunchID: l.LaunchID, Status: compute.Accepted}
		}
		return out, nil
	}}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		_, err := s.Run(ctx, "scope", []Service{{Name: "p", Priority: 1, Provider: p}}, batch)
		done <- err
	}()
	awaitClaim := func() {
		t.Helper()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("claims did not run concurrently")
		}
	}
	awaitClaim()
	awaitClaim()
	select {
	case <-entered:
		t.Fatal("exceeded concurrency cap")
	case <-time.After(20 * time.Millisecond):
	}
	permits <- struct{}{}
	awaitClaim() // A completed claim opens exactly one slot.
	close(permits)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatal("expected one provider batch", calls)
	}
}

func TestClaimWindowLetsInflightClaimsFinish(t *testing.T) {
	s := New(time.Minute, time.Second)
	s.ClaimConcurrency = 1
	s.ClaimTimeout = 100 * time.Millisecond
	now := time.Now()
	s.Now = func() time.Time { return now }
	batch := jobs(4)
	claims := 0
	for i := range batch {
		job := batch[i]
		batch[i].Prepare = func(ctx context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
			claims++
			if job.Key == batch[1].Key {
				// The window closes while this claim is in flight. It still has its
				// normal per-call timeout and its successful lease must be submitted.
				now = now.Add(s.ClaimTimeout)
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) < s.CallTimeout/2 || ctx.Err() != nil {
					t.Error("claim window shortened an in-flight request")
				}
			}
			return r, func(context.Context) error { t.Error("released submitted lease"); return nil }, nil
		}
	}
	calls := [][]string{}
	p := &fake{calls: &calls, submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		if len(ls) != 2 || ls[0].Job.JobID != "a" || ls[1].Job.JobID != "b" {
			t.Fatal("incorrect partial claim batch", ls)
		}
		return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.Accepted}, {LaunchID: ls[1].LaunchID, Status: compute.Accepted}}, nil
	}}
	results, err := s.Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: p}}, batch)
	if err != nil || claims != 2 || len(results) != 2 || len(calls) != 1 {
		t.Fatal(err, claims, results, calls)
	}
	for _, j := range batch[2:] {
		if !s.Eligible(j.Key) {
			t.Fatal("untouched job incorrectly backed off")
		}
	}
}

func TestOversizedBatchNeverClaims(t *testing.T) {
	batch := jobs(compute.MaxBatch + 1)
	for i := range batch {
		batch[i].Prepare = func(context.Context, compute.Launch) (compute.Launch, func(context.Context) error, error) {
			t.Fatal("oversized batch claimed")
			return compute.Launch{}, nil, nil
		}
	}
	calls := [][]string{}
	_, err := New(time.Minute, time.Second).Run(context.Background(), "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls}}}, batch)
	if err == nil || len(calls) != 0 {
		t.Fatal("oversized batch accepted", err)
	}
}

func TestDeferredPreparationValidation(t *testing.T) {
	for _, mode := range []string{"valid", "missing identity", "invalid launch ID", "missing job", "invalid timeout", "invalid allocation", "invalid lease", "changed launch ID", "changed job", "no prepare"} {
		t.Run(mode, func(t *testing.T) {
			batch := jobs(1)
			allocation, lease := batch[0].Request.Allocation, batch[0].Request.Lease
			batch[0].Request.Allocation = compute.Allocation{}
			batch[0].Request.Lease = ""
			prepared, released := false, false
			batch[0].Prepare = func(_ context.Context, r compute.Launch) (compute.Launch, func(context.Context) error, error) {
				prepared = true
				r.Allocation = allocation
				r.Lease = lease
				switch mode {
				case "invalid allocation":
					r.Base = ""
				case "invalid lease":
					r.Lease = ""
				case "changed launch ID":
					r.LaunchID = "other"
				case "changed job":
					r.Job.JobID = "other"
				}
				return r, func(context.Context) error { released = true; return nil }, nil
			}
			wantPrepare := true
			switch mode {
			case "missing identity":
				batch[0].Key.Job = ""
				wantPrepare = false
			case "invalid launch ID":
				batch[0].Request.LaunchID = "invalid id"
				wantPrepare = false
			case "missing job":
				batch[0].Request.Job = compute.JobRef{}
				wantPrepare = false
			case "invalid timeout":
				batch[0].Request.TimeoutSeconds = -1
				wantPrepare = false
			case "no prepare":
				batch[0].Prepare = nil
				wantPrepare = false
			}
			calls := [][]string{}
			s := New(time.Minute, time.Second)
			results, err := s.Run(t.Context(), "scope", []Service{{Name: "p", Priority: 1, Provider: &fake{calls: &calls}}}, batch)
			if err != nil || len(results) != 1 {
				t.Fatal(results, err)
			}
			valid := mode == "valid"
			if prepared != wantPrepare || released != (wantPrepare && !valid) || (len(calls) == 1) != valid || (results[0].Submission.Status == compute.Accepted) != valid {
				t.Fatalf("prepared=%v released=%v submissions=%d status=%s", prepared, released, len(calls), results[0].Submission.Status)
			}
			if !valid && s.Eligible(batch[0].Key) {
				t.Fatal("invalid preparation did not back off")
			}
		})
	}
}

func reasonFor(status compute.Status) string {
	if status == compute.Accepted {
		return ""
	}
	return "test decision"
}
func TestMalformedDeclineDoesNotFallBackOrRelease(t *testing.T) {
	calls := [][]string{}
	released := false
	batch := jobs(1)
	batch[0].Prepare = func(_ context.Context, l compute.Launch) (compute.Launch, func(context.Context) error, error) {
		return l, func(context.Context) error { released = true; return nil }, nil
	}
	p := &fake{calls: &calls, name: "first", submit: func(ls []compute.Launch) ([]compute.Submission, error) {
		return []compute.Submission{{LaunchID: ls[0].LaunchID, Status: compute.NoCapacity}}, nil
	}}
	out, err := New(time.Minute, time.Second).Run(t.Context(), "scope", []Service{{Name: "first", Priority: 1, Provider: p}, {Name: "second", Priority: 2, Provider: &fake{calls: &calls, name: "second"}}}, batch)
	if err != nil || len(out) != 1 || out[0].Submission.Status != compute.Unknown || len(calls) != 1 || released {
		t.Fatal("unsafe malformed decline", out, err)
	}
}

func (*fake) GetCapabilities(context.Context) (compute.Capabilities, error) {
	return compute.Capabilities{}, nil
}

func (*blocking) GetCapabilities(context.Context) (compute.Capabilities, error) {
	return compute.Capabilities{}, nil
}
