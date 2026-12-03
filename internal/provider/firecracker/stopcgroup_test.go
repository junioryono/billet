package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

	// A MOUNT POINT THE KERNEL ESCAPES (a space) AND ONE IT DOES NOT (a no-break space, which
	// strings.Fields would split on), behind a line that is not cgroup2's.
	const noBreakSpace = "\u00a0"

	hierarchy := filepath.Join(t.TempDir(), "cg"+noBreakSpace+"roup x")
	if err := os.MkdirAll(hierarchy, 0o700); err != nil {
		t.Fatal(err)
	}

	escaped := strings.ReplaceAll(hierarchy, " ", `\040`)
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")

	mount := func(root string) {
		t.Helper()

		lines := "34 48 0:29 / /run rw,nosuid,nodev shared:13 - tmpfs tmpfs rw\n" +
			"47 44 0:30 " + root + " " + escaped + " rw,nosuid - cgroup2 cgroup2 rw\n"
		if err := os.WriteFile(mountinfo, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	h.p.procMountInfoPath = mountinfo

	// A MOUNT OF A SUBTREE IS NOT THE HOST'S WHOLE HIERARCHY.
	mount("/tenant")

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read through a mount of a subtree = %v, %v, want refused", state, err)
	}

	// NOR IS A CGROUP NAMESPACE OF THIS PROCESS'S OWN, whatever /proc/1's is.
	mount("/")

	h.p.cgroupNS = func(path string) (string, error) {
		if path == "/proc/self/ns/cgroup" {
			return "cgroup:[4026532999]", nil
		}

		return "cgroup:[4026532999]", nil
	}

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read from a namespace of this process's own = %v, %v, want refused", state, err)
	}

	// AND ONE WHOSE NAMESPACE CANNOT BE READ IS COULD-NOT-TELL.
	h.p.cgroupNS = func(string) (string, error) { return "", errors.New("permission denied") }

	if state, err := h.p.cgroupStateOf(j); err == nil {
		t.Fatalf("a cgroup read with its namespace unread = %v, want could-not-tell", state)
	}

	h.p.cgroupNS = func(string) (string, error) { return initCgroupNS, nil }

	// A PATH SOMETHING ELSE IS MOUNTED OVER IS NOT THE HIERARCHY, and one whose mount cannot be
	// read is could-not-tell.
	shadowed := map[string]uint64{hierarchy: 99}
	h.p.mountIDFn = func(path string) (uint64, error) {
		if id, ok := shadowed[path]; ok {
			return id, nil
		}

		return 47, nil
	}

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read through a hierarchy mounted over = %v, %v, want refused", state, err)
	}

	h.p.mountIDFn = func(string) (uint64, error) { return 0, errors.New("statx: operation not permitted") }

	if state, err := h.p.cgroupStateOf(j); err == nil {
		t.Fatalf("a cgroup read with its mount unread = %v, want could-not-tell", state)
	}

	h.p.mountIDFn = func(path string) (uint64, error) {
		if id, ok := shadowed[path]; ok {
			return id, nil
		}

		return 47, nil
	}

	delete(shadowed, hierarchy)

	// AN EXECUTABLE'S DIRECTORY MOUNTED OVER HIDES ITS CGROUPS: their absence is refused.
	execDir := filepath.Join(hierarchy, j.execName)
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}

	shadowed[execDir] = 99

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup absent beneath a directory mounted over = %v, %v, want refused", state, err)
	}

	delete(shadowed, execDir)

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

	// A CGROUP'S DIRECTORY MOUNTED OVER IS NOT READ AS THE CGROUP, NOR KILLED.
	shadowed[dir] = 99

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read through its directory mounted over = %v, %v, want refused", state, err)
	}

	if err := h.p.killCgroup(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a kill through a cgroup's directory mounted over = %v, want refused", err)
	}

	delete(shadowed, dir)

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

	var (
		killed bool
		reads  int
	)

	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		reads++
		if !killed {
			return cgroupPopulated, nil
		}

		return cgroupAbsent, nil
	}

	// THE MARK IS THERE BEFORE THE KILL, naming this boot, so a crash after the kill finds it.
	h.p.cgroupKillFn = func(j jail) error {
		raw, err := os.ReadFile(filepath.Join(j.dir(), hadCgroupFile))
		if err != nil || strings.TrimSpace(string(raw)) != thisBoot {
			t.Errorf("at the kill the jail's record of its cgroup = %q, %v, want this boot's", raw, err)
		}

		killed = true

		return nil
	}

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

