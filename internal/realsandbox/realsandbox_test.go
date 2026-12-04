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

	fmt.Printf("%s=%s\n%s=%s\n%s=%s\n%s=%s\n%s=%d\n", EnvName, s.Name, EnvBridge, s.Bridge, EnvRBD, s.RBD,
		EnvChrootBase, s.ChrootBase, EnvJailUIDMin, s.JailUIDMin)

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
	var st syscall.Stat_t
	_ = syscall.Stat("/dev/kvm", &st)
	_, _ = os.Stat("/dev/kvm")
	_ = syscall.Signal(9)
	dir := t.TempDir()
	_ = dir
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
		"TestRealNoReturn":               "does not return at once",
		"TestRealIgnoresTheBoolean":      "other than as `x, ok := enter(t)`",
		"TestRealBareCall":               "other than as `x, ok := enter(t)`",
		"TestRealOnABranch":              "enters inside a branch, a loop or a closure",
		"TestRealWithAnElse":             "does not return at once",
		"TestRealSetupBefore":            "changes the host before it enters: os.MkdirAll",
		"TestRealSetupThroughAHelper":    "changes the host before it enters: makeSomething",
		"TestRealEntersTwice":            "enters again",
		"TestRealSyscallBefore":          "changes the host before it enters: syscall.Mount",
		"TestRealOneStatementWithAnElse": "enters inside a branch, a loop or a closure",
		"TestRealHookNoReturn":           "other than as `x, ok := enter(t)`",
	} {
		if why, ok := named[name]; !ok || !strings.Contains(why, want) {
			t.Errorf("Unsandboxed says of %s %q, want it named with %q", name, why, want)
		}

		delete(named, name)
	}

	// AND NOTHING ELSE: the well-formed chain, its helpers, a test that is not real and one that
	// only reads before it enters are not named.
	if len(named) != 0 {
		t.Errorf("Unsandboxed also named %v", named)
	}
}

// THE INNER RUN SELECTS WHAT THE OUTER RUN SELECTED below the test it runs: the outer run's
// own -test.run levels past the test's are carried, split as the testing package splits
// them, and an alternation carries none.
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
		{"TestRealA", "TestRealA/a|TestRealB/b", "^TestRealA$"},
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
