package egress

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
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
	f.bridgePorts = `{"nftables":[{"set":{"elem":["` + guestTap + `"]}}]}`
	f.jobs = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"dns_%s"}}]]}}]}`, 0xb1e70042, guestKey)
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	script := scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)

	for _, gone := range []string{
		`delete element bridge billet_egress guests { "` + guestTap + `" }`,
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

// THE HOLDER NAMES ITS DIRECTORY BY ITS IDENTITY TOO (#1297), in a record of its own beside
// the holder's, which stays as a release before this one reads it: two nodes that see
// different directories at one path are told apart; a holder with no identity record, or one
// naming another holder, is read by its path; and the last owner's directory this node sees
// another in place of is could-not-tell.
func TestTheRecordNamesItsDirectoryByItsIdentity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	id, err := dirIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := holderRecord(42, dir)

	// A RELEASE BEFORE THIS ONE READS THE RECORD AS IT ALWAYS DID: its one line, nothing after.
	if want := "pid=42 state_dir=" + strconv.Quote(dir) + "\n"; record != want {
		t.Fatalf("the holder's record = %q, want %q, the one form every release reads", record, want)
	}

	read, err := parseHolder([]byte(record))
	if err != nil {
		t.Fatal(err)
	}

	holder, err := withIdentity(read, []byte(holderIDRecord(42, dir, id)), nil)
	if err != nil || !holder.id.known || !holder.Names(dir) {
		t.Fatalf("the holder with its identity = %+v, %v, naming %s %t", holder, err, dir, holder.Names(dir))
	}

	// ANOTHER DIRECTORY AT THE SAME PATH, as another mount namespace sees it.
	moved := holder
	moved.id.ino++

	if moved.Names(dir) {
		t.Error("a record naming another directory at the same path was read as this one's")
	}

	// AN IDENTITY AT ANOTHER PATH, as an inode freed and given to another directory is: the
	// identity alone names nothing.
	elsewhere := holder
	elsewhere.StateDir = filepath.Join(t.TempDir(), "egress")

	if elsewhere.Names(dir) {
		t.Error("a record naming another path was read as this directory's by its identity alone")
	}

	if f, err := moved.openStateDir(); err == nil {
		_ = f.Close()

		t.Error("the last owner's directory, another seen in its place, was not could-not-tell")
	}

	// NO IDENTITY RECORD, OR ONE OF ANOTHER HOLDER'S: by its path.
	for name, idRaw := range map[string][]byte{
		"none":          nil,
		"another pid's": []byte(holderIDRecord(43, dir, id)),
		"another dir's": []byte(holderIDRecord(42, dir+"x", id)),
	} {
		readErr := error(nil)
		if idRaw == nil {
			readErr = fs.ErrNotExist
		}

		h, err := withIdentity(read, idRaw, readErr)
		if err != nil || h.id.known || !h.Names(dir) {
			t.Errorf("%s: the holder = %+v, %v, want it read by its path", name, h, err)
		}
	}

	for _, bad := range []string{
		"pid=42 state_dir=" + strconv.Quote(dir) + " dev=1\n",
		"pid=42 state_dir=" + strconv.Quote(dir) + " dev=1 ino=2 more\n",
		"pid=42 state_dir=" + strconv.Quote(dir) + "dev=1 ino=2\n",
		"pid=42 state_dir=" + strconv.Quote(dir) + " dev=1 ino=2",
	} {
		if h, err := withIdentity(read, []byte(bad), nil); err == nil {
			t.Errorf("the identity record %q was read as %+v", bad, h)
		}
	}

	if h, err := withIdentity(read, nil, errors.New("permission denied")); err == nil {
		t.Errorf("an identity record that could not be read was read as %+v", h)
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
	// THE SHORTEST THAT THE WIDEST IDENTITY CANNOT NAME, by the byte, which the holder's own record
	// still can: the bound is the identity's, the wider of the two.
	widest := func(dir string) int {
		return len(holderIDRecord(math.MaxInt32, dir, dirID{dev: math.MaxUint64, ino: math.MaxUint64, known: true}))
	}

	fits := pathOfLen(len("/") + maxHolderRecord - widest("/"))
	long := fits + "d"

	if widest(fits) != maxHolderRecord || widest(long) != maxHolderRecord+1 {
		t.Fatalf("the fixtures' records are %d and %d bytes, want %d and one more", widest(fits), widest(long),
			maxHolderRecord)
	}

	if len(holderRecord(math.MaxInt32, long)) > maxHolderRecord {
		t.Fatalf("the holder's record cannot name %d bytes either, so this proves nothing", len(long))
	}

	if err := CheckHolderRecord(long); err == nil || !strings.Contains(err.Error(), "too long to name") {
		t.Fatalf("a state directory too long for the identity's record = %v, want it too long to name", err)
	}

	e := exclusion{path: filepath.Join(t.TempDir(), "egress.lock")}
	if err := e.take(long, func(Holder) error { return nil }); err == nil || !strings.Contains(err.Error(),
		"too long to name") {
		if err == nil {
			e.release()
		}

		t.Fatalf("a take with a state directory its record cannot name = %v, want it too long to name", err)
	}

	// AND ONE BYTE SHORTER, IT NAMES IT.
	if err := CheckHolderRecord(fits); err != nil {
		t.Fatalf("the longest state directory the identity's record can name was refused: %v", err)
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

// A DETACH WHOSE STATE DIRECTORY CANNOT BE READ REMOVES NOTHING IT FOUND (#1296): whether a
// file of this node's names the guest could not be told, which is no proof the rules are its
// own, so they stay.
func TestADetachThatCannotReadItsStateDirectoryRemovesNothingFound(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	// ITS DEVICE THERE AT THE START, so the rules stay found, and GONE BY THE DETACH, so the
	// record that cannot be read is all that refuses.
	var gone atomic.Bool

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return !gone.Load(), nil }))
	h.Prepare(t.Context())

	if h.foundOnStart[guestKey] == nil {
		t.Fatal("the rules were not found, so this proves nothing")
	}

	gone.Store(true)

	before := len(deletesIn(f))

	if err := os.Chmod(h.stateDir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(h.stateDir, 0o700); err != nil {
			t.Errorf("give the state directory its mode back: %v", err)
		}
	})

	h.Detach(t.Context(), guestKey)

	if err := os.Chmod(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if got := deletesIn(f)[before:]; len(got) != 0 {
		t.Fatalf("a detach that could not read its state directory removed found rules: %q", got)
	}
}

// RULES FOUND ON TWO INTERFACES COME OFF ONLY WHEN NEITHER HAS A DEVICE (#1296): proof for one
// name is no proof for the other, which a removal by the guest's chains would take with it.
func TestRulesFoundOnTwoInterfacesComeOffOnlyWhenNeitherHasADevice(t *testing.T) {
	t.Parallel()

	const leftover = "billet-fedcba9876543210"

	f := newFakeNft()
	f.guests = guestsMap("bt-1", "job_"+leftover)
	f.ports = guestsMap("bt-2", "fwd_"+leftover)

	var second atomic.Bool

	second.Store(true)

	h := aHost(t, f, WithLinkProbe(func(iface string) (bool, error) { return iface == "bt-2" && second.Load(), nil }))
	h.Prepare(t.Context())

	if found := h.foundOnStart[leftover]; found == nil || len(found.interfaces()) != 2 {
		t.Fatalf("the rules found on two interfaces = %+v, want both", found)
	}

	if got := deletesIn(f); len(got) != 0 {
		t.Fatalf("rules one of whose interfaces a device holds were taken off: %q", got)
	}

	// AND AN ATTACH THAT MADE THE FIRST NAME'S DEVICE IS REFUSED FOR THE SECOND'S.
	made := Attachment{Key: guestKey, Interface: "bt-1", Network: "billet0", Kind: BridgePort, Made: true}
	if err := h.Attach(t.Context(), made, Observe()); !errors.Is(err, ErrForeignRules) {
		t.Fatalf("an attach on one name of rules another device holds = %v, want it refused", err)
	}

	second.Store(false)
	h.Reconcile(t.Context(), map[string]bool{})

	scriptWith(t, f, "delete chain bridge billet_egress job_"+leftover)
}

// A PORT ANOTHER GUEST'S FORWARDING STILL DISPATCHES STAYS REFUSED AT THE IP LAYER (#1296): a
// flush that stopped partway can leave another guest's ports element on a name whose guests
// element is this one's, or gone.
func TestAPortAnotherGuestStillForwardsStaysRefused(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.guests = guestsMap(guestTap, "job_"+guestKey)
	f.ports = guestsMap(guestTap, "fwd_billet-fedcba9876543210")
	f.bridgePorts = `{"nftables":[{"set":{"elem":["` + guestTap + `"]}}]}`
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	script := scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)
	if strings.Contains(script, "bridge_ports") {
		t.Fatalf("a removal took the IP-layer refusal of a port another guest still forwards:\n%s", script)
	}

	if strings.Contains(script, `delete element bridge billet_egress ports { "`+guestTap+`" }`) {
		t.Fatalf("a removal took the port another guest still forwards:\n%s", script)
	}
}

// A MARK ANOTHER GUEST'S ELEMENT STILL KEYS IS NEITHER FREED NOR FORGOTTEN (#1296): its
// connections and its slot are that guest's.
func TestAMarkAnotherGuestStillUsesIsKept(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	mark := h.live[guestKey].mark

	f.mu.Lock()
	f.jobs = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"dns_%s"}}]]}}]}`, mark, guestKey)
	f.owners = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"own_billet-fedcba9876543210"}}]]}}]}`,
		mark)
	f.forgotten = nil
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	scriptWith(t, f, fmt.Sprintf("delete element ip billet_egress_nat jobs { %#x }", mark))

	if slices.Contains(f.forgotten, mark) {
		t.Error("a mark another guest's element keys had its connections forgotten")
	}

	if _, held := h.slots[mark]; !held {
		t.Error("a mark another guest's element keys was freed for the next guest")
	}
}

// A FAILED INSTALL'S SETTLING REMOVES WHAT IS THERE A STATEMENT AT A TIME (#1296): one object
// missing fails the whole batch, which then removed nothing, so absence of the batch is no
// proof of a clean slate.
func TestAFailedInstallSettlesAStatementAtATime(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	var batches atomic.Int32

	f.refuse = func(script string, _ []string) error {
		switch {
		case strings.Contains(script, "add chain bridge billet_egress job_"):
			return errors.New("Error: Could not process rule: Device or resource busy")
		case strings.Count(script, "\n") > 1 && strings.Contains(script, "delete chain bridge billet_egress job_"):
			batches.Add(1)

			return errors.New("Error: Could not process rule: No such file or directory")
		}

		return nil
	}

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err == nil {
		t.Fatal("an attach whose install failed succeeded")
	}

	if batches.Load() == 0 {
		t.Fatal("the settling's batch never ran, so this proves nothing")
	}

	if got := deletesIn(f); !slices.ContainsFunc(got, func(s string) bool {
		return strings.Count(s, "\n") <= 2 && strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey)
	}) {
		t.Fatalf("the settling did not remove what was there a statement at a time: %q", got)
	}
}

// AN OWNER THAT COULD NOT READ ITS TABLES READS THE NAME IT IS GIVEN (#1296): with nothing found
// to clear the name by, it judges it as any node does.
func TestAnOwnerThatCouldNotReadItsTablesReadsTheName(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.guests = guestsMap(guestTap, "job_billet-fedcba9876543210")

	var failing atomic.Bool

	failing.Store(true)

	f.refuse = func(script string, args []string) error {
		if failing.Load() && script == "" && strings.Contains(strings.Join(args, " "), "list map ip billet_egress_nat jobs") {
			return errors.New("Error: Operation not permitted")
		}

		return nil
	}

	h := aHost(t, f)
	h.Prepare(t.Context())

	if !h.Owns() || h.scanned {
		t.Fatalf("the host owns %t and scanned %t, want an owner that could not read its tables", h.Owns(), h.scanned)
	}

	if err := h.NameFree(t.Context(), guestTap, BridgePort); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("an owner with no scan judged a held name free: %v", err)
	}
}

// AN OPEN ROUTED GUEST THIS PROCESS SERVES GETS ITS RULES BACK AFTER A FLUSH (#1307): its DNS
// reaches no resolver but the one they redirect it to.
func TestAnOpenRoutedGuestGetsItsRulesBackAfterAFlush(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	routed := Attachment{Key: guestKey, Interface: "bw-3", Network: "bw-3", Kind: Routed,
		Gateway: netip.MustParsePrefix("127.0.0.1/8"), Upstream: netip.MustParseAddrPort("127.0.0.1:53")}

	if err := h.Attach(t.Context(), routed, Observe()); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.mu.Unlock()

	before := len(f.allScripts())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if !slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
		return strings.Contains(s, `add element inet billet_egress_routed guests { "bw-3" : jump job_`+guestKey)
	}) {
		t.Fatalf("an open routed guest's rules were not put back after a flush: %q", f.allScripts()[before:])
	}
}

// A PORTS ELEMENT TAKES ITS FORWARDING CHAIN WITH IT, listed or not (#1296): a flush that
// stopped partway can leave it beside no deny chain, and the chain would be left with nothing
// to find it by.
func TestAPortsElementTakesItsForwardingChainWithIt(t *testing.T) {
	t.Parallel()

	if s := detachScript(guestKey, BridgePort, false, dispatch{ports: []string{guestTap}}); !strings.Contains(s,
		"delete chain bridge billet_egress fwd_"+guestKey) {
		t.Fatalf("a removal of an open guest with a ports element left its chain:\n%s", s)
	}
}

// AN OWNER PASSES OVER A NAME WHOSE FOUND RULES IT COULD NOT CLEAR EVEN FOR A DEVICE IT MADE
// (#1297): a record of theirs it cannot read refuses every attach there, so the name is held.
func TestAnOwnerPassesOverANameItCouldNotClear(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())

	if err := h.NameFree(t.Context(), guestTap, BridgePort); err != nil {
		t.Fatalf("a name whose found rules have this node's file was held: %v", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode, so the half that cannot judge is not run")
	}

	if err := os.Chmod(h.stateDir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(h.stateDir, 0o700); err != nil {
			t.Errorf("give the state directory its mode back: %v", err)
		}
	})

	if err := h.NameFree(t.Context(), guestTap, BridgePort); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("a name whose found rules this owner could not judge = %v, want it held", err)
	}
}

// A RUNNING GUEST WHOSE RULES ALSO DISPATCH A NAME KEEPS THEM WHEN ANOTHER IS GIVEN THAT NAME
// (#1296): taking its key's rules off for the name would take them off the interface it runs
// on, so the other's attach is refused.
func TestARunningGuestWhoseRulesAlsoHoldANameKeepsThem(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.live[guestKey].also = []string{"bt-2"}
	h.mu.Unlock()

	before := len(deletesIn(f))

	other := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-2", Network: "billet0", Kind: BridgePort, Made: true}
	if err := h.Attach(t.Context(), other, Observe()); !errors.Is(err, ErrForeignRules) {
		t.Fatalf("an attach on a name a running guest's rules also hold = %v, want it refused", err)
	}

	if got := deletesIn(f)[before:]; len(got) != 0 {
		t.Fatalf("a running guest's rules were taken off for a name they also held: %q", got)
	}

	if h.live[guestKey] == nil {
		t.Fatal("the running guest was taken off the books")
	}

	if err := h.NameFree(t.Context(), "bt-2", BridgePort); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("the owner offered a name a running guest's rules also hold: %v", err)
	}
}

// A MARK THE OTHER FAMILY'S REPLIES KEY IS ANOTHER GUEST'S TOO (#1296): a guest's reply chain
// is in its own family's table alone, so the other's every mark is another's.
func TestAMarkTheOtherFamilysRepliesKeyIsKept(t *testing.T) {
	t.Parallel()

	// A JUMP, AND A VERDICT nft LISTS WITHOUT A JUMP'S TARGET, which is no less another's.
	for name, verdict := range map[string]string{
		"jump": `{"jump":{"target":"reply_billet-fedcba9876543210"}}`,
		"goto": `{"goto":{"target":"reply_billet-fedcba9876543210"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			mark := h.live[guestKey].mark

			f.mu.Lock()
			f.jobs = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"dns_%s"}}]]}}]}`, mark, guestKey)
			f.routedReplies = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,%s]]}}]}`, mark, verdict)
			f.forgotten = nil
			f.mu.Unlock()

			h.Detach(t.Context(), guestKey)

			scriptWith(t, f, fmt.Sprintf("delete element ip billet_egress_nat jobs { %#x }", mark))

			if slices.Contains(f.forgotten, mark) {
				t.Error("a mark the other family's replies key had its connections forgotten")
			}

			if _, held := h.slots[mark]; !held {
				t.Error("a mark the other family's replies key was freed for the next guest")
			}
		})
	}
}