// cgroupBaseOf is the harness's stand-in for the cgroup2 hierarchy.
func cgroupBaseOf(t *testing.T, h *harness) string {
	t.Helper()

	root, _, err := h.p.cgroupRoot()
	if err != nil {
		t.Fatal(err)
	}

	return root
}

// A CGROUP BILLET FOUND, GONE SINCE A BOOT, WENT WITH ITS VMM (#1392): no process outlives a
// boot, so the teardown goes on, where one gone in the same boot holds; a record that names no
// boot holds too.
func TestACgroupGoneSinceABootIsItsVMMsEnd(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		recorded string
		released bool
	}{
		"an earlier boot":  {recorded: anotherBoot, released: true},
		"this boot":        {recorded: thisBoot},
		"no boot it names": {recorded: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)

			// WHAT A REBOOT LEAVES: the jail on disk with billet's record of its cgroup, no
			// cgroup, a socket nothing answers and a pid file that says nothing usable.
			if err := os.WriteFile(filepath.Join(j.dir(), hadCgroupFile), []byte(tc.recorded+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(j.pidFile(), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(j.socket()); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			running, ended, err := h.p.runState(t.Context(), j)
			if err != nil || running == tc.released || ended != tc.released {
				t.Errorf("runState = running %t, ended %t, %v, want ended %t", running, ended, err, tc.released)
			}

			if h.p.vmmNeverStartedOrExited(j) != tc.released {
				t.Errorf("the guard read the VMM's end as %t, want %t", !tc.released, tc.released)
			}

			_, err = h.p.Destroy(t.Context(), theInstance)

			h.disk.mu.Lock()
			discarded := len(h.disk.discarded)
			h.disk.mu.Unlock()

			if tc.released && (err != nil || discarded != 1) {
				t.Fatalf("Destroy after a boot = %v with %d discards, want it finished", err, discarded)
			}

			if !tc.released && (err == nil || discarded != 0) {
				t.Fatalf("Destroy = %v with %d discards, want it held", err, discarded)
			}
		})
	}
}

// A BOOT THAT CANNOT BE NAMED KILLS NOTHING (#1392): the record a retry needs could not be
// written, so the cgroup is left as it is and the destroy held.
func TestAStopThatCannotRecordItsCgroupKillsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	h.p.bootIDPath = filepath.Join(t.TempDir(), "missing")

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy that could not record its cgroup succeeded")
	}

	h.mu.Lock()
	kills := c.kills
	h.mu.Unlock()

	h.disk.mu.Lock()
	discarded := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if kills != 0 || discarded != 0 {
		t.Fatalf("the cgroup was killed %d times and the disk discarded %d times, want neither", kills, discarded)
	}
}

// THE GUARD REFUSES WHILE THE CGROUP MAY HOLD THE VMM (#1392), whatever the chroot says: one with
// no pid file and no socket reads as never started, which its cgroup belies.
func TestTheGuardRefusesWhileTheCgroupMayHoldTheVMM(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]*fakeCgroup{
		"populated":      {populated: true},
		"cannot be read": {populated: true, readErr: errors.New("read cgroup.events: input/output error")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)
			for _, path := range []string{j.pidFile(), j.socket()} {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}

			if !h.p.vmmNeverStartedOrExited(j) {
				t.Fatal("with no cgroup the guard did not read the VMM as never started, so this proves nothing")
			}

			h.putCgroup(theInstance, c)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			if err := h.p.notExecuting(t.Context(), j, res); err == nil {
				t.Fatal("the guard passed a VMM its cgroup may hold")
			}
		})
	}
}

