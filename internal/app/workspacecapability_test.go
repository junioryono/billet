package app

import (
	"log/slog"
	"testing"

	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
)

// notSuspending is a backend seen as everything a node reads its workspace capability
// from but WorkspaceSuspender.
type notSuspending interface {
	provider.Provider
	provider.GoldenStore
	provider.GoldenCapturer
	provider.HostFingerprinter
	provider.WorkspaceHost
}

// hostOnly hides every method of the backend it wraps but notSuspending's.
type hostOnly struct{ notSuspending }

// A NODE SAYS IT SUSPENDS ONLY WHEN ITS PROVIDER IS A WORKSPACESUSPENDER (#1070), which
// carries the readiness a resume needs: the simulated backend is one and says so, and
// the same backend seen as everything else does not.
func TestANodeSaysItSuspendsOnlyFromTheInterface(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	c := NodeWorkspaceCapability(t.Context(), p, log)
	if c == nil || !c.Runs || !c.Suspends {
		t.Fatalf("the simulated backend's capability is %+v, want it to run and suspend", c)
	}

	host := hostOnly{p}
	if _, suspends := any(host).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the stand-in is a WorkspaceSuspender")
	}

	if c := NodeWorkspaceCapability(t.Context(), host, log); c == nil || !c.Runs || c.Suspends {
		t.Errorf("a backend that runs workspaces and does not suspend says %+v, want it to run and not suspend", c)
	}
}
