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
	"github.com/junioryono/billet/internal/regularfile"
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

	// AND A KERNEL THAT KILLS A CGROUP WHOLE: one that offers cgroup.kill (5.14), and, once a
	// jailer has made this executable's cgroup, the first beneath the root (which has none),
	// its file.
	if err := p.killsCgroups(); err != nil {
		return err
	}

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

// killsCgroups refuses a kernel older than 5.14, which offers no cgroup.kill. A release that
// cannot be read is could-not-tell.
func (p *Provider) killsCgroups() error {
	release, err := p.kernelRelease()
	if err != nil {
		return fmt.Errorf("firecracker: which kernel this is could not be told: %w", err)
	}

	var major, minor int
	if _, err := fmt.Sscanf(release, "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("firecracker: the kernel release %q could not be read: %w", release, err)
	}

	if major < 5 || (major == 5 && minor < 14) {
		return fmt.Errorf("firecracker: kernel %s offers no cgroup.kill (5.14), so no microVM it ran could be "+
			"killed as a group", release)
	}

	return nil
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

// parseBootID reads a boot id and at most one newline after it, and nothing else: a value
// that only looks like another boot's must never be read as one.
func parseBootID(raw []byte) (string, error) {
	id := strings.TrimSuffix(string(raw), "\n")
	if !bootIDGrammar.MatchString(id) {
		return "", errors.New("it does not hold a boot id")
	}

	return id, nil
}

// bootID is this boot's id, which the kernel draws at each boot.
func (p *Provider) bootID() (string, error) {
	raw, err := os.ReadFile(p.bootIDPath)
	if err == nil {
		var id string
		if id, err = parseBootID(raw); err == nil {
			return id, nil
		}
	}

	return "", fmt.Errorf("firecracker: read this boot's id from %s: %w", p.bootIDPath, errors.Join(errBootUnknown, err))
}

// pendingCgroupFile, in a jail's directory, is the boot its claim was made in, written whole
// and synced before any VMM exists: what a stop that finds the VMM's cgroup publishes as
// hadCgroupFile by a rename, which makes no new inode and writes no data a VMM could have
// taken the room for on the jail's filesystem, and leaves the one name or the other, never a
// torn record.
const pendingCgroupFile = "billet-cgroup-boot"

// readJailBoot reads a boot id billet recorded in j's directory: a regular file, never a link,
// a FIFO or a device, of a boot id and nothing else.
//
// ABSENCE IS ONLY THE OPEN'S: a failure to read a record that was opened is could-not-tell,
// never a record that is not there, whatever errno it carries.
func readJailBoot(path string) (string, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, os.ErrNotExist) {
		// AND THE NAME AGREES: an ENOENT from anything but the lookup is no absence.
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf("%w %s: %s", errRecordUnread, path, errors.Join(err, statErr).Error())
		}
	}

	if err != nil {
		return "", err
	}

	raw, err := regularfile.ReadAllLimited(f, path, 64)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("%w %s: %s", errRecordUnread, path, err.Error())
	}

	id, err := parseBootID(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}

	return id, nil
}

// writeCgroupPending records the boot j's claim is made in, whole and synced (the claim's).
func (p *Provider) writeCgroupPending(j jail) error {
	boot, err := p.bootID()
	if err != nil {
		return err
	}

	// STAGED AND RENAMED INTO PLACE, so a claim cut short leaves it whole or absent, never torn:
	// absent is a claim no VMM was started from, and a torn one would hold every teardown.
	staged := filepath.Join(j.dir(), pendingCgroupFile+".new")

	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("firecracker: record the boot %s is claimed in: %w", j.dir(), err)
	}

	if _, err := f.WriteString(boot + "\n"); err != nil {
		return errors.Join(fmt.Errorf("firecracker: write the boot %s is claimed in: %w", j.dir(), err), f.Close())
	}

	if err := p.syncFile(f); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync the boot %s is claimed in: %w", j.dir(), err), f.Close())
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("firecracker: close the boot %s is claimed in: %w", j.dir(), err)
	}

	if err := os.Rename(staged, filepath.Join(j.dir(), pendingCgroupFile)); err != nil {
		return fmt.Errorf("firecracker: record the boot %s is claimed in: %w", j.dir(), err)
	}

	if err := p.syncDir(j.dir()); err != nil {
		return fmt.Errorf("firecracker: sync the boot %s is claimed in: %w", j.dir(), err)
	}

	return nil
}

