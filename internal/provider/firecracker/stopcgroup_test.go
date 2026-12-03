package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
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

	// A MOUNT POINT WITH A NO-BREAK SPACE, which the kernel does not escape and strings.Fields
	// would split on, behind a line that is not cgroup2's and a cgroup2 line the jailer's
	// pattern skips for its source.
	const noBreakSpace = "\u00a0"

	hierarchy := filepath.Join(t.TempDir(), "cg"+noBreakSpace+"roup")
	if err := os.MkdirAll(hierarchy, 0o700); err != nil {
		t.Fatal(err)
	}

	mountinfo := filepath.Join(t.TempDir(), "mountinfo")

	table := func(root, point string) {
		t.Helper()

		lines := "34 48 0:29 / /run rw,nosuid,nodev shared:13 - tmpfs tmpfs rw\n" +
			"52 44 0:30 / /elsewhere rw,nosuid - cgroup2 Cgroup2 rw\n" +
			"47 44 0:30 " + root + " " + point + " rw,nosuid - cgroup2 cgroup2 rw\n"
		if err := os.WriteFile(mountinfo, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mount := func(root string) {
		t.Helper()

		table(root, hierarchy)
	}

	h.p.procMountInfoPath = mountinfo

	// A MOUNT POINT THE KERNEL ESCAPED IS ONE THE JAILER WOULD NOT DECODE.
	table("/", strings.ReplaceAll(filepath.Join(t.TempDir(), "cg roup"), " ", `\040`))

	if _, _, err := h.p.cgroupRoot(); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("an escaped cgroup2 mount point = %v, want refused", err)
	}

	// A MOUNT OF A SUBTREE IS NOT THE HOST'S WHOLE HIERARCHY.
	mount("/tenant")

	if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup read through a mount of a subtree = %v, %v, want refused", state, err)
	}

	// NOR IS A CGROUP NAMESPACE OF THIS PROCESS'S OWN, whatever /proc/1's is.
	mount("/")

	h.p.cgroupNS = func(string) (string, error) { return "cgroup:[4026532999]", nil }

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

	// A CGROUP'S DIRECTORY, OR ITS EVENTS, MOUNTED OVER IS NOT READ AS THE CGROUP, NOR KILLED.
	for _, over := range []string{dir, filepath.Join(dir, "cgroup.events")} {
		shadowed[over] = 99

		if state, err := h.p.cgroupStateOf(j); !errors.Is(err, errNotTheHierarchy) {
			t.Fatalf("a cgroup read with %s mounted over = %v, %v, want refused", over, state, err)
		}

		delete(shadowed, over)
	}

	shadowed[dir] = 99

	if err := h.p.killCgroup(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a kill through a cgroup's directory mounted over = %v, want refused", err)
	}

	delete(shadowed, dir)

	if state, err := h.p.cgroupStateOf(j); err != nil || state != cgroupPopulated {
		t.Fatalf("a populated cgroup = %v, %v", state, err)
	}

	if err := h.p.killCgroup(j); err == nil || !strings.Contains(err.Error(), "before 5.14") {
		t.Fatalf("a kill with no cgroup.kill = %v, want refused for the kernel", err)
	}

	kill := filepath.Join(dir, "cgroup.kill")
	if err := os.WriteFile(kill, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// NOR ITS cgroup.kill.
	shadowed[kill] = 99

	if err := h.p.killCgroup(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a kill through a cgroup.kill mounted over = %v, want refused", err)
	}

	if raw, err := os.ReadFile(kill); err != nil || len(raw) != 0 {
		t.Fatalf("a refused kill wrote %q, %v", raw, err)
	}

	delete(shadowed, kill)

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

	var killed bool

	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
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

	if h.p.vmmEnded(j, h.p.cgroupKnown(j)) {
		t.Fatal("a malformed pid file with no cgroup was read as the VMM's end, so this proves nothing")
	}

	h.putCgroup(theInstance, &fakeCgroup{})

	if !h.p.vmmEnded(j, h.p.cgroupKnown(j)) {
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
		link     bool
		empty    bool
		released bool
	}{
		"a newline alone":                {recorded: ""},
		"nothing":                        {empty: true},
		"an earlier boot":                {recorded: anotherBoot, released: true},
		"this boot":                      {recorded: thisBoot},
		"no boot it names":               {recorded: "x"},
		"one of a boot id's length only": {recorded: "zzzzzzzz-zzzz-4zzz-8zzz-zzzzzzzzzzzz"},
		"this boot in upper case":        {recorded: strings.ToUpper(thisBoot)},
		"a link":                         {link: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)

			// WHAT A REBOOT LEAVES: the jail on disk with billet's record of its cgroup, published
			// (so the claim's pending one is gone), and no cgroup. A VMM that is held leaves no
			// pid file and no socket, so only the record holds it: the pid file's word would be a
			// VMM never started.
			if err := os.Remove(filepath.Join(j.dir(), pendingCgroupFile)); err != nil {
				t.Fatal(err)
			}

			mark := filepath.Join(j.dir(), hadCgroupFile)
			if err := os.Remove(mark); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if tc.link {
				if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), mark); err != nil {
					t.Fatal(err)
				}
			} else if tc.empty {
				if err := os.WriteFile(mark, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(mark, []byte(tc.recorded+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(j.socket()); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if tc.released {
				// A PID FILE THAT SAYS NOTHING USABLE, which would hold the destroy alone.
				if err := os.WriteFile(j.pidFile(), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(j.pidFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			running, ended, err := h.p.runState(t.Context(), j)
			if err != nil || running == tc.released || ended != tc.released {
				t.Errorf("runState = running %t, ended %t, %v, want ended %t", running, ended, err, tc.released)
			}

			if h.p.vmmEnded(j, h.p.cgroupKnown(j)) != tc.released {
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

// A BOOT THAT CANNOT BE READ KILLS NOTHING, AND HOLDS THE RELEASE (#1392): whether a record beside
// the cgroup is of another boot, and the cgroup another jail's, could not be told.
func TestABootThatCannotBeReadKillsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	h.p.bootIDPath = filepath.Join(t.TempDir(), "missing")

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errBootUnknown) {
		t.Fatalf("Destroy with this boot's id unread = %v, want held for it", err)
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

			if !h.p.vmmEnded(j, h.p.cgroupKnown(j)) {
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

// AN EMPTY CGROUP IS RECORDED TOO (#1392): a teardown that found its VMM ended, failed after,
// and is retried after a boot took the cgroup goes on, rather than read a pid file the VMM
// left.
func TestAnEmptyCgroupIsRecordedForARetryAfterABoot(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	h.putCgroup(theInstance, &fakeCgroup{})

	h.disk.mu.Lock()
	h.disk.discardErr = errors.New("ceph: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy whose discard failed succeeded")
	}

	// PUBLISHED BY THE STOP THAT FOUND IT EMPTIED, so the retry below reads the published record,
	// not the claim's pending one.
	j := h.p.jailFor(theInstance)
	if marked, sameBoot, err := h.p.cgroupMark(j); err != nil || !marked || !sameBoot {
		t.Fatalf("the emptied cgroup's record = marked %t, this boot %t, %v, want published", marked, sameBoot, err)
	}

	if _, err := os.Lstat(filepath.Join(j.dir(), pendingCgroupFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the claim's pending record is still there: %v", err)
	}

	// THE BOOT: the cgroup gone, another boot id, and a pid file that says nothing usable.
	h.mu.Lock()
	delete(h.cgroups, theInstance)
	h.mu.Unlock()

	if err := os.WriteFile(h.p.bootIDPath, []byte(anotherBoot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(h.p.jailFor(theInstance).pidFile(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.discardErr = nil
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retry after a boot: %v", err)
	}
}

// A GUARD THAT SAW ITS CGROUP HOLD A PROCESS DOES NOT FORGET IT (#1392): a second read that
// finds the cgroup gone, with no record, would let a pid file the VMM removed say it never
// started.
func TestTheGuardKeepsWhatItsCgroupFirstSaid(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	var reads int

	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		reads++
		if reads == 1 {
			return cgroupPopulated, nil
		}

		return cgroupAbsent, nil
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.p.notExecuting(t.Context(), j, res); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("the guard = %v for a VMM its cgroup held when first read, want refused for its socket", err)
	}

	if reads != 1 {
		t.Fatalf("the guard read the cgroup %d times, want once", reads)
	}
}

// A CGROUP'S REMOVAL READS ITS ABSENCE ONLY ON THE HIERARCHY (#1392): beneath an executable's
// directory mounted over, an rmdir that finds nothing has removed nothing.
func TestACgroupsRemovalRefusesADirectoryMountedOver(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	j := h.p.jailFor(theInstance)

	execDir := filepath.Join(cgroupBaseOf(t, h), j.execName)
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}

	h.p.mountIDFn = func(path string) (uint64, error) {
		if path == execDir {
			return 99, nil
		}

		return 47, nil
	}

	if err := h.p.removeCgroup(j); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a cgroup's removal beneath a directory mounted over = %v, want refused", err)
	}

	if _, _, err := h.p.cgroupExecDirs(); !errors.Is(err, errNotTheHierarchy) {
		t.Fatalf("a listing of executables' directories with one mounted over = %v, want refused", err)
	}
}

// NOTHING IS STARTED WITHOUT A BOOT TO RECORD, OR A KERNEL THAT KILLS A CGROUP WHOLE (#1392),
// and nothing is claimed or cloned for it.
func TestALaunchIsRefusedWithoutWhatItsStopNeeds(t *testing.T) {
	t.Parallel()

	nothingTaken := func(t *testing.T, h *harness) {
		t.Helper()

		entries, err := os.ReadDir(h.p.claimsDir("uids"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		h.disk.mu.Lock()
		cloned := len(h.disk.cloned)
		h.disk.mu.Unlock()

		if len(entries) != 0 || cloned != 0 {
			t.Fatalf("a refused launch left %d uid claims and cloned %d root disks", len(entries), cloned)
		}

		if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a refused launch claimed its jail: %v", err)
		}
	}

	t.Run("no boot id", func(t *testing.T) {
		t.Parallel()

		var owners int

		h := newHarness(t, withDurability(
			func(f *os.File) error {
				if filepath.Base(f.Name()) == "billet-owner" {
					owners++
				}

				return f.Sync()
			},
			syncTestDirectory,
		))
		h.p.bootIDPath = filepath.Join(t.TempDir(), "missing")

		t.Cleanup(func() {
			if owners != 0 {
				t.Errorf("a launch refused before its claim wrote %d owner markers", owners)
			}
		})

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "boot") {
			t.Fatalf("a launch with no boot id to record = %v, want refused", err)
		}

		nothingTaken(t, h)
	})

	t.Run("a kernel before 5.14", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.p.kernelRelease = func() (string, error) { return "5.10.240", nil }

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "5.14") {
			t.Fatalf("a launch on a kernel with no cgroup.kill = %v, want refused", err)
		}

		nothingTaken(t, h)
	})

	t.Run("no cgroup.kill", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		if err := os.MkdirAll(filepath.Join(cgroupBaseOf(t, h), h.p.execName), 0o700); err != nil {
			t.Fatal(err)
		}

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "cgroup.kill") {
			t.Fatalf("a launch on a kernel with no cgroup.kill = %v, want refused", err)
		}

		nothingTaken(t, h)
	})
}

// A RECORD OF ANOTHER BOOT WHILE THE CGROUP IS THERE IS A CONTRADICTION, WHICH KILLS NOTHING AND
// HOLDS THE RELEASE (#1392): the VMM the cgroup holds was not started by the launch that made
// this jail's claim, so it may be another jail's of the same id under another chroot base.
func TestARecordOfAnotherBootBesideALiveCgroupKillsNothing(t *testing.T) {
	t.Parallel()

	for name, records := range map[string]map[string]string{
		"a pending record of another boot":        {pendingCgroupFile: anotherBoot},
		"a published record of another boot":      {hadCgroupFile: anotherBoot},
		"a pending record beside a published one": {hadCgroupFile: thisBoot, pendingCgroupFile: anotherBoot},
		"both records, of this boot":              {hadCgroupFile: thisBoot, pendingCgroupFile: thisBoot},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)
			for _, file := range []string{hadCgroupFile, pendingCgroupFile} {
				if err := os.Remove(filepath.Join(j.dir(), file)); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}

			for file, boot := range records {
				if err := os.WriteFile(filepath.Join(j.dir(), file), []byte(boot+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			c := &fakeCgroup{populated: true}
			h.putCgroup(theInstance, c)

			if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errCgroupUnproved) ||
				!errors.Is(err, errBootContradiction) {
				t.Fatalf("Destroy = %v, want held for the contradiction", err)
			}

			h.mu.Lock()
			kills := c.kills
			h.mu.Unlock()

			if kills != 0 {
				t.Fatalf("a cgroup beside a contradictory record was killed %d times", kills)
			}

			h.disk.mu.Lock()
			discarded := len(h.disk.discarded)
			h.disk.mu.Unlock()

			if discarded != 0 {
				t.Fatalf("the root disk was discarded %d times beside a contradictory record", discarded)
			}
		})
	}
}

// A JAIL'S CLAIM RECORDS ITS BOOT, AND A STOP PUBLISHES THAT FILE BY A RENAME (#1392): never a
// new file, which needs an inode a VMM could have used up on the jail's filesystem, and never
// a write that could leave it torn.
func TestAStopPublishesTheBootItsClaimRecorded(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	pending, mark := filepath.Join(j.dir(), pendingCgroupFile), filepath.Join(j.dir(), hadCgroupFile)

	var before unix.Stat_t
	if err := unix.Lstat(pending, &before); err != nil {
		t.Fatalf("the claim recorded no boot: %v", err)
	}

	if boot, err := readJailBoot(pending); err != nil || boot != thisBoot {
		t.Fatalf("the claim's boot = %q, %v, want this boot's", boot, err)
	}

	if marked, _, err := h.p.cgroupMark(j); err != nil || marked {
		t.Fatalf("a claimed jail = marked %t, %v, want no cgroup found", marked, err)
	}

	if err := h.p.markCgroup(j); err != nil {
		t.Fatal(err)
	}

	var after unix.Stat_t
	if err := unix.Lstat(mark, &after); err != nil || after.Ino != before.Ino {
		t.Fatalf("the cgroup record is inode %d, %v, want the claim's %d", after.Ino, err, before.Ino)
	}

	if _, err := os.Lstat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the claim's record is still there after its publication: %v", err)
	}

	if marked, sameBoot, err := h.p.cgroupMark(j); err != nil || !marked || !sameBoot {
		t.Fatalf("the published cgroup record = marked %t, this boot %t, %v", marked, sameBoot, err)
	}

	// A SECOND STOP IN THE SAME BOOT FINDS IT PUBLISHED.
	if err := h.p.markCgroup(j); err != nil {
		t.Fatalf("a second stop's record: %v", err)
	}
}

// A JAIL CLAIMED IN AN EARLIER BOOT HAD ITS VMM IN THAT BOOT (#1392): with no cgroup and no
// record published, the claim's own record says the VMM went with the boot, so a pid file it
// left does not hold the teardown; one claimed in this boot is read by its pid file.
func TestAJailClaimedInAnEarlierBootIsItsVMMsEnd(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		claimed  string
		released bool
	}{
		"an earlier boot": {claimed: anotherBoot, released: true},
		"this boot":       {claimed: thisBoot},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)
			if err := os.WriteFile(filepath.Join(j.dir(), pendingCgroupFile), []byte(tc.claimed+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// A PID FILE THAT SAYS NOTHING USABLE, which holds the teardown unless the claim speaks.
			if err := os.WriteFile(j.pidFile(), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(j.socket()); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if _, ended, err := h.p.runState(t.Context(), j); err != nil || ended != tc.released {
				t.Errorf("runState = ended %t, %v, want ended %t", ended, err, tc.released)
			}

			_, err := h.p.Destroy(t.Context(), theInstance)
			if tc.released && err != nil {
				t.Fatalf("Destroy of a jail claimed in an earlier boot = %v, want it finished", err)
			}

			if !tc.released && err == nil {
				t.Fatal("Destroy of a jail claimed in this boot, with a pid file that says nothing usable, finished")
			}
		})
	}
}

// A RECORD ALREADY PUBLISHED IS SYNCED AGAIN BY EVERY STOP, AND A JAIL FROM BEFORE ITS CLAIM MADE
// ONE GETS ONE INSTALLED (#1392): a publication whose directory sync failed is visible and not
// yet durable.
func TestEveryStopMakesItsCgroupRecordDurable(t *testing.T) {
	t.Parallel()

	var synced []string

	h := newHarness(t, withDurability(
		func(f *os.File) error { return f.Sync() },
		func(path string) error {
			synced = append(synced, path)

			return syncTestDirectory(path)
		},
	))
	h.launch(t)

	j := h.p.jailFor(theInstance)

	for attempt := range 2 {
		synced = nil

		if err := h.p.markCgroup(j); err != nil {
			t.Fatalf("stop %d's record: %v", attempt, err)
		}

		if !slices.Contains(synced, j.dir()) {
			t.Fatalf("stop %d did not sync the jail's directory: %q", attempt, synced)
		}
	}

	// A JAIL FROM BEFORE ITS CLAIM MADE A RECORD.
	for _, file := range []string{hadCgroupFile, pendingCgroupFile} {
		if err := os.Remove(filepath.Join(j.dir(), file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	if err := h.p.markCgroup(j); err != nil {
		t.Fatalf("an older jail's record: %v", err)
	}

	if marked, sameBoot, err := h.p.cgroupMark(j); err != nil || !marked || !sameBoot {
		t.Fatalf("an older jail's installed record = marked %t, this boot %t, %v", marked, sameBoot, err)
	}
}

// A RECORD THAT CANNOT BE WRITTEN STILL KILLS, HOLDS THE RELEASE ONCE, AND NEVER WEDGES (#1392): a
// VMM that filled its jail's filesystem is killed; the stop that killed it holds; and the retry,
// which finds the cgroup emptied in this boot, goes on without the record rather than keep the
// jail that holds the room for ever.
func TestARecordThatCannotBeWrittenKillsAndDoesNotWedge(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory whatever its mode")
	}

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	// NO PENDING RECORD, AS A JAIL FROM BEFORE ITS CLAIM MADE ONE, AND A DIRECTORY NOTHING MORE
	// CAN BE WRITTEN INTO, AS A FULL FILESYSTEM.
	if err := os.Remove(filepath.Join(j.dir(), pendingCgroupFile)); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(j.dir(), 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(j.dir(), 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the jail its mode back: %v", err)
		}
	})

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	_, err := h.p.Destroy(t.Context(), theInstance)
	if err == nil || !strings.Contains(err.Error(), "record that the microVM") {
		t.Fatalf("Destroy with a record that could not be written = %v, want held for the record", err)
	}

	h.mu.Lock()
	kills, populated := c.kills, c.populated
	h.mu.Unlock()

	if kills != 1 || populated {
		t.Fatalf("the cgroup was killed %d times and is populated %t, want killed once and emptied", kills, populated)
	}

	h.disk.mu.Lock()
	discarded := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if discarded != 0 {
		t.Fatal("the stop that could not record its cgroup released the root disk")
	}

	if err := os.Chmod(j.dir(), 0o755); err != nil {
		t.Fatal(err)
	}

	// THE RETRY, WITH THE RECORD STILL IMPOSSIBLE (its directory's sync refused, as on a full
	// filesystem): the cgroup emptied in this boot is the proof.
	h.p.syncDir = func(path string) error {
		if path == j.dir() {
			return errors.New("sync: no space left on device")
		}

		return syncTestDirectory(path)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retry of a teardown whose VMM its cgroup proved gone: %v", err)
	}
}

// AND BESIDE AN EMPTIED CGROUP, A RECORD OF ANOTHER BOOT HOLDS THE RELEASE TOO (#1392): the
// cgroup's emptiness is another jail's VMM's end, not this jail's.
func TestARecordOfAnotherBootBesideAnEmptiedCgroupHolds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	if err := os.WriteFile(filepath.Join(j.dir(), pendingCgroupFile), []byte(anotherBoot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.putCgroup(theInstance, &fakeCgroup{})

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errBootContradiction) {
		t.Fatalf("Destroy = %v, want held for the contradiction", err)
	}

	h.disk.mu.Lock()
	discarded := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if discarded != 0 {
		t.Fatal("the root disk was discarded beside a contradictory record")
	}
}

// A CLAIM CUT SHORT BEFORE ITS RECORD WAS IN PLACE STARTED NO VMM, AND HOLDS NOTHING (#1392): the
// record is staged and renamed, so what a crash leaves is a staged file and no record, read as
// no cgroup found, and the jail's teardown reads its pid file.
func TestAClaimCutShortBeforeItsRecordHoldsNothing(t *testing.T) {
	t.Parallel()

	var visibleUnsynced, stagedSynced, placedSynced, latched, placedAtClaim bool

	h := newHarness(t, withDurability(
		func(f *os.File) error {
			// THE STAGED RECORD IS SYNCED WHILE ITS NAME IS STILL ITS OWN.
			// THE RESOURCES ARE THE NEXT RECORD, AND SYNC THE SAME DIRECTORY: whether the claim
			// synced it is latched before they are.
			if strings.HasPrefix(filepath.Base(f.Name()), ".resources-") && !latched {
				latched, placedAtClaim = true, placedSynced
			}

			switch filepath.Base(f.Name()) {
			case pendingCgroupFile + ".new":
				// SYNCED WHOLE: the boot is written before the sync, not after.
				raw, err := os.ReadFile(f.Name())
				stagedSynced = stagedSynced || (err == nil && string(raw) == thisBoot+"\n")
				_, err = os.Lstat(filepath.Join(filepath.Dir(f.Name()), pendingCgroupFile))
				visibleUnsynced = visibleUnsynced || !errors.Is(err, os.ErrNotExist)
			case pendingCgroupFile:
				visibleUnsynced = true
			}

			return f.Sync()
		},
		func(dir string) error {
			// THE DIRECTORY IS SYNCED ONCE THE RECORD IS IN PLACE.
			if _, err := os.Lstat(filepath.Join(dir, pendingCgroupFile)); err == nil {
				placedSynced = true
			}

			return syncTestDirectory(dir)
		},
	))
	h.launch(t)

	if visibleUnsynced || !stagedSynced || !latched || !placedAtClaim {
		t.Fatalf("the claim's record: in place before it was synced %t, synced while staged %t, its directory "+
			"synced once in place by the claim %t (latched %t)", visibleUnsynced, stagedSynced, placedAtClaim, latched)
	}

	j := h.p.jailFor(theInstance)
	pending := filepath.Join(j.dir(), pendingCgroupFile)

	if err := os.Rename(pending, pending+".new"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(pending+".new", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	if marked, _, err := h.p.cgroupMark(j); err != nil || marked {
		t.Fatalf("a claim cut short = marked %t, %v, want no cgroup found", marked, err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy of a jail whose claim was cut short: %v", err)
	}
}

// A CGROUP THAT IS THERE BUT NOT PROVED THIS JAIL'S IS NEITHER KILLED NOR RELEASED (#1392): a
// record that is not a regular file, a claim cut short (which started no VMM), or this boot's id
// unread beside an emptied cgroup rule nothing out.
func TestACgroupNotProvedThisJailsIsNeitherKilledNorReleased(t *testing.T) {
	t.Parallel()

	type unprovedCase struct {
		setup     func(t *testing.T, h *harness, j jail)
		populated bool
	}

	reasons := map[string]unprovedCase{
		"a record that is not a regular file": {setup: func(t *testing.T, _ *harness, j jail) {
			t.Helper()

			if err := os.Remove(filepath.Join(j.dir(), pendingCgroupFile)); err != nil {
				t.Fatal(err)
			}

			if err := os.Mkdir(filepath.Join(j.dir(), hadCgroupFile), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		"a claim cut short": {setup: func(t *testing.T, _ *harness, j jail) {
			t.Helper()

			pending := filepath.Join(j.dir(), pendingCgroupFile)
			if err := os.Rename(pending, pending+".new"); err != nil {
				t.Fatal(err)
			}
		}},
		"this boot's id unread": {setup: func(t *testing.T, h *harness, _ jail) {
			t.Helper()

			h.p.bootIDPath = filepath.Join(t.TempDir(), "missing")
		}},
	}

	cases := map[string]unprovedCase{}

	for reason, tc := range reasons {
		cases[reason+" beside a populated cgroup"] = unprovedCase{setup: tc.setup, populated: true}
		cases[reason+" beside an emptied cgroup"] = unprovedCase{setup: tc.setup}
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.launch(t)

			j := h.p.jailFor(theInstance)
			tc.setup(t, h, j)

			c := &fakeCgroup{populated: tc.populated}
			h.putCgroup(theInstance, c)

			names := func() []string {
				t.Helper()

				entries, err := os.ReadDir(j.dir())
				if err != nil {
					t.Fatal(err)
				}

				listed := make([]string, 0, len(entries))
				for _, e := range entries {
					entry := e.Name()

					// AND WHAT EACH REGULAR RECORD HOLDS.
					if e.Type().IsRegular() && strings.HasPrefix(entry, hadCgroupFile) {
						raw, err := os.ReadFile(filepath.Join(j.dir(), entry))
						if err != nil {
							t.Fatal(err)
						}

						entry += "=" + string(raw)
					}

					listed = append(listed, entry)
				}

				return listed
			}

			before := names()

			// AND AGAIN: a refusal changes none of the evidence, so a retry refuses too.
			for attempt := range 2 {
				if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errCgroupUnproved) {
					t.Fatalf("Destroy %d = %v, want held for a cgroup not proved this jail's", attempt, err)
				}

				if after := names(); !slices.Equal(after, before) {
					t.Fatalf("Destroy %d changed the jail's records from %q to %q", attempt, before, after)
				}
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
		})
	}
}

// BOTH RECORDS BESIDE A CGROUP THAT IS NOT THERE ARE COULD-NOT-TELL (#1392): no rename leaves
// them, so neither is believed.
func TestBothCgroupRecordsBesideNoCgroupHold(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	if err := os.WriteFile(filepath.Join(j.dir(), hadCgroupFile), []byte(anotherBoot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.pidFile(), j.socket()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); !errors.Is(err, errBootContradiction) {
		t.Fatalf("Destroy beside both records = %v, want held", err)
	}
}

// A PROVED RECORD THAT CANNOT BE PUBLISHED STILL KILLS, AND HOLDS THE RELEASE (#1392): the rename of
// the claim's record failing is a publication's failure, not a cgroup unproved.
func TestARenameThatFailsStillKillsAndHolds(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root renames in a directory whatever its mode")
	}

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)
	if err := os.Chmod(j.dir(), 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(j.dir(), 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the jail its mode back: %v", err)
		}
	})

	c := &fakeCgroup{populated: true}
	h.putCgroup(theInstance, c)

	_, err := h.p.Destroy(t.Context(), theInstance)
	if err == nil || errors.Is(err, errCgroupUnproved) {
		t.Fatalf("Destroy with a rename that failed = %v, want held for the publication", err)
	}

	h.mu.Lock()
	kills := c.kills
	h.mu.Unlock()

	h.disk.mu.Lock()
	discarded := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if kills != 1 || discarded != 0 {
		t.Fatalf("the cgroup was killed %d times and the disk discarded %d times, want killed once and no discard",
			kills, discarded)
	}
}

// A JAIL IS NOT CLAIMED BESIDE A CGROUP ALREADY AT ITS PATH (#1392): its stop would read that
// cgroup, another jail's of the same id, as its own VMM's.
func TestALaunchIsRefusedBesideACgroupAlreadyAtItsPath(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]*fakeCgroup{
		"populated":      {populated: true},
		"emptied":        {},
		"cannot be read": {readErr: errors.New("read cgroup.events: input/output error")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.putCgroup(theInstance, c)

			if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "at its path") {
				t.Fatalf("a launch beside a cgroup already at its path = %v, want refused", err)
			}

			if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused launch claimed its jail: %v", err)
			}

			h.mu.Lock()
			kills := c.kills
			h.mu.Unlock()

			if kills != 0 {
				t.Fatalf("a refused launch killed the cgroup %d times", kills)
			}

			for _, path := range []string{h.p.lifecycleFile(theInstance), h.p.lifecycleExecFile(theInstance)} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused launch kept its reservation %s: %v", path, err)
				}
			}
		})
	}
}

// A RELAUNCH OF AN ID WHOSE CGROUP WOULD NOT GO IS NOT REFUSED FOR IT (#1392): the lifecycle's
// reservation removes it first, or refuses the relaunch with its record kept.
func TestARelaunchRemovesItsOwnCgroupBeforeTheClaimsCheck(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	h.putCgroup(theInstance, &fakeCgroup{})

	removeCgroup := h.p.removeCgroupFn

	var refused atomic.Bool

	h.p.removeCgroupFn = func(j jail) error {
		if refused.CompareAndSwap(false, true) {
			return errors.New("firecracker: remove the cgroup: device or resource busy")
		}

		return removeCgroup(j)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy whose cgroup would not go succeeded")
	}

	h.mu.Lock()
	_, stays := h.cgroups[theInstance]
	h.mu.Unlock()

	if !stays {
		t.Fatal("the cgroup went with its refused removal, so this proves nothing")
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err != nil {
		t.Fatalf("a relaunch of the id whose cgroup would not go: %v", err)
	}
}
