package firecracker

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/egress"
)

// egressKernel stands in for nft under a real egress.Host, and calls onScript with each
// script, which is where a test looks at what the fake host holds at that moment.
type egressKernel struct {
	mu       sync.Mutex
	scripts  []string
	refuse   func(script string) error
	onScript func(script string)
	networks []string
	// guardTable is a listing of the guard's whole table; empty, it is one with no
	// storage network, and "-" is a table that is not there.
	guardTable string
	// guests is the bridge table's guests map as nft lists it, and routedGuests the routed
	// table's; empty, each holds none.
	guests, routedGuests string
}

func (k *egressKernel) run(_ context.Context, script string, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")

	k.mu.Lock()
	defer k.mu.Unlock()

	if script != "" {
		if k.refuse != nil && !slices.Contains(args, "-c") {
			if err := k.refuse(script); err != nil {
				return nil, err
			}
		}

		if !slices.Contains(args, "-c") {
			k.scripts = append(k.scripts, script)
		}

		if k.onScript != nil {
			k.onScript(script)
		}

		return nil, nil
	}

	switch {
	// NO STORAGE NETWORK, as nft answers for a guard the role gave none.
	case strings.Contains(call, "list table inet billet_guard") && k.guardTable == "-":
		return nil, errors.New("Error: No such file or directory")
	case strings.Contains(call, "list table inet billet_guard") && k.guardTable != "":
		return []byte(k.guardTable), nil
	case strings.Contains(call, "list table inet billet_guard"):
		return []byte(`{"nftables":[{"table":{"family":"inet","name":"billet_guard"}}]}`), nil
	case strings.Contains(call, "billet_guard"):
		return []byte(`{"nftables":[{"rule":{"comment":"` + egress.GuardRuleComment + `"}}]}`), nil
	case strings.Contains(call, "list map bridge billet_egress guests") && k.guests != "":
		return []byte(k.guests), nil
	case strings.Contains(call, "list map inet billet_egress_routed guests") && k.routedGuests != "":
		return []byte(k.routedGuests), nil
	case strings.Contains(call, "list map"):
		return []byte(`{"nftables":[{"map":{"elem":[]}}]}`), nil
	case strings.Contains(call, "list counter"):
		return []byte(`{"nftables":[{"counter":{"packets":1}}]}`), nil
	case strings.Contains(call, "list set"):
		return []byte(`{"nftables":[{"set":{"elem":[]}}]}`), nil
	}

	return nil, nil
}

func (k *egressKernel) all() []string {
	k.mu.Lock()
	defer k.mu.Unlock()

	return slices.Clone(k.scripts)
}

func (k *egressKernel) holds(needle string) bool {
	return slices.ContainsFunc(k.all(), func(s string) bool { return strings.Contains(s, needle) })
}

// egressHarness is a harness whose provider holds a prepared Host on a fake kernel, with
// its gateway on loopback so the resolver really binds.
func egressHarness(t *testing.T, k *egressKernel, opts ...egress.Option) (*harness, *egress.Host) {
	t.Helper()

	// THE EXCLUSION A FILE OF ITS OWN, never the host's namespace's under /run/billet/locks,
	// and no device holding any interface.
	// THE HOST'S NETWORKS FIXED, never the machine's own, which a test's options replace.
	host := egress.NewHost(t.TempDir(), slog.Default(), append([]egress.Option{egress.WithRunner(k.run),
		egress.WithLocalAddresses(func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("10.200.0.5/24")}, nil
		}),
		egress.WithLinkRoutes(func() ([]netip.Prefix, error) { return nil, nil }),
		egress.WithExclusionFile(filepath.Join(t.TempDir(), "egress.lock")),
		egress.WithLinkProbe(func(string) (bool, error) { return false, nil }),
		egress.WithConnectionForget(func(uint32) error { return nil }),
		egress.WithGateway(func(network string) (netip.Prefix, error) {
			k.mu.Lock()
			defer k.mu.Unlock()

			k.networks = append(k.networks, network)

			return netip.MustParsePrefix("127.0.0.1/8"), nil
		})}, opts...)...)
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("not ready: %v", err)
	}

	return newHarness(t, WithEgress(host)), host
}

// launchListed launches theInstance under a list, against a fake VMM, as h.launch does
// with no policy; onJailer sees the moment the jailer runs.
func launchListed(t *testing.T, h *harness, onJailer func(id string)) {
	t.Helper()

	h.mu.Lock()
	h.onJailer = func(id string) {
		if onJailer != nil {
			onJailer(id)
		}

		h.serveVMM(t, id)
	}
	h.mu.Unlock()

	spec := aSpec()
	spec.Egress = aList(t)

	if _, err := h.p.Launch(t.Context(), spec); err != nil {
		t.Fatalf("Launch: %v", err)
	}
}

