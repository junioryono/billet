package egress

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// deletesIn is every script f ran that removes something.
func deletesIn(f *fakeNft) []string {
	var deletes []string

	for _, s := range f.allScripts() {
		if strings.Contains(s, "delete") {
			deletes = append(deletes, s)
		}
	}

	return deletes
}

// TWO NODE PROCESSES ON ONE NETWORK NAMESPACE'S TABLES: THE SECOND IS REFUSED, NAMING THE
// FIRST, AND LEAVES THE FIRST'S GUESTS' RULES AS THEY ARE ACROSS BOTH ITS RECOVERIES
// (#1197).
//
// The tables and the mark space are the namespace's, and each process knows only what the
// kernel held when it started: a second that booked the first's guests would clear their
// rules from any interface it reused and judge them at every recovery. So the second
// owns nothing until the first is gone, and then finds what the first left as an earlier
// process's.
func TestASecondNodeOnTheTablesIsRefusedNamingTheFirst(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	f := newFakeNft()

	first := aHost(t, f, WithExclusionFile(lock))
	first.Prepare(t.Context())

	if err := first.Ready(); err != nil {
		t.Fatalf("the first node is not ready: %v", err)
	}

	if err := first.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	// WHAT THE KERNEL NOW HOLDS OF THE FIRST'S GUEST, as a second process would list it.
	aFoundGuest(f, first.live[guestKey].mark)

	var ended atomic.Bool

	second := aHost(t, f, WithExclusionFile(lock),
		WithLinkProbe(func(string) (bool, error) { return !ended.Load(), nil }))
	calls, scripts := len(f.allCalls()), len(f.allScripts())

	second.Prepare(t.Context())

	err := second.Ready()
	if !errors.Is(err, ErrExclusionHeld) {
		t.Fatalf("the second node's readiness = %v, want the first named as the owner", err)
	}

	if !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) ||
		!strings.Contains(err.Error(), first.stateDir) {
		t.Errorf("the refusal %q does not name the first's pid %d and state directory %s", err, os.Getpid(),
			first.stateDir)
	}

	// BOTH RECOVERIES, AND AN ATTACH ON THE FIRST'S INTERFACE, OPEN AND LISTED.
	second.Reconcile(t.Context(), map[string]bool{})
	second.Reconcile(t.Context(), map[string]bool{})

	reused := Attachment{Key: "billet-fedcba9876543210", Interface: guestTap, Network: "billet0", Kind: BridgePort}
	fresh := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-9", Network: "billet0", Kind: BridgePort}

	// A NAME THE FIRST'S RULES HOLD IS REFUSED (#1297): a guest on it would run under them.
	if err := second.Attach(t.Context(), reused, Observe()); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("an open guest's attach on the first's interface = %v, want the name refused as held", err)
	}

	if err := second.Attach(t.Context(), fresh, nil); err != nil {
		t.Fatalf("an open guest's attach on a node that owns nothing = %v, want it to run unwatched", err)
	}

	if err := second.Attach(t.Context(), fresh, listed(t, "example.com")); !errors.Is(err, ErrExclusionHeld) {
		t.Errorf("a listed guest's attach on a node that owns nothing = %v, want it refused", err)
	}

	// NOTHING BUT A READ OF THE ONE NAME IT WAS GIVEN, from before its first look.
	for _, call := range f.allCalls()[calls:] {
		if call != "-j list map bridge billet_egress guests" && call != "-j list map bridge billet_egress ports" {
			t.Fatalf("a node that does not own the tables asked the kernel more than its name: %q", call)
		}
	}

	if len(f.allScripts()) != scripts {
		t.Fatalf("a node that does not own the tables changed them: %q", f.allScripts()[scripts:])
	}

	if len(second.foundOnStart) != 0 {
		t.Errorf("a node that does not own the tables booked %d of the first's guests", len(second.foundOnStart))
	}

	// ONCE THE FIRST HAS GONE AND ITS GUEST HAS ENDED, THE SECOND OWNS THEM, and takes the
	// rules off an interface no device holds, of which it holds no record.
	first.Close()
	waitReleased(t, lock)
	ended.Store(true)

	second.Reconcile(t.Context(), map[string]bool{})

	if err := second.Ready(); err != nil {
		t.Fatalf("the second node is not ready once the first has gone: %v", err)
	}

	if _, booked := second.foundOnStart[guestKey]; booked {
		t.Error("the second node kept rules on an interface no device holds")
	}

	if deletes := deletesIn(f); len(deletes) == 0 || !strings.Contains(strings.Join(deletes, "\n"), guestKey) {
		t.Errorf("the ended guest's rules were not taken off: %q", deletes)
	}
}

