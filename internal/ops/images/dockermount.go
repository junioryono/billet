package images

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// A mount a pull recorded is taken down only once it is proved to be one: the record
// is a file under node.state_dir, which the node's service account can write, while the
// reclaim runs as root. Proved by what the kernel says of the mount itself, reached
// without following a link (measured on Linux 6.8, 2026-11-30: openat2 with
// RESOLVE_NO_SYMLINKS refuses a path through one with ELOOP; statx names the mount id
// /proc/self/mountinfo lists; an unmount through the descriptor answers EBUSY, since
// the descriptor pins the mount, and a lazy detach through it removes the mount, the
// loop device going with the descriptor's close).

// mountEntry is one line of /proc/self/mountinfo, as far as a reclaim reads it.
type mountEntry struct {
	point, options, fstype, source string
}

// loopDevice is the only source a pull's mount has.
var loopDevice = regexp.MustCompile(`^/dev/loop\d+$`)

// errNotAPullsMount refuses a mount that is not one a pull made, whatever the record
// says.
var errNotAPullsMount = errors.New("is not a mount a pull made")

// findMount returns the mountinfo line of the mount whose id is id. A line it cannot
// read is an error, never a line skipped. SPLIT ON THE ASCII SPACE ALONE: the kernel
// escapes a space, a tab, a newline and a backslash in a path and nothing else, so any
// other white space is a path's own.
func findMount(mountinfo []byte, id uint64) (mountEntry, bool, error) {
	for _, line := range strings.Split(strings.TrimSuffix(string(mountinfo), "\n"), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) < 10 {
			return mountEntry{}, false, fmt.Errorf("a mountinfo line has %d fields", len(fields))
		}

		got, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return mountEntry{}, false, fmt.Errorf("a mountinfo line's id: %w", err)
		}

		if got != id {
			continue
		}

		sep := -1

		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i

				break
			}
		}

		if sep < 0 || sep+2 >= len(fields) {
			return mountEntry{}, false, fmt.Errorf("mount %d's mountinfo line has no filesystem", id)
		}

		point, err := unescapeMount(fields[4])
		if err != nil {
			return mountEntry{}, false, err
		}

		source, err := unescapeMount(fields[sep+2])
		if err != nil {
			return mountEntry{}, false, err
		}

		return mountEntry{point: point, options: fields[5], fstype: fields[sep+1], source: source}, true, nil
	}

	return mountEntry{}, false, nil
}

// unescapeMount undoes mountinfo's octal escapes of a space, a tab, a newline and a
// backslash.
func unescapeMount(s string) (string, error) {
	var b strings.Builder

	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])

			continue
		}

		if i+4 > len(s) {
			return "", fmt.Errorf("mountinfo escape cut short in %q", s)
		}

		n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
		if err != nil {
			return "", fmt.Errorf("mountinfo escape in %q: %w", s, err)
		}

		b.WriteByte(byte(n))
		i += 3
	}

	return b.String(), nil
}

// judgeRecordedMount says whether the mount at mnt is one a pull made: mounted at
// exactly that path, ext4, read-only, from a loop device whose file is in the same
// staging directory as the mount point.
func judgeRecordedMount(entry mountEntry, mnt, backing string) error {
	// A FILE REMOVED SINCE stays named, with " (deleted)" after its base, in its
	// staging all the same.
	backing = strings.TrimSuffix(backing, "\n")

	switch {
	case entry.point != mnt:
		return fmt.Errorf("%s %w: the kernel has it at another path", mnt, errNotAPullsMount)
	case entry.fstype != "ext4":
		return fmt.Errorf("%s %w: it is not ext4", mnt, errNotAPullsMount)
	case !loopDevice.MatchString(entry.source):
		return fmt.Errorf("%s %w: it is not on a loop device", mnt, errNotAPullsMount)
	case !strings.Contains(","+entry.options+",", ",ro,"):
		return fmt.Errorf("%s %w: it is not read-only", mnt, errNotAPullsMount)
	case filepath.Dir(backing) != filepath.Dir(mnt):
		return fmt.Errorf("%s %w: its loop device's file is not in its staging", mnt, errNotAPullsMount)
	default:
		return nil
	}
}

// mountsOf returns every mountinfo line. A line it cannot read is an error.
func mountsOf(mountinfo []byte) ([]mountEntry, error) {
	var entries []mountEntry

	for _, line := range strings.Split(strings.TrimSuffix(string(mountinfo), "\n"), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) < 10 {
			return nil, fmt.Errorf("a mountinfo line has %d fields", len(fields))
		}

		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("a mountinfo line's id: %w", err)
		}

		entry, found, err := findMount([]byte(line), id)
		if err != nil {
			return nil, err
		}

		if found {
			entries = append(entries, entry)
		}
	}

	return entries, nil
}

// standingElsewhere names a loop mount whose file is in dir, the staging a recorded
// mount point is in: the pull's image, mounted somewhere other than its record says
// (its staging renamed since, by root alone), which a path that answers "nothing here"
// does not prove gone. backingOf reads a loop device's file; a failure to read one
// could not tell.
func standingElsewhere(entries []mountEntry, dir string, backingOf func(string) (string, error)) (string, error) {
	for _, entry := range entries {
		if !loopDevice.MatchString(entry.source) {
			continue
		}

		backing, err := backingOf(entry.source)
		if err != nil {
			return "", fmt.Errorf("cannot read which file %s holds: %w", entry.source, err)
		}

		if filepath.Dir(strings.TrimSuffix(backing, "\n")) == dir {
			return entry.point, nil
		}
	}

	return "", nil
}
