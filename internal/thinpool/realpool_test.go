//go:build linux

package thinpool

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// execRunner runs a host command, its standard error in the error.
func execRunner(ctx context.Context, bin string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// cleanup removes what a test made, logging a removal that finds nothing to remove
// or fails, since a cleanup has nothing to return to.
func cleanup(t *testing.T, bin string, args ...string) {
	t.Helper()

	// NOT t.Context() ITSELF, which is cancelled before cleanups run.
	if _, err := execRunner(context.WithoutCancel(t.Context()), bin, args...); err != nil {
		t.Logf("cleanup: %v", err)
	}
}

// loop attaches a sparse file of size bytes as a loop device with direct IO.
func loop(t *testing.T, dir, name string, size int64, fill bool) string {
	t.Helper()

	path := filepath.Join(dir, name)

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	if fill {
		if _, err := io.CopyN(f, rand.Reader, size); err != nil {
			t.Fatal(err)
		}
	} else if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	out, err := execRunner(t.Context(), "losetup", "--find", "--show", "--direct-io=on", path)
	if err != nil {
		t.Fatal(err)
	}

	dev := strings.TrimSpace(string(out))
	t.Cleanup(func() { cleanup(t, "losetup", "-d", dev) })

	return dev
}

// readAt reads n bytes at off from a device, through the page cache's bypass.
func readAt(t *testing.T, dev string, off, n int64) []byte {
	t.Helper()

	f, err := os.Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, off); err != nil {
		t.Fatal(err)
	}

	return buf
}

