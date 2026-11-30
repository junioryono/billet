package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

// NOTHING IS RUN UNTIL THE DRIVE IS NAMED TWICE AND THE NAMES AGREE: a missing flag,
// an unknown subcommand, a path that is no block device, or a confirmation naming
// another drive each refuse before any command reaches the host.
func TestThinPoolInitRunsNothingUntilTheDriveIsConfirmed(t *testing.T) {
	t.Parallel()

	notADevice := filepath.Join(t.TempDir(), "nvme1n1")
	if err := os.WriteFile(notADevice, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string][]string{
		"no disk":            {"--erase", "nvme1n1"},
		"no confirmation":    {"--disk", notADevice},
		"not a block device": {"--disk", notADevice, "--erase", "nvme1n1"},
		"a character device": {"--disk", "/dev/null", "--erase", "null"},
	}

	// A REAL BLOCK DEVICE CONFIRMED UNDER ANOTHER NAME, where the host has one.
	if _, err := os.Stat("/sys/class/block/loop0"); err == nil {
		cases["another drive"] = []string{"--disk", "/dev/loop0", "--erase", "nvme1n1"}
	}

	for name, args := range cases {
		ran := false
		run := func(context.Context, string, ...string) ([]byte, error) {
			ran = true

			return nil, nil
		}

		var out bytes.Buffer
		if err := nodeThinPoolInit(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, args, run); err == nil {
			t.Errorf("%s: init answered", name)
		}

		if ran {
			t.Errorf("%s: init ran a command", name)
		}
	}

	if err := NodeThinPool(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, []string{"format"}); err == nil ||
		!strings.Contains(err.Error(), "init") {
		t.Errorf("an unknown subcommand answered %v", err)
	}
}
