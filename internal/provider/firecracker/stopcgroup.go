package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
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
		// THE LINE THE JAILER TAKES: its pattern (v1.16.1) skips a cgroup2 mount whose source
		// is not lower-case letters and 2s, so this does too.
		fields, fs := strings.Split(head, " "), strings.Split(tail, " ")
		if len(fields) < 5 || len(fs) < 2 || fs[0] != "cgroup2" || !jailerSource.MatchString(fs[1]) {
			continue
		}

		mount, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return "", 0, fmt.Errorf("firecracker: the mount table's cgroup2 line has no mount id: %w", err)
		}

		root := decodeMountPath(fields[4])

		// A MOUNT POINT THE KERNEL ESCAPED is one the jailer reads undecoded, so the cgroups it
		// makes are not beneath the path this would prove.
		if root != fields[4] {
			return "", 0, fmt.Errorf("firecracker: the cgroup2 mount point %q is escaped, which the jailer "+
				"would not decode: %w", fields[4], errNotTheHierarchy)
		}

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

// jailerSource is the source the jailer's pattern accepts on a cgroup mount's line.
var jailerSource = regexp.MustCompile(`^[a-z2]*$`)

// stoppable is whether a microVM started now could be stopped: the hierarchy proved the
// host's, this executable's directory on it where it is there, and a boot to record.
func (p *Provider) stoppable() error {
	root, mount, err := p.cgroupRoot()
	if err != nil {
		return err
	}

	// AND A KERNEL THAT KILLS A CGROUP WHOLE (5.14), asked of this executable's cgroup, the
	// first beneath the root (which has no cgroup.kill), once a jailer has made it.
	if dir := filepath.Join(root, p.execName); !errors.Is(lstatErr(dir), os.ErrNotExist) {
		if err := p.onTheHierarchy(dir, mount); err != nil {
			return err
		}

		if err := lstatErr(filepath.Join(dir, "cgroup.kill")); err != nil {
			return fmt.Errorf("firecracker: %s has no cgroup.kill, which this kernel does not offer: %w", dir, err)
		}
	}

	_, err = p.bootID()

	return err
}

// lstatErr is os.Lstat's error alone.
func lstatErr(path string) error {
	_, err := os.Lstat(path)

	return err
}

// errNotTheHierarchy says a cgroup2 mount is not the host's whole hierarchy.
var errNotTheHierarchy = errors.New("not the host's cgroup2 hierarchy")

// hadCgroupFile, in a jail's directory (root's, never the VMM's), says billet found its VMM's
// cgroup, emptied or to be killed, and in which boot: a cgroup gone since in the same boot is one
// something else removed, never a VMM that had none, and one gone since a boot is gone with
// every process the host ran before it.
const hadCgroupFile = "billet-cgroup"

// bootIDGrammar is a boot id as the kernel writes one: a version-4 UUID in lower case.
var bootIDGrammar = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// readBootID reads a boot id from path, refusing a link and anything the kernel would not
// write: a value that only looks like another boot's must never be read as one.
func readBootID(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}

	raw := make([]byte, 64)
	n, err := io.ReadFull(f, raw)

	if closeErr := f.Close(); closeErr != nil {
		return "", closeErr
	}

	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}

	// NOTHING IS NOTHING RECORDED, which the caller judges; anything else must be a boot id.
	id := strings.TrimSuffix(string(raw[:n]), "\n")
	if id != "" && !bootIDGrammar.MatchString(id) {
		return "", fmt.Errorf("%s does not hold a boot id", path)
	}

	return id, nil
}

// bootID is this boot's id, which the kernel draws at each boot.
func (p *Provider) bootID() (string, error) {
	id, err := readBootID(p.bootIDPath)
	if err == nil && id == "" {
		err = errors.New("it is empty")
	}

	if err != nil {
		return "", fmt.Errorf("firecracker: read this boot's id: %w", err)
	}

	return id, nil
}

// cgroupMark reads j's hadCgroupFile: whether billet found j's VMM's cgroup, and if it did,
// whether that was in this boot. None, or the empty one its claim made, is no cgroup found;
// one that cannot be read, is a link, or holds anything but a boot id is could-not-tell.
func (p *Provider) cgroupMark(j jail) (bool, bool, error) {
	recorded, err := readBootID(filepath.Join(j.dir(), hadCgroupFile))
	if errors.Is(err, os.ErrNotExist) || (err == nil && recorded == "") {
		return false, false, nil
	}

	if err != nil {
		return false, false, fmt.Errorf("firecracker: read whether the microVM %s had a cgroup: %w", j.id, err)
	}

	now, err := p.bootID()
	if err != nil {
		return false, false, err
	}

	return true, recorded == now, nil
}

// markCgroup records in j's directory that billet found its VMM's cgroup in this boot, and
// syncs it.
//
// INTO THE FILE THE CLAIM MADE, never a new one: a VMM that escaped its chroot can use up
// the inodes of the filesystem its jail is on, and a record that needed one would then keep
// every VMM there from being killed. One small write at its start, synced, leaves it empty
// (no cgroup found, the pid file's word after the boot a crash is) or whole. A jail from
// before the claim made it gets one installed whole.
func (p *Provider) markCgroup(j jail) error {
	boot, err := p.bootID()
	if err != nil {
		return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
	}

	path := filepath.Join(j.dir(), hadCgroupFile)

	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := (durablefile.Installer{}).Install(j.dir(), hadCgroupFile, 0o600, func(w io.Writer) error {
			_, err := io.WriteString(w, boot+"\n")

			return err
		}); err != nil {
			return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
		}

		return nil
	}

	if err != nil {
		return fmt.Errorf("firecracker: open the record of the microVM %s's cgroup: %w", j.id, err)
	}

	_, err = f.WriteAt([]byte(boot+"\n"), 0)
	if err == nil {
		err = f.Sync()
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
	}

	return nil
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

	// WHAT WAS READ IS THE HIERARCHY'S, NOT A MOUNT OVER THE CGROUP'S DIRECTORY OR ITS FILE.
	for _, path := range []string{dir, filepath.Join(dir, "cgroup.events")} {
		if err := p.onTheHierarchy(path, mount); err != nil {
			return 0, err
		}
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

	kill := filepath.Join(dir, "cgroup.kill")

	f, err := os.OpenFile(kill, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err == nil {
		// THE FILE OPENED IS THE HIERARCHY'S, not one mounted over it.
		if err := p.onTheHierarchy(kill, mount); err != nil {
			return errors.Join(err, f.Close())
		}
	}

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
		// RECORDED TOO, so a teardown that fails after this and is retried after a boot, which
		// takes the cgroup, does not fall back to a pid file the VMM left.
		if err := p.markCgroup(j); err != nil {
			return err
		}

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
	// finds it gone holds rather than read the VMM by its chroot.
	if err := p.markCgroup(j); err != nil {
		return err
	}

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
