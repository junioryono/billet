package thinpool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// sysfsRoot, procRoot and devRoot are where the kernel's tables and device nodes are
// read; a test stands trees in.
var (
	sysfsRoot = "/sys"
	procRoot  = "/proc"
	devRoot   = "/dev"
)

// ProveDedicated proves the pool is what `billet node thin-pool init` made, on a
// drive of its own (ADR-033): its metadata and data are the only two partitions of
// one drive, labelled MetadataLabel and DataLabel; the drive carries nothing but its
// partition table, is no array, and nothing holds or mounts it; and nothing but the
// pool holds either partition, neither is mounted or used as swap, and the metadata
// carries no signature.
//
// THE SHAPE IS THE EVIDENCE THAT BINDS THE DATA TO THE METADATA. The metadata is
// proved the pool's by its superblock (Activate), but nothing in a pool's metadata
// names its data device, so a data path that resolved to another drive's partition
// (a second drive carrying the label, say) would be written over by guests. Two
// labelled partitions of one drive, and nothing else on it, is what init makes and
// what nothing else does.
//
// The data partition is not asked what it holds, since a guest's data can sit at any
// of its offsets. Could not tell, for any of it, refuses.
func ProveDedicated(ctx context.Context, run Runner, p *Pool) (Proved, error) {
	used, err := inUse()
	if err != nil {
		return Proved{}, err
	}

	meta, err := kernelName(p.Metadata)
	if err != nil {
		return Proved{}, err
	}

	data, err := kernelName(p.Data)
	if err != nil {
		return Proved{}, err
	}

	drive, err := wholeDisk(meta)
	if err != nil {
		return Proved{}, err
	}

	if dataDrive, err := wholeDisk(data); err != nil {
		return Proved{}, err
	} else if dataDrive != drive || meta == drive || data == drive || meta == data {
		return Proved{}, fmt.Errorf("thinpool: the pool's metadata (%s) and data (%s) are not two partitions of "+
			"one drive, which is what `billet node thin-pool init` makes", meta, data)
	}

	seq, err := DiskSeq(drive)
	if err != nil {
		return Proved{}, err
	}

	parts, err := partitions(drive)
	if err != nil {
		return Proved{}, err
	}

	if len(parts) != 2 || !slices.Contains(parts, meta) || !slices.Contains(parts, data) {
		return Proved{}, fmt.Errorf("thinpool: %s holds partitions %v, not the pool's two alone, so the drive is "+
			"not billet's alone", drive, parts)
	}

	if err := proveDrive(ctx, run, drive, used); err != nil {
		return Proved{}, err
	}

	for _, part := range []struct{ name, label string }{{meta, MetadataLabel}, {data, DataLabel}} {
		fields, _, err := blkid(ctx, run, part.name)
		if err != nil {
			return Proved{}, err
		}

		if fields["PART_ENTRY_NAME"] != part.label {
			return Proved{}, fmt.Errorf("thinpool: %s is labelled %q, not %q", part.name, fields["PART_ENTRY_NAME"],
				part.label)
		}

		if part.label == MetadataLabel && (fields["TYPE"] != "" || fields["PTTYPE"] != "") {
			return Proved{}, fmt.Errorf("thinpool: the pool's metadata %s holds %s%s", part.name, fields["TYPE"],
				fields["PTTYPE"])
		}

		// ANOTHER STORE'S LABEL ON THE DATA is a partition given to it since the pool
		// was made: an OSD, an LVM volume group, an array, an encrypted volume or
		// swap. A guest's own data can sit at any offset of the data and could
		// carry one of these, which only refuses the node's start: the safe
		// direction.
		if part.label == DataLabel && slices.Contains(foreignStores, fields["TYPE"]) {
			return Proved{}, fmt.Errorf("thinpool: the pool's data %s holds %s, so another store has it",
				part.name, fields["TYPE"])
		}

		if err := proveUnheld(part.name, p.Name, used); err != nil {
			return Proved{}, err
		}
	}

	if again, err := DiskSeq(drive); err != nil || again != seq {
		return Proved{}, fmt.Errorf("thinpool: %s was attached again while it was proved (diskseq %s, then %s): %w",
			drive, seq, again, err)
	}

	return Proved{Metadata: filepath.Join(devRoot, meta), Data: filepath.Join(devRoot, data), DiskSeq: seq}, nil
}

