//go:build linux

package realsandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A VMM IS THE SANDBOX'S BY A JAIL UNDER ITS CHROOT BASE, never by its uid alone: the
// jailer's --chroot-base-dir names the base, and a VMM's --id must name a jail there, so
// a process of another's whose uid falls in the block is left.
func TestAProcessIsTheSandboxsOnlyByAJailUnderItsBase(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	id := "billet-0123456789abcdef0123456789abcdef"

	if err := os.MkdirAll(filepath.Join(base, "firecracker-v1.16.1", id), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		args []string
		ours bool
	}{
		"a VMM whose jail is under the base":  {[]string{"--id", id}, true},
		"a jailer started under the base":     {[]string{"--chroot-base-dir", base}, true},
		"a VMM whose jail is elsewhere":       {[]string{"--id", "billet-ffffffffffffffffffffffffffffffff"}, false},
		"a jailer started under another base": {[]string{"--chroot-base-dir", "/srv/jailer"}, false},
		"a process that names no jail at all": {nil, false},
		"an id that would escape the base":    {[]string{"--id", "../" + filepath.Base(base)}, false},
		"an id of the base's own directory":   {[]string{"--id", "."}, false},
		"an id of its parent":                 {[]string{"--id", ".."}, false},
		"an id a glob would widen":            {[]string{"--id", "billet-*"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A SHELL THAT STAYS, its arguments its command line, rather than exec its last command.
			cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", "sleep 30; :", "sh"}, c.args...)...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := cmd.Process.Kill(); err != nil {
					t.Errorf("end the stand-in: %v", err)
				}

				if err := cmd.Wait(); err == nil {
					t.Error("the stand-in ended on its own, so it may have been another process when judged")
				}
			})

			// ONCE IT HAS EXEC'D: until then its command line is this test binary's.
			cmdline := fmt.Sprintf("/proc/%d/cmdline", cmd.Process.Pid)
			deadline := time.Now().Add(5 * time.Second)

			for {
				raw, err := os.ReadFile(cmdline)
				if err == nil && strings.Contains(string(raw), "sleep 30; :") {
					break
				}

				if time.Now().After(deadline) {
					t.Fatalf("the stand-in did not exec within 5s: %q, %v", raw, err)
				}

				time.Sleep(10 * time.Millisecond)
			}

			if got := jailedUnder(cmd.Process.Pid, base); got != c.ours {
				t.Errorf("jailedUnder = %t, want %t", got, c.ours)
			}
		})
	}
}
