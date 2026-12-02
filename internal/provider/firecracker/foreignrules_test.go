package firecracker

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/junioryono/billet/internal/egress"
)

// A LAUNCH REFUSED FOR ANOTHER PROCESS'S RULES LEAVES THEIR DEVICE (#1197): the egress host
// refuses the name while a device holds it, before the tap is made, and the unwind treats
// that as a collision, so it does not delete the device, even one whose uid is this node's
// first jail uid, as another deployment's jail on the same default range has.
func TestALaunchRefusedForAnotherProcesssRulesLeavesTheirDevice(t *testing.T) {
	t.Parallel()

	k := &egressKernel{guests: `{"nftables":[{"map":{"elem":[["bt-0",{"jump":{"target":"job_billet-` +
		`fedcba9876543210"}}]]}}]}`}

	dir := t.TempDir()
	stateDir, lock := filepath.Join(dir, "egress"), filepath.Join(dir, "egress.lock")

	// THIS NODE OWNED THE TABLES LAST, so it owns them now, the other's guest running.
	if err := os.WriteFile(egress.HolderPath(lock), []byte("pid=1 state_dir="+strconv.Quote(stateDir)+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	host := egress.NewHost(stateDir, slog.Default(), egress.WithRunner(k.run), egress.WithExclusionFile(lock),
		egress.WithLinkProbe(func(iface string) (bool, error) { return iface == "bt-0", nil }),
		egress.WithConnectionForget(func(uint32) error { return nil }),
		egress.WithGateway(func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil }))
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("not ready: %v", err)
	}

	h := newHarness(t, WithEgress(host))
	h.putDevice("bt-0", 900000)

	_, err := h.p.Launch(t.Context(), aSpec())
	if !errors.Is(err, errTapTaken) || !errors.Is(err, egress.ErrForeignRules) {
		t.Fatalf("Launch = %v, want the name refused as taken for another's rules", err)
	}

	assertNoTapDeleted(t, h)

	if !h.hasDevice("bt-0") {
		t.Error("a launch refused for another's rules removed the device holding them")
	}
}