// THE POOL ON A REAL KERNEL: formatted, activated again after it goes, two volumes
// over one origin reading it and writing only themselves, removal done twice, and the
// status and error texts this package reads, as dm-thin writes them.
//
// OPT IN, AS ROOT: BILLET_REAL_THINPOOL=1 on a host whose kernel has dm_thin_pool
// loaded. It makes loop devices and device-mapper devices named for the test and
// removes them.
func TestTheRealPool(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL=1 runs this against the host's device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	dir := t.TempDir()
	// THE DATA DEVICE STARTS FULL OF OLD BYTES, as a drive a pool has used does, so a
	// pool that did not zero new blocks would show them below.
	meta := loop(t, dir, "meta", 64<<20, false)
	data := loop(t, dir, "data", 256<<20, true)
	origin := loop(t, dir, "origin", 64<<20, true)

	name := fmt.Sprintf("billet-test-pool-%d", os.Getpid())

	pool, err := New(name, meta, data, execRunner)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	if err := pool.Activate(t.Context()); err == nil || !strings.Contains(err.Error(), "never initialises") {
		t.Fatalf("Activate over a blank metadata device = %v, want the refusal", err)
	}

	if err := pool.Format(t.Context()); err != nil {
		t.Fatalf("Format: %v", err)
	}

	if err := pool.Format(t.Context()); err == nil {
		t.Fatal("an active pool was formatted again")
	}

	// THE ACTIVE TABLE NAMES ITS DEVICES BY NUMBER, and activating again must find
	// them to be this pool's.
	if err := pool.Activate(t.Context()); err != nil {
		t.Fatalf("Activate over the active pool: %v", err)
	}

	// WHOLE DRIVES ARE NOT WHAT INIT MAKES: nothing binds a whole data drive to the
	// metadata, so the proof refuses them, against the real sysfs and blkid.
	if _, err := ProveDedicated(t.Context(), execRunner, pool); err == nil {
		t.Error("a pool on whole loop drives was proved dedicated")
	}

	if _, err := ProveBlank(t.Context(), execRunner, meta); err == nil {
		t.Error("a drive a live pool holds was proved blank")
	}

	status, err := pool.Status(t.Context())
	if err != nil || status.OutOfSpace || status.DataTotal != (256<<20)/(blockSectors*512) {
		t.Fatalf("the new pool's status = %+v, %v", status, err)
	}

	// Two volumes over one origin, each the origin's size and half again.
	sectors := int64(96 << 20 / 512)
	vols := []string{name + "-a", name + "-b"}

	for i, v := range vols {
		if err := pool.CreateVolume(t.Context(), uint32(i+1), v, origin, sectors); err != nil {
			t.Fatalf("CreateVolume %s: %v", v, err)
		}

		t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", v) })
	}

	want := readAt(t, origin, 0, 1<<20)
	for _, v := range vols {
		if got := readAt(t, "/dev/mapper/"+v, 0, 1<<20); !bytes.Equal(got, want) {
			t.Fatalf("%s does not read its origin", v)
		}

		if tail := readAt(t, "/dev/mapper/"+v, 80<<20, 4096); !bytes.Equal(tail, make([]byte, 4096)) {
			t.Fatalf("%s reads something past its origin's end, want zeros", v)
		}
	}

	f, err := os.OpenFile("/dev/mapper/"+vols[0], os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	written := bytes.Repeat([]byte{0xA5}, 1<<20)
	if _, err := f.WriteAt(written, 0); err != nil {
		t.Fatal(err)
	}

	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}

	if got := readAt(t, "/dev/mapper/"+vols[0], 0, 1<<20); !bytes.Equal(got, written) {
		t.Error("a write to a volume did not change it")
	}

	// A PARTIAL WRITE PAST THE ORIGIN'S END allocates a new block from the data device;
	// the rest of that block must read zeros, never what the data device held.
	g, err := os.OpenFile("/dev/mapper/"+vols[1], os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	block := int64(blockSectors * 512)
	past := int64(80 << 20)

	if _, err := g.WriteAt(bytes.Repeat([]byte{0x5A}, 4096), past); err != nil {
		t.Fatal(err)
	}

	if err := errors.Join(g.Sync(), g.Close()); err != nil {
		t.Fatal(err)
	}

	if rest := readAt(t, "/dev/mapper/"+vols[1], past+4096, block-4096); !bytes.Equal(rest, make([]byte, block-4096)) {
		t.Error("the rest of a block a partial write allocated reads old data, not zeros")
	}

	if got := readAt(t, "/dev/mapper/"+vols[1], 0, 1<<20); !bytes.Equal(got, want) {
		t.Error("a write to one volume changed the other")
	}

	if got := readAt(t, origin, 0, 1<<20); !bytes.Equal(got, want) {
		t.Error("a write to a volume changed the origin")
	}

	// THE PURGE'S TRIM ON A REAL THIN VOLUME (#707): DiscardFrom through BLKDISCARD on
	// the volume's descriptor gives its blocks back to the pool and passes the discard
	// down to the data device, which a thin id's delete does not; then the judged
	// removal judges once its device is gone and before its id goes.
	usedBefore, err := pool.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	discardsBefore := discardSectors(t, data)

	for offset, done := int64(0), false; !done; {
		next, finished, err := pool.DiscardFrom(t.Context(), 1, vols[0], offset, nil)
		if err != nil {
			t.Fatalf("DiscardFrom %s at %d: %v", vols[0], offset, err)
		}

		offset, done = next, finished
	}

	usedAfter, err := pool.Status(t.Context())
	if err != nil || usedAfter.DataUsed >= usedBefore.DataUsed {
		t.Errorf("a trim of a volume holding written blocks left the pool's data at %d of %d (%v)",
			usedAfter.DataUsed, usedBefore.DataUsed, err)
	}

	if passed := discardSectors(t, data) - discardsBefore; passed < (1<<20)/512 {
		t.Errorf("the trim passed %d sectors of discard down to the data device, want at least the MiB written", passed)
	}

	if got := readAt(t, "/dev/mapper/"+vols[0], 0, 1<<20); !bytes.Equal(got, want) {
		t.Error("a trimmed volume does not read its origin again where its writes were")
	}

	judged := false

	if err := pool.RemoveVolumeJudged(t.Context(), 1, vols[0], func() error {
		if _, err := os.Stat("/dev/mapper/" + vols[0]); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the judgement ran while the device was still there: %v", err)
		}

		judged = true

		return nil
	}); err != nil || !judged {
		t.Fatalf("RemoveVolumeJudged %s: %v (judged %v)", vols[0], err, judged)
	}

	for i, v := range vols {
		for range 2 {
			if err := pool.RemoveVolume(t.Context(), uint32(i+1), v); err != nil {
				t.Fatalf("RemoveVolume %s: %v", v, err)
			}
		}
	}

	after, err := pool.Status(t.Context())
	if err != nil || after.DataUsed != 0 {
		t.Errorf("after both volumes went the pool holds %+v, %v; want no data blocks", after, err)
	}

	// A FULL POOL STILL TAKES A REMOVAL: fill one volume until the pool runs out of
	// data space, then remove another, empty one. Its delete commits, and the pool
	// says so by staying out of data space rather than going read-only.
	full, empty := name+"-full", name+"-empty"
	for i, v := range []string{full, empty} {
		if err := pool.CreateVolume(t.Context(), uint32(10+i), v, origin, 2*status.DataTotal*blockSectors); err != nil {
			t.Fatalf("CreateVolume %s: %v", v, err)
		}
		t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", v) })
	}

	if f, err := os.OpenFile("/dev/mapper/"+full, os.O_WRONLY, 0); err != nil {
		t.Fatal(err)
	} else {
		chunk := bytes.Repeat([]byte{0xA5}, 1<<20)
		for off := int64(0); ; off += int64(len(chunk)) {
			if _, err := f.WriteAt(chunk, off); err != nil {
				break
			}
			if err := f.Sync(); err != nil {
				break
			}
		}
		if err := f.Close(); err != nil {
			t.Logf("close of the filled volume: %v", err)
		}
	}

	if filled, err := pool.Status(t.Context()); err != nil || !filled.OutOfSpace || filled.ReadOnly {
		t.Fatalf("the filled pool reads %+v, %v; want out of data space and not read-only", filled, err)
	}

	if err := pool.RemoveVolume(t.Context(), 11, empty); err != nil {
		t.Errorf("removing an empty volume from a pool out of data space: %v", err)
	}

	if err := pool.RemoveVolume(t.Context(), 10, full); err != nil {
		t.Fatalf("removing the filled volume: %v", err)
	}

	// Gone and back: a start activates the pool it finds.
	if _, err := execRunner(t.Context(), "dmsetup", "remove", name); err != nil {
		t.Fatal(err)
	}

	if err := pool.Activate(t.Context()); err != nil {
		t.Fatalf("Activate over the pool's own metadata: %v", err)
	}
}