// TABLES ANOTHER NODE OWNED LAST ARE TAKEN ONLY ONCE ITS GUESTS HAVE ENDED (#1197,
// ADR-049): a node of another deployment's whose process is restarting still has guests
// running under its rules, and one that took the tables meanwhile would leave its next
// process owning nothing while they run. The free exclusion is let go with its record as
// it stood, the restarting node's own next process takes it back whatever runs, and the
// other takes it once no device holds the guest's interface.
func TestTablesAnotherNodeLeftAreTakenOnlyOnceItsGuestsHaveEnded(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	f := newFakeNft()

	first := aHost(t, f, WithExclusionFile(lock))
	first.Prepare(t.Context())

	if err := first.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	aFoundGuest(f, first.live[guestKey].mark)
	first.Close()
	waitReleased(t, lock)

	var running atomic.Bool

	running.Store(true)

	probe := WithLinkProbe(func(iface string) (bool, error) { return iface == guestTap && running.Load(), nil })

	other := aHost(t, f, WithExclusionFile(lock), probe)
	before := len(f.allScripts())

	other.Prepare(t.Context())

	err := other.Ready()
	if !errors.Is(err, ErrTablesInUse) || !strings.Contains(err.Error(), guestKey) ||
		!strings.Contains(err.Error(), guestTap) {
		t.Fatalf("another node's readiness while the first's guest runs = %v, want the tables in use, naming "+
			"%s on %s", err, guestKey, guestTap)
	}

	if ran := f.allScripts()[before:]; len(ran) != 0 {
		t.Fatalf("a node refused the tables changed them: %q", ran)
	}

	if len(other.foundOnStart) != 0 {
		t.Errorf("a node refused the tables booked %d guests", len(other.foundOnStart))
	}

	// LET GO: another open of the lock takes it, once nothing still holds a copy of the
	// refused node's descriptor (waitReleased); one that kept it fails the wait.
	waitReleased(t, lock)

	if holder, err := holderOf(lock); err != nil || holder.StateDir != first.stateDir {
		t.Fatalf("the record after a refused takeover = %+v, %v, want the first's %s as it stood", holder, err,
			first.stateDir)
	}

	// THE FIRST'S OWN NEXT PROCESS TAKES THEM BACK BY THE RECORD, its guest still running,
	// even one whose file it no longer has.
	if err := os.Remove(filepath.Join(first.stateDir, guestKey+recordSuffix)); err != nil {
		t.Fatal(err)
	}

	successor := NewHost(first.stateDir, slog.Default(), WithRunner(f.run), WithExclusionFile(lock), probe)
	successor.Prepare(t.Context())

	if err := successor.Ready(); err != nil {
		t.Fatalf("the first node's own next process is not ready: %v", err)
	}

	successor.Close()
	waitReleased(t, lock)

	// AND THE OTHER ONCE THE GUEST HAS ENDED.
	other.Reconcile(t.Context(), map[string]bool{})

	if err := other.Ready(); !errors.Is(err, ErrTablesInUse) {
		t.Fatalf("another node's readiness while the guest still runs = %v, want the tables in use", err)
	}

	running.Store(false)
	other.Reconcile(t.Context(), map[string]bool{})

	if err := other.Ready(); err != nil {
		t.Fatalf("another node is not ready once the guest has ended: %v", err)
	}

	if holder, err := holderOf(lock); err != nil || holder.StateDir != other.stateDir {
		t.Errorf("the record once taken over = %+v, %v, want %s", holder, err, other.stateDir)
	}
}

