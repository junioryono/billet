//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

	// WHETHER A MARKER WAS THERE WHEN IT RAN, beside what it was asked.
	marked := `[ -e "$BILLET_TEST_MARKER" ] && echo marked >>'` + calls + `'`
	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n" + marked + "\n" + end + "\nexit 0\n"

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
// and is ended once nothing in its cgroup, or beneath it, is left. Not parallel: it names
// the marker to the fake systemctl through the environment.
func TestTheAgentIsEndedBySignallingItsUnitAndWaitingForItsCgroup(t *testing.T) {
	root, cgroup := unitCgroup(t, true)
	systemctl, calls := fakeSystemctl(t, cgroup, true)
	marker := filepath.Join(t.TempDir(), "agent-settled")
	t.Setenv("BILLET_TEST_MARKER", marker)

	a := SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker}

	if err := a.End(t.Context()); err != nil {
		t.Fatalf("End: %v", err)
	}

	if got := calledWith(t, calls); got != "kill --signal=SIGTERM -- "+agentUnit+"\nmarked" {
		t.Fatalf("End ran systemctl %q, want SIGTERM to the unit with its marker already left", got)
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
	marker = filepath.Join(t.TempDir(), "agent-settled")

	if err := (SystemdAgent{Systemctl: idle, Unit: agentUnit, CgroupRoot: emptyRoot, Marker: marker}).
		End(t.Context()); err != nil {
		t.Fatalf("an agent with no process: %v", err)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("an agent with no process had systemd asked (%v)", err)
	}

	// ITS MARKER SAYS IT ENDED NOTHING, so a refused removal's start again starts nothing.
	if err := (SystemdAgent{Systemctl: idle, Unit: agentUnit, CgroupRoot: emptyRoot, Marker: marker}).
		Start(t.Context()); !errors.Is(err, ErrNotEnded) {
		t.Fatalf("Start after a settle that ended nothing: %v, want ErrNotEnded", err)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("Start after a settle that ended nothing asked systemd (%v)", err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Start after a settle that ended nothing left its marker (%v)", err)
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
//
// Not parallel: every Sync shares the package's one-sync gate, which a parallel one would
// hold.
func TestTheHomeIsSyncedOnlyWhenItIsAMountAndTheCheckoutAlways(t *testing.T) {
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
// Not parallel: it names the marker to the fake systemctl through the environment.
func TestTheAgentIsStartedAgainByRestartingItsUnit(t *testing.T) {
	root, cgroup := unitCgroup(t, false)
	systemctl, calls := fakeSystemctl(t, cgroup, false)
	marker := filepath.Join(t.TempDir(), "agent-settled")
	t.Setenv("BILLET_TEST_MARKER", marker)

	// A MARKER SAYING ITS SETTLE ENDED THE AGENT.
	if err := os.WriteFile(marker, []byte(strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	var restarted []bool

	a := SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker,
		Restart: func(context.Context) error {
			_, err := os.Stat(marker)
			restarted = append(restarted, os.IsNotExist(err))

			return nil
		}}

	if err := a.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if len(restarted) != 1 || !restarted[0] {
		t.Fatalf("Start started the agent %d times, its marker gone first %v; want once, the marker gone",
			len(restarted), restarted)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("Start ran systemctl itself rather than through its restart (%v)", err)
	}

	// NO MARKER IS NO SETTLE THAT ENDED THE AGENT: a healthy agent is not restarted.
	if err := a.Start(t.Context()); !errors.Is(err, ErrNotEnded) {
		t.Fatalf("Start with no marker: %v, want ErrNotEnded", err)
	}

	if len(restarted) != 1 {
		t.Fatalf("Start with no marker started the agent")
	}

	// NONE GIVEN IS NO START AT ALL, never the unit's restart over a stop (#1463).
	if err := os.WriteFile(marker, []byte("4102444800\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a.Restart = nil
	if err := a.Start(t.Context()); err == nil || errors.Is(err, ErrNotEnded) {
		t.Fatalf("Start with no way to start the agent: %v", err)
	}
}

// A SETTLE WHOSE AGENT AN EARLIER SETTLE ENDED, AND WHOSE START AGAIN NEVER CAME, KEEPS WHAT IT
// IS OWED: its marker still says the agent was ended, so a refused removal starts it again.
func TestASettleKeepsAnEarlierSettlesUnkeptStart(t *testing.T) {
	root, cgroup := unitCgroup(t, false)
	systemctl, calls := fakeSystemctl(t, cgroup, false)
	marker := filepath.Join(t.TempDir(), "agent-settled")
	t.Setenv("BILLET_TEST_MARKER", marker)

	if err := os.WriteFile(marker, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	started := 0
	a := SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker,
		Restart: func(context.Context) error { started++; return nil }}

	if err := a.End(t.Context()); err != nil {
		t.Fatalf("End: %v", err)
	}

	if err := a.Start(t.Context()); err != nil || started != 1 {
		t.Fatalf("Start after an earlier settle's unkept start started %d (%v), want once", started, err)
	}

	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("a settle of an agent with no process asked systemd (%v)", err)
	}
}

// A MOUNTED HOME IS SYNCED, AND THEN THE CHECKOUT; a home that is no mount is not, and one
// whose sync fails fails the whole.
//
// Not parallel: every Sync shares the package's one-sync gate.
func TestAMountedHomeIsSyncedAndThenTheCheckout(t *testing.T) {
	checkout := t.TempDir()

	var synced []string

	a := SystemdAgent{Home: "/proc", Checkout: checkout, syncDir: func(dir string) error {
		synced = append(synced, dir)

		return nil
	}}

	if err := a.Sync(t.Context()); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if strings.Join(synced, ",") != "/proc,"+checkout {
		t.Fatalf("Sync wrote back %q, want the mounted home and then the checkout", synced)
	}

	failing := SystemdAgent{Home: "/proc", Checkout: checkout, syncDir: func(dir string) error {
		if dir == "/proc" {
			return os.ErrDeadlineExceeded
		}

		return nil
	}}

	if err := failing.Sync(t.Context()); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a home whose sync failed answered %v, want its failure", err)
	}
}

// A RESTART THAT FAILED LEAVES THE START OWED: a later settle finding no agent keeps it, and
// its refused removal starts the agent again.
func TestARestartThatFailedLeavesItsStartOwed(t *testing.T) {
	root, cgroup := unitCgroup(t, false)
	dir := t.TempDir()
	marker := filepath.Join(dir, "agent-settled")

	if err := os.WriteFile(marker, []byte(strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)+"\n"),
		0o644); err != nil {
		t.Fatal(err)
	}

	a := SystemdAgent{Unit: agentUnit, CgroupRoot: root, Marker: marker,
		Restart: func(context.Context) error { return errors.New("the reload failed") }}
	if err := a.Start(t.Context()); err == nil || errors.Is(err, ErrNotEnded) {
		t.Fatalf("a restart that failed answered %v", err)
	}

	raw, err := os.ReadFile(marker)
	if err != nil || !endedBefore(raw) {
		t.Fatalf("a restart that failed left %q (%v), want its start owed", raw, err)
	}

	if _, held, err := SettledUntil(marker, time.Now().Add(time.Second)); held || err != nil {
		t.Fatalf("a restart that failed left a marker holding the agent's start back (%v)", err)
	}

	systemctl, _ := fakeSystemctl(t, cgroup, false)
	t.Setenv("BILLET_TEST_MARKER", marker)

	started := 0
	a.Systemctl = systemctl
	a.Restart = func(context.Context) error { started++; return nil }

	if err := a.End(t.Context()); err != nil {
		t.Fatalf("End: %v", err)
	}

	if err := a.Start(t.Context()); err != nil || started != 1 {
		t.Fatalf("the owed start started %d (%v), want once", started, err)
	}

	// A STOP THAT STANDS OWES NOTHING (#1463): a later settle and refused removal never undo it;
	// NOR AN AGENT ITS SUPERVISOR STARTS, whose restart is its own.

	for _, stands := range []error{ErrNotEnded, ErrHandedOver} {
		if err := os.WriteFile(marker, []byte("4102444800\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		a.Restart = func(context.Context) error { return fmt.Errorf("stood: %w", stands) }
		if err := a.Start(t.Context()); !errors.Is(err, stands) {
			t.Fatalf("a start answered %v, want %v", err, stands)
		}

		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("a start answered %v left its start owed (%v)", stands, err)
		}
	}
}

// AN AGENT WHOSE ATTEMPT RECORDED ITS END IS NO AGENT A SETTLE ENDED (#1463), whatever it left
// running in its unit's cgroup: that is ended for the sync, and the settle's marker says idle,
// so a refused removal never starts an agent its owner exited. A record that cannot be read
// may be an agent that runs, so its start is owed. Not parallel: it names the marker to the
// fake systemctl through the environment.
func TestAnEndRecordedIsNoAgentWhateverItLeftRunning(t *testing.T) {
	for name, c := range map[string]struct {
		ended bool
		err   error
		idle  bool
	}{
		"its end recorded":          {ended: true, idle: true},
		"no end recorded":           {},
		"a record that is not read": {err: errors.New("unreadable")},
	} {
		root, cgroup := unitCgroup(t, true)
		systemctl, calls := fakeSystemctl(t, cgroup, true)
		marker := filepath.Join(t.TempDir(), "agent-settled")
		t.Setenv("BILLET_TEST_MARKER", marker)

		// THE ATTEMPT IT ENDS IS NAMED, only where it ends an agent, before it signals the unit.
		named := ""
		a := SystemdAgent{Systemctl: systemctl, Unit: agentUnit, CgroupRoot: root, Marker: marker,
			AttemptEnded: func(context.Context) (bool, error) { return c.ended, c.err },
			Ending: func() error {
				if _, err := os.Stat(calls); os.IsNotExist(err) {
					named = "before"
				} else {
					named = "after"
				}

				return nil
			}}

		if err := a.End(t.Context()); err != nil {
			t.Fatalf("%s: End: %v", name, err)
		}

		if want := map[bool]string{true: "", false: "before"}[c.idle]; named != want {
			t.Errorf("%s: the settle named its attempt %q its signal, want %q", name, named, want)
		}

		if got := calledWith(t, calls); !strings.HasPrefix(got, "kill --signal=SIGTERM -- "+agentUnit) {
			t.Errorf("%s: what was left running was not ended (systemctl %q)", name, got)
		}

		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}

		if got := !endedBefore(raw); got != c.idle {
			t.Errorf("%s: the settle left %q, idle %t, want %t", name, raw, got, c.idle)
		}
	}
}
