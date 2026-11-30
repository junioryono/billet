package nodeplane_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/server"
)

// earlyJIT is a target whose GitHub records a pull request's run of acme/api, with
// lease l1's runner running a job of it.
type earlyJIT struct {
	*targetJIT
	reads atomic.Int64
}

func (e *earlyJIT) RunnerStates(_ context.Context, _, _ string, runID int64,
) (map[string]server.RunJobState, error) {
	e.reads.Add(1)
	if runID != 31 {
		return map[string]server.RunJobState{"billet-someone-else": {JobID: 4, Status: "in_progress"}}, nil
	}

	return map[string]server.RunJobState{"billet-l1": {JobID: 9, Status: "in_progress"}}, nil
}

func (e *earlyJIT) WorkflowRun(_ context.Context, _, _ string, runID int64) (server.WorkflowRun, error) {
	return server.WorkflowRun{ID: runID, Event: "pull_request", HeadBranch: "feature",
		Repository: "acme/api", HeadRepository: "acme/api",
		PullRequests: []server.RunPullRequest{{Number: 7, Base: "release"}}}, nil
}

func (e *earlyJIT) DefaultBranch(context.Context, string, string) (string, error) { return "main", nil }

// A LEASE NOT YET BOUND IS ANSWERED FOR READS FROM THE RUN ITS NODE NAMES, and only
// from that: a question naming no run, or a run with no job of the lease's runner,
// is answered unbound as before, and once the lease is bound the run named is not
// read at all.
func TestAnUnboundLeaseIsAnsweredForReadsFromTheRunItNames(t *testing.T) {
	t.Parallel()

	store := &fakeStore{lease: &alloc.Lease{
		ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7,
	}}
	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{{
		Label: "billet-2vcpu", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		Cache:      &config.TierCache{Publish: config.CachePublishDefaultBranch},
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"},
	}}))
	jit := &earlyJIT{targetJIT: &targetJIT{}}
	srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
	t.Cleanup(srv.Close)
	c := dial(t, srv.URL)

	if a, err := c.CacheAuthority(t.Context(), "l1"); err != nil || a.JobID != "" || a.Proven ||
		jit.reads.Load() != 0 {
		t.Fatalf("naming no run = %+v, err %v, after %d reads; want unbound and nothing read",
			a, err, jit.reads.Load())
	}

	if a, err := c.CacheAuthorityFor(t.Context(), "l1", 32); err != nil || a.JobID != "" || a.Proven {
		t.Fatalf("naming a run with no job of its runner = %+v, err %v; want unbound", a, err)
	}

	a, err := c.CacheAuthorityFor(t.Context(), "l1", 31)
	if err != nil || !a.Proven || !a.Provisional || a.WriteOwnRef || a.PublishDefault ||
		a.JobID != "github-job-9" || a.Ref != "refs/pull/7/merge" || a.BaseRef != "refs/heads/release" {
		t.Fatalf("naming its run = %+v, err %v; want the run's refs, proven, provisional, no write", a, err)
	}

	if err := store.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
		RunnerName: "billet-l1", LeaseID: "l1", Tier: "billet-2vcpu", RunID: 31, JobID: "job-7",
	}); err != nil {
		t.Fatalf("bind the job: %v", err)
	}
	reads := jit.reads.Load()
	bound, err := c.CacheAuthorityFor(t.Context(), "l1", 31)
	if err != nil || bound.JobID != "job-7" || bound.Provisional || jit.reads.Load() != reads {
		t.Fatalf("once bound = %+v, err %v, after %d more reads; want job-7, not provisional, and the "+
			"named run not read", bound, err, jit.reads.Load()-reads)
	}
}
