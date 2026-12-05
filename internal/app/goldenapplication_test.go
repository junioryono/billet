package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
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

// buildAccess is grantedAccess that mints build tokens, numbered and each an hour long on the
// controller's own clock, for the repository id it is told, and records every mint and
// revocation into events beside the commands the wire was asked. mintErr, when set, is a
// mint's answer instead.
type buildAccess struct {
	grantedAccess

	now func() time.Time

	mu          sync.Mutex
	events      *[]string
	minted      int
	repoID      int64
	revokeFails bool
	mintErr     error
	tokens      map[string]github.RepositoryToken
	// body is what a bearer holds after its prefix, "build" for none.
	body string
}

func (b *buildAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.mintErr != nil {
		return github.RepositoryToken{}, b.mintErr
	}

	b.minted++
	id := b.repoID
	if id == 0 {
		id = 7777
	}

	body := b.body
	if body == "" {
		body = "build"
	}

	bearer := fmt.Sprintf("ghs_%s-%d", body, b.minted)
	*b.events = append(*b.events, "mint "+bearer)

	tok := github.NewRepositoryToken(bearer, b.now().Add(time.Hour), id, repository)

	if b.tokens == nil {
		b.tokens = map[string]github.RepositoryToken{}
	}

	b.tokens[bearer] = tok

	return tok, nil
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

	return slices.Clone(*b.events)
}

func (b *buildAccess) failRevokes(fail bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.revokeFails = fail
}

func (b *buildAccess) failMints(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.mintErr = err
}

// pushed is the record a build's node keeps of a token this access minted, as golden_held
// reports it: its fingerprint, by the one function, and its expiry as GitHub gave it.
func (b *buildAccess) pushed(t *testing.T, bearer string) nodeapi.PushedToken {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	tok, ok := b.tokens[bearer]
	if !ok {
		t.Fatalf("no token %s was minted", bearer)
	}

	return nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint(bearer), ExpiresAt: tok.ExpiresAt()}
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

	return newAppBuildOver(t, hostWire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, opts...)
}