// cgroupMark reads j's records for a cgroup that is not there: whether billet found its VMM's
// cgroup, or claimed the jail, in a boot, and whether that was this boot. Neither record is no
// cgroup found, which needs no boot read; one that cannot be read, is not a regular file, or
// holds anything but a boot id, and both at once (which no rename leaves), are could-not-tell.
//
// WITH NONE PUBLISHED, THE CLAIM'S PENDING RECORD SPEAKS FOR AN EARLIER BOOT: the launch that
// claims a jail is the one that starts its VMM, so a jail claimed in an earlier boot had its
// VMM in that boot, and it went with it, as one recorded there did. One claimed in this boot
// with no cgroup found is no cgroup found.
func (p *Provider) cgroupMark(j jail) (bool, bool, error) {
	// THE PENDING RECORD FIRST: a publication between the two reads then shows both, which is
	// could-not-tell, never neither.
	claimed, pendingErr := readJailBoot(filepath.Join(j.dir(), pendingCgroupFile))
	recorded, finalErr := readJailBoot(filepath.Join(j.dir(), hadCgroupFile))

	for _, err := range []error{finalErr, pendingErr} {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false, fmt.Errorf("firecracker: read whether the microVM %s had a cgroup: %w", j.id, err)
		}
	}

	final, pending := finalErr == nil, pendingErr == nil

	switch {
	case !final && !pending:
		return false, false, nil
	case final && pending:
		return false, false, fmt.Errorf("firecracker: the microVM %s has both cgroup records: %w", j.id,
			errBootContradiction)
	}

	now, err := p.bootID()
	if err != nil {
		return false, false, err
	}

	if final {
		return true, recorded == now, nil
	}

	if claimed == now {
		return false, false, nil
	}

	return true, false, nil
}

// errCgroupUnproved is a cgroup that is there but not proved this jail's VMM's: its records,
// or this boot's id, could not be read, or they say another boot, or a claim cut short started
// no VMM. Nothing in it is this teardown's to kill, and its release holds.
var errCgroupUnproved = errors.New("the cgroup is not proved this jail's microVM's")

// errRecordUnread is a record that was opened and could not be read.
var errRecordUnread = errors.New("could not read the opened record")

// errClaimCutShort is a staged claim record and no other: the claim stopped before its record
// was in place, so no VMM was started from it, and a cgroup at its path is not its VMM's.
var errClaimCutShort = errors.New("its claim was cut short before any microVM was started from it")

// errBootUnknown is this boot's id unread: whether a record beside a cgroup is a contradiction
// could not be told.
var errBootUnknown = errors.New("this boot's id could not be read")

// errBootContradiction is a record of another boot beside a cgroup that is there: the cgroup is
// not this jail's VMM's, whose launch made the claim in the boot it ran in; another jail of the
// same id under another chroot base resolves to the same cgroup.
var errBootContradiction = errors.New("its cgroup is there and its jail was claimed or recorded in another boot")

// checkCgroupRecords proves j's records name this boot beside a cgroup that is there, and says
// which there is: published, pending, or neither (a jail from before the claim made one).
// Anything else is errCgroupUnproved.
func (p *Provider) checkCgroupRecords(j jail) (string, bool, bool, error) {
	unproved := func(err error) (string, bool, bool, error) {
		return "", false, false, fmt.Errorf("firecracker: the microVM %s: %w", j.id,
			errors.Join(errCgroupUnproved, err))
	}

	boot, err := p.bootID()
	if err != nil {
		return unproved(err)
	}

	_, stagedErr := os.Lstat(filepath.Join(j.dir(), pendingCgroupFile+".new"))
	claimed, pendingErr := readJailBoot(filepath.Join(j.dir(), pendingCgroupFile))
	recorded, finalErr := readJailBoot(filepath.Join(j.dir(), hadCgroupFile))

	for _, err := range []error{finalErr, pendingErr, stagedErr} {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return unproved(fmt.Errorf("read its cgroup records: %w", err))
		}
	}

	final, pending, staged := finalErr == nil, pendingErr == nil, stagedErr == nil

	switch {
	case final && pending, final && recorded != boot, pending && claimed != boot:
		return unproved(errBootContradiction)
	case staged && !final && !pending:
		// A CLAIM CUT SHORT before its record was in place started no VMM, so the cgroup is
		// not one this jail's launch made.
		return unproved(errClaimCutShort)
	}

	return boot, final, pending, nil
}