// A REAL DRIVE PREPARED, FORMATTED AND PROVED: a blank loop drive given a GPT by
// parted, its partitions found by udev's links, a pool formatted on them and proved
// dedicated while it holds them, and the drive then refused as not blank. Opt-in
// with TestTheRealPool's variable.
func TestARealPreparedDrive(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL is unset; this test needs root and the dm_thin_pool module")
	}

	file := filepath.Join(t.TempDir(), "drive")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, 2<<30); err != nil {
		t.Fatal(err)
	}

	out, err := execRunner(t.Context(), "losetup", "--find", "--show", "--partscan", file)
	if err != nil {
		t.Fatal(err)
	}
	drive := strings.TrimSpace(string(out))
	t.Cleanup(func() { cleanup(t, "losetup", "-d", drive) })

	prepared, err := PrepareDrive(t.Context(), execRunner, filepath.Base(drive))
	if err != nil {
		t.Fatalf("PrepareDrive: %v", err)
	}

	name := "billet-test-prepared-" + strings.ToLower(rand.Text()[:8])
	pool, err := New(name, prepared.Metadata, prepared.Data, execRunner)
	if err != nil {
		t.Fatal(err)
	}

	if err := pool.Format(t.Context()); err != nil {
		t.Fatalf("Format: %v", err)
	}
	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	proved, err := ProveDedicated(t.Context(), execRunner, pool)
	if err != nil || proved.Metadata != prepared.Metadata || proved.Data != prepared.Data ||
		proved.DiskSeq != prepared.DiskSeq {
		t.Errorf("the prepared drive was proved %+v, %v; want %+v", proved, err, prepared)
	}

	// AND THROUGH THE LINKS A CONFIGURATION NAMES.
	linked, err := New(name, prepared.MetadataLink, prepared.DataLink, execRunner)
	if err != nil {
		t.Fatal(err)
	}

	if again, err := ProveDedicated(t.Context(), execRunner, linked); err != nil || again != proved {
		t.Errorf("through its links the prepared drive was proved %+v, %v; want %+v", again, err, proved)
	}

	if _, err := PrepareDrive(t.Context(), execRunner, filepath.Base(drive)); err == nil {
		t.Error("a drive a pool holds was prepared again")
	}
}