// newAppBuildOver is newAppBuildWith under a configuration the test keeps, and may change.
func newAppBuildOver(
	t *testing.T, hostWire int, cfg *config.WorkspacesConfig, opts ...workspacectl.Option,
) *appBuild {
	t.Helper()

	events := &[]string{}
	offset := &atomic.Int64{}
	clock := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	access := &buildAccess{events: events, now: clock}

	ctl, a, wire := controllerWith(t, cfg, append([]workspacectl.Option{workspacectl.WithWriteAccess(access),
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

// anApplicationRequest is a golden build of acme/web that declares an application.
func anApplicationRequest(t *testing.T) alloc.GoldenBuildRequest {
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

	return alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Application: string(encoded), ApplicationCommit: appBuildCommit, ApplicationDigest: appBuildDigest,
	}
}

// request records a golden build of acme/web that declares an application, past admission.
func (h *appBuild) request(t *testing.T) (workspace.Golden, workspace.Compute) {
	t.Helper()

	g, b, err := h.a.RequestGoldenBuild(t.Context(), anApplicationRequest(t))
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

// pass runs one pass, logging what it reported: a test that reads the error asks passErr.
func (h *appBuild) pass(t *testing.T) {
	t.Helper()

	if err := h.passErr(t); err != nil {
		t.Logf("the pass reported: %v", err)
	}
}

func (h *appBuild) passErr(t *testing.T) error {
	t.Helper()

	return h.ctl.Pass(t.Context())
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

// carried is the build token the last poll carried, empty for none.
func (h *appBuild) carried() string {
	poll := h.lastAsked(nodeapi.CommandGoldenHeld)
	if poll == nil || len(poll.Deliveries) == 0 {
		return ""
	}

	return poll.Deliveries[0].Token.Reveal()
}

// held is the guest at its hold claiming the admitted application, its node recording the
// tokens given, and saying it holds one when any is.
func held(tokens ...nodeapi.PushedToken) *nodeapi.GoldenHold {
	return &nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: appBuildCommit, Digest: appBuildDigest,
		TokenHeld: len(tokens) > 0, Tokens: tokens}
}

// notYet is the guest not yet at its hold, its node recording the tokens given.
func notYet(tokens ...nodeapi.PushedToken) *nodeapi.GoldenHold {
	return &nodeapi.GoldenHold{State: nodeapi.HoldNotYet, TokenHeld: len(tokens) > 0, Tokens: tokens}
}

func indexOf(log []string, e string) int { return slices.Index(log, e) }

func countPrefix(log []string, prefix string) int {
	n := 0

	for _, l := range log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}

	return n
}

// launchAndHear launches a build and polls it once, not yet at its hold and holding no token:
// the first poll a process asks carries none, until its node has said the guest holds none.
func (h *appBuild) launchAndHear(t *testing.T) {
	t.Helper()

	h.holdAnswers(notYet())
	h.pass(t)
	h.pass(t)

	if got := h.carried(); got != "" || h.lastAsked(nodeapi.CommandGoldenHeld) == nil {
		t.Fatalf("the first poll carried %q", got)
	}
}

// AN APPLICATION'S BUILD IS LAUNCHED NAMING ITS APPLICATION, ITS GUEST HANDED ONE TOKEN ONCE ITS
// NODE SAYS IT HOLDS NONE AND UNTIL IT SAYS IT HOLDS ONE, AND CAPTURED ONLY AT ITS HOLD CLAIMING
// THAT APPLICATION, ONCE EVERY TOKEN MINTED FOR IT IS PROVED REVOKED, BY A CAPTURE NAMING THE
// APPLICATION AND CLEARING EVERY TOKEN ITS NODE RECORDED AS REVOKED (#518).
func TestAnApplicationsBuildIsCapturedOnlyClearingItsTokens(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)

	h.launchAndHear(t)

	launch := h.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil || !reflect.DeepEqual(*launch.Application, nodeapi.GoldenApplication{
		Declaration: g.Application, Commit: appBuildCommit, Digest: appBuildDigest, Repository: "acme/web",
		RepositoryID: 7777,
	}) || len(launch.Deliveries) != 0 {
		t.Fatalf("the build was launched as %+v", launch)
	}

	if floor := h.wire.floors[nodeapi.CommandGoldenBuild]; floor != nodeapi.VersionApplicationStarts {
		t.Errorf("the launch was held to wire %d, want %d", floor, nodeapi.VersionApplicationStarts)
	}

	// HEARD HOLDING NONE: each poll carries the build's one token.
	h.pass(t)
	h.pass(t)

	poll := h.lastAsked(nodeapi.CommandGoldenHeld)
	if poll == nil || poll.Application == nil || len(poll.Deliveries) != 1 ||
		poll.Deliveries[0].Kind != nodeapi.DeliveryGoldenBuildToken || poll.Deliveries[0].Repository != "acme/web" ||
		poll.Deliveries[0].Token.Reveal() != "ghs_build-1" {
		t.Fatalf("the poll asked %+v", poll)
	}

	if floor := h.wire.floors[nodeapi.CommandGoldenHeld]; floor != nodeapi.VersionApplicationStarts {
		t.Errorf("the poll was held to wire %d, want %d", floor, nodeapi.VersionApplicationStarts)
	}

	recorded := h.access.pushed(t, "ghs_build-1")

	// ONCE ITS NODE SAYS ITS GUEST HOLDS IT, no poll carries it again.
	h.holdAnswers(notYet(recorded))
	h.pass(t)
	h.pass(t)

	if got := h.carried(); got != "" {
		t.Errorf("a poll after the token was held carried %q", got)
	}

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Fatal("a build not at its hold was captured")
	}

	// AT ITS HOLD, REVOCATION BEFORE CAPTURE, failed and then proved.
	h.access.failRevokes(true)
	h.holdAnswers(held(recorded))

	if err := h.passErr(t); err == nil || !strings.Contains(err.Error(), "revoke a golden build's token") {
		t.Fatalf("a pass whose revocation failed reported %v", err)
	}

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Fatal("a build was captured while its token's revocation was not proved")
	}

	h.access.failRevokes(false)
	h.pass(t)

	log := h.access.log()
	revoked, captured := indexOf(log, "revoke ghs_build-1"), indexOf(log, string(nodeapi.CommandGoldenCapture))

	if countPrefix(log, "mint ") != 1 || revoked < 0 || captured < revoked {
		t.Errorf("minted %d, revoked at %d, captured at %d, want one mint, revoked before the capture: %v",
			countPrefix(log, "mint "), revoked, captured, log)
	}

	capture := h.lastAsked(nodeapi.CommandGoldenCapture)
	if capture == nil || capture.Application == nil || capture.Application.Commit != appBuildCommit ||
		!slices.Equal(capture.ClearedTokens, []nodeapi.ClearedToken{{Fingerprint: recorded.Fingerprint,
			Revoked: true}}) {
		t.Errorf("the capture asked %+v, want the application clearing the token its node recorded, revoked",
			capture)
	}

	if floor := h.wire.floors[nodeapi.CommandGoldenCapture]; floor != nodeapi.VersionApplicationStarts {
		t.Errorf("the capture was held to wire %d, want %d", floor, nodeapi.VersionApplicationStarts)
	}
}