// markCgroup records in j's directory that billet found its VMM's cgroup in this boot, durably,
// before anything is killed, once checkCgroupRecords proves the cgroup this jail's:
//   - already recorded in this boot, it is synced again, since a publication whose directory
//     sync failed is visible and not yet durable;
//   - otherwise the claim's pending record is renamed into place;
//   - a jail from before the claim made one gets a record installed whole.
//
// An error wrapping errCgroupUnproved is a cgroup not proved this jail's; any other is a record
// that could not be published, of a cgroup that is.
func (p *Provider) markCgroup(j jail) error {
	boot, final, pending, err := p.checkCgroupRecords(j)
	if err != nil {
		return err
	}

	switch {
	case final:
	case pending:
		if err := os.Rename(filepath.Join(j.dir(), pendingCgroupFile), filepath.Join(j.dir(), hadCgroupFile)); err != nil {
			return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
		}
	default:
		if _, err := (durablefile.Installer{}).Install(j.dir(), hadCgroupFile, 0o600, func(w io.Writer) error {
			_, err := io.WriteString(w, boot+"\n")

			return err
		}); err != nil {
			return fmt.Errorf("firecracker: record that the microVM %s has a cgroup: %w", j.id, err)
		}
	}

	if err := p.syncDir(j.dir()); err != nil {
		return fmt.Errorf("firecracker: sync the record that the microVM %s has a cgroup: %w", j.id, err)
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
		return fmt.Errorf("firecracker: %s has no cgroup.kill (a kernel before 5.14, or a cgroup gone), so the "+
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
		// takes the cgroup, does not fall back to a pid file the VMM left. The VMM is proved
		// gone in this boot already, so a record that cannot be made (a filesystem the VMM
		// filled) is only said, never a hold, which would keep the jail that holds the room for
		// ever; the claim's own record still speaks for its boot. A cgroup not proved this
		// jail's holds.
		if err := p.markCgroup(j); errors.Is(err, errCgroupUnproved) {
			return err
		} else if err != nil {
			p.log.Warn("could not record that this microVM's cgroup was found emptied; a teardown retried "+
				"after a boot reads it by the boot its jail was claimed in", "runner", j.id, "error", err)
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
	// finds it gone holds rather than read the VMM by its chroot. A record that could not be
	// made holds the release, never the kill: the cgroup goes on refusing its removal while
	// it holds a process, so a kill without a record releases nothing.
	//
	// EXCEPT A CONTRADICTION, which says the cgroup is not this jail's VMM's: another jail of the
	// same id under another chroot base resolves to the same cgroup, so nothing is killed.
	//
	// AND ONE NOT PROVED THIS JAIL'S AT ALL: records or a boot that cannot be read rule no
	// contradiction out.
	markErr := p.markCgroup(j)
	if errors.Is(markErr, errCgroupUnproved) {
		return markErr
	}

	p.markStopping(j)

	if err := p.cgroupKillFn(j); err != nil {
		return errors.Join(markErr, err)
	}

	ctx, cancel := context.WithTimeout(ctx, exitWait)
	defer cancel()

	ticker := time.NewTicker(cgroupReleasePoll)
	defer ticker.Stop()

	for {
		state, err := p.cgroupStateFn(j)
		if err != nil {
			return errors.Join(markErr,
				fmt.Errorf("firecracker: whether the microVM %s was killed could not be told: %w", j.id, err))
		}

		// ONLY AN EMPTY CGROUP IS THE VMM'S END: one gone since the kill was removed by
		// something other than this teardown, which says nothing of what it held.
		switch state {
		case cgroupEmpty:
			return markErr
		case cgroupAbsent:
			return errors.Join(markErr, fmt.Errorf("firecracker: the cgroup of the microVM %s was killed and is "+
				"gone, removed by something else, so whether it was emptied could not be told", j.id))
		}

		select {
		case <-ctx.Done():
			return errors.Join(markErr, fmt.Errorf("firecracker: the cgroup of the microVM %s was killed and "+
				"still holds a process: %w", j.id, ctx.Err()))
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
