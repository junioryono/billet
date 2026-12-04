package firecracker

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

const (
	appCommit     = "0123456789abcdef0123456789abcdef01234567"
	appDigest     = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	buildTokenVal = "ghs_BUILD-TOKEN-DO-NOT-LEAK"
	appRepoID     = 7777
)

var buildTokenExpiry = time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)

// anApplicationBuild is a golden build that brings an application up in its guest. Its
// declaration carries a marker no metadata key or value could hold by chance.
func anApplicationBuild() provider.Spec {
	spec := aGoldenBuild()
	spec.Application = &provider.GoldenApplication{Declaration: `{"version":1,"marker":"DECLARATION-MARKER"}`,
		Commit: appCommit, Digest: appDigest, Repository: "acme/widgets", RepositoryID: appRepoID,
		BuildTimeout: 20 * time.Minute}

	// ITS BUILD'S NETWORK, listed: GitHub's runner endpoints and what its declaration names.
	policy, err := egress.Compile([]string{"registry.npmjs.org"})
	if err != nil {
		panic(err)
	}

	spec.Egress = policy

	return spec
}

// appHarness is a harness that can apply a list, as an application's build needs.
func appHarness(t *testing.T) *harness {
	t.Helper()

	h, _ := egressHarness(t, &egressKernel{})

	return h
}

// AN APPLICATION'S BUILD RUNS ONLY ON A LISTED NETWORK, AND ONLY IT CARRIES ONE (#518): one
// with no list, or an open one, is refused before anything is made, and a golden of its image
// alone carries none, as before.
func TestAnApplicationsBuildRunsOnlyListed(t *testing.T) {
	t.Parallel()

	open := anApplicationBuild()
	open.Egress = egress.Observe()

	unlisted := anApplicationBuild()
	unlisted.Egress = nil

	plain := aGoldenBuild()
	plain.Egress = anApplicationBuild().Egress

	untimed := anApplicationBuild()
	untimed.Application.BuildTimeout = 0

	for name, c := range map[string]struct {
		spec provider.Spec
		says string
	}{
		"an application's build with no network": {unlisted, "runs only on a listed network"},
		"an application's build on an open one":  {open, "runs only on a listed network"},
		"a golden of its image alone, listed":    {plain, "a network policy"},
		"an application's build with no timeout": {untimed, "no build.timeout"},
	} {
		if err := checkGoldenBuild(c.spec); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: checkGoldenBuild = %v, want it refused saying %q", name, err, c.says)
		}
	}

	if err := checkGoldenBuild(anApplicationBuild()); err != nil {
		t.Errorf("an application's build on its listed network: %v", err)
	}

	if err := checkGoldenBuild(aGoldenBuild()); err != nil {
		t.Errorf("a golden of its image alone on none: %v", err)
	}
}

func theApplication() provider.GoldenApplication { return *anApplicationBuild().Application }

func aBuildToken(repository string) agentauth.RepositoryToken {
	return agentauth.RepositoryToken{Repository: repository, Token: agentauth.Secret(buildTokenVal),
		Expiration: buildTokenExpiry}
}

// buildRecord reads what the build's jail records, failing the test on a read error.
func buildRecord(t *testing.T, h *harness) resources {
	t.Helper()

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	return res
}

