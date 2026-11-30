package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// NO LEDGER FILE IS SAID AS THAT, in one line that names both readings, and
// nothing is sized by it (the free-space reading is never asked); a ledger that
// cannot be read for any other reason (here a symlink loop, ELOOP) stays
// UNCHECKED. Serial: the free-space reading is package state.
func TestTheUpgradeReportSaysWhenThereIsNoLedger(t *testing.T) {
	asked := false
	withFreeBytes(t, func(string) (int64, error) {
		asked = true

		return 1 << 40, nil
	})

	dir := t.TempDir()

	var out strings.Builder
	reportUpgradeRoom(cli.Env{Stdout: &out, Stderr: &out},
		&config.Config{Server: &config.ServerConfig{IdentityDir: dir}})

	want := "upgrades no ledger at " + filepath.Join(dir, "billet.db") + " yet, so nothing to size an upgrade " +
		"by: a server that has never started has none, and one that has run has lost it\n"
	if got := out.String(); got != want {
		t.Errorf("a missing ledger reported %q, want %q", got, want)
	}

	if asked {
		t.Error("a missing ledger went on to read the free space, as if it had a size")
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
