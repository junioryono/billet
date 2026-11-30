package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// NO LEDGER FILE IS SAID AS THAT: not UNCHECKED, and not an estimate that would
// read the same for a server whose ledger went missing; a ledger that cannot be
// read for any other reason (here a symlink loop, ELOOP) stays UNCHECKED.
// Serial: the free-space reading is package state.
func TestTheUpgradeReportSaysWhenThereIsNoLedger(t *testing.T) {
	withFreeBytes(t, func(string) (int64, error) { return 1 << 40, nil })

	dir := t.TempDir()

	var out strings.Builder
	reportUpgradeRoom(cli.Env{Stdout: &out, Stderr: &out},
		&config.Config{Server: &config.ServerConfig{IdentityDir: dir}})

	if got := out.String(); !strings.HasPrefix(got, "upgrades no ledger at "+filepath.Join(dir, "billet.db")) {
		t.Errorf("a missing ledger reported %q", got)
	}

	loop := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	reportUpgradeRoom(cli.Env{Stdout: &out, Stderr: &out},
		&config.Config{Server: &config.ServerConfig{IdentityDir: loop}})

	if got := out.String(); !strings.HasPrefix(got, "upgrades UNCHECKED: ") {
		t.Errorf("a ledger that cannot be read reported %q", got)
	}
}