// RULES NO RECORD SAYS WERE OPEN TAKE A LIST'S OBJECTS WITH THEM (#1296): a flush that stopped
// partway can take their deny chain and leave their sets, which a later list under the key
// would add to.
func TestRulesNoRecordSaysWereOpenTakeAListsObjectsWithThem(t *testing.T) {
	t.Parallel()

	const leftover = "billet-fedcba9876543210"

	f := newFakeNft()
	f.guests = guestsMap("bt-4", "job_"+leftover)

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return false, nil }))
	h.Prepare(t.Context())

	scriptWith(t, f, "delete set bridge billet_egress allow_"+leftover)
}

// A REFUSED DETACH OF A GUEST BOOKED ON AN INVENTORY'S WORD PUTS ITS RULES BACK FOR THE SWEEPS
// (#1296): its guest is gone, so it is served no longer, and a sweep takes its rules off once
// their device has gone; its report is kept once, however often it is asked.
func TestARefusedDetachPutsAnUnprovedGuestBackForTheSweeps(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.denyHeld = true
	aFoundGuest(f, 0xb1e70009)

	var gone atomic.Bool

	h := aHost(t, f, WithLinkProbe(func(string) (bool, error) { return !gone.Load(), nil }))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.unproved {
		t.Fatalf("the guest booked on the inventory's word = %+v, want it live and unproved", a)
	}

	before := len(deletesIn(f))

	h.Detach(t.Context(), guestKey)
	h.Detach(t.Context(), guestKey)

	if got := deletesIn(f)[before:]; len(got) != 0 {
		t.Fatalf("a refused detach removed rules: %q", got)
	}

	if h.live[guestKey] != nil || h.foundOnStart[guestKey] == nil {
		t.Fatal("a refused detach left the guest served, or off the books for the sweeps")
	}

	if _, ok := h.Take(guestKey); !ok {
		t.Fatal("a refused detach kept no report")
	}

	h.Detach(t.Context(), guestKey)

	if _, ok := h.Take(guestKey); ok {
		t.Fatal("a refused detach asked again kept its report a second time")
	}

	// AN INVENTORY TAKEN BEFORE THE DETACH serves it no more.
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if h.live[guestKey] != nil {
		t.Fatal("an inventory taken before a refused detach served its guest again")
	}

	// ITS DEVICE GONE, THE DETACH ASKED AGAIN TAKES ITS RULES OFF, and keeps no report again.
	gone.Store(true)
	h.Detach(t.Context(), guestKey)

	scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)

	if _, ok := h.Take(guestKey); ok {
		t.Fatal("a detach after a refused one kept the report a second time")
	}
}