// A FLUSH DOES NOT HAND ANOTHER NODE THE TABLES (#1197): a flush takes every guest's rules
// with it, so the maps no longer show the last owner's running guest; its records still
// do, and its node is the one that can put the rules back, so another waits while their
// devices are there.
func TestAFlushedTableIsNotTakenWhileTheLastOwnersGuestRuns(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	f := newFakeNft()

	first := aHost(t, f, WithExclusionFile(lock))
	first.Prepare(t.Context())

	if err := first.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	first.Close()
	waitReleased(t, lock)

	// THE FLUSH: nothing of the guest is left in the tables.
	f.mu.Lock()
	f.guests = `{"nftables":[{"map":{"elem":[]}}]}`
	f.jobs = f.guests
	f.mu.Unlock()

	var running atomic.Bool

	running.Store(true)

	other := aHost(t, f, WithExclusionFile(lock),
		WithLinkProbe(func(iface string) (bool, error) { return iface == guestTap && running.Load(), nil }))
	other.Prepare(t.Context())

	err := other.Ready()
	if !errors.Is(err, ErrTablesInUse) || !strings.Contains(err.Error(), first.stateDir) {
		t.Fatalf("another node's readiness after a flush, the last owner's guest running = %v, want the tables in "+
			"use, naming %s", err, first.stateDir)
	}

	running.Store(false)
	other.Reconcile(t.Context(), map[string]bool{})

	if err := other.Ready(); err != nil {
		t.Fatalf("another node is not ready once the last owner's guest has ended: %v", err)
	}
}

// A NODE'S FIRST START WITH THE EXCLUSION OWNS ITS OWN TABLES (#1197): an upgrade from a
// release that took none finds no record, so it asks whether the tables carry a guest of
// another node's; its own running guests each have their file for as long as their rules
// are there, and are not.
func TestANodesFirstStartWithTheExclusionOwnsItsOwnRunningGuests(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	earlier := aHost(t, f)
	earlier.Prepare(t.Context())

	if err := earlier.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	aFoundGuest(f, earlier.live[guestKey].mark)
	earlier.Close()

	upgraded := NewHost(earlier.stateDir, slog.Default(), WithRunner(f.run),
		WithExclusionFile(filepath.Join(t.TempDir(), "egress.lock")),
		WithLinkProbe(func(string) (bool, error) { return true, nil }))
	t.Cleanup(upgraded.Close)
	upgraded.Prepare(t.Context())

	if err := upgraded.Ready(); err != nil {
		t.Fatalf("a node's first start with the exclusion, its own guest running, is not ready: %v", err)
	}

	if _, booked := upgraded.foundOnStart[guestKey]; !booked {
		t.Error("the upgraded node did not find its own running guest")
	}
}

// holderOf reads the record of the exclusion at path.
func holderOf(path string) (Holder, error) {
	return readHolderFile(HolderPath(path))
}

// A CLOSED HOST CHANGES NOTHING (#1197): its exclusion may by then be another process's, so
// an attach, a detach, a recovery and a handover after it leave the tables alone, and a
// listed guest is refused.
func TestAClosedHostChangesNothing(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	h.Close()

	before := len(f.allScripts())

	h.Detach(t.Context(), guestKey)
	h.Reconcile(t.Context(), map[string]bool{})
	h.HandOver(t.Context())

	next := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-8", Network: "billet0", Kind: BridgePort}

	if err := h.Attach(t.Context(), next, listed(t, "example.com")); err == nil {
		t.Error("a closed host attached a listed guest")
	}

	if err := h.Attach(t.Context(), next, nil); err != nil {
		t.Errorf("an open guest's attach on a closed host = %v", err)
	}

	if ran := f.allScripts()[before:]; len(ran) != 0 {
		t.Errorf("a closed host changed the tables: %q", ran)
	}

	// AND THE EXCLUSION IS FREE FOR THE NEXT PROCESS, the closed host's guest ended: once nothing
	// still holds a copy of the closed host's descriptor (waitReleased), which a child another
	// test forked meanwhile holds until its exec; a host that kept it fails the wait.
	waitReleased(t, h.owner.path)

	next2 := aHost(t, f, WithExclusionFile(h.owner.path), WithLinkProbe(func(string) (bool, error) { return false, nil }))
	next2.Prepare(t.Context())

	if err := next2.Ready(); err != nil {
		t.Errorf("the next process could not own the tables once the first closed: %v", err)
	}
}

