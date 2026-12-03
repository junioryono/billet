package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A VMM IS STOPPED THROUGH ITS CGROUP, WHATEVER ITS CHROOT SAYS (#1392): one that removed its
// pid file and its socket, as an escaped VMM can, is killed as a group, and the teardown goes
// on only once the cgroup says it holds nothing.
func TestADestroyKillsThroughTheCgroupWhateverThePidFileSays(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	j := h.p.jailFor(theInstance)
	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	h.mu.Lock()
	kills, populated := c.kills, c.populated
	h.mu.Unlock()

	if kills != 1 || populated {
		t.Fatalf("the cgroup was killed %d times and is populated %t, want killed once and empty", kills, populated)
	}
}

// A CGROUP THAT STILL HOLDS A PROCESS ONCE ITS KILL'S BOUND HAS PASSED, OR CANNOT BE READ, HOLDS
// THE DESTROY (#1392): what it held is could-not-tell, so its jail and its claims stay.
func TestACgroupNotProvedEmptyHoldsTheDestroy(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]*fakeCgroup{
		"still populated after its kill": {populated: true, stuck: true},
		"cannot be read":                 {populated: true, readErr: errors.New("read cgroup.events: input/output error")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			res, err := resourcesOf(h.p.jailFor(theInstance))
			if err != nil {
				t.Fatal(err)
			}

			h.putCgroup(theInstance, c)

			if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
				t.Fatal("a Destroy whose cgroup was not proved empty succeeded")
			}

			if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
				t.Fatalf("the jail went: %v", err)
			}

			for _, claim := range claimsOf(h, res) {
				if !claimExists(t, claim) {
					t.Errorf("the claim %s was released", claim)
				}
			}

			h.disk.mu.Lock()
			discarded := len(h.disk.discarded)
			h.disk.mu.Unlock()

			if discarded != 0 {
				t.Fatal("the root disk was discarded under a VMM not proved stopped")
			}
		})
	}
}

// AN EMPTY CGROUP IS NOT KILLED (#1392): nothing in it runs.
func TestAnEmptyCgroupIsNotKilled(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	c := &fakeCgroup{}
	h.putCgroup(theInstance, c)

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	h.mu.Lock()
	kills := c.kills
	h.mu.Unlock()

	if kills != 0 {
		t.Fatalf("an empty cgroup was killed %d times", kills)
	}
}

// A CGROUP'S EVENTS ARE READ BY THEIR POPULATED LINE, AND NOTHING ELSE COUNTS (#1392).
func TestCgroupEventsAreReadByTheirPopulatedLine(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]cgroupState{
		"populated 1\nfrozen 0\n": cgroupPopulated,
		"populated 0\nfrozen 1\n": cgroupEmpty,
		"frozen 0\npopulated 1\n": cgroupPopulated,
	} {
		if got, err := parseCgroupEvents([]byte(raw)); err != nil || got != want {
			t.Errorf("parseCgroupEvents(%q) = %v, %v, want %v", raw, got, err, want)
		}
	}

	for _, raw := range []string{"", "frozen 0\n", "populated 2\n", "populated\n"} {
		if got, err := parseCgroupEvents([]byte(raw)); err == nil {
			t.Errorf("parseCgroupEvents(%q) = %v, want could-not-tell", raw, got)
		}
	}
}