// AN EMPTIED CGROUP OUTRANKS A SOCKET THE VMM LEFT AS A LOOP (#1392): its VMM is listed ended,
// and the guard passes, where the socket alone would say it may run for ever.
func TestAnEmptiedCgroupOutranksTheSocket(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	if err := os.Remove(j.socket()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if err := os.Symlink(j.socket(), j.socket()); err != nil {
		t.Fatal(err)
	}

	if running, _, err := h.p.runState(t.Context(), j); err != nil || !running {
		t.Fatalf("with no cgroup a looping socket = running %t, %v, want running, so this proves nothing",
			running, err)
	}

	h.putCgroup(theInstance, &fakeCgroup{})

	running, ended, err := h.p.runState(t.Context(), j)
	if err != nil || running || !ended {
		t.Fatalf("runState of an emptied cgroup behind a looping socket = running %t, ended %t, %v, want ended",
			running, ended, err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.p.notExecuting(t.Context(), j, res); err != nil {
		t.Fatalf("the guard refused an emptied cgroup behind a looping socket: %v", err)
	}
}

// A CGROUP THAT WILL NOT GO KEEPS THE CLAIMS (#1392), in a Destroy and in a failed launch's
// unwind alike: it is removed after the jail and before them.
func TestACgroupThatWillNotGoKeepsTheClaims(t *testing.T) {
	t.Parallel()

	refuse := func(h *harness) *atomic.Int32 {
		var asked atomic.Int32

		h.p.removeCgroupFn = func(jail) error {
			asked.Add(1)

			return errors.New("firecracker: remove the cgroup: device or resource busy")
		}

		return &asked
	}

	uidClaims := func(t *testing.T, h *harness) int {
		t.Helper()

		entries, err := os.ReadDir(h.p.claimsDir("uids"))
		if err != nil {
			t.Fatal(err)
		}

		return len(entries)
	}

	t.Run("destroy", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.launch(t)

		asked := refuse(h)

		if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
			t.Fatal("a Destroy whose cgroup would not go succeeded")
		}

		if asked.Load() == 0 {
			t.Fatal("the Destroy never reached the cgroup's removal, so this proves nothing")
		}

		if n := uidClaims(t, h); n != 1 {
			t.Fatalf("%d uid claims after a Destroy whose cgroup would not go, want the jail's kept", n)
		}
	})

	t.Run("unwind", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.refuse = func(bin string, args []string) error {
			if bin == ipBinary && slices.Contains(args, "master") {
				return errors.New("RTNETLINK answers: Operation not permitted")
			}

			return nil
		}

		asked := refuse(h)

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
			t.Fatal("a launch whose tap could not be bridged succeeded")
		}

		if asked.Load() == 0 {
			t.Fatal("the unwind never reached the cgroup's removal, so this proves nothing")
		}

		if n := uidClaims(t, h); n != 1 {
			t.Fatalf("%d uid claims after an unwind whose cgroup would not go, want the jail's kept", n)
		}
	})
}

// NOTHING IS STARTED ON A HOST WHERE ITS MICROVM COULD NOT BE STOPPED (#1392): with the cgroup2
// hierarchy not proved the host's, a launch is refused before anything is claimed or cloned.
func TestALaunchIsRefusedWhereItsVMMCouldNotBeStopped(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.cgroupNS = func(string) (string, error) { return "cgroup:[4026532999]", nil }

	if _, err := h.p.Launch(t.Context(), aSpec()); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a launch on a host whose cgroup hierarchy is not the host's = %v, want refused", err)
	}

	entries, err := os.ReadDir(h.p.claimsDir("uids"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Fatalf("a refused launch left %d uid claims", len(entries))
	}

	h.disk.mu.Lock()
	cloned := len(h.disk.cloned)
	h.disk.mu.Unlock()

	if cloned != 0 {
		t.Fatalf("a refused launch cloned %d root disks", cloned)
	}
}
