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
	report := strings.Index(body, "reportInstalledProvenance(env.Stdout, version.Version(), skipNetworkProbes)")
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

		want := "manifest not asked: this run is an upgrade's probe, which records the manifest that " +
			"produced this v0.54.0 binary only once the upgrade commits\n"
		if out.String() != want {
			t.Errorf("got %q, want %q", out.String(), want)
		}
	}
}

// AND THE CHECK KNOWS IT IS THE PROBE by the same words that skip its network:
// the transaction's --maintenance-probe, and the Ansible role's
// BILLET_MAINTENANCE, whose transaction also runs check before it records.
func TestTheCheckTellsTheProvenanceReportItIsAnUpgradesProbe(t *testing.T) {
	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	skip := strings.Index(body,
		`skipNetworkProbes := opts.maintenanceProbe || env.Getenv("BILLET_MAINTENANCE") == "1"`)
	report := strings.Index(body, "reportInstalledProvenance(env.Stdout, version.Version(), skipNetworkProbes)")

	if skip < 0 || report < 0 || skip >= report {
		t.Errorf("billet check does not decide it is an upgrade's probe before it reports provenance "+
			"(decided at %d, reported at %d)", skip, report)
	}
}
