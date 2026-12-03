package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

var (
	appBuildCommit = strings.Repeat("a", 40)
	appBuildDigest = "sha256:" + strings.Repeat("b", 64)
)

// buildAccess is grantedAccess that mints build tokens, numbered, for the repository id it is
// told, and records every mint and revocation into events beside the commands the wire was
// asked.
type buildAccess struct {
	grantedAccess

	mu          sync.Mutex
	events      *[]string
	minted      int
	repoID      int64
	revokeFails bool
}

func (b *buildAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.minted++
	id := b.repoID
	if id == 0 {
		id = 7777
	}

	bearer := fmt.Sprintf("ghs_build-%d", b.minted)
	*b.events = append(*b.events, "mint "+bearer)

	return github.NewRepositoryToken(bearer, time.Now().Add(time.Hour), id, repository), nil
}

func (b *buildAccess) Revoke(_ context.Context, tok github.RepositoryToken) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.revokeFails {
		*b.events = append(*b.events, "revoke-failed "+tok.Bearer())

		return errors.New("GitHub did not answer")
	}

	*b.events = append(*b.events, "revoke "+tok.Bearer())

	return nil
}

func (b *buildAccess) log() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]string(nil), *b.events...)
}

// appBuild is a controller whose host builds an application's golden, its access minting
// build tokens, every command the wire is asked recorded in the same log as every mint and
// revocation; and the clock the controller reads, moved by the test.
type appBuild struct {
	ctl    *workspacectl.Controller
	a      *alloc.Allocator
	wire   *scriptedWire
	access *buildAccess
	offset *atomic.Int64
}

func newAppBuild(t *testing.T, hostWire int) *appBuild {
	t.Helper()

	return newAppBuildWith(t, hostWire)
}

// newAppBuildWith is newAppBuild whose controller is also given opts, after its own.
func newAppBuildWith(t *testing.T, hostWire int, opts ...workspacectl.Option) *appBuild {
	t.Helper()

	events := &[]string{}
	access := &buildAccess{events: events}
	offset := &atomic.Int64{}
	clock := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }

	ctl, a, wire := controllerOver(t, append([]workspacectl.Option{workspacectl.WithWriteAccess(access),
		workspacectl.WithClock(clock)}, opts...)...)

	// THE HOST REGISTERED AGAIN AT THE WIRE THE TEST NAMES, the ledger's and the wire's word.
	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: max(hostWire, alloc.ApplicationGoldenWireVersion),
		WireVersion:    max(hostWire, alloc.ApplicationGoldenWireVersion),
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire.mu.Lock()
	wire.epoch = epoch
	wire.wires = map[string]int{ctlNode: hostWire}
	wire.onAsk = func(kind nodeapi.CommandKind) {
		access.mu.Lock()
		defer access.mu.Unlock()

		*events = append(*events, string(kind))
	}
	wire.mu.Unlock()

	return &appBuild{ctl: ctl, a: a, wire: wire, access: access, offset: offset}
}

// request records a golden build of acme/web that declares an application.
func (h *appBuild) request(t *testing.T) (workspace.Golden, workspace.Compute) {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	g, b, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Application: string(encoded), ApplicationCommit: appBuildCommit, ApplicationDigest: appBuildDigest,
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	return g, b
}

func (h *appBuild) holdAnswers(hold *nodeapi.GoldenHold) {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	h.wire.hold = hold
}

func (h *appBuild) pass(t *testing.T) {
	t.Helper()

	if err := h.ctl.Pass(t.Context()); err != nil {
		t.Logf("the pass reported: %v", err)
	}
}

func (h *appBuild) golden(t *testing.T, id string) workspace.Golden {
	t.Helper()

	g, err := h.a.Golden(t.Context(), id)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return g
}

// lastAsked is the last command of kind the wire was asked, nil for none.
func (h *appBuild) lastAsked(kind nodeapi.CommandKind) *nodeapi.WorkspaceCommand {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	for i := len(h.wire.asked) - 1; i >= 0; i-- {
		if h.wire.asked[i].Kind == kind {
			return h.wire.asked[i].Workspace
		}
	}

	return nil
}

func held() *nodeapi.GoldenHold {
	return &nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: appBuildCommit, Digest: appBuildDigest, TokenHeld: true}
}

