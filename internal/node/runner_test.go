package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	storecontract "github.com/junioryono/billet/internal/store"
)

// A registered host in these tests is deliberately larger than any budget they
// set, so the deployment-wide ceiling stays the binding constraint and every
// test written before nodes carried capacity keeps measuring what it did.
const (
	testNodeVCPU   = 1 << 20
	testNodeMemory = 1 << 20 * config.GiB
)

// A launch mints a registration and hands it to the provider with the tier's
// static pool authority.
func TestLaunchMintsARegistrationAndStartsIt(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}

	a, host := newAllocatorWithHost(t)

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, RunID: 101, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if len(p.launched) != 1 {
		t.Fatalf("started %d instances, want 1", len(p.launched))
	}

	spec := p.launched[0]

	if spec.JITConfig == "" {
		t.Error("the runner was started with no registration; it would take no job")
	}

	if spec.Image != "ubuntu-2404-x64" || spec.VCPU != 2 {
		t.Errorf("the tier's shape did not reach the provider: %+v", spec)
	}

	// The pool is trusted, so its event does not reclassify the registration after
	// GitHub has already been allowed to assign it any job in the scale set.
	if spec.Trust != provider.TrustTrusted {
		t.Errorf("trusted pool launched as %s", spec.Trust)
	}
}

func TestPoolTrustOutranksTheAssignmentEvent(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(),
		Job{RequestID: 11, Event: "pull_request"}); err != nil {
		t.Fatalf("a trusted pool was reclassified from its assignment event: %v", err)
	}
	if got := p.launched[0].Trust; got != provider.TrustTrusted {
		t.Fatalf("launch trust = %s, want trusted pool policy", got)
	}

	untrusted := dockerSpec()
	untrusted.Trust = config.WorkloadUntrusted
	if err := r.Launch(t.Context(), assignedLease(t, a), untrusted,
		Job{RequestID: 12, Event: "push"}); err == nil {
		t.Fatal("an untrusted pool gained Docker authority from a push event")
	}
}

// THE RUNNER IS NAMED AFTER THE LEASE, which is unique.
//
// Reusing a name is what made docker refuse to start a container after a crash
// left one behind, and GitHub fails the same way from the other side —
// GenerateJitRunnerConfig returns RunnerExistsError for a name already
// registered. A lease id makes both collisions unreachable rather than recovered
// from.
func TestTheRunnerIsNamedAfterItsLease(t *testing.T) {
	jit := &fakeJIT{setID: 7}
	p := &fakeProvider{kind: config.ProviderDocker}

	a, host := newAllocatorWithHost(t)

	r := New(a, host, jit, p, nil)

	for range 2 {
		lease := assignedLease(t, a)

		if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
			t.Fatalf("Launch: %v", err)
		}
	}

	if len(jit.names) != 2 {
		t.Fatalf("minted %d registrations, want 2", len(jit.names))
	}

	if jit.names[0] == jit.names[1] {
		t.Errorf("two launches asked for the same runner name %q; the second would collide "+
			"with the first on GitHub and in the container runtime", jit.names[0])
	}

	for _, name := range jit.names {
		if !strings.HasPrefix(name, "billet-") || len(name) <= len("billet-") {
			t.Errorf("runner name %q does not identify a lease", name)
		}
	}
}

// A tier whose provider is not this host's is refused rather than run.
//
// Placement should have caught it, so reaching here means the catalog and the
// host disagree — and running the job anyway puts it on a backend its tier was
// never sized or trusted for.
func TestATierForAnotherBackendIsRefused(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}

	// The LEASE is reserved for firecracker; the host runs docker. Setting this
	// up the other way round — a firecracker catalogue over a docker-reserved
	// lease — tested nothing, because the runner reads the lease.
	firecracker := dockerTier()
	firecracker.Provider = config.ProviderFirecracker

	a, host := newAllocatorForTiers(t, openState(t), firecracker)
	registerElsewhere(t, a, config.ProviderFirecracker)

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"})
	if err == nil {
		t.Fatal("ran a firecracker lease's job on a docker host")
	}

	if len(p.launched) != 0 {
		t.Error("something was started despite the refusal")
	}
}

// Destroy removes what was started, and is idempotent about what was not.
func TestDestroyRemovesWhatWasStarted(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}

	a, host := newAllocatorWithHost(t)

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Destroy(t.Context(), 11); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if len(p.destroyed) != 1 {
		t.Errorf("destroyed %d instances, want 1", len(p.destroyed))
	}

	// Again, and for something never started here. Both run on redelivered
	// completions and on shutdown.
	if err := r.Destroy(t.Context(), 11); err != nil {
		t.Errorf("a second Destroy reported an error: %v", err)
	}

	if err := r.Destroy(t.Context(), 999); err != nil {
		t.Errorf("destroying a request nothing was started for reported an error: %v", err)
	}
}

func TestACompletionFindsTheCacheSessionOfAdoptedCompute(t *testing.T) {
	t.Parallel()

	r := &Runner{
		running: map[int64]*provider.Instance{},
		custody: map[string]*custody{
			"lease-1": {name: "billet-adopted", requestID: 11},
		},
	}
	if got := r.cacheInstanceForRequest(11); got != "billet-adopted" {
		t.Fatalf("cache instance for adopted request = %q, want billet-adopted", got)
	}
}

func TestGitHubSuccessResultPublishesTheDockerStore(t *testing.T) {
	storage := &fakeCacheStore{}
	attacher := &fakeVolumeAttacher{}
	cache, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		storage, attacher, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	credentials, err := cache.Prepare("billet-one", provider.TrustTrusted)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if response := cacheRequest(t, cache, credentials.Token, "/v1/docker-store",
		map[string]any{"architecture": "amd64"}); response.Code != http.StatusCreated {
		t.Fatalf("Docker store status = %d: %s", response.Code, response.Body.String())
	}

	p := &fakeProvider{kind: config.ProviderDocker}
	runner := &Runner{
		provider: p, cache: cache, log: slog.New(slog.DiscardHandler),
		running: map[int64]*provider.Instance{
			11: {ID: "instance-billet-one", Name: "billet-one", Running: true},
		},
		runningLease: map[int64]*alloc.Lease{}, custody: map[string]*custody{},
	}
	destroyed := make(chan error, 1)
	go func() { destroyed <- runner.DestroyCompleted(t.Context(), 11, "succeeded", dispatch.CacheAuthority{}) }()

	proof := map[string]any{
		"filesystem": map[string]any{"type": "ext4", "uuid": "docker-fs", "clean": true},
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ready := cacheRequest(t, cache, credentials.Token, "/v1/docker-store/ready", proof)
		if ready.Code == http.StatusOK {
			break
		}
		if ready.Code != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("Docker store readiness status = %d: %s", ready.Code, ready.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-destroyed; err != nil {
		t.Fatalf("DestroyCompleted: %v", err)
	}
	if storage.published != 1 {
		t.Errorf("published %d Docker stores for GitHub result succeeded, want 1", storage.published)
	}
}

func TestGitHubNonSuccessResultsDoNotPublishTheDockerStore(t *testing.T) {
	t.Parallel()

	for _, result := range []string{"", "Success", "Succeeded", "Failed", "Cancelled", " succeeded "} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()

			storage := &fakeCacheStore{}
			attacher := &fakeVolumeAttacher{}
			cache, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
				storage, attacher, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("NewCacheService: %v", err)
			}
			credentials, err := cache.Prepare("billet-one", provider.TrustTrusted)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if response := cacheRequest(t, cache, credentials.Token, "/v1/docker-store",
				map[string]any{"architecture": "amd64"}); response.Code != http.StatusCreated {
				t.Fatalf("Docker store status = %d: %s", response.Code, response.Body.String())
			}

			p := &fakeProvider{kind: config.ProviderDocker}
			runner := &Runner{
				provider: p, cache: cache, log: slog.New(slog.DiscardHandler),
				running: map[int64]*provider.Instance{
					11: {ID: "instance-billet-one", Name: "billet-one", Running: true},
				},
				runningLease: map[int64]*alloc.Lease{}, custody: map[string]*custody{},
			}
			if err := runner.DestroyCompleted(t.Context(), 11, result, dispatch.CacheAuthority{}); err != nil {
				t.Fatalf("DestroyCompleted: %v", err)
			}
			// THE DISCARD IS NOT ON THE TEARDOWN PATH: the teardown only closes the
			// session, and the retry loop discards it.
			if storage.published != 0 || storage.discarded != 0 {
				t.Errorf("result %q published/discarded %d/%d Docker stores during the teardown, want 0/0",
					result, storage.published, storage.discarded)
			}
			if err := cache.RetryClosed(t.Context()); err != nil {
				t.Fatalf("RetryClosed: %v", err)
			}
			if storage.published != 0 || storage.discarded != 1 {
				t.Errorf("result %q published/discarded %d/%d Docker stores, want 0/1",
					result, storage.published, storage.discarded)
			}
		})
	}
}

func TestASpotWarningFailsTheRightLeaseWithItsReason(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	notice := &provider.InterruptionNotice{
		InstanceID: "instance-" + provider.InstanceName(lease.ID),
		Action:     "terminate",
	}
	if err := r.handleInterruption(t.Context(), notice); err != nil {
		t.Fatalf("handleInterruption: %v", err)
	}

	if got, err := a.HistoryOutcome(t.Context(), lease.ID); err != nil {
		t.Fatalf("HistoryOutcome: %v", err)
	} else if got != string(alloc.PhaseFailed) {
		t.Errorf("outcome = %q, want failed", got)
	}
	if got, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil {
		t.Fatalf("HistoryFailureReason: %v", err)
	} else if got != "ec2 spot interruption: terminate" {
		t.Errorf("failure reason = %q", got)
	}
	if len(p.destroyed) != 1 {
		t.Errorf("destroyed %d instances, want the warned one", len(p.destroyed))
	}
}

// A PROVIDER'S OWN REASON IS THE ONE RECORDED: a full root pool stops its guests
// under billet's root-pool-full reason, and rules that could not be put back stop a
// listed job under billet's egress-unrestored reason (#1450), each of which the ledger
// maps to a disruption of its own (ADR-033, ADR-029), and the guest is torn down.
func TestAProvidersOwnReasonIsTheOneRecorded(t *testing.T) {
	for _, c := range []struct{ action, reason string }{
		{"root-pool-full", alloc.RootPoolFullReason},
		{"egress-unrestored", alloc.EgressUnrestoredReason},
	} {
		t.Run(c.action, func(t *testing.T) {
			p := &fakeProvider{kind: config.ProviderDocker}
			a, host := newAllocatorWithHost(t)
			r := New(a, host, &fakeJIT{setID: 7}, p, nil)
			lease := assignedLease(t, a)

			if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			notice := &provider.InterruptionNotice{
				InstanceID: "instance-" + provider.InstanceName(lease.ID),
				Action:     c.action,
				Reason:     c.reason,
			}
			if err := r.handleInterruption(t.Context(), notice); err != nil {
				t.Fatalf("handleInterruption: %v", err)
			}

			if got, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil {
				t.Fatalf("HistoryFailureReason: %v", err)
			} else if got != c.reason {
				t.Errorf("failure reason = %q, want the provider's own", got)
			}

			if len(p.destroyed) != 1 {
				t.Errorf("destroyed %d instances, want the stopped one", len(p.destroyed))
			}
		})
	}
}

func TestAnInterruptionMessageIsAcknowledgedAfterTheFailureIsDurable(t *testing.T) {
	p := &interruptingProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		notices:      make(chan *provider.InterruptionNotice, 1),
		acked:        make(chan *provider.InterruptionNotice, 1),
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchInterruptions(ctx)
	}()
	p.notices <- &provider.InterruptionNotice{
		InstanceID: "instance-" + provider.InstanceName(lease.ID),
		Action:     "terminate",
		Receipt:    "secret-receipt",
	}

	// A FAILURE GUARD, NOT A CONDITION: handling the warning writes the lease's
	// failure and its history and destroys the instance first, which took longer
	// than a second under -race and coverage on a loaded CI runner (2026-10-26).
	select {
	case <-p.acked:
	case <-time.After(30 * time.Second):
		t.Fatal("the handled warning was not acknowledged")
	}
	if reason, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil {
		t.Fatalf("the message was acknowledged before its history was durable: %v", err)
	} else if reason == "" {
		t.Fatal("the message was acknowledged with no durable failure reason")
	}

	cancel()
	<-done
}

