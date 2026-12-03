package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
// hierarchy's root, the jailer's executable's name and the jail's id, where the jailer made it
// (removeCgroupAt). Nothing in the chroot names it. The mount id is the hierarchy's, which
// every path read beneath it must still be on.
func (p *Provider) vmmCgroup(j jail) (string, uint64, error) {
	root, mount, err := p.cgroupRoot()
	if err != nil {
		return "", 0, err
	}

	return filepath.Join(root, j.execName, j.id), mount, nil
}

// initCgroupNS is the initial cgroup namespace's link: its inode is fixed (the kernel's
// PROC_CGROUP_INIT_INO, 0xEFFFFFFB), whatever pid namespace reads it.
const initCgroupNS = "cgroup:[4026531835]"

// cgroupRoot is where this process sees the host's whole cgroup v2 hierarchy, proved so, not
// merely found, and that mount's id:
//   - the first cgroup2 line of /proc/self/mountinfo, the mount the jailer made its cgroups
//     on (it takes the first cgroup2 line of /proc/mounts, v1.16.1), must mount its
//     namespace's root ("/");
//   - this process's cgroup namespace must be the initial one, so that root is the host's
//     (not /proc/1's, which a pid namespace of the node's own makes its own);
//   - and the path must still be that mount, by its id, so nothing mounted over it or over
//     a directory above it answers for it.
//
// A view of a subtree, or one shadowed, would answer a VMM's cgroup absent while it runs
// elsewhere. What cannot be read is could-not-tell.
func (p *Provider) cgroupRoot() (string, uint64, error) {
	raw, err := os.ReadFile(p.procMountInfoPath)
	if err != nil {
		return "", 0, fmt.Errorf("firecracker: read the mount table %s: %w", p.procMountInfoPath, err)
	}

	for _, line := range strings.Split(string(raw), "\n") {
		head, tail, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}

		// SPLIT ON THE KERNEL'S OWN SEPARATOR, a space: it escapes only space, tab, newline and
		// backslash in a path, and strings.Fields would also split on any other Unicode space.
		fields, fs := strings.Split(head, " "), strings.Split(tail, " ")
		if len(fields) < 5 || fs[0] != "cgroup2" {
			continue
		}

		mount, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return "", 0, fmt.Errorf("firecracker: the mount table's cgroup2 line has no mount id: %w", err)
		}

		root := decodeMountPath(fields[4])

		if fields[3] != "/" {
			return "", 0, fmt.Errorf("firecracker: the cgroup2 mount at %s is of %s, not of the hierarchy's "+
				"root: %w", root, fields[3], errNotTheHierarchy)
		}

		switch ns, err := p.cgroupNS("/proc/self/ns/cgroup"); {
		case err != nil:
			return "", 0, fmt.Errorf("firecracker: whose cgroup namespace this process is in could not be told: %w",
				err)
		case ns != initCgroupNS:
			return "", 0, fmt.Errorf("firecracker: this process is in cgroup namespace %s, not the host's %s: %w",
				ns, initCgroupNS, errNotTheHierarchy)
		}

		if err := p.onTheHierarchy(root, mount); err != nil {
			return "", 0, err
		}

		return root, mount, nil
	}

	return "", 0, errors.New("firecracker: no cgroup-v2 hierarchy appears in the mount table")
}

// onTheHierarchy refuses a path that is not on the hierarchy's mount: something mounted over
// it, or over a directory above it. A mount id that cannot be read is could-not-tell.
func (p *Provider) onTheHierarchy(path string, mount uint64) error {
	got, err := p.mountIDFn(path)
	if err != nil {
		return fmt.Errorf("firecracker: which mount %s is on could not be told: %w", path, err)
	}

	if got != mount {
		return fmt.Errorf("firecracker: %s is on mount %d, not the cgroup2 hierarchy's %d: %w", path, got, mount,
			errNotTheHierarchy)
	}

	return nil
}

// errNotTheHierarchy says a cgroup2 mount is not the host's whole hierarchy.
var errNotTheHierarchy = errors.New("not the host's cgroup2 hierarchy")

// hadCgroupFile, in a jail's directory (root's, never the VMM's), says billet found its VMM's
// cgroup and asked it killed, and in which boot: a cgroup gone since in the same boot is one
// something else removed, never a VMM that had none, and one gone since a boot is gone with
// every process the host ran before it.
const hadCgroupFile = "billet-cgroup"