// Proved is a pool ProveDedicated proved: its two partitions by kernel path, and the
// drive's diskseq, which names one attachment of it.
type Proved struct {
	Metadata, Data string
	DiskSeq        string
}

// foreignStores are the signatures another store leaves on a partition it took.
var foreignStores = []string{"ceph_bluestore", "LVM2_member", "linux_raid_member", "crypto_LUKS", "swap",
	"zfs_member", "bcache"}

// DiskSeq is a whole drive's diskseq: the kernel's number for one attachment of it,
// which a drive removed and another attached under the same name does not share
// (measured on kernel 7.0: loop5 read 222, kept it through parted, and read 224
// attached again). A drive without one cannot be told from its replacement.
func DiskSeq(drive string) (string, error) {
	b, err := os.ReadFile(filepath.Join(sysfsRoot, "class", "block", drive, "diskseq"))
	if err != nil {
		return "", fmt.Errorf("thinpool: read %s's diskseq, which tells it from a drive attached in its place: %w",
			drive, err)
	}

	return strings.TrimSpace(string(b)), nil
}

// ProveBlank proves a whole drive holds nothing billet would erase by making a pool
// on it: no signature on it or any partition, nothing holding or mounting either, no
// swap, and no array. It answers the drive's kernel name.
func ProveBlank(ctx context.Context, run Runner, device string) (string, error) {
	name, err := kernelName(device)
	if err != nil {
		return "", err
	}

	if disk, err := wholeDisk(name); err != nil {
		return "", err
	} else if disk != name {
		return "", fmt.Errorf("thinpool: %s is a partition of %s; a pool is made on a whole drive", device, disk)
	}

	used, err := inUse()
	if err != nil {
		return "", err
	}

	if err := proveDrive(ctx, run, name, used); err != nil {
		return "", err
	}

	parts, err := partitions(name)
	if err != nil {
		return "", err
	}

	for _, part := range parts {
		if err := proveUnheld(part, "", used); err != nil {
			return "", err
		}

		fields, blank, err := blkid(ctx, run, part)
		if err != nil {
			return "", err
		}

		if !blank && (fields["TYPE"] != "" || fields["USAGE"] != "" || fields["PTTYPE"] != "") {
			return "", fmt.Errorf("thinpool: %s holds %s%s, so the drive is not blank", part, fields["TYPE"],
				fields["PTTYPE"])
		}
	}

	return name, nil
}

// proveDrive judges a whole drive itself: no array, nothing holding or mounting it,
// and no signature but a partition table.
func proveDrive(ctx context.Context, run Runner, drive string, used map[string]bool) error {
	slaves, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "block", drive, "slaves"))
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("thinpool: whether %s is made of other devices cannot be told: %w", drive, err)
	case len(slaves) > 0:
		return fmt.Errorf("thinpool: %s is made of other devices, not a drive of its own", drive)
	}

	if err := proveUnheld(drive, "", used); err != nil {
		return err
	}

	fields, blank, err := blkid(ctx, run, drive)
	if err != nil {
		return err
	}

	if !blank && (fields["TYPE"] != "" || fields["USAGE"] != "") {
		return fmt.Errorf("thinpool: %s holds %s, so the drive is not billet's alone", drive, fields["TYPE"])
	}

	return nil
}

// kernelName is the kernel's name for the block device a path names, through any
// symlink (a /dev/disk/by-partlabel name is one), proved by the device number: the
// path must be a block device whose number is the one sysfs records for that name.
func kernelName(device string) (string, error) {
	resolved, err := filepath.EvalSymlinks(device)
	if err != nil {
		return "", fmt.Errorf("thinpool: resolve %s: %w", device, err)
	}

	name := filepath.Base(resolved)
	if err := sameDevice(resolved, name); err != nil {
		return "", fmt.Errorf("thinpool: %s: %w", device, err)
	}

	return name, nil
}