func aList(t *testing.T) *egress.Policy {
	t.Helper()

	p, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// THE TAP IS MADE, DOWN AND ON NO BRIDGE, BEFORE ITS RULES, AND BRIDGED ONLY AFTER (#1308):
// a name another's live device holds is refused before any rule goes on it, and there is
// still no moment at which the guest's interface is on the bridge, or its VMM runs,
// without its rules. The mutations this holds against: rules before the tap, a bridge
// before the rules, a VMM before the rules, and a tap not named as its jail's.
func TestATapIsMadeBeforeItsRulesAndBridgedOnlyAfter(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, _ := egressHarness(t, k)

	var (
		sawRules            bool
		rulesBeforeTap      bool
		rulesBeforeBridge   bool
		rulesBeforeUp       bool
		rulesBeforeVMM      bool
		aliasBeforeRules    bool
		aliasedBeforeRename bool
		tap                 string
	)

	k.onScript = func(script string) {
		if strings.Contains(script, "add chain bridge billet_egress job_"+theInstance) && !sawRules {
			sawRules = true
			aliasBeforeRules = h.aliasOf(tap) == h.p.tapAliasOf(theInstance)
		}
	}

	h.refuse = func(_ string, args []string) error {
		switch {
		case slices.Contains(args, "tuntap"):
			rulesBeforeTap = sawRules
		// THE NAME IT IS GIVEN once its alias is on it, made under its pending one: never a
		// device under a guest's name without its jail's alias.
		case len(args) == 6 && args[4] == "name":
			rulesBeforeTap = rulesBeforeTap || sawRules
			tap = args[5]
			aliasedBeforeRename = h.aliasOf(args[3]) == h.p.tapAliasOf(theInstance)
		case slices.Contains(args, "master"):
			rulesBeforeBridge = sawRules
		case slices.Contains(args, "up") && slices.Contains(args, tap):
			rulesBeforeUp = sawRules
		}

		return nil
	}

	launchListed(t, h, func(string) { rulesBeforeVMM = sawRules })

	// ON THE TAP THE GUEST GOT, AND THE GATEWAY OF ITS BRIDGE: rules on any other name
	// install cleanly and filter nothing.
	if want := `guests { "` + tap + `" : jump job_` + theInstance; tap == "" || !k.holds(want) {
		t.Errorf("no rule binds the guest's tap %q: %q", tap, k.all())
	}

	if want := h.p.bridgeFor(aSpec().Trust); !slices.Equal(k.networks, []string{want}) {
		t.Errorf("the gateway was read from %q, want the guest's bridge %q", k.networks, want)
	}

	if rulesBeforeTap {
		t.Error("the guest's rules went on its name before its tap was made")
	}

	if !aliasBeforeRules || !aliasedBeforeRename {
		t.Errorf("the tap was named as its jail's before its rename %t, before its rules %t", aliasedBeforeRename,
			aliasBeforeRules)
	}

	if !rulesBeforeBridge || !rulesBeforeUp {
		t.Fatalf("the tap was bridged (%t) or raised (%t) before the guest's rules", !rulesBeforeBridge,
			!rulesBeforeUp)
	}

	if !rulesBeforeVMM {
		t.Fatal("the jailer ran before the guest's rules were in")
	}
}

// A LIST THAT CANNOT BE APPLIED REFUSES THE LAUNCH, NEVER RUNS THE JOB OPEN: the tap made
// for it is never bridged, no VMM starts, and nothing is left behind, its tap and its name
// among them.
func TestAListThatCannotBeInstalledRefusesTheLaunch(t *testing.T) {
	t.Parallel()

	k := &egressKernel{refuse: func(script string) error {
		if strings.Contains(script, "add chain bridge billet_egress job_") {
			return errors.New("Error: Could not process rule: Device or resource busy")
		}

		return nil
	}}
	h, _ := egressHarness(t, k)

	spec := aSpec()
	spec.Egress = aList(t)

	_, err := h.p.Launch(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "install the rules") {
		t.Fatalf("Launch = %v, want the rules named", err)
	}

	for _, run := range h.commands() {
		if run.bin == ipBinary && slices.Contains(run.args, "master") {
			t.Fatal("a tap was bridged for a guest that cannot have its rules")
		}

		if strings.Contains(run.bin, "jailer") {
			t.Fatal("a VMM was started for a guest that cannot have its rules")
		}
	}

	if h.hasDevice(tapPrefix + "0") {
		t.Error("a refused launch left the tap it made")
	}

	if _, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), tapPrefix+"0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused launch kept the name of the tap it deleted: %v", err)
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused launch left its jail: %v", err)
	}

	if got := h.disk.discards(); len(got) != 1 {
		t.Errorf("a refused launch did not discard its root disk: %v", got)
	}
}

