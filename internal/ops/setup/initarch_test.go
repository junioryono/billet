package setup

import (
	"path/filepath"
	"strings"
	"testing"
)

// A MAC DESCRIBING ANOTHER MACHINE STATES ITS ARCHITECTURE: without --arch the
// emission is refused, since this arm64 Mac's would name an x64 server's tiers
// `-arm` and keep them off it; with it, the tiers and their arch are the target's.
func TestAnotherMachinesArchitectureIsStatedNotGuessed(t *testing.T) {
	onAReferenceMac(t)

	path := filepath.Join(t.TempDir(), "billet.yaml")
	declared := append(emitAnsibleArgs(path), "--max-vcpu", "8", "--max-memory", "32GiB")

	var err error
	_ = captureStderr(t, func() { _ = capture(t, func() { err = Init(t.Context(), processEnv(), declared) }) })
	if err == nil || !strings.Contains(err.Error(), "--arch") {
		t.Fatalf("a Mac describing another machine without --arch was not refused: %v", err)
	}

	for arch, want := range map[string]string{"x64": "billet-2vcpu-ubuntu-2404\n", "arm64": "billet-2vcpu-ubuntu-2404-arm\n"} {
		var out string
		notes := captureStderr(t, func() {
			out = capture(t, func() { err = Init(t.Context(), processEnv(), append(declared, "--arch", arch)) })
		})
		if err != nil {
			t.Fatalf("--arch %s: %v", arch, err)
		}
		if !strings.Contains(out, want) || !strings.Contains(out, "arch: "+arch) {
			t.Errorf("--arch %s: the block does not name %q with arch %s:\n%s", arch, strings.TrimSpace(want), arch, out)
		}
		// The re-emit it prints, after the App is created, names the same machine.
		if !strings.Contains(notes, "--arch "+arch) {
			t.Errorf("--arch %s: the printed re-emit does not state it:\n%s", arch, notes)
		}
	}
}