// sameDevice proves the node at path is the block device the kernel calls name.
func sameDevice(path, name string) error {
	number, err := deviceNumber(path)
	if err != nil {
		return err
	}

	recorded, err := os.ReadFile(filepath.Join(sysfsRoot, "class", "block", name, "dev"))
	if err != nil {
		return fmt.Errorf("the kernel lists no block device %s: %w", name, err)
	}

	if strings.TrimSpace(string(recorded)) != number {
		return fmt.Errorf("%s is device %s, and the kernel's %s is %s", path, number, name,
			strings.TrimSpace(string(recorded)))
	}

	return nil
}

// wholeDisk is the drive a block device is on: itself, or the parent of a partition.
func wholeDisk(name string) (string, error) {
	entry := filepath.Join(sysfsRoot, "class", "block", name)

	if _, err := os.Stat(filepath.Join(entry, "partition")); errors.Is(err, os.ErrNotExist) {
		return name, nil
	} else if err != nil {
		return "", fmt.Errorf("thinpool: whether %s is a partition cannot be told: %w", name, err)
	}

	resolved, err := filepath.EvalSymlinks(entry)
	if err != nil {
		return "", fmt.Errorf("thinpool: resolve the kernel's entry for %s: %w", name, err)
	}

	return filepath.Base(filepath.Dir(resolved)), nil
}

// partitions lists a drive's partitions by kernel name. An entry whose partition
// marker cannot be read refuses the listing: it could be a partition.
func partitions(disk string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "block", disk))
	if err != nil {
		return nil, fmt.Errorf("thinpool: list the partitions of %s: %w", disk, err)
	}

	var parts []string

	for _, e := range entries {
		_, err := os.Stat(filepath.Join(sysfsRoot, "class", "block", disk, e.Name(), "partition"))

		switch {
		case err == nil:
			parts = append(parts, e.Name())
		// ENOTDIR IS AN ATTRIBUTE FILE (dev, size), which has nothing under it.
		case !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			return nil, fmt.Errorf("thinpool: whether %s's %s is a partition cannot be told: %w", disk, e.Name(), err)
		}
	}

	return parts, nil
}

// proveUnheld refuses a device something holds (a device-mapper target, an md
// array), other than the pool named pool, or that is mounted or used as swap.
func proveUnheld(name, pool string, used map[string]bool) error {
	entry := filepath.Join(sysfsRoot, "class", "block", name)

	holders, err := os.ReadDir(filepath.Join(entry, "holders"))
	if err != nil {
		return fmt.Errorf("thinpool: what holds %s cannot be told: %w", name, err)
	}

	for _, h := range holders {
		dmName, err := os.ReadFile(filepath.Join(sysfsRoot, "class", "block", h.Name(), "dm", "name"))
		if pool != "" && err == nil && strings.TrimSpace(string(dmName)) == pool {
			continue
		}

		return fmt.Errorf("thinpool: %s is held by %s, so the drive is not billet's alone", name, h.Name())
	}

	number, err := os.ReadFile(filepath.Join(entry, "dev"))
	if err != nil {
		return fmt.Errorf("thinpool: read the device number of %s: %w", name, err)
	}

	if used[strings.TrimSpace(string(number))] || used[name] {
		return fmt.Errorf("thinpool: %s is mounted or used as swap, so the drive is not billet's alone", name)
	}

	return nil
}

