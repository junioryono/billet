package realsandbox

import (
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/importcheck"
)

// NOTHING OUTSIDE A TEST IMPORTS THIS PACKAGE: it makes namespaces, links and tables on
// the host it runs on, which no production path may reach.
func TestNothingOutsideATestImportsThisPackage(t *testing.T) {
	t.Parallel()

	if importers := importcheck.ProductionImporters(t, "github.com/junioryono/billet/internal/realsandbox"); len(importers) > 0 {
		t.Fatalf("the real tests' sandbox is imported by production code: %v", importers)
	}
}

// THE INNER RUN IS EXACTLY THE OUTER TEST: its pattern matches that test's name at every
// level and no other, whatever its name holds.
func TestTheInnerRunIsExactlyTheOuterTest(t *testing.T) {
	t.Parallel()

	for name, others := range map[string][]string{
		"TestRealFirecrackerRunsABrowserSession": {"TestRealFirecrackerRunsABrowserSessionThroughTheEdge", "XTestRealFirecrackerRunsABrowserSession"},
		"TestA/session_1":                        {"TestA/session_10", "TestAB/session_1"},
		"TestReal(1).x+y":                        {"TestReal11xxy"},
	} {
		pattern := runPattern(name)

		levels := regexp.MustCompile(`/`).Split(pattern, -1)
		names := regexp.MustCompile(`/`).Split(name, -1)

		for i, level := range levels {
			if !regexp.MustCompile(level).MatchString(names[i]) {
				t.Errorf("the pattern %q does not match %q at level %d", pattern, name, i)
			}
		}

		for _, other := range others {
			otherNames := regexp.MustCompile(`/`).Split(other, -1)
			matched := len(otherNames) >= len(levels)

			for i := 0; matched && i < len(levels); i++ {
				matched = regexp.MustCompile(levels[i]).MatchString(otherNames[i])
			}

			if matched {
				t.Errorf("the pattern %q for %q also runs %q", pattern, name, other)
			}
		}
	}
}