// AN IDENTITY RECORD HOLDING A PREDECESSOR'S LINE BESIDE A HOLDER'S IS READ BY THE LINE THAT
// NAMES THE HOLDER'S RECORD (#1297): a holder that dies between writing its identity and its
// record leaves the predecessor's record beside an identity that still names it; and a take
// leaves its own line alone.
func TestAnIdentityRecordIsReadByTheLineThatNamesTheHolder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	id, err := dirIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}

	other := dirID{dev: id.dev, ino: id.ino + 1, known: true}
	both := holderIDRecord(7, dir, id) + holderIDRecord(8, dir, other)

	for pid, want := range map[int]dirID{7: id, 8: other} {
		h, err := withIdentity(Holder{PID: pid, StateDir: dir}, []byte(both), nil)
		if err != nil || h.id != want {
			t.Errorf("the holder pid %d read from both lines = %+v, %v, want identity %+v", pid, h, err, want)
		}
	}

	// TWO LINES NAMING THE RECORD WITH TWO IDENTITIES record none.
	tied := holderIDRecord(7, dir, id) + holderIDRecord(7, dir, other)
	if h, err := withIdentity(Holder{PID: 7, StateDir: dir}, []byte(tied), nil); err != nil || h.id.known {
		t.Errorf("a record named by two lines of two identities = %+v, %v, want no identity", h, err)
	}

	three := both + holderIDRecord(9, dir, id)
	if _, err := withIdentity(Holder{PID: 7, StateDir: dir}, []byte(three), nil); err == nil {
		t.Error("an identity record of three lines was read")
	}

	lock := filepath.Join(t.TempDir(), "egress.lock")
	if err := os.WriteFile(HolderPath(lock), []byte(holderRecord(1, dir)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(HolderIDPath(lock), []byte(holderIDRecord(1, dir, id)), 0o600); err != nil {
		t.Fatal(err)
	}

	e := exclusion{path: lock}
	if err := e.take(dir, func(Holder) error { return nil }); err != nil {
		t.Fatal(err)
	}

	e.release()

	raw, err := os.ReadFile(HolderIDPath(lock))
	if err != nil || string(raw) != holderIDRecord(os.Getpid(), dir, id) {
		t.Fatalf("the identity record after a take = %q, %v, want its own line alone", raw, err)
	}
}

// A GUEST ADOPTED FROM RULES ON TWO NAMES RUNS ON THE ONE ITS FILE NAMES, AND KEEPS THE OTHER
// (#1296): whichever order the kernel lists them in, another guest is not given the stale one,
// and its attach there is refused rather than taking the running guest's rules.
func TestAnAdoptedGuestKeepsEveryNameItsRulesHold(t *testing.T) {
	t.Parallel()

	for _, order := range [][]string{{guestTap, "bt-2"}, {"bt-2", guestTap}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, 0xb1e70009)
			f.guests = guestsMap(order[0], "job_"+guestKey, order[1], "job_"+guestKey)

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())
			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			a := h.live[guestKey]
			if a == nil || a.Interface != guestTap || !slices.Contains(a.also, "bt-2") {
				t.Fatalf("the adopted guest = %+v, want it on %s with bt-2 kept", a, guestTap)
			}

			if strings.Contains(strings.Join(f.scripts, "\n"), "flush set") {
				t.Fatal("an adoption emptied a running guest's list")
			}

			if err := h.NameFree(t.Context(), "bt-2", BridgePort); !errors.Is(err, ErrNameHeld) {
				t.Fatalf("the owner offered a name an adopted guest's rules also hold: %v", err)
			}

			before := len(deletesIn(f))

			other := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-2", Network: "billet0",
				Kind: BridgePort, Made: true}
			if err := h.Attach(t.Context(), other, Observe()); !errors.Is(err, ErrForeignRules) {
				t.Fatalf("an attach on a name an adopted guest's rules also hold = %v, want it refused", err)
			}

			if got := deletesIn(f)[before:]; len(got) != 0 {
				t.Fatalf("an adopted guest's rules were taken off for a name they also held: %q", got)
			}
		})
	}
}

