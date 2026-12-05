//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	// Marker is the file a settle leaves for the agent's start to refuse by, SettledMarker
	// by default.
	Marker string
	// AttemptEnded says whether the attempt of the agent's start that runs now recorded its
	// agent's end, and no start of it is under way (#1463): a settle that finds it so found no
	// agent, whatever the agent left running in its unit's cgroup. Nil reads the cgroup alone.
	AttemptEnded func(ctx context.Context) (bool, error)
	// Restart starts the agent again for a settle that ended it (#1463): its unit's reload
	// where it is active, nothing where a stop of it stands (ErrNotEnded), not started where it
	// ended as it started (ErrHandedOver), and could-not-tell anywhere else. Required by Start.
	Restart func(ctx context.Context) error
	// Ending names the attempt that runs as one this settle ends, before it is signalled, so its
	// supervisor takes its stop as the settle's however late it looks (#1463). Nil names none.
	Ending func() error
	// syncDir writes back a directory's filesystem, syncfs unless a test says otherwise.
	syncDir func(dir string) error
}

// marker is a's settle marker.
func (a SystemdAgent) marker() string {
	if a.Marker == "" {
		return SettledMarker
	}

	return a.Marker
}

var _ Agent = SystemdAgent{}

// pollEvery is how often an ending agent's cgroup is read.
const pollEvery = 100 * time.Millisecond

// End sends SIGTERM to every process in the agent's unit, and waits until none is left.
// A unit with no process is already ended.
func (a SystemdAgent) End(ctx context.Context) error {
	// THE MARKER FIRST, so a start queued at boot that runs after this answered never starts
	// the writer again before the VMM is stopped.
	unlock, err := lockMarker(a.marker())
	if err != nil {
		return err
	}

	// AN EARLIER MARKER THAT CANNOT BE READ may say its settle ended the agent: its start is
	// taken as owed, could-not-tell never being taken as nothing.
	prior, err := os.ReadFile(a.marker())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		prior = []byte("0\n")
	}

	// NO AGENT RUNNING, decided under the lock that writes the marker, so no other reader ever
	// sees a marker this settle would take back: it still holds a start queued at boot back,
	// and says the settle ended nothing, so a refused removal starts nothing either; unless an
	// earlier settle's start again never came, whose marker said it ended the agent, which is
	// still owed its start. AN AGENT WHOSE END ITS ATTEMPT RECORDED is none (#1463), whatever it
	// left running in its unit's cgroup: an owner's /exit is never undone by a refused removal.
	// A record that cannot be read may be an agent that runs, so its start is owed.
	empty, emptyErr := a.ended()
	none := emptyErr == nil && empty

	if !none && a.AttemptEnded != nil {
		if recorded, err := a.AttemptEnded(ctx); err == nil && recorded {
			none = true
		}
	}

	until := strconv.FormatInt(time.Now().Add(SettledFor).Unix(), 10)
	mine := until + "\n"

	if none && !endedBefore(prior) {
		mine = until + " " + settledIdle + "\n"
	}

	err = os.WriteFile(a.marker(), []byte(mine), 0o644) //nolint:gosec // G306: root's, read by root's start
	unlock()

	if err != nil {
		return fmt.Errorf("guestcheckout: leave the settle's marker: %w", err)
	}

	// WHATEVER IS LEFT IN THE CGROUP IS ENDED, an agent's or what an ended agent left running,
	// so nothing writes to the home or the checkout past their sync.
	if emptyErr == nil && empty {
		return nil
	}

	// AN AGENT THIS SETTLE ENDS IS NAMED FIRST, for its supervisor alone, which would otherwise
	// take a stop it saw late for its owner's: a name that could not be written changes nothing
	// of the settle, whose end and sync come first.
	if !none && a.Ending != nil {
		_ = a.Ending() //nolint:errcheck // best effort: the settle's end and sync never wait on its supervisor's word
	}

	// THE WHOLE CGROUP, the tmux server and every agent it holds: each is told to end, and
	// writes its own last state as it does.
	//nolint:gosec // G204: systemctl by the absolute path the service was started with, and the unit it names.
	if out, err := exec.CommandContext(ctx, a.Systemctl, "kill", "--signal=SIGTERM", "--", a.Unit).
		CombinedOutput(); err != nil {
		if empty, readErr := a.ended(); readErr == nil && empty {
			return nil
		}

		return fmt.Errorf("guestcheckout: ask the coding agent to end: %w (%d bytes said)", err, len(out))
	}

	tick := time.NewTicker(pollEvery)
	defer tick.Stop()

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
		case <-tick.C:
		}
	}
}