// AN APPLICATION'S BUILD IS RECORDED BEFORE ITS GUEST STARTS, AND ITS GUEST IS TOLD WHAT NAMES
// IT AND NOTHING IT HOLDS (#518): its metadata is exactly the hold's keys and the repository,
// the commit and the digest, never the declaration (which the guest reads from the commit it
// clones) and never a token.
func TestAnApplicationsBuildIsToldWhatNamesIt(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, _ := egressHarness(t, k)

	var (
		vmm            *fakeVMM
		atJailer       *applicationRecord
		listedAtJailer bool
	)

	h.mu.Lock()
	h.onJailer = func(id string) {
		// WHAT THE JAIL RECORDS AS THE JAILER STARTS THE VMM, before any guest runs, and the
		// list already bound to the build's tap.
		if res, err := resourcesOf(h.p.jailFor(theInstance)); err == nil {
			atJailer = res.Application
		}

		listedAtJailer = k.holds(": jump job_" + theInstance)

		vmm = h.serveVMM(t, id)
	}
	h.mu.Unlock()

	if _, err := h.p.Launch(t.Context(), anApplicationBuild()); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if !listedAtJailer {
		t.Errorf("the build's VMM was started before its list was bound to its tap: %q", k.all())
	}

	want := applicationRecord{Repository: "acme/widgets", RepositoryID: appRepoID, Commit: appCommit, Digest: appDigest}
	if atJailer == nil || *atJailer != want {
		t.Errorf("the build's jail recorded %+v as its VMM was started, want %+v", atJailer, want)
	}

	vmm.mu.Lock()
	defer vmm.mu.Unlock()

	var named []map[string]any

	for _, p := range vmm.puts {
		if p.path == "/mmds" {
			named = append(named, billetMetadata(t, p.body))
		}
	}

	wantKeys := map[string]any{"contract": GuestContract, "runner-name": anApplicationBuild().Name,
		"hold-for-capture": "1", "golden-application": "1", "golden-repository": "acme/widgets",
		"golden-commit": appCommit, "golden-digest": appDigest, "golden-build-timeout": "1200"}

	if len(named) != 1 || !maps.Equal(named[0], wantKeys) {
		t.Errorf("the build's metadata is %v, want exactly %v", named, wantKeys)
	}
}

// A BUILD'S TOKEN IS RECORDED, BY FINGERPRINT AND EXPIRY, BEFORE A BYTE OF IT REACHES ITS
// GUEST (#518), and stays recorded whatever the guest answers: a receiver that refuses it
// leaves it recorded and not held, and the next push dials again without recording it twice.
func TestABuildsTokenIsRecordedBeforeItReachesItsGuest(t *testing.T) {
	t.Parallel()

	h := appHarness(t)
	h.launchSpec(t, anApplicationBuild())

	receiver := &fakeReceiver{}
	h.p.secretsDialer = receiver.dial

	want := pushedToken{Fingerprint: agentauth.TokenFingerprint(buildTokenVal), ExpiresAt: buildTokenExpiry}

	var atPush []pushedToken

	receiver.answerTokens(func(doc []byte) guestsecrets.TokenAnswer {
		res, err := resourcesOf(h.p.jailFor(theInstance))
		if err == nil {
			atPush = slices.Clone(res.BuildTokens)
		}

		return refuseTokens(doc)
	})

	err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets"))
	if err == nil || !strings.Contains(err.Error(), "did not hold its build's token") ||
		strings.Contains(err.Error(), buildTokenVal) {
		t.Fatalf("a token the receiver refused: %v, want its refusal quoting nothing", err)
	}

	if !slices.Equal(atPush, []pushedToken{want}) {
		t.Errorf("as the receiver was handed the token the jail recorded %v, want %v", atPush, []pushedToken{want})
	}

	if res := buildRecord(t, h); res.BuildTokenHeld || !slices.Equal(res.BuildTokens, []pushedToken{want}) {
		t.Errorf("a refused token is recorded held %t, tokens %v", res.BuildTokenHeld, res.BuildTokens)
	}

	receiver.answerTokens(nil)

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil ||
		receiver.dialled() != 2 {
		t.Fatalf("pushed again: %v, the receiver dialled %d times, want twice", err, receiver.dialled())
	}

	if res := buildRecord(t, h); !res.BuildTokenHeld || !slices.Equal(res.BuildTokens, []pushedToken{want}) {
		t.Errorf("the token held is recorded held %t, tokens %v, want it once", res.BuildTokenHeld, res.BuildTokens)
	}
}

