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
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
	ownerDir := filepath.Join(dir, "owner")

	// THE OWNER OWNED THE TABLES LAST, and the rule's device is there, so the rule stays as the
	// fake lists it: a guest of another's the owner does not take off.
	if err := os.WriteFile(egress.HolderPath(lock), []byte("pid=1 state_dir="+strconv.Quote(ownerDir)+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	owner := egress.NewHost(ownerDir, slog.Default(), egress.WithRunner(k.run),
		egress.WithExclusionFile(lock), egress.WithLinkProbe(func(string) (bool, error) { return true, nil }),
		egress.WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
	t.Cleanup(owner.Close)
	owner.Prepare(t.Context())

	if err := owner.Ready(); err != nil {
		t.Fatalf("the owner is not ready: %v", err)
	}

	if k.holds("delete element bridge billet_egress guests") {
		t.Fatal("the owner took off the rule this test needs it to keep")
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
			// AND THE UNWIND CANNOT JUDGE IT, so only the launch's own delete can take it.
			h.mu.Lock()
			h.ownerErr = errors.New("whose the device is could not be read")
			h.mu.Unlock()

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

	// A LIST'S RECONCILIATION FINISHES THE TEARDOWN THE DESTROY LEFT, and takes the rules off
	// before it lets the lifecycle record go: the Destroy after it finds nothing to do.
	if _, err := h.p.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	if !k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatal("the reconciliation that removed the tap left its guest's rules")
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy after the reconciliation: %v", err)
	}
}

// A RENAME WHOSE ANSWER WAS LOST IS SETTLED BY THE ALIASES (#1298): one the kernel made is
// made, and a pending name another launch holds by then is never deleted.
func TestARenameWhoseAnswerWasLostIsSettledByTheAliases(t *testing.T) {
	t.Parallel()

	t.Run("the kernel renamed it", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.refuse = func(bin string, args []string) error {
			if bin == ipBinary && len(args) == 6 && args[4] == "name" {
				h.mu.Lock()
				h.devices[args[5]], h.aliases[args[5]] = h.devices[args[3]], h.aliases[args[3]]
				delete(h.devices, args[3])
				delete(h.aliases, args[3])
				h.mu.Unlock()

				return errors.New("signal: killed")
			}

			return nil
		}

		h.launch(t)

		if h.aliasOf("bt-0") != h.p.tapAliasOf(theInstance) {
			t.Fatal("the launch did not go on with the tap the kernel renamed")
		}
	})

	t.Run("the kernel renamed it, and another launch holds the pending name since", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.refuse = func(bin string, args []string) error {
			if bin == ipBinary && len(args) == 6 && args[4] == "name" {
				h.mu.Lock()
				h.devices[args[5]], h.aliases[args[5]] = h.devices[args[3]], h.aliases[args[3]]
				h.devices[args[3]], h.aliases[args[3]] = 900007, "billet:another-deployment/billet-other"
				h.mu.Unlock()

				return errors.New("signal: killed")
			}

			return nil
		}

		h.launch(t)

		if h.aliasOf("bt-0") != h.p.tapAliasOf(theInstance) {
			t.Fatal("the launch did not go on with the tap the kernel renamed")
		}

		if !h.hasDevice(config.TapPendingPrefix + "0") {
			t.Fatal("the pending name another launch holds was deleted")
		}
	})

	t.Run("another launch holds the pending name", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.refuse = func(bin string, args []string) error {
			if bin == ipBinary && len(args) == 6 && args[4] == "name" {
				h.mu.Lock()
				delete(h.devices, args[3])
				h.devices[args[3]], h.aliases[args[3]] = 900007, "billet:another-deployment/billet-other"
				h.mu.Unlock()

				return errors.New("signal: killed")
			}

			return nil
		}

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
			t.Fatal("a launch whose rename failed succeeded")
		}

		if !h.hasDevice(config.TapPendingPrefix + "0") {
			t.Fatal("a pending name another launch held was deleted")
		}
	})
}