// A TOKEN THE BUILD'S NODE RECORDED THAT THIS PROCESS NEVER MINTED, as another controller's
// would be, holds the capture until it expires as GitHub gave it, with the skew to spare, and
// is cleared then as expired, never as revoked.
func TestAnotherProcesssTokenIsWaitedOutBeforeCapture(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	_, b := h.request(t)

	// LAUNCHED BY ANOTHER PROCESS, its guest holding that process's token.
	epoch, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "inc-1")
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), b.ID, epoch)
	}

	if err != nil {
		t.Fatal(err)
	}

	foreign := nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint("ghs_another-process"),
		ExpiresAt: time.Now().Add(30 * time.Minute)}

	h.holdAnswers(held(foreign))
	h.pass(t)

	// SHORT OF ITS EXPIRY, and then past it but short of a whole token's life since it was
	// first seen: still waiting.
	for _, at := range []time.Duration{30*time.Minute + 5*time.Minute - time.Minute, 40 * time.Minute,
		time.Hour + 10*time.Minute - time.Minute} {
		h.offset.Store(int64(at))
		h.pass(t)

		if n := h.wire.count(nodeapi.CommandGoldenCapture); n != 0 {
			t.Fatalf("captured %d times %v on while a token another process pushed could be live", n, at)
		}
	}

	h.offset.Store(int64(time.Hour + 10*time.Minute + time.Minute))
	h.pass(t)

	capture := h.lastAsked(nodeapi.CommandGoldenCapture)
	if capture == nil || !slices.Equal(capture.ClearedTokens, []nodeapi.ClearedToken{{
		Fingerprint: foreign.Fingerprint,
	}}) {
		t.Fatalf("once the token expired the capture asked %+v, want it clearing that token as expired", capture)
	}

	if got := countPrefix(h.access.log(), "mint "); got != 0 {
		t.Errorf("minted %d tokens for a guest its node said holds one", got)
	}
}