// AN APPLICATION'S BUILD IS LAUNCHED NAMING ITS APPLICATION, ITS GUEST HANDED ITS TOKEN UNTIL IT
// HOLDS ONE, AND IT IS CAPTURED ONLY ONCE IT IS AT ITS HOLD CLAIMING THAT APPLICATION AND
// EVERY TOKEN MINTED FOR IT IS PROVED REVOKED (#518).
func TestAnApplicationsBuildIsCapturedOnlyOnceItsTokenIsRevoked(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)

	h.pass(t)

	launch := h.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil || launch.Application.Declaration != g.Application ||
		launch.Application.Commit != appBuildCommit || launch.Application.Digest != appBuildDigest ||
		launch.Application.Repository != "acme/web" || launch.Application.RepositoryID != 7777 {
		t.Fatalf("the build was launched as %+v", launch)
	}

	if len(launch.Deliveries) != 0 {
		t.Errorf("the launch carried %v; a build's token rides its polls alone", launch.Deliveries.Kinds())
	}

	if floor := h.wire.floors[nodeapi.CommandGoldenBuild]; floor != nodeapi.VersionApplicationGolden {
		t.Errorf("the launch was held to wire %d, want %d", floor, nodeapi.VersionApplicationGolden)
	}

	// NOT YET AT ITS HOLD: its poll carries the build's one token, and nothing is captured.
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
	h.pass(t)
	h.pass(t)

	poll := h.lastAsked(nodeapi.CommandGoldenHeld)
	if poll == nil || poll.Application == nil || len(poll.Deliveries) != 1 ||
		poll.Deliveries[0].Kind != nodeapi.DeliveryGoldenBuildToken || poll.Deliveries[0].Repository != "acme/web" ||
		poll.Deliveries[0].Token.Reveal() != "ghs_build-1" {
		t.Fatalf("the poll asked %+v", poll)
	}

	if floor := h.wire.floors[nodeapi.CommandGoldenHeld]; floor != nodeapi.VersionApplicationGolden {
		t.Errorf("the poll was held to wire %d, want %d", floor, nodeapi.VersionApplicationGolden)
	}

	// ONCE ITS GUEST HOLDS IT, no poll carries it again.
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet, TokenHeld: true})
	h.pass(t)
	h.pass(t)

	if poll := h.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || len(poll.Deliveries) != 0 {
		t.Errorf("a poll after the token was held carried %v", poll.Deliveries.Kinds())
	}

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Fatal("a build not at its hold was captured")
	}

	// AT ITS HOLD, REVOCATION BEFORE CAPTURE, failed and then proved.
	h.access.mu.Lock()
	h.access.revokeFails = true
	h.access.mu.Unlock()

	h.holdAnswers(held())
	h.pass(t)

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Fatal("a build was captured while its token's revocation was not proved")
	}

	h.access.mu.Lock()
	h.access.revokeFails = false
	h.access.mu.Unlock()

	h.pass(t)

	log := h.access.log()
	mints, revoked, captured := 0, -1, -1

	for i, e := range log {
		switch {
		case strings.HasPrefix(e, "mint "):
			mints++
		case e == "revoke ghs_build-1":
			revoked = i
		case e == string(nodeapi.CommandGoldenCapture) && captured < 0:
			captured = i
		}
	}

	if mints != 1 || revoked < 0 || captured < revoked {
		t.Errorf("minted %d, revoked at %d, captured at %d, want one mint and the revocation proved before the "+
			"capture: %v", mints, revoked, captured, log)
	}

	if got := h.golden(t, g.ID); got.State != workspace.GoldenBuilding {
		t.Errorf("the golden is %s (%q)", got.State, got.Detail)
	}
}

