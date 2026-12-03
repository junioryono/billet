package firecracker

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// foreignGuest is a guest of another process's whose rules the tables hold on bt-0.
const foreignGuest = "billet-fedcba9876543210"

// ownerOfForeignRules is an egress host that owns tables holding foreignGuest's rules on
// bt-0, with present answering whether a device holds a name, and the kernel it runs on.
func ownerOfForeignRules(t *testing.T, present func(string) (bool, error)) (*egress.Host, *egressKernel) {
	t.Helper()

	k := &egressKernel{guests: `{"nftables":[{"map":{"elem":[["bt-0",{"jump":{"target":"job_` + foreignGuest +
		`"}}]]}}]}`}

	dir := t.TempDir()
	stateDir, lock := filepath.Join(dir, "egress"), filepath.Join(dir, "egress.lock")

	// THIS NODE OWNED THE TABLES LAST, so it owns them now, the other's guest running.
	if err := os.WriteFile(egress.HolderPath(lock), []byte("pid=1 state_dir="+strconv.Quote(stateDir)+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	host := egress.NewHost(stateDir, slog.Default(), egress.WithRunner(k.run), egress.WithExclusionFile(lock),
		egress.WithLinkProbe(present), egress.WithConnectionForget(func(uint32) error { return nil }),
		egress.WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("not ready: %v", err)
	}

	return host, k
}

// A NAME ANOTHER'S LIVE DEVICE HOLDS IS REFUSED BEFORE ANY RULE GOES ON IT, AND THE NEXT
// LAUNCH TAKES THE NEXT NAME (#1308): the tap is made first, exclusively, so the device and
// the rules on its name are left as they are, even when the device's uid is this node's
// first jail uid, as another deployment's on the same default range has; and the name stays
// claimed while the device is there, so the next launch draws bt-1 rather than meet it
// again.
func TestALaunchOnANameAnotherDeviceHoldsTouchesNothingAndTheNextTakesTheNextName(t *testing.T) {
	t.Parallel()

	host, k := ownerOfForeignRules(t, func(iface string) (bool, error) { return iface == "bt-0", nil })

	h := newHarness(t, WithEgress(host))
	h.putDevice("bt-0", 900000)

	before := len(k.all())

	_, err := h.p.Launch(t.Context(), aSpec())
	if !errors.Is(err, errTapTaken) {
		t.Fatalf("Launch = %v, want the name refused as taken", err)
	}

	assertNoTapDeleted(t, h)

	if !h.hasDevice("bt-0") {
		t.Error("a launch refused for another's device removed it")
	}

	for _, script := range k.all()[before:] {
		if strings.Contains(script, "bt-0") {
			t.Fatalf("a launch refused for another's device changed the rules on its name:\n%s", script)
		}
	}

	if !claimExists(t, filepath.Join(h.p.claimsDir("taps"), "bt-0")) {
		t.Fatal("the name another's device holds went back to the pool")
	}

	// THE NEXT LAUNCH, its jail gone, takes the next name.
	other := aSpec()
	other.Name = "billet-00000000000000000000000000000001"

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Launch(t.Context(), other); err != nil {
		t.Fatalf("the next launch: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(other.Name))
	if err != nil || res.Tap != "bt-1" {
		t.Fatalf("the next launch's tap = %q (%v), want bt-1", res.Tap, err)
	}
}

// RULES ANOTHER PROCESS LEFT ON A NAME COME OFF ONCE THIS LAUNCH HAS MADE ITS TAP UNDER IT
// (#1308): a made tap proves no other device held the name, which is the one permission to
// clear them at an attach, whatever a listing of devices said a moment before.
func TestRulesOnANameThisLaunchMadeItsTapUnderComeOff(t *testing.T) {
	t.Parallel()

	host, k := ownerOfForeignRules(t, func(string) (bool, error) { return true, nil })

	h := newHarness(t, WithEgress(host))
	launchListed(t, h, nil)

	for _, want := range []string{
		`delete element bridge billet_egress guests { "bt-0" }`, "delete chain bridge billet_egress job_" + foreignGuest,
	} {
		if !k.holds(want) {
			t.Errorf("the rules another process left on the made tap's name did not come off: no %q in %q", want,
				k.all())
		}
	}

	if !slices.ContainsFunc(k.all(), func(s string) bool { return strings.Contains(s, "job_"+theInstance) }) {
		t.Error("the launch's own rules did not go on")
	}
}

// A NODE THAT DOES NOT OWN THE EGRESS TABLES PASSES OVER A NAME THEY CARRY RULES FOR
// (#1297): its launch would be refused there, and the next would draw the name again until
// the tables' owner swept them, so the claim moves on to the next name, and the passed-over
// one goes back to the pool.
func TestANonOwnerPassesOverANameAnotherNodesRulesHold(t *testing.T) {
	t.Parallel()

	k := &egressKernel{guests: `{"nftables":[{"map":{"elem":[["bt-0",{"jump":{"target":"job_` + foreignGuest +
		`"}}]]}}]}`}

	dir := t.TempDir()
	lock := filepath.Join(dir, "egress.lock")

	owner := egress.NewHost(filepath.Join(dir, "owner"), slog.Default(), egress.WithRunner(k.run),
		egress.WithExclusionFile(lock), egress.WithLinkProbe(func(string) (bool, error) { return false, nil }),
		egress.WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
	t.Cleanup(owner.Close)
	owner.Prepare(t.Context())

	if err := owner.Ready(); err != nil {
		t.Fatalf("the owner is not ready: %v", err)
	}

	host := egress.NewHost(filepath.Join(dir, "node"), slog.Default(), egress.WithRunner(k.run),
		egress.WithExclusionFile(lock), egress.WithLinkProbe(func(string) (bool, error) { return false, nil }))
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if host.Owns() {
		t.Fatal("a second node owns the tables")
	}

	h := newHarness(t, WithEgress(host))
	h.launch(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Tap != "bt-1" {
		t.Fatalf("the launch's tap = %q (%v), want bt-1, passing over the name another node's rules hold", res.Tap,
			err)
	}

	if claimExists(t, filepath.Join(h.p.claimsDir("taps"), "bt-0")) {
		t.Error("the passed-over name was kept claimed")
	}
}

// A TAP THAT COULD NOT BE NAMED AS ITS JAIL'S IS DELETED AT ONCE (#1298): nothing but this
// launch can hold its name while it exists, so the device it just made goes, and the
// launch fails before any rule or bridge touches it.
func TestATapThatCouldNotBeNamedIsDeletedAtOnce(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.refuse = func(bin string, args []string) error {
		if bin == ipBinary && slices.Contains(args, "alias") {
			return errors.New("RTNETLINK answers: Operation not permitted")
		}

		return nil
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "name the network device") {
		t.Fatalf("Launch = %v, want the naming refused", err)
	}

	for _, name := range []string{"bt-0", config.TapPendingPrefix + "0"} {
		if h.hasDevice(name) {
			t.Errorf("the tap that could not be named was left as %s", name)
		}
	}

	if !slices.ContainsFunc(h.commands(), func(run recordedRun) bool {
		return run.bin == ipBinary && slices.Contains(run.args, "tuntap")
	}) {
		t.Fatal("the launch never made its tap, so this proves nothing")
	}

	for _, run := range h.commands() {
		if run.bin == ipBinary && slices.Contains(run.args, "master") {
			t.Fatal("a tap that could not be named was bridged")
		}
	}
}

// WHAT THE KERNEL ANSWERS FOR A TAKEN TAP NAME IS A COLLISION (measured on kernel 7.0 with
// iproute2 6.1.0, 2026-12-03), and a busy device elsewhere is not.
func TestATakenTapNameIsReadAsTheKernelWordsIt(t *testing.T) {
	t.Parallel()

	for msg, taken := range map[string]bool{
		"ioctl(TUNSETIFF): Device or resource busy":    true,
		"RTNETLINK answers: File exists":               true,
		"RTNETLINK answers: Device or resource busy":   false,
		"ioctl(TUNSETIFF): Operation not permitted":    false,
		"open /dev/net/tun: No such file or directory": false,
	} {
		if got := isTapTaken(errors.New(msg)); got != taken {
			t.Errorf("isTapTaken(%q) = %t, want %t", msg, got, taken)
		}
	}
}

// A TAP THAT WOULD NOT GO KEEPS ITS GUEST'S RULES (#1308): a device that stays is still on its
// bridge, and taking its rules off would leave whatever reaches it there open; the Destroy
// that removes it takes them.
func TestATapThatWouldNotGoKeepsItsGuestsRules(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, _ := egressHarness(t, k)
	launchListed(t, h, nil)

	k.mu.Lock()
	k.guests = `{"nftables":[{"map":{"elem":[["bt-0",{"jump":{"target":"job_` + theInstance + `"}}]]}}]}`
	k.mu.Unlock()

	h.refuse = func(bin string, args []string) error {
		if bin == ipBinary && slices.Contains(args, "del") {
			return errors.New("RTNETLINK answers: Device or resource busy")
		}

		return nil
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy succeeded although the tap would not go")
	}

	if k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatal("the rules of a guest whose tap is still on the host were taken off")
	}

	h.refuse = nil

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy that removes the tap: %v", err)
	}

	if !k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatal("the Destroy that removed the tap left its guest's rules")
	}
}

// THE HOST'S OWN RULES ARE WRITTEN HOLDING THE EGRESS EXCLUSION (#1297): the nft that loads
// them inherits a descriptor of it, so one a killed node had started cannot commit after a
// successor took the namespace; a node that does not hold it writes nothing.
func TestTheHostsRulesAreWrittenHoldingTheEgressExclusion(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, host := egressHarness(t, k)

	var handed atomic.Int32

	h.p.runHolding = func(_ context.Context, _ string, _ []string, held *os.File) ([]byte, error) {
		if held != nil {
			handed.Add(1)
			_ = held.Close()
		}

		return nil, nil
	}

	if err := h.p.applyRules(t.Context(), filepath.Join(t.TempDir(), "rules-"), "table inet t {}\n", nil); err != nil {
		t.Fatal(err)
	}

	if handed.Load() != 1 {
		t.Fatalf("the host's rules were written handing the exclusion to %d nft runs, want 1", handed.Load())
	}

	host.Close()

	if err := h.p.applyRules(t.Context(), filepath.Join(t.TempDir(), "rules-"), "table inet t {}\n", nil); err == nil {
		t.Fatal("a node that no longer holds the exclusion wrote the host's rules")
	}

	if handed.Load() != 1 {
		t.Fatal("a node that no longer holds the exclusion ran nft on the host's tables")
	}
}