// A BUILD ANOTHER PROCESS LAUNCHED IS HANDED A TOKEN BY THIS ONE ONCE ITS NODE SAYS ITS GUEST
// HOLDS NONE, and none before it has heard: what another process minted is the node's record
// to clear, not a reason to give up the build, and a guest that holds one is minted nothing.
func TestABuildAnotherProcessLaunchedIsHandedItsToken(t *testing.T) {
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

	h.holdAnswers(notYet())
	h.pass(t)

	if got := h.carried(); got != "" {
		t.Errorf("the first poll of a build another process launched carried %q", got)
	}

	h.pass(t)

	if got := h.carried(); got != "ghs_build-1" {
		t.Errorf("a poll after its node said the guest holds none carried %q", got)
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
		"claiming another declaration": {&nodeapi.GoldenHold{State: nodeapi.HoldHeld, Commit: appBuildCommit,
			Digest: "sha256:" + strings.Repeat("d", 64)}, "claiming no build of the application"},
		"claiming nothing": {&nodeapi.GoldenHold{State: nodeapi.HoldHeld}, "claiming no build of the application"},
	} {
		h := newAppBuild(t, nodeapi.Version)
		g, _ := h.request(t)

		h.launchAndHear(t)
		h.pass(t)

		if got := h.carried(); got != "ghs_build-1" {
			t.Fatalf("%s: the poll carried %q", name, got)
		}

		h.holdAnswers(c.hold)
		h.pass(t)

		got := h.golden(t, g.ID)
		if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, c.want) {
			t.Errorf("%s: the golden is %s (%q), want failed saying %q", name, got.State, got.Detail, c.want)
		}

		if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
			t.Errorf("%s: a build unfit at its hold was captured", name)
		}

		h.pass(t)

		if log := h.access.log(); indexOf(log, "revoke ghs_build-1") < 0 {
			t.Errorf("%s: the failed build's token was never revoked: %v", name, log)
		}
	}
}

// A HOLD'S ANSWER OUTSIDE ITS CLOSED VOCABULARY IS NEVER READ: a node's own words as a reason,
// or a guest said to hold a token none was recorded for, fail nothing and capture nothing.
func TestAHoldAnswerOutsideItsVocabularyIsNeverRead(t *testing.T) {
	t.Parallel()

	for name, hold := range map[string]*nodeapi.GoldenHold{
		"a reason of a node's own": {State: nodeapi.HoldUnfit, Reason: "anything a node says"},
		"a token held, none recorded": {State: nodeapi.HoldHeld, Commit: appBuildCommit, Digest: appBuildDigest,
			TokenHeld: true},
	} {
		h := newAppBuild(t, nodeapi.Version)
		g, _ := h.request(t)

		h.pass(t)
		h.holdAnswers(hold)

		if err := h.passErr(t); err == nil || !strings.Contains(err.Error(), "answer of where builder") {
			t.Errorf("%s: a pass reading it reported %v", name, err)
		}

		if got := h.golden(t, g.ID); got.State != workspace.GoldenBuilding || strings.Contains(got.Detail, "anything") ||
			h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
			t.Errorf("%s: the golden is %s (%q), %d captures", name, got.State, got.Detail,
				h.wire.count(nodeapi.CommandGoldenCapture))
		}
	}
}

// A BUILD'S TOKEN IS CARRIED WHILE IT HAS ITS MARGIN LEFT TO LIVE, ANOTHER MINTED THEN, AND NO
// MORE THAN A FEW: a guest that takes none of them refuses at its hold for its token.
func TestABuildsTokenIsCarriedOnlyWithLifeLeft(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)
	h.launchAndHear(t)

	h.pass(t)

	if got := h.carried(); got != "ghs_build-1" {
		t.Fatalf("the first poll it heard carried %q", got)
	}

	// JUST SHORT OF ITS MARGIN, the same token; just past it, another.
	h.offset.Store(int64(40*time.Minute - time.Minute))
	h.pass(t)

	if got := h.carried(); got != "ghs_build-1" {
		t.Errorf("a poll with more than its margin left carried %q, want the same token", got)
	}

	for step, want := range []string{"ghs_build-2", "ghs_build-3", ""} {
		h.offset.Store(int64(40*time.Minute + time.Minute + time.Duration(step)*41*time.Minute))
		h.pass(t)

		if got := h.carried(); got != want {
			t.Errorf("a poll past token %d's margin carried %q, want %q", step+1, got, want)
		}
	}

	if got := h.golden(t, g.ID); got.State != workspace.GoldenBuilding {
		t.Errorf("a build whose guest took no token is %s (%q); its guest's own refusal ends it", got.State,
			got.Detail)
	}
}