// RULES FOUND ON TWO NAMES, THIS NODE'S BY ITS FILE, KEEP THE OTHER WHILE ITS DEVICE IS THERE
// (#1296): a file says they are this node's, not that their guest has ended, so an attach on
// the stale name is refused while the name they run on holds a device, and goes ahead once it
// holds none.
func TestFoundRulesOnTwoNamesKeepTheOtherWhileItsDeviceIsThere(t *testing.T) {
	t.Parallel()

	// WHICHEVER NAME nft LISTS FIRST, the guest runs on the one its file records.
	for _, order := range [][]string{{guestTap, "bt-2"}, {"bt-2", guestTap}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, 0xb1e70009)
			f.guests = guestsMap(order[0], "job_"+guestKey, order[1], "job_"+guestKey)

			var gone atomic.Bool

			h := aHost(t, f, WithLinkProbe(func(iface string) (bool, error) {
				return iface != guestTap || !gone.Load(), nil
			}))
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())

			if err := h.NameFree(t.Context(), "bt-2", BridgePort); !errors.Is(err, ErrNameHeld) {
				t.Fatalf("the owner offered a name found rules also hold, their device there: %v", err)
			}

			other := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-2", Network: "billet0",
				Kind: BridgePort, Made: true}
			if err := h.Attach(t.Context(), other, Observe()); !errors.Is(err, ErrForeignRules) {
				t.Fatalf("an attach on a name found rules also hold, their device there = %v, want it refused", err)
			}

			if got := deletesIn(f); len(got) != 0 {
				t.Fatalf("found rules were taken off while the device they run on was there: %q", got)
			}

			if _, err := h.readFile(guestKey); err != nil {
				t.Fatalf("the running guest's file went: %v", err)
			}

			// THE NAME THE FILE RECORDS IS THE GUEST'S OWN, judged as found rules are, never held
			// beside the stale one.
			if err := h.NameFree(t.Context(), guestTap, BridgePort); err != nil {
				t.Fatalf("the name the guest's file records was held beside its stale one: %v", err)
			}

			gone.Store(true)

			if err := h.Attach(t.Context(), other, Observe()); err != nil {
				t.Fatalf("an attach once the device had gone: %v", err)
			}

			scriptWith(t, f, "delete chain bridge billet_egress job_"+guestKey)
		})
	}
}