func TestASharedQueueWarningIsNotAcknowledgedByTheWrongNode(t *testing.T) {
	p := &interruptingProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		notices:      make(chan *provider.InterruptionNotice, 1),
		acked:        make(chan *provider.InterruptionNotice, 1),
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchInterruptions(ctx)
	}()
	p.notices <- &provider.InterruptionNotice{InstanceID: "instance-owned-by-sibling", Action: "terminate"}

	select {
	case <-p.acked:
		t.Fatal("a node acknowledged its sibling's interruption warning")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	<-done
}

// A TEARDOWN THAT WAS MERELY ACCEPTED DOES NOT RELEASE THE CAPACITY.
//
// The listener releases a lease when Destroy returns nil, and its comment says
// why the order is destroy-then-release: freeing first would hand the capacity to
// another tier while this job's guest is still running on the host. That
// reasoning is sound and it silently assumed a synchronous backend. EC2's
// terminate returns on ACCEPTANCE, so "Destroy returned nil" stopped meaning
// "the guest has stopped" the day that backend landed.
//
// What makes it worse than an over-commit is the paths Destroy is reached on — a
// drain, a custody teardown, an operator killing a job — where the guest is still
// working. A new job for the same repository could then start while the old one
// was still finishing a deploy or applying a migration. Two concurrent effects on
// something outside billet, bounded by nothing.
//
// So the node answers ErrCustody, which already means exactly this: I am holding
// this lease's capacity and will release it when the compute is provably gone.
func TestAnAcceptedTeardownHoldsTheCapacityUntilTheComputeIsProvablyGone(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	err := r.Destroy(t.Context(), 11)
	if !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy answered %v; a teardown the backend only ACCEPTED must answer "+
			"ErrCustody, or the listener releases the lease and another job starts while "+
			"this guest is still running", err)
	}

	// THE TERMINATE WAS STILL ISSUED. Holding the capacity is not a substitute for
	// asking the backend to stop; a version of this that took custody without
	// destroying would hold the lease forever against a guest nobody had told to
	// go.
	if len(p.destroyed) != 1 {
		t.Fatalf("issued %d terminate requests, want 1", len(p.destroyed))
	}

	// AND THE CAPACITY IS STILL CHARGED. This is the assertion the whole issue is
	// about: the lease must not be terminal while the guest may still be working.
	held, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("read the lease after an accepted teardown: %v", err)
	}

	if held.Phase.Terminal() {
		t.Fatalf("the lease went terminal at phase %s while the guest was still running; "+
			"its capacity is now available to another tier", held.Phase)
	}

	// A tend while the guest is still shutting down changes nothing: the instance
	// is still there, so there is still nothing to prove.
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend while the guest was still shutting down: %v", err)
	}

	switch held, err = a.Lease(t.Context(), lease.ID); {
	case errors.Is(err, alloc.ErrLeaseNotFound), err == nil && held.Phase.Terminal():
		t.Fatal("a tend released the capacity while the backend was still reporting the " +
			"instance; the guest is shutting down and another tier can now take its slot")
	case err != nil:
		t.Fatalf("read the lease after a tend: %v", err)
	}

	// The guest finally stops. NOW the capacity comes back, and only now.
	p.settle(provider.InstanceName(lease.ID))

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the guest stopped: %v", err)
	}

	switch held, err = a.Lease(t.Context(), lease.ID); {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		// Terminalized and gone from the open set, which is the outcome wanted.
	case err != nil:
		t.Fatalf("read the lease after the guest stopped: %v", err)
	case !held.Phase.Terminal():
		t.Errorf("the guest is provably gone and the lease is still at %s; its capacity is "+
			"held for compute that no longer exists", held.Phase)
	}
}

// A host backend whose inventory has observed the compute releases on its first
// later absence instead of waiting through a remote consistency grace.
func TestAFastAcceptedTeardownReleasesOnTheFirstAbsentInventory(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 11); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}

	// This sighting is the causal evidence. A later absent inventory cannot be a
	// create that has not materialised yet.
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend while the backend still reports the instance: %v", err)
	}
	p.settle(provider.InstanceName(lease.ID))
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the observed instance stopped: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the first absence after a sighting kept the lease: %v", err)
	}
}

// Ordinary teardown starts from a successful host Launch, which is causal even
// if the backend reports teardown asynchronously. If the compute disappears
// before the first inventory pass, custody must not apply the remote grace.
func TestAHostTeardownKeepsItsLaunchObservation(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 15, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 15); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	p.settle(provider.InstanceName(lease.ID))

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the host compute disappeared: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("ordinary host teardown lost its causal launch evidence: %v", err)
	}
}

// An accepted remote teardown and its first absent inventory are not proof.
//
// EC2 can return a stale empty DescribeInstances result after TerminateInstances
// succeeds. The instance may then reappear still shutting down, so the lease must
// survive until the instance is seen or absence is sustained for the appropriate
// consistency window.
func TestAnUnobservedTeardownKeepsCapacityAcrossTheFirstAbsentInventory(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: true}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 12, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 12); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}

	name := provider.InstanceName(lease.ID)
	inst := p.live[name]
	delete(p.live, name)

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the eventually-consistent miss: %v", err)
	}
	if held, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("the first miss released capacity for an instance that can still appear: %v", err)
	} else if held.Phase.Terminal() {
		t.Fatalf("the first miss terminalized an unobserved teardown as %s", held.Phase)
	}

	p.add(inst)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the instance materialised: %v", err)
	}
	p.terminate(name)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after EC2 reported the instance terminated: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("explicit terminal proof left the instance's capacity held: %v", err)
	}
}

// A RELEASE ON A TERMINAL RECORD SAYS SO, naming its proof, as a confirmed stop's
// does: on 2026-11-15 two EC2 releases on terminal records left no line at all.
func TestAReleaseOnATerminalRecordSaysSo(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: true}
	a, host := newAllocatorWithEC2Host(t)
	var said bytes.Buffer
	r := New(a, host, &fakeJIT{setID: 7}, p, slog.New(slog.NewTextHandler(&said, nil)))
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 13, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 13); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	p.terminate(provider.InstanceName(lease.ID))
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after EC2 reported the instance terminated: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the terminal record left the capacity held: %v", err)
	}
	if !strings.Contains(said.String(), "released compute that was being held") ||
		!strings.Contains(said.String(), "proof=terminal") {
		t.Errorf("the release said %q, want it named with its proof", said.String())
	}
}

// A remote inventory can move from present to absent and back while EC2's
// eventually consistent replicas converge. One missing response after a sighting
// is therefore not causal proof that the machine stopped.
func TestARemoteSightingNeedsSustainedAbsence(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: true}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	now := time.Now()
	r.now = func() time.Time { return now }

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 13, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 13); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend while visible: %v", err)
	}

	name := provider.InstanceName(lease.ID)
	inst := p.live[name]
	delete(p.live, name)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on the first miss: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("one remote miss released capacity: %v", err)
	}

	p.add(inst)
	now = now.Add(time.Minute)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after inventory returned: %v", err)
	}
	p.settle(name)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on the new first miss: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("a sighting did not reset the absence interval: %v", err)
	}

	now = now.Add(time.Minute)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on a second stale miss: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("two short-window remote misses released capacity: %v", err)
	}

	p.add(inst)
	now = now.Add(time.Minute)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the instance reappeared following two misses: %v", err)
	}
	p.settle(name)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on the first miss after the second reappearance: %v", err)
	}

	now = now.Add(strayGrace)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the full consistency window: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the full consistency window left capacity held: %v", err)
	}
}

// An error breaks an absence sequence. Time before or during that ambiguous
// result cannot age a later miss toward release.
func TestErrorsBeforeAFirstRemoteMissDoNotAgeTheAbsence(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: true}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	now := time.Now()
	r.now = func() time.Time { return now }

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 14, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 14); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	p.settle(provider.InstanceName(lease.ID))
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on the first miss: %v", err)
	}
	p.findErr = errors.New("DescribeInstances unavailable")
	now = now.Add(2 * strayGrace)
	if err := r.Tend(t.Context()); err == nil {
		t.Fatal("Tend hid the provider error")
	}

	p.findErr = nil
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend on the first successful miss: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("an error failed to reset the prior absence interval: %v", err)
	}
	now = now.Add(strayGrace)
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the new uninterrupted absence interval: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the new full absence interval left capacity held: %v", err)
	}
}

// destroyStray's first successful miss starts the grace immediately. Dropping
// that observation adds a whole poll interval before the safety window even
// begins.
func TestAnAmbiguousLaunchCarriesItsFirstAbsentObservationIntoCustody(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2, launchErr: errors.New("lost launch response")}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	frozen := time.Now()
	r.now = func() time.Time { return frozen }

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 16, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}
	held := r.custodySnapshot()
	if len(held) != 1 {
		t.Fatalf("Launch left %d custody entries, want 1", len(held))
	}
	if !held[0].absentSince.Equal(frozen) {
		t.Fatalf("first successful miss was recorded at %v, want %v", held[0].absentSince, frozen)
	}
}

// A positive Find in destroyStray is provider inventory evidence even when its
// subsequent teardown is unconfirmed. Custody must carry that sighting rather
// than reverting to the never-observed state.
func TestAnAmbiguousLaunchCarriesItsPositiveObservationIntoCustody(t *testing.T) {
	p := &fakeProvider{
		kind: config.ProviderEC2, launchErr: errors.New("lost launch response"),
		startsAnyway: true, asyncTeardown: true,
	}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 17, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}
	held := r.custodySnapshot()
	if len(held) != 1 {
		t.Fatalf("Launch left %d custody entries, want 1", len(held))
	}
	if !held[0].observed {
		t.Fatal("destroyStray discarded its positive provider observation")
	}
}

func TestFailedLaunchRemovesRegistrationBeforeComputeCleanup(t *testing.T) {
	p := &fakeProvider{
		kind: config.ProviderDocker, launchErr: errors.New("lost launch response"),
		startsAnyway: true,
	}
	a, host := newAllocatorWithHost(t)
	jit := &fakeJIT{setID: 7, removeErr: errors.New("github unavailable")}
	r := New(a, host, jit, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 18, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}
	if len(jit.removed) != 1 || jit.removed[0] != name {
		t.Fatalf("registration removals = %v, want %q", jit.removed, name)
	}
	if len(p.destroyed) != 0 || p.live[name] == nil {
		t.Fatalf("provider was touched before deregistration: destroyed %v live %+v", p.destroyed, p.live)
	}
	held := r.custodySnapshot()
	if len(held) != 1 || !held[0].registrationPending {
		t.Fatalf("registration custody = %+v", held)
	}

	jit.removeErr = nil
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after GitHub recovered: %v", err)
	}
	if len(jit.removed) != 2 || len(p.destroyed) != 1 || p.destroyed[0] != "instance-"+name {
		t.Fatalf("retry order did not settle registration then compute: removals %v destroys %v",
			jit.removed, p.destroyed)
	}
	if len(r.custodySnapshot()) != 0 {
		t.Fatal("settled failed launch remains in custody")
	}
}