// A MINT THAT FAILS LEAVES THE HOLD READ: the poll asks without a token, and a guest that gave
// up waiting for one fails its golden all the same.
func TestAFailedMintStillReadsTheHold(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	g, _ := h.request(t)
	h.launchAndHear(t)

	h.access.failMints(errors.New("GitHub did not answer"))
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitToken})

	before := h.wire.count(nodeapi.CommandGoldenHeld)
	h.pass(t)

	if h.wire.count(nodeapi.CommandGoldenHeld) != before+1 || h.carried() != "" {
		t.Errorf("a failed mint asked %d polls, the last carrying %q", h.wire.count(nodeapi.CommandGoldenHeld)-before,
			h.carried())
	}

	if got := h.golden(t, g.ID); got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "token") {
		t.Errorf("a guest that gave up on its token: the golden is %s (%q)", got.State, got.Detail)
	}
}

// A POLL OF A BUILD'S HOLD IS BOUNDED: it is asked with a deadline of heldAskBound, so a host
// that never answers costs a pass a few seconds, never the pass.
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

		if err := h.ctl.Pass(t.Context()); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}()

	// A FAILURE GUARD, never a condition: an unbounded poll holds the pass until this.
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("a pass whose poll the host never answered did not end")
	}

	h.wire.mu.Lock()
	left := slices.Clone(h.wire.heldLeft)
	h.wire.mu.Unlock()

	// ROOM FOR WHAT A NODE SPENDS ON ONE (its push's 4 s and its hold's 30 s), and no more.
	if len(left) != 1 || left[0] <= 34*time.Second || left[0] > 35*time.Second {
		t.Errorf("the hanging poll was asked with %v left, want one poll held to 35s", left)
	}

	if h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Error("a build whose hold never answered was captured")
	}
}

// A POLL'S REFUSAL NEVER QUOTES THE TOKEN IT CARRIED, whatever the node said.
func TestAPollsRefusalNeverQuotesItsToken(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	h.request(t)
	h.launchAndHear(t)

	h.wire.mu.Lock()
	h.wire.echoToken = true
	h.wire.mu.Unlock()

	err := h.passErr(t)
	if err == nil || !strings.Contains(err.Error(), "did not say where builder") ||
		strings.Contains(err.Error(), "ghs_build-1") {
		t.Errorf("a poll whose node quoted its token reported %v", err)
	}

	if got := h.carried(); got != "ghs_build-1" {
		t.Fatalf("the poll that was refused carried %q", got)
	}
}

// A TOKEN MINTED FOR ANOTHER REPOSITORY THAN THE GOLDEN'S IS NEVER CARRIED: the golden fails,
// and the token is revoked; and what a refused mint carried, GitHub not confirming it revoked,
// is revoked too.
func TestATokenOfAnotherRepositoryIsNeverCarried(t *testing.T) {
	t.Parallel()

	moved := newAppBuild(t, nodeapi.Version)
	moved.access.repoID = 9999
	g, _ := moved.request(t)

	moved.launchAndHear(t)
	moved.pass(t)

	got := moved.golden(t, g.ID)
	if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "not the one its name names now") {
		t.Errorf("a repository that moved: the golden is %s (%q)", got.State, got.Detail)
	}

	if carried := moved.carried(); carried != "" {
		t.Errorf("a token for another repository was carried: %s", carried)
	}

	moved.pass(t)

	if log := moved.access.log(); indexOf(log, "revoke ghs_build-1") < 0 {
		t.Errorf("the token minted for another repository was never revoked: %v", log)
	}

	refused := newAppBuild(t, nodeapi.Version)
	refused.request(t)
	refused.launchAndHear(t)
	refused.access.failMints(&github.UnrevokedTokens{Tokens: []github.RepositoryToken{
		github.NewRepositoryToken("ghs_overscoped", time.Now().Add(time.Hour), 7777, "acme/web")}})

	refused.pass(t)

	if log := refused.access.log(); indexOf(log, "revoke ghs_overscoped") < 0 {
		t.Errorf("what a refused mint carried was never revoked: %v", log)
	}
}