// A BUILD'S TOKEN REACHES ONLY A JAIL RECORDED AS THAT REPOSITORY'S APPLICATION BUILD, by name
// and by GitHub's id, not yet captured and with room in its record, through its receiver,
// once; a receiver not yet listening is asked again and records nothing; and nothing quotes it.
func TestABuildsTokenReachesOnlyItsOwnBuild(t *testing.T) {
	t.Parallel()

	job := newHarness(t)
	job.launch(t)
	jobReceiver := &fakeReceiver{}
	job.p.secretsDialer = jobReceiver.dial

	plain := newHarness(t)
	plain.launchGolden(t)
	plainReceiver := &fakeReceiver{}
	plain.p.secretsDialer = plainReceiver.dial

	for name, c := range map[string]struct {
		h *harness
		r *fakeReceiver
	}{
		"a job's guest":               {job, jobReceiver},
		"a golden of its image alone": {plain, plainReceiver},
	} {
		err := c.h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets"))
		if err == nil || !strings.Contains(err.Error(), "not recorded as an application's golden build") ||
			strings.Contains(err.Error(), buildTokenVal) || c.r.dialled() != 0 {
			t.Errorf("%s: PushBuildToken = %v, its receiver dialled %d times", name, err, c.r.dialled())
		}
	}

	h := appHarness(t)
	h.launchSpec(t, anApplicationBuild())

	receiver := &fakeReceiver{}
	h.p.secretsDialer = receiver.dial

	for name, c := range map[string]struct {
		id         int64
		repository string
	}{
		"another repository's name":      {appRepoID, "acme/gadgets"},
		"another repository's GitHub id": {appRepoID + 1, "acme/widgets"},
	} {
		if err := h.p.PushBuildToken(t.Context(), theInstance, c.id, aBuildToken(c.repository)); err == nil ||
			!strings.Contains(err.Error(), "so it is given no token for") || receiver.dialled() != 0 {
			t.Errorf("%s: %v, its receiver dialled %d times", name, err, receiver.dialled())
		}
	}

	// A RECEIVER NOT YET LISTENING is asked again, and records nothing meanwhile.
	h.p.secretsDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		return nil, provider.ErrNoGuestListener
	}

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); !errors.Is(err,
		provider.ErrBuildTokenNotYet) || len(buildRecord(t, h).BuildTokens) != 0 {
		t.Errorf("a receiver not yet listening: %v, recorded %v; want ErrBuildTokenNotYet and nothing recorded", err,
			buildRecord(t, h).BuildTokens)
	}

	// A RECORD WITH NO ROOM, or a capture begun, is given no token at all; one whose guest
	// holds its token already is pushed nothing, captured or not.
	for name, c := range map[string]struct {
		set  func(*resources)
		says string
	}{
		"a record of every token a build is pushed": {func(res *resources) {
			for i := range provider.MaxBuildTokens {
				res.BuildTokens = append(res.BuildTokens, pushedToken{Fingerprint: agentauth.TokenFingerprint(
					strings.Repeat("x", i+1)), ExpiresAt: buildTokenExpiry})
			}
		}, "all a build is pushed"},
		"a capture begun": {func(res *resources) { res.Captures = []string{"g20261203090000"} }, "being captured"},
		"a capture begun, its token held": {func(res *resources) {
			res.Captures, res.BuildTokenHeld = []string{"g20261203090000"}, true
		}, ""},
	} {
		full := appHarness(t)
		full.launchSpec(t, anApplicationBuild())

		r := &fakeReceiver{}
		full.p.secretsDialer = r.dial

		res := buildRecord(t, full)
		c.set(&res)

		if err := full.p.writeResources(full.p.jailFor(theInstance), res); err != nil {
			t.Fatal(err)
		}

		err := full.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets"))
		if (c.says == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.says)) ||
			r.dialled() != 0 {
			t.Errorf("%s: PushBuildToken = %v (want %q), its receiver dialled %d times", name, err, c.says,
				r.dialled())
		}
	}

	h.p.secretsDialer = receiver.dial

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil {
		t.Fatalf("PushBuildToken: %v", err)
	}

	if tokens := receiver.heldTokens(); len(tokens) != 1 || heldToken(t, tokens[0]).Token.Reveal() != buildTokenVal {
		t.Fatalf("the receiver was handed %d tokens", len(tokens))
	}

	// HELD ONCE: a poll asked again pushes none twice.
	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil ||
		receiver.dialled() != 1 {
		t.Errorf("a second push: %v, the receiver dialled %d times, want once", err, receiver.dialled())
	}
}