// blkid reads what blkid finds on a device, and whether it found nothing at all.
//
// MEASURED on util-linux 2.39.3's blkid -p (kernel 7.0, 2026-11-30): a blank drive
// exits 2 and prints nothing; a partitioned one exits 0 with PTTYPE alone; a blank
// partition exits 0 with only PART_ENTRY_ fields; an ext4 partition adds TYPE.
//
// ITS SILENCE IS NOT BLANKNESS ON ITS OWN: it exits 2, silently, for a path with no
// device behind it and for a device whose probes could not read, an ext4 device
// with an I/O error at bytes 4096 to 8191 or a VMFS one at 2 MiB answering exactly
// as a blank one. So the node is proved the kernel's device first, and blkid runs
// with libblkid's probe log (LIBBLKID_DEBUG=lowprobe), which says `read failed:
// Input/output error` and ends its probing loop with a negative status for a read
// that failed, wherever the probe read; a log naming a failure, or one in which the
// superblock and partition chains do not both end, is could not tell.
func blkid(ctx context.Context, run Runner, name string) (map[string]string, bool, error) {
	node := filepath.Join(devRoot, name)
	if err := sameDevice(node, name); err != nil {
		return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: %w", name, err)
	}

	out, err := run(ctx, "sh", "-c", blkidScript, "sh", node)
	blank := false

	if err != nil {
		if exitStatus(err) != 2 {
			return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: %w", name, err)
		}

		blank = true
	}

	fields := map[string]string{}
	ended := map[string]bool{}

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()

		if !probeLog.MatchString(line) {
			if key, value, ok := strings.Cut(line, "="); ok {
				fields[key] = value
			}

			continue
		}

		if strings.Contains(line, "read failed") {
			return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: blkid's probe failed to read "+
				"it (%s)", name, strings.TrimSpace(line))
		}

		if m := loopEnded.FindStringSubmatch(line); m != nil {
			if strings.HasPrefix(m[1], "failed=-") {
				return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: blkid's probe ended on an "+
					"error (%s)", name, strings.TrimSpace(line))
			}

			ended[m[2]] = true
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, false, err
	}

	// BOTH CHAINS MUST HAVE RUN TO THEIR END: a device blkid could not open logs
	// its start and no loop at all.
	if !ended["SUBLKS"] || !ended["PARTS"] {
		return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: blkid's probe log does not show "+
			"its superblock and partition probes ending", name)
	}

	if blank && len(fields) > 0 {
		return nil, false, fmt.Errorf("thinpool: what %s holds cannot be told: blkid exited 2 and printed %v", name,
			fields)
	}

	return fields, blank, nil
}

// blkidScript runs blkid -p on its argument with libblkid's probe log on, the log
// and the answer on one stream.
const blkidScript = `LIBBLKID_DEBUG=lowprobe exec blkid -p -o export "$1" 2>&1`

// probeLog is a line of libblkid's debug log, as opposed to one of blkid's answer.
var probeLog = regexp.MustCompile(`^\d+: libblkid: `)

// loopEnded is the probe log's line for a probing chain that ran to its end: what it
// found (type=...), nothing (failed=1), or an error (a negative status). Measured on
// util-linux 2.39.3: a blank drive and a blank partition each end their superblock
// (SUBLKS) and partition (PARTS) chains with failed=1 or type=gpt, an I/O error ends
// one with failed=-25, and a device blkid cannot open ends none.
//
// A probe whose seek fails logs nothing and counts as not found (libblkid's
// read_buffer clears errno there); a block device's seek fails only for an offset no
// probe asks, so that is the one silence this accepts.
var loopEnded = regexp.MustCompile(`leaving probing loop \((failed=-?\d+|type=[^)]*)\) \[(SUBLKS|PARTS) `)

// inUse is every block device mounted (by major:minor, from mountinfo) or used as
// swap (by kernel name, from /proc/swaps).
func inUse() (map[string]bool, error) {
	used := map[string]bool{}

	mounts, err := os.ReadFile(filepath.Join(procRoot, "self", "mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("thinpool: read what is mounted: %w", err)
	}

	for line := range strings.SplitSeq(string(mounts), "\n") {
		if fields := strings.Fields(line); len(fields) > 2 {
			used[fields[2]] = true
		}
	}

	swaps, err := os.ReadFile(filepath.Join(procRoot, "swaps"))
	if err != nil {
		return nil, fmt.Errorf("thinpool: read what is used as swap: %w", err)
	}

	for i, line := range strings.Split(string(swaps), "\n") {
		if fields := strings.Fields(line); i > 0 && len(fields) > 0 {
			if resolved, err := filepath.EvalSymlinks(fields[0]); err == nil {
				used[filepath.Base(resolved)] = true
			}

			used[filepath.Base(fields[0])] = true
		}
	}

	return used, nil
}

// exitStatus is a failed command's exit status, as a Runner reports it, or -1.
func exitStatus(err error) int {
	if exit, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok {
		return exit.ExitCode()
	}

	return -1
}