// A STOPPING CONTROLLER LEAVES ITS BUILDS' TOKENS TO THEIR HOUR: a poll that carried one may
// have handed it to a guest still cloning with it, whatever its node last said, and a
// successor waits out every token the node recorded whether or not it is revoked.
func TestAStoppingControllerLeavesItsBuildsTokens(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	h.request(t)

	// THE FIRST PASSES launch the build, hear it, and poll it with its token, before the loop
	// runs, so no two passes overlap.
	h.launchAndHear(t)
	h.pass(t)

	if log := h.access.log(); indexOf(log, "mint ghs_build-1") < 0 || h.carried() != "ghs_build-1" {
		t.Fatalf("before the controller ran: %v", log)
	}

	polls := h.wire.count(nodeapi.CommandGoldenHeld)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		h.ctl.Run(ctx)
	}()

	// ITS LOOP'S FIRST PASS polls once more, and then it is stopped.
	deadline := time.After(time.Minute)

	for h.wire.count(nodeapi.CommandGoldenHeld) <= polls {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-done:
			t.Fatal("the controller stopped before its loop polled the build")
		case <-deadline:
			cancel()
			t.Fatal("the controller's loop never polled the build")
		}
	}

	cancel()
	<-done

	if log := h.access.log(); countPrefix(log, "revoke ") != 0 {
		t.Errorf("a stopped controller revoked a token a guest may be cloning with: %v", log)
	}
}

// A BUILD IS NEVER LAUNCHED WHERE IT CANNOT BE BUILT: a host process below the wire, or nothing
// to mint its token, fails the golden.
func TestAnApplicationsBuildIsRefusedWhereItCannotBeBuilt(t *testing.T) {
	t.Parallel()

	below := newAppBuild(t, nodeapi.VersionApplicationStarts-1)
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
}

// A TOKEN IS TIMED FROM WHEN THIS PROCESS FIRST SAW IT, whatever its guest's place then: one its
// node reported while the guest was still building is waited out from that poll, not from the
// one that found the guest held.
func TestATokenIsTimedFromWhenItWasFirstSeen(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	_, b := h.request(t)

	epoch, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "inc-1")
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), b.ID, epoch)
	}

	if err != nil {
		t.Fatal(err)
	}

	foreign := nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint("ghs_another-process"),
		ExpiresAt: time.Now().Add(30 * time.Minute)}

	h.holdAnswers(notYet(foreign))
	h.pass(t)

	h.offset.Store(int64(time.Hour + 10*time.Minute + time.Minute))
	h.holdAnswers(held(foreign))
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandGoldenCapture); n == 0 {
		t.Error("a token first seen a whole token's life ago, and past its expiry, still held the capture")
	}
}

// A REVOCATION GITHUB NEVER CONFIRMS HOLDS THE CAPTURE ONLY UNTIL ITS TOKEN COULD BE LIVE NO
// LONGER: the build is then captured, its token cleared as expired, never as revoked.
func TestARevocationNeverConfirmedIsWaitedOut(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t, nodeapi.Version)
	h.request(t)
	h.launchAndHear(t)
	h.pass(t)

	recorded := h.access.pushed(t, "ghs_build-1")

	h.access.failRevokes(true)
	h.holdAnswers(held(recorded))

	if err := h.passErr(t); err == nil || !strings.Contains(err.Error(), "revoke a golden build's token") {
		t.Fatalf("a pass whose revocation failed reported %v", err)
	}

	h.offset.Store(int64(time.Hour + 10*time.Minute + time.Minute))
	h.pass(t)

	capture := h.lastAsked(nodeapi.CommandGoldenCapture)
	if capture == nil || !slices.Equal(capture.ClearedTokens, []nodeapi.ClearedToken{{
		Fingerprint: recorded.Fingerprint,
	}}) {
		t.Errorf("once its token could be live no longer, the capture asked %+v, want it cleared as expired",
			capture)
	}
}
