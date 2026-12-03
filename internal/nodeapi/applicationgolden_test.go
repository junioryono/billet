package nodeapi

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

const (
	agCommit      = "0123456789abcdef0123456789abcdef01234567"
	agDigest      = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	agFingerprint = "sha256:9f31e9044fb956c8fffdedbb088eaff39e82c932b6656be715ebea57b32e781f"
)

func agApplication(t *testing.T) GoldenApplication {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	return GoldenApplication{Declaration: string(raw), Commit: agCommit, Digest: agDigest, Repository: "acme/web",
		RepositoryID: 7777}
}

// AN APPLICATION IS HELD WHOLE (#518): a declaration that reads back, a whole commit, a
// digest, and the repository by name and id; each clause refuses on its own.
func TestAnApplicationIsHeldWhole(t *testing.T) {
	t.Parallel()

	if err := agApplication(t).Check(); err != nil {
		t.Fatalf("a whole application: %v", err)
	}

	for name, c := range map[string]struct {
		set  func(*GoldenApplication)
		says string
	}{
		"no whole commit":       {func(a *GoldenApplication) { a.Commit = "main" }, "no whole commit"},
		"no digest":             {func(a *GoldenApplication) { a.Digest = "md5:x" }, "no sha256 digest"},
		"no repository":         {func(a *GoldenApplication) { a.Repository = "" }, "no repository"},
		"no repository id":      {func(a *GoldenApplication) { a.RepositoryID = 0 }, "no repository"},
		"a declaration of none": {func(a *GoldenApplication) { a.Declaration = `{"version":2}` }, "application"},
	} {
		a := agApplication(t)
		c.set(&a)

		if err := a.Check(); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: Check = %v, want it refused saying %q", name, err, c.says)
		}
	}
}

// A HOLD'S ANSWER IS HELD TO ITS CLOSED VOCABULARY (#518): a state of the set, a reason only
// unfit's and of its set, a claim only held's and whole, and at most MaxBuildTokens tokens
// recorded, each a fingerprint with an expiry.
func TestAHoldsAnswerIsItsClosedVocabulary(t *testing.T) {
	t.Parallel()

	token := PushedToken{Fingerprint: agFingerprint, ExpiresAt: time.Now()}
	full := make([]PushedToken, MaxBuildTokens+1)

	for i := range full {
		full[i] = token
	}

	for name, c := range map[string]struct {
		hold GoldenHold
		ok   bool
	}{
		"held, claiming":           {GoldenHold{State: HoldHeld, Commit: agCommit, Digest: agDigest, Tokens: []PushedToken{token}}, true},
		"held, claiming none":      {GoldenHold{State: HoldHeld}, true},
		"not yet":                  {GoldenHold{State: HoldNotYet, TokenHeld: true}, true},
		"unfit for its claim":      {GoldenHold{State: HoldUnfit, Reason: UnfitClaim}, true},
		"a state nothing defines":  {GoldenHold{State: "paused"}, false},
		"held with a reason":       {GoldenHold{State: HoldHeld, Reason: UnfitBuild}, false},
		"held claiming half":       {GoldenHold{State: HoldHeld, Commit: agCommit}, false},
		"not yet claiming":         {GoldenHold{State: HoldNotYet, Commit: agCommit, Digest: agDigest}, false},
		"unfit for no reason":      {GoldenHold{State: HoldUnfit}, false},
		"unfit for a node's words": {GoldenHold{State: HoldUnfit, Reason: "the guest said so"}, false},
		"unfit claiming":           {GoldenHold{State: HoldUnfit, Reason: UnfitBuild, Commit: agCommit, Digest: agDigest}, false},
		"a token that is no fingerprint": {GoldenHold{State: HoldNotYet,
			Tokens: []PushedToken{{Fingerprint: "ghs_bearer", ExpiresAt: time.Now()}}}, false},
		"a token with no expiry":     {GoldenHold{State: HoldNotYet, Tokens: []PushedToken{{Fingerprint: agFingerprint}}}, false},
		"more tokens than a build's": {GoldenHold{State: HoldNotYet, Tokens: full}, false},
	} {
		if err := c.hold.Check(); (err == nil) != c.ok {
			t.Errorf("%s: Check = %v, want ok %t", name, err, c.ok)
		}
	}
}

// A CAPTURE CLEARS AT MOST A BUILD'S TOKENS, EACH BY A FINGERPRINT.
func TestACaptureClearsFingerprintsAlone(t *testing.T) {
	t.Parallel()

	if err := CheckCleared([]string{agFingerprint}); err != nil {
		t.Errorf("a fingerprint: %v", err)
	}

	if err := CheckCleared([]string{"ghs_bearer"}); err == nil {
		t.Error("a bearer was cleared as a fingerprint")
	}

	full := make([]string, MaxBuildTokens+1)
	for i := range full {
		full[i] = agFingerprint
	}

	if err := CheckCleared(full); err == nil {
		t.Error("more than a build's tokens were cleared")
	}
}

// A RECORDED TOKEN'S FINGERPRINT IS NEVER LOGGED OR FORMATTED, nor in a hold's answer.
func TestARecordedTokenIsNeverRendered(t *testing.T) {
	t.Parallel()

	token := PushedToken{Fingerprint: agFingerprint, ExpiresAt: time.Now()}
	hold := GoldenHold{State: HoldNotYet, Tokens: []PushedToken{token}}

	var logged bytes.Buffer

	slog.New(slog.NewTextHandler(&logged, nil)).Info("hold", "hold", hold, "token", token)

	for name, rendered := range map[string]string{
		"%v": fmt.Sprintf("%v", token), "%+v": fmt.Sprintf("%+v", hold.Tokens), "a log": logged.String(),
	} {
		if strings.Contains(rendered, strings.TrimPrefix(agFingerprint, "sha256:")[:16]) {
			t.Errorf("%s renders the fingerprint: %s", name, rendered)
		}
	}
}

// A BUILD'S TOKEN IS HELD AS A REPOSITORY TOKEN IS: a repository, a token git can be given, an
// expiry, and nothing of another kind.
func TestABuildsTokenDeliveryIsWhole(t *testing.T) {
	t.Parallel()

	whole := func() WorkspaceDelivery {
		return WorkspaceDelivery{Kind: DeliveryGoldenBuildToken, Repository: "acme/web",
			Token: NewCredential("ghs_build"), ExpiresAt: time.Now().Add(time.Hour)}
	}

	if err := whole().Check(); err != nil {
		t.Fatalf("a whole build token: %v", err)
	}

	for name, c := range map[string]struct {
		set  func(*WorkspaceDelivery)
		says string
	}{
		"no repository":      {func(d *WorkspaceDelivery) { d.Repository = "" }, "names no repository"},
		"no token":           {func(d *WorkspaceDelivery) { d.Token = NewCredential("") }, "carries no token"},
		"a token with space": {func(d *WorkspaceDelivery) { d.Token = NewCredential("ghs_a b") }, "a space"},
		"no expiry":          {func(d *WorkspaceDelivery) { d.ExpiresAt = time.Time{} }, "when it expires"},
		"a set beside it":    {func(d *WorkspaceDelivery) { d.Secrets = &SecretSet{} }, "another kind's fields"},
	} {
		d := whole()
		c.set(&d)

		if err := d.Check(); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: Check = %v, want it refused saying %q", name, err, c.says)
		}
	}
}
