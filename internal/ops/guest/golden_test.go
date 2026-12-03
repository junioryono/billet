package guest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/guesthold"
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
