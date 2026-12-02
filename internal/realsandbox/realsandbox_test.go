package realsandbox

import (
	"fmt"
	"os"
	"os/signal"
	"regexp"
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
// helpers, and one that does is not.
func TestUnsandboxedNamesARealTestThatReachesNoEnter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := `package x

func requireHost(t *testing.T) { realsandbox.Enter(t) }
func requireBrowser(t *testing.T) { requireHost(t) }
func TestRealInSandbox(t *testing.T) { requireBrowser(t) }
func TestRealBeside(t *testing.T) { requireOther(t) }
func requireOther(t *testing.T) {}
func TestNotReal(t *testing.T) {}
`

	if err := os.WriteFile(dir+"/x_test.go", []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Unsandboxed(dir, "TestReal")
	if err != nil {
		t.Fatal(err)
	}

	if fmt.Sprint(got) != "[TestRealBeside]" {
		t.Fatalf("Unsandboxed = %v, want [TestRealBeside]", got)
	}
}
