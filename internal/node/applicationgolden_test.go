package node

import (
	"context"
	"errors"
	"slices"
	"strconv"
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
	buildBearer = "ghs_build"
)

// buildHost is a launching host that brings an application up in a build's guest: it
// records, in one log and in order, every token pushed to it (by instance, repository and
// bearer), every hold asked and every capture, and answers what it is set to.
type buildHost struct {
	*launchingHost

	mu      sync.Mutex
	events  []string
	pushErr error
	hold    provider.GoldenHold
	holdErr error
	cleared []provider.ClearedToken
	app     provider.GoldenApplication
}

func (h *buildHost) PushBuildToken(_ context.Context, instance string, repositoryID int64,
	tok agentauth.RepositoryToken,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.events = append(h.events, "push "+instance+" "+tok.Repository+" "+strconv.FormatInt(repositoryID, 10)+" "+
		tok.Token.Reveal()+" "+tok.Expiration.UTC().Format(time.RFC3339))

	return h.pushErr
}

func (h *buildHost) GoldenHold(_ context.Context, instance string) (provider.GoldenHold, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.events = append(h.events, "hold "+instance)

	return h.hold, h.holdErr
}

func (h *buildHost) Capture(_ context.Context, instance, snapshot, scope string) (provider.SnapshotEvidence, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.events = append(h.events, "capture "+instance+" "+snapshot+" "+scope)

	return provider.SnapshotEvidence{Builder: instance}, nil
}

func (h *buildHost) CaptureApplication(_ context.Context, instance, snapshot, scope string,
	app provider.GoldenApplication, cleared []provider.ClearedToken,
) (provider.SnapshotEvidence, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.events = append(h.events, "capture-application "+instance+" "+snapshot+" "+scope)
	h.cleared, h.app = cleared, app

	return provider.SnapshotEvidence{Builder: instance}, nil
}

func (h *buildHost) log() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.events)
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
		"build:\n  egress: [registry.npmjs.org]\nservices:\n  db: {class: warm, health: compose}\n"))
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

// buildExpiry is an hour on, as a token GitHub just minted expires.
var buildExpiry = time.Now().Add(time.Hour).Truncate(time.Second).UTC()

func aBuildToken() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryGoldenBuildToken, Repository: "acme/web",
		Token: nodeapi.NewCredential(buildBearer), ExpiresAt: buildExpiry}
}

// sameHold compares two answers whole, their recorded tokens and what their resolver refused
// included.
func sameHold(a, b nodeapi.GoldenHold) bool {
	return a.State == b.State && a.Reason == b.Reason && a.Commit == b.Commit && a.Digest == b.Digest &&
		a.TokenHeld == b.TokenHeld && slices.Equal(a.Refused, b.Refused) &&
		a.RefusedIncomplete == b.RefusedIncomplete &&
		slices.EqualFunc(a.Tokens, b.Tokens, func(x, y nodeapi.PushedToken) bool {
			return x.Fingerprint == y.Fingerprint && x.ExpiresAt.Equal(y.ExpiresAt)
		})
}

// THE TWO BOUNDS ON A BUILD'S RECORDED TOKENS ARE ONE: a backend recording more than the wire
// carries would answer a hold the plane refuses.
func TestABuildsTokenBoundIsTheWires(t *testing.T) {
	t.Parallel()

	if provider.MaxBuildTokens != nodeapi.MaxBuildTokens {
		t.Errorf("provider.MaxBuildTokens = %d, nodeapi.MaxBuildTokens = %d", provider.MaxBuildTokens,
			nodeapi.MaxBuildTokens)
	}
}

