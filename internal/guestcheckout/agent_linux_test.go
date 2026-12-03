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

// fakeSystemctl writes a systemctl that records its arguments, and empties the unit's
// cgroup on a kill when empties is set, as the unit's processes ending would.
func fakeSystemctl(t *testing.T, cgroup string, empties bool) (string, string) {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	empty := ""

	if empties {
		empty = `[ "$1" = kill ] && : >'` + filepath.Join(cgroup, "cgroup.procs") + `'`
	}

	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n" + empty + "\nexit 0\n"

	bin := filepath.Join(dir, "systemctl")
	if err := forkSafeWriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return bin, calls
}

// unitCgroup makes a unit's cgroup under a root of the test's own, holding procs.
func unitCgroup(t *testing.T, unit, procs string) (string, string) {
	t.Helper()

	root := t.TempDir()
	cgroup := filepath.Join(root, unit)

	if err := os.MkdirAll(cgroup, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte(procs), 0o644); err != nil {
		t.Fatal(err)
	}

	return root, cgroup
}

// THE AGENT IS ENDED BY SIGTERM TO ITS WHOLE UNIT, and is ended once its cgroup is empty.
func TestTheAgentIsEndedBySignallingItsUnitAndWaitingForItsCgroup(t *testing.T) {
	t.Parallel()

	const unit = "billet-guest-coding-agent.service"

	root, cgroup := unitCgroup(t, unit, "1234\n1240\n")
	systemctl, calls := fakeSystemctl(t, cgroup, true)

	a := SystemdAgent{Systemctl: systemctl, Unit: unit, CgroupRoot: root}

	if err := a.End(t.Context()); err != nil {
		t.Fatalf("End: %v", err)
	}

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	if strings.TrimSpace(string(got)) != "kill --signal=SIGTERM -- "+unit {
		t.Fatalf("End ran systemctl %q, want SIGTERM to the unit", got)
	}
}

// AN AGENT THAT DOES NOT END is answered an error at its bound; ONE WITH NO PROCESS is
// ended already, and nothing is asked of systemd.
func TestAnAgentThatDoesNotEndIsAnErrorAndOneWithNoProcessIsEnded(t *testing.T) {
	t.Parallel()

	const unit = "billet-guest-coding-agent.service"

	root, cgroup := unitCgroup(t, unit, "1234\n")
	systemctl, _ := fakeSystemctl(t, cgroup, false)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	if err := (SystemdAgent{Systemctl: systemctl, Unit: unit, CgroupRoot: root}).End(ctx); err == nil {
		t.Fatal("an agent whose processes never ended was answered ended")
	}

	emptyRoot, emptyCgroup := unitCgroup(t, unit, "")
	idle, calls := fakeSystemctl(t, emptyCgroup, false)

	if err := (SystemdAgent{Systemctl: idle, Unit: unit, CgroupRoot: emptyRoot}).End(t.Context()); err != nil {
		t.Fatalf("an agent with no process: %v", err)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("an agent with no process had systemd asked (%v)", err)
	}

	gone := t.TempDir()

	if err := (SystemdAgent{Systemctl: idle, Unit: unit, CgroupRoot: gone}).End(t.Context()); err != nil {
		t.Fatalf("an agent whose unit has no cgroup: %v", err)
	}
}

// THE CHECKOUT IS SYNCED, AND A HOME THAT IS NO MOUNT IS NOT: a home not mounted is the
// guest's own disk, nothing of the owner's.
func TestTheHomeIsSyncedOnlyWhenItIsAMount(t *testing.T) {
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
		Sync(t.Context()); err != nil {
		t.Fatalf("Sync of what is not there: %v", err)
	}
}

// THE AGENT IS STARTED AGAIN BY STARTING ITS UNIT.
func TestTheAgentIsStartedAgainByItsUnit(t *testing.T) {
	t.Parallel()

	const unit = "billet-guest-coding-agent.service"

	root, cgroup := unitCgroup(t, unit, "")
	systemctl, calls := fakeSystemctl(t, cgroup, false)

	if err := (SystemdAgent{Systemctl: systemctl, Unit: unit, CgroupRoot: root}).Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	if strings.TrimSpace(string(got)) != "start -- "+unit {
		t.Fatalf("Start ran systemctl %q, want the unit started", got)
	}
}