// A SANDBOX FOR A COMMAND OF ONE'S OWN (a live test of another package, run under
// `ip netns exec`): made, said, and removed when this is interrupted. Opt-in, as root:
// BILLET_TEST_SANDBOX_HOLD=1.
func TestHoldASandbox(t *testing.T) {
	if os.Getenv("BILLET_TEST_SANDBOX_HOLD") != "1" {
		t.Skip("set BILLET_TEST_SANDBOX_HOLD=1, as root, to hold a sandbox until interrupted")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	s := Build(t)

	// FOR A COMMAND OF ONE'S OWN, never a test that enters: one of those builds a sandbox of its
	// own, and refuses this one, whose guard it would drop and replace. Started through the
	// sandbox's setup, so a namespace it names goes with it.
	fmt.Printf("%s=%s\n%s=%s\n%s=%s\n%s=%s\n%s=%d\n", EnvName, s.Name, EnvBridge, s.Bridge, EnvRBD, s.RBD,
		EnvChrootBase, s.ChrootBase, EnvJailUIDMin, s.JailUIDMin)
	fmt.Printf("run a command as: ip netns exec %s sh -c '%s' sh %s <command>\n", s.Name, innerSetup, s.Name)

	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	<-ctx.Done()
}

// A REAL TEST THAT REACHES NO ENTER IS NAMED, through any chain of the package's own
// helpers, and so is every function that enters in any shape but the one that holds: a
// statement of its own body, `x, ok := enter(t)`, followed at once by `if !ok { return }`,
// with nothing before it that changes the host, directly or through a helper, and nothing
// after it that enters again. The well-formed chain is named by nothing.
func TestUnsandboxedNamesEveryRealTestThatCouldRunBesideANode(t *testing.T) {
	t.Parallel()

	src := `package x

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/realsandbox"
	"example.test/hooks"
)

func requireHost(t *testing.T) (Sandbox, bool) {
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}
	s, ok := realsandbox.Enter(t)
	if !ok {
		return s, false
	}
	return s, true
}
func requireBrowser(t *testing.T) (Sandbox, string, bool) {
	s, ok := requireHost(t)
	if !ok {
		return s, "", false
	}
	return s, "pool", true
}
func TestRealInSandbox(t *testing.T) {
	_, _, ok := requireBrowser(t)
	if !ok {
		return
	}
}
func TestRealBeside(t *testing.T) { requireOther(t) }
func requireOther(t *testing.T) {}
func TestNotReal(t *testing.T) {}

func TestRealNoReturn(t *testing.T) {
	_, ok := requireHost(t)
	_ = ok
}
func TestRealIgnoresTheBoolean(t *testing.T) {
	s, _ := requireHost(t)
	_ = s
}
func TestRealBareCall(t *testing.T) {
	requireHost(t)
}
func TestRealOnABranch(t *testing.T) {
	if os.Getenv("X") != "" {
		_, ok := requireHost(t)
		if !ok {
			return
		}
	}
}
func TestRealWithAnElse(t *testing.T) {
	_, ok := requireHost(t)
	if !ok {
		return
	} else {
		t.Log("inside")
	}
}
func TestRealSetupBefore(t *testing.T) {
	_ = os.MkdirAll("/srv/billet-x", 0o700)
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func makeSomething() { _ = exec.Command("ip", "link", "add", "x").Run() }
func TestRealSetupThroughAHelper(t *testing.T) {
	makeSomething()
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealEntersTwice(t *testing.T) {
	_, ok := requireHost(t)
	if !ok {
		return
	}
	_, again := requireHost(t)
	_ = again
}
func TestRealSyscallBefore(t *testing.T) {
	_ = syscall.Mount("x", "/mnt", "tmpfs", 0, "")
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealOneStatement(t *testing.T) {
	if _, ok := requireHost(t); !ok {
		return
	}
}
func TestRealOneStatementWithAnElse(t *testing.T) {
	if _, ok := requireHost(t); !ok {
		return
	} else {
		t.Log("inside")
	}
}
func TestRealThroughAHook(t *testing.T) {
	_, ok := RealSandbox(t)
	if !ok {
		return
	}
}
func TestRealHookNoReturn(t *testing.T) {
	RealSandbox(t)
}
func TestRealReadsBefore(t *testing.T) {
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no kvm: %v", err)
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	dir := t.TempDir()
	_ = dir
	if skipUnlessSet(t) {
		return
	}
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func skipUnlessSet(t *testing.T) bool {
	t.Helper()
	return os.Getenv("X") == ""
}
func requireTrue(t *testing.T) (Sandbox, bool) {
	s, ok := realsandbox.Enter(t)
	if !ok {
		return s, true
	}
	return s, true
}
func TestRealHelperReturnsTrue(t *testing.T) {
	_, ok := requireTrue(t)
	if !ok {
		return
	}
}
func requireDrops(t *testing.T) (Sandbox, bool) {
	s, ok := realsandbox.Enter(t)
	if !ok {
		dropTables(t)
		return s, false
	}
	return s, true
}
func dropTables(t *testing.T) {}
func TestRealHelperDrops(t *testing.T) {
	_, ok := requireDrops(t)
	if !ok {
		return
	}
}
func requireCallInReturn(t *testing.T) (Sandbox, bool) {
	s, ok := realsandbox.Enter(t)
	if !ok {
		return makeSandbox(t), false
	}
	return s, true
}
func makeSandbox(t *testing.T) Sandbox { return Sandbox{} }
func TestRealHelperCallsInItsReturn(t *testing.T) {
	_, ok := requireCallInReturn(t)
	if !ok {
		return
	}
}
func requireNoBool(t *testing.T) any {
	_, ok := realsandbox.Enter(t)
	if !ok {
		return false
	}
	return nil
}
func TestRealHelperWithNoBool(t *testing.T) {
	_ = requireNoBool(t)
}
func TestRealCleanupBefore(t *testing.T) {
	t.Cleanup(func() {})
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealDeferBefore(t *testing.T) {
	defer makeSomething()
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealGoBefore(t *testing.T) {
	go makeSomething()
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealParallelBefore(t *testing.T) {
	t.Parallel()
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func requireWith(t *testing.T, bridge string) (Sandbox, bool) {
	s, ok := realsandbox.Enter(t)
	if !ok {
		return s, false
	}
	return s, true
}
func TestRealArgumentToTheEntry(t *testing.T) {
	_, ok := requireWith(t, newBridge(t))
	if !ok {
		return
	}
}
func newBridge(t *testing.T) string { return "" }
func requireCached(t *testing.T, cached bool) (Sandbox, bool) {
	if cached {
		return Sandbox{}, true
	}
	s, ok := realsandbox.Enter(t)
	if !ok {
		return s, false
	}
	return s, true
}
func requireLast(t *testing.T) {
	var ok bool
	_, ok = realsandbox.Enter(t)
}
type harness struct{}

func (harness) enter(t *testing.T) {
	_, _ = realsandbox.Enter(t)
}

var enterLater = func(t *testing.T) { _, _ = realsandbox.Enter(t) }

func (harness) enterThroughAHelper(t *testing.T) {
	_, _ = requireHost(t)
}

var enterLaterThroughAHelper = func(t *testing.T) { _, _ = requireHost(t) }

type other struct{}

// AN ENTERING METHOD AND A QUIET ONE OF THE SAME NAME, the quiet one after.
func (harness) setup(t *testing.T) { _, _ = requireHost(t) }
func (other) setup(t *testing.T)   {}

var enterAsAValue = realsandbox.Enter

func takesAWayIn(t *testing.T) {
	e := requireHost
	_, _ = e(t)
}

var RealSandbox func(t *testing.T) (Sandbox, bool)

func copiesTheHook(t *testing.T) {
	run := RealSandbox
	_, _ = run(t)
}
func copiesTheHookThroughItsPackage(t *testing.T) {
	run := hooks.RealSandbox
	_, _ = run(t)
}
func notEntering(t *testing.T) (Sandbox, bool) { return Sandbox{}, true }
func init()                                    { RealSandbox = notEntering }
func twoHooks() (func(*testing.T) string, func(*testing.T) (Sandbox, bool)) {
	return nil, nil
}
func wireByTuple() {
	var other func(*testing.T) string
	other, RealSandbox = twoHooks()
	_ = other
}
func TestRealShadowsTheHook(t *testing.T) {
	var RealSandbox = notEntering
	_, ok := RealSandbox(t)
	if !ok {
		return
	}
}
func TestRealShadowsAHelper(t *testing.T) {
	requireHost := func(t *testing.T) (Sandbox, bool) { return Sandbox{}, true }
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealShadowsAHelperByVar(t *testing.T) {
	var requireHost = func(t *testing.T) (Sandbox, bool) { return Sandbox{}, true }
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func callsTheHookThroughItsPackage(t *testing.T) {
	hooks.RealSandbox(t)
}

type fakeHooks struct{}

func (fakeHooks) RealSandbox(t *testing.T) (Sandbox, bool) { return Sandbox{}, true }
func TestRealThroughAFakeHook(t *testing.T) {
	var h fakeHooks
	_, ok := h.RealSandbox(t)
	if !ok {
		return
	}
}

type wrapper struct{}

func wrap(f any) wrapper          { return wrapper{} }
func (wrapper) run(t *testing.T) {}
func nestsAWayIn(t *testing.T)    { wrap(requireHost).run(t) }

func TestRealGotoOverTheEntry(t *testing.T) {
	if os.Getenv("X") != "" {
		goto body
	}
	if _, ok := requireHost(t); !ok {
		return
	}
body:
	t.Log("beside the node")
}

var slots = map[string]Sandbox{}

func nextSlot(t *testing.T) string { return "" }
func TestRealIndexedEntry(t *testing.T) {
	var ok bool
	slots[nextSlot(t)], ok = requireHost(t)
	if !ok {
		return
	}
}
type fakeHost struct{}

func TestRealMethodOnlyBefore(t *testing.T) {
	var h fakeHost
	h.Prepare(t.Context())
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
func TestRealMethodBefore(t *testing.T) {
	h := NewHost()
	h.Prepare(t.Context())
	_, ok := requireHost(t)
	if !ok {
		return
	}
}
`

	dir := t.TempDir()
	if err := os.WriteFile(dir+"/x_test.go", []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	aliased := "package x\n\nimport rs `github.com/junioryono/billet/internal/realsandbox`\n\nvar _ = rs.Sandbox{}\n"
	if err := os.WriteFile(dir+"/y_test.go", []byte(aliased), 0o600); err != nil {
		t.Fatal(err)
	}

	// A HOOK DECLARED WITH A VALUE, in the external test package: one that does not enter, and a
	// tuple's share.
	declared := "package x_test\n\nvar RealSandbox = notEntering\n\nvar a, RealSandbox = twoHooks()\n"
	if err := os.WriteFile(dir+"/z_test.go", []byte(declared), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Unsandboxed(dir, "TestReal", "RealSandbox")
	if err != nil {
		t.Fatal(err)
	}

	named := map[string]string{}
	for _, finding := range got {
		name, why, _ := strings.Cut(finding, ": ")
		named[name] = why
	}

	for name, want := range map[string]string{
		"TestRealBeside":                 "reaches no realsandbox.Enter",
		"TestRealNoReturn":               "does not return false at once",
		"TestRealIgnoresTheBoolean":      "other than as `x, ok := enter(t)`",
		"TestRealBareCall":               "other than as `x, ok := enter(t)`",
		"TestRealOnABranch":              "enters inside a branch, a loop or a closure",
		"TestRealWithAnElse":             "does not return false at once",
		"TestRealSetupBefore":            "calls os.MkdirAll at line",
		"TestRealSetupThroughAHelper":    "calls makeSomething at line",
		"TestRealEntersTwice":            "enters again",
		"TestRealSyscallBefore":          "calls syscall.Mount at line",
		"TestRealOneStatementWithAnElse": "does not return false at once",
		"TestRealHookNoReturn":           "other than as `x, ok := enter(t)`",
		"requireTrue":                    "does not return false at once",
		"requireDrops":                   "does not return false at once",
		"requireCallInReturn":            "does not return false at once",
		"requireNoBool":                  "does not return false at once",
		"TestRealMethodBefore":           "calls NewHost at line",
		"TestRealMethodOnlyBefore":       "calls h.Prepare at line",
		"TestRealHelperWithNoBool":       "other than as `x, ok := enter(t)`",
		"callsTheHookThroughItsPackage":  "other than as `x, ok := enter(t)`",
		"TestRealThroughAFakeHook":       "reaches no realsandbox.Enter",
		"TestRealCleanupBefore":          "calls t.Cleanup at line",
		"TestRealDeferBefore":            "calls makeSomething at line",
		"TestRealGoBefore":               "calls makeSomething at line",
		"TestRealParallelBefore":         "calls t.Parallel at line",
		"TestRealArgumentToTheEntry":     "other than as `x, ok := enter(t)`",
		"requireCached":                  "returns at line",
		"requireLast":                    "does not return false at once",

		"TestRealGotoOverTheEntry": "uses a goto or a label",
		"TestRealIndexedEntry":     "other than as `x, ok := enter(t)`",
	} {
		if why, ok := named[name]; !ok || !strings.Contains(why, want) {
			t.Errorf("Unsandboxed says of %s %q, want it named with %q", name, why, want)
		}

		delete(named, name)
	}

	// EACH METHOD AND PACKAGE-LEVEL VALUE THAT ENTERS, directly or through a helper, is named by
	// where it is declared, and a way in taken as a value by where it is taken.
	counts := map[string]int{}

	for name, why := range named {
		for _, kind := range []string{"package-level declaration enters", "the method enter enters",
			"the method enterThroughAHelper enters", "the method setup enters", "takes realsandbox.Enter as a value",
			"takes requireHost as a value", "takes RealSandbox as a value", "assigns to a hook something not known",
			"imports realsandbox as rs", "shadowing a way in", "the method RealSandbox has a hook's name"} {
			if strings.Contains(why, kind) {
				counts[kind]++

				delete(named, name)
			}
		}
	}

	for kind, want := range map[string]int{
		"package-level declaration enters": 2, "the method enter enters": 1, "the method enterThroughAHelper enters": 1,
		"the method setup enters": 1, "takes realsandbox.Enter as a value": 1, "takes requireHost as a value": 3,
		"takes RealSandbox as a value": 2, "assigns to a hook something not known": 4, "the method RealSandbox has a hook's name": 1, "imports realsandbox as rs": 1,
		"shadowing a way in": 2,
	} {
		if counts[kind] != want {
			t.Errorf("Unsandboxed named %q %d times, want %d", kind, counts[kind], want)
		}
	}

	// AND NOTHING ELSE: the well-formed chain, its helpers, a test that is not real and one that
	// only reads before it enters are not named.
	if len(named) != 0 {
		t.Errorf("Unsandboxed also named %v", named)
	}
}

// THE INNER RUN SELECTS WHAT THE OUTER RUN SELECTED below the test it runs: the outer run's
// own -test.run levels past the test's are carried, split as the testing package splits
// them, from each alternative that matches the test, and an alternative selecting the whole
// test selects every subtest.
func TestTheInnerRunCarriesTheOuterRunsSubtests(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, outer, want string }{
		{"TestRealA", "", "^TestRealA$"},
		{"TestRealA", "TestRealA", "^TestRealA$"},
		{"TestRealA", "TestReal.*", "^TestRealA$"},
		{"TestRealA", "TestRealA/session_1", "^TestRealA$/session_1"},
		{"TestRealA", "^TestRealA$/^a$/b", "^TestRealA$/^a$/b"},
		{"TestRealA", "TestRealA/x[/]y", "^TestRealA$/x[/]y"},
		{"TestRealA", "TestRealA/(a/b)", "^TestRealA$/(a/b)"},
		{"TestRealA", `TestRealA/a\/b`, `^TestRealA$/a\/b`},
		{"TestRealA", "TestRealA/a|TestRealB/b", "^TestRealA$/a"},
		{"TestRealA", "TestRealA/a|TestRealA/b", "^TestRealA$/a|^TestRealA$/b"},
		{"TestRealA", "TestRealA|TestRealA/x", "^TestRealA$"},
		{"TestRealA", "TestRealB/x|TestRealA", "^TestRealA$"},
		{"TestRealA", "Test(RealA|X)/y", "^TestRealA$/y"},
		// A SPACE IS '_' TO THE TESTING PACKAGE, so this class excludes the R and only a runs.
		{"TestRealA", "^TestRealA$/a|^Test[ -~]ealA$/b", "^TestRealA$/a"},
		{"TestRealA/sub", "TestRealA/sub/leaf", "^TestRealA$/^sub$/leaf"},
	} {
		if got := innerPattern(tc.name, tc.outer); got != tc.want {
			t.Errorf("innerPattern(%q, %q) = %q, want %q", tc.name, tc.outer, got, tc.want)
		}
	}
}

// AN UPLINK IS REFUSED A RANGE ANY ROUTE COVERS, in any table, as `ip -4 -o route show table
// all` lists them (the shared test host's listing, 2026-12-04): its default route is passed
// over, and anything that cannot be read as a destination refuses.
func TestAnUplinkIsRefusedARangeARouteCovers(t *testing.T) {
	t.Parallel()

	host := `default via 172.31.32.1 dev enp39s0 proto dhcp src 172.31.38.4 metric 100
172.17.0.0/16 dev docker0 proto kernel scope link src 172.17.0.1 linkdown
172.31.0.2 via 172.31.32.1 dev enp39s0 proto dhcp src 172.31.38.4 metric 100
172.31.32.0/20 dev enp39s0 proto kernel scope link src 172.31.38.4 metric 100
172.31.32.1 dev enp39s0 proto dhcp scope link src 172.31.38.4 metric 100
local 127.0.0.0/8 dev lo table local proto kernel scope host src 127.0.0.1
local 127.0.0.1 dev lo table local proto kernel scope host src 127.0.0.1
broadcast 127.255.255.255 dev lo table local proto kernel scope link src 127.0.0.1
local 172.17.0.1 dev docker0 table local proto kernel scope host src 172.17.0.1
broadcast 172.17.255.255 dev docker0 table local proto kernel scope link src 172.17.0.1 linkdown
local 172.31.38.4 dev enp39s0 table local proto kernel scope host src 172.31.38.4
broadcast 172.31.47.255 dev enp39s0 table local proto kernel scope link src 172.31.38.4
`

	for name, tc := range map[string]struct {
		extra string
		want  bool
	}{
		"the host as it is":             {"", false},
		"a tunnel's range over it":      {"198.18.0.0/15 dev CloudflareWARP table 65743 scope link\n", true},
		"its own /30 in a policy table": {"198.19.7.4/30 dev wg0 table 100\n", true},
		"one address inside it":         {"broadcast 198.19.7.6 dev x table local\n", true},
		"a neighbour's /30":             {"198.19.7.8/30 dev wg0\n", false},
		"a default in another table":    {"default dev CloudflareWARP table 65743\n", false},
		"a line that is not a route":    {"blackhole\n", true},
		"a destination not an address":  {"198.19.7.300/30 dev x\n", true},
	} {
		got := overlappingRoute(host+tc.extra, "198.19.7.5")
		if (got != "") != tc.want {
			t.Errorf("%s: overlappingRoute = %q, want a refusal %v", name, got, tc.want)
		}
	}
}

// AN OUTCOME IS CARRIED OUT ONLY AS RECORDED: a pass or a skip, and anything else, none recorded,
// a failure or something this package never writes, is refused.
func TestAnOutcomeIsCarriedOutOnlyAsRecorded(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw   string
		err   error
		want  string
		fails bool
	}{
		{raw: resultPass, want: resultPass},
		{raw: resultSkip, want: resultSkip},
		{raw: resultFail, fails: true},
		{raw: "passed", fails: true},
		{raw: "", fails: true},
		{err: os.ErrNotExist, fails: true},
	} {
		got, err := readOutcome([]byte(tc.raw), tc.err)
		if (err != nil) != tc.fails || got != tc.want {
			t.Errorf("readOutcome(%q, %v) = %q, %v, want %q and a refusal %v", tc.raw, tc.err, got, err, tc.want, tc.fails)
		}
	}
}