// AN APPLICATION IS BUILT OR REFUSED, NEVER DROPPED (#518): a backend that brings none up is
// refused the build before it is asked anything, and so is an application no guest could
// build; each answered as a build that started nothing. A backend that does is given it whole.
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

	// ON ITS BUILD'S NETWORK, listed: what its declaration names and GitHub's endpoints, no more.
	if len(specs) != 1 || !specs[0].Egress.Listed() || !specs[0].Egress.AllowsName("registry.npmjs.org") ||
		!specs[0].Egress.AllowsName("github.com") || specs[0].Egress.AllowsName("example.org") {
		t.Errorf("the build's network is %+v", specs)
	}

	if len(specs) != 1 || specs[0].Application == nil ||
		*specs[0].Application != (provider.GoldenApplication{Declaration: cmd.Application.Declaration,
			Commit: buildCommit, Digest: buildDigest, Repository: "acme/web", RepositoryID: 7777,
			BuildTimeout: goldenspec.DefaultBuildTimeout}) {
		t.Errorf("the backend was given %+v", specs)
	}

	// AND A BUILD CARRYING ITS TOKEN is refused: only its hold is given one.
	tokened := aBuild()
	tokened.Application = anApplication(t)
	tokened.Deliveries = []nodeapi.WorkspaceDelivery{aBuildToken()}

	if res := br.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, tokened, false); res.OK ||
		!strings.Contains(res.Error, "deliver") || strings.Contains(res.Error, "ghs_") ||
		len(bhost.fakeProvider.launched) != 1 {
		t.Errorf("a build carrying its token = %+v (%s), want it refused quoting nothing", res.Workspace, res.Error)
	}
}

// A GOLDEN BUILD'S HOLD IS ANSWERED AS ITS GUEST CLAIMS (#518), the token pushed first and the
// hold asked after: an application held claiming the commit and digest the command names;
// one claiming another, or none (an image older than the application's build), unfit for its
// claim; every refusal of the hold's by its name, any other as the guest's; and every token
// the backend recorded, which a capture must clear.
func TestAGoldenBuildsHoldIsAnsweredAsItsGuestClaims(t *testing.T) {
	t.Parallel()

	recorded := []provider.PushedToken{{Fingerprint: agentauth.TokenFingerprint(buildBearer), ExpiresAt: buildExpiry}}
	wireRecorded := []nodeapi.PushedToken{{Fingerprint: agentauth.TokenFingerprint(buildBearer), ExpiresAt: buildExpiry}}

	cases := map[string]struct {
		hold    provider.GoldenHold
		pushErr error
		want    nodeapi.GoldenHold
	}{
		"not yet, its push refused": {provider.GoldenHold{State: provider.HoldNotYet}, errors.New("refused"),
			nodeapi.GoldenHold{State: nodeapi.HoldNotYet}},
		"unfit for its token, its push refused": {provider.GoldenHold{State: provider.HoldUnfit,
			Reason: guesthold.RefusedToken}, errors.New("refused"),
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitToken}},
		"held, claiming the application": {provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit,
			Digest: buildDigest, TokenHeld: true, Tokens: recorded}, nil, nodeapi.GoldenHold{State: nodeapi.HoldHeld,
			Commit: buildCommit, Digest: buildDigest, TokenHeld: true, Tokens: wireRecorded}},
		"held, claiming nothing": {provider.GoldenHold{State: provider.HoldHeld, Tokens: recorded}, nil,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitClaim, Tokens: wireRecorded}},
		"held, claiming another commit": {provider.GoldenHold{State: provider.HoldHeld,
			Commit: strings.Repeat("f", 40), Digest: buildDigest}, nil,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitClaim}},
		"held, claiming another declaration": {provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit,
			Digest: "sha256:" + strings.Repeat("f", 64)}, nil, nodeapi.GoldenHold{State: nodeapi.HoldUnfit,
			Reason: nodeapi.UnfitClaim}},
		"not yet, its receiver not listening": {provider.GoldenHold{State: provider.HoldNotYet},
			provider.ErrBuildTokenNotYet, nodeapi.GoldenHold{State: nodeapi.HoldNotYet}},
		"unfit for its own reason": {provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedServices},
			nil, nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitGuest}},
	}

	for refused, unfit := range map[string]string{
		guesthold.RefusedBuild: nodeapi.UnfitBuild, guesthold.RefusedUnclassified: nodeapi.UnfitUnclassified,
		guesthold.RefusedUnhealthy: nodeapi.UnfitUnhealthy, guesthold.RefusedTimedOut: nodeapi.UnfitTimedOut,
		guesthold.RefusedToken: nodeapi.UnfitToken, guesthold.RefusedWarm: nodeapi.UnfitWarm,
	} {
		cases["unfit, "+refused] = struct {
			hold    provider.GoldenHold
			pushErr error
			want    nodeapi.GoldenHold
		}{provider.GoldenHold{State: provider.HoldUnfit, Reason: refused}, nil,
			// A RECORD THIS NODE HAS NONE OF (it runs no egress host) is a lower bound where a
			// refused name could explain the failure, and nothing otherwise.
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: unfit,
				RefusedIncomplete: unfit == nodeapi.UnfitBuild || unfit == nodeapi.UnfitTimedOut}}
	}

	for name, c := range cases {
		r, host := buildRunner(t)
		host.hold, host.pushErr = c.hold, c.pushErr

		cmd := aBuild()
		cmd.Application = anApplication(t)
		cmd.Deliveries = []nodeapi.WorkspaceDelivery{aBuildToken()}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace.Hold == nil || !sameHold(*res.Workspace.Hold, c.want) {
			t.Errorf("%s: answered %+v (%s), want %+v", name, res.Workspace.Hold, res.Error, c.want)
		}

		instance := provider.InstanceName(cmd.Compute)
		want := []string{"push " + instance + " acme/web 7777 " + buildBearer + " " + buildExpiry.Format(time.RFC3339),
			"hold " + instance}

		if got := host.log(); !slices.Equal(got, want) {
			t.Errorf("%s: the backend was asked %q, want the token pushed whole, then the hold", name, got)
		}
	}
}

