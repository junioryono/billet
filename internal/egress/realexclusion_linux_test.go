//go:build linux

package egress_test

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/realsandbox"
)

// A SECOND EGRESS HOST IN A NAMESPACE ANOTHER OWNS TOUCHES NOTHING, AND SAYS WHO OWNS IT
// (#1197), against the real kernel's tables and locks, in a sandbox of its own: never in
// a namespace a production node's guests depend on, whose node may predate the exclusion
// and hold none. Once the owner has gone, the second's next recovery takes the tables.
// Opt-in, as root: BILLET_TEST_EGRESS_EXCLUSION=1.
func TestRealEgressExclusionRefusesASecondHost(t *testing.T) {
	if os.Getenv("BILLET_TEST_EGRESS_EXCLUSION") != "1" {
		t.Skip("set BILLET_TEST_EGRESS_EXCLUSION=1, as root, to run this in a sandbox of its own")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the exclusion lives under /run/billet/locks and the tables are the kernel's")
	}

	if _, err := exec.LookPath("nft"); err != nil {
		t.Skipf("no nft: %v", err)
	}

	realsandbox.Enter(t)

	path, err := egress.ExclusionPath()
	if err != nil {
		t.Fatal(err)
	}

	// THE SANDBOX'S OWN LOCK, named for its namespace and gone with it.
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove the sandbox's exclusion %s: %v", path, err)
		}
	})

	firstDir, secondDir := t.TempDir(), t.TempDir()

	first := egress.NewHost(firstDir, slog.Default())
	t.Cleanup(first.Close)
	first.Prepare(t.Context())

	if err := first.Ready(); errors.Is(err, egress.ErrExclusionHeld) {
		t.Fatalf("the first host in a fresh sandbox found its tables owned: %v", err)
	}

	state, err := egress.LookAtExclusion()
	if err != nil || !state.Held || state.Holder.StateDir != firstDir || state.Holder.PID != os.Getpid() {
		t.Fatalf("a look at the exclusion = %+v, %v, want it held by pid %d with %s", state, err, os.Getpid(),
			firstDir)
	}

	before := ruleset(t)

	second := egress.NewHost(secondDir, slog.Default())
	t.Cleanup(second.Close)
	second.Prepare(t.Context())
	second.Reconcile(t.Context(), nil)

	err = second.Ready()
	if !errors.Is(err, egress.ErrExclusionHeld) || !strings.Contains(err.Error(), firstDir) {
		t.Fatalf("the second host's readiness = %v, want the exclusion held, naming %s", err, firstDir)
	}

	if after := ruleset(t); after != before {
		t.Fatalf("the second host changed the tables it does not own:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// THE OWNER HAS GONE: the second's next recovery takes the tables.
	first.Close()
	second.Reconcile(t.Context(), nil)

	if err := second.Ready(); errors.Is(err, egress.ErrExclusionHeld) {
		t.Fatalf("the second host still finds the tables owned once the first has closed: %v", err)
	}

	state, err = egress.LookAtExclusion()
	if err != nil || !state.Held || state.Holder.StateDir != secondDir {
		t.Fatalf("a look at the exclusion = %+v, %v, want it held with %s", state, err, secondDir)
	}
}

// ruleset is the namespace's whole ruleset as nft lists it.
func ruleset(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "list", "ruleset").Output()
	if err != nil {
		t.Fatalf("nft list ruleset: %v", err)
	}

	return string(out)
}
