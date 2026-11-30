package nodeplane_test

import (
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeplane"
)

// AN UNTRUSTED DOCKER TIER'S REGISTRATION IS MINTED ONLY FOR A POOL PROVED
// PRIVATE, and asked before every mint (ADR-034): a pool GitHub does not prove
// private is refused before GitHub is asked for a registration, and one it does
// is minted after it was asked.
func TestAContainerPoolIsProvedPrivateBeforeEveryMint(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		privateErr error
		wantMinted int
	}{
		"proved private":     {nil, 1},
		"not proved private": {errors.New("runner group 1 allows public repositories"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			jit := &targetJIT{privateErr: tc.privateErr}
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

			_, err := c.JITConfig(t.Context(), 7, "billet-l1", "_work")

			_, minted, _ := jit.snapshot()
			if len(minted) != tc.wantMinted {
				t.Errorf("minted %v, want %d registrations (mint error: %v)", minted, tc.wantMinted, err)
			}
			if tc.wantMinted == 0 && err == nil {
				t.Error("a registration for a pool not proved private was answered")
			}

			// THE LAUNCH IS NOT WAITED FOR: it ends only when the plane hears back from
			// a node, and this test plays the node only as far as the mint.
			_ = launched

			jit.mu.Lock()
			asked := jit.privateAsked
			jit.mu.Unlock()

			if asked == 0 {
				t.Error("the plane minted without asking whether the pool is private")
			}
		})
	}
}

// Handler's JIT source is a nodeplane.JITSource; targetJIT is one.
var _ nodeplane.JITSource = (*targetJIT)(nil)