// A HOLD WHOSE TOKEN IS NOT ITS APPLICATION'S IS REFUSED BEFORE ANYTHING IS PUSHED, and so is
// one the backend cannot answer: neither is read as a guest's place, and nothing quotes a token.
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
		says       string
		pushes     int
	}{
		"a token with no application": {false, []nodeapi.WorkspaceDelivery{aBuildToken()}, nil, nil,
			"names no application", 0},
		"another repository's token": {true, []nodeapi.WorkspaceDelivery{another}, nil, nil, "delivered to a build of", 0},
		"a workspace's repository token": {true, []nodeapi.WorkspaceDelivery{workspaceToken}, nil, nil,
			"takes its token alone", 0},
		"two tokens":                     {true, []nodeapi.WorkspaceDelivery{aBuildToken(), aBuildToken()}, nil, nil, "two build tokens", 0},
		"a hold the backend cannot read": {true, nil, nil, errors.New("could not tell"), "where its guest is", 0},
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
		if res.OK || res.Workspace.Hold != nil || !strings.Contains(res.Error, c.says) ||
			strings.Contains(res.Error, "ghs_") {
			t.Errorf("%s: answered %+v (%s), want it refused saying %q, quoting no token", name, res.Workspace.Hold,
				res.Error, c.says)
		}

		pushes := 0

		for _, e := range host.log() {
			if strings.HasPrefix(e, "push ") {
				pushes++
			}
		}

		if pushes != c.pushes {
			t.Errorf("%s: the backend was pushed %d tokens, want %d", name, pushes, c.pushes)
		}
	}
}