// A NEW GUEST'S LIST ADMITS ONLY WHAT IT NAMES (#1296): sets an earlier guest of its key left
// are emptied as its rules go on.
func TestANewGuestsListStartsFromNothing(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com", "10.9.0.0/16")); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "flush set bridge billet_egress allow_"+guestKey)

	// EMPTIED BEFORE ITS OWN PREFIXES GO IN, which it keeps.
	flush := strings.Index(script, "flush set bridge billet_egress cidr_"+guestKey)
	add := strings.Index(script, "add element bridge billet_egress cidr_"+guestKey)

	if flush < 0 || add < 0 || flush > add {
		t.Fatalf("a new guest's cidr set was not emptied before its own prefixes went in:\n%s", script)
	}

	declare := strings.Index(script, "add set bridge billet_egress denied_"+guestKey)
	empty := strings.Index(script, "flush set bridge billet_egress denied_"+guestKey)

	if declare < 0 || empty < declare {
		t.Fatalf("a new guest's denied set was not declared and then emptied, so its report could say what another "+
			"was refused:\n%s", script)
	}

	// NO COUNTER RESET IN THE TRANSACTION: nft 1.0.x asks the kernel for it at once, before the
	// batch that adds the counter commits, and fails the attach (measured 2026-12-03).
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "reset counter ") {
			t.Fatalf("an attach script resets a counter in its transaction:\n%s", script)
		}
	}
}