// A BUILD UNFIT AT ITS HOLD, OR CLAIMING ANOTHER BUILD, FAILS ITS GOLDEN, SAYING WHY, AND ITS
// TOKEN IS REVOKED; nothing of it is captured.
func TestAnApplicationsBuildUnfitAtItsHoldFails(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		hold *nodeapi.GoldenHold
		want string
	}{
		"unfit": {&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitUnclassified},
			"refused at its hold: unclassified"},
		"claiming another commit": {&nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: strings.Repeat("c", 40),
			Digest: appBuildDigest}, "claiming no build of the application"},
		"claiming nothing": {&nodeapi.GoldenHold{State: nodeapi.HoldHeld}, "claiming no build of the application"},
		"claiming another declaration": {&nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: appBuildCommit,
			Digest: "sha256:" + strings.Repeat("d", 64)}, "claiming no build of the application"},
	} {
		h := newAppBuild(t, nodeapi.Version)
		g, _ := h.request(t)

		h.pass(t)
		h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
		h.pass(t)
		h.holdAnswers(c.hold)
		h.pass(t)
		h.pass(t)

		got := h.golden(t, g.ID)
		if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, c.want) {
			t.Errorf("%s: the golden is %s (%q), want failed saying %q", name, got.State, got.Detail, c.want)
		}

		if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
			t.Errorf("%s: a build unfit at its hold was captured", name)
		}

		if log := h.access.log(); !contains(log, "revoke ghs_build-1") {
			t.Errorf("%s: the failed build's token was never revoked: %v", name, log)
		}
	}
}

// A BUILD'S TOKEN IS MINTED ONCE, ONLY WITHIN ITS WINDOW OF THE LAUNCH, AND NEVER CARRIED
// EXPIRED: a guest that has not taken one by then refuses at its hold for its token.
func TestABuildsTokenIsMintedOnceAndOnlyWithinItsWindow(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)
	h.pass(t)
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
	h.pass(t)

	if poll := h.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || len(poll.Deliveries) != 1 {
		t.Fatalf("the first poll carried %+v", poll)
	}

	if got := h.golden(t, g.ID); got.State != workspace.GoldenBuilding {
		t.Fatalf("a guest handed its token is %s (%q)", got.State, got.Detail)
	}

	// EXPIRED, IT IS CARRIED NO LONGER, none replaces it, and a guest still without one fails.
	h.offset.Store(int64(time.Hour + time.Minute))
	h.pass(t)

	if poll := h.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || len(poll.Deliveries) != 0 {
		t.Errorf("a poll after the token expired carried %v", poll.Deliveries.Kinds())
	}

	if log := h.access.log(); slicesCount(log, "mint ") != 1 {
		t.Errorf("minted %d tokens, want one: %v", slicesCount(log, "mint "), log)
	}

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "none can be handed") {
		t.Errorf("a guest whose token expired untaken: the golden is %s (%q)", got.State, got.Detail)
	}

	// PAST THE WINDOW BEFORE ITS FIRST POLL, it is minted none at all.
	late := newAppBuild(t, nodeapi.Version)
	lg, _ := late.request(t)
	late.pass(t)
	late.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
	late.offset.Store(int64(15*time.Minute + time.Second))
	late.pass(t)

	if poll := late.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || len(poll.Deliveries) != 0 {
		t.Errorf("a poll past the window carried %+v", poll)
	}

	if log := late.access.log(); slicesCount(log, "mint ") != 0 {
		t.Errorf("a token was minted past the window: %v", log)
	}

	if got := late.golden(t, lg.ID); got.State != workspace.GoldenFailed {
		t.Errorf("a guest past its window with no token: the golden is %s (%q)", got.State, got.Detail)
	}
}

// A BUILD ANOTHER PROCESS LAUNCHED WHOSE GUEST HOLDS NO TOKEN FAILS: this process can hand it
// none, and the guest would only wait out its own bound.
func TestABuildAnotherProcessLaunchedWithoutItsTokenFails(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, b := h.request(t)

	epoch, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "inc-1")
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), b.ID, epoch)
	}

	if err != nil {
		t.Fatal(err)
	}

	// ITS TOKEN HELD, as its node's jail says, it waits for its hold.
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet, TokenHeld: true})
	h.pass(t)

	if got := h.golden(t, g.ID); got.State != workspace.GoldenBuilding {
		t.Fatalf("a guest holding its token is %s (%q)", got.State, got.Detail)
	}

	h2 := newAppBuild(t, nodeapi.Version)
	g2, b2 := h2.request(t)

	epoch, err = h2.a.MarkComputeLaunching(t.Context(), b2.ID, b2.Epoch, "inc-1")
	if err == nil {
		_, err = h2.a.MarkComputeRunning(t.Context(), b2.ID, epoch)
	}

	if err != nil {
		t.Fatal(err)
	}

	h2.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
	h2.pass(t)

	if got := h2.golden(t, g2.ID); got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "none can be handed") {
		t.Errorf("a guest with no token nothing can hand: the golden is %s (%q)", got.State, got.Detail)
	}
}

