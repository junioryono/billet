//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cgroupTree makes a cgroup2 tree of directories holding a freezer reading "0" and events
// reading frozen as given, under a temporary root.
func cgroupTree(t *testing.T, frozen string, groups ...string) string {
	t.Helper()

	root := t.TempDir()

	for _, g := range groups {
		dir := filepath.Join(root, g)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		writeCgroup(t, root, g, "cgroup.freeze", "0\n")
		writeCgroup(t, root, g, "cgroup.events", "populated 1\nfrozen "+frozen+"\n")
	}

	return root
}

func writeCgroup(t *testing.T, root, group, file, body string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(root, group, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func freezerOf(t *testing.T, root, group string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(root, group, "cgroup.freeze"))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// A SUSPENSION FREEZES EVERY USER'S SLICE AND EVERY UNIT OF THE SYSTEM'S BUT THE TWO SERVICES
// THE BARRIER RUNS THROUGH AND THE SYSTEM'S OWN (#514): the checkout service, the secrets
// receiver, the journal and the bus keep running; the owner's services, containers and
// sessions, and every other billet unit (a terminal's shell runs in its attach unit's), are
// frozen. A THAW LETS GO OF ITS OWN FREEZE ALONE: a cgroup frozen before the suspend stays so.
func TestAFreezeHoldsTheApplicationsAndLetsGoOfItsOwnFreezeAlone(t *testing.T) {
	t.Parallel()

	frozen := []string{"user.slice", "system.slice/postgresql.service", "system.slice/docker-abc.scope",
		"system.slice/system-getty.slice", "system.slice/billet-guest-attach-workspace.service",
		"system.slice/billet-guest-coding-agent.service", "system.slice/billet-guest-clone.service",
		"system.slice/billet-agent.service"}
	kept := []string{"system.slice/billet-guest-checkout.service", "system.slice/billet-guest-secrets.service",
		"system.slice/systemd-journald.service", "system.slice/dbus.service", "system.slice/systemd-networkd.service"}
	paused := "system.slice/paused-by-its-owner.service"

	root := cgroupTree(t, "1", append(append(append([]string{}, frozen...), kept...), paused)...)
	writeCgroup(t, root, paused, "cgroup.freeze", "1\n")

	f := &AppsFreezer{Root: root}

	if err := f.Freeze(t.Context()); err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	for _, g := range frozen {
		if got := freezerOf(t, root, g); got != "1" {
			t.Errorf("%s's freezer reads %q after a freeze, want 1", g, got)
		}
	}

	for _, g := range kept {
		if got := freezerOf(t, root, g); got != "0\n" {
			t.Errorf("%s, which keeps running, had its freezer set to %q", g, got)
		}
	}

	// THE KERNEL READS THAWED once a thaw is written; the tree says so for every group.
	for _, g := range append(append(append([]string{}, frozen...), kept...), paused) {
		writeCgroup(t, root, g, "cgroup.events", "populated 1\nfrozen 0\n")
	}

	if err := f.Thaw(t.Context()); err != nil {
		t.Fatalf("Thaw: %v", err)
	}

	for _, g := range frozen {
		if got := freezerOf(t, root, g); got != "0" {
			t.Errorf("%s's freezer reads %q after a thaw, want 0", g, got)
		}
	}

	if got := freezerOf(t, root, paused); got != "1\n" {
		t.Errorf("a cgroup frozen before the suspend reads %q after its thaw, want still frozen", got)
	}
}

// A FREEZE IS ANSWERED ONLY ONCE EACH TARGET READS FROZEN: one that never does fails the
// freeze within its bound rather than answering it done, and what it froze is still let go
// of by a thaw.
func TestAFreezeNotReadBackFrozenFails(t *testing.T) {
	t.Parallel()

	root := cgroupTree(t, "0", "user.slice", "system.slice/postgresql.service")
	f := &AppsFreezer{Root: root}

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	if err := f.Freeze(ctx); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(),
		"did not read frozen 1") {
		t.Fatalf("a freeze whose cgroups never read frozen answered %v, want its bound passed waiting for it", err)
	}

	if err := f.Thaw(t.Context()); err != nil {
		t.Fatalf("Thaw: %v", err)
	}

	if got := freezerOf(t, root, "user.slice"); got != "0" {
		t.Errorf("the failed freeze's cgroup reads %q after a thaw, want let go", got)
	}
}
