package firecracker

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// superblockOf builds the fields superblockFills reads.
//
// AT LITERAL OFFSETS, from the ext4 on-disk layout rather than the parser's own
// constants, so a wrong constant fails here. A real image of the size a test can
// make leaves the high word zero, so only this fixture holds it.
func superblockOf(blocks uint64, logBlockSize uint32, sixtyFourBit bool) []byte {
	sb := make([]byte, 1024)
	binary.LittleEndian.PutUint16(sb[0x38:], 0xEF53)
	binary.LittleEndian.PutUint32(sb[0x18:], logBlockSize)
	binary.LittleEndian.PutUint32(sb[0x04:], uint32(blocks))

	if sixtyFourBit {
		binary.LittleEndian.PutUint32(sb[0x60:], 0x80)
		binary.LittleEndian.PutUint32(sb[0x150:], uint32(blocks>>32))
	}

	return sb
}

func TestASuperblockFillsOnlyADeviceOfItsBlockCount(t *testing.T) {
	t.Parallel()

	const gib = int64(1) << 30

	cases := map[string]struct {
		sb     []byte
		device int64
		fills  bool
		fails  bool
	}{
		"the golden's size":           {sb: superblockOf(uint64(105*gib/4096), 2, true), device: 105 * gib, fills: true},
		"a clone grown past it":       {sb: superblockOf(uint64(105*gib/4096), 2, true), device: 160 * gib},
		"a device smaller than it":    {sb: superblockOf(uint64(105*gib/4096), 2, true), device: 22 * gib},
		"a partial last block":        {sb: superblockOf(uint64(gib/4096), 2, true), device: gib + 1024, fills: true},
		"past 16 TiB, high bits read": {sb: superblockOf(1<<32+5, 2, true), device: (1<<32 + 5) * 4096, fills: true},
		"high bits ignored without 64bit": {
			sb: func() []byte {
				sb := superblockOf(5, 2, false)
				binary.LittleEndian.PutUint32(sb[0x150:], 1)

				return sb
			}(), device: 5 * 4096, fills: true,
		},
		"not ext4": {sb: make([]byte, superblockSize), device: gib, fails: true},
		"an absurd block size": {
			sb: superblockOf(5, maxLogBlockSize+1, true), device: gib, fails: true,
		},
		"a short read":    {sb: make([]byte, 64), device: gib, fails: true},
		"a sizeless disk": {sb: superblockOf(5, 2, true), device: 0, fails: true},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fills, err := superblockFills(c.sb, c.device)
			if c.fails {
				if err == nil {
					t.Errorf("answered %v, want could-not-tell", fills)
				}

				return
			}

			if err != nil || fills != c.fills {
				t.Errorf("superblockFills = %v, %v, want %v", fills, err, c.fills)
			}
		})
	}
}

// THE OFFSETS ARE mke2fs's, NOT A READING OF THE FORMAT. A real ext4 image is read
// at its own size and at a larger one, which is what an RBD resize makes of a
// clone before its filesystem is grown.
func TestARealExt4ImageIsReadAtItsOwnSize(t *testing.T) {
	t.Parallel()

	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skip("mkfs.ext4 is not installed")
	}

	image := filepath.Join(t.TempDir(), "root.ext4")
	if out, err := exec.CommandContext(t.Context(), mkfs, "-q", "-F", "-O", "64bit", "-b", "4096", image, "64M").CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}

	read := func(size int64) (bool, error) {
		f, err := os.Open(image)
		if err != nil {
			return false, err
		}
		defer f.Close()

		sb := make([]byte, superblockSize)
		if _, err := f.ReadAt(sb, superblockAt); err != nil {
			return false, err
		}

		return superblockFills(sb, size)
	}

	if fills, err := read(64 << 20); err != nil || !fills {
		t.Errorf("a fresh 64 MiB filesystem read at 64 MiB = %v, %v, want full", fills, err)
	}

	if fills, err := read(128 << 20); err != nil || fills {
		t.Errorf("a 64 MiB filesystem read at 128 MiB = %v, %v, want not full", fills, err)
	}
}

// A ROOT CLONE ALREADY ITS DEVICE'S SIZE IS NOT GROWN, and still launches.
func TestARootCloneThatFillsItsDeviceIsNotGrown(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var asked []string

	h.p.rootFills = func(device string) (bool, error) {
		asked = append(asked, device)

		return true, nil
	}

	h.launch(t)

	if len(asked) != 1 || asked[0] != "/dev/rbd0" {
		t.Errorf("asked whether %v fills its device, want the root clone's /dev/rbd0 once", asked)
	}

	for _, run := range h.commands() {
		if run.bin == resize2fsBinary {
			t.Errorf("a root filesystem that already fills its device was grown: %v", run.args)
		}
	}
}

// AND ONE IT COULD NOT TELL ABOUT IS GROWN, as before the question was asked.
func TestARootCloneItCannotReadIsGrown(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.rootFills = func(string) (bool, error) { return true, errors.New("read the superblock: input/output error") }

	h.launch(t)

	grown := false

	for _, run := range h.commands() {
		if run.bin == resize2fsBinary {
			grown = true
		}
	}

	if !grown {
		t.Error("a root filesystem whose size could not be read was not grown")
	}
}