// A RUNNING GUEST'S LIST PUT BACK KEEPS WHAT ITS SETS HOLD (#1296): what its names admitted stays
// admitted; only a new guest's starts from nothing.
func TestARunningGuestsListPutBackKeepsItsSets(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)
	if strings.Contains(script, "flush set") {
		t.Fatalf("a running guest's list put back was emptied:\n%s", script)
	}

	// NO COUNTER RESET IN THE TRANSACTION: nft 1.0.x asks the kernel for it at once, before the
	// batch that adds the counter commits, and fails the attach (measured 2026-12-03).
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "reset counter ") {
			t.Fatalf("an attach script resets a counter in its transaction:\n%s", script)
		}
	}
}

// A GUEST ADOPTED WHOSE OWN NAME'S DISPATCH A FLUSH TOOK RUNS ON THE NAME ITS FILE RECORDS
// (#1296): its dispatch there is put back, and the name left dispatching it stays booked as
// its rules', never the one it is served on.
func TestAnAdoptedGuestRunsOnTheNameItsFileRecords(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.guests = guestsMap("bt-2", "job_"+guestKey)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	a := h.live[guestKey]
	if a == nil || a.Interface != guestTap || !slices.Contains(a.also, "bt-2") {
		t.Fatalf("the adopted guest = %+v, want it on %s, with bt-2 kept", a, guestTap)
	}

	scriptWith(t, f, fmt.Sprintf(`add element bridge billet_egress guests { %q : jump job_%s }`, guestTap, guestKey))

	file, err := h.readFile(guestKey)
	if err != nil || file.Interface != guestTap {
		t.Fatalf("the adopted guest's file = %+v, %v, want it still naming %s", file, err, guestTap)
	}
}

