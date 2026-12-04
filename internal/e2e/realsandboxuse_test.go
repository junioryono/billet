package e2e

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/realsandbox"
)

// EVERY REAL FIRECRACKER TEST OF THE STACK RUNS IN A SANDBOX OF ITS OWN (#1254, #1257),
// never beside a production node in the host's namespace. Read from the source, since the
// tests themselves skip everywhere but a prepared host.
func TestEveryRealFirecrackerTestRunsInASandbox(t *testing.T) {
	t.Parallel()

	missing, err := realsandbox.Unsandboxed(".", "TestRealFirecracker")
	if err != nil {
		t.Fatal(err)
	}

	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}
}
