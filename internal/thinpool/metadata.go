package thinpool

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// thinSuperblockMagic is the dm-thin metadata superblock's magic number, at byte 32
// of the metadata device's first block (struct thin_disk_superblock: csum, flags and
// blocknr, 16 bytes, then a 16-byte uuid, then the magic, little-endian).
const (
	thinSuperblockMagic  = 27022010
	thinSuperblockOffset = 32
	metadataHeaderBytes  = 4096
)

// readHeader reads the first metadataHeaderBytes of a device; a variable so a test
// stands a device in.
var readHeader = func(device string) ([]byte, error) {
	f, err := os.Open(device)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	buf := make([]byte, metadataHeaderBytes)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}

	return buf, nil
}

// zeroHeader overwrites the first metadataHeaderBytes of a device with zeros and
// flushes it; a variable so a test stands a device in.
var zeroHeader = func(device string) error {
	f, err := os.OpenFile(device, os.O_WRONLY, 0)
	if err != nil {
		return err
	}

	if _, err := f.WriteAt(make([]byte, metadataHeaderBytes), 0); err != nil {
		return errors.Join(err, f.Close())
	}

	if err := f.Sync(); err != nil {
		return errors.Join(err, f.Close())
	}

	return f.Close()
}

// HasPool reports whether the metadata device holds a dm-thin pool's metadata.
// A device that cannot be read is an error, never "no pool": Format would erase it.
func (p *Pool) HasPool(_ context.Context) (bool, error) {
	header, err := readHeader(p.Metadata)
	if err != nil {
		return false, fmt.Errorf("thinpool: read the metadata header of %s: %w", p.Metadata, err)
	}

	return hasThinMagic(header), nil
}

func hasThinMagic(header []byte) bool {
	if len(header) < thinSuperblockOffset+8 {
		return false
	}

	return binary.LittleEndian.Uint64(header[thinSuperblockOffset:]) == thinSuperblockMagic
}

// Format makes a new, empty pool over the devices and activates it, erasing whatever
// the metadata device held; the kernel writes the pool's metadata on the first load
// over a zeroed header. Only `billet node thin-pool init` calls it, after proving the
// drive dedicated and blank (ADR-033): it refuses a metadata device that already
// holds a pool, so a repeated init never erases one.
func (p *Pool) Format(ctx context.Context) error {
	active, err := p.Active(ctx)
	if err != nil {
		return err
	}

	if active {
		return fmt.Errorf("thinpool: %s is active, so it is not formatted again", p.Name)
	}

	formatted, err := p.HasPool(ctx)
	if err != nil {
		return err
	}

	if formatted {
		return fmt.Errorf("thinpool: %s already holds a pool's metadata, which a format would erase", p.Metadata)
	}

	if err := zeroHeader(p.Metadata); err != nil {
		return fmt.Errorf("thinpool: zero the metadata header of %s: %w", p.Metadata, err)
	}

	return p.load(ctx)
}
