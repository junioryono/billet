package egress

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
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

	second := aHost(t, f, WithExclusionFile(lock))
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

	before := len(f.allScripts())

	// BOTH RECOVERIES, AND AN ATTACH ON THE FIRST'S INTERFACE, OPEN AND LISTED.
	second.Reconcile(t.Context(), map[string]bool{})
	second.Reconcile(t.Context(), map[string]bool{})

	reused := Attachment{Key: "billet-fedcba9876543210", Interface: guestTap, Network: "billet0", Kind: BridgePort}

	if err := second.Attach(t.Context(), reused, nil); err != nil {
		t.Fatalf("an open guest's attach on a node that owns nothing = %v, want it to run unwatched", err)
	}

	if err := second.Attach(t.Context(), reused, listed(t, "example.com")); !errors.Is(err, ErrExclusionHeld) {
		t.Errorf("a listed guest's attach on a node that owns nothing = %v, want it refused", err)
	}

	if ran := f.allScripts()[before:]; len(ran) != 0 {
		t.Fatalf("a node that does not own the tables changed them: %q", ran)
	}

	if len(second.foundOnStart) != 0 {
		t.Errorf("a node that does not own the tables booked %d of the first's guests", len(second.foundOnStart))
	}

	// ONCE THE FIRST HAS GONE, THE SECOND OWNS THEM, AND THE FIRST'S GUEST IS AN EARLIER
	// PROCESS'S: running or not, rules it holds no file of stay.
	first.Close()

	second.Reconcile(t.Context(), map[string]bool{})

	if err := second.Ready(); err != nil {
		t.Fatalf("the second node is not ready once the first has gone: %v", err)
	}

	if _, booked := second.foundOnStart[guestKey]; !booked {
		t.Error("the second node, owning the tables, did not find what the first left")
	}

	if deletes := deletesIn(f); len(deletes) != 0 {
		t.Errorf("the first's guest's rules were removed: %q", deletes)
	}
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

	// AND THE EXCLUSION IS FREE FOR THE NEXT PROCESS.
	next2 := aHost(t, f, WithExclusionFile(h.owner.path))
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

			h := aHost(t, f, WithLinkProbe(c.present))
			h.OnForeignRulesRefused(func() { refused.Add(1) })

			if c.ours {
				keepFile(t, h, aGuest(), listed(t, "example.com"))
			}

			h.Prepare(t.Context())

			if err := h.Ready(); err != nil {
				t.Fatalf("not ready: %v", err)
			}

			err := h.Attach(t.Context(), reused, listed(t, "example.com"))
			deleted := strings.Contains(strings.Join(deletesIn(f), "\n"), "delete chain bridge billet_egress job_"+guestKey)

			switch {
			case c.removed && (err != nil || !deleted):
				t.Fatalf("Attach = %v, rules removed %t: want them taken off and the guest attached", err, deleted)
			case !c.removed && !errors.Is(err, errForeignRules):
				t.Fatalf("Attach = %v, want it refused for rules this node holds no record of", err)
			case !c.removed && deleted:
				t.Fatalf("rules this node cannot vouch for were removed: %q", deletesIn(f))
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
		"pid=1 state_dir=\"" + strings.Repeat("a", maxHolderRecord) + "\"\n",
	} {
		if h, err := parseHolder([]byte(bad)); err == nil {
			t.Errorf("parseHolder(%q) = %+v, want it refused", bad, h)
		}
	}
}
