package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSystemctl puts a systemctl on PATH that records its arguments and answers
// with out and status.
func fakeSystemctl(t *testing.T, out string, status int) string {
	t.Helper()

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\nprintf '" + strings.ReplaceAll(out, "\n", `\n`) +
		"'\nexit " + string(rune('0'+status)) + "\n"

	if err := forkSafeWriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir)

	return argsFile
}

// THE REAL ADAPTER ASKS SYSTEMD ABOUT BOTH UNITS AND BELIEVES ONLY A CLEAN ANSWER:
// not-found for both from a command that succeeded is "none installed"; the same
// words from a command that failed are no answer, and the warning stays. Serial:
// PATH is process state.
func TestTheUnitQuestionIsAskedOfSystemdAboutBothUnits(t *testing.T) {
	root := needrestartTree(t, map[string]string{"usr/sbin/needrestart": "#!/bin/sh\n"})

	argsFile := fakeSystemctl(t, "not-found\n\nnot-found\n", 0)

	var out bytes.Buffer
	reportNeedrestart(t.Context(), &out, root)

	if !strings.Contains(out.String(), "no billet service unit is installed") {
		t.Errorf("systemd answering not-found for both was reported %q", out.String())
	}

	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"show", "LoadState", "billet-server.service", "billet-node.service"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("systemctl was asked %q, without %q", args, want)
		}
	}

	fakeSystemctl(t, "not-found\n\nnot-found\n", 1)

	out.Reset()
	reportNeedrestart(t.Context(), &out, root)

	if !strings.Contains(out.String(), "WARNING") {
		t.Errorf("a systemctl that failed was believed: %q", out.String())
	}
}
