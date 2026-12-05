package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/state"
)

// A SERVER'S START IS WAITED FOR AS LONG AS SYSTEMD WAITS FOR IT. The server
// asks for an extension before it opens the ledger, which systemd grants on top
// of up to the unit's whole start bound already spent, so a caller that gave
// up at the plain bound would call a slow, healthy start a failure; the node
// asks for nothing and keeps the plain bound. The two callers' own deadlines
// are observed in TestUpStartsEachUnitUnderItsOwnStartBound and
// TestTheTransactionWaitsTheServersExtendedStart.
func TestTheServersStartDeadlineCoversItsExtension(t *testing.T) {
	t.Parallel()

	server := unitStartDeadline(deploy.ServerUnitName, "")
	if floor := deploy.UnitStartTimeout + state.StartupBound() + deploy.UnitStartTimeout; server <= floor {
		t.Errorf("billet waits %s for the server to start, and systemd may wait %s", server, floor)
	}

	if node := unitStartDeadline(deploy.NodeUnitName, ""); node != deploy.UnitStartTimeout+lifecycleDeadlineMargin {
		t.Errorf("billet waits %s for the node to start; its unit's bound and the margin are %s",
			node, deploy.UnitStartTimeout+lifecycleDeadlineMargin)
	}

	// A LARGE LEDGER'S START IS WAITED FOR AS LONG AS ITS EXTENSION ASKS (#1553), and
	// the node's is not.
	dir := largeLedger(t)

	big := unitStartDeadline(deploy.ServerUnitName, dir)
	if floor := deploy.UnitStartTimeout + state.StartupBoundAt(dir) + deploy.UnitStartTimeout; big <= floor ||
		state.StartupBoundAt(dir) <= state.StartupBound() {
		t.Errorf("billet waits %s for a large ledger's server to start, and systemd may wait %s", big, floor)
	}

	if node := unitStartDeadline(deploy.NodeUnitName, dir); node != deploy.UnitStartTimeout+lifecycleDeadlineMargin {
		t.Errorf("billet waits %s for the node to start beside a large ledger, want its own %s", node,
			deploy.UnitStartTimeout+lifecycleDeadlineMargin)
	}
}

// BOTH STARTERS NAME THE LEDGER THEY START A SERVER OVER (#1553): `local up` and
// the transaction each give unitStartDeadline the server's state directory, so a
// large ledger's start is waited for as long as its extension asks. Neither can
// be handed a large ledger here, so the calls are read from their source.
func TestEveryServerStartIsWaitedForByItsLedger(t *testing.T) {
	t.Parallel()

	for file, call := range map[string]string{
		"localup.go":     "unitStartDeadline(unit.Name, req.ServerStateDir)",
		"hostupgrade.go": "unitStartDeadline(unit, h.serverStateDir())",
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(src), call) {
			t.Errorf("%s does not wait for the server's start by its ledger: want %s", file, call)
		}
	}

	src, err := os.ReadFile("hostupgrade.go")
	if err != nil {
		t.Fatal(err)
	}

	if want := "candidateProbeDeadline+state.ScanBeyondFloorAt(h.serverStateDir())"; !strings.Contains(string(src), want) {
		t.Errorf("hostupgrade.go does not give the candidate's probe its ledger's scan: want %s", want)
	}
}

// largeLedger is a state directory whose ledger is past the scan's floor: a
// sparse file, so it costs no disk.
func largeLedger(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	f, err := os.Create(filepath.Join(dir, "billet.db"))
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Truncate(3 << 30); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if state.ScanBeyondFloorAt(dir) <= 0 {
		t.Fatalf("a 3 GiB ledger's scan is given nothing beyond the floor")
	}

	return dir
}

// THE CANDIDATE PROBE OUTLASTS A COLD LEDGER OPEN. The host upgrade runs the
// candidate's probe with the services stopped, so its ledger open reads cold
// and may take its whole bound; a probe deadline inside that would roll back a
// healthy candidate exactly as the shared startup budget once did.
func TestTheCandidateProbeOutlastsAColdLedgerOpen(t *testing.T) {
	t.Parallel()

	if candidateProbeDeadline < state.StartupBound()+30*time.Second {
		t.Errorf("the candidate probe is given %s and its ledger open may take %s", candidateProbeDeadline,
			state.StartupBound())
	}
}
