package firecracker

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/realsandbox"
)

// EVERY REAL TEST THAT MAKES A GUEST RUNS IN A SANDBOX OF ITS OWN (#1254, #1257): a real
// Firecracker test on a host a production node shares never makes a workspace's veth in
// the host's namespace, rewrites its tables or sweeps the node's snapshot store. Read from
// the source, since the tests themselves skip everywhere but a prepared host.
func TestEveryRealTestRunsInASandbox(t *testing.T) {
	t.Parallel()

	// Each makes no Firecracker guest on a node's bridge, and says why here.
	apart := []string{
		// A namespace of its own, made and thrown away, and no guest.
		"TestRealWorkspaceNetworks",
		// Instances as transient services or containers with set CPUs, no microVM.
		"TestRealVirtualizationCost",
	}

	missing, err := realsandbox.Unsandboxed(".", "TestReal")
	if err != nil {
		t.Fatal(err)
	}

	missing = slices.DeleteFunc(missing, func(finding string) bool {
		name, _, _ := strings.Cut(finding, ":")

		return slices.Contains(apart, name)
	})
	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}
}
