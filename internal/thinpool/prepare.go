package thinpool

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// The partition labels a prepared drive carries, and the stable paths udev gives
// them, which a node's configuration names.
const (
	MetadataLabel = "billet-thin-metadata"
	DataLabel     = "billet-thin-data"
)

// byPartLabel is where udev links a partition by its label.
var byPartLabel = "/dev/disk/by-partlabel"

// Metadata sizes, in MiB: dm-thin's metadata device is at most 16 GiB, and a
// 64 KiB block's mapping costs tens of bytes, so 1/256 of the drive is generous up
// to that ceiling and never under a working floor.
const (
	minMetadataMiB = 256
	maxMetadataMiB = 16 << 10
)

// PrepareDrive gives a whole, blank drive to a pool: it proves the drive blank
// (ProveBlank), writes a GPT with a metadata and a data partition labelled
// MetadataLabel and DataLabel, waits for udev, and answers the two stable paths,
// proved to name this drive's new partitions. It erases the drive; it never formats
// the pool, which Format does once the caller has the paths.
func PrepareDrive(ctx context.Context, run Runner, device string) (string, string, error) {
	disk, err := ProveBlank(ctx, run, device)
	if err != nil {
		return "", "", err
	}

	out, err := run(ctx, "blockdev", "--getsize64", "/dev/"+disk)
	if err != nil {
		return "", "", fmt.Errorf("thinpool: read the size of %s: %w", disk, err)
	}

	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || size <= 0 {
		return "", "", fmt.Errorf("thinpool: %s answered %q for the size of %s", "blockdev", out, disk)
	}

	metaMiB := min(max(size>>20/256, minMetadataMiB), maxMetadataMiB)
	if size>>20 < 4*(metaMiB+1) {
		return "", "", fmt.Errorf("thinpool: %s holds %d MiB, too little for a pool", disk, size>>20)
	}

	// MEASURED with GNU parted 3.6: these arguments write a GPT whose two partitions
	// udev links under /dev/disk/by-partlabel by their names.
	end := strconv.FormatInt(metaMiB+1, 10) + "MiB"
	if _, err := run(ctx, "parted", "--script", "/dev/"+disk, "mklabel", "gpt",
		"mkpart", MetadataLabel, "1MiB", end, "mkpart", DataLabel, end, "100%"); err != nil {
		return "", "", fmt.Errorf("thinpool: partition %s: %w", disk, err)
	}

	if _, err := run(ctx, "udevadm", "settle"); err != nil {
		return "", "", fmt.Errorf("thinpool: wait for udev to see %s's partitions: %w", disk, err)
	}

	// THE LINKS MUST NAME THIS DRIVE'S PARTITIONS: another drive already carrying a
	// partition of either label would take the link, and its pool would be erased.
	parts, err := partitions(disk)
	if err != nil {
		return "", "", err
	}

	var paths [2]string

	for i, label := range []string{MetadataLabel, DataLabel} {
		link := filepath.Join(byPartLabel, label)

		name, err := kernelName(link)
		if err != nil {
			return "", "", err
		}

		owned := false
		for _, p := range parts {
			owned = owned || p == name
		}

		if !owned {
			return "", "", fmt.Errorf("thinpool: %s names %s, not a partition of %s; another drive carries the "+
				"label", link, name, disk)
		}

		paths[i] = link
	}

	return paths[0], paths[1], nil
}