// AN EXCLUSION THAT CANNOT BE PLACED IS NOT READY, AND SAYS WHY: could-not-tell is never
// taken for owning the tables.
func TestAnExclusionThatCannotBePlacedIsNotReady(t *testing.T) {
	t.Parallel()

	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	f := newFakeNft()
	h := aHost(t, f, WithExclusionFile(filepath.Join(blocked, "egress.lock")))
	h.Prepare(t.Context())

	err := h.Ready()
	if err == nil || errors.Is(err, ErrExclusionHeld) || !strings.Contains(err.Error(), "egress.lock") {
		t.Fatalf("readiness with an exclusion that cannot be placed = %v, want why", err)
	}

	if len(f.allScripts()) != 0 {
		t.Errorf("a host that could not own the tables changed them: %q", f.allScripts())
	}
}

// RULES AN EARLIER PROCESS LEFT ON A NAME THIS NODE REUSES COME OFF ONLY ON PROOF (#1197):
// this node's own, which its file says, or rules on a name no device holds. Otherwise they
// may be another deployment's running guest's, and the attach is refused, said and counted;
// a device that cannot be told refuses too.
func TestRulesAnEarlierProcessLeftComeOffANameOnlyOnProof(t *testing.T) {
	t.Parallel()

	reused := Attachment{Key: "billet-fedcba9876543210", Interface: guestTap, Network: "billet0", Kind: BridgePort}

	for _, c := range []struct {
		name    string
		ours    bool
		present func(string) (bool, error)
		removed bool
	}{
		{"another's, on a device that is there", false, func(string) (bool, error) { return true, nil }, false},
		{"another's, on a device that cannot be told", false,
			func(string) (bool, error) { return false, errors.New("sysfs: permission denied") }, false},
		{"another's, on no device", false, func(string) (bool, error) { return false, nil }, true},
		{"this node's own, on a device that is there", true, func(string) (bool, error) { return true, nil }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, 0xb1e70009)

			var refused atomic.Int32

			// THE DEVICE IS THERE WHILE THE HOST PREPARES, so what is taken off is the attach's.
			var attaching atomic.Bool

			h := aHost(t, f, WithLinkProbe(func(iface string) (bool, error) {
				if !attaching.Load() {
					return true, nil
				}

				return c.present(iface)
			}))
			h.OnForeignRulesRefused(func() { refused.Add(1) })

			if c.ours {
				keepFile(t, h, aGuest(), listed(t, "example.com"))
			}

			h.Prepare(t.Context())

			if err := h.Ready(); err != nil {
				t.Fatalf("not ready: %v", err)
			}

			before := len(deletesIn(f))

			attaching.Store(true)

			err := h.Attach(t.Context(), reused, listed(t, "example.com"))
			deleted := strings.Contains(strings.Join(deletesIn(f)[before:], "\n"),
				"delete chain bridge billet_egress job_"+guestKey)

			switch {
			case c.removed && (err != nil || !deleted):
				t.Fatalf("Attach = %v, rules removed %t: want them taken off and the guest attached", err, deleted)
			case !c.removed && !errors.Is(err, ErrForeignRules):
				t.Fatalf("Attach = %v, want it refused for rules this node holds no record of", err)
			case !c.removed && deleted:
				t.Fatalf("rules this node cannot vouch for were removed: %q", deletesIn(f)[before:])
			}

			if want := int32(map[bool]int{true: 0, false: 1}[c.removed]); refused.Load() != want {
				t.Errorf("%d refusals were counted, want %d", refused.Load(), want)
			}

			if !c.removed {
				if holder := h.byIface[guestTap]; holder != guestKey {
					t.Errorf("the name is booked to %q after the refusal, want the rules' own guest", holder)
				}
			}
		})
	}
}

