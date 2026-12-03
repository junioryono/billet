package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// cgroupState is what a microVM's cgroup says of its processes.
type cgroupState int

const (
	// cgroupAbsent is no cgroup at the path billet's record gives: no VMM was ever started
	// with one, since a VMM cannot remove its own (#1392, measured 2026-12-03).
	cgroupAbsent cgroupState = iota + 1
	// cgroupEmpty is a cgroup that says no process is in it, or in any cgroup beneath it.
	cgroupEmpty
	// cgroupPopulated is a cgroup that says a process is in it, or beneath it.
	cgroupPopulated
)

// withCgroups replaces how a microVM's cgroup is read and killed: a test's.
func withCgroups(state func(jail) (cgroupState, error), kill func(jail) error) Option {
	return func(p *Provider) {
		if state != nil && kill != nil {
			p.cgroupStateFn, p.cgroupKillFn = state, kill
		}
	}
}

// vmmCgroup is j's cgroup v2 directory, from billet's own record of the jail alone: the
// hierarchy's mount, the jailer's executable's name and the jail's id, where the jailer
// made it (removeCgroupAt). Nothing in the chroot names it.
//
// THE MOUNT IS PROVED THE WHOLE HIERARCHY by this process's own cgroup in it (/proc/self/cgroup):
// a view of a subtree, bound there, would answer a VMM's cgroup absent while it runs elsewhere.
func (p *Provider) vmmCgroup(j jail) (string, error) {
	root, err := cgroup2Mount(p.procMountsPath)
	if err != nil {
		return "", err
	}

	own, err := selfCgroup(p.procSelfCgroupPath)
	if err != nil {
		return "", err
	}

	if info, err := os.Stat(filepath.Join(root, own)); err != nil || !info.IsDir() {
		return "", fmt.Errorf("firecracker: the cgroup2 mount %s does not hold this process's own cgroup %s, so "+
			"it is not the whole hierarchy: %w", root, own, errors.Join(err, errNotTheHierarchy))
	}

	return filepath.Join(root, j.execName, j.id), nil
}

// errNotTheHierarchy says a cgroup2 mount is not the whole hierarchy.
var errNotTheHierarchy = errors.New("not the cgroup2 hierarchy")

// selfCgroup is this process's cgroup v2 path, from path (/proc/self/cgroup): its "0::" line.
func selfCgroup(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("firecracker: read this process's cgroup: %w", err)
	}

	for _, line := range bytes.Split(raw, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(line, []byte("0::")); ok && len(rest) > 0 && rest[0] == '/' {
			return string(rest), nil
		}
	}

	return "", errors.New("firecracker: this process has no cgroup v2 path")
}

// cgroupStateOf reads j's cgroup's cgroup.events. A file that cannot be read, or that says
// nothing of whether the cgroup is populated, is could-not-tell.
func (p *Provider) cgroupStateOf(j jail) (cgroupState, error) {
	dir, err := p.vmmCgroup(j)
	if err != nil {
		return 0, err
	}

	raw, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		// A CGROUP'S DIRECTORY ALWAYS HOLDS ITS EVENTS, so only the directory's own absence is
		// the cgroup's.
		if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
			return cgroupAbsent, nil
		}

		return 0, fmt.Errorf("firecracker: %s has no cgroup.events: %w", dir, err)
	}

	if err != nil {
		return 0, fmt.Errorf("firecracker: read the cgroup of %s: %w", j.id, err)
	}

	return parseCgroupEvents(raw)
}

// parseCgroupEvents reads cgroup.events' populated line.
func parseCgroupEvents(raw []byte) (cgroupState, error) {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) != 2 || string(fields[0]) != "populated" {
			continue
		}

		switch string(fields[1]) {
		case "0":
			return cgroupEmpty, nil
		case "1":
			return cgroupPopulated, nil
		}

		return 0, fmt.Errorf("firecracker: cgroup.events says populated %q", fields[1])
	}

	return 0, errors.New("firecracker: cgroup.events says nothing of whether the cgroup is populated")
}

// killCgroup asks the kernel to SIGKILL every process in j's cgroup and beneath it,
// whatever namespace it is in, and a frozen one too (measured 2026-12-03). A kernel with no
// cgroup.kill (before 5.14) refuses.
func (p *Provider) killCgroup(j jail) error {
	dir, err := p.vmmCgroup(j)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("firecracker: %s has no cgroup.kill, which this kernel does not offer, so the "+
			"microVM %s cannot be killed as a group: %w", dir, j.id, err)
	}

	if err != nil {
		return fmt.Errorf("firecracker: open the cgroup.kill of %s: %w", j.id, err)
	}

	if _, err := f.WriteString("1"); err != nil {
		return errors.Join(fmt.Errorf("firecracker: kill the cgroup of %s: %w", j.id, err), f.Close())
	}

	return f.Close()
}

// stopVMMByCgroup ends what j's cgroup holds and answers nil only once the cgroup says it
// holds nothing (#1392): the cgroup is root's, and nothing in it can leave it, freeze it or
// remove it (measured 2026-12-03), so its word is the VMM's end, where a pid file and a
// socket in the chroot the VMM had are only what it left there. A cgroup that still says it
// holds a process once the bound has passed (one unkillable in D-state) is could-not-tell,
// and the teardown stops.
func (p *Provider) stopVMMByCgroup(ctx context.Context, j jail, observe bool, state cgroupState) error {
	if state == cgroupEmpty {
		if observe {
			p.noteEndedFirst(j)
		}

		return nil
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("firecracker: stop the microVM %s was canceled before killing it: %w", j.id, err)
	}

	// BEFORE THE KILL, so a destroy retried after it finds billet's mark and does not count
	// the guest as having ended first.
	p.markStopping(j)

	if err := p.cgroupKillFn(j); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, exitWait)
	defer cancel()

	ticker := time.NewTicker(cgroupReleasePoll)
	defer ticker.Stop()

	for {
		state, err := p.cgroupStateFn(j)
		if err != nil {
			return fmt.Errorf("firecracker: whether the microVM %s was killed could not be told: %w", j.id, err)
		}

		// ONLY AN EMPTY CGROUP IS THE VMM'S END: one gone since the kill was removed by
		// something other than this teardown, which says nothing of what it held.
		switch state {
		case cgroupEmpty:
			return nil
		case cgroupAbsent:
			return fmt.Errorf("firecracker: the cgroup of the microVM %s was killed and is gone, removed by "+
				"something else, so whether it was emptied could not be told", j.id)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("firecracker: the cgroup of the microVM %s was killed and still holds a process: %w",
				j.id, ctx.Err())
		case <-ticker.C:
		}
	}
}

// cgroupMayHold says whether j's cgroup holds, or may hold, a process: a cgroup that cannot be
// read is could-not-tell, which is yes.
func (p *Provider) cgroupMayHold(j jail) bool {
	state, err := p.cgroupStateFn(j)

	return err != nil || state == cgroupPopulated
}
