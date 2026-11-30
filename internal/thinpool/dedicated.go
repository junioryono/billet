package thinpool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// sysfsRoot and procRoot are where the kernel's tables are read; a test stands
// trees in.
var (
	sysfsRoot = "/sys"
	procRoot  = "/proc"
)

// ProveDedicated proves the pool's devices are on drives of their own (ADR-033):
// for each device, the whole drive it is on carries at most a partition table, and
// nothing holds or mounts it; every partition of that drive is either one of the
// pool's devices, held by nothing but the pool, or carries no signature (no
// filesystem, RAID, LVM or BlueStore label), is held by nothing and is mounted
// nowhere, and neither is used as swap.
//
// ABSENCE OF A MOUNT IS NOT PROOF: a raw BlueStore OSD and a spare partition of the
// system drive each have none, so every partition is asked what it holds. The
// pool's own devices are not asked, since a guest's data can sit at any of their
// offsets; the metadata is proved the pool's by its superblock (Activate). Could
// not tell, for any of it, refuses.
func ProveDedicated(ctx context.Context, run Runner, p *Pool) error {
	used, err := inUse()
	if err != nil {
		return err
	}

	own := map[string]bool{}
	disks := map[string]bool{}

	for _, device := range []string{p.Metadata, p.Data} {
		name, err := kernelName(device)
		if err != nil {
			return err
		}

		own[name] = true

		disk, err := wholeDisk(name)
		if err != nil {
			return err
		}

		disks[disk] = true
	}

	for _, disk := range sortedKeys(disks) {
		if err := proveDrive(ctx, run, disk, own, p.Name, used); err != nil {
			return err
		}
	}

	return nil
}

// ProveBlank proves a whole drive holds nothing billet would erase by making a pool
// on it: no signature on it or any partition, nothing holding or mounting either,
// and no swap. It answers the drive's kernel name.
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

	return name, proveDrive(ctx, run, name, nil, "", used)
}

// proveDrive judges one whole drive and its partitions.
func proveDrive(ctx context.Context, run Runner, disk string, own map[string]bool, pool string,
	used map[string]bool,
) error {
	if err := provePhysical(disk); err != nil {
		return err
	}

	// A WHOLE DRIVE THAT IS ITSELF ONE OF THE POOL'S DEVICES is judged as the pool's
	// partitions are: the pool may hold it, and what its data holds is the guests'.
	if own[disk] {
		return proveUnheld(disk, pool, used)
	}

	if err := proveUnheld(disk, "", used); err != nil {
		return err
	}

	if err := proveUnsigned(ctx, run, disk, true); err != nil {
		return err
	}

	parts, err := partitions(disk)
	if err != nil {
		return err
	}

	for _, part := range parts {
		if own[part] {
			if err := proveUnheld(part, pool, used); err != nil {
				return err
			}

			continue
		}

		if err := proveUnheld(part, "", used); err != nil {
			return err
		}

		if err := proveUnsigned(ctx, run, part, false); err != nil {
			return err
		}
	}

	return nil
}

// kernelName is the kernel's name for a block device a path names, through any
// symlink (a /dev/disk/by-partlabel name is one).
func kernelName(device string) (string, error) {
	resolved, err := filepath.EvalSymlinks(device)
	if err != nil {
		return "", fmt.Errorf("thinpool: resolve %s: %w", device, err)
	}

	name := filepath.Base(resolved)
	if _, err := os.Stat(filepath.Join(sysfsRoot, "class", "block", name)); err != nil {
		return "", fmt.Errorf("thinpool: %s is %s, which the kernel lists as no block device: %w", device, name, err)
	}

	return name, nil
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

// provePhysical refuses a drive that is itself made of other devices (an md array,
// a device-mapper target): a pool goes on a drive, not on something else's volume.
func provePhysical(disk string) error {
	slaves, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "block", disk, "slaves"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: whether %s is made of other devices cannot be told: %w", disk, err)
	case len(slaves) > 0:
		return fmt.Errorf("thinpool: %s is made of other devices, not a drive of its own", disk)
	}

	return nil
}

// partitions lists a drive's partitions by kernel name.
func partitions(disk string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "block", disk))
	if err != nil {
		return nil, fmt.Errorf("thinpool: list the partitions of %s: %w", disk, err)
	}

	var parts []string

	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(sysfsRoot, "class", "block", disk, e.Name(), "partition")); err == nil {
			parts = append(parts, e.Name())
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

// proveUnsigned refuses a device blkid finds a signature on: a filesystem, RAID,
// LVM or BlueStore label, or, on a partition, a partition table of its own. A
// whole drive may carry its partition table.
//
// MEASURED on util-linux's blkid -p (kernel 7.0, 2026-11-30): a blank drive exits
// 2 and prints nothing; a partitioned one exits 0 with PTTYPE alone; a blank
// partition exits 0 with only PART_ENTRY_ fields; an ext4 partition adds TYPE.
func proveUnsigned(ctx context.Context, run Runner, name string, disk bool) error {
	out, err := run(ctx, "blkid", "-p", "-o", "export", "/dev/"+name)
	if err != nil {
		if exitStatus(err) == 2 {
			return nil
		}

		return fmt.Errorf("thinpool: what %s holds cannot be told: %w", name, err)
	}

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		key, value, _ := strings.Cut(scanner.Text(), "=")

		switch {
		case key == "TYPE" || key == "USAGE":
			return fmt.Errorf("thinpool: %s holds %s, so the drive is not billet's alone", name, value)
		case key == "PTTYPE" && !disk:
			return fmt.Errorf("thinpool: %s holds a %s partition table of its own", name, value)
		}
	}

	return scanner.Err()
}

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

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}