func slicesCount(log []string, prefix string) int {
	n := 0

	for _, l := range log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}

	return n
}

// A POLL OF A BUILD'S HOLD IS BOUNDED: a host that never answers costs a pass a few seconds,
// never the pass.
func TestAPollOfABuildsHoldIsBounded(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	h.request(t)
	h.pass(t)

	h.wire.mu.Lock()
	h.wire.heldHangs = true
	h.wire.mu.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		h.pass(t)
	}()

	// A FAILURE GUARD, never a condition: an unbounded poll holds the pass until this.
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("a pass whose poll the host never answered did not end")
	}

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Error("a build whose hold never answered was captured")
	}
}

// A BUILD ANOTHER CONTROLLER PROCESS LAUNCHED IS HANDED NO TOKEN BY THIS ONE, AND IS CAPTURED
// ONLY ONCE ANY TOKEN THAT PROCESS COULD HAVE HANDED IT HAS EXPIRED.
func TestABuildAnotherProcessLaunchedWaitsOutItsTokens(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, b := h.request(t)

	epoch, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "inc-1")
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), b.ID, epoch)
	}

	if err != nil {
		t.Fatal(err)
	}

	h.holdAnswers(held())
	h.pass(t)

	if poll := h.lastAsked(nodeapi.CommandGoldenHeld); poll == nil || len(poll.Deliveries) != 0 {
		t.Fatalf("a build another process launched was polled as %+v", poll)
	}

	// JUST SHORT OF the window, a token's life and the skew: still waiting.
	h.offset.Store(int64(15*time.Minute + time.Hour + 5*time.Minute - time.Minute))
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandGoldenCapture); n != 0 {
		t.Fatalf("captured %d times while a token another process handed it could be live", n)
	}

	h.offset.Store(int64(15*time.Minute + time.Hour + 5*time.Minute + time.Minute))
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandGoldenCapture); n == 0 {
		t.Errorf("never captured once every token it could hold had expired; the golden is %+v", h.golden(t, g.ID))
	}

	if log := h.access.log(); slicesHasPrefix(log, "mint ") {
		t.Errorf("a token was minted for a build this process did not launch: %v", log)
	}
}

// A BUILD IS NEVER LAUNCHED WHERE IT CANNOT BE BUILT: a host process below the wire, nothing
// to mint its token, or a repository whose name now names another fails the golden.
func TestAnApplicationsBuildIsRefusedWhereItCannotBeBuilt(t *testing.T) {
	t.Parallel()

	below := newAppBuild(t, nodeapi.VersionApplicationGolden-1)
	g, _ := below.request(t)

	below.pass(t)

	if got := below.golden(t, g.ID); got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "speaks wire") ||
		below.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a host below the wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			below.wire.count(nodeapi.CommandGoldenBuild))
	}

	unminted := newAppBuildWith(t, nodeapi.Version, workspacectl.WithWriteAccess(nil))
	g, _ = unminted.request(t)

	unminted.pass(t)

	if got := unminted.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "nothing here mints") || unminted.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("nothing to mint its token: the golden is %s (%q), %d launches", got.State, got.Detail,
			unminted.wire.count(nodeapi.CommandGoldenBuild))
	}

	moved := newAppBuild(t, nodeapi.Version)
	moved.access.repoID = 9999
	mg, _ := moved.request(t)

	moved.pass(t)
	moved.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldNotYet})
	moved.pass(t)
	moved.pass(t)

	got := moved.golden(t, mg.ID)
	if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "not the one its name names now") {
		t.Errorf("a repository that moved: the golden is %s (%q)", got.State, got.Detail)
	}

	if poll := moved.lastAsked(nodeapi.CommandGoldenHeld); poll != nil {
		t.Errorf("a token for another repository was carried: %+v", poll.Deliveries.Kinds())
	}

	if log := moved.access.log(); !contains(log, "revoke ghs_build-1") {
		t.Errorf("the token minted for another repository was never revoked: %v", log)
	}
}

func contains(log []string, e string) bool {
	for _, l := range log {
		if l == e {
			return true
		}
	}

	return false
}

func slicesHasPrefix(log []string, prefix string) bool {
	for _, l := range log {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}

	return false
}