// A DRIVE THAT CANNOT BE READ IS NEVER CALLED BLANK: an ext4 loop drive whose bytes
// 4096 to 8191 fail through a device-mapper error target, which blkid answers exactly
// as it answers a blank drive. Opt-in with TestTheRealPool's variable.
func TestARealDriveWithAReadErrorIsNotBlank(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL is unset; this test needs root and device-mapper")
	}

	dir := t.TempDir()
	fs := loop(t, dir, "fs", 64<<20, false)
	if _, err := execRunner(t.Context(), "mkfs.ext4", "-q", fs); err != nil {
		t.Fatal(err)
	}

	out, err := execRunner(t.Context(), "blockdev", "--getsz", fs)
	if err != nil {
		t.Fatal(err)
	}
	sectors := strings.TrimSpace(string(out))

	n, err := strconv.Atoi(sectors)
	if err != nil {
		t.Fatal(err)
	}

	name := "billet-test-eio-" + strings.ToLower(rand.Text()[:8])
	table := fmt.Sprintf("0 8 linear %s 0\n8 8 error\n16 %d linear %s 16", fs, n-16, fs)
	if _, err := execRunner(t.Context(), "dmsetup", "create", name, "--table", table); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	if _, err := execRunner(t.Context(), "udevadm", "settle"); err != nil {
		t.Fatal(err)
	}

	// BLKID ALONE WOULD CALL IT BLANK: exit 2, nothing printed.
	if out, err := execRunner(t.Context(), "blkid", "-p", "-o", "export", "/dev/mapper/"+name); exitStatus(err) != 2 {
		t.Logf("blkid now answers %q, %v; the rule below no longer rests on its silence", out, err)
	}

	// ITS PROBE LOG NAMES THE FAILED READ. ProveBlank would refuse a device-mapper
	// device earlier, as made of other devices, so blkid is asked directly: it is
	// what stands between blkid's silence and a blank drive.
	kname, err := DriveName("/dev/mapper/" + name)
	if err != nil {
		t.Fatal(err)
	}

	if _, blank, err := blkid(t.Context(), execRunner, kname); err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Errorf("a device whose probe failed to read answered blank %v, %v", blank, err)
	}

	intact, err := DriveName(fs)
	if err != nil {
		t.Fatal(err)
	}

	if fields, _, err := blkid(t.Context(), execRunner, intact); err != nil || fields["TYPE"] != "ext4" {
		t.Errorf("the intact drive beneath it read as %v, %v", fields, err)
	}
}

// A DISCARD REACHES ONLY THE DEVICE PROVED, through the descriptor it opens: 4 MiB of a
// real device-mapper device's blocks come back to the file under it, and a discard
// asked of another device number, or of a path that is no block device, frees nothing.
//
// OPT IN, AS ROOT: BILLET_REAL_THINPOOL=1.
func TestARealDiscardReachesOnlyTheDeviceProved(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL=1 runs this against the host's device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	dir := t.TempDir()
	backing := filepath.Join(dir, "linear")
	dev := loop(t, dir, "linear", 64<<20, true)

	sectors, err := execRunner(t.Context(), "blockdev", "--getsz", dev)
	if err != nil {
		t.Fatal(err)
	}

	name := fmt.Sprintf("billet-test-discard-%d", os.Getpid())
	if _, err := execRunner(t.Context(), "dmsetup", "create", name, "--table",
		"0 "+strings.TrimSpace(string(sectors))+" linear "+dev+" 0"); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	number, err := execRunner(t.Context(), "dmsetup", "info", "-c", "--noheadings", "-o", "major,minor", name)
	if err != nil {
		t.Fatal(err)
	}

	want := strings.TrimSpace(string(number))
	path := "/dev/mapper/" + name

	used := func() int64 {
		t.Helper()

		var st syscallStat
		if err := statBlocks(backing, &st); err != nil {
			t.Fatal(err)
		}

		return st.bytes
	}

	before := used()

	if err := discardBlocks(t.Context(), path, "7:4095", 8<<20, 4<<20); err == nil ||
		!strings.Contains(err.Error(), "not 7:4095") {
		t.Errorf("a discard asked of another device number answered %v", err)
	}

	// A REGULAR FILE'S st_rdev READS 0:0, so asked with 0:0 only the type check
	// refuses it.
	if err := discardBlocks(t.Context(), backing, "0:0", 8<<20, 4<<20); err == nil ||
		!strings.Contains(err.Error(), "opened no block device") {
		t.Errorf("a discard of a regular file answered %v", err)
	}

	if got := used(); got != before {
		t.Fatalf("refused discards freed %d bytes", before-got)
	}

	if err := discardBlocks(t.Context(), path, want, 8<<20, 4<<20); err != nil {
		t.Fatal(err)
	}

	// THE RANGE READS ZEROES AND ITS NEIGHBOURS KEEP THEIR BYTES: the file under the
	// device gave back about 4 MiB, its filesystem's accounting rounding the edges
	// (4,190,208 bytes on ext4, kernel 7.0, 2026-12-04).
	if freed := before - used(); freed <= 4<<20-64<<10 || freed > 4<<20 {
		t.Errorf("a 4 MiB discard freed %d bytes of the file under the device", freed)
	}

	if got := readAt(t, path, 8<<20, 4<<20); !bytes.Equal(got, make([]byte, 4<<20)) {
		t.Error("the discarded range does not read zeroes")
	}

	for _, off := range []int64{8<<20 - 64<<10, 12 << 20} {
		if got := readAt(t, path, off, 64<<10); bytes.Equal(got, make([]byte, 64<<10)) {
			t.Errorf("the 64 KiB at %d beside the discarded range read zeroes", off)
		}
	}
}
