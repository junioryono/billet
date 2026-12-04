package guest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
)

const (
	builtCommit = "0123456789abcdef0123456789abcdef01234567"
)

var builtDigest = goldenspec.FileDigest([]byte("version: 1\n"))

// AN APPLICATION'S BUILD IS UNFIT UNTIL ITS OWN RECORD SAYS BUILT, ITS RECEIVER GONE AND ITS
// STORE DROPPED (#518): each could-not-tell is unfit, a build that recorded nothing is unfit
// for its build, and a failed one for its own reason; only a built record claims, and what
// it claims is that record's.
func TestAnApplicationsHoldAnswersFromItsBuildsRecord(t *testing.T) {
	t.Parallel()

	yes := func() (bool, error) { return true, nil }
	no := func() (bool, error) { return false, nil }
	unread := func() (bool, error) { return false, errors.New("unread") }

	record := func(t *testing.T, o *guestgolden.Outcome) string {
		t.Helper()

		path := filepath.Join(t.TempDir(), "golden-build.json")
		if o != nil {
			if err := guestgolden.WriteOutcome(path, *o); err != nil {
				t.Fatal(err)
			}
		}

		return path
	}

	built := &guestgolden.Outcome{State: guestgolden.Built, Commit: builtCommit, Digest: builtDigest}
	failed := &guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedUnhealthy}

	for name, c := range map[string]struct {
		listens, dropped func() (bool, error)
		outcome          *guestgolden.Outcome
		want             string
	}{
		"built, its receiver gone and its store dropped": {no, yes, built, ""},
		"its receiver still listening":                   {yes, yes, built, guesthold.RefusedToken},
		"its receiver unread":                            {unread, yes, built, guesthold.RefusedToken},
		"its store not dropped":                          {no, no, built, guesthold.RefusedToken},
		"its store unread":                               {no, unread, built, guesthold.RefusedToken},
		"no record":                                      {no, yes, nil, guesthold.RefusedBuild},
		"failed for its own reason":                      {no, yes, failed, guesthold.RefusedUnhealthy},
	} {
		if got := applicationUnfit(c.listens, c.dropped, record(t, c.outcome)); got != c.want {
			t.Errorf("%s: applicationUnfit = %q, want %q", name, got, c.want)
		}
	}

	if commit, digest := applicationClaim(record(t, built)); commit != builtCommit || digest != builtDigest {
		t.Errorf("a built record claims %q %q, want its own commit and digest", commit, digest)
	}

	for name, o := range map[string]*guestgolden.Outcome{
		"no record": nil,
		"a failed record naming what it read": {State: guestgolden.Failed, Reason: guesthold.RefusedBuild,
			Commit: builtCommit, Digest: builtDigest},
	} {
		if commit, digest := applicationClaim(record(t, o)); commit != "" || digest != "" {
			t.Errorf("%s: applicationClaim = %q %q, want nothing claimed", name, commit, digest)
		}
	}

	// A RECORD THAT IS NOT ONE is unfit and claims nothing, never read as built.
	garbled := filepath.Join(t.TempDir(), "golden-build.json")
	if err := os.WriteFile(garbled, []byte(`{"state":"built"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := applicationUnfit(no, yes, garbled); got != guesthold.RefusedBuild {
		t.Errorf("a garbled record: applicationUnfit = %q, want unfit for its build", got)
	}

	if commit, _ := applicationClaim(garbled); commit != "" {
		t.Errorf("a garbled record claims %q", commit)
	}
}

// A BUILD'S CHECKOUT IS MADE FOLLOWING NO LINK (#518): a link the image left anywhere on the
// path hands nothing to the workspace's account, and the checkout made is the account's.
func TestABuildsCheckoutIsMadeFollowingNoLink(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	if err := makeCheckout(base, "/work/acme/web", os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("makeCheckout: %v", err)
	}

	info, err := os.Lstat(filepath.Join(base, "work", "acme", "web"))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o755 {
		t.Errorf("the checkout made is %v, %v, want a directory of mode 0755", info, err)
	}

	if err := makeCheckout(base, "/work/acme/web", os.Getuid(), os.Getgid()); err != nil {
		t.Errorf("a checkout made again: %v", err)
	}

	elsewhere := t.TempDir()
	linked := t.TempDir()

	if err := os.Symlink(elsewhere, filepath.Join(linked, "work")); err != nil {
		t.Fatal(err)
	}

	if err := makeCheckout(linked, "/work/acme/web", os.Getuid(), os.Getgid()); err == nil {
		t.Error("a checkout under a link was made")
	}

	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Errorf("what the link names holds %v, %v, want nothing made through the link", entries, err)
	}

	for _, dir := range []string{"work/acme/web", "/work/../etc", "/"} {
		if err := makeCheckout(base, dir, os.Getuid(), os.Getgid()); err == nil {
			t.Errorf("makeCheckout(%q) made it", dir)
		}
	}
}

// A BUILD NEVER LEAVES AN EARLIER RECORD FOR ITS HOLD (#518): run with nothing to build, as
// the agent runs it when a key could not be read, it replaces any record already there with
// its own, unfit for its build.
func TestABuildReplacesAnEarlierRecord(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "golden-build.json")

	if err := guestgolden.WriteOutcome(path, guestgolden.Outcome{State: guestgolden.Built, Commit: builtCommit,
		Digest: builtDigest}); err != nil {
		t.Fatal(err)
	}

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}

	if err := goldenBuild(t.Context(), env, []string{"--repository", "", "--commit", "", "--digest", "",
		"--timeout", "", "--outcome", path}); err != nil {
		t.Fatalf("billet guest golden build: %v", err)
	}

	got, err := guestgolden.ReadOutcome(path)
	if err != nil || got != (guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedBuild}) {
		t.Errorf("the record after a build with nothing to build is %+v, %v, want unfit for its build", got, err)
	}
}

// AN APPLICATION'S HOLD IS ITS BUILD'S RECORD FIRST AND ITS BARRIER'S AFTER (#518): unfit for
// the build's reason whatever the barrier says, the barrier's answer once the build is fit,
// and a claim only of the record's.
func TestAnApplicationsHoldIsItsBuildsRecordFirst(t *testing.T) {
	t.Parallel()

	no := func() (bool, error) { return false, nil }
	yes := func() (bool, error) { return true, nil }

	path := filepath.Join(t.TempDir(), "golden-build.json")

	kept := 0
	keep := func() error { kept++; return nil }

	fork := &guesthold.Fork{Unfit: func() string { return guesthold.RefusedUnsettled }}
	asApplicationBuild(fork, no, yes, path, false, keep)

	if got := fork.Unfit(); got != guesthold.RefusedBuild {
		t.Errorf("no record: Unfit = %q, want unfit for its build before the barrier's word", got)
	}

	if err := guestgolden.WriteOutcome(path, guestgolden.Outcome{State: guestgolden.Built, Commit: builtCommit,
		Digest: builtDigest}); err != nil {
		t.Fatal(err)
	}

	if got := fork.Unfit(); got != guesthold.RefusedUnsettled {
		t.Errorf("built: Unfit = %q, want the barrier's own answer", got)
	}

	if commit, digest := fork.Claim(); commit != builtCommit || digest != builtDigest || kept != 1 {
		t.Errorf("built: Claim = %q %q after %d records of what it keeps, want the record's after one", commit,
			digest, kept)
	}

	// WHAT IT KEEPS NOT RECORDED, nothing is claimed, so nothing is captured.
	unkept := &guesthold.Fork{}
	asApplicationBuild(unkept, no, yes, path, false, func() error { return errors.New("not read") })

	if commit, digest := unkept.Claim(); commit != "" || digest != "" {
		t.Errorf("built, what it keeps not recorded: Claim = %q %q, want nothing", commit, digest)
	}

	settled := &guesthold.Fork{}
	asApplicationBuild(settled, no, yes, path, false, keep)

	if got := settled.Unfit(); got != "" {
		t.Errorf("built, no barrier asked: Unfit = %q, want fit", got)
	}

	// A BUILD THAT RECORDED NOTHING, beside a built record left from before: unfit, claiming
	// nothing.
	unrecorded := &guesthold.Fork{}
	asApplicationBuild(unrecorded, no, yes, path, true, keep)

	if got := unrecorded.Unfit(); got != guesthold.RefusedBuild {
		t.Errorf("unrecorded beside a built record: Unfit = %q, want unfit for its build", got)
	}

	if commit, digest := unrecorded.Claim(); commit != "" || digest != "" {
		t.Errorf("unrecorded beside a built record: Claim = %q %q, want nothing", commit, digest)
	}
}

// A BUILD'S TOKEN IS HELD ONCE ITS OWN RECEIVER TOOK ONE (#518): a refusal leaves it not held,
// and only a token the receiver held marks it.
func TestABuildsTokenIsHeldOnceItsReceiverTookOne(t *testing.T) {
	t.Parallel()

	var taken atomic.Bool

	refuse := tookToken(func([]byte) guestsecrets.TokenAnswer {
		return guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused, Reason: guestsecrets.TokenReasonRules}
	}, &taken)

	refuse(nil)

	if taken.Load() {
		t.Error("a token the receiver refused marked the build's token held")
	}

	hold := tookToken(func([]byte) guestsecrets.TokenAnswer {
		return guestsecrets.TokenAnswer{Outcome: guestsecrets.Held}
	}, &taken)

	hold(nil)

	if !taken.Load() {
		t.Error("a token the receiver held left the build's token not held")
	}
}

// --unrecorded IS AN APPLICATION'S BUILD'S ALONE: given without --application, the hold
// refuses to start rather than answer as a plain build.
func TestTheHoldRefusesUnrecordedWithoutAnApplication(t *testing.T) {
	t.Parallel()

	env := cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}

	err := hold(t.Context(), env, []string{"--unrecorded"})
	if err == nil || !strings.Contains(err.Error(), "--unrecorded") {
		t.Errorf("billet guest hold --unrecorded = %v, want it refused naming the flag", err)
	}
}
