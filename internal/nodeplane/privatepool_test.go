package nodeplane_test

import (
	"errors"
	"log/slog"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeplane"
)

// AN UNTRUSTED DOCKER TIER'S REGISTRATION IS MINTED ONLY FOR A POOL PROVED
// PRIVATE, asked again at every mint and about the scale set the runner joins
// (ADR-034): a mint while GitHub proves the pool private succeeds, and the next
// one, after an owner allowed public repositories, is refused before GitHub is
// asked for a registration, by the same plane.
func TestAContainerPoolIsProvedPrivateBeforeEveryMint(t *testing.T) {
	t.Parallel()

	jit := &targetJIT{}
	store := &fakeStore{lease: &alloc.Lease{ID: "l1", Tier: "tier-a", Node: "n1", Epoch: 1, RequestID: 7}}

	// tier-a is untrusted and runs on docker: the shape this rule is for.
	catalogue := twoTargetCatalogue()[:1]
	catalogue[0].Target = ""

	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute,
		nodeplane.WithTierCatalog(catalogue), nodeplane.WithCommandTimeout(time.Minute))

	srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
	t.Cleanup(srv.Close)

	c := dial(t, srv.URL)

	lease := &alloc.Lease{ID: "l1", Tier: "tier-a", Node: "n1", Epoch: 1,
		RequestID: 7, VCPU: 2, Memory: 8 * config.GiB, GuestOS: config.GuestLinux,
		Providers: []config.ProviderKind{config.ProviderDocker}}

	// THE LAUNCH IS NOT WAITED FOR: it ends only when the plane hears back from a
	// node, and this test plays the node only as far as the mints.
	launched := make(chan error, 1)
	go func() { launched <- p.NewRunner().Launch(t.Context(), lease, dispatch.Job{RequestID: 7}) }()

	deadline := time.Now().Add(5 * time.Second)
	for p.QueuedForTest("n1") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("launch was never queued")
		}

		time.Sleep(time.Millisecond)
	}

	if _, ok, err := c.Poll(t.Context()); err != nil || !ok {
		t.Fatalf("Poll = ok %v, err %v", ok, err)
	}

	if _, err := c.JITConfig(t.Context(), 7, "billet-l1", "_work"); err != nil {
		t.Fatalf("a mint while the pool is proved private was refused: %v", err)
	}

	jit.setPrivateErr(errors.New("runner group 1 allows public repositories"))

	if _, err := c.JITConfig(t.Context(), 7, "billet-l1", "_work"); err == nil {
		t.Error("a mint after the pool stopped being private was answered")
	}

	_, minted, _ := jit.snapshot()
	if len(minted) != 1 {
		t.Errorf("minted %v, want exactly the one before the pool went public", minted)
	}

	jit.mu.Lock()
	asked, sets := jit.privateAsked, slices.Clone(jit.privateSets)
	jit.mu.Unlock()

	if asked != 2 {
		t.Errorf("the plane asked whether the pool is private %d times over two mints, want 2", asked)
	}
	for _, id := range sets {
		if id != 7 {
			t.Errorf("the proof was asked about scale set %d, want 7, the set the runner joins", id)
		}
	}

	_ = launched
}

// Handler's JIT source is a nodeplane.JITSource; targetJIT is one.
var _ nodeplane.JITSource = (*targetJIT)(nil)