// RULES OF ANOTHER'S THAT COULD NOT COME OFF STAY FOUND, NEVER A REMOVAL (#1197): the next
// attempt proves their device gone again, so a name a device holds by then keeps them.
func TestForeignRulesThatCouldNotComeOffAreProvedGoneAgain(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	var attaching, present atomic.Bool

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return !attaching.Load() || present.Load(), nil }))
	h.Prepare(t.Context())

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "delete") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
	f.mu.Unlock()

	attaching.Store(true)

	reused := Attachment{Key: "billet-fedcba9876543210", Interface: guestTap, Network: "billet0", Kind: BridgePort}
	if err := h.Attach(t.Context(), reused, listed(t, "example.com")); err == nil {
		t.Fatal("an attach whose stale rules could not come off succeeded")
	}

	h.mu.Lock()
	found, booked := h.foundOnStart[guestKey]
	h.mu.Unlock()

	if !booked || found.removalOnly {
		t.Fatalf("the rules that could not come off are booked %t: want found, judged again, never a removal",
			booked)
	}

	// THE DEVICE IS THERE BY THE NEXT ATTEMPT: refused, and nothing taken off.
	present.Store(true)

	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	before := len(deletesIn(f))

	if err := h.Attach(t.Context(), reused, listed(t, "example.com")); !errors.Is(err, ErrForeignRules) {
		t.Fatalf("the next attach = %v, want it refused, the device there now", err)
	}

	if ran := deletesIn(f)[before:]; len(ran) != 0 {
		t.Errorf("rules on a device that is there now were taken off on an earlier proof: %q", ran)
	}
}

// AN OWNER'S SWEEP TAKES OFF FOUND RULES ONCE THEIR DEVICE HAS GONE (#1197): a device there
// at its prepare keeps them, and one gone since is proved gone again at the next sweep.
func TestAnOwnersSweepTakesOffForeignRulesOnceTheirDeviceHasGone(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	var gone atomic.Bool

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return !gone.Load(), nil }))
	h.Prepare(t.Context())

	if err := h.Ready(); err != nil {
		t.Fatalf("not ready: %v", err)
	}

	if deletes := deletesIn(f); len(deletes) != 0 {
		t.Fatalf("rules on a device that is there were taken off at the prepare: %q", deletes)
	}

	gone.Store(true)
	h.Reconcile(t.Context(), map[string]bool{})

	if !strings.Contains(strings.Join(deletesIn(f), "\n"), "delete chain bridge billet_egress job_"+guestKey) {
		t.Errorf("an owner's sweep left rules on an interface no device holds: %q", deletesIn(f))
	}

	if _, booked := h.foundOnStart[guestKey]; booked {
		t.Error("the rules taken off are still booked")
	}
}

// THE HOLDER'S RECORD IS READ AS THE HOLDER WROTE IT, and nothing else reads as one.
func TestTheExclusionsHolderIsReadAsItWasWritten(t *testing.T) {
	t.Parallel()

	got, err := parseHolder([]byte(`pid=4242 state_dir="/var/lib/billet/node/egress"` + "\n"))
	if err != nil || got != (Holder{PID: 4242, StateDir: "/var/lib/billet/node/egress"}) {
		t.Fatalf("parseHolder = %+v, %v", got, err)
	}

	for _, bad := range []string{
		"", "pid=4242 state_dir=\"/x\"", "pid=0 state_dir=\"/x\"\n", "pid=x state_dir=\"/x\"\n",
		"state_dir=\"/x\" pid=1\n", "pid=1 state_dir=/x\n", "pid=1 state_dir=\"/x\"\npid=2 state_dir=\"/y\"\n",
		"pid=1 state_dir=\"\"\n",
		"pid=1 state_dir=\"state/egress\"\n",
		"pid=1 state_dir=\"" + strings.Repeat("a", maxHolderRecord) + "\"\n",
	} {
		if h, err := parseHolder([]byte(bad)); err == nil {
			t.Errorf("parseHolder(%q) = %+v, want it refused", bad, h)
		}
	}
}