func TestRestartedFailedLaunchRemovesDurableRegistrationBeforeCompute(t *testing.T) {
	p := &fakeProvider{
		kind: config.ProviderDocker, launchErr: errors.New("lost launch response"),
		startsAnyway: true,
	}
	a, host := newAllocatorWithHost(t)
	firstJIT := &fakeJIT{setID: 7, removeErr: errors.New("github unavailable")}
	first := New(a, host, firstJIT, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := first.Launch(t.Context(), lease, dockerSpec(), Job{
		RequestID: lease.RequestID, Event: "push",
	}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}

	restartedJIT := &durableFakeJIT{
		fakeJIT: &fakeJIT{setID: 7}, ensureErr: errors.New("github still unavailable"),
	}
	restarted := New(a, host, restartedJIT, p, nil)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := restarted.Destroy(t.Context(), lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody while deregistration is unavailable", err)
	}
	if len(p.destroyed) != 0 || p.live[name] == nil {
		t.Fatalf("compute changed before durable deregistration: destroyed %v live %+v",
			p.destroyed, p.live)
	}
	if !slices.Equal(restartedJIT.ensureCalls, []string{lease.ID}) {
		t.Fatalf("durable removal attempts = %v, want lease %s", restartedJIT.ensureCalls, lease.ID)
	}

	restartedJIT.ensureErr = nil
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after GitHub recovered: %v", err)
	}
	if !slices.Equal(restartedJIT.ensureCalls, []string{lease.ID, lease.ID}) ||
		len(p.destroyed) != 1 {
		t.Fatalf("recovered order: removals %v destroys %v",
			restartedJIT.ensureCalls, p.destroyed)
	}
}

// A held teardown is visible in the ledger, and a force release is delivered to
// the live node through its heartbeat. The node drops custody before the lease
// becomes terminal; it does not need a working provider read after an operator
// supplies the missing proof.
func TestAnOperatorCanForceAVisibleTeardownThroughItsLiveNode(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 81, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := r.Destroy(t.Context(), 81); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	held, err := a.Held(t.Context())
	if err != nil {
		t.Fatalf("Held: %v", err)
	}
	if len(held) != 1 || held[0].ID != lease.ID || held[0].Node != host ||
		held[0].State != alloc.PhaseTeardown || held[0].Since == "" {
		t.Fatalf("visible held leases = %+v, want this teardown with node and time", held)
	}

	result, err := a.ForceRelease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("ForceRelease: %v", err)
	}
	if !result.Pending || result.Node != host {
		t.Fatalf("ForceRelease = %+v, want a request addressed to the live holder", result)
	}

	// The operator has independently established that the guest is gone. Make the
	// provider unreadable to prove this path acts on that assertion rather than
	// accidentally requiring the same observation that was stuck.
	delete(p.live, provider.InstanceName(lease.ID))
	p.findErr = errors.New("credentials are broken")

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after force request: %v", err)
	}
	if len(r.heldLeases()) != 0 {
		t.Fatal("the node kept its local custody record after accepting the force request")
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("forced lease is still open: %v", err)
	}
}

func TestRecoveryConsumesAForceReleaseRequestedBeforeRestart(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	a, host := newAllocatorWithHost(t)
	first := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := first.Launch(t.Context(), lease, dockerSpec(), Job{
		RequestID: 81, Event: "push",
	}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := first.Destroy(t.Context(), 81); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	if err := first.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if _, err := a.ForceRelease(t.Context(), lease.ID); err != nil {
		t.Fatalf("ForceRelease: %v", err)
	}

	var logged bytes.Buffer
	restarted := New(a, host, &fakeJIT{setID: 7}, p, slog.New(slog.NewTextHandler(&logged, nil)))
	destroyed := len(p.destroyed)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(restarted.heldLeases()) != 0 {
		t.Fatal("recovery retained custody after consuming the pending force release")
	}
	// NOT CALLED A JOB LEFT RUNNING WITH ITS CAPACITY HELD, which it is not.
	log := logged.String()
	reconciled := ""
	for line := range strings.Lines(log) {
		if strings.Contains(line, `msg="reconciled compute left by an earlier run"`) {
			reconciled = line
		}
	}
	if strings.Contains(log, "adopted a running job") || !slices.Contains(strings.Fields(reconciled), "adopted=0") {
		t.Errorf("recovery logged a force-released job as adopted:\n%s", log)
	}
	// A FORCE RELEASE LETS GO OF THE LEASE, never of the compute.
	if len(p.destroyed) != destroyed {
		t.Errorf("settling the force release destroyed %d instances, want none", len(p.destroyed)-destroyed)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("forced lease is still open after recovery: %v", err)
	}
}

// A FORCE RELEASE RECOVERY CONSUMES REMOVES THE RUNNER FIRST, as a tend's
// does, and one it cannot remove is left held for the tend that tries again:
// the lease is released only once nothing at GitHub can still route the job's
// runner work.
func TestRecoveryRemovesAForceReleasedRunnerBeforeSettling(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	a, host := newAllocatorWithHost(t)
	first := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := first.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 81, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := first.Destroy(t.Context(), 81); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
	if err := first.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if _, err := a.ForceRelease(t.Context(), lease.ID); err != nil {
		t.Fatalf("ForceRelease: %v", err)
	}

	jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}, ensureErr: errors.New("github is unreachable")}
	restarted := New(a, host, jit, p, nil)
	destroyed := len(p.destroyed)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v, want a runner it could not remove left to the tend", err)
	}
	if !slices.Equal(jit.ensureCalls, []string{lease.ID}) || len(p.destroyed) != destroyed {
		t.Fatalf("recovery tried to remove the runner %v and destroyed %d instances, want one removal "+
			"and no destroy", jit.ensureCalls, len(p.destroyed)-destroyed)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil || len(restarted.heldLeases()) != 1 {
		t.Fatalf("lease %v, held %v; want a runner not yet removed to keep its lease held", err,
			restarted.heldLeases())
	}

	jit.ensureErr = nil
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the force release was not settled once its runner was removed: %v", err)
	}
	// THE TEND TRIED THE REMOVAL AGAIN, and settling destroyed nothing: a force
	// release lets go of the lease, never of the compute.
	if !slices.Equal(jit.ensureCalls, []string{lease.ID, lease.ID}) || len(p.destroyed) != destroyed {
		t.Errorf("removals %v and %d destroys after the tend, want the removal tried again and no destroy",
			jit.ensureCalls, len(p.destroyed)-destroyed)
	}
}

// A CUSTODY ASSUMED FOR A LOST LAUNCH REPORT SETTLES A FORCE RELEASE AT ONCE:
// it adopts one job, so nothing waits behind the settlement, and no tend is
// needed. DEFENSIVE: a lost report leaves the lease launching, which cannot be
// force-released, and only this node's own tend moves it to custody, after
// which the job is no longer the launch AssumeCustody looks for. The ledger is
// advanced here directly, so what this proves is that the single adoption is
// completed at once, whatever reached it.
func TestAssumedCustodySettlesAForceReleaseAtOnce(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}
	r := New(a, host, jit, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	live, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Advance(t.Context(), lease.ID, live.Epoch, alloc.PhaseCustody); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if _, err := a.ForceRelease(t.Context(), lease.ID); err != nil {
		t.Fatalf("ForceRelease: %v", err)
	}

	destroyed := len(p.destroyed)
	if err := r.AssumeCustody(t.Context(), live, 11); err != nil {
		t.Fatalf("AssumeCustody: %v", err)
	}
	if !slices.Equal(jit.ensureCalls, []string{lease.ID}) || len(r.heldLeases()) != 0 {
		t.Fatalf("removals %v, held %v; want the runner removed and the force release settled at once",
			jit.ensureCalls, r.heldLeases())
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("the force-released lease is still open: %v", err)
	}
	if len(p.destroyed) != destroyed {
		t.Errorf("settling the force release destroyed %d instances, want none", len(p.destroyed)-destroyed)
	}
}

// AND IT KEEPS SAYING SO. The SECOND destroy for the same request must answer
// ErrCustody too, not success.
//
// Found by review. The first destroy moves the request out of `running` and into
// custody, so a later one — a redelivered completion, a cleanup retry, a
// shutdown, or a broadcast leg whose sibling failed — found `running` empty, read
// that as "nothing was ever started here", and returned nil. The caller released
// the lease on it, which is the exact release this whole change exists to
// prevent, reached one call later and by a path no test covered.
func TestASecondDestroyForHeldComputeStillReportsCustody(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Destroy(t.Context(), 11); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("the first Destroy answered %v, want ErrCustody", err)
	}

	// The guest is STILL shutting down, so nothing has changed about what is
	// known — and the answer must not change either.
	err := r.Destroy(t.Context(), 11)
	if !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("a second Destroy answered %v while the guest was still shutting down; the "+
			"caller reads that as proof and releases the capacity", err)
	}

	held, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("read the lease: %v", err)
	}

	if held.Phase.Terminal() {
		t.Errorf("the lease went terminal at %s after a repeated destroy", held.Phase)
	}

	// AND ONCE THE GUEST IS GONE THE ANSWER FLIPS, or the request could never be
	// finished and the capacity would be held for good.
	p.settle(provider.InstanceName(lease.ID))

	if err := r.Destroy(t.Context(), 11); err != nil {
		t.Errorf("a destroy after the guest was provably gone still reported custody: %v", err)
	}
}

// A REQUEST WITH BOTH A CUSTODY ENTRY AND A RUNNING INSTANCE DESTROYS THE
// RUNNING ONE.
//
// Found by review. Checking custody BEFORE looking at `running` skipped the
// running instance entirely — and the listener reads ErrCustody as "the node
// holds MY lease" and drops its record, so the custody entry (which may hold a
// DIFFERENT lease) keeps its own capacity while the running instance is left
// alive with no owner and nothing that will come back for it.
//
// A redelivered assignment after a crash produces exactly this shape, which is
// the same one TestACustodyFailureDoesNotStrandTheListenersLease covers from the
// other side.
func TestARequestWithBothCustodyAndARunningInstanceStillDestroysTheRunningOne(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	// The custody half: a lease held here whose compute is not confirmed gone.
	adopted := assignedLease(t, a)
	if err := a.Bind(t.Context(), adopted.ID, adopted.Epoch, host); err != nil {
		t.Fatalf("Bind adopted lease: %v", err)
	}
	if err := a.Advance(t.Context(), adopted.ID, adopted.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("Advance adopted lease: %v", err)
	}
	r.holdWithOutcome(adopted, provider.InstanceName(adopted.ID), 11, alloc.PhaseDone)

	// The running half: a different lease, for the same request.
	second := assignedLease(t, a)
	running := &provider.Instance{
		ID: "running-" + second.ID, Name: provider.InstanceName(second.ID), Running: true,
	}
	p.add(running)

	r.mu.Lock()
	r.running[11] = running
	r.runningLease[11] = second
	r.mu.Unlock()

	// The ANSWER is not what this asserts — on an asynchronous backend the running
	// half ends in custody too, so ErrCustody is the correct return either way.
	// What separates the fix from the bug is whether the running instance was
	// asked to stop before that answer was given.
	if err := r.Destroy(t.Context(), 11); err != nil && !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy: %v", err)
	}

	if len(p.destroyed) == 0 {
		t.Fatal("the running instance was never asked to stop; custody for a DIFFERENT lease " +
			"answered for it, and the listener drops its record on that answer — so this " +
			"container is left running with no owner")
	}

	if p.destroyed[len(p.destroyed)-1] != running.ID {
		t.Errorf("destroyed %v, want the running instance %s", p.destroyed, running.ID)
	}
}

// AN ACCEPTED TEARDOWN WITH NO LEASE TO HOLD IT KEEPS THE INSTANCE, so the retry
// asks again.
//
// Found by review. The first call returned an error correctly, and then the
// SECOND arrived to maps that had already been cleared, took the idempotent
// branch, and reported success without reissuing the terminate or proving
// anything — the same release hole, one call later.
func TestATeardownWithNoLeaseToHoldIsRetriedRatherThanForgotten(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	// The state this branch exists for: an instance with no lease recorded beside
	// it, so custody — which is keyed on a lease — has nothing to hold.
	r.mu.Lock()
	delete(r.runningLease, 11)
	r.mu.Unlock()

	if err := r.Destroy(t.Context(), 11); err == nil {
		t.Fatal("an unconfirmed teardown with no lease to hold the capacity reported success")
	}

	before := len(p.destroyed)

	if err := r.Destroy(t.Context(), 11); err == nil {
		t.Error("the retry reported success without reissuing the terminate or proving the " +
			"guest was gone; the caller releases the capacity on that")
	}

	if len(p.destroyed) == before {
		t.Error("the retry did not ask the backend to stop the guest again, so nothing was " +
			"holding the obligation and nothing was acting on it either")
	}
}