// THE CGROUP IS READ AND KILLED AT THE PATH BILLET'S RECORD GIVES (#1392): the hierarchy's mount,
// the jailer's executable and the jail's id, never anything the chroot names.
func TestTheCgroupIsReadAndKilledAtTheRecordsPath(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)

	hierarchy := t.TempDir()
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")

	mount := func(root string) {
		t.Helper()

		line := "47 44 0:30 " + root + " " + hierarchy + " rw,nosuid shared:7 - cgroup2 cgroup2 rw\n"
		if err := os.WriteFile(mountinfo, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	h.p.procMountInfoPath = mountinfo

	// A MOUNT OF A SUBTREE IS NOT THE HOST'S WHOLE HIERARCHY.
	mount("/tenant")

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read through a mount of a subtree = %v, %v, want refused", state, err)
	}

	// NOR IS A CGROUP NAMESPACE OF THIS PROCESS'S OWN.
	mount("/")

	h.p.cgroupNS = func(path string) (string, error) {
		if path == "/proc/self/ns/cgroup" {
			return "cgroup:[4026532999]", nil
		}

		return "cgroup:[4026531835]", nil
	}

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read from a namespace of this process's own = %v, %v, want refused", state, err)
	}

	// AND ONE WHOSE NAMESPACE CANNOT BE READ IS COULD-NOT-TELL.
	h.p.cgroupNS = func(string) (string, error) { return "", errors.New("permission denied") }

	if state, err := h.p.cgroupStateOf(j); err == nil {
		t.Fatalf("a cgroup read with its namespace unread = %v, want could-not-tell", state)
	}

	h.p.cgroupNS = func(string) (string, error) { return "cgroup:[4026531835]", nil }

	if state, err := h.p.cgroupStateOf(j); err != nil || state != cgroupAbsent {
		t.Fatalf("a cgroup that is not there = %v, %v, want absent", state, err)
	}

	dir := filepath.Join(hierarchy, j.execName, j.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.cgroupStateOf(j); err == nil {
		t.Fatal("a cgroup directory with no cgroup.events was read as something")
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if state, err := h.p.cgroupStateOf(j); err != nil || state != cgroupPopulated {
		t.Fatalf("a populated cgroup = %v, %v", state, err)
	}

	if err := h.p.killCgroup(j); err == nil || !strings.Contains(err.Error(), "does not offer") {
		t.Fatalf("a kill with no cgroup.kill = %v, want refused for the kernel", err)
	}

	kill := filepath.Join(dir, "cgroup.kill")
	if err := os.WriteFile(kill, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.p.killCgroup(j); err != nil {
		t.Fatalf("killCgroup: %v", err)
	}

	if raw, err := os.ReadFile(kill); err != nil || string(raw) != "1" {
		t.Fatalf("cgroup.kill holds %q, %v, want 1", raw, err)
	}
}

// A CGROUP GONE SINCE ITS KILL IS NOT ITS VMM'S END (#1392): something other than the teardown
// removed it, which says nothing of what it held, so the destroy is held.
func TestACgroupGoneSinceItsKillHoldsTheDestroy(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	var reads int

	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		reads++
		if reads == 1 {
			return cgroupPopulated, nil
		}

		return cgroupAbsent, nil
	}
	h.p.cgroupKillFn = func(jail) error { return nil }

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil || !strings.Contains(err.Error(), "removed by") {
		t.Fatalf("a Destroy whose cgroup went after its kill = %v, want it held", err)
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Fatalf("the jail went: %v", err)
	}
}

// A VMM WHOSE SOCKET NOTHING ANSWERS IS LISTED RUNNING WHILE ITS CGROUP HOLDS IT (#1392): the
// socket and the pid file are the chroot's, and a VMM that took them away still runs, so it is
// never read as ended, which a drain would stop waiting for.
func TestAListReadsAVMMRunningWhileItsCgroupHoldsIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	h.putCgroup(theInstance, &fakeCgroup{populated: true})

	j := h.p.jailFor(theInstance)
	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	running, ended, err := h.p.runState(t.Context(), j)
	if err != nil || !running || ended {
		t.Fatalf("runState of a VMM its cgroup holds = running %t, ended %t, %v, want running", running, ended, err)
	}
}

// A TEARDOWN RETRIED AFTER ITS VMM WAS PROVED GONE READS ITS CGROUP AGAIN, NEVER THE CHROOT
// (#1392): the emptied cgroup stays until the jail goes, so a pid file the VMM left malformed
// does not hold every retry.
func TestARetryAfterAProvedStopReadsTheCgroupNotThePidFile(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	h.disk.mu.Lock()
	h.disk.discardErr = errors.New("ceph: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy whose discard failed succeeded")
	}

	// WHAT A DEAD VMM COULD HAVE LEFT: a pid file that is no pid.
	if err := os.WriteFile(h.p.jailFor(theInstance).pidFile(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.discardErr = nil
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retry, its VMM proved gone by its cgroup: %v", err)
	}
}

// A CGROUP BILLET KILLED THROUGH, GONE SINCE, HOLDS EVERY RETRY, NOT ONLY THE FIRST (#1392): the
// jail says it had one, so its absence is never read as a VMM that had none.
func TestACgroupGoneSinceItsKillHoldsEveryRetry(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	var reads int

	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		reads++
		if reads == 1 {
			return cgroupPopulated, nil
		}

		return cgroupAbsent, nil
	}
	h.p.cgroupKillFn = func(jail) error { return nil }

	for attempt := range 2 {
		if _, err := h.p.Destroy(t.Context(), theInstance); err == nil || !strings.Contains(err.Error(), "removed by") {
			t.Fatalf("Destroy %d of a VMM whose cgroup went after its kill = %v, want it held", attempt, err)
		}
	}

	h.disk.mu.Lock()
	discarded := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if discarded != 0 {
		t.Fatal("a retry discarded the root disk of a VMM whose cgroup went after its kill")
	}
}

// AN EMPTIED CGROUP IS ITS VMM'S END TO A SAVED WORKSPACE'S GUARD (#1392): a pid file the VMM left
// malformed does not refuse a teardown retried after a proved stop.
func TestAnEmptiedCgroupIsTheVMMsEndToTheGuard(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	if err := os.WriteFile(j.pidFile(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if h.p.vmmNeverStartedOrExited(j) {
		t.Fatal("a malformed pid file with no cgroup was read as the VMM's end, so this proves nothing")
	}

	h.putCgroup(theInstance, &fakeCgroup{})

	if !h.p.vmmNeverStartedOrExited(j) {
		t.Fatal("an emptied cgroup was not read as its VMM's end")
	}
}

// A VMM WHOSE CGROUP IS EMPTIED IS LISTED ENDED (#1392), whatever its pid file says, so a drain
// stops waiting for it.
func TestAListReadsAVMMEndedWhenItsCgroupIsEmptied(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	h.putCgroup(theInstance, &fakeCgroup{})

	running, ended, err := h.p.runState(t.Context(), j)
	if err != nil || running || !ended {
		t.Fatalf("runState of a VMM whose cgroup is emptied = running %t, ended %t, %v, want ended", running, ended, err)
	}
}