// AN OPEN GUEST'S CLAIM GOES WITH ITS DETACH (#1197): a file kept while it ran with nothing
// of it booked is this node's own, and its detach removes it, owner or not.
func TestADetachRemovesAnOpenGuestsKeptClaim(t *testing.T) {
	t.Parallel()

	for name, prepared := range map[string]bool{"an owner": true, "a node that never prepared": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := aHost(t, newFakeNft())
			keepFile(t, h, aGuest(), Observe())

			if prepared {
				h.Prepare(t.Context())
			}

			h.Detach(t.Context(), guestKey)

			if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a detached open guest's claim was kept: %v", err)
			}
		})
	}
}

// A RUNNING OPEN GUEST WHOSE RULES COULD NOT COME OFF KEEPS ITS CLAIM (#1197): it is found
// again rather than booked as a removal, so no later sweep takes its file while it runs,
// and its file goes once it has ended.
func TestARecoveredOpenGuestKeepsItsClaimThroughAFailedRemoval(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), Observe())
	h.Prepare(t.Context())

	var refusing atomic.Bool

	var refused atomic.Int32

	refusing.Store(true)

	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if refusing.Load() && strings.Contains(script, "delete chain bridge billet_egress job_"+guestKey) {
			refused.Add(1)

			return errors.New("Error: Could not process rule: Device or resource busy")
		}

		return nil
	}
	f.mu.Unlock()

	running := map[string]bool{guestKey: true}

	for attempt := range 2 {
		h.Reconcile(t.Context(), running)

		if _, err := h.readFile(guestKey); err != nil {
			t.Fatalf("a running open guest lost its claim through a failed removal: %v", err)
		}

		// THE FIRST ATTEMPTED AND REFUSED, AND RETRIED BY THE SECOND, which takes the rules off.
		took := strings.Contains(strings.Join(deletesIn(f), "\n"), "delete chain bridge billet_egress job_"+guestKey)
		if took != (attempt == 1) || refused.Load() < 1 {
			t.Fatalf("after sweep %d the rules were taken off: %t, the removal refused %d times", attempt+1, took,
				refused.Load())
		}

		refusing.Store(false)
	}

	h.Reconcile(t.Context(), map[string]bool{})

	if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the claim of an open guest that has ended was kept: %v", err)
	}
}

// A ROUTED GUEST THAT CANNOT BE WATCHED IS REFUSED (#1197): its DNS is its resolver and its
// file its claim on its veth, so it never runs with neither; a bridge guest runs unwatched.
func TestARoutedGuestThatCannotBeWatchedIsRefused(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "add chain inet billet_egress_routed job_") {
			return errors.New("Error: Could not process rule: Device or resource busy")
		}

		return nil
	}

	routed := Attachment{Key: guestKey, Interface: "bw-3", Network: "billet-ws", Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/8")}

	if err := h.Attach(t.Context(), routed, Observe()); err == nil {
		t.Fatal("a routed guest that could not be watched was attached")
	}

	if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused routed guest left a file: %v", err)
	}

	if len(h.live) != 0 {
		t.Errorf("a refused routed guest is on the books: %v", h.live)
	}
}