// AND IT IS RECORDED AS A JOB THAT FINISHED, not as one that failed.
//
// custody's other discard path is a launch that never started, which is a
// failure — and reusing it wholesale would write "failed" into the durable
// history for every job that completed normally on an EC2 host. An investigation
// reading job_history would see a fleet where nothing ever succeeded.
func TestAnAcceptedTeardownRecordsTheJobAsDone(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Destroy(t.Context(), 11); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy: %v", err)
	}

	// A TEND WHILE IT IS STILL SHUTTING DOWN COMES FIRST, because that is the real
	// sequence and because it is load-bearing: an entry whose instance has never
	// been seen holds its absence for strayGrace before believing it, so settling
	// before any observation would test the grace rather than the outcome.
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend while the guest was shutting down: %v", err)
	}

	p.settle(provider.InstanceName(lease.ID))

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the guest stopped: %v", err)
	}

	outcome, err := a.HistoryOutcome(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("nothing was archived for a lease whose compute is gone: %v", err)
	}

	if outcome != string(alloc.PhaseDone) {
		t.Errorf("a job that ran to completion on an asynchronous backend was archived as %q, "+
			"want %q", outcome, alloc.PhaseDone)
	}
}

// An instance that will not die stays tracked.
//
// Forgetting it is how it becomes an orphan nobody can find by request id — and
// the listener above is relying on the failure to hold the lease's capacity.
func TestAnInstanceThatWillNotDieStaysTracked(t *testing.T) {
	p := &fakeProvider{
		kind:       config.ProviderDocker,
		destroyErr: errors.New("the daemon is not answering"),
	}

	a, host := newAllocatorWithHost(t)

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Destroy(t.Context(), 11); err == nil {
		t.Fatal("a failed teardown reported success")
	}

	p.destroyErr = nil

	if err := r.Destroy(t.Context(), 11); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}

	// ONE successful removal, from the retry. Zero would mean the instance was
	// forgotten after the first failure — and the give-away is that Destroy would
	// STILL have returned nil, because "nothing tracked" is its idempotent success
	// case. A test that only checked the retry's error would pass against exactly
	// the bug this exists to catch.
	if len(p.destroyed) != 1 {
		t.Errorf("the retry removed %d instances; 0 means the instance was dropped after the "+
			"first failure and became an orphan nothing can find by request id",
			len(p.destroyed))
	}
}

// dockerSpec is what the control plane sends with a launch for dockerTier.
func dockerSpec() *nodeapi.TierSpec {
	return nodeapi.TierSpecOf(dockerTier(), config.ProviderDocker)
}

func dockerTier() config.Tier {
	return config.Tier{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		Trust: config.WorkloadTrusted, RunnerGroup: "trusted",
		Workflows: []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"},
		VCPU:      2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
	}
}

type fakeJIT struct {
	setID int
	names []string

	// name overrides what GitHub calls the runner, so a test can prove billet
	// does not name the INSTANCE after it. The two are separate identities and
	// conflating them is what made an orphan unattributable.
	name string

	// jitErr fails registration, which is what makes the scale-set cache drop
	// reachable.
	jitErr error

	// describes counts scale-set resolutions, so a test can tell a cached answer
	// from a fresh one.
	describes    int
	removed      []string
	removeErr    error
	recovery     RunnerRecovery
	recoveries   []RunnerRecovery
	recoverErr   error
	recoverCalls []string
}

func (f *fakeJIT) Describe(context.Context, string, string) (*Set, []string, error) {
	f.describes++

	return &Set{ID: f.setID, Name: "billet-2vcpu"}, nil, nil
}

func (f *fakeJIT) ValidateTrustedRunnerGroup(context.Context, string, string, []string) error {
	return nil
}

// ValidatePrivatePool proves a container pool private, as a local source does
// before it mints for an untrusted docker tier (ADR-034).
func (f *fakeJIT) ValidatePrivatePool(context.Context, string, string, int) error { return nil }

func (f *fakeJIT) JITConfig(_ context.Context, _ int, name, _ string) (Registration, error) {
	f.names = append(f.names, name)

	if f.jitErr != nil {
		return nil, f.jitErr
	}

	if f.name != "" {
		return fakeRegistration{name: f.name}, nil
	}

	return fakeRegistration{name: name}, nil
}

func (f *fakeJIT) RemoveRunner(_ context.Context, _ string, _ int64, name string) error {
	f.removed = append(f.removed, name)
	return f.removeErr
}

func (*fakeJIT) EnsureRunnerRemoved(context.Context, string) error { return nil }

func (f *fakeJIT) RecoverRunner(_ context.Context, leaseID, _ string, _ int64,
	_ string,
) (RunnerRecovery, error) {
	f.recoverCalls = append(f.recoverCalls, leaseID)
	if f.recoverErr != nil {
		return "", f.recoverErr
	}
	if len(f.recoveries) > 0 {
		recovery := f.recoveries[0]
		f.recoveries = f.recoveries[1:]
		return recovery, nil
	}
	if f.recovery == "" {
		return RunnerRecoveryTracked, nil
	}
	return f.recovery, nil
}

type durableFakeJIT struct {
	*fakeJIT
	ensureErr   error
	ensureCalls []string
}

func (f *durableFakeJIT) EnsureRunnerRemoved(_ context.Context, leaseID string) error {
	f.ensureCalls = append(f.ensureCalls, leaseID)
	return f.ensureErr
}

type fakeRegistration struct{ name string }

func (f fakeRegistration) Config() string     { return "encoded-" + f.name }
func (f fakeRegistration) RunnerName() string { return f.name }
func (f fakeRegistration) ID() int64          { return 71 }

type fakeProvider struct {
	kind       config.ProviderKind
	acceptsAll bool
	launched   []provider.Spec
	destroyed  []string
	destroyErr error
	// destroyAttempts are every Destroy asked, a refused one among them.
	destroyAttempts []string

	// asyncTeardown models EC2 rather than docker: Destroy is ACCEPTED and the
	// instance keeps existing until settle is called. This is the shape an
	// unconfirmed teardown takes, and no other fake in this suite has it — every
	// one of them destroys synchronously, which is why the gap survived so long.
	asyncTeardown bool

	// live is what the backend is actually running, keyed by name. A map rather
	// than a counter because Find and List have to agree with Launch and Destroy:
	// a fake where the four drift apart proves nothing about reconciliation,
	// which exists precisely to compare one against another.
	live map[string]*provider.Instance

	// launchErr makes Launch fail. startsAnyway makes it fail AFTER recording the
	// instance — the ambiguous outcome that a failed launch cannot distinguish
	// from a clean one, and the whole reason Find exists.
	launchErr    error
	startsAnyway bool

	findErr error
	listErr error

	// cancelOnLaunch cancels the caller's context from INSIDE Launch, which is
	// what a real timeout does. Cancelling before the call instead means Bind
	// fails first and the launch path is never reached at all — the test then
	// passes because nothing happened, which is not the same as passing because
	// cleanup worked.
	cancelOnLaunch context.CancelFunc

	// findDelay widens the window inside a custody transition, so two callers
	// that are supposed to be serialized actually overlap if they are not. A race
	// whose window is nanoseconds is one the detector reports only occasionally,
	// which is the same as not testing it.
	findDelay time.Duration

	// enteredFind receives once per Find that has begun waiting, so a test can
	// synchronise on the provider actually being busy instead of on a sleep.
	enteredFind chan struct{}

	// launchDelay holds Launch open, which is the situation a slow image pull
	// produces and the one where nobody was renewing the lease.
	launchDelay time.Duration

	// enteredLaunch receives once Launch has begun waiting, so a test can act
	// while the provider is genuinely mid-launch rather than sleeping and hoping.
	enteredLaunch chan struct{}
}

type interruptingProvider struct {
	*fakeProvider
	notices chan *provider.InterruptionNotice
	acked   chan *provider.InterruptionNotice
}

func (p *interruptingProvider) NextInterruption(ctx context.Context) (*provider.InterruptionNotice, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case notice := <-p.notices:
		return notice, nil
	}
}

func (p *interruptingProvider) AcknowledgeInterruption(
	ctx context.Context, notice *provider.InterruptionNotice,
) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case p.acked <- notice:
		return nil
	}
}

func (f *fakeProvider) Kind() config.ProviderKind { return f.kind }

// Accepts mirrors a real backend: only established trust is allowed, so a test
// that forgets to classify a job sees the same refusal production would.
func (f *fakeProvider) Accepts(trust provider.TrustClass) error {
	if f.acceptsAll || trust == provider.TrustTrusted {
		return nil
	}

	return errors.New("fake: refusing work that is not established as trusted")
}

func (f *fakeProvider) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	f.launched = append(f.launched, spec)

	if f.cancelOnLaunch != nil {
		f.cancelOnLaunch()
	}

	if f.launchDelay > 0 {
		if f.enteredLaunch != nil {
			select {
			case f.enteredLaunch <- struct{}{}:
			default:
			}
		}

		select {
		case <-time.After(f.launchDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if f.launchErr != nil && !f.startsAnyway {
		return nil, f.launchErr
	}

	inst := &provider.Instance{ID: "instance-" + spec.Name, Name: spec.Name, Running: true}
	f.add(inst)

	if f.launchErr != nil {
		return nil, f.launchErr
	}

	return inst, nil
}

func (f *fakeProvider) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	// Announced BEFORE the wait, so a test can synchronise on the provider being
	// genuinely inside Find rather than sleeping and hoping the scheduler
	// obliged.
	if f.enteredFind != nil {
		select {
		case f.enteredFind <- struct{}{}:
		default:
		}
	}

	// CANCEL-AWARE. An unconditional Sleep left a goroutine parked for the full
	// delay after the test ended — an hour, in the test that models a wedged
	// daemon. Waiting on the context too means the delay ends when the caller
	// does.
	if f.findDelay > 0 {
		select {
		case <-time.After(f.findDelay):
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}

	// CONTEXT IS HONOURED, because a fake that ignores it cannot tell a caller
	// using a cancelled context from one using a fresh one — and that difference
	// is the entire subject of the cancelled-launch test.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	if f.findErr != nil {
		return nil, false, f.findErr
	}

	inst, ok := f.live[name]

	return inst, ok, nil
}

func (f *fakeProvider) List(ctx context.Context) ([]*provider.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if f.listErr != nil {
		return nil, f.listErr
	}

	var out []*provider.Instance

	for _, inst := range f.live {
		out = append(out, inst)
	}

	// Sorted so a test asserting on order is not flaky; map iteration is random
	// by design and a reconciliation bug that only appears in one ordering is
	// exactly the kind this suite should be able to reproduce.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	return out, nil
}

func (f *fakeProvider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	if err := ctx.Err(); err != nil {
		return provider.TeardownRequested, err
	}

	f.destroyAttempts = append(f.destroyAttempts, id)

	if f.destroyErr != nil {
		return provider.TeardownRequested, f.destroyErr
	}

	f.destroyed = append(f.destroyed, id)

	// AN ASYNCHRONOUS BACKEND LEAVES THE INSTANCE EXACTLY WHERE IT WAS, which is
	// the whole point of modelling one: EC2's TerminateInstances returns on
	// acceptance and the guest keeps running through `shutting-down` — a state
	// List reports as running on purpose. A fake that deleted the instance here
	// and merely returned a different enum would agree with the bug, because
	// every later observation would say "gone" no matter what the code believed.
	if f.asyncTeardown {
		return provider.TeardownRequested, nil
	}

	for name, inst := range f.live {
		if inst.ID == id {
			delete(f.live, name)
		}
	}

	return provider.TeardownStopped, nil
}

// settle is the guest finally stopping, some time after the terminate request
// was accepted. Named rather than by id, because that is what a test holds: the
// name is derived from the lease and the id is the backend's own.
//
// Only meaningful with asyncTeardown.
func (f *fakeProvider) settle(name string) { delete(f.live, name) }

// terminate leaves the provider's causal terminal record visible, as EC2 does
// for targeted DescribeInstances calls after billing and execution have ended.
func (f *fakeProvider) terminate(name string) {
	if inst, ok := f.live[name]; ok {
		inst.Running = false
		inst.Terminal = true
	}
}

// stop marks an instance finished without removing it, which is what a
// container that ran its job and exited looks like: still there, still holding
// its name and its disk, no longer doing anything.
func (f *fakeProvider) stop(name string) {
	if inst, ok := f.live[name]; ok {
		inst.Running = false
	}
}

// add records an instance as running.
func (f *fakeProvider) add(inst *provider.Instance) {
	if f.live == nil {
		f.live = make(map[string]*provider.Instance)
	}

	f.live[inst.Name] = inst
}

// newAllocatorWithHost builds an allocator over a real store with one registered
// host, because Launch BINDS the lease and Bind is where the allocator enforces
// placement — against the provider the host registered, not against a catalog.
// The host registers as docker because that is the only backend that exists.
// When a second one lands this takes the kind as a parameter again.
func newAllocatorWithHost(t *testing.T) (*alloc.Allocator, string) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return newAllocatorForTiers(t, db, dockerTier())
}