// ended says whether the agent's unit holds no process, in its cgroup or any beneath it:
// cgroup.events' populated, which counts descendants, is 0, or the unit has no cgroup.
func (a SystemdAgent) ended() (bool, error) {
	root := a.CgroupRoot
	if root == "" {
		root = "/sys/fs/cgroup/system.slice"
	}

	events, err := os.ReadFile(filepath.Join(root, a.Unit, "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("guestcheckout: read the coding agent's cgroup: %w", err)
	}

	for line := range strings.SplitSeq(string(events), "\n") {
		if value, ok := strings.CutPrefix(line, "populated "); ok {
			return strings.TrimSpace(value) == "0", nil
		}
	}

	return false, errors.New("guestcheckout: the coding agent's cgroup does not say whether it is populated")
}

// Sync syncs the home's filesystem, when the home is mounted, and the checkout's, each with
// syncfs, within ctx: a sync that does not end in time is could-not-tell, and is left to
// end on its own.
func (a SystemdAgent) Sync(ctx context.Context) error {
	// ONE SYNC AT A TIME: one that a cluster which stopped answering holds in the kernel is
	// never joined by another, so the service's connections are not spent on it.
	if !syncing.TryLock() {
		return errors.New("guestcheckout: an earlier sync of the home has not returned")
	}

	done := make(chan error, 1)

	// THE WHOLE OF IT IN THE BOUNDED GOROUTINE, the home's mount check too: a stat of a home
	// whose cluster stopped answering hangs as a sync would.
	syncDir := a.syncDir
	if syncDir == nil {
		syncDir = syncfs
	}

	go func() {
		defer syncing.Unlock()

		errs := make([]error, 0, 3)

		mounted, err := isMountPoint(a.Home)
		errs = append(errs, err)

		if mounted {
			errs = append(errs, syncDir(a.Home))
		}

		// THE CHECKOUT IS NOT OPTIONAL: one that cannot be opened is no sync of it.
		errs = append(errs, syncDir(a.Checkout))

		done <- errors.Join(errs...)
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("guestcheckout: the home and the checkout did not sync: %w", ctx.Err())
	}
}

// syncing is held while a sync runs, which a cluster that stopped answering may hold for
// good: the service keeps one, never more.
var syncing sync.Mutex

// syncfs writes back everything held of dir's filesystem.
func syncfs(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("guestcheckout: open %s to sync it: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()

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

// Start starts the agent again, within ctx, through a.Restart, once a settle ended it: never a
// stop of its unit undone, which a restart of the unit would be (#1463).
func (a SystemdAgent) Start(ctx context.Context) error {
	// NO MARKER, OR ONE SAYING THE SETTLE FOUND NO AGENT, IS NO SETTLE THAT ENDED THE AGENT
	// (the settle leaves it before its SIGTERM): a healthy agent, or one its owner stopped,
	// is never restarted for one. The marker goes first otherwise, or the start would refuse
	// itself.
	raw, err := a.takeMarker()
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotEnded
	} else if err != nil {
		return err
	}

	if !endedBefore(raw) {
		return ErrNotEnded
	}

	// NONE GIVEN STARTS NOTHING, never the unit's restart over a stop: still owed.
	if a.Restart == nil {
		err := errors.New("guestcheckout: no way to start the coding agent again was given")
		if markErr := MarkStartOwed(a.marker(), time.Now()); markErr != nil {
			err = errors.Join(err, markErr)
		}

		return err
	}

	err = a.Restart(ctx)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotEnded), errors.Is(err, ErrHandedOver):
		// A STOP OF ITS UNIT STANDS, or its supervisor starts it: nothing owed either way.
		return err
	}

	// STILL OWED, holding nothing back: a later settle that finds no agent keeps it, and its
	// refused removal starts the agent again.
	if markErr := MarkStartOwed(a.marker(), time.Now()); markErr != nil {
		err = errors.Join(err, markErr)
	}

	return fmt.Errorf("guestcheckout: start the coding agent: %w", err)
}

// takeMarker reads the settle's marker and removes it, under its lock.
func (a SystemdAgent) takeMarker() ([]byte, error) {
	unlock, err := lockMarker(a.marker())
	if err != nil {
		return nil, err
	}
	defer unlock()

	raw, err := os.ReadFile(a.marker())
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if err != nil {
		return nil, fmt.Errorf("guestcheckout: read the settle's marker: %w", err)
	}

	if err := os.Remove(a.marker()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("guestcheckout: remove the settle's marker: %w", err)
	}

	return raw, nil
}