// bootID is this boot's id, which the kernel draws at each boot.
func (p *Provider) bootID() (string, error) {
	raw, err := os.ReadFile(p.bootIDPath)
	if err != nil {
		return "", fmt.Errorf("firecracker: read this boot's id: %w", err)
	}

	id := strings.TrimSpace(string(raw))
	if len(id) != 36 {
		return "", fmt.Errorf("firecracker: %s does not hold a boot id", p.bootIDPath)
	}

	return id, nil
}

// cgroupMark reads j's hadCgroupFile: whether billet found j's VMM's cgroup, and if it did,
// whether that was in this boot. One that cannot be read, or that names no boot, is
// could-not-tell.
func (p *Provider) cgroupMark(j jail) (bool, bool, error) {
	raw, err := os.ReadFile(filepath.Join(j.dir(), hadCgroupFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}

	if err != nil {
		return false, false, fmt.Errorf("firecracker: read whether the microVM %s had a cgroup: %w", j.id, err)
	}

	now, err := p.bootID()
	if err != nil {
		return false, false, err
	}

	recorded := strings.TrimSpace(string(raw))
	if len(recorded) != len(now) {
		return false, false, fmt.Errorf("firecracker: the record that the microVM %s had a cgroup names no boot",
			j.id)
	}

	return true, recorded == now, nil
}

// cgroupStateOf reads j's cgroup's cgroup.events. A file that cannot be read, or that says
// nothing of whether the cgroup is populated, is could-not-tell.
func (p *Provider) cgroupStateOf(j jail) (cgroupState, error) {
	dir, mount, err := p.vmmCgroup(j)
	if err != nil {
		return 0, err
	}

	raw, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		// A CGROUP'S DIRECTORY ALWAYS HOLDS ITS EVENTS, so only the directory's own absence is
		// the cgroup's, and only on the hierarchy: the executable's directory, if it is there,
		// must be on its mount (the root already is).
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
			return 0, fmt.Errorf("firecracker: %s has no cgroup.events: %w", dir, err)
		}

		parent := filepath.Dir(dir)
		if _, statErr := os.Lstat(parent); errors.Is(statErr, os.ErrNotExist) {
			return cgroupAbsent, nil
		}

		if err := p.onTheHierarchy(parent, mount); err != nil {
			return 0, err
		}

		return cgroupAbsent, nil
	}

	if err != nil {
		return 0, fmt.Errorf("firecracker: read the cgroup of %s: %w", j.id, err)
	}

	// WHAT WAS READ IS THE HIERARCHY'S, NOT A MOUNT OVER THE CGROUP'S DIRECTORY.
	if err := p.onTheHierarchy(dir, mount); err != nil {
		return 0, err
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
	dir, mount, err := p.vmmCgroup(j)
	if err != nil {
		return err
	}

	if err := p.onTheHierarchy(dir, mount); err != nil {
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
	// the guest as having ended first; and that it had a cgroup, in this boot, so a retry that
	// finds it gone holds rather than read the VMM by its chroot. Not synced: a crash that loses
	// it is a boot, which ends the VMM, and the pid file's word is then the truth.
	p.markStopping(j)

	boot, err := p.bootID()
	if err != nil {
		return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
	}

	if err := os.WriteFile(filepath.Join(j.dir(), hadCgroupFile), []byte(boot+"\n"), 0o600); err != nil {
		return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
	}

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

// cgroupKnown is what j's cgroup says of its VMM, for a reader that decides nothing it cannot
// take back (a listing, a guard ahead of a stop that proves again):
//   - cgroupPopulated for one that holds a process, or cannot be read, or is gone since
//     billet found it in this boot, or whose record cannot be read: a VMM that may run;
//   - cgroupEmpty for one emptied, or gone since billet found it in an earlier boot: a VMM
//     that has ended;
//   - cgroupAbsent for one there never was, which only the pid file tells of.
func (p *Provider) cgroupKnown(j jail) cgroupState {
	state, err := p.cgroupStateFn(j)

	switch {
	case err != nil:
		return cgroupPopulated
	case state != cgroupAbsent:
		return state
	}

	switch marked, sameBoot, err := p.cgroupMark(j); {
	case err != nil, marked && sameBoot:
		return cgroupPopulated
	case marked:
		return cgroupEmpty
	}

	return cgroupAbsent
}