// newAllocatorWithEC2Host gives tests of remote-provider consistency a lease
// that can genuinely bind to an EC2 node. A Docker lease cannot pass the same
// provider check production relies on, and weakening that check for a test would
// make its setup contradict the behavior it claims to exercise.
func newAllocatorWithEC2Host(t *testing.T) (*alloc.Allocator, string) {
	t.Helper()

	db := openState(t)
	tier := dockerTier()
	tier.Provider = config.ProviderEC2
	tier.Image = "ami-test"

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const host = "test-ec2"
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderEC2,
		VCPU: 8, Memory: 32 * config.GiB,
		EC2Shapes: []config.EC2InstanceType{{
			Type: "test.large", VCPU: 2, Memory: 8 * config.GiB,
		}},
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, host
}

// newAllocatorForTiers builds an allocator over a chosen catalogue.
//
// The catalogue matters because the LEASE is the authority on which backends it
// may run on: the ledger snapshots that list at reserve time so a config edit
// under an in-flight lease cannot reclassify it. A test that wants the runner to
// refuse a host has to arrange the mismatch HERE — handing the runner a
// different live catalogue proves nothing, because the runner does not read it.
func newAllocatorForTiers(t *testing.T, db *state.DB, tiers ...config.Tier) (*alloc.Allocator, string) {
	t.Helper()

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB}, tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const host = "test-host"

	// THE HOST UNDER TEST RUNS DOCKER, and it is the one returned. Its name is
	// what a test hands the runner, so this is the machine whose refusals the
	// tests are about.
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderDocker,
		VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, host
}

// registerElsewhere gives the fleet a host the TIER accepts but the runner under
// test is not.
//
// Escrow chooses a machine now, so a tier no registered host can serve cannot be
// RESERVED at all — which is correct, and which makes "the runner refuses a host
// outside its lease's list" untestable unless the lease can be placed somewhere
// else first. The mismatch has to be at bind, not at reserve.
func registerElsewhere(t *testing.T, a *alloc.Allocator, kind config.ProviderKind) {
	t.Helper()

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "elsewhere", Provider: kind,
		VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("RegisterNode elsewhere: %v", err)
	}
}

// openState opens a throwaway ledger.
func openState(t *testing.T) *state.DB {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// nextRequest is atomic because these tests run in parallel: separate databases
// make duplicate request ids harmless in practice, which is exactly why such a
// race would be reported only by -race on an unlucky run.
var nextRequest atomic.Int64

// assignedLease reserves and assigns a lease, which is the state Launch expects
// to receive one in.
func assignedLease(t *testing.T, a *alloc.Allocator) *alloc.Lease {
	t.Helper()

	lease, err := a.Reserve(t.Context(), "billet-2vcpu")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	request := nextRequest.Add(1)

	if err := a.Assign(t.Context(), lease.ID, lease.Epoch, request, request); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	lease.RequestID = request

	return lease
}

// ============================================================================
// A launch error is not proof nothing started.
// ============================================================================

func TestLaunchRemovesWhatAFailedLaunchStarted(t *testing.T) {
	t.Parallel()

	// The ambiguous outcome: the backend created the instance and THEN failed to
	// report it. Nothing in the error distinguishes this from a launch that never
	// began, which is why the code has to go and look.
	p := &fakeProvider{
		kind:         config.ProviderDocker,
		launchErr:    errors.New("context deadline exceeded"),
		startsAnyway: true,
	}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err == nil {
		t.Fatal("a launch that failed reported success")
	}

	if len(p.live) != 0 {
		t.Fatalf("a failed launch left %d instance(s) running: %v", len(p.live), p.live)
	}

	if len(p.destroyed) != 1 {
		t.Fatalf("the stray was not destroyed: destroyed %v", p.destroyed)
	}
}

func TestLaunchDoesNotDestroyWhenNothingStarted(t *testing.T) {
	t.Parallel()

	// The unambiguous failure. Find answers "nothing there", and the code must
	// take that answer rather than destroying on suspicion — a Destroy issued
	// against an id that was never created is at best noise and at worst aimed at
	// something else's instance.
	p := &fakeProvider{
		kind:      config.ProviderDocker,
		launchErr: errors.New("no such image"),
	}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"}); err == nil {
		t.Fatal("a launch that failed reported success")
	}

	if len(p.destroyed) != 0 {
		t.Fatalf("destroyed something that was never started: %v", p.destroyed)
	}
}

func TestLaunchSurvivesAFailedLaunchOnACancelledContext(t *testing.T) {
	t.Parallel()

	// The usual reason a launch fails is that the caller's context ran out, and
	// cleanup that inherits that context cannot run. So the cancellation happens
	// DURING the launch, exactly as a timeout would: everything before it
	// succeeds, and only the cleanup afterwards has to cope with a dead context.
	//
	// Cancelling BEFORE the call instead — the obvious way to write this — makes
	// Bind fail first, so the launch path is never reached and the test passes
	// because nothing happened.
	ctx, cancel := context.WithCancel(t.Context())

	p := &fakeProvider{
		kind:           config.ProviderDocker,
		launchErr:      context.Canceled,
		startsAnyway:   true,
		cancelOnLaunch: cancel,
	}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(ctx, lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err == nil {
		t.Fatal("a launch on a cancelled context reported success")
	}

	// Proves the launch path was actually reached. Without this, the assertion
	// below is satisfied by a Bind that failed before anything ever started.
	if len(p.launched) != 1 {
		t.Fatal("the provider was never asked to launch; this test proved nothing")
	}

	if len(p.live) != 0 {
		t.Fatalf("a cancelled launch left an instance behind: %v", p.live)
	}
}

func TestLaunchNamesTheInstanceAfterTheLease(t *testing.T) {
	t.Parallel()

	// GitHub's runner name and billet's instance name are different things, and
	// the instance must carry billet's — it is the only thing that survives a
	// crash to say which lease the instance belongs to.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7, name: "github-picked-this"}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	want := provider.InstanceName(lease.ID)

	if got := p.launched[0].Name; got != want {
		t.Errorf("instance named %q, want %q — a name without the lease in it cannot be reconciled", got, want)
	}
}

// ============================================================================
// Reconcile: what survived a crash, and whether anything still wants it.
// ============================================================================

func TestRecoverIgnoresInstancesBilletDidNotName(t *testing.T) {
	t.Parallel()

	// Should be unreachable — the provider filters by this deployment's own label
	// — but the action here is destruction, and "should be unreachable" is not a
	// good enough reason to destroy something whose name billet did not choose.
	p := &fakeProvider{kind: config.ProviderDocker}
	p.add(&provider.Instance{ID: "someone-elses", Name: "postgres-dev"})

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if len(p.destroyed) != 0 {
		t.Fatalf("destroyed an instance billet did not name: %v", p.destroyed)
	}
}

// RECOVERY RUNS AT EVERY REGISTRATION, NOT ONLY AT START, and this process's own
// jobs are what it finds there. An instance it destroys as an orphan is one this
// process may still list as running; left there, Holding() stays true and the
// next drain waits forever on compute that is gone.
func TestRecoverForgetsTheRunningEntryOfAnInstanceItDestroys(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	inst := &provider.Instance{ID: "finished", Name: provider.InstanceName("deadbeef"), Running: true}
	p.add(inst)

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	r.mu.Lock()
	r.running[41] = inst
	r.mu.Unlock()

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !slices.Contains(p.destroyed, "finished") {
		t.Fatalf("destroyed %v; the orphan was not destroyed, so this proves nothing", p.destroyed)
	}
	if r.Holding() {
		t.Fatal("still holding an instance recovery destroyed; a drain would wait on it forever")
	}
}

// THE SWEEP IS THE SAME: an orphan it proves destroyed leaves this process's
// running set too, or no later inventory can repair it.
func TestSweepForgetsTheRunningEntryOfAnOrphanItDestroys(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	inst := &provider.Instance{ID: "orphan", Name: provider.InstanceName("0ddba11"), Running: true}
	p.add(inst)

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	r.mu.Lock()
	r.running[43] = inst
	r.mu.Unlock()

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !slices.Contains(p.destroyed, "orphan") {
		t.Fatalf("destroyed %v; the sweep did not destroy the orphan, so this proves nothing", p.destroyed)
	}
	if r.Holding() {
		t.Fatal("still holding an orphan the sweep destroyed; a drain would wait on it forever")
	}
}

// AN UNCONFIRMED TEARDOWN IS STILL COMPUTE. Only a confirmed stop removes the
// running entry, because the instance may yet be there.
func TestRecoverKeepsTheRunningEntryOfATeardownNotConfirmed(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: true}
	inst := &provider.Instance{ID: "stopping", Name: provider.InstanceName("cafef00d"), Running: true}
	p.add(inst)

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	r.mu.Lock()
	r.running[42] = inst
	r.mu.Unlock()

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !r.Holding() {
		t.Fatal("forgot an instance whose teardown was not confirmed")
	}
}

// AN INSTANCE RECOVERY ADOPTS IS CUSTODY'S, and custody is what ends it; an
// entry left in running as well would outlive custody settling.
func TestRecoverMovesAnAdoptedInstanceOutOfRunning(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	r.mu.Lock()
	_, stillRunning := r.running[lease.RequestID]
	_, inCustody := r.custody[lease.ID]
	r.mu.Unlock()

	if !inCustody {
		t.Fatal("recovery did not adopt the surviving instance into custody, so this proves nothing")
	}
	if stillRunning {
		t.Error("an adopted instance is also still listed as running; it would hold a drain after custody settles")
	}
}

func TestRecoverReportsInstancesItCouldNotDestroy(t *testing.T) {
	t.Parallel()

	// An instance that resists destruction is still holding vCPU and memory the
	// allocator has already handed back out. Returning nil here would let the
	// caller start admitting work against capacity that does not exist.
	p := &fakeProvider{kind: config.ProviderDocker, destroyErr: errors.New("daemon is not responding")}
	p.add(&provider.Instance{ID: "stuck", Name: provider.InstanceName("deadbeef")})

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); err == nil {
		t.Fatal("reported success while an instance was still holding capacity")
	}
}

// A CACHE VOLUME THAT WILL NOT GO IS NOT A REASON TO REFUSE WORK. Recovery closes
// the cache sessions of compute that is gone and leaves their discard to the
// retry loop, so a storage cluster refusing `rbd rm` cannot keep the node from
// registering, as it did for thirty-five minutes on 2026-09-25.
func TestRecoverDoesNotWaitOnADiscardTheStoreRefuses(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{discardFailures: 100}
	cache, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	credentials, err := cache.Prepare("billet-gone", provider.TrustTrusted)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if response := cacheRequest(t, cache, credentials.Token, "/v1/volumes", map[string]any{
		"key": "acme/api/npm", "size_bytes": int64(1 << 30),
	}); response.Code != http.StatusCreated {
		t.Fatalf("attach status = %d: %s", response.Code, response.Body.String())
	}

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil, WithCacheService(cache))

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover refused work over a cache volume: %v", err)
	}
	if storage.discarded != 0 {
		t.Errorf("Recover discarded %d volumes in line; the discard belongs to the retry loop",
			storage.discarded)
	}
	if err := cache.RetryClosed(t.Context()); err == nil {
		t.Error("RetryClosed reported success while the store refused the discard")
	}
}

