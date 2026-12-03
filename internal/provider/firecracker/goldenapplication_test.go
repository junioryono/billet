package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

const (
	appCommit     = "0123456789abcdef0123456789abcdef01234567"
	appDigest     = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	buildTokenVal = "ghs_BUILD-TOKEN-DO-NOT-LEAK"
)

// anApplicationBuild is a golden build that brings an application up in its guest.
func anApplicationBuild() provider.Spec {
	spec := aGoldenBuild()
	spec.Application = &provider.GoldenApplication{Declaration: `{"version":1}`, Commit: appCommit, Digest: appDigest,
		Repository: "acme/widgets", RepositoryID: 7777}

	return spec
}

func aBuildToken(repository string) agentauth.RepositoryToken {
	return agentauth.RepositoryToken{Repository: repository, Token: agentauth.Secret(buildTokenVal),
		Expiration: time.Now().Add(time.Hour).Truncate(time.Second)}
}

// AN APPLICATION'S BUILD IS RECORDED BEFORE ITS GUEST STARTS, AND ITS GUEST IS TOLD WHAT NAMES
// IT AND NOTHING IT HOLDS (#518): the repository, the commit and the digest, never the
// declaration (which the guest reads from the commit it clones) and never a token.
func TestAnApplicationsBuildIsToldWhatNamesIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchSpec(t, anApplicationBuild())

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if res.Application == nil || res.Application.Repository != "acme/widgets" || res.Application.Commit != appCommit ||
		res.Application.Digest != appDigest || res.Application.RepositoryID != 7777 {
		t.Errorf("the build's jail records %+v", res.Application)
	}

	vmm.mu.Lock()
	defer vmm.mu.Unlock()

	found := false

	for _, p := range vmm.puts {
		if p.path != "/mmds" {
			continue
		}

		raw, err := json.Marshal(p.body)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(raw), `"golden-commit":"`+appCommit+`"`) &&
			strings.Contains(string(raw), `"golden-digest":"`+appDigest+`"`) &&
			strings.Contains(string(raw), `"golden-repository":"acme/widgets"`) &&
			strings.Contains(string(raw), `"golden-application":"1"`) {
			found = true
		}

		if strings.Contains(string(raw), `"version"`) || strings.Contains(string(raw), buildTokenVal) ||
			namesKey(p.body, "repository-token") {
			t.Errorf("the build's metadata carries its declaration or a token: %s", raw)
		}
	}

	if !found {
		t.Error("the build's metadata does not name its application")
	}
}

// A BUILD'S TOKEN REACHES ONLY A JAIL RECORDED AS THAT REPOSITORY'S APPLICATION BUILD, through
// its receiver, once; a receiver not yet listening is asked again, and nothing quotes it.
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
		h   *harness
		r   *fakeReceiver
		tok agentauth.RepositoryToken
	}{
		"a job's guest":               {job, jobReceiver, aBuildToken("acme/widgets")},
		"a golden of its image alone": {plain, plainReceiver, aBuildToken("acme/widgets")},
	} {
		err := c.h.p.PushBuildToken(t.Context(), theInstance, c.tok)
		if err == nil || !strings.Contains(err.Error(), "not recorded as an application's golden build") ||
			strings.Contains(err.Error(), buildTokenVal) || c.r.dialled() != 0 {
			t.Errorf("%s: PushBuildToken = %v, its receiver dialled %d times", name, err, c.r.dialled())
		}
	}

	h := newHarness(t)
	h.launchSpec(t, anApplicationBuild())

	receiver := &fakeReceiver{}
	h.p.secretsDialer = receiver.dial

	if err := h.p.PushBuildToken(t.Context(), theInstance, aBuildToken("acme/gadgets")); err == nil ||
		!strings.Contains(err.Error(), "so it is given no token for") || receiver.dialled() != 0 {
		t.Errorf("another repository's token: %v, its receiver dialled %d times", err, receiver.dialled())
	}

	// A RECEIVER NOT YET LISTENING is asked again, and holds nothing meanwhile.
	h.p.secretsDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		return nil, provider.ErrNoGuestListener
	}

	if err := h.p.PushBuildToken(t.Context(), theInstance, aBuildToken("acme/widgets")); !errors.Is(err,
		provider.ErrBuildTokenNotYet) {
		t.Errorf("a receiver not yet listening: %v, want ErrBuildTokenNotYet", err)
	}

	h.p.secretsDialer = receiver.dial

	if err := h.p.PushBuildToken(t.Context(), theInstance, aBuildToken("acme/widgets")); err != nil {
		t.Fatalf("PushBuildToken: %v", err)
	}

	receiver.mu.Lock()
	tokens := receiver.tokens
	receiver.mu.Unlock()

	if len(tokens) != 1 || heldToken(t, tokens[0]).Token.Reveal() != buildTokenVal {
		t.Fatalf("the receiver was handed %d tokens", len(tokens))
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || !res.BuildTokenHeld {
		t.Errorf("a token held is not recorded so: %+v, %v", res, err)
	}

	// HELD ONCE: a poll asked again pushes none twice.
	if err := h.p.PushBuildToken(t.Context(), theInstance, aBuildToken("acme/widgets")); err != nil ||
		receiver.dialled() != 1 {
		t.Errorf("a second push: %v, the receiver dialled %d times, want once", err, receiver.dialled())
	}
}

// A BUILD'S HOLD IS ASKED ONCE AND ANSWERED AS ITS GUEST SAYS (#518): not yet listening, held
// claiming what it built, held claiming none (a guest older than the claim), or unfit for its
// reason; and whether its token is held, as the jail records it.
func TestABuildsHoldIsAnsweredAsItsGuestSays(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		set  func(*fakeHold)
		want provider.GoldenHold
	}{
		"not yet listening": {func(f *fakeHold) { f.silent = true }, provider.GoldenHold{State: provider.HoldNotYet}},
		"held, claiming what it built": {func(f *fakeHold) { f.claim = appCommit + " " + appDigest },
			provider.GoldenHold{State: provider.HoldHeld, Commit: appCommit, Digest: appDigest}},
		"held, claiming none": {func(*fakeHold) {}, provider.GoldenHold{State: provider.HoldHeld}},
		"unfit for its build": {func(f *fakeHold) { f.unfit = guesthold.RefusedBuild }, provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}},
		"unfit for its token": {func(f *fakeHold) { f.unfit = guesthold.RefusedToken }, provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedToken}},
	} {
		h := newHarness(t)
		h.launchSpec(t, anApplicationBuild())
		c.set(h.hold)

		got, err := h.p.GoldenHold(t.Context(), theInstance)
		if err != nil || got != c.want {
			t.Errorf("%s: GoldenHold = %+v, %v, want %+v", name, got, err, c.want)
		}
	}

	// THE TOKEN HELD, as the jail records it.
	h := newHarness(t)
	h.launchSpec(t, anApplicationBuild())
	h.hold.claim = appCommit + " " + appDigest
	h.p.secretsDialer = (&fakeReceiver{}).dial

	if err := h.p.PushBuildToken(t.Context(), theInstance, aBuildToken("acme/widgets")); err != nil {
		t.Fatal(err)
	}

	if got, err := h.p.GoldenHold(t.Context(), theInstance); err != nil || !got.TokenHeld {
		t.Errorf("GoldenHold after the token was held = %+v, %v", got, err)
	}
}
