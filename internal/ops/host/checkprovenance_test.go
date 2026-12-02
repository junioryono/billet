package host

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provenance"
)

func TestCheckSaysWhetherAManifestProvesTheInstalledRelease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release string
		digest  string
		err     error
		probe   bool
		want    string
	}{
		{"a record of these bytes", "v0.16.9", strings.Repeat("ab", 32), nil, false, "manifest abababababab produced this v0.16.9 binary\n"},
		{"no record", "v0.16.9", "", provenance.ErrNoRecord, false, "nothing here records which release manifest produced this v0.16.9 binary"},
		{"a record of other bytes", "v0.16.9", "", provenance.ErrNotThisBinary, false, "THE RECORD NAMES OTHER BYTES THAN THIS BINARY"},
		{"an unreadable record", "v0.16.9", "", errors.New("provenance: installed.json could not be read"), false, "could not tell which release manifest produced this binary: provenance: installed.json could not be read"},
		{"a build of a commit", "v0.0.0-dev", "", provenance.ErrNoRecord, false, ""},
		{"a build of a commit on an upgrade's probe", "v0.0.0-dev", "", provenance.ErrNoRecord, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			old := installedProvenanceDigest
			installedProvenanceDigest = func() (string, error) {
				asked = true

				return tc.digest, tc.err
			}
			t.Cleanup(func() { installedProvenanceDigest = old })

			var out bytes.Buffer
			reportInstalledProvenance(&out, tc.release, tc.probe)

			if tc.want == "" {
				if out.Len() != 0 || asked {
					t.Errorf("a build no manifest names was reported on (asked=%v): %q", asked, out.String())
				}

				return
			}

			if !strings.HasPrefix(out.String(), "manifest ") || !strings.Contains(out.String(), tc.want) {
				t.Errorf("got %q, want a manifest line saying %q", out.String(), tc.want)
			}
		})
	}
}

// THE CHECK ASKS, in the order an operator reads: after the host's guard and
// its restart policy, before anything that opens the ledger.
func TestCheckReportsProvenanceBeforeTheLedger(t *testing.T) {
	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	report := strings.Index(body, "reportInstalledProvenance(env.Stdout, checkRelease(), opts.maintenanceProbe)")
	guard := strings.Index(body, "checkGuard(env)")
	ledger := strings.Index(body, "integrity verified")

	if report < 0 || guard < 0 || ledger < 0 || guard >= report || report >= ledger {
		t.Errorf("billet check does not report provenance after the guard and before the ledger "+
			"(guard %d, report %d, ledger %d)", guard, report, ledger)
	}
}

// AN UPGRADE'S PROBE DOES NOT ASK (#1255): the candidate runs its check before
// the transaction records which manifest produced it, so the record names the
// binary being replaced, and the comparison said "something replaced billet"
// on every upgrade, leading the failure text whenever the probe failed for
// another reason. Whatever the record would answer, it is not read.
func TestAnUpgradesProbeDoesNotAskWhichManifestProducedIt(t *testing.T) {
	for _, answer := range []error{nil, provenance.ErrNotThisBinary, provenance.ErrNoRecord,
		errors.New("provenance: installed.json could not be read")} {
		asked := false
		old := installedProvenanceDigest
		installedProvenanceDigest = func() (string, error) {
			asked = true

			return strings.Repeat("ab", 32), answer
		}
		t.Cleanup(func() { installedProvenanceDigest = old })

		var out bytes.Buffer
		reportInstalledProvenance(&out, "v0.54.0", true)

		if asked {
			t.Errorf("an upgrade's probe asked which manifest produced the candidate (record answers %v)", answer)
		}

		want := "manifest not asked: this run is an upgrade's probe, and billet host-upgrade records the " +
			"manifest that produced this v0.54.0 binary only once it commits\n"
		if out.String() != want {
			t.Errorf("got %q, want %q", out.String(), want)
		}
	}
}

// THE CHECK ITSELF, run as a release: an upgrade's probe (--maintenance-probe)
// does not ask, and an ordinary run does, BILLET_MAINTENANCE or not, so an
// operator who exported that variable still hears that something replaced
// billet without recording it.
func TestTheCheckAsksWhichManifestProducedItExceptOnAnUpgradesProbe(t *testing.T) {
	oldRelease, oldDigest := checkRelease, installedProvenanceDigest
	t.Cleanup(func() { checkRelease, installedProvenanceDigest = oldRelease, oldDigest })

	checkRelease = func() string { return "v0.54.0" }

	for _, tc := range []struct {
		name  string
		env   string
		probe bool
		asked bool
		says  string
	}{
		{"an operator's check", "", false, true, "manifest THE RECORD NAMES OTHER BYTES THAN THIS BINARY"},
		{"an operator's check under BILLET_MAINTENANCE", "1", false, true,
			"manifest THE RECORD NAMES OTHER BYTES THAN THIS BINARY"},
		{"an upgrade's probe", "", true, false, "manifest not asked: this run is an upgrade's probe"},
		{"an upgrade's probe under BILLET_MAINTENANCE", "1", true, false,
			"manifest not asked: this run is an upgrade's probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BILLET_MAINTENANCE", tc.env)

			asked := 0
			installedProvenanceDigest = func() (string, error) {
				asked++

				return "", provenance.ErrNotThisBinary
			}

			cfgPath := writeNodeMemoryConfig(t, "")

			// THE CHECK'S OWN VERDICT IS NOT THE SUBJECT: a host without the
			// node's prerequisites may refuse further on, after this line.
			args := []string{"--config", cfgPath}
			if tc.probe {
				args = append(args, "--maintenance-probe")
			}

			var checked error

			out := capture(t, func() { checked = Check(t.Context(), processEnv(), args) })
			t.Logf("the check ended with %v", checked)

			if got := asked > 0; got != tc.asked {
				t.Errorf("the record was asked %d times, want asked=%v", asked, tc.asked)
			}

			if !strings.Contains(out, tc.says) {
				t.Errorf("the check does not say %q:\n%s", tc.says, out)
			}
		})
	}
}