// stuckDiscardStore blocks every discard until released and says when one has
// begun, the shape of a storage cluster that does not answer `rbd rm`.
type stuckDiscardStore struct {
	*fakeCacheStore

	entered chan struct{}
	release chan struct{}
}

func (s *stuckDiscardStore) Discard(ctx context.Context, volume storecontract.Volume) error {
	s.entered <- struct{}{}
	<-s.release

	return s.fakeCacheStore.Discard(ctx, volume)
}

// NOR ON A DISCARD STILL IN PROGRESS. RetryClosed holds a closed session for as
// long as storage takes; recovery and a second close of that session must not
// queue behind it.
func TestRecoverDoesNotWaitBehindADiscardInProgress(t *testing.T) {
	t.Parallel()

	storage := &stuckDiscardStore{fakeCacheStore: &fakeCacheStore{},
		entered: make(chan struct{}, 1), release: make(chan struct{})}
	cache, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	credentials, err := cache.Prepare("billet-gone", provider.TrustTrusted)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if response := cacheRequest(t, cache, credentials.Token, "/v1/volumes", map[string]any{
		"key": "acme/api/npm", "size_bytes": int64(1 << 30),
	}); response.Code != http.StatusCreated {
		t.Fatalf("attach status = %d: %s", response.Code, response.Body.String())
	}
	if err := cache.Close(t.Context(), "billet-gone"); err != nil {
		t.Fatalf("Close: %v", err)
	}

	retried := make(chan error, 1)
	go func() { retried <- cache.RetryClosed(t.Context()) }()
	<-storage.entered
	t.Cleanup(func() {
		close(storage.release)
		<-retried
	})

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil, WithCacheService(cache))

	recovered := make(chan error, 1)
	go func() { recovered <- r.Recover(t.Context()) }()

	select {
	case err := <-recovered:
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recover waited behind a discard the store has not answered")
	}

	closed := make(chan error, 1)
	go func() { closed <- cache.Close(t.Context(), "billet-gone") }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("second Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("closing an already closed session waited behind its discard")
	}
}

func TestRecoverReportsAProviderThatCannotBeEnumerated(t *testing.T) {
	t.Parallel()

	// Not knowing what is running is not the same as nothing running, and
	// treating it as the latter is how a restart over-commits the host.
	p := &fakeProvider{kind: config.ProviderDocker, listErr: errors.New("docker daemon is not running")}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); err == nil {
		t.Fatal("an unreadable provider was treated as an empty one")
	}
}

// ============================================================================
// Sweep: the steady-state pass, which is what makes a failed cleanup temporary.
// ============================================================================

func TestSweepKeepsAnInstanceWhoseLeaseIsLaunching(t *testing.T) {
	t.Parallel()

	// The one that matters most: a sweep that destroys live work is far worse
	// than one that misses an orphan, and this runs on a timer beside every
	// running job.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(p.live) != 1 {
		t.Fatalf("the sweep destroyed a job that is starting normally: %v", p.live)
	}
}

func TestSweepDestroysAnInstanceWhoseLeaseIsTerminal(t *testing.T) {
	t.Parallel()

	// The case the sweep exists for: a lease that has finished while its
	// container did not. It is named for what it stages — a terminal lease — and
	// not for the reaper, which no longer terminalizes a lease with compute
	// behind it. That one is quarantined and adopted; see
	// TestQuarantinedComputeIsAdoptedRatherThanDestroyed.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(p.live) != 0 {
		t.Fatalf("the orphan survived the sweep: %v", p.live)
	}
}

func TestSweepDestroysAnInstanceWhoseLeaseNeverLaunched(t *testing.T) {
	t.Parallel()

	// A lease in the capacity or assigned phase authorises no compute: the launch
	// path binds and advances to launching BEFORE asking the provider for
	// anything. So an instance carrying such a lease's id is an orphan, and the
	// looser "not terminal" predicate this replaced would have spared it forever.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)

	lease := assignedLease(t, a)

	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, host); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	// Bound and assigned, but never advanced to launching.
	p.add(&provider.Instance{ID: "ghost", Name: provider.InstanceName(lease.ID)})

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(p.live) != 0 {
		t.Fatalf("spared an instance whose lease never reached launching: %v", p.live)
	}
}

func TestASweepHoldsAnInstanceTheLedgerChargesToAnotherNode(t *testing.T) {
	t.Parallel()

	// A LEASE OPEN ON ANOTHER NODE IS THAT NODE'S JOB, and an instance of it listed
	// here is what a host lists when it ran under that name (#1081): the same machine
	// registered anew, its provider still holding its old name's work. So the sweep
	// holds it, and says so, rather than end a job GitHub will not run again; and once
	// the ledger charges it to no one, the next sweep destroys it as the orphan it is.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: "other-host", Provider: config.ProviderDocker, VCPU: testNodeVCPU, Memory: testNodeMemory}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	lease := assignedLease(t, a)

	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, "other-host"); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	if err := a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	p.add(&provider.Instance{ID: "stray", Name: provider.InstanceName(lease.ID), Running: true})

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	err := r.Sweep(t.Context())
	if !errors.Is(err, alloc.ErrChargedElsewhere) || !strings.Contains(err.Error(), "1 orphaned instance(s) held") {
		t.Fatalf("a sweep listing another node's job answered %v, want it held and counted", err)
	}

	if len(p.live) != 1 || len(p.destroyAttempts) != 0 {
		t.Fatalf("the sweep destroyed another node's job: live %v, destroys asked %v", p.live, p.destroyAttempts)
	}

	// ITS JOB ENDS ON THE NODE IT BELONGS TO, and the ledger charges the instance to no
	// one: the next sweep's list is accepted, and the orphan goes.
	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("read the lease: %v", err)
	}

	if err := a.Release(t.Context(), lease.ID, current.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep once the job ended: %v", err)
	}

	if len(p.live) != 0 {
		t.Fatalf("an orphan the ledger charges to no one survived the sweep: %v", p.live)
	}
}

func TestRecoverReleasesTheLeaseOfATrueOrphan(t *testing.T) {
	t.Parallel()

	// Capacity has to come back with the container. Leaving the lease for the
	// reaper holds its vCPU and memory for a full TTL after the compute they were
	// paying for is gone — a self-inflicted shortfall on every restart.
	//
	// "True orphan" means the container is not running, so there is no job to
	// protect: an instance that IS running with an open lease is adopted instead,
	// which is the subject of custody_test.go.
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	p.stop(provider.InstanceName(lease.ID))

	before, err := a.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}

	if before.Leases == 0 {
		t.Fatal("the lease was not open before recovery, so this proves nothing")
	}

	restarted := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	after, err := a.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}

	if after.Leases != 0 || after.VCPU != 0 {
		t.Errorf("capacity stayed held after the compute was destroyed: %d leases, %d vCPU",
			after.Leases, after.VCPU)
	}
}

// A failed registration drops the cached scale-set id.
//
// The id is resolved once per tier and reused. If the scale set was deleted and
// recreated — a teardown, then another control plane — every later launch would
// keep targeting an id that no longer exists, and the only symptom is a tier
// that silently stops working. Clearing it makes the NEXT job re-resolve.
//
// The failed job is NOT retried here: registration has an ambiguous-success case
// of its own, and a blind retry is how one job becomes two runners.
func TestAFailedRegistrationDropsTheCachedScaleSet(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	jit := &fakeJIT{setID: 7}
	r := New(a, host, jit, p, nil)

	// A first launch resolves and caches the id.
	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 1, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if jit.describes != 1 {
		t.Fatalf("resolved the scale set %d times for the first launch", jit.describes)
	}

	// A second one uses the cache rather than asking again.
	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 2, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if jit.describes != 1 {
		t.Errorf("re-resolved a cached scale set; %d calls", jit.describes)
	}

	// Now registration fails.
	jit.jitErr = errors.New("scale set not found")

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 3, Event: "push"}); err == nil {
		t.Fatal("a launch whose registration failed reported success")
	}

	jit.jitErr = nil

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 4, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if jit.describes != 2 {
		t.Errorf("kept using a scale-set id that had just failed; %d resolutions", jit.describes)
	}
}

// A host running the tier's FALLBACK backend runs the job.
//
// The node had its own equality check against the single `provider:` field,
// which is empty whenever `providers:` is used — so every legitimate fallback
// was refused one layer below the allocator that had just permitted it. Two
// checks of the same rule, and only one of them updated, is the shape of bug
// that survives a green test suite.
func TestAHostRunningTheFallbackBackendIsAccepted(t *testing.T) {
	t.Parallel()

	// The tier prefers firecracker; this host runs docker, which is second on the
	// list.
	// The lease is reserved for [firecracker, docker]; this host runs docker,
	// which is second on the list.
	tier := dockerTier()
	tier.Provider = ""
	tier.Providers = []config.ProviderKind{config.ProviderFirecracker, config.ProviderDocker}

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorForTiers(t, openState(t), tier)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("a host running the lease's fallback backend refused the job: %v", err)
	}

	if len(p.launched) != 1 {
		t.Fatal("nothing was started on the fallback host")
	}
}

// A host running a backend the tier never named is still refused.
func TestAHostOutsideTheTiersListIsRefused(t *testing.T) {
	t.Parallel()

	tier := dockerTier()
	tier.Provider = ""
	tier.Providers = []config.ProviderKind{config.ProviderFirecracker, config.ProviderEC2}

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorForTiers(t, openState(t), tier)
	registerElsewhere(t, a, config.ProviderFirecracker)

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	err := r.Launch(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"})
	if err == nil {
		t.Fatal("ran a job on a backend its lease never named")
	}

	if len(p.launched) != 0 {
		t.Fatal("started something before refusing")
	}
}

// THE LEASE OUTRANKS THE CATALOGUE.
//
// The ledger snapshots a tier's acceptable backends at reserve time so an
// operator editing the config cannot reclassify work that is already in flight.
// The runner used to check the LIVE catalogue instead, which contradicted that
// from both directions: remove a provider and it refused a lease the ledger
// still permitted, so the listener released it and GitHub had to reassign the
// job; add one and it waved through a lease Bind would refuse.
//
// Two authorities for one fact is the bug. This pins which one wins.
func TestTheLeaseOutranksALaterCatalogueEdit(t *testing.T) {
	t.Parallel()

	// Reserved when the tier still accepted docker.
	reserved := dockerTier()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorForTiers(t, openState(t), reserved)
	lease := assignedLease(t, a)

	// The operator then edits the config to drop docker and restarts. The runner
	// gets the NEW catalogue; the lease still carries the old list.
	edited := dockerTier()
	edited.Provider = ""
	edited.Providers = []config.ProviderKind{config.ProviderFirecracker}

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("a catalogue edit reclassified a lease that was already placed, so the "+
			"listener will release it and GitHub must reassign the job: %v", err)
	}

	if len(p.launched) != 1 {
		t.Error("the job did not start")
	}
}

// THE SIZE COMES FROM THE LEASE, not the live catalogue.
//
// The ledger escrowed a lease's vCPU and memory when it was reserved and is
// still accounting for those numbers. Reading the tier meant a label edited from
// 2 vCPU to 16 started a 16-vCPU guest against 2 vCPU of reservation — and
// enough of those physically over-commit the machine while every ledger total
// still balances, which is the worst shape a capacity bug can take.
//
// The same two-authorities defect as the provider list, one field over.
func TestLaunchSizesTheGuestFromTheLeaseNotTheCatalogue(t *testing.T) {
	t.Parallel()

	// Reserved small.
	small := dockerTier()
	small.VCPU = 2
	small.Memory = 4 * config.GiB

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorForTiers(t, openState(t), small)
	lease := assignedLease(t, a)

	// The operator then edits the label to be much bigger and restarts.
	big := small
	big.VCPU = 16
	big.Memory = 64 * config.GiB

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if len(p.launched) != 1 {
		t.Fatal("nothing was started")
	}

	spec := p.launched[0]

	if spec.VCPU != 2 {
		t.Errorf("started a %d vCPU guest against a 2 vCPU reservation; the host is now "+
			"over-committed and the ledger still balances", spec.VCPU)
	}

	if spec.Memory != 4*config.GiB {
		t.Errorf("started a %s guest against a 4GiB reservation", spec.Memory)
	}
}