// RULES WHOSE POLICY THIS PROCESS NEVER HELD TAKE A LIST'S OBJECTS WITH THEM, REPORT OR NOT
// (#1296): a guest whose file could not be read and whose deny chain is gone may have had a
// list, and keeping a report of it says nothing of which.
func TestUnknownRulesTakeAListsObjectsWithThemWhateverIsReported(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))

	path := filepath.Join(h.stateDir, guestKey+recordSuffix)
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("give the file its mode back: %v", err)
		}
	})

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost || !a.unknown {
		t.Fatalf("the guest whose file could not be read = %+v, want it lost and unknown", a)
	}

	h.Detach(t.Context(), guestKey)

	scriptWith(t, f, "delete set bridge billet_egress allow_"+guestKey)
}

// A DETACH LIFTS ITS OWN PORT'S REFUSAL AT THE IP LAYER (#1296): a name no other guest's rules
// dispatch is not refused for ever once its guest has gone.
func TestADetachLiftsItsOwnPortsRefusal(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.guests = guestsMap(guestTap, "job_"+guestKey)
	f.ports = guestsMap(guestTap, "fwd_"+guestKey)
	f.bridgePorts = `{"nftables":[{"set":{"elem":["` + guestTap + `"]}}]}`
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	scriptWith(t, f, `delete element inet billet_egress_routed bridge_ports { "`+guestTap+`" }`)
}

// THE EXCLUSION'S LAST HOLDER IS KNOWN BY ITS DIRECTORY'S IDENTITY (#1297): a record naming this
// node's path with another inode is a directory since made again, so it is not this node's to
// take as its own, and the last owner's records it names cannot be read from the path: the
// take is refused as could-not-tell.
func TestATakeKnowsItsLastHolderByItsDirectorysIdentity(t *testing.T) {
	t.Parallel()

	h := aHost(t, newFakeNft(), WithLinkProbe(func(string) (bool, error) { return false, nil }))

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	id, err := dirIdentity(h.stateDir)
	if err != nil {
		t.Fatal(err)
	}

	another := dirID{dev: id.dev, ino: id.ino + 1, known: true}
	if err := os.WriteFile(HolderIDPath(h.owner.path), []byte(holderIDRecord(1, h.stateDir, another)), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())

	if h.Owns() {
		t.Fatal("a node took the tables as its own on a record naming its path with another directory's identity")
	}

	if err := h.Ready(); err == nil || !strings.Contains(err.Error(), "is not the directory its holder named there") {
		t.Fatalf("the refused take = %v, want could-not-tell: the directory is not the one its holder named", err)
	}
}

