//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AppsFreezer freezes and thaws a guest's applications through cgroup v2's freezer, for
// a suspension's barrier (#514): every unit and slice of the system's slice but billet's
// own and the system's own services, and every user's slice. A frozen process runs no
// instruction and sends nothing until it is thawed, so a restored suspension's
// applications run nothing before their clock, their home and their agent are back.
type AppsFreezer struct {
	// Root is the cgroup2 mount; empty is /sys/fs/cgroup.
	Root string
}

// keptRunning are the system's own services a suspension leaves running: the journal,
// the device manager, the login manager, the bus, the network and its resolver, the clock
// and the names, which billet's services need and which hold nothing of the owner's.
// Billet's own units, named billet-*, are kept too.
var keptRunning = map[string]bool{
	"dbus.service": true, "polkit.service": true, "systemd-journald.service": true,
	"systemd-udevd.service": true, "systemd-logind.service": true, "systemd-networkd.service": true,
	"systemd-resolved.service": true, "systemd-timesyncd.service": true, "systemd-timedated.service": true,
	"systemd-hostnamed.service": true,
}

// freezePoll is how often a freeze or a thaw is read back.
const freezePoll = 50 * time.Millisecond

func (f AppsFreezer) root() string {
	if f.Root == "" {
		return "/sys/fs/cgroup"
	}

	return f.Root
}

// targets are the cgroups a suspension freezes: the users' slice, and every child of the
// system's slice but those kept running.
func (f AppsFreezer) targets() ([]string, error) {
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
		name := e.Name()
		if !e.IsDir() || keptRunning[name] || strings.HasPrefix(name, "billet-") {
			continue
		}

		out = append(out, filepath.Join(system, name))
	}

	return out, nil
}

// Freeze freezes every target and answers once each reads frozen.
func (f AppsFreezer) Freeze(ctx context.Context) error { return f.set(ctx, true) }

// Thaw thaws every target and answers once each reads thawed. A unit started since the
// freeze, never frozen, reads thawed already.
func (f AppsFreezer) Thaw(ctx context.Context) error { return f.set(ctx, false) }

func (f AppsFreezer) set(ctx context.Context, frozen bool) error {
	targets, err := f.targets()
	if err != nil {
		return err
	}

	value := []byte("0")
	if frozen {
		value = []byte("1")
	}

	var errs []error

	for _, cg := range targets {
		// A UNIT GONE SINCE THE LISTING froze nothing and holds nothing.
		if err := os.WriteFile(filepath.Join(cg, "cgroup.freeze"), value, 0); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("guestcheckout: set %s's freezer: %w", filepath.Base(cg), err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	want := []byte("frozen 0")
	if frozen {
		want = []byte("frozen 1")
	}

	for _, cg := range targets {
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
				return fmt.Errorf("guestcheckout: %s did not read %s within its bound: %w", filepath.Base(cg),
					want, ctx.Err())
			case <-time.After(freezePoll):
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
