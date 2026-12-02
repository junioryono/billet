//go:build linux

package realsandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// A PROCESS IS THE SANDBOX'S BY THE KERNEL'S IDENTITIES, never its arguments: its network
// namespace the one the sandbox holds, or its root a jail's root under the sandbox's base.
// A process that carries a jail's id, or names the base, and is rooted elsewhere is left.
func TestAProcessIsTheSandboxsOnlyByTheKernelsIdentities(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	id := "billet-0123456789abcdef0123456789abcdef"
	jail := filepath.Join(base, "firecracker-v1.16.1", id)

	if err := os.MkdirAll(jail, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30; :", "sh", "--id", id, "--chroot-base-dir", base)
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

	s := Sandbox{Name: "billet-selftest-000000", ChrootBase: base}

	// ITS ARGUMENTS NAME THE JAIL AND THE BASE, AND ITS ROOT IS THE HOST'S: not the sandbox's.
	if err := os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(jail, "root")); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != notOurs {
		t.Fatalf("a process naming a jail and rooted elsewhere = %d, want it left", got)
	}

	// A JAIL WHOSE ROOT IS ITS ROOT: the sandbox's (the stand-in's root is the host's /).
	if err := os.Remove(filepath.Join(jail, "root")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("/", filepath.Join(jail, "root")); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != isOurs {
		t.Fatalf("a process rooted in a jail under the base = %d, want it the sandbox's", got)
	}

	// NOR BY A BASE THIS RUN DID NOT MAKE.
	if got := belongs(cmd.Process.Pid, s, &made{}); got != notOurs {
		t.Fatalf("a process judged against a base this run did not make = %d, want it left", got)
	}

	// AND BY ITS NETWORK NAMESPACE, the one the sandbox holds.
	var own syscall.Stat_t
	if err := syscall.Stat("/proc/self/ns/net", &own); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{netns: true, ns: own}); got != isOurs {
		t.Fatalf("a process in the sandbox's namespace = %d, want it the sandbox's", got)
	}

	// A PROCESS GONE IS NOT THE SANDBOX'S.
	if got := belongs(1<<22+12345, s, &made{chroot: true, netns: true, ns: own}); got != notOurs {
		t.Fatalf("a process that is not there = %d, want it left", got)
	}
}
