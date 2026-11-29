package firecracker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The ext4 superblock fields rootFills reads, as offsets into the superblock,
// which starts 1024 bytes into the device whatever the block size.
const (
	superblockAt       = 1024
	superblockSize     = 1024
	sbBlocksCountLo    = 0x04
	sbLogBlockSize     = 0x18
	sbMagic            = 0x38
	sbFeatureIncompat  = 0x60
	sbBlocksCountHi    = 0x150
	ext4Magic          = 0xEF53
	incompat64Bit      = 0x80
	maxLogBlockSize    = 6 // 64 KiB, the largest block size ext4 allows
	superblockMinBytes = sbBlocksCountHi + 4
)

// ext4FillsDevice reports whether the ext4 filesystem on an unmounted device
// already spans every whole block of it, read from the superblock and the
// device's size. An error is could-not-tell, and the caller grows the
// filesystem as it would without asking.
//
// ONLY A BLOCK DEVICE UNDER /dev, never followed and never waited on, as a disk
// is opened to flush it (openDiskDevice).
func ext4FillsDevice(device string) (bool, error) {
	if !filepath.IsAbs(device) || filepath.Dir(device) != "/dev" {
		return false, fmt.Errorf("firecracker: %s is not a device billet mapped", bounded(device))
	}

	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("firecracker: open the disk %s to read its filesystem's size: %w", device, err)
	}

	disk := os.NewFile(uintptr(fd), device)
	defer disk.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, fmt.Errorf("firecracker: stat the disk %s: %w", device, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return false, fmt.Errorf("firecracker: %s is not a block device", device)
	}

	size, err := disk.Seek(0, io.SeekEnd)
	if err != nil {
		return false, fmt.Errorf("firecracker: read the size of %s: %w", device, err)
	}

	superblock := make([]byte, superblockSize)
	if _, err := disk.ReadAt(superblock, superblockAt); err != nil {
		return false, fmt.Errorf("firecracker: read the superblock of %s: %w", device, err)
	}

	return superblockFills(superblock, size)
}

// superblockFills reports whether the ext4 filesystem a superblock describes has
// as many blocks as a device of deviceBytes holds, which is the size resize2fs
// would grow it to. A filesystem of fewer blocks, or more, is not full, and is
// left to resize2fs.
func superblockFills(superblock []byte, deviceBytes int64) (bool, error) {
	if len(superblock) < superblockMinBytes {
		return false, errors.New("firecracker: the superblock is short")
	}

	if binary.LittleEndian.Uint16(superblock[sbMagic:]) != ext4Magic {
		return false, errors.New("firecracker: the root disk does not hold an ext4 filesystem")
	}

	logBlockSize := binary.LittleEndian.Uint32(superblock[sbLogBlockSize:])
	if logBlockSize > maxLogBlockSize {
		return false, fmt.Errorf("firecracker: the root filesystem names a block size of 2^%d KiB", logBlockSize)
	}

	blockSize := uint64(1024) << logBlockSize

	blocks := uint64(binary.LittleEndian.Uint32(superblock[sbBlocksCountLo:]))
	if binary.LittleEndian.Uint32(superblock[sbFeatureIncompat:])&incompat64Bit != 0 {
		blocks |= uint64(binary.LittleEndian.Uint32(superblock[sbBlocksCountHi:])) << 32
	}

	if deviceBytes <= 0 {
		return false, errors.New("firecracker: the root disk reports no size")
	}

	return blocks == uint64(deviceBytes)/blockSize, nil
}
