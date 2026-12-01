package onepassword

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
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
