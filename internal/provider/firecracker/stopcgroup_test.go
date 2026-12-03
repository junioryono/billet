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
	mounts := filepath.Join(t.TempDir(), "mounts")

	if err := os.WriteFile(mounts, []byte("cgroup2 "+hierarchy+" cgroup2 rw,nosuid 0 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.p.procMountsPath = mounts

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
