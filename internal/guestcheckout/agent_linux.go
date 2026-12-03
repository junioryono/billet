//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SystemdAgent is the workspace's coding agent as its guest runs it: a systemd unit whose
// cgroup holds the agent's tmux server and everything it started, and the owner's home and
// the checkout it writes to (#1316).
type SystemdAgent struct {
	// Systemctl is systemctl, by an absolute path; Unit is the agent's unit.
	Systemctl, Unit string
	// Home is where the owner's home is mounted, synced only when it is a mount; Checkout is
	// the checkout, or the link to it.
	Home, Checkout string
	// CgroupRoot is where the unit's cgroup is found, /sys/fs/cgroup/system.slice by
	// default.
	CgroupRoot string
}

var _ Agent = SystemdAgent{}

// pollEvery is how often an ending agent's cgroup is read.
const pollEvery = 100 * time.Millisecond

// End sends SIGTERM to every process in the agent's unit, and waits until none is left.
// A unit with no process is already ended.
func (a SystemdAgent) End(ctx context.Context) error {
	if empty, err := a.ended(); err == nil && empty {
		return nil
	}

	// THE WHOLE CGROUP, the tmux server and every agent it holds: each is told to end, and
	// writes its own last state as it does.
	if out, err := exec.CommandContext(ctx, a.Systemctl, "kill", "--signal=SIGTERM", "--", a.Unit).
		CombinedOutput(); err != nil {
		if empty, readErr := a.ended(); readErr == nil && empty {
			return nil
		}

		return fmt.Errorf("guestcheckout: ask the coding agent to end: %w (%d bytes said)", err, len(out))
	}

	for {
		empty, err := a.ended()
		if err != nil {
			return err
		}

		if empty {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("guestcheckout: the coding agent did not end: %w", ctx.Err())
		case <-time.After(pollEvery):
		}
	}
}

// ended says whether the agent's unit holds no process: its cgroup gone, or empty.
func (a SystemdAgent) ended() (bool, error) {
	root := a.CgroupRoot
	if root == "" {
		root = "/sys/fs/cgroup/system.slice"
	}

	procs, err := os.ReadFile(filepath.Join(root, a.Unit, "cgroup.procs"))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("guestcheckout: read the coding agent's processes: %w", err)
	}

	return strings.TrimSpace(string(procs)) == "", nil
}

// Sync syncs the home's filesystem, when the home is mounted, and the checkout's, each with
// syncfs, within ctx: a sync that does not end in time is could-not-tell, and is left to
// end on its own.
func (a SystemdAgent) Sync(ctx context.Context) error {
	var dirs []string

	if mounted, err := isMountPoint(a.Home); err != nil {
		return err
	} else if mounted {
		dirs = append(dirs, a.Home)
	}

	if a.Checkout != "" {
		dirs = append(dirs, a.Checkout)
	}

	done := make(chan error, 1)

	go func() {
		var errs []error

		for _, dir := range dirs {
			errs = append(errs, syncfs(dir))
		}

		done <- errors.Join(errs...)
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("guestcheckout: the home and the checkout did not sync: %w", ctx.Err())
	}
}

// syncfs writes back everything held of dir's filesystem.
func syncfs(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("guestcheckout: open %s to sync it: %w", dir, err)
	}
	defer unix.Close(fd) //nolint:errcheck // read-only, synced already

	if err := unix.Syncfs(fd); err != nil {
		return fmt.Errorf("guestcheckout: sync %s: %w", dir, err)
	}

	return nil
}

// isMountPoint says whether dir is a mount point: its device is not its parent's.
func isMountPoint(dir string) (bool, error) {
	var st, parent unix.Stat_t

	if err := unix.Stat(dir, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}

		return false, fmt.Errorf("guestcheckout: stat %s: %w", dir, err)
	}

	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return false, fmt.Errorf("guestcheckout: stat %s's parent: %w", dir, err)
	}

	return st.Dev != parent.Dev, nil
}

// Start starts the agent's unit again, within ctx.
func (a SystemdAgent) Start(ctx context.Context) error {
	if out, err := exec.CommandContext(ctx, a.Systemctl, "start", "--", a.Unit).CombinedOutput(); err != nil {
		return fmt.Errorf("guestcheckout: start the coding agent: %w (%d bytes said)", err, len(out))
	}

	return nil
}
