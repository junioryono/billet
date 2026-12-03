//go:build linux

package guestcheckout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agentUnit is the coding agent's unit, as the image names it.
const agentUnit = "billet-guest-coding-agent.service"

// fakeSystemctl writes a systemctl that records its arguments, and on a kill marks the unit's
// cgroup unpopulated when ends is set, as the unit's processes ending would.
func fakeSystemctl(t *testing.T, cgroup string, ends bool) (string, string) {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	end := ""

	if ends {
		end = `[ "$1" = kill ] && printf 'populated 0\nfrozen 0\n' >'` + filepath.Join(cgroup, "cgroup.events") + `'`
	}

	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n" + end + "\nexit 0\n"

	bin := filepath.Join(dir, "systemctl")
	if err := forkSafeWriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return bin, calls
}

// unitCgroup makes the agent's unit's cgroup under a root of the test's own, populated or
// not, as its cgroup.events says (counting every process beneath it).
func unitCgroup(t *testing.T, populated bool) (string, string) {
	t.Helper()

	root := t.TempDir()
	cgroup := filepath.Join(root, agentUnit)

	if err := os.MkdirAll(cgroup, 0o755); err != nil {
		t.Fatal(err)
	}

	value := "0"
	if populated {
		value = "1"
	}

	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.events"), []byte("populated "+value+"\nfrozen 0\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	return root, cgroup
}

func calledWith(t *testing.T, calls string) string {
	t.Helper()

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(got))
}

// THE AGENT IS ENDED BY SIGTERM TO ITS WHOLE UNIT, once a marker its start refuses by is left,
// and is ended once nothing in its cgroup, or beneath it, is left.
func TestTheAgentIsEndedBySignallingItsUnitAndWaitingForItsCgroup(t *testing.T) {
	t.Parallel()

	root, cgroup := unitCgroup(t, true)
	systemctl, calls := fakeSystemctl(t, cgroup, true)
	marker := filepath.Join(t.TempDir(), "agent-settled")

	a := SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker}

	if err := a.End(t.Context()); err != nil {
		t.Fatalf("End: %v", err)
	}

	if got := calledWith(t, calls); got != "kill --signal=SIGTERM -- "+agentUnit {
		t.Fatalf("End ran systemctl %q, want SIGTERM to the unit", got)
	}

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("End left no marker for the agent's start to refuse by: %v", err)
	}
}

// AN AGENT THAT DOES NOT END is answered an error at its bound; ONE WITH NO PROCESS is
// ended already, and nothing is asked of systemd; ONE WHOSE CGROUP SAYS NOTHING is not
// taken as ended.
func TestAnAgentThatDoesNotEndIsAnErrorAndOneWithNoProcessIsEnded(t *testing.T) {
	t.Parallel()

	root, cgroup := unitCgroup(t, true)
	systemctl, _ := fakeSystemctl(t, cgroup, false)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	marker := filepath.Join(t.TempDir(), "agent-settled")

	if err := (SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker}).End(ctx); err == nil {
		t.Fatal("an agent whose processes never ended was answered ended")
	}

	emptyRoot, emptyCgroup := unitCgroup(t, false)
	idle, calls := fakeSystemctl(t, emptyCgroup, false)

	if err := (SystemdAgent{Systemctl: idle, Unit: agentUnit, CgroupRoot: emptyRoot, Marker: marker}).
		End(t.Context()); err != nil {
		t.Fatalf("an agent with no process: %v", err)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("an agent with no process had systemd asked (%v)", err)
	}

	if err := (SystemdAgent{Systemctl: idle, Unit: agentUnit, CgroupRoot: t.TempDir(), Marker: marker}).
		End(t.Context()); err != nil {
		t.Fatalf("an agent whose unit has no cgroup: %v", err)
	}

	silent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(silent, agentUnit), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(silent, agentUnit, "cgroup.events"), []byte("frozen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if empty, err := (SystemdAgent{Unit: agentUnit, CgroupRoot: silent}).ended(); err == nil || empty {
		t.Fatalf("a cgroup that says nothing of its processes was taken as ended: %t (%v)", empty, err)
	}
}

// THE CHECKOUT IS SYNCED AND MUST BE THERE; A HOME THAT IS NO MOUNT IS NOT SYNCED: a home not
// mounted is the guest's own disk, nothing of the owner's.
func TestTheHomeIsSyncedOnlyWhenItIsAMountAndTheCheckoutAlways(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	home := filepath.Join(dir, "home")

	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}

	if mounted, err := isMountPoint(home); err != nil || mounted {
		t.Fatalf("a plain directory is a mount point: %t (%v)", mounted, err)
	}

	if mounted, err := isMountPoint("/proc"); err != nil || !mounted {
		t.Fatalf("/proc is not a mount point: %t (%v)", mounted, err)
	}

	if err := (SystemdAgent{Home: home, Checkout: dir}).Sync(t.Context()); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if err := (SystemdAgent{Home: filepath.Join(dir, "absent"), Checkout: filepath.Join(dir, "absent")}).
		Sync(t.Context()); err == nil {
		t.Fatal("a sync of a checkout that is not there was answered done")
	}
}

// THE AGENT IS STARTED AGAIN BY RESTARTING ITS UNIT, a oneshot that remains active once its
// processes ended, so a start would be taken as done; and its settle's marker goes first.
func TestTheAgentIsStartedAgainByRestartingItsUnit(t *testing.T) {
	t.Parallel()

	root, cgroup := unitCgroup(t, false)
	systemctl, calls := fakeSystemctl(t, cgroup, false)
	marker := filepath.Join(t.TempDir(), "agent-settled")

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := (SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker}).
		Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := calledWith(t, calls); got != "restart -- "+agentUnit {
		t.Fatalf("Start ran systemctl %q, want the unit restarted", got)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Start left the settle's marker, which its start refuses by (%v)", err)
	}
}