// A JOB WHOSE LISTENER DIED IS NOT AN ORPHAN.
//
// The reaper quarantines a lease whose holder stopped heartbeating, and the
// whole reason its capacity stays charged is that a container may still be
// running for it. But the set the node reads to tell "something is waiting for
// this" is the LAUNCHED set, which does not include quarantine — so a live job
// looked like an orphan to both recovery and the sweep, and was destroyed.
//
// GitHub does not requeue a job a runner has already started, so that is a
// failed build for a machine that was working correctly.
func TestQuarantinedComputeIsAdoptedRatherThanDestroyed(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	// THE REAL REAPER, on a lease that has genuinely aged out. Staging the phase
	// by hand would prove nothing about the path this is protecting.
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(p.live) != 1 {
		t.Fatalf("the sweep destroyed a job whose listener had died; GitHub does not requeue "+
			"one a runner has already started, so that build is lost: %v", p.live)
	}

	// AND IT IS HELD, not merely spared: custody renews the lease and releases it
	// when the container exits. Sparing it without adopting it would leave the
	// capacity charged with nothing left to resolve it.
	if got := len(r.heldLeases()); got != 1 {
		t.Errorf("%d instances are in custody; a spared container nothing is holding is a "+
			"lease that can never be resolved", got)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend at the current quarantine epoch: %v", err)
	}
	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil || current.Phase != alloc.PhaseQuarantine {
		t.Fatalf("tended lease = %+v, err %v", current, err)
	}
}

// AND RECOVERY DOES NOT DESTROY IT EITHER, which is the same defect reached by
// the other path: a node that restarts while the job is still running.
func TestRecoveryAdoptsQuarantinedCompute(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	// A FRESH RUNNER over the same provider: the process restarted, and its maps
	// are empty.
	jit := &fakeJIT{setID: 7}
	restarted := New(a, host, jit, p, nil)

	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if len(p.live) != 1 {
		t.Fatalf("recovery destroyed a running job whose lease was quarantined: %v", p.live)
	}

	if got := len(restarted.heldLeases()); got != 1 {
		t.Errorf("recovery spared %d instances without taking custody of them", got)
	}
	if len(jit.recoverCalls) != 1 || jit.recoverCalls[0] != lease.ID {
		t.Fatalf("startup runner recovery calls = %v, want [%s]", jit.recoverCalls, lease.ID)
	}
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend at the current quarantine epoch: %v", err)
	}
	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil || current.Phase != alloc.PhaseQuarantine {
		t.Fatalf("tended lease = %+v, err %v", current, err)
	}
}

func TestRecoveryRetiresIdleLegacyQuarantinedCompute(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	jit := &fakeJIT{setID: 7, recovery: RunnerRecoveryRetired}
	restarted := New(a, host, jit, p, nil)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(jit.recoverCalls) != 1 || jit.recoverCalls[0] != lease.ID {
		t.Fatalf("startup runner recovery calls = %v, want [%s]", jit.recoverCalls, lease.ID)
	}
	if len(p.live) != 1 || len(restarted.heldLeases()) != 1 {
		t.Fatalf("startup did not take custody before cleanup: live %v held %v",
			p.live, restarted.heldLeases())
	}

	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if len(p.live) != 0 {
		t.Fatalf("idle legacy runner left compute running: %v", p.live)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("idle legacy runner still holds capacity: %v", err)
	}
}

func TestRecoveryPreservesBusyLegacyQuarantinedComputeUntilGitHubRetiresIt(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	jit := &fakeJIT{setID: 7, recoveries: []RunnerRecovery{
		RunnerRecoveryBusy, RunnerRecoveryRetired,
	}}
	restarted := New(a, host, jit, p, nil)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(p.live) != 1 || len(restarted.heldLeases()) != 1 {
		t.Fatalf("busy startup recovery changed compute or custody: live %v held %v",
			p.live, restarted.heldLeases())
	}
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after GitHub retirement: %v", err)
	}
	if len(p.live) != 0 {
		t.Fatalf("retired startup runner remained running: %v", p.live)
	}
}

func TestRecoveryGitHubFailureLeavesLegacyQuarantineUntouched(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	restarted := New(a, host, &fakeJIT{setID: 7, recoverErr: errors.New("github unavailable")}, p, nil)
	if err := restarted.Recover(t.Context()); err == nil {
		t.Fatal("Recover succeeded without runner identity evidence")
	}
	if len(p.live) != 1 || len(restarted.heldLeases()) != 0 {
		t.Fatalf("failed startup recovery changed compute or custody: live %v held %v",
			p.live, restarted.heldLeases())
	}
	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil || current.Phase != alloc.PhaseQuarantine {
		t.Fatalf("failed startup recovery changed quarantine: lease %+v, err %v", current, err)
	}
}

func TestCustodyDeadlineDeregistersRecoveredBusyRunnerBeforeCompute(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	frozen := time.Now()
	jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7, recovery: RunnerRecoveryBusy}}
	restarted := New(a, host, jit, p, nil, WithMaxCustody(time.Hour))
	restarted.now = func() time.Time { return frozen }
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	restarted.now = func() time.Time { return frozen.Add(2 * time.Hour) }
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if !slices.Equal(jit.ensureCalls, []string{lease.ID}) {
		t.Fatalf("deadline registration cleanup calls = %v, want [%s]", jit.ensureCalls, lease.ID)
	}
	if len(p.live) != 0 {
		t.Fatalf("deadline left compute running after deregistration: %v", p.live)
	}
}

func TestRecoveredIdleLegacyRunnerIsRetiredBeforeCompute(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	jit := &fakeJIT{setID: 7, recovery: RunnerRecoveryRetired}
	r := New(a, host, jit, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if len(p.live) != 0 {
		t.Fatalf("retired legacy runner left compute running: %v", p.live)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("retired legacy runner still holds capacity: %v", err)
	}
	if got := archivedOutcome(t, a, lease.ID); got != string(alloc.PhaseFailed) {
		t.Fatalf("retired legacy runner outcome = %q, want failed", got)
	}
	// AND THE HISTORY SAYS WHY. The outcome lived in this process's custody
	// entry; the reason is what survives it and what the report reads.
	if got, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil ||
		got != alloc.RunnerRetiredReason {
		t.Fatalf("retired legacy runner reason = %q err=%v, want %q", got, err, alloc.RunnerRetiredReason)
	}
}

func TestRecoveredBusyLegacyRunnerIsRecheckedUntilItExits(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	jit := &fakeJIT{setID: 7, recoveries: []RunnerRecovery{
		RunnerRecoveryBusy, RunnerRecoveryBusy, RunnerRecoveryRetired,
	}}
	r := New(a, host, jit, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend while busy: %v", err)
	}
	if len(p.live) != 1 {
		t.Fatalf("busy legacy runner was destroyed: %v", p.live)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after retirement: %v", err)
	}
	if len(p.live) != 0 {
		t.Fatalf("retired legacy runner remained running: %v", p.live)
	}
	if len(jit.recoverCalls) != 3 {
		t.Fatalf("runner recovery calls = %v, want initial plus two rechecks", jit.recoverCalls)
	}

	// THE OUTCOME FLIPPED IN THE SAME TEND THAT SETTLED THE LEASE, so the reason
	// has to reach the ledger between the flip and the provider — a write left
	// for the next tend is a write that never happens.
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("retired busy runner still holds capacity: %v", err)
	}
	if got, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil ||
		got != alloc.RunnerRetiredReason {
		t.Fatalf("retired busy runner reason = %q err=%v, want %q", got, err, alloc.RunnerRetiredReason)
	}
}

// A FAILED HOLD RECORDS ITS REASON EVEN WHEN THE EPOCH IT LEARNS OF IS A
// QUARANTINE'S.
//
// The reaper can quarantine a held lease before its holder reports the hold —
// a slow first tend, a plane that was down. The holder's heartbeat is then
// fenced, it re-adopts the lease at the new epoch without a renewal having
// landed, and the same tend can prove the compute gone and settle the lease.
// A reason write keyed on the renewal would be skipped on exactly that path,
// and the history would carry a failure a restart could read as `done`.
func TestAFailedHoldRecordsItsReasonWhenReadoptedFromQuarantine(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{
		kind: config.ProviderDocker, launchErr: errors.New("lost launch response"),
		startsAnyway: true, asyncTeardown: true,
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	// A launch that failed after starting something, whose cleanup the backend
	// did not confirm: held as a failure, and not yet reported.
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 19, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}

	// THE REAPER GETS THERE FIRST.
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if current, err := a.Lease(t.Context(), lease.ID); err != nil || current.Phase != alloc.PhaseQuarantine {
		t.Fatalf("lease after reap = %+v err=%v, want quarantine", current, err)
	}

	// The compute goes, so the tend that re-adopts the quarantine also settles.
	p.settle(name)

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the re-adopted failed hold is still open: %v", err)
	}
	if got := archivedOutcome(t, a, lease.ID); got != string(alloc.PhaseFailed) {
		t.Fatalf("outcome = %q, want failed", got)
	}
	if got, err := a.HistoryFailureReason(t.Context(), lease.ID); err != nil ||
		got != alloc.LaunchFailedReason {
		t.Fatalf("reason = %q err=%v, want %q recorded at the quarantine's epoch", got, err,
			alloc.LaunchFailedReason)
	}
}

func TestLegacyRunnerRecoveryFailureKeepsQuarantineCharged(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	jit := &fakeJIT{setID: 7, recoverErr: errors.New("github unavailable")}
	r := New(a, host, jit, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep reports individual adoption failures through its logger: %v", err)
	}
	if len(p.live) != 1 || len(r.heldLeases()) != 0 {
		t.Fatalf("ambiguous recovery changed compute or custody: live %v held %v", p.live, r.heldLeases())
	}
	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil || current.Phase != alloc.PhaseQuarantine {
		t.Fatalf("ambiguous recovery released quarantine: lease %+v, err %v", current, err)
	}
}

func TestFailedQuarantineRetainsItsPhaseUntilTeardown(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := a.MarkFailure(t.Context(), lease.ID, lease.Epoch, "operator recovery"); err != nil {
		t.Fatalf("MarkFailure: %v", err)
	}
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend must not transition quarantine to teardown: %v", err)
	}
	if len(p.live) != 0 {
		t.Fatalf("failed quarantine left compute running: %v", p.live)
	}
	if got := archivedOutcome(t, a, lease.ID); got != string(alloc.PhaseFailed) {
		t.Fatalf("failed quarantine outcome = %q, want failed", got)
	}
}

// COMPUTE ALREADY IN CUSTODY SURVIVES ITS LEASE BEING QUARANTINED.
//
// This is the case the other quarantine tests do not reach, and it is the one
// where the two mechanisms meet. The node took custody of a launch whose result
// was lost — so it holds the lease at some epoch. Heartbeats then fail for
// longer than the TTL while the container keeps running, the reaper quarantines
// the lease and BUMPS ITS EPOCH, and the node's next heartbeat is fenced.
//
// Reading that fence as "the lease is gone" destroyed the job: quarantine is the
// one fence that means the opposite — capacity still charged, nobody else
// holding it, and the container is exactly what the quarantine is protecting.
func TestCustodySurvivesItsLeaseBeingQuarantined(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	// The launch's result was lost, so the node holds it at the CURRENT epoch.
	live, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}

	if err := r.AssumeCustody(t.Context(), live, 11); err != nil {
		t.Fatalf("AssumeCustody: %v", err)
	}

	// Nothing heartbeats for a TTL, and the reaper quarantines it — bumping the
	// epoch out from under the custody entry.
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	if len(p.live) != 1 {
		t.Fatalf("custody destroyed a running job because its lease had been quarantined "+
			"under it; that is the one fence which means the job must be KEPT: %v", p.live)
	}

	// AND IT IS STILL HELD, at the new epoch — so the next tick renews rather
	// than being fenced again forever.
	if got := len(r.heldLeases()); got != 1 {
		t.Fatalf("the entry was dropped from custody, so nothing renews the lease it is "+
			"holding: %d", got)
	}

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("second Tend: %v", err)
	}

	if len(p.live) != 1 {
		t.Errorf("the job survived one tick and not the next: %v", p.live)
	}
}

