//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// AppsFreezer freezes and thaws a guest's applications through cgroup v2's freezer, for
// a suspension's barrier (#514): every unit and slice of the system's slice but the two
// services the barrier runs through and the system's own, and every user's slice. A frozen
// process runs no instruction and sends nothing until it is thawed, so a restored
// suspension's applications run nothing before their clock, their home and their agent are
// back.
//
// ITS OWN FREEZE ALONE IS LET GO: a thaw releases only the cgroups the freeze moved, never
// one something else froze before it. What it froze is held in this process's memory,
// which a restored suspension restores with it.
type AppsFreezer struct {
	// Root is the cgroup2 mount; empty is /sys/fs/cgroup.
	Root string

	mu sync.Mutex
	// froze are the cgroups the last freeze moved, which a thaw lets go of.
	froze []string
}

// keptRunning are the system's own services a suspension leaves running: the journal, the
// device manager, the login manager, the bus, the network and its resolver, the clock and
// the names, which the barrier's services need and which hold nothing of the owner's; and
// of billet's, only the two the barrier runs through: this service, which answers the
// suspend and the wake, and the secrets receiver, which mounts the home a wake is given.
// EVERY OTHER BILLET UNIT IS FROZEN: a terminal's shell runs in its attach unit's cgroup,
// and anything the owner starts from it would run on behind the barrier.
var keptRunning = map[string]bool{
	"dbus.service": true, "polkit.service": true, "systemd-journald.service": true,
	"systemd-udevd.service": true, "systemd-logind.service": true, "systemd-networkd.service": true,
	"systemd-resolved.service": true, "systemd-timesyncd.service": true, "systemd-timedated.service": true,
	"systemd-hostnamed.service":     true,
	"billet-guest-checkout.service": true, "billet-guest-secrets.service": true,
}

// freezePoll is how often a freeze or a thaw is read back.
const freezePoll = 50 * time.Millisecond

func (f *AppsFreezer) root() string {
	if f.Root == "" {
		return "/sys/fs/cgroup"
	}

	return f.Root
}

// targets are the cgroups a suspension may freeze: the users' slice, and every child of
// the system's slice but those kept running.
func (f *AppsFreezer) targets() ([]string, error) {
	var out []string

	users := filepath.Join(f.root(), "user.slice")
	if st, err := os.Stat(users); err == nil && st.IsDir() {
		out = append(out, users)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("guestcheckout: read the users' slice: %w", err)
	}

	system := filepath.Join(f.root(), "system.slice")

	entries, err := os.ReadDir(system)
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: read the system's slice: %w", err)
	}

	for _, e := range entries {
		if !e.IsDir() || keptRunning[e.Name()] {
			continue
		}

		out = append(out, filepath.Join(system, e.Name()))
	}

	return out, nil
}

// Freeze freezes every target not frozen already, records which it froze, and answers once
// each reads frozen. An error leaves what it froze recorded, so a thaw lets go of it.
func (f *AppsFreezer) Freeze(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	targets, err := f.targets()
	if err != nil {
		return err
	}

	var errs []error

	for _, cg := range targets {
		if slices.Contains(f.froze, cg) {
			continue
		}

		// ONE SOMETHING ELSE FROZE IS ITS OWN, and a thaw never lets it go. A unit gone since
		// the listing froze nothing and holds nothing.
		held, err := os.ReadFile(filepath.Join(cg, "cgroup.freeze"))

		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("guestcheckout: read %s's freezer: %w", filepath.Base(cg), err))

			continue
		case bytes.Equal(bytes.TrimSpace(held), []byte("1")):
			continue
		}

		// RECORDED BEFORE IT IS WRITTEN, so a write that took and answered an error is still
		// let go of.
		f.froze = append(f.froze, cg)

		if err := os.WriteFile(filepath.Join(cg, "cgroup.freeze"), []byte("1"), 0); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("guestcheckout: freeze %s: %w", filepath.Base(cg), err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	return readBack(ctx, f.froze, []byte("frozen 1"))
}

// Thaw thaws every cgroup the freeze moved, and answers once each reads thawed; what it
// let go of is forgotten only then. A cgroup gone since holds nothing.
func (f *AppsFreezer) Thaw(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	var errs []error

	for _, cg := range f.froze {
		if err := os.WriteFile(filepath.Join(cg, "cgroup.freeze"), []byte("0"), 0); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("guestcheckout: thaw %s: %w", filepath.Base(cg), err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	if err := readBack(ctx, f.froze, []byte("frozen 0")); err != nil {
		return err
	}

	f.froze = nil

	return nil
}

// readBack waits, within ctx, until every cgroup reads want in its events, or is gone.
func readBack(ctx context.Context, cgroups []string, want []byte) error {
	poll := time.NewTicker(freezePoll)
	defer poll.Stop()

	for _, cg := range cgroups {
		for {
			events, err := os.ReadFile(filepath.Join(cg, "cgroup.events"))
			if errors.Is(err, os.ErrNotExist) {
				break
			}

			if err != nil {
				return fmt.Errorf("guestcheckout: read %s's events: %w", filepath.Base(cg), err)
			}

			if hasLine(events, want) {
				break
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("guestcheckout: %s did not read %s within its bound: %w", filepath.Base(cg), want,
					ctx.Err())
			case <-poll.C:
			}
		}
	}

	return nil
}

// hasLine says events holds line as one of its lines.
func hasLine(events, line []byte) bool {
	for _, l := range bytes.Split(events, []byte("\n")) {
		if bytes.Equal(bytes.TrimSpace(l), line) {
			return true
		}
	}

	return false
}
