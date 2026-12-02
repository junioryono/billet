//go:build linux

package realsandbox

import (
	"debug/elf"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// sleepEnv makes this test binary a stand-in that sleeps, for a process rooted in a jail.
const sleepEnv = "REALSANDBOX_TEST_SLEEP"

func init() {
	if os.Getenv(sleepEnv) == "1" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

// standIn starts cmd and ends it with the test.
func standIn(t *testing.T, cmd *exec.Cmd) {
	t.Helper()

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
}

// A PROCESS IS THE SANDBOX'S BY THE KERNEL'S IDENTITIES, never its arguments nor a link:
// its network namespace the one the sandbox holds, or its root a jail's root directory under
// the sandbox's base. A process that carries a jail's id, or names the base, and is rooted
// elsewhere is left, and so is one a link at a jail's root points at.
func TestAProcessIsTheSandboxsOnlyByTheKernelsIdentities(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	id := "billet-0123456789abcdef0123456789abcdef"
	jail := filepath.Join(base, "firecracker-v1.16.1", id)

	if err := os.MkdirAll(jail, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30; :", "sh", "--id", id, "--chroot-base-dir", base)
	standIn(t, cmd)

	s := Sandbox{Name: "billet-selftest-000000", ChrootBase: base}

	// A LINK AT THE JAIL'S ROOT TO THE HOST'S /, where the stand-in is rooted: not the
	// sandbox's, whatever its arguments say.
	if err := os.Symlink("/", filepath.Join(jail, "root")); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != notOurs {
		t.Fatalf("a process rooted where a link at a jail's root points = %d, want it left", got)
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

	// A JAIL WHOSE ROOT CANNOT BE READ IS COULD-NOT-TELL, never an inventory without it.
	if os.Geteuid() != 0 {
		locked := filepath.Join(base, "firecracker-v1.17.0")
		if err := os.MkdirAll(filepath.Join(locked, id), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := os.Chmod(locked, 0o700); err != nil {
				t.Errorf("restore %s: %v", locked, err)
			}
		})

		if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != cannotTell {
			t.Fatalf("a process judged against jails that could not all be read = %d, want could-not-tell", got)
		}
	}
}

// A PROCESS GENUINELY ROOTED IN A JAIL UNDER THE BASE IS THE SANDBOX'S: a copy of this
// static test binary, chrooted into the jail's root, as the jailer roots a VMM. Root only.
func TestAProcessRootedInAJailIsTheSandboxs(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("not root: a process is rooted in a jail by chroot")
	}

	// A COPY OF THIS BINARY RUNS IN AN EMPTY JAIL ONLY IF IT NEEDS NO INTERPRETER.
	if exe, err := elf.Open(os.Args[0]); err != nil {
		t.Fatal(err)
	} else {
		dynamic := slices.ContainsFunc(exe.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP })

		_ = exe.Close()

		if dynamic {
			t.Skip("this test binary is dynamically linked, so it cannot run in an empty jail")
		}
	}

	base := t.TempDir()
	jailRoot := filepath.Join(base, "firecracker-v1.16.1", "billet-0123456789abcdef0123456789abcdef", "root")

	if err := os.MkdirAll(jailRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	self, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()

	syscall.ForkLock.Lock()
	copied, err := os.OpenFile(filepath.Join(jailRoot, "standin"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)

	if err == nil {
		_, err = io.Copy(copied, self)
		err = errorsJoin(err, copied.Close())
	}

	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "/standin")
	cmd.Env = []string{sleepEnv + "=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: jailRoot}
	standIn(t, cmd)

	s := Sandbox{Name: "billet-selftest-000000", ChrootBase: base}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != isOurs {
		t.Fatalf("a process rooted in a jail under the base = %d, want it the sandbox's", got)
	}

	if got := belongs(cmd.Process.Pid, s, &made{}); got != notOurs {
		t.Fatalf("a process judged against a base this run did not make = %d, want it left", got)
	}
}

// errorsJoin keeps the first error of two.
func errorsJoin(first, second error) error {
	if first != nil {
		return first
	}

	return second
}
