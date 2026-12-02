package onepassword

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// MACOS ANSWERS A KILL OF A GROUP WHOSE ONE MEMBER IS ITS LEADER, EXITED AND UNREAPED,
// WITH EPERM, AND THE LISTING SEES THAT GROUP FOR WHAT IT IS: the measurement the
// runner's exception stands on, and the check that holds it to that group alone.
func TestOnMacOSTheOnlyZombieLeaderIsSeen(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	pid := cmd.Process.Pid

	deadline := time.Now().Add(5 * time.Second)
	for !onlyZombieLeader(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("group %d never looked like its leader alone, exited", pid)
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err := syscall.Kill(-pid, syscall.SIGKILL); !errors.Is(err, syscall.EPERM) {
		t.Errorf("a kill of a zombie leader's group answered %v, want EPERM as measured", err)
	}

	if err := cmd.Wait(); err != nil {
		t.Errorf("the leader exited %v, want 0", err)
	}

	// A ZOMBIE LEADER WITH A LIVE MEMBER BESIDE IT IS NOT THAT GROUP: "alone" is
	// the listing's whole membership, not its leader's state.
	pair := exec.CommandContext(t.Context(), "/bin/sh", "-c", "/bin/sleep 30 & exit 0")
	pair.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := pair.Start(); err != nil {
		t.Fatal(err)
	}

	leaderExited := func() bool {
		procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pair.Process.Pid)
		if err != nil {
			return false
		}

		exited, members := false, 0

		for i := range procs {
			members++
			exited = exited || (int(procs[i].Proc.P_pid) == pair.Process.Pid && procs[i].Proc.P_stat == szomb)
		}

		return exited && members == 2
	}

	deadline = time.Now().Add(5 * time.Second)
	for !leaderExited() {
		if time.Now().After(deadline) {
			t.Fatalf("group %d never held its leader exited beside a live member", pair.Process.Pid)
		}

		time.Sleep(10 * time.Millisecond)
	}

	if onlyZombieLeader(pair.Process.Pid) {
		t.Errorf("a zombie leader with a live member beside it was taken for the leader alone")
	}

	if err := syscall.Kill(-pair.Process.Pid, syscall.SIGKILL); err != nil {
		t.Errorf("kill the pair's group: %v", err)
	}

	if err := pair.Wait(); err != nil {
		t.Errorf("the pair's leader exited %v, want 0", err)
	}

	// A GROUP WITH A LIVE MEMBER IS NOT THAT GROUP.
	live := exec.CommandContext(t.Context(), "/bin/sleep", "30")
	live.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := live.Start(); err != nil {
		t.Fatal(err)
	}

	if onlyZombieLeader(live.Process.Pid) {
		t.Errorf("a group whose leader is running was taken for a zombie's")
	}

	if err := live.Process.Kill(); err != nil {
		t.Errorf("kill the sleeper: %v", err)
	}

	if err := live.Wait(); err == nil {
		t.Errorf("the sleeper exited 0, not by the kill")
	}
}

// A VOLUME THAT KEEPS ITS OWNERS IS ONE THE CHECK OF OP TRUSTS, and one that cannot be
// asked is not: the root volume keeps them, a path that is not there cannot say.
func TestOnMacOSOnlyAVolumeThatKeepsItsOwnersIsTrusted(t *testing.T) {
	if !ownershipHonoured("/") {
		t.Error("the root volume was taken for one that ignores its owners")
	}

	if ownershipHonoured("/nonexistent/billet/op") {
		t.Error("a volume that cannot be asked was trusted")
	}
}