// A WORKSPACE'S TOKEN AND SECRETS NEVER REACH A BUILD'S GUEST: its jail is no workspace's, so
// neither is pushed.
func TestAWorkspacesDeliveriesNeverReachABuild(t *testing.T) {
	t.Parallel()

	h := appHarness(t)
	h.launchSpec(t, anApplicationBuild())

	receiver := &fakeReceiver{}
	h.p.secretsDialer = receiver.dial

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, "ws-1", aBuildToken("acme/widgets")); err == nil ||
		!strings.Contains(err.Error(), "not a workspace's microVM") {
		t.Errorf("a workspace's token to a build: %v", err)
	}

	if _, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, "ws-1",
		guestsecrets.Set{Epoch: 1, Sequence: 1}); err == nil || !strings.Contains(err.Error(), "not a workspace's microVM") {
		t.Errorf("a workspace's secrets to a build: %v", err)
	}

	if receiver.dialled() != 0 {
		t.Errorf("the build's receiver was dialled %d times", receiver.dialled())
	}
}

// A BUILD'S HOLD IS ANSWERED AS ITS GUEST SAYS (#518): not yet listening, held claiming what it
// built, held claiming none (a guest older than the claim, which hangs up twice), unfit for its
// reason, or an answer that is none, could-not-tell; a claim whose connection is cut once is
// asked again; and whether its token is held, and every token recorded, as the jail records
// them.
func TestABuildsHoldIsAnsweredAsItsGuestSays(t *testing.T) {
	t.Parallel()

	same := func(a, b provider.GoldenHold) bool {
		return a.State == b.State && a.Reason == b.Reason && a.Commit == b.Commit && a.Digest == b.Digest &&
			a.TokenHeld == b.TokenHeld && slices.Equal(a.Tokens, b.Tokens)
	}

	for name, c := range map[string]struct {
		set    func(*fakeHold)
		want   provider.GoldenHold
		claims int
	}{
		"not yet listening": {func(f *fakeHold) { f.silent = true }, provider.GoldenHold{State: provider.HoldNotYet}, 0},
		"held, claiming what it built": {func(f *fakeHold) { f.claim = appCommit + " " + appDigest },
			provider.GoldenHold{State: provider.HoldHeld, Commit: appCommit, Digest: appDigest}, 1},
		"held, its claim cut once": {func(f *fakeHold) { f.claim, f.dropClaims = appCommit+" "+appDigest, 1 },
			provider.GoldenHold{State: provider.HoldHeld, Commit: appCommit, Digest: appDigest}, 2},
		"held, claiming none": {func(*fakeHold) {}, provider.GoldenHold{State: provider.HoldHeld}, 2},
		"held, a guest that starts no stack": {func(f *fakeHold) { f.claim, f.noStarts = appCommit+" "+appDigest, true },
			provider.GoldenHold{State: provider.HoldHeld}, 1},
		"unfit for its build": {func(f *fakeHold) { f.unfit = guesthold.RefusedBuild },
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, 0},
		"unfit for its token": {func(f *fakeHold) { f.unfit = guesthold.RefusedToken },
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedToken}, 0},
	} {
		h := appHarness(t)
		h.launchSpec(t, anApplicationBuild())
		c.set(h.hold)

		got, err := h.p.GoldenHold(t.Context(), theInstance)
		if err != nil || !same(got, c.want) {
			t.Errorf("%s: GoldenHold = %+v, %v, want %+v", name, got, err, c.want)
		}

		asked := 0

		for _, e := range h.hold.events() {
			if e == "claim "+theInstance {
				asked++
			}
		}

		if asked != c.claims {
			t.Errorf("%s: the claim was asked %d times, want %d", name, asked, c.claims)
		}
	}

	// A CLAIM THAT IS NONE is could-not-tell, never a place.
	garbled := appHarness(t)
	garbled.launchSpec(t, anApplicationBuild())
	garbled.hold.claim = "main " + appDigest

	if got, err := garbled.p.GoldenHold(t.Context(), theInstance); err == nil ||
		!strings.Contains(err.Error(), "ask "+theInstance+"'s hold") || !errors.Is(err, guesthold.ErrNotHeld) {
		t.Errorf("a claim that is none answered %+v, %v", got, err)
	}

	// THE TOKEN HELD, AND RECORDED, as the jail records them.
	h := appHarness(t)
	h.launchSpec(t, anApplicationBuild())
	h.hold.claim = appCommit + " " + appDigest
	h.p.secretsDialer = (&fakeReceiver{}).dial

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil {
		t.Fatal(err)
	}

	want := []provider.PushedToken{{Fingerprint: agentauth.TokenFingerprint(buildTokenVal), ExpiresAt: buildTokenExpiry}}

	if got, err := h.p.GoldenHold(t.Context(), theInstance); err != nil || !got.TokenHeld ||
		!slices.Equal(got.Tokens, want) {
		t.Errorf("GoldenHold after the token was held = %+v, %v", got, err)
	}

	// A CAPTURE BEGUN IS ASKED LIKE ANY OTHER, never answered from the record: a guest a
	// failed capture left paused answers nothing, and is never captured again here.
	h.hold.mu.Lock()
	h.hold.silent = true
	h.hold.mu.Unlock()

	res := buildRecord(t, h)
	res.Captures = []string{"g20261203090000"}

	if err := h.p.writeResources(h.p.jailFor(theInstance), res); err != nil {
		t.Fatal(err)
	}

	if got, err := h.p.GoldenHold(t.Context(), theInstance); err != nil || got.State != provider.HoldNotYet {
		t.Errorf("GoldenHold of a silent guest once a capture began = %+v, %v, want not yet", got, err)
	}
}

