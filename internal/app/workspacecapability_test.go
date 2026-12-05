package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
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

// forking is a backend seen as notSuspending is, and forking too.
type forking interface {
	notSuspending
	provider.WorkspaceForker
}

// forkingOnly is a backend that runs workspaces and forks them, and does not suspend.
type forkingOnly struct{ forking }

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
	if c == nil || !c.Runs || !c.Suspends || c.Forks {
		t.Fatalf("the simulated backend's capability is %+v, want it to run and suspend, its forking "+
			"left to its suspending", c)
	}

	host := hostOnly{p}
	if _, suspends := any(host).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the stand-in is a WorkspaceSuspender")
	}

	if c := NodeWorkspaceCapability(t.Context(), host, log); c == nil || !c.Runs || c.Suspends || c.Forks {
		t.Errorf("a backend that runs workspaces and does not suspend or fork says %+v, want it only to run", c)
	}

	// A BACKEND THAT FORKS AND DOES NOT SUSPEND SAYS SO APART (#1150).
	forker := forkingOnly{p}
	if _, suspends := any(forker).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the forking stand-in is a WorkspaceSuspender")
	}

	if c := NodeWorkspaceCapability(t.Context(), forker, log); c == nil || !c.Runs || c.Suspends || !c.Forks {
		t.Errorf("a backend that forks and does not suspend says %+v, want it to run and fork only", c)
	}
}

// browsingHost is hostOnly with a browser host whose readiness the test says.
type browsingHost struct {
	hostOnly

	ready error
}

func (b browsingHost) BrowserReady(context.Context) error { return b.ready }

func (b browsingHost) LaunchBrowser(context.Context, provider.Spec, string, provider.SnapshotEvidence) (
	*provider.Instance, error,
) {
	return nil, errors.New("not reached")
}

func (b browsingHost) DialBrowser(context.Context, string, string, int) (io.ReadWriteCloser, error) {
	return nil, errors.New("not reached")
}

// A NODE SAYS IT RUNS BROWSER SESSIONS ONLY WHEN ITS PROVIDER IS A BROWSERHOST THAT IS READY
// NOW (#1022): one that is not ready, or is no browser host, says nothing of them, and the
// rest of what it says is unchanged.
func TestANodeSaysItRunsBrowserSessionsOnlyWhenItsHostIsReady(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		backend provider.Provider
		want    bool
	}{
		"a ready browser host":     {browsingHost{hostOnly: hostOnly{p}}, true},
		"a browser host not ready": {browsingHost{hostOnly: hostOnly{p}, ready: errors.New("no range")}, false},
		"no browser host":          {hostOnly{p}, false},
	} {
		c := NodeWorkspaceCapability(t.Context(), tc.backend, log)
		if c == nil || !c.Runs || c.Browsers != tc.want {
			t.Errorf("%s says %+v, want it to run workspaces and browsers %t", name, c, tc.want)
		}
	}
}

// refusingHost is hostOnly whose node learns its own address, and has learned one when held.
type refusingHost struct {
	hostOnly

	learns, held bool
}

func (r refusingHost) OwnAddress() (bool, bool) { return r.learns, r.held }

// buildingRefuser is a refusingHost that runs no workspace yet and builds goldens.
type buildingRefuser struct{ refusingHost }

func (buildingRefuser) WorkspaceReady(context.Context) error {
	return errors.New("no workspace volumes")
}

// A NODE THAT RUNS NO WORKSPACE YET AND BUILDS GOLDENS SAYS ITS OWN ADDRESS TOO (#1511): under the
// requirement its builds are placed only on its yes, which it must send to be placed one.
func TestANodeThatRunsNoWorkspaceSaysItsOwnAddress(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	c := NodeWorkspaceCapability(t.Context(),
		buildingRefuser{refusingHost{hostOnly: hostOnly{p}, learns: true, held: true}}, slog.New(slog.DiscardHandler))
	if c == nil || c.Runs || !c.Builds || c.OwnAddress != nodeapi.OwnAddressRefused {
		t.Errorf("a builder that runs no workspace says %+v, want it to build and say %q of its own address", c,
			nodeapi.OwnAddressRefused)
	}
}

// A NODE SAYS IT REFUSES ITS OWN ADDRESS ONLY WHEN ITS PROVIDER HOLDS ONE (#1437), that it has
// learned none while it learns one and holds none, and nothing at all when it learns none, so
// its registration reaches an older plane as before.
func TestANodeSaysItRefusesItsOwnAddressOnlyWhenItHoldsOne(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		backend provider.Provider
		want    string
	}{
		"one held":           {refusingHost{hostOnly: hostOnly{p}, learns: true, held: true}, nodeapi.OwnAddressRefused},
		"learns, none held":  {refusingHost{hostOnly: hostOnly{p}, learns: true}, nodeapi.OwnAddressUnlearned},
		"learns none":        {refusingHost{hostOnly: hostOnly{p}}, ""},
		"no such capability": {hostOnly{p}, ""},
	} {
		c := NodeWorkspaceCapability(t.Context(), tc.backend, log)
		if c == nil || !c.Runs || c.OwnAddress != tc.want {
			t.Errorf("%s says %+v, want it to run workspaces and say %q of its own address", name, c, tc.want)
		}
	}
}
