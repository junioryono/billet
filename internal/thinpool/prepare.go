package thinpool

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// The partition labels a prepared drive carries; udev links each under
// /dev/disk/by-partlabel, which a node's configuration names.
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

// Prepared is a drive PrepareDrive gave to a pool: its two partitions by kernel
// path, which the pool is formatted on, and the stable links a configuration names.
type Prepared struct {
	Metadata, Data         string
	MetadataLink, DataLink string
	// DiskSeq is the drive's diskseq, which the format checks again first.
	DiskSeq string
}

// PrepareDrive gives the whole, blank drive the kernel calls name to a pool: it
// proves the drive blank (ProveBlank), writes a GPT with a metadata and a data
// partition labelled MetadataLabel and DataLabel, waits for udev, and answers the
// two partitions, each identified by its label as blkid reads it on this drive, and
// the links udev made, each proved to name its partition. It erases the drive; it
// never formats the pool.
//
// BY KERNEL NAME, NEVER BY A PATH IT IS GIVEN: a symlink retargeted between a
// caller's confirmation and the write would otherwise erase another drive, and a
// by-partlabel link udev reassigns after the check would aim the format elsewhere,
// so the format goes to the kernel paths and the links are only printed.
func PrepareDrive(ctx context.Context, run Runner, name string) (Prepared, error) {
	node := filepath.Join(devRoot, name)

	// ONE ATTACHMENT OF THE DRIVE THROUGHOUT: its diskseq read before the proof and
	// checked again before parted writes, so a drive attached under the same name
	// meanwhile is never the one erased.
	seq, err := DiskSeq(name)
	if err != nil {
		return Prepared{}, err
	}

	disk, err := ProveBlank(ctx, run, node)
	if err != nil {
		return Prepared{}, err
	}

	if disk != name {
		return Prepared{}, fmt.Errorf("thinpool: %s is %s, not %s", node, disk, name)
	}

	out, err := run(ctx, "blockdev", "--getsize64", node)
	if err != nil {
		return Prepared{}, fmt.Errorf("thinpool: read the size of %s: %w", disk, err)
	}

	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || size <= 0 {
		return Prepared{}, fmt.Errorf("thinpool: blockdev answered %q for the size of %s", out, disk)
	}

	metaMiB := min(max(size>>20/256, minMetadataMiB), maxMetadataMiB)
	if size>>20 < 4*(metaMiB+1) {
		return Prepared{}, fmt.Errorf("thinpool: %s holds %d MiB, too little for a pool", disk, size>>20)
	}

	if err := SameAttachment(name, seq); err != nil {
		return Prepared{}, err
	}

	// MEASURED with GNU parted 3.6: these arguments write a GPT whose two partitions
	// udev links under /dev/disk/by-partlabel by their names.
	end := strconv.FormatInt(metaMiB+1, 10) + "MiB"
	if _, err := run(ctx, "parted", "--script", node, "mklabel", "gpt",
		"mkpart", MetadataLabel, "1MiB", end, "mkpart", DataLabel, end, "100%"); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: partition %s: %w", disk, err)
	}

	if _, err := run(ctx, "udevadm", "settle"); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: wait for udev to see %s's partitions: %w", disk, err)
	}

	parts, err := partitions(disk)
	if err != nil {
		return Prepared{}, err
	}

	if len(parts) != 2 {
		return Prepared{}, fmt.Errorf("thinpool: %s holds partitions %v after partitioning, not two", disk, parts)
	}

	byLabel := map[string]string{}

	for _, part := range parts {
		fields, _, err := blkid(ctx, run, part)
		if err != nil {
			return Prepared{}, err
		}

		byLabel[fields["PART_ENTRY_NAME"]] = part
	}

	var p Prepared

	for _, want := range []struct {
		label      string
		path, link *string
	}{{MetadataLabel, &p.Metadata, &p.MetadataLink}, {DataLabel, &p.Data, &p.DataLink}} {
		part, ok := byLabel[want.label]
		if !ok {
			return Prepared{}, fmt.Errorf("thinpool: no partition of %s carries the label %s", disk, want.label)
		}

		// THE LINK MUST NAME THIS PARTITION: another drive carrying the label would
		// take it, and a configuration naming it would point the node at that drive.
		link := filepath.Join(byPartLabel, want.label)

		linked, err := kernelName(link)
		if err != nil {
			return Prepared{}, err
		}

		if linked != part {
			return Prepared{}, fmt.Errorf("thinpool: %s names %s, not %s's %s; another drive carries the label",
				link, linked, disk, part)
		}

		*want.path = filepath.Join(devRoot, part)
		*want.link = link
	}

	if err := SameAttachment(name, seq); err != nil {
		return Prepared{}, err
	}

	p.DiskSeq = seq

	return p, nil
}

// SameAttachment refuses a drive whose diskseq is no longer seq: another drive
// attached under its name.
func SameAttachment(drive, seq string) error {
	now, err := DiskSeq(drive)
	if err != nil {
		return err
	}

	if now != seq {
		return fmt.Errorf("thinpool: %s is another attachment now (diskseq %s, not %s)", drive, now, seq)
	}

	return nil
}
