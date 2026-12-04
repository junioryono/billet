package egress_test

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/realsandbox"
)

// EVERY REAL TEST OF THE EGRESS HOST RUNS IN A SANDBOX OF ITS OWN (#1299): it drops and
// rewrites the tables of the namespace it runs in and makes namespaces under the host's
// /run/netns, so it never runs in one a node's guests depend on, nor shares a name with
// another run. Read from the source, since the tests skip everywhere but a prepared host.
// RealSandbox is the internal tests' way in (realsandbox_test.go).
func TestEveryRealEgressTestRunsInASandbox(t *testing.T) {
	t.Parallel()

	missing, err := realsandbox.Unsandboxed(".", "TestReal", "RealSandbox")
	if err != nil {
		t.Fatal(err)
	}

	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}
}