// A LIST THAT CANNOT BE APPLIED IS REFUSED AHEAD OF EVERYTHING ELSE, even when the caller
// never asked first: a provider built with no host, and a host not ready.
func TestAListIsRefusedWhereThereIsNoWayToApplyIt(t *testing.T) {
	t.Parallel()

	spec := aSpec()
	spec.Egress = aList(t)

	h := newHarness(t)

	if err := h.p.EgressReady(); !errors.Is(err, egress.ErrNotReady) {
		t.Fatalf("EgressReady with no host = %v", err)
	}

	if _, err := h.p.Launch(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "cannot be applied") {
		t.Fatalf("Launch with no host = %v", err)
	}

	if got := h.disk.clonedFrom(); got != "" {
		t.Fatalf("cloned %q for a guest that was refused", got)
	}

	unprepared := newHarness(t, WithEgress(egress.NewHost(t.TempDir(), slog.Default())))

	if _, err := unprepared.p.Launch(t.Context(), spec); !errors.Is(err, egress.ErrNotReady) {
		t.Fatalf("Launch on a host not prepared = %v", err)
	}
}

// AN OPEN GUEST ON A PROVIDER WITH NO HOST IS AS IT ALWAYS WAS: h.launch fails the test if
// its launch does.
func TestAGuestWithNoListNeedsNoHost(t *testing.T) {
	t.Parallel()

	newHarness(t).launch(t)
}

// A DESTROY TAKES THE RULES OFF WHILE IT STILL HOLDS THE LEASE: once it lets go, a launch of
// this name can have rules of its own, and a detach after that would take those and run its
// guest open. The jail is what the destroy removes last, so seeing it at the detach shows it
// came ahead of that.
func TestADestroyTakesTheRulesOffBeforeItLetsTheLeaseGo(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, _ := egressHarness(t, k)

	launchListed(t, h, nil)

	var jailAtDetach bool

	k.onScript = func(script string) {
		if strings.Contains(script, "delete chain bridge billet_egress job_"+theInstance) {
			_, err := os.Stat(h.p.jailFor(theInstance).dir())
			jailAtDetach = err == nil
		}
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if !jailAtDetach {
		t.Fatal("the rules came off after the destroy had finished with the lease")
	}
}

// RULES COME OFF ONLY ON PROOF THE GUEST IS GONE: a Destroy that could not stop it leaves
// it closed, and the one that does stop it removes them.
func TestAGuestsRulesComeOffOnlyOnceItIsProvedGone(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, host := egressHarness(t, k)

	launchListed(t, h, nil)

	j := h.p.jailFor(theInstance)

	good, err := os.ReadFile(j.pidFile())
	if err != nil {
		t.Fatalf("read the pid file: %v", err)
	}

	if err := os.WriteFile(j.pidFile(), []byte("not a number"), 0o600); err != nil {
		t.Fatalf("stage a corrupt pid file: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy proceeded although it could not tell whether the VMM was running")
	}

	if k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatal("a guest that may still be running lost its rules, and would run open")
	}

	if _, ok := host.Take(theInstance); ok {
		t.Fatal("a guest that may still be running had a final record")
	}

	if err := os.WriteFile(j.pidFile(), good, 0o600); err != nil {
		t.Fatalf("restore the pid file: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if !k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatalf("a destroyed guest kept its rules: %q", k.all())
	}

	rec, ok := host.Take(theInstance)
	if !ok || !rec.Listed {
		t.Fatalf("record = %+v, %v", rec, ok)
	}
}

// A LAUNCH THAT FAILS AFTER ITS RULES WENT IN TAKES THEM OFF, AND ITS RECORD WITH THEM:
// no report is owed for a guest that never ran, and its name goes back into the pool.
func TestAFailedLaunchTakesItsRulesOff(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, host := egressHarness(t, k)
	h.jailerErr = errors.New("jailer refused")

	spec := aSpec()
	spec.Egress = aList(t)

	if _, err := h.p.Launch(t.Context(), spec); err == nil {
		t.Fatal("Launch reported success although the jailer failed")
	}

	if !k.holds("add chain bridge billet_egress job_" + theInstance) {
		t.Fatal("this stages nothing: no rules went in")
	}

	if !k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatalf("a failed launch left its rules: %q", k.all())
	}

	if _, ok := host.Take(theInstance); ok {
		t.Fatal("a guest that never ran has a record to report")
	}
}

// A LAUNCH THE UNWIND COULD NOT FINISH KEEPS ITS RULES, and the Destroy that does finish it
// takes them: an unwind that failed has not said what is left, so nothing here reads its
// failure as proof.
func TestALaunchThatCouldNotUnwindKeepsItsRules(t *testing.T) {
	t.Parallel()

	k := &egressKernel{}
	h, _ := egressHarness(t, k)
	h.jailerErr = errors.New("jailer refused")
	h.disk.discardErr = errors.New("and the disk could not be discarded")

	spec := aSpec()
	spec.Egress = aList(t)

	if _, err := h.p.Launch(t.Context(), spec); err == nil {
		t.Fatal("Launch reported success although the jailer failed")
	}

	if !k.holds("add chain bridge billet_egress job_" + theInstance) {
		t.Fatal("this stages nothing: no rules went in")
	}

	if k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatalf("rules came off a guest nothing has proved gone: %q", k.all())
	}

	h.disk.discardErr = nil

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if !k.holds("delete chain bridge billet_egress job_" + theInstance) {
		t.Fatalf("the destroy that finished the job left its rules: %q", k.all())
	}
}