// AN ACL THAT ALLOWS ANYTHING, ON OP OR ON A DIRECTORY ABOVE IT, MAKES OP ONE BILLET NEVER
// RUNS: the mode bits say nothing of it, and it can grant another user the write the
// bits refuse. An ACL that only denies is accepted, as a home directory's is.
func TestAnOpAnACLAllowsAnythingIsNeverRun(t *testing.T) {
	for name, stage := range map[string]func(op, dir string) string{
		"op allows another user to write": func(op, _ string) string {
			chmodACL(t, "+a", "everyone allow write,append,delete", op)

			return op
		},
		"its directory allows another user to add a file": func(op, dir string) string {
			chmodACL(t, "+a", "everyone allow add_file,delete_child", dir)

			return op
		},
	} {
		path, dir := fakeOp(t, `printf v`)

		if _, err := (Runner{Path: stage(path, dir), Max: 64}).Read(t.Context(), tok(t), field); !errors.Is(err,
			ErrUntrustedOp) {
			t.Errorf("%s: %v, want ErrUntrustedOp", name, err)
		}

		if _, err := os.Stat(filepath.Join(dir, "args")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the op was started: %v", name, err)
		}

		chmodACL(t, "-N", "", path)
		chmodACL(t, "-N", "", dir)
	}

	path, dir := fakeOp(t, `printf v`)
	chmodACL(t, "+a", "everyone deny delete", path)
	chmodACL(t, "+a", "everyone deny delete_child", dir)

	if got, err := (Runner{Path: path, Max: 64}).Read(t.Context(), tok(t), field); err != nil || string(got) != "v" {
		t.Errorf("an op whose ACLs only deny: %q, %v; want it run", got, err)
	}

	// THE DENIALS COME OFF, or the test's directory could not be removed.
	chmodACL(t, "-N", "", path)
	chmodACL(t, "-N", "", dir)
}

// chmodACL changes path's ACL with macOS's chmod: +a adds an entry, -N removes them all.
func chmodACL(t *testing.T, op, entry, path string) {
	t.Helper()

	args := []string{op}
	if entry != "" {
		args = append(args, entry)
	}

	if out, err := exec.CommandContext(t.Context(), "/bin/chmod", append(args, path)...).CombinedOutput(); err != nil {
		t.Fatalf("chmod %v %s: %v: %s", args, path, err, out)
	}
}

// AN ANSWER THAT DOES NOT BOUNDS-CHECK IS AN ACL THAT CANNOT BE READ, and refused: a
// reference past the answer, a count past its entries, a magic that is not a filesec's.
func TestAnACLAnswerThatDoesNotBoundsCheckIsRefused(t *testing.T) {
	t.Parallel()

	answer := func(entries ...uint32) []byte {
		sec := make([]byte, aclEntries+aceSize*len(entries))
		binary.LittleEndian.PutUint32(sec, filesecMagic)
		binary.LittleEndian.PutUint32(sec[aclEntries-8:], uint32(len(entries)))

		for i, flags := range entries {
			binary.LittleEndian.PutUint32(sec[aclEntries+aceSize*i+16:], flags)
		}

		buf := make([]byte, 12, 12+len(sec))
		binary.LittleEndian.PutUint32(buf, uint32(12+len(sec)))
		binary.LittleEndian.PutUint32(buf[4:], 8)
		binary.LittleEndian.PutUint32(buf[8:], uint32(len(sec)))

		return append(buf, sec...)
	}

	none := make([]byte, 12)
	binary.LittleEndian.PutUint32(none, 12)
	binary.LittleEndian.PutUint32(none[4:], 8)

	if !aclAllowsNothing(none) || !aclAllowsNothing(answer(aceDeny, aceDeny)) {
		t.Error("no ACL, or one that only denies, was refused")
	}

	for name, buf := range map[string][]byte{
		"an allowing entry":        answer(aceDeny, 1),
		"an entry of another kind": answer(3),
		"too short":                none[:8],
		"a reference past the answer": func() []byte {
			b := answer(aceDeny)
			binary.LittleEndian.PutUint32(b[4:], 64)

			return b
		}(),
		"a count past its entries": func() []byte {
			b := answer(aceDeny)
			binary.LittleEndian.PutUint32(b[12+aclEntries-8:], 2)

			return b
		}(),
		"another magic": func() []byte {
			b := answer(aceDeny)
			binary.LittleEndian.PutUint32(b[12:], 1)

			return b
		}(),
		"a length past the buffer": func() []byte {
			b := answer(aceDeny)
			binary.LittleEndian.PutUint32(b, 1<<20)

			return b
		}(),
	} {
		if aclAllowsNothing(buf) {
			t.Errorf("%s was accepted", name)
		}
	}
}
