package node

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

const (
	buildCommit = "0123456789abcdef0123456789abcdef01234567"
	buildDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// buildHost is a launching host that brings an application up in a build's guest: it
// records the tokens pushed to it and answers the hold it is set to.
type buildHost struct {
	*launchingHost

	mu      sync.Mutex
	pushed  []string
	pushErr error
	hold    provider.GoldenHold
	holdErr error
	asked   int
}

func (h *buildHost) PushBuildToken(_ context.Context, instance string, tok agentauth.RepositoryToken) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.pushed = append(h.pushed, instance+" "+tok.Repository)

	return h.pushErr
}

func (h *buildHost) GoldenHold(context.Context, string) (provider.GoldenHold, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked++

	return h.hold, h.holdErr
}

func buildRunner(t *testing.T) (*Runner, *buildHost) {
	t.Helper()

	host := &buildHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// anApplication is one a guest could build.
func anApplication(t *testing.T) *nodeapi.GoldenApplication {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	return &nodeapi.GoldenApplication{Declaration: string(enc), Commit: buildCommit, Digest: buildDigest,
		Repository: "acme/web", RepositoryID: 7777}
}

func aBuild() nodeapi.WorkspaceCommand {
	cmd := aLaunch()

	return nodeapi.WorkspaceCommand{Compute: cmd.Compute, Provider: cmd.Provider, Image: cmd.Image, VCPU: cmd.VCPU,
		Memory: cmd.Memory}
}

func aBuildToken() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: "acme/web",
		Token: nodeapi.NewCredential("ghs_build"), ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second)}
}

// AN APPLICATION IS BUILT OR REFUSED, NEVER DROPPED (#518): a backend that brings none up is
// refused the build before it is asked anything, and so is an application no guest could
// build; each answered as a build that started nothing. A backend that does is given it.
func TestAnApplicationIsBuiltOrRefusedNeverDropped(t *testing.T) {
	t.Parallel()

	cmd := aBuild()
	cmd.Application = anApplication(t)

	r, host := launchingRunner(t, nil)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)
	if res.OK || !res.Workspace.NothingStarted || !strings.Contains(res.Error, "build an application's golden") ||
		len(host.fakeProvider.launched) != 0 {
		t.Errorf("an application on a backend that builds none = %+v (%s), %d starts", res.Workspace, res.Error,
			len(host.fakeProvider.launched))
	}

	broken := aBuild()
	broken.Application = anApplication(t)
	broken.Application.Commit = "main"

	br, bhost := buildRunner(t)

	res = br.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, broken, false)
	if res.OK || !res.Workspace.NothingStarted || len(bhost.fakeProvider.launched) != 0 {
		t.Errorf("an application no guest could build = %+v (%s), %d starts", res.Workspace, res.Error,
			len(bhost.fakeProvider.launched))
	}

	res = br.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)
	if !res.OK {
		t.Fatalf("an application on a backend that builds one = %+v (%s)", res.Workspace, res.Error)
	}

	specs := bhost.fakeProvider.launched
	if len(specs) != 1 || specs[0].Application == nil || specs[0].Application.Commit != buildCommit ||
		specs[0].Application.Repository != "acme/web" || specs[0].Application.Declaration != cmd.Application.Declaration {
		t.Errorf("the backend was given %+v", specs)
	}

	// AND A BUILD CARRYING ITS TOKEN is refused: only its hold is given one.
	tokened := aBuild()
	tokened.Application = anApplication(t)
	tokened.Deliveries = []nodeapi.WorkspaceDelivery{aBuildToken()}

	if res := br.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, tokened, false); res.OK ||
		strings.Contains(res.Error, "ghs_") {
		t.Errorf("a build carrying its token = %+v (%s), want it refused quoting nothing", res.Workspace, res.Error)
	}
}