// A RECORD NAMING NO DIRECTORY IS NO OWNER, AND IS COULD-NOT-TELL (#1197): a taker is
// refused, asks no takeover question, and lets the lock go.
func TestARecordNamingNoDirectoryRefusesATaker(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	if err := os.WriteFile(HolderPath(lock), []byte("pid=1 state_dir=\"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var asked atomic.Bool

	e := exclusion{path: lock}
	if err := e.take("/var/lib/billet/node/egress", func(Holder) error {
		asked.Store(true)

		return nil
	}); err == nil {
		e.release()
		t.Fatal("a record naming no directory let a taker own the tables")
	}

	if asked.Load() {
		t.Error("a record naming no directory was asked about as no owner")
	}

	if e.holds() {
		t.Error("a refused taker kept the lock")
	}
}

// A LOCK THAT IS NOT THERE STILL HAS ITS RECORD READ (#1197): a taker reads who held it last,
// so a look says so too; and a record that cannot be read is could-not-tell.
func TestALookWithNoLockReadsTheRecordBesideIt(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")

	if err := os.WriteFile(HolderPath(lock), []byte("pid=9 state_dir=\"/x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	state, err := lookAt(lock, aLook)
	if err != nil || state.Held || state.Last.StateDir != "/x" {
		t.Fatalf("a look with no lock = %+v, %v, want free, last held by /x", state, err)
	}

	unreadable := filepath.Join(t.TempDir(), "egress.lock")
	if err := os.Mkdir(HolderPath(unreadable), 0o700); err != nil {
		t.Fatal(err)
	}

	if state, err := lookAt(unreadable, aLook); err == nil {
		t.Fatalf("a look over a record that cannot be read = %+v, want could-not-tell", state)
	}
}

// A ROUTED GUEST IS REFUSED ON A HOST NOT READY AND ON A CLOSED ONE TOO (#1197): neither can
// watch it, so it would run with no resolver and no claim; nothing is written for it.
func TestARoutedGuestIsRefusedOnAHostThatCannotWatchIt(t *testing.T) {
	t.Parallel()

	routed := Attachment{Key: guestKey, Interface: "bw-3", Network: "billet-ws", Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/8")}

	for name, host := range map[string]func(t *testing.T, f *fakeNft) *Host{
		"not ready, another owning the tables": func(t *testing.T, f *fakeNft) *Host {
			t.Helper()

			lock := filepath.Join(t.TempDir(), "egress.lock")
			owner := aHost(t, f, WithExclusionFile(lock))
			owner.Prepare(t.Context())

			h := aHost(t, f, WithExclusionFile(lock))
			h.Prepare(t.Context())

			return h
		},
		"closed": func(t *testing.T, f *fakeNft) *Host {
			t.Helper()

			h := aHost(t, f)
			h.Prepare(t.Context())
			h.Close()

			return h
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := host(t, f)
			before := len(f.allScripts())

			if err := h.Attach(t.Context(), routed, Observe()); err == nil {
				t.Fatal("a routed guest was attached on a host that cannot watch it")
			}

			if _, err := h.readFile(guestKey); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused routed guest left a file: %v", err)
			}

			if ran := f.allScripts()[before:]; len(ran) != 0 {
				t.Errorf("a refused routed guest changed the tables: %q", ran)
			}
		})
	}
}

// THE RECORD NAMES THE STATE DIRECTORY ABSOLUTELY (#1197), whatever directory the taker
// started in, so its next start takes its own record back; and the same directory by
// another path is still its own.
func TestTheRecordNamesTheStateDirectoryAbsolutely(t *testing.T) { //nolint:paralleltest // it changes the working directory
	dir := t.TempDir()
	t.Chdir(dir)

	lock := filepath.Join(dir, "egress.lock")

	e := exclusion{path: lock}
	if err := e.take("rel/egress", func(Holder) error { return nil }); err != nil {
		t.Fatal(err)
	}

	e.release()

	holder, err := readHolderFile(HolderPath(lock))
	if err != nil || holder.StateDir != filepath.Join(dir, "rel", "egress") {
		t.Fatalf("the record = %+v, %v, want %s", holder, err, filepath.Join(dir, "rel", "egress"))
	}

	var asked atomic.Bool

	again := exclusion{path: lock}
	if err := again.take("rel/egress", func(Holder) error {
		asked.Store(true)

		return nil
	}); err != nil {
		t.Fatalf("the same node's next start could not take its own record back: %v", err)
	}

	again.release()

	if asked.Load() {
		t.Error("the same node's own record was asked about as another's")
	}

	// THE SAME DIRECTORY THROUGH A LINK IS ITS OWN.
	if err := os.MkdirAll(filepath.Join(dir, "rel", "egress"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(dir, "rel", "egress"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}

	asked.Store(false)

	linked := exclusion{path: lock}
	if err := linked.take(filepath.Join(dir, "linked"), func(Holder) error {
		asked.Store(true)

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	linked.release()

	if asked.Load() {
		t.Error("the same directory through a link was asked about as another node's")
	}
}

// A ROUTED GUEST WITH NO POLICY IS REFUSED (#1197): it would run with no resolver and no
// claim on its veth, so nothing is written for it.
func TestARoutedGuestWithNoPolicyIsRefused(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)
	before := len(f.allCalls())

	routed := Attachment{Key: guestKey, Interface: "bw-3", Network: "billet-ws", Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/8")}

	if err := h.Attach(t.Context(), routed, nil); err == nil {
		t.Fatal("a routed guest with no policy was attached")
	}

	if ran := f.allCalls()[before:]; len(ran) != 0 {
		t.Errorf("a refused routed guest asked the kernel: %q", ran)
	}
}

// A STATE DIRECTORY IS ONE DIRECTORY BY ANY OF ITS NAMES, made yet or not (#1197): a node
// makes its egress directory at its first attach, so before then one parent by two names is
// still one node's; another parent is not.
func TestAStateDirectoryIsOneByAnyOfItsNames(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	node := filepath.Join(dir, "node")

	if err := os.Mkdir(node, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, "other"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(node, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		a, b string
		same bool
	}{
		"one name":                           {filepath.Join(node, "egress"), filepath.Join(node, "egress"), true},
		"an alias, not made yet":             {filepath.Join(node, "egress"), filepath.Join(dir, "alias", "egress"), true},
		"another node's, not made yet":       {filepath.Join(node, "egress"), filepath.Join(dir, "other", "egress"), false},
		"another name under the same parent": {filepath.Join(node, "egress"), filepath.Join(node, "egress2"), false},
	} {
		if got := (Holder{StateDir: c.a}).Names(c.b); got != c.same {
			t.Errorf("%s: the record of %s names %s = %t, want %t", name, c.a, c.b, got, c.same)
		}
	}

	if err := os.Mkdir(filepath.Join(node, "egress"), 0o700); err != nil {
		t.Fatal(err)
	}

	if !(Holder{StateDir: filepath.Join(node, "egress")}).Names(filepath.Join(dir, "alias", "egress")) {
		t.Error("an alias of a directory made is not the same directory")
	}
}

// aLook is a look from a process in the initial pid namespace, wherever the test runs.
var aLook = look{inInitialPIDNamespace: func() (bool, error) { return true, nil }}

// waitReleased waits until the lock at path can be taken, failing t if it cannot within a bound
// that only guards against a hang. A lock let go by closing its owner's descriptor can still be
// held a moment after: a child another test's goroutine forked just before copies every
// descriptor, close-on-exec, and holds the open file, and with it the flock, until its exec
// (measured 2026-12-04 on kernel 7.0, Go 1.26.10: with four goroutines forking, 1644 of 20000
// immediate takes refused; with none, 0). A taker in the same process right after a Close is
// a test's alone: a node's successor is another process, started after the last has exited.
func waitReleased(t *testing.T, path string) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if lockIsFree(t, path) {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s is still held 10s after its owner let it go", path)
		}
	}
}

// lockIsFree says whether the lock at path can be taken now, taking it and letting it go again
// under the fork lock, so no child forked meanwhile copies this probe's own descriptor.
func lockIsFree(t *testing.T, path string) bool {
	t.Helper()

	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s to see whether it is free: %v", path, err)
	}

	defer f.Close()

	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); {
	case err == nil:
		return true
	case errors.Is(err, syscall.EWOULDBLOCK):
		return false
	default:
		t.Fatalf("see whether %s is free: %v", path, err)
	}

	return false
}
