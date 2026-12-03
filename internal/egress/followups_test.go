package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// guestsMap is a listing of a verdict map with one element per pair of name and target.
func guestsMap(pairs ...string) string {
	var elems []string

	for i := 0; i+1 < len(pairs); i += 2 {
		elems = append(elems, fmt.Sprintf(`[%q,{"jump":{"target":%q}}]`, pairs[i], pairs[i+1]))
	}

	return `{"nftables":[{"map":{"elem":[` + strings.Join(elems, ",") + `]}}]}`
}

// A REMOVAL TAKES ONLY WHAT DISPATCHES TO ITS GUEST (#1296): the kernel deletes a map's
// element by its key alone, so an interface whose element another guest's chain now holds
// keeps it, and its port stays refused at the IP layer, while every element that jumps to
// the removed guest's chains goes, whatever key it is under.
func TestARemovalTakesOnlyWhatDispatchesToItsGuest(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	// THE NAME IS ANOTHER GUEST'S NOW, and a mark this one's rules left under another number
	// still jumps to its chain.
	const other = "billet-fedcba9876543210"

	f.mu.Lock()
	f.guests = guestsMap(guestTap, "job_"+other)
	f.ports = guestsMap(guestTap, "fwd_"+other)
	f.bridgePorts = `{"nftables":[{"set":{"elem":["` + guestTap + `"]}}]}`
	f.jobs = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"dns_%s"}}]]}}]}`, 0xb1e70042, guestKey)
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	script := scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)

	for _, gone := range []string{
		`delete element bridge billet_egress guests { "` + guestTap + `" }`,
		`delete element bridge billet_egress ports { "` + guestTap + `" }`,
		`delete element inet billet_egress_routed bridge_ports { "` + guestTap + `" }`,
	} {
		if strings.Contains(script, gone) {
			t.Errorf("the removal took another guest's dispatch, %q:\n%s", gone, script)
		}
	}

	if !strings.Contains(script, "delete element ip billet_egress_nat jobs { 0xb1e70042 }") {
		t.Errorf("the removal left an element that jumps to its guest's chain:\n%s", script)
	}
}

// A LISTING THAT CANNOT BE READ REMOVES NOTHING (#1296): what would be deleted could not be
// told, so the rules stay for a later removal, never deleted by name on a guess.
func TestARemovalThatCannotReadTheMapsRemovesNothing(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.refuse = func(script string, args []string) error {
		if script == "" && strings.Contains(strings.Join(args, " "), "list map bridge billet_egress guests") {
			return errors.New("Error: Operation not permitted")
		}

		return nil
	}
	f.mu.Unlock()

	before := len(deletesIn(f))

	h.Detach(t.Context(), guestKey)

	if got := deletesIn(f)[before:]; len(got) != 0 {
		t.Fatalf("a removal that could not read the maps removed %q", got)
	}

	if found := h.foundOnStart[guestKey]; found == nil || !found.removalOnly {
		t.Fatal("rules that could not be removed were not kept for a later removal")
	}
}

// A PORTS ELEMENT A FLUSH LEFT IS FOUND, AND CLEARED ONCE ITS DEVICE HAS GONE (#1296): a
// partial flush that took a guest's guests element and left its ports one still dispatches
// its interface's forwarded frames, so a new owner finds it and takes it off on the
// kernel's word that no device holds the name.
func TestAPortsElementAFlushLeftIsFoundAndClearedOnceItsDeviceHasGone(t *testing.T) {
	t.Parallel()

	const leftover = "billet-fedcba9876543210"

	f := newFakeNft()
	f.ports = guestsMap("bt-4", "fwd_"+leftover)

	var gone atomic.Bool

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return !gone.Load(), nil }))
	h.Prepare(t.Context())

	if found := h.foundOnStart[leftover]; found == nil || found.Interface != "bt-4" || found.Kind != BridgePort {
		t.Fatalf("the ports element a flush left was not found: %+v", h.foundOnStart)
	}

	h.Reconcile(t.Context(), map[string]bool{})

	if deletes := deletesIn(f); len(deletes) != 0 {
		t.Fatalf("rules on a name a device holds were taken off: %q", deletes)
	}

	gone.Store(true)
	h.Reconcile(t.Context(), map[string]bool{})

	scriptWith(t, f, `delete element bridge billet_egress ports { "bt-4" }`)

	if _, booked := h.foundOnStart[leftover]; booked {
		t.Error("the cleared leftover is still booked")
	}
}

// RULES FOUND UNDER THE ATTACHING GUEST'S OWN KEY ARE JUDGED TOO (#1296): a key is no proof
// the rules are this node's, so ones it holds no file of, on a device that is there, refuse
// the attach.
func TestFoundRulesUnderTheAttachingKeyAreJudged(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := preparedHost(t, f)

	before := len(deletesIn(f))

	moved := Attachment{Key: guestKey, Interface: "bt-9", Network: "billet0", Kind: BridgePort}

	if err := h.Attach(t.Context(), moved, listed(t, "example.com")); !errors.Is(err, ErrForeignRules) {
		t.Fatalf("Attach = %v, want it refused for rules under its own key this node cannot vouch for", err)
	}

	if got := deletesIn(f)[before:]; len(got) != 0 {
		t.Fatalf("rules under the attaching key were removed without proof: %q", got)
	}
}

// A DETACH LEAVES FOUND RULES IT CANNOT VOUCH FOR (#1296): rules an earlier process left
// under a key, of which this node holds no file, on a device that is there, stay found for
// a sweep; with this node's file they come off.
func TestADetachLeavesFoundRulesItCannotVouchFor(t *testing.T) {
	t.Parallel()

	for _, ours := range []bool{false, true} {
		t.Run(fmt.Sprintf("ours=%t", ours), func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, 0xb1e70009)

			h := aHost(t, f)
			if ours {
				keepFile(t, h, aGuest(), Observe())
			}

			h.Prepare(t.Context())

			before := len(deletesIn(f))

			h.Detach(t.Context(), guestKey)

			removed := len(deletesIn(f)) > before
			_, booked := h.foundOnStart[guestKey]

			if removed != ours || booked == ours {
				t.Fatalf("a detach of found rules (this node's file: %t) removed them %t, kept them booked %t", ours,
					removed, booked)
			}
		})
	}
}

// A HANDED-OVER ROUTED GUEST GETS ITS RESOLVER BACK (#1307): a browser session's namespace
// sends DNS to its veth, where nothing but billet's resolver answers, so a recovery puts its
// rules and its resolver back from its file, whether a handover took its rules off or they
// were left; a bridge guest's are handed back to dnsmasq, as before.
func TestAHandedOverRoutedGuestGetsItsResolverBack(t *testing.T) {
	t.Parallel()

	routed := Attachment{Key: guestKey, Interface: "bw-3", Network: "bw-3", Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/8"), Upstream: netip.MustParseAddrPort("127.0.0.1:53")}

	for _, rulesLeft := range []bool{false, true} {
		t.Run(fmt.Sprintf("rules left=%t", rulesLeft), func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			first := preparedHost(t, f)

			if err := first.Attach(t.Context(), routed, Observe()); err != nil {
				t.Fatal(err)
			}

			first.HandOver(t.Context())
			first.Close()

			if rulesLeft {
				f.mu.Lock()
				f.routedGuests = guestsMap("bw-3", "job_"+guestKey)
				f.mu.Unlock()
			}

			before := len(f.allScripts())

			lock := filepath.Join(t.TempDir(), "egress.lock")
			if err := os.WriteFile(HolderPath(lock), []byte("pid=1 state_dir="+strconv.Quote(first.stateDir)+"\n"),
				0o600); err != nil {
				t.Fatal(err)
			}

			next := NewHost(first.stateDir, first.log, WithRunner(f.run), WithExclusionFile(lock),
				WithLinkProbe(func(string) (bool, error) { return true, nil }),
				WithConnectionForget(func(uint32) error { return nil }),
				WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
			t.Cleanup(next.Close)
			next.Prepare(t.Context())
			next.Reconcile(t.Context(), map[string]bool{guestKey: true})

			a := next.live[guestKey]
			if a == nil || a.fwd == nil || a.listed {
				t.Fatalf("the routed guest has no resolver of its own after the recovery: %+v", a)
			}

			restored := false

			for _, s := range f.allScripts()[before:] {
				if strings.Contains(s, `add element inet billet_egress_routed guests { "bw-3" : jump job_`+guestKey) {
					restored = true
				}
			}

			if !restored {
				t.Fatalf("the routed guest's rules were not put back: %q", f.allScripts()[before:])
			}

			// RULES LEFT ARE ADOPTED, NEVER TAKEN OFF FIRST: a removal would leave it, for a
			// moment, with no resolver at all.
			if rulesLeft {
				for _, s := range f.allScripts()[before:] {
					if strings.Contains(s, "delete chain inet billet_egress_routed job_"+guestKey) {
						t.Fatalf("the routed guest's rules were taken off before they were put back:\n%s", s)
					}
				}
			}
		})
	}
}

// THE RECORD NAMES ITS DIRECTORY BY ITS IDENTITY TOO (#1297): two nodes that see different
// directories at one path are told apart, a record from before it is still read by its
// path, and the last owner's directory this node sees another in place of is
// could-not-tell.
func TestTheRecordNamesItsDirectoryByItsIdentity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	id, err := dirIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := holderRecord(42, dir, id)

	holder, err := parseHolder([]byte(record))
	if err != nil || holder.PID != 42 || holder.StateDir != dir || !holder.Names(dir) {
		t.Fatalf("the record %q reads as %+v, %v, naming %s %t", record, holder, err, dir, holder.Names(dir))
	}

	// ANOTHER DIRECTORY AT THE SAME PATH, as another mount namespace sees it.
	moved := holder
	moved.id.ino++

	if moved.Names(dir) {
		t.Error("a record naming another directory at the same path was read as this one's")
	}

	if err := moved.Seen(); err == nil {
		t.Error("the last owner's directory, another seen in its place, was not could-not-tell")
	}

	// A RECORD FROM BEFORE THE IDENTITY, by its path.
	old, err := parseHolder([]byte("pid=7 state_dir=" + strconv.Quote(dir) + "\n"))
	if err != nil || !old.Names(dir) || old.Seen() != nil {
		t.Fatalf("a record without an identity = %+v, %v", old, err)
	}

	for _, bad := range []string{
		"pid=7 state_dir=" + strconv.Quote(dir) + " dev=1\n",
		"pid=7 state_dir=" + strconv.Quote(dir) + " dev=1 ino=2 more\n",
		"pid=7 state_dir=" + strconv.Quote(dir) + "dev=1 ino=2\n",
	} {
		if h, err := parseHolder([]byte(bad)); err == nil {
			t.Errorf("the record %q was read as %+v", bad, h)
		}
	}
}

// A STATE DIRECTORY TOO LONG FOR THE RECORD IS REFUSED BY ONE RULE (#1297): the one a node's
// start applies and `billet check` asks, at the widest a record of it can be.
func TestAStateDirectoryTooLongForTheRecordIsRefused(t *testing.T) {
	t.Parallel()

	if err := CheckHolderRecord("/var/lib/billet/node/egress"); err != nil {
		t.Fatalf("an ordinary state directory was refused: %v", err)
	}

	// EVERY COMPONENT ONE A FILESYSTEM ACCEPTS, so nothing but the record's bound refuses it.
	long := "/" + strings.Repeat("d/", maxHolderRecord/2)
	if err := CheckHolderRecord(long); err == nil {
		t.Fatal("a state directory too long for the record was accepted")
	}

	e := exclusion{path: filepath.Join(t.TempDir(), "egress.lock")}
	if err := e.take(long, func(Holder) error { return nil }); err == nil {
		e.release()
		t.Fatal("a node took the exclusion with a state directory its record cannot name")
	}
}

// THE EXCLUSION'S DIRECTORY IS ONE NOBODY ELSE CAN WRITE TO (#1297): its names could be
// replaced between a check and a use, so one writable by others is refused.
func TestALockDirectoryOthersCanWriteToIsRefused(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "locks")
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	e := exclusion{path: filepath.Join(dir, "egress.lock")}
	if err := e.take("/var/lib/billet/node/egress", func(Holder) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "writable by others") {
		e.release()
		t.Fatalf("a lock directory others can write to was taken = %v", err)
	}

	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := e.take("/var/lib/billet/node/egress", func(Holder) error { return nil }); err != nil {
		t.Fatalf("a lock directory only its owner can write to was refused: %v", err)
	}

	e.release()
}

// A LOOK FROM ANOTHER PID NAMESPACE CANNOT TELL A FREE LOCK (#1297): the kernel's table of
// locks shows it only the holders it can name, so a free reading there is could-not-tell,
// never free.
func TestALookFromAnotherPIDNamespaceCannotTellAFreeLock(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	asked := false
	inner := look{inInitialPIDNamespace: func() (bool, error) {
		asked = true

		return false, nil
	}}

	state, err := lookAt(lock, inner)

	// ON A PLATFORM WITH NO TABLE OF LOCKS, the look is could-not-tell before it asks.
	if err == nil {
		t.Fatalf("a look at a free lock from another pid namespace = %+v, want could-not-tell", state)
	}

	if _, onLinux := os.Stat("/proc/locks"); onLinux == nil && !asked {
		t.Error("the look did not ask whether its pid namespace shows every holder")
	}
}

// A TAKEOVER'S QUESTION RUNS nft UNDER take, AND THE RUNNER ASKS FOR THE LOCK IT HANDS NFT
// (#1297): what it asks is held apart from what take holds, so a node's first start, whose
// record names no owner, never waits on itself; nothing is held yet, so nothing is handed.
func TestATakeoversQuestionDoesNotWaitOnTheTake(t *testing.T) {
	t.Parallel()

	e := exclusion{path: filepath.Join(t.TempDir(), "egress.lock")}
	done := make(chan error, 1)

	go func() {
		done <- e.take("/var/lib/billet/node/egress", func(Holder) error {
			handed, err := e.dupHeld()
			if handed != nil {
				_ = handed.Close()

				return errors.New("a lock not yet held was handed to nft")
			}

			return err
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a take whose question ran nft waited on itself")
	}

	handed, err := e.dupHeld()
	if err != nil || handed == nil {
		t.Fatalf("the held lock was not handed once taken: %v", err)
	}

	_ = handed.Close()

	e.release()

	if handed, err := e.dupHeld(); err != nil || handed != nil {
		t.Fatalf("a released lock was handed = %v, %v", handed, err)
	}
}