// A successful Launch result is not the same as a provider inventory sighting.
//
// EC2 can return an instance id before DescribeInstances can see it. If the
// launch report is then lost, the faster custody cadence must not read that first
// stale absence as proof and release capacity under the instance about to appear.
func TestAssumeCustodyKeepsCapacityAcrossAFirstAbsentInventory(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderEC2}
	a, host := newAllocatorWithEC2Host(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 27, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	live, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if err := r.AssumeCustody(t.Context(), live, 27); err != nil {
		t.Fatalf("AssumeCustody: %v", err)
	}

	name := provider.InstanceName(lease.ID)
	inst := p.live[name]
	delete(p.live, name)

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the stale absence: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); err != nil {
		t.Fatalf("the first inventory miss released the lost-result launch: %v", err)
	}

	p.add(inst)
}

// A host provider returns from Launch only after its local runtime created the
// compute. That causal result is enough to trust its first later absence; the
// remote consistency grace must not stall a local handoff or drain.
func TestAssumeCustodyTrustsAHostLaunchBeforeItsFirstAbsence(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 29, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	live, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if err := r.AssumeCustody(t.Context(), live, 29); err != nil {
		t.Fatalf("AssumeCustody: %v", err)
	}
	p.settle(provider.InstanceName(lease.ID))

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the host compute disappeared: %v", err)
	}
	if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the host launch waited through a remote consistency grace: %v", err)
	}
}

// A HOST RUNNING NOTHING SAYS SO, EVERY SWEEP.
//
// Quarantine happens on the REAPER's clock, not the node's. A control plane that
// restarts sees its nodes re-register within seconds — before the leases they
// were holding have expired — so the inventory that arrives with a registration
// is taken BEFORE the quarantine it would resolve, and nothing looked again.
//
// The capacity of a job that finished during the outage was then held until an
// operator ran `billet leases release --force`. Every plane restart permanently
// shrank the fleet by its already-finished in-flight leases, and the early
// return for "this host is running nothing" is what made the case unreachable —
// a host running nothing is exactly the one whose capacity should come back.
func TestASweepReportsAnEmptyInventory(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	// The job finishes and its container goes, while the control plane is not
	// watching.
	running, err := p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	for _, inst := range running {
		if _, err := p.Destroy(t.Context(), inst.ID); err != nil {
			t.Fatalf("destroy: %v", err)
		}
	}

	// The lease ages out and is quarantined, AFTER any registration this node
	// would have made.
	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	if err := a.AgeQuarantineForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("age: %v", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	held, err := a.Quarantined(t.Context())
	if err != nil {
		t.Fatalf("Quarantined: %v", err)
	}

	if len(held) != 0 {
		t.Errorf("%d lease(s) still hold capacity for compute this host says it is not "+
			"running; nothing else will ever ask again: %+v", len(held), held)
	}
}

// A REMOVAL THE CONTROL PLANE REFUSES IS RETRIED, WHATEVER THE REFUSAL SAYS
// ABOUT THE LEASE. "Not found" is not "withdrawn": the registration may
// still be one GitHub routes work to, and destroying the guest on that
// answer would strand a routable runner. The wire's job is to perform the
// removal for a superseded process whose lease has ended; the node's job is
// to insist on it.
func TestARegistrationRemovalTheLedgerRefusesIsRetriedBeforeCompute(t *testing.T) {
	p := &fakeProvider{
		kind: config.ProviderDocker, launchErr: errors.New("lost launch response"),
		startsAnyway: true,
	}
	a, host := newAllocatorWithHost(t)
	first := New(a, host, &fakeJIT{setID: 7, removeErr: errors.New("github unavailable")}, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := first.Launch(t.Context(), lease, dockerSpec(), Job{
		RequestID: lease.RequestID, Event: "push",
	}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want ErrCustody", err)
	}

	restartedJIT := &durableFakeJIT{
		fakeJIT:   &fakeJIT{setID: 7},
		ensureErr: fmt.Errorf("%w: lease %s is no longer open", alloc.ErrLeaseNotFound, lease.ID),
	}
	restarted := New(a, host, restartedJIT, p, nil)
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// The job is reported finished; the removal is refused as not found.
	if err := restarted.Destroy(t.Context(), lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy while the removal is refused = %v, want ErrCustody", err)
	}
	if len(p.destroyed) != 0 || p.live[name] == nil {
		t.Fatalf("compute was touched on a refused removal: destroyed %v live %+v",
			p.destroyed, p.live)
	}
	if !restarted.heldLeases()[lease.ID] {
		t.Fatal("custody let go of a lease whose registration was never withdrawn")
	}

	// The control plane performs the removal; the entry finishes.
	restartedJIT.ensureErr = nil
	if err := restarted.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the removal went through: %v", err)
	}
	if !slices.Equal(restartedJIT.ensureCalls, []string{lease.ID, lease.ID}) || len(p.destroyed) != 1 {
		t.Fatalf("recovered order: removals %v destroys %v", restartedJIT.ensureCalls, p.destroyed)
	}
}

// purgingProvider defers deletions to a purge and counts the purges it ran.
type purgingProvider struct {
	*fakeProvider

	calls atomic.Int32
	// inherited records whether a purge ran under a context that was cancelled
	// or carried a deadline, which would be the sweep's.
	inherited atomic.Bool
}

func (p *purgingProvider) PurgeDiscarded(ctx context.Context) (int, error) {
	p.calls.Add(1)

	if _, has := ctx.Deadline(); has || ctx.Err() != nil {
		p.inherited.Store(true)
	}

	return 1, nil
}

// A SWEEP HANDS THE PURGE TO THE BACKGROUND AND NEVER STARTS TWO.
//
// Deleting a large root disk takes minutes and the sweep holds the node's one
// command slot, so the purge is handed off rather than run; a sweep that finds
// one still pending hands off no second. The hand-off is captured here, so
// whether a second one was started is a fact rather than a race with a goroutine.
func TestSweepHandsOffOnePurgeOfDiscardedStorage(t *testing.T) {
	t.Parallel()

	p := &purgingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	var pending []func()

	r.spawn = func(f func()) { pending = append(pending, f) }

	// A SWEEP'S CONTEXT ENDS WITH THE SWEEP, long before a purge does.
	sweepCtx, endSweep := context.WithTimeout(t.Context(), time.Hour)

	for range 2 {
		if err := r.Sweep(sweepCtx); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
	}

	endSweep()

	if len(pending) != 1 {
		t.Fatalf("two sweeps handed off %d purges while the first was pending, want 1", len(pending))
	}

	if p.calls.Load() != 0 {
		t.Fatal("the sweep ran the purge itself instead of handing it off")
	}

	pending[0]()

	if p.calls.Load() != 1 {
		t.Fatalf("the handed-off purge did not run: %d", p.calls.Load())
	}

	if p.inherited.Load() {
		t.Error("the purge ran under the sweep's cancellation or deadline, so it would end with the sweep")
	}

	// Finished, so the next sweep hands off another.
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(pending) != 2 {
		t.Errorf("a sweep after the purge finished handed off %d in all, want 2", len(pending))
	}
}

// A LAUNCH CARRIES ITS TIER'S ARCHITECTURE TO THE PROVIDER, which holds the launch
// to it: EC2 refuses an AMI of the other one and buys only shapes of it (ADR-022).
func TestALaunchCarriesItsTiersArchitecture(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	tier := dockerSpec()
	tier.Arch = config.ArchARM64

	if err := r.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if len(p.launched) != 1 || p.launched[0].Arch != config.ArchARM64 {
		t.Fatalf("launched %+v, want one launch of arm64", p.launched)
	}
}

// dialingProvider is a provider that reaches a guest's ports.
type dialingProvider struct {
	*fakeProvider

	err      error
	instance string
	port     int
}

func (p *dialingProvider) DialGuest(_ context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	p.instance, p.port = instance, port
	if p.err != nil {
		return nil, p.err
	}

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

// A TERMINAL IS OPENED THROUGH THE PROVIDER, ON THE LEASE'S OWN INSTANCE AND THE SERVER'S PORT, and
// what comes back says which of three things happened: nothing listening, no way to reach one on
// this backend, or a failure that says nothing of the guest.
func TestATerminalIsOpenedThroughTheProvider(t *testing.T) {
	a, host := newAllocatorWithHost(t)

	dialer := &dialingProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}}
	r := New(a, host, &fakeJIT{setID: 7}, dialer, nil)

	stream, err := r.OpenGuestTerminal(t.Context(), "lease-1")
	if err != nil {
		t.Fatalf("OpenGuestTerminal: %v", err)
	}
	_ = stream.Close()

	if dialer.instance != provider.InstanceName("lease-1") || dialer.port != guestattach.Port {
		t.Errorf("dialled %s port %d", dialer.instance, dialer.port)
	}

	dialer.err = fmt.Errorf("firecracker: x: %w", provider.ErrNoGuestListener)
	if _, err := r.OpenGuestTerminal(t.Context(), "lease-1"); err == nil ||
		!strings.Contains(err.Error(), "nothing in this job's VM is serving a terminal") {
		t.Errorf("nothing listening: %v", err)
	}

	dialer.err = errors.New("the socket is gone")
	if _, err := r.OpenGuestTerminal(t.Context(), "lease-1"); err == nil ||
		strings.Contains(err.Error(), "serving a terminal") {
		t.Errorf("a failure reaching it: %v", err)
	}

	other := New(a, host, &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderDocker}, nil)
	if _, err := other.OpenGuestTerminal(t.Context(), "lease-1"); err == nil {
		t.Error("a backend that cannot reach a guest opened a terminal")
	}
}

// ONLY A TIER THAT MAY BE ATTACHED TO ASKS THE GUEST TO SERVE ONE, and the hold reaches it to say.
func TestATiersAttachWordReachesTheProvider(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	tier := dockerSpec()
	tier.Attach, tier.HoldOnFailure = true, "5m0s"

	if err := r.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11, RunID: 101}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if !p.launched[0].GuestAttach || p.launched[0].GuestHold != "5m0s" {
		t.Errorf("the tier's word became %t, %q", p.launched[0].GuestAttach, p.launched[0].GuestHold)
	}
}

// THE SSH GATEWAY REACHES THE PROVIDER only for a guest that serves a terminal and only in a
// gateway's shape (#744): it lands in the guest's metadata and a line of its log.
func TestATiersSSHGatewayReachesTheProviderOnlyBesideATerminal(t *testing.T) {
	const key = "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"

	gateway := &nodeapi.SSHAttachSpec{Host: "ci.example.com", Port: 2222, HostKey: key}

	for name, tc := range map[string]struct {
		attach bool
		ssh    *nodeapi.SSHAttachSpec
		want   *provider.GuestSSH
	}{
		"beside a terminal": {true, gateway, &provider.GuestSSH{Host: "ci.example.com", Port: 2222, HostKey: key}},
		"no terminal":       {false, gateway, nil},
		"no gateway":        {true, nil, nil},
		"not a gateway's shape": {true, &nodeapi.SSHAttachSpec{Host: "ci.example.com\nx", Port: 2222, HostKey: key},
			nil},
	} {
		p := &fakeProvider{kind: config.ProviderDocker}
		a, host := newAllocatorWithHost(t)
		r := New(a, host, &fakeJIT{setID: 7}, p, nil)

		tier := dockerSpec()
		tier.Attach, tier.SSH = tc.attach, tc.ssh

		if err := r.Launch(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11, RunID: 101}); err != nil {
			t.Fatalf("%s: Launch: %v", name, err)
		}

		got := p.launched[0].GuestSSH
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%s: the provider was given %+v, want %+v", name, got, tc.want)
		}
	}
}