// pathOfLen is an absolute path of n bytes whose every component a filesystem accepts.
func pathOfLen(n int) string {
	var b strings.Builder

	for b.Len() < n {
		if b.Len()%101 == 0 {
			b.WriteByte('/')
		} else {
			b.WriteByte('d')
		}
	}

	// NEVER ENDING IN A SEPARATOR, which naming it absolutely would drop.
	s := b.String()
	if strings.HasSuffix(s, "/") {
		s = s[:len(s)-2] + "dd"
	}

	return s
}

// RULES WHOSE GUEST'S OWN DISPATCH A FLUSH TOOK KEEP THEIR STALE ONE WHILE THE GUEST'S DEVICE
// IS THERE (#1296): its file, naming where it runs, is all that restores it, so an attach on
// the stale name before the guest is adopted is refused, and takes neither rules nor file.
func TestRulesWhoseGuestLostItsDispatchKeepTheStaleOneUntilAdopted(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.guests = guestsMap("bt-2", "job_"+guestKey)

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())

	if err := h.NameFree(t.Context(), "bt-2", BridgePort); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("the owner offered the stale name of a guest whose device is there: %v", err)
	}

	other := Attachment{Key: "billet-fedcba9876543210", Interface: "bt-2", Network: "billet0", Kind: BridgePort,
		Made: true}
	if err := h.Attach(t.Context(), other, Observe()); !errors.Is(err, ErrForeignRules) {
		t.Fatalf("an attach on the stale name of a guest whose device is there = %v, want it refused", err)
	}

	if got := deletesIn(f); len(got) != 0 {
		t.Fatalf("the rules of a guest whose device is there were taken off: %q", got)
	}

	if _, err := h.readFile(guestKey); err != nil {
		t.Fatalf("the file that restores the guest went: %v", err)
	}

	// A READ OF ITS FILE THAT FAILS, something still there, is could-not-tell, and holds the name:
	// a directory in its place, which no reader, root among them, reads as a record.
	path := filepath.Join(h.stateDir, guestKey+recordSuffix)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := h.readFile(guestKey); err == nil || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, errRecordUnparsable) {
		t.Fatalf("the record's read = %v, want one that failed, so this proves nothing", err)
	}

	if err := h.NameFree(t.Context(), "bt-2", BridgePort); !errors.Is(err, ErrNameHeld) {
		t.Fatalf("the owner offered the stale name of a guest whose file could not be read: %v", err)
	}
}

// AND ONCE THE NAME ITS FILE RECORDS HOLDS NO DEVICE, THE STALE ONE IS FREE (#1296): its guest has
// ended, so the rules come off on this node's record.
func TestRulesWhoseGuestHasEndedFreeTheirStaleName(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.guests = guestsMap("bt-2", "job_"+guestKey)

	h := aHost(t, f, WithLinkProbe(func(iface string) (bool, error) { return iface != guestTap, nil }))
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())

	if err := h.NameFree(t.Context(), "bt-2", BridgePort); err != nil {
		t.Fatalf("the stale name of a guest whose recorded device has gone was held: %v", err)
	}
}

// A RECORD READ WHOLE THAT IS NOT ONE THIS NODE WRITES DOES NOT HOLD A STALE NAME (#1296): it
// names no interface, now or at any later read, and holding on it would keep the name out of
// the pool for good.
func TestAnUnparsableRecordDoesNotHoldAStaleName(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	aFoundGuest(f, 0xb1e70009)
	f.guests = guestsMap("bt-2", "job_"+guestKey)

	h := aHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())

	if _, err := h.readFile(guestKey); !errors.Is(err, errRecordUnparsable) {
		t.Fatalf("a record read whole that is not one = %v, want errRecordUnparsable", err)
	}

	if err := h.NameFree(t.Context(), "bt-2", BridgePort); err != nil {
		t.Fatalf("an unparsable record held the stale name: %v", err)
	}
}
