package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

// verifiedDockerTier is the plane's test tier running billet's toolset image on Docker.
func verifiedDockerTier() config.Tier {
	tier := testTier()
	tier.Provider, tier.Providers = "", []config.ProviderKind{config.ProviderDocker}
	tier.Image = "ubuntu-2404-x64@verified"

	return tier
}

func verifiedDockerPlane(t *testing.T, tier config.Tier, req nodeapi.RegisterRequest) *Plane {
	t.Helper()

	req.Provider = config.ProviderDocker

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
		WithTierCatalog([]config.Tier{tier}), WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	if _, err := p.Register(t.Context(), req); err != nil {
		t.Fatalf("register: %v", err)
	}

	return p
}

func dockerLease() *alloc.Lease {
	lease := testLease()
	lease.Providers = []config.ProviderKind{config.ProviderDocker}

	return lease
}

// AN OLDER DOCKER NODE IS NEVER SENT A REFERENCE IT CANNOT READ: it hands `@verified` to
// `docker run`, which refuses it, and every launch fails (ADR-037). LITERAL wire numbers,
// so moving the constant cannot move the boundary a fleet already runs.
func TestAVerifiedDockerTierIsNotLaunchedOnAnOlderNode(t *testing.T) {
	t.Parallel()

	p := verifiedDockerPlane(t, verifiedDockerTier(), nodeAtWire(52, "n1-1"))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := p.NewRunner().Launch(ctx, dockerLease(), dispatch.Job{RequestID: 7})
	if !errors.Is(err, ErrNoNode) || !strings.Contains(err.Error(), "verified Docker image") ||
		!strings.Contains(err.Error(), "needs 53") {
		t.Fatalf("launch = %v, want ErrNoNode naming the verified image and wire 53", err)
	}

	if n := p.QueuedForTest("n1"); n != 0 {
		t.Errorf("%d commands were queued for a node the launch was refused", n)
	}
}

// A NODE AT THE VERSION IS SENT IT, and a registry reference still runs on an older one.
func TestAVerifiedDockerTierRunsOnANodeThatReadsIt(t *testing.T) {
	t.Parallel()

	plain := verifiedDockerTier()
	plain.Image = "ghcr.io/actions/actions-runner:latest"

	for name, tc := range map[string]struct {
		tier config.Tier
		wire int
	}{
		"verified, at the version":       {tier: verifiedDockerTier(), wire: 53},
		"a registry reference, below it": {tier: plain, wire: 52},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := verifiedDockerPlane(t, tc.tier, nodeAtWire(tc.wire, "n1-1"))

			ctx, cancel := context.WithCancel(t.Context())
			launched := make(chan error, 1)

			go func() {
				launched <- p.NewRunner().Launch(ctx, dockerLease(), dispatch.Job{RequestID: 7})
			}()

			waitForQueued(t, p, "n1")
			cancel()

			if err := <-launched; !errors.Is(err, context.Canceled) {
				t.Fatalf("launch = %v, want it to have been waiting on the node", err)
			}
		})
	}
}

// AND A PROCESS THAT RE-REGISTERS ON AN OLDER WIRE AFTER DISPATCH DOES NOT TAKE IT.
func TestAProcessThatCannotReadAVerifiedDockerLaunchQueuedBeforeItDoesNotTakeIt(t *testing.T) {
	t.Parallel()

	p := verifiedDockerPlane(t, verifiedDockerTier(), nodeAtWire(nodeapi.Version, "n1-1"))

	launched := make(chan error, 1)
	go func() {
		launched <- p.NewRunner().Launch(t.Context(), dockerLease(), dispatch.Job{RequestID: 7})
	}()

	waitForQueued(t, p, "n1")

	older := nodeAtWire(52, "n1-2")
	older.Provider = config.ProviderDocker

	if _, err := p.Register(t.Context(), older); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	cmd, took, err := p.Poll(ctx, "n1", "n1-2")
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("poll: %v", err)
	}

	if took {
		t.Fatalf("the re-registered process took %s", cmd.Kind)
	}

	if err := <-launched; err == nil || !strings.Contains(err.Error(), "now speaks wire") {
		t.Fatalf("launch = %v, want the delivery refusal", err)
	}
}

// THE SAME SPELLING ON ANOTHER BACKEND means something else there.
func TestDockerVerifiedOnAnotherBackendIsNotHeldByThisWire(t *testing.T) {
	t.Parallel()

	tier := config.Tier{Image: "ubuntu-2404-x64@verified"}

	if dockerTierNamesVerified(tier, config.ProviderFirecracker) {
		t.Fatal("a Firecracker generation was held to Docker's wire")
	}

	if !dockerTierNamesVerified(tier, config.ProviderDocker) {
		t.Fatal("a Docker tier naming it was not")
	}
}