// A NAME WHOSE WORKSPACE VETH ANOTHER NODE'S RULES HOLD IS PASSED OVER (#1297): a workspace's
// launch makes bw-<index>, so a non-owner reads that name as well as the tap's.
func TestANonOwnerPassesOverANameWhoseVethAnotherNodesRulesHold(t *testing.T) {
	t.Parallel()

	k := &egressKernel{routedGuests: `{"nftables":[{"map":{"elem":[["bw-0",{"jump":{"target":"job_` + foreignGuest +
		`"}}]]}}]}`}

	dir := t.TempDir()
	lock := filepath.Join(dir, "egress.lock")
	ownerDir := filepath.Join(dir, "owner")

	// THE OWNER OWNED THE TABLES LAST, so it takes them whatever runs.
	if err := os.WriteFile(egress.HolderPath(lock), []byte("pid=1 state_dir="+strconv.Quote(ownerDir)+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	owner := egress.NewHost(ownerDir, slog.Default(), egress.WithRunner(k.run),
		egress.WithExclusionFile(lock), egress.WithLinkProbe(func(string) (bool, error) { return true, nil }),
		egress.WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
	t.Cleanup(owner.Close)
	owner.Prepare(t.Context())

	if !owner.Owns() {
		t.Fatal("the owner does not own the tables, so this proves nothing")
	}

	host := egress.NewHost(filepath.Join(dir, "node"), slog.Default(), egress.WithRunner(k.run),
		egress.WithExclusionFile(lock), egress.WithLinkProbe(func(string) (bool, error) { return false, nil }))
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	h := newHarness(t, WithEgress(host))
	h.launch(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Tap != "bt-1" {
		t.Fatalf("the launch's tap = %q (%v), want bt-1, passing over the index whose veth another node's rules hold",
			res.Tap, err)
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

// AN nft THE HOST'S RULES ARE WRITTEN WITH HOLDS THE LOCK IT WAS HANDED UNTIL IT EXITS (#1297):
// the child inherits the descriptor itself, so its holder letting the lock go keeps a taker
// out until that child too has ended. Through execRunnerHolding, with sh as the child.
func TestTheRunnerThatHoldsHandsTheChildTheLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock, started, release := filepath.Join(dir, "lock"), filepath.Join(dir, "started"), filepath.Join(dir, "release")

	held, err := os.OpenFile(lock, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	// CLOSE-ON-EXEC FROM ITS MAKING, so no other test's child inherits it: ExtraFiles hands it
	// to the one child it is for.
	syscall.ForkLock.Lock()
	fd, err := syscall.Dup(int(held.Fd()))
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := execRunnerHolding(t.Context(), "/bin/sh", []string{"-c",
			`[ -e /dev/fd/3 ] || exit 7; : > "$1"; while [ ! -e "$2" ]; do sleep 0.05; done`, "sh", started, release},
			os.NewFile(uintptr(fd), lock))
		done <- err
	}()

	waitForFile(t, started)

	// THE HOLDER LETS IT GO; THE CHILD STILL HOLDS IT.
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	taker, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer taker.Close()

	if err := syscall.Flock(int(taker.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("a taker while the child it was handed to still ran = %v, want EWOULDBLOCK", err)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("the child: %v", err)
	}

	if err := syscall.Flock(int(taker.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the lock was still held once the child had ended: %v", err)
	}
}

// waitForFile waits, within a bound, for path to exist.
func waitForFile(t *testing.T, path string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		if _, err := os.Stat(path); err == nil {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear within 10s", path)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A RENAME REFUSED ONTO A NAME THIS JAIL'S STALE TAP HOLDS IS NOT MADE (#1298): the alias under
// the name says nothing of where the tap just made went, so it counts as made only once the
// pending name is not this jail's; and both of this jail's devices go when it fails, the
// stale one by its alias, rather than keep its name out of the pool.
func TestARenameRefusedOntoAStaleTapOfThisJailIsNotMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var once sync.Once

	h.refuse = func(bin string, args []string) error {
		if bin != ipBinary || len(args) != 6 || args[4] != "name" || args[5] != "bt-0" {
			return nil
		}

		var refused bool

		once.Do(func() {
			h.mu.Lock()
			h.devices["bt-0"], h.aliases["bt-0"] = 900011, h.p.tapAliasOf(theInstance)
			h.mu.Unlock()

			refused = true
		})

		if refused {
			return errors.New("RTNETLINK answers: File exists")
		}

		return nil
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || errors.Is(err, errTapTaken) ||
		!strings.Contains(err.Error(), "is a stale device of this jail's") {
		t.Fatalf("a launch whose rename onto a stale tap of its jail was refused = %v, want a failure that is "+
			"not a name taken: the rename never happened, and the name is this jail's", err)
	}

	if h.hasDevice(config.TapPendingPrefix + "0") {
		t.Fatal("this launch's own device under its pending name was left")
	}

	if h.hasDevice("bt-0") {
		t.Fatal("the stale tap of this jail's, proved by its alias, was left keeping its name out of the pool")
	}
}

// A NAME TAKEN WHILE THIS LAUNCH'S OWN PENDING DEVICE WOULD NOT GO IS NOT A NAME TAKEN (#1298):
// the unwind judges both names by their aliases and removes it, rather than leave a device of
// this jail's that keeps its index out of the pool.
func TestAPendingTapThatWouldNotGoAtARenameIsUnwound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var renamed, deleted sync.Once

	h.refuse = func(bin string, args []string) error {
		if bin != ipBinary {
			return nil
		}

		var err error

		switch {
		case len(args) == 6 && args[4] == "name":
			renamed.Do(func() {
				h.mu.Lock()
				h.devices[args[5]], h.aliases[args[5]] = 900013, "billet:another-deployment/billet-other"
				h.mu.Unlock()

				err = errors.New("RTNETLINK answers: File exists")
			})
		case len(args) == 4 && args[1] == "del" && args[3] == config.TapPendingPrefix+"0":
			deleted.Do(func() { err = errors.New("RTNETLINK answers: Operation not permitted") })
		}

		return err
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || errors.Is(err, errTapTaken) {
		t.Fatalf("a launch whose own pending device would not go at the rename = %v, want a failure that is not "+
			"a name taken", err)
	}

	if h.hasDevice(config.TapPendingPrefix + "0") {
		t.Fatal("this launch's own pending device, which would not go at the rename, was left by the unwind")
	}

	if !h.hasDevice("bt-0") {
		t.Fatal("the device another deployment holds under the name was deleted")
	}
}

// A PENDING NAME ANOTHER DEVICE HOLDS IS A NAME TAKEN (#1308, #1298): the kernel answers the
// tap's making with a collision (isTapTaken), and the device holding it is left alone.
func TestAPendingNameAnotherDeviceHoldsIsANameTaken(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.mu.Lock()
	h.devices[config.TapPendingPrefix+"0"] = 900000
	h.mu.Unlock()

	if _, err := h.p.Launch(t.Context(), aSpec()); !errors.Is(err, errTapTaken) {
		t.Fatalf("a launch whose pending name another device holds = %v, want errTapTaken", err)
	}

	if !h.hasDevice(config.TapPendingPrefix + "0") {
		t.Fatal("the device another holds under the pending name was deleted")
	}
}

// THE KERNEL'S REFUSAL OF A RENAME IS NEVER READ AS ONE (#1298): a stale tap of this jail's under
// the name, and a pending name gone by the time it is looked at, say the rename did not happen.
func TestARefusedRenameIsNeverReadAsMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var once sync.Once

	h.refuse = func(bin string, args []string) error {
		if bin != ipBinary || len(args) != 6 || args[4] != "name" {
			return nil
		}

		var refused bool

		once.Do(func() {
			h.mu.Lock()
			h.devices[args[5]], h.aliases[args[5]] = 900011, h.p.tapAliasOf(theInstance)
			delete(h.devices, args[3])
			delete(h.aliases, args[3])
			h.mu.Unlock()

			refused = true
		})

		if refused {
			return errors.New("RTNETLINK answers: File exists")
		}

		return nil
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil || !strings.Contains(err.Error(), "is a stale device of this jail's") {
		t.Fatalf("a launch whose rename the kernel refused = %v, want it refused at the rename: it went on as if "+
			"the rename had been made", err)
	}

	if h.hasDevice("bt-0") {
		t.Fatal("the stale tap of this jail's under the name, proved by its alias, was left by the unwind")
	}
}