// AN APPLICATION'S BUILD IS CAPTURED ONLY BY A CAPTURE NAMING ITS APPLICATION AND CLEARING
// EVERY TOKEN ITS JAIL RECORDS, each revoked or past its expiry on this host's clock (#518):
// the plain capture an older control plane asks is refused, and so is one naming another
// application by any of its four fields, leaving a token uncleared, or clearing one as expired
// before this host's clock says so, each before the guest is paused; once captured, no token
// is pushed to it. A build of its image alone is never captured as an application's.
func TestAnApplicationsBuildIsCapturedOnlyClearingItsTokens(t *testing.T) {
	t.Parallel()

	h := appHarness(t)
	_, vmm := h.launchSpec(t, anApplicationBuild())
	h.hold.claim = appCommit + " " + appDigest
	h.p.secretsDialer = (&fakeReceiver{}).dial

	now := buildTokenExpiry.Add(-time.Hour)
	h.p.buildClock = func() time.Time { return now }

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil {
		t.Fatal(err)
	}

	fingerprint := agentauth.TokenFingerprint(buildTokenVal)
	revoked := []provider.ClearedToken{{Fingerprint: fingerprint, Revoked: true}}

	another := func(set func(*provider.GoldenApplication)) provider.GoldenApplication {
		a := theApplication()
		set(&a)

		return a
	}

	captureWith := func(app provider.GoldenApplication, cleared []provider.ClearedToken) func() error {
		return func() error {
			_, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, app, cleared)

			return err
		}
	}

	for name, c := range map[string]struct {
		capture func() error
		says    string
		is      error
	}{
		"the plain capture": {func() error {
			_, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)

			return err
		}, "captured only by a capture naming its application", nil},
		"another repository": {captureWith(another(func(a *provider.GoldenApplication) {
			a.Repository = "acme/gadgets"
		}), revoked), "another application", nil},
		"another repository id": {captureWith(another(func(a *provider.GoldenApplication) {
			a.RepositoryID++
		}), revoked), "another application", nil},
		"another commit": {captureWith(another(func(a *provider.GoldenApplication) {
			a.Commit = strings.Repeat("f", 40)
		}), revoked), "another application", nil},
		"another declaration": {captureWith(another(func(a *provider.GoldenApplication) {
			a.Digest = "sha256:" + strings.Repeat("f", 64)
		}), revoked), "another application", nil},
		"nothing cleared": {captureWith(theApplication(), nil), "", errTokenUncleared},
		"another cleared": {captureWith(theApplication(), []provider.ClearedToken{{
			Fingerprint: agentauth.TokenFingerprint("ghs_another"), Revoked: true,
		}}), "", errTokenUncleared},
		"cleared as expired before it is here": {captureWith(theApplication(), []provider.ClearedToken{{
			Fingerprint: fingerprint,
		}}), "", errTokenLive},
	} {
		err := c.capture()

		switch {
		case err == nil:
			t.Errorf("%s captured the build", name)
		case c.is != nil && !errors.Is(err, c.is):
			t.Errorf("%s: %v, want %v", name, err, c.is)
		case c.says != "" && !strings.Contains(err.Error(), c.says):
			t.Errorf("%s: %v, want it saying %q", name, err, c.says)
		}

		if paused(vmm) {
			t.Fatalf("%s paused the guest", name)
		}
	}

	// A GUEST THAT CLAIMS ANOTHER BUILD AT THE CAPTURE'S OWN RECHECK is never paused, whatever
	// the control plane read before.
	h.hold.mu.Lock()
	h.hold.claim = strings.Repeat("f", 40) + " " + appDigest
	h.hold.mu.Unlock()

	asks := func() int {
		n := 0

		for _, e := range h.hold.events() {
			if e == "claim "+theInstance {
				n++
			}
		}

		return n
	}

	before := asks()

	if _, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(),
		revoked); !errors.Is(err, errClaimMismatch) || paused(vmm) {
		t.Fatalf("a guest claiming another build at the recheck: %v, paused %t", err, paused(vmm))
	}

	// FOR GOOD: the guest is asked once, never again until the recheck's bound runs out.
	if n := asks() - before; n != 1 {
		t.Errorf("a guest claiming another build was asked %d times, want once", n)
	}

	h.hold.mu.Lock()
	h.hold.claim = appCommit + " " + appDigest
	h.hold.mu.Unlock()

	// ASKED AGAIN IMMEDIATELY BEFORE THE PAUSE, once the store is held and the generation
	// recorded: a guest that claims the build at the first recheck and another by the last is
	// never paused, so what its hold recorded as it answered is what a snapshot would hold.
	var recorded []int

	h.hold.mu.Lock()
	h.hold.nextClaims = []string{appCommit + " " + appDigest, strings.Repeat("f", 40) + " " + appDigest}
	h.hold.onClaim = func(string) {
		// WHAT THE JAIL RECORDS OF THE CAPTURE'S GENERATION AS EACH ASK IS ANSWERED.
		r, err := resourcesOf(h.p.jailFor(theInstance))
		if err != nil {
			t.Error(err)
		}

		recorded = append(recorded, len(r.Captures))
	}
	h.hold.mu.Unlock()

	before = asks()
	beforeCaptures := len(buildRecord(t, h).Captures)

	if _, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(),
		revoked); !errors.Is(err, errClaimMismatch) || paused(vmm) {
		t.Fatalf("a guest claiming another build by the last ask: %v, paused %t", err, paused(vmm))
	}

	h.hold.mu.Lock()
	h.hold.onClaim = nil
	h.hold.mu.Unlock()

	if n := asks() - before; n != 2 {
		t.Errorf("a capture asked the claim %d times, want twice, the last before its pause", n)
	}

	// THE LAST ASK AFTER THE GENERATION WAS RECORDED, and that generation forgotten once the
	// guest no longer claimed the build.
	if !slices.Equal(recorded, []int{beforeCaptures, beforeCaptures + 1}) {
		t.Errorf("the jail recorded %v generations as each claim was asked, want %v", recorded,
			[]int{beforeCaptures, beforeCaptures + 1})
	}

	if after := len(buildRecord(t, h).Captures); after != beforeCaptures {
		t.Errorf("the jail records %d generations after the refused capture, want the %d before it", after,
			beforeCaptures)
	}

	// PAST ITS EXPIRY BUT WITHIN THE SKEW HERE, a token cleared as expired is still live.
	now = buildTokenExpiry.Add(time.Minute)

	if _, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(),
		[]provider.ClearedToken{{Fingerprint: fingerprint}}); !errors.Is(err, errTokenLive) {
		t.Fatalf("a token cleared as expired within the skew: %v, want errTokenLive", err)
	}

	// PAST ITS EXPIRY AND THE SKEW HERE, a token cleared as expired is: the capture is taken.
	now = buildTokenExpiry.Add(provider.BuildTokenSkew + time.Second)

	if _, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(),
		[]provider.ClearedToken{{Fingerprint: fingerprint}}); err != nil {
		t.Fatalf("a capture clearing every token: %v", err)
	}

	// THE GUARD ABOVE SEES A PAUSE: the capture that was taken paused its guest.
	if !paused(vmm) {
		t.Fatal("the capture taken never paused its guest, so no refusal above could have been seen pausing one")
	}

	h.hold.mu.Lock()
	h.hold.claim = ""
	h.hold.mu.Unlock()

	res := buildRecord(t, h)
	res.BuildTokenHeld = false

	if err := h.p.writeResources(h.p.jailFor(theInstance), res); err != nil {
		t.Fatal(err)
	}

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, agentauth.RepositoryToken{
		Repository: "acme/widgets", Token: agentauth.Secret("ghs_after"), Expiration: buildTokenExpiry,
	}); err == nil || !strings.Contains(err.Error(), "being captured") {
		t.Errorf("a token pushed after the capture: %v", err)
	}

	plain := newHarness(t)
	plain.launchGolden(t)

	if _, err := plain.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(),
		nil); err == nil || !strings.Contains(err.Error(), "not launched as an application's build") {
		t.Errorf("a build of its image alone captured as an application's: %v", err)
	}
}

// paused says whether the VMM was ever asked to pause its guest.
func paused(v *fakeVMM) bool {
	v.mu.Lock()
	defer v.mu.Unlock()

	for _, p := range v.puts {
		if p.path == "/vm" && p.body["state"] == "Paused" {
			return true
		}
	}

	return false
}

// A BUILD'S TIMEOUT REACHES ITS GUEST IN WHOLE SECONDS, ROUNDED UP (#518): a guest told less
// than its declaration says would give up early.
func TestABuildsTimeoutIsRoundedUpForItsGuest(t *testing.T) {
	t.Parallel()

	for timeout, want := range map[time.Duration]string{
		20 * time.Minute:                   "1200",
		time.Minute + 500*time.Millisecond: "61",
		time.Minute + time.Nanosecond:      "61",
	} {
		spec := anApplicationBuild()
		spec.Application.BuildTimeout = timeout

		doc, err := metadata(spec)
		if err != nil {
			t.Fatal(err)
		}

		if got := billetMetadata(t, doc)["golden-build-timeout"]; got != want {
			t.Errorf("a build.timeout of %s reaches the guest as %v, want %s", timeout, got, want)
		}
	}
}
