//go:build linux

package guestcheckout

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// cgroupTree makes a cgroup2 tree of directories holding a freezer and its events, the
// events reading frozen as given, under a temporary root.
func cgroupTree(t *testing.T, frozen string, groups ...string) string {
	t.Helper()

	root := t.TempDir()

	for _, g := range groups {
		dir := filepath.Join(root, g)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		for name, body := range map[string]string{"cgroup.freeze": "untouched", "cgroup.events": "populated 1\nfrozen " + frozen + "\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	return root
}

func freezerOf(t *testing.T, root, group string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(root, group, "cgroup.freeze"))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// A SUSPENSION FREEZES EVERY USER'S SLICE AND EVERY UNIT OF THE SYSTEM'S BUT BILLET'S OWN AND
// THE SYSTEM'S OWN, and thaws the same: the agent's unit, the checkout service, the journal
// and the bus keep running, and the owner's services, containers and sessions do not.
func TestAFreezeHoldsTheApplicationsAndLeavesBilletAndTheSystemRunning(t *testing.T) {
	t.Parallel()

	groups := []string{"user.slice", "system.slice/postgresql.service", "system.slice/docker-abc.scope",
		"system.slice/system-getty.slice", "system.slice/billet-guest-checkout.service",
		"system.slice/billet-guest-coding-agent.service", "system.slice/systemd-journald.service",
		"system.slice/dbus.service", "system.slice/systemd-networkd.service"}

	root := cgroupTree(t, "1", groups...)
	f := AppsFreezer{Root: root}

	if err := f.Freeze(t.Context()); err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	for _, g := range groups[:4] {
		if got := freezerOf(t, root, g); got != "1" {
			t.Errorf("%s's freezer reads %q after a freeze, want 1", g, got)
		}
	}

	for _, g := range groups[4:] {
		if got := freezerOf(t, root, g); got != "untouched" {
			t.Errorf("%s, which keeps running, had its freezer set to %q", g, got)
		}
	}

	thawed := cgroupTree(t, "0", groups...)
	if err := (AppsFreezer{Root: thawed}).Thaw(t.Context()); err != nil {
		t.Fatalf("Thaw: %v", err)
	}

	for _, g := range groups[:4] {
		if got := freezerOf(t, thawed, g); got != "0" {
			t.Errorf("%s's freezer reads %q after a thaw, want 0", g, got)
		}
	}
}

// A FREEZE IS ANSWERED ONLY ONCE EACH TARGET READS FROZEN: one that never does fails the
// freeze within its bound rather than answering it done.
func TestAFreezeNotReadBackFrozenFails(t *testing.T) {
	t.Parallel()

	root := cgroupTree(t, "0", "user.slice", "system.slice/postgresql.service")

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	if err := (AppsFreezer{Root: root}).Freeze(ctx); err == nil {
		t.Fatal("a freeze whose cgroups never read frozen answered done")
	}
}