// AN APPLICATION'S BUILD IS CAPTURED ONLY BY ITS BACKEND'S CAPTURE OF ONE (#518), handed the
// application and the tokens the capture clears; a build of its image alone by the plain
// capture; and a capture clearing tokens without an application, clearing what is no
// fingerprint, or naming an application no guest could build, captures nothing.
func TestAnApplicationsBuildIsCapturedOnlyAsOne(t *testing.T) {
	t.Parallel()

	fingerprint := agentauth.TokenFingerprint(buildBearer)

	r, host := buildRunner(t)

	cmd := aBuild()
	cmd.Application, cmd.Snapshot, cmd.Scope = anApplication(t), "g1", "acme/web"
	cmd.ClearedTokens = []nodeapi.ClearedToken{{Fingerprint: fingerprint, Revoked: true},
		{Fingerprint: agentauth.TokenFingerprint("ghs_another")}}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
	instance := provider.InstanceName(cmd.Compute)

	if !res.OK || !slices.Equal(host.log(), []string{"capture-application " + instance + " g1 acme/web"}) ||
		!slices.Equal(host.cleared, []provider.ClearedToken{{Fingerprint: fingerprint, Revoked: true},
			{Fingerprint: agentauth.TokenFingerprint("ghs_another")}}) ||
		host.app != (provider.GoldenApplication{Declaration: cmd.Application.Declaration, Commit: buildCommit,
			Digest: buildDigest, Repository: "acme/web", RepositoryID: 7777}) {
		t.Fatalf("an application's capture = %+v (%s): %q, cleared %v, app %+v", res.Workspace, res.Error,
			host.log(), host.cleared, host.app)
	}

	plain := aBuild()
	plain.Snapshot, plain.Scope = "g2", "acme/web"

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, plain, false); !res.OK ||
		host.log()[len(host.log())-1] != "capture "+instance+" g2 acme/web" {
		t.Errorf("a plain capture = %+v (%s): %q", res.Workspace, res.Error, host.log())
	}

	broken := anApplication(t)
	broken.Digest = "md5:x"

	for name, c := range map[string]struct {
		app     *nodeapi.GoldenApplication
		cleared []nodeapi.ClearedToken
		says    string
	}{
		"tokens cleared with no application": {nil, []nodeapi.ClearedToken{{Fingerprint: fingerprint}},
			"names no application"},
		"a cleared token that is no fingerprint": {anApplication(t), []nodeapi.ClearedToken{{Fingerprint: buildBearer}},
			"no sha256 fingerprint"},
		"an application no guest could build": {broken, nil, "digest"},
	} {
		before := len(host.log())

		bad := aBuild()
		bad.Application, bad.ClearedTokens, bad.Snapshot, bad.Scope = c.app, c.cleared, "g3", "acme/web"

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, bad, false)
		if res.OK || !strings.Contains(res.Error, c.says) || len(host.log()) != before {
			t.Errorf("%s: answered %+v (%s), backend asked %q, want it refused saying %q before anything is "+
				"captured", name, res.Workspace, res.Error, host.log()[before:], c.says)
		}
	}
}

// A TOKEN WHOSE EXPIRY NO TOKEN GITHUB MINTS COULD HAVE IS NEVER PUSHED, and the guest's place is
// read all the same: an expiry already past, or past any token's life, is what a capture would
// clear it by, so it is refused at the push, never at the cost of the hold's answer.
func TestABuildTokenOutsideItsLifeIsNotPushed(t *testing.T) {
	t.Parallel()

	for name, expiry := range map[string]time.Time{
		"already expired":             time.Now().Add(-time.Minute),
		"past any token GitHub mints": time.Now().Add(3 * time.Hour),
	} {
		r, host := buildRunner(t)
		host.hold = provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedWarm}

		tok := aBuildToken()
		tok.ExpiresAt = expiry

		cmd := aBuild()
		cmd.Application = anApplication(t)
		cmd.Deliveries = []nodeapi.WorkspaceDelivery{tok}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace.Hold == nil || !sameHold(*res.Workspace.Hold,
			nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitWarm}) {
			t.Errorf("%s: answered %+v (%s), want the guest's refusal", name, res.Workspace.Hold, res.Error)
		}

		// THE HOLD READ, ONCE, AND NOTHING PUSHED.
		if got := host.log(); !slices.Equal(got, []string{"hold " + provider.InstanceName(cmd.Compute)}) {
			t.Errorf("%s: the backend was asked %q, want its hold read alone", name, got)
		}
	}
}
