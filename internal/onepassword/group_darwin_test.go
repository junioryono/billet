package onepassword

import (
	"errors"
	"os/exec"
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