// A GOLDEN BUILD'S HOLD IS ANSWERED AS ITS GUEST CLAIMS (#518): an application held claiming
// the commit and digest the command names; one claiming another, or none (an image older
// than the application's build), unfit for its claim; the hold's refusals by their names, or
// the guest's; and the token pushed first, a receiver not yet listening asked again.
func TestAGoldenBuildsHoldIsAnsweredAsItsGuestClaims(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		hold    provider.GoldenHold
		pushErr error
		want    nodeapi.GoldenHold
	}{
		"held, claiming the application": {provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit,
			Digest: buildDigest, TokenHeld: true}, nil, nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: buildCommit,
			Digest: buildDigest, TokenHeld: true}},
		"held, claiming nothing": {provider.GoldenHold{State: provider.HoldHeld}, nil,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitClaim}},
		"held, claiming another commit": {provider.GoldenHold{State: provider.HoldHeld,
			Commit: strings.Repeat("f", 40), Digest: buildDigest}, nil,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitClaim}},
		"held, claiming another declaration": {provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit,
			Digest: "sha256:" + strings.Repeat("f", 64)}, nil, nodeapi.GoldenHold{State: nodeapi.HoldUnfit,
			Reason: nodeapi.UnfitClaim}},
		"not yet, its receiver not listening": {provider.GoldenHold{State: provider.HoldNotYet},
			provider.ErrBuildTokenNotYet, nodeapi.GoldenHold{State: nodeapi.HoldNotYet}},
		"unfit for its build": {provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, nil,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild}},
		"unfit for its warm services": {provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedWarm},
			nil, nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitWarm}},
		"unfit for its own reason": {provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedServices},
			nil, nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitGuest}},
	} {
		r, host := buildRunner(t)
		host.hold, host.pushErr = c.hold, c.pushErr

		cmd := aBuild()
		cmd.Application = anApplication(t)
		cmd.Deliveries = []nodeapi.WorkspaceDelivery{aBuildToken()}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace.Hold == nil || *res.Workspace.Hold != c.want {
			t.Errorf("%s: answered %+v (%s), want %+v", name, res.Workspace.Hold, res.Error, c.want)
		}

		host.mu.Lock()
		pushed, asked := host.pushed, host.asked
		host.mu.Unlock()

		if len(pushed) != 1 || pushed[0] != provider.InstanceName(cmd.Compute)+" acme/web" || asked != 1 {
			t.Errorf("%s: pushed %v and asked the hold %d times, want the token once, then the hold once", name,
				pushed, asked)
		}
	}
}

// A HOLD WHOSE TOKEN IS NOT ITS APPLICATION'S IS REFUSED, and so is one the backend cannot
// answer: neither is read as a guest's place, and nothing quotes a token.
func TestAGoldenBuildsHoldRefusesWhatIsNotItsOwn(t *testing.T) {
	t.Parallel()

	another := aBuildToken()
	another.Repository = "acme/other"
	workspaceToken := aBuildToken()
	workspaceToken.Kind = nodeapi.DeliveryRepositoryToken

	for name, c := range map[string]struct {
		app        bool
		deliveries []nodeapi.WorkspaceDelivery
		pushErr    error
		holdErr    error
	}{
		"a token with no application":    {false, []nodeapi.WorkspaceDelivery{aBuildToken()}, nil, nil},
		"another repository's token":     {true, []nodeapi.WorkspaceDelivery{another}, nil, nil},
		"a workspace's repository token": {true, []nodeapi.WorkspaceDelivery{workspaceToken}, nil, nil},
		"two tokens":                     {true, []nodeapi.WorkspaceDelivery{aBuildToken(), aBuildToken()}, nil, nil},
		"a push the backend refused":     {true, []nodeapi.WorkspaceDelivery{aBuildToken()}, errors.New("no"), nil},
		"a hold the backend cannot read": {true, nil, nil, errors.New("could not tell")},
	} {
		r, host := buildRunner(t)
		host.pushErr, host.holdErr = c.pushErr, c.holdErr
		host.hold = provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit, Digest: buildDigest}

		cmd := aBuild()
		if c.app {
			cmd.Application = anApplication(t)
		}

		cmd.Deliveries = c.deliveries

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if res.OK || res.Workspace.Hold != nil || strings.Contains(res.Error, "ghs_") {
			t.Errorf("%s: answered %+v (%s), want it refused, quoting no token", name, res.Workspace.Hold, res.Error)
		}
	}
}
