// Package thinpool drives a node's dm-thin pool for guests' root disks (ADR-033):
// the pool's activation over its metadata and data devices, its thin volumes over
// a read-only external origin, and its status. It runs dmsetup and blockdev through
// a runner it is given, and imports nothing of billet's but durablefile and
// regularfile, so the Firecracker provider and the node can both use it.
package thinpool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Runner runs a host command and returns its standard output. An error carries
// what the command printed on standard error.
type Runner func(ctx context.Context, bin string, args ...string) ([]byte, error)

// blockSectors is the pool's allocation unit, 64 KiB in 512-byte sectors: a partial
// first write to a block over the origin reads the rest of that block from the
// origin, so a small block keeps that copy small (measured on 2026-11-04, #710).
const blockSectors = 128

// lowWaterBlocks is the free data blocks at which the kernel raises its low-water
// event, 2 GiB of 64 KiB blocks. billet does not wait on the event; it reads the
// pool's fill before every launch (Status).
const lowWaterBlocks = 32768

// Pool is a dm-thin pool over a metadata device and a data device.
type Pool struct {
	// Name is the pool's device-mapper name, /dev/mapper/<Name>.
	Name string
	// Metadata and Data are the pool's devices.
	Metadata, Data string

	run     Runner
	discard Discarder
}

// Discarder discards length bytes from offset of the block device at path once the
// device it opens is want (major:minor), through that open descriptor.
type Discarder func(ctx context.Context, path, want string, offset, length int64) error

// WithDiscarder answers the pool with its blocks discarded through d rather than the
// host's BLKDISCARD; a test stands the host in with it, as with the Runner.
func (p *Pool) WithDiscarder(d Discarder) *Pool {
	p.discard = d

	return p
}

// New returns the pool named name over metadata and data, run through run.
func New(name, metadata, data string, run Runner) (*Pool, error) {
	switch {
	case !validName(name):
		return nil, fmt.Errorf("thinpool: %q is not a device-mapper name billet makes", name)
	case !strings.HasPrefix(metadata, "/dev/") || !strings.HasPrefix(data, "/dev/"):
		return nil, errors.New("thinpool: the metadata and data devices must be paths under /dev")
	case metadata == data:
		return nil, errors.New("thinpool: the metadata and data devices must differ")
	case run == nil:
		return nil, errors.New("thinpool: no runner")
	}

	return &Pool{Name: name, Metadata: metadata, Data: data, run: run, discard: discardBlocks}, nil
}

// validName is a device-mapper name of billet's: lower-case letters, digits and
// hyphens, so it never needs quoting in a table or a message.
func validName(name string) bool {
	if name == "" || len(name) > 120 {
		return false
	}

	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}

	return true
}

// Device is the pool's own device path.
func (p *Pool) Device() string { return "/dev/mapper/" + p.Name }

// Active reports whether the pool's device exists with a thin-pool table over its
// own devices. A device of the name with any other table is refused, never reused.
func (p *Pool) Active(ctx context.Context) (bool, error) {
	out, err := p.run(ctx, "dmsetup", "table", p.Name)
	if err != nil {
		if noSuchDevice(err) {
			return false, nil
		}

		return false, fmt.Errorf("thinpool: read the table of %s: %w", p.Name, err)
	}

	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) < 5 || fields[2] != "thin-pool" {
		return false, fmt.Errorf("thinpool: %s exists and is not a thin pool", p.Name)
	}

	if err := p.isOurs(fields); err != nil {
		return false, err
	}

	return true, nil
}

// ErrOtherDevices is an active pool of the name proved to be over devices other than
// this pool's: positively another pool, never one whose devices could not be read.
var ErrOtherDevices = errors.New("thinpool: the pool of this name is over other devices")

// isOurs refuses an active pool of the name that is not over this pool's devices
// or not loaded as billet loads one: an active table names its devices by
// major:minor, and a pool another tool or an older load made with
// skip_block_zeroing, or queuing on a full pool, is not one volumes may be made in.
//
//	0 <sectors> thin-pool <metadata dev> <data dev> <block size> <low water> <n> <feature>...
func (p *Pool) isOurs(fields []string) error {
	if len(fields) < 8 {
		return fmt.Errorf("thinpool: %s has a short thin-pool table", p.Name)
	}

	for i, device := range []string{p.Metadata, p.Data} {
		want, err := deviceNumber(device)
		if err != nil {
			return fmt.Errorf("thinpool: read the device number of %s: %w", device, err)
		}

		if fields[3+i] != want {
			return fmt.Errorf("thinpool: %s is active over %s, not over %s (%s): %w", p.Name, fields[3+i], device,
				want, ErrOtherDevices)
		}
	}

	features := fields[8:]
	if !slices.Contains(features, "error_if_no_space") || slices.Contains(features, "skip_block_zeroing") {
		return fmt.Errorf("thinpool: %s is active with features %v; billet makes volumes only in a pool that "+
			"zeroes new blocks and fails I/O when full", p.Name, features)
	}

	return nil
}

// Activate loads the pool's table over its devices if it is not already active.
//
// IT NEVER INITIALISES. The kernel formats a metadata device whose first block is
// zero, so a start that activated over a wrong or wiped device would erase it;
// Format, which only the pool's own command calls, is the one place that may.
// Activate requires the metadata device to already hold a pool (HasPool).
//
// ERROR_IF_NO_SPACE: a full pool fails I/O rather than queuing it, so the node can
// stop the guests on it instead of a launch hanging (ADR-033). Block zeroing stays
// on, because a new block beyond the origin's end, written in part, would otherwise
// show a guest whatever an earlier job left there.
func (p *Pool) Activate(ctx context.Context) error {
	active, err := p.Active(ctx)
	if err != nil || active {
		return err
	}

	formatted, err := p.HasPool(ctx)
	if err != nil {
		return err
	}

	if !formatted {
		return fmt.Errorf("thinpool: %s holds no pool's metadata; a start never initialises one, "+
			"which erases the drive (billet node thin-pool init does)", p.Metadata)
	}

	return p.load(ctx)
}

// load creates the pool's device over its devices.
func (p *Pool) load(ctx context.Context) error {
	sectors, err := p.sectors(ctx, p.Data)
	if err != nil {
		return err
	}

	table := fmt.Sprintf("0 %d thin-pool %s %s %d %d 1 error_if_no_space",
		sectors, p.Metadata, p.Data, blockSectors, lowWaterBlocks)

	if _, err := p.run(ctx, "dmsetup", "create", p.Name, "--table", table); err != nil {
		return fmt.Errorf("thinpool: activate %s over %s and %s: %w", p.Name, p.Metadata, p.Data, err)
	}

	return nil
}

// sectors is a device's size in 512-byte sectors.
func (p *Pool) sectors(ctx context.Context, device string) (int64, error) {
	out, err := p.run(ctx, "blockdev", "--getsz", device)
	if err != nil {
		return 0, fmt.Errorf("thinpool: read the size of %s: %w", device, err)
	}

	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("thinpool: %s reported a size of %q sectors", device, strings.TrimSpace(string(out)))
	}

	return n, nil
}

// CreateVolume makes thin volume id, of sectors, over origin, as the device name.
//
// A VOLUME LARGER THAN ITS ORIGIN reads zeros past the origin's end, and its
// filesystem is grown as an RBD clone's is. If the device cannot be made the thin
// id is deleted again, so a failure leaves nothing the pool accounts to nobody;
// one whose deletion also fails is returned with both errors and stays in the
// caller's registry for a later removal.
func (p *Pool) CreateVolume(ctx context.Context, id uint32, name, origin string, sectors int64) error {
	switch {
	case !validName(name) || name == p.Name:
		return fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	case !strings.HasPrefix(origin, "/dev/"):
		return fmt.Errorf("thinpool: the origin %q is not a device", origin)
	case sectors <= 0:
		return errors.New("thinpool: a volume needs a size")
	}

	if _, err := p.run(ctx, "dmsetup", "message", p.Device(), "0", fmt.Sprintf("create_thin %d", id)); err != nil {
		return fmt.Errorf("thinpool: create thin id %d in %s: %w", id, p.Name, err)
	}

	table := fmt.Sprintf("0 %d thin %s %d %s", sectors, p.Device(), id, origin)
	if _, err := p.run(ctx, "dmsetup", "create", name, "--table", table); err != nil {
		created := fmt.Errorf("thinpool: make the device %s over thin id %d: %w", name, id, err)
		if derr := p.deleteID(ctx, id); derr != nil {
			return errors.Join(created, derr)
		}

		return created
	}

	return p.requireHealthy(ctx, fmt.Sprintf("making thin id %d", id))
}

// requireHealthy refuses a pool whose metadata is read-only or asking for a check.
//
// A MESSAGE THAT SUCCEEDED PROVES NOTHING ON ITS OWN: the kernel's pool_message
// discards the metadata commit's result, and a failed commit aborts the transaction
// and switches the pool read-only while the message still answers success
// (dm-thin.c, read rather than reproduced). So a change is believed only while the
// pool's metadata is still writable after it.
//
// OUT OF DATA SPACE IS NOT THAT: a pool in that mode still commits metadata, and a
// delete there succeeds and stays done (reproduced on kernel 7.0: the id was gone,
// a second delete answered No data available, the mode stayed out_of_data_space),
// so a teardown is not held for space it is itself freeing. Launches on a full pool
// are the node's to refuse.
func (p *Pool) requireHealthy(ctx context.Context, after string) error {
	status, err := p.Status(ctx)
	if err != nil {
		return fmt.Errorf("thinpool: whether %s held after %s cannot be told: %w", p.Name, after, err)
	}

	if status.ReadOnly || status.NeedsCheck {
		return fmt.Errorf("thinpool: %s's metadata is read-only or needs a check after %s, so it may not hold the "+
			"change", p.Name, after)
	}

	return nil
}

// ownsDevice reports whether the device name exists, and refuses one that is not thin
// id over this pool: a thin target whose table names this pool's device number and
// that id (measured on kernel 7.0: `0 131072 thin 252:0 7 7:7`, the pool, the id and
// the origin).
func (p *Pool) ownsDevice(ctx context.Context, id uint32, name string) (bool, error) {
	present, _, err := p.ownedLength(ctx, id, name)

	return present, err
}

// ownedLength is ownsDevice with the device's length, in sectors, from its table.
func (p *Pool) ownedLength(ctx context.Context, id uint32, name string) (bool, int64, error) {
	out, err := p.run(ctx, "dmsetup", "table", name)
	if err != nil {
		if noSuchDevice(err) {
			return false, 0, nil
		}

		return false, 0, fmt.Errorf("thinpool: read the table of %s: %w", name, err)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[0])

	if len(lines) != 1 || len(fields) < 5 || fields[2] != "thin" || fields[4] != strconv.FormatUint(uint64(id), 10) {
		return false, 0, fmt.Errorf("thinpool: the device %s is not thin id %d, so it is not removed", name, id)
	}

	sectors, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || sectors <= 0 || fields[0] != "0" {
		return false, 0, fmt.Errorf("thinpool: the device %s has a table of no length billet makes", name)
	}

	number, err := p.run(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "major,minor", p.Name)
	if err != nil {
		return false, 0, fmt.Errorf("thinpool: read the device number of %s: %w", p.Name, err)
	}

	if fields[3] != strings.TrimSpace(string(number)) {
		return false, 0, fmt.Errorf("thinpool: the device %s is thin id %d of pool %s, not of %s (%s), so it is not "+
			"removed", name, id, fields[3], p.Name, strings.TrimSpace(string(number)))
	}

	return true, sectors, nil
}

// RemoveVolume removes the device name, once its table proves it thin id of this
// pool, deletes the id, and then requires the pool to still be healthy, so a caller
// forgets the volume only on proof it is gone. It is idempotent: a device already
// gone and an id already deleted are each done.
func (p *Pool) RemoveVolume(ctx context.Context, id uint32, name string) error {
	return p.RemoveVolumeJudged(ctx, id, name, nil)
}

// RemoveVolumeJudged is RemoveVolume, with before run once the device is gone and right
// before the id, which holds the volume's blocks, is deleted: a caller that must judge
// the pool before blocks return to it judges it then; its error deletes nothing.
func (p *Pool) RemoveVolumeJudged(ctx context.Context, id uint32, name string, before func() error) error {
	if !validName(name) || name == p.Name {
		return fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	present, err := p.ownsDevice(ctx, id, name)
	if err != nil {
		return err
	}

	// --RETRY, because udev probes a device-mapper device it has just seen, and a
	// removal that lands during the probe answers EBUSY (measured 2026-11-30 on
	// kernel 7.0, on a removal right after a volume's first read).
	if present {
		if _, err := p.run(ctx, "dmsetup", "remove", "--retry", name); err != nil && !noSuchDevice(err) {
			return fmt.Errorf("thinpool: remove the device %s: %w", name, err)
		}
	}

	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}

	if err := p.deleteID(ctx, id); err != nil {
		return err
	}

	return p.requireHealthy(ctx, fmt.Sprintf("deleting thin id %d", id))
}

// DiscardChunk is the most of a volume one DiscardFrom discards: 4 GiB, which took
// 179 ms on the reference drive (kernel 7.0, 2026-12-04), so a caller that holds a
// lock across one call holds it about that long.
const DiscardChunk int64 = 4 << 30

// DiscardFrom discards up to DiscardChunk bytes of the device name's blocks from
// offset, so the pool passes the blocks it frees down to its drive, and answers where
// the next call goes on from and whether the volume is done: discarded to its end, or
// gone. A delete passes none (measured on kernel 7.0, 2026-12-04: a thin id's delete
// returned its 4 GiB to the pool and sent the data device no discard, where a discard
// of the volume took 179 ms and sent 4 GiB of them), and a consumer drive full of
// blocks nothing trimmed writes more for each it is given (#707).
//
// ONLY ON PROOF, FOR EACH CALL: the device's table proves it thin id of this pool,
// and its open count is 0, so a guest a teardown wrongly believed gone, whose VMM
// still holds its disk, keeps every block (the discard's own plain open does not
// conflict with a VMM's). A count that cannot be read discards nothing. Measured on
// kernel 7.0 with dmsetup 1.02.185 on 2026-12-04: the count reads 0 closed and 1 held
// by one reader.
//
// THE NAME IS BILLET'S: a device-mapper name of billet's prefix is made, removed or
// renamed only by billet, under the volumes' lock the caller holds, so the number the
// name has after the checks is the device they read; the descriptor's number makes a
// discard of any other device impossible whatever the path names.
//
// THE DEVICE DISCARDED IS THE ONE PROVED: the discard opens /dev/mapper/<name> and
// requires the descriptor it holds to be the device of that name by number, read
// under the caller's lock, and discards through it (BLKDISCARD), never by a path
// reopened later. before, when given, runs after every other check and right before
// the discard, for a caller that must judge the pool as it is then; its error
// discards nothing.
func (p *Pool) DiscardFrom(
	ctx context.Context, id uint32, name string, offset int64, before func() error,
) (int64, bool, error) {
	if !validName(name) || name == p.Name {
		return offset, false, fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	if offset < 0 || offset%512 != 0 {
		return offset, false, fmt.Errorf("thinpool: %d is no sector offset", offset)
	}

	present, sectors, err := p.ownedLength(ctx, id, name)
	if err != nil {
		return offset, false, err
	}

	size := sectors * 512
	if !present || offset >= size {
		return size, true, nil
	}

	if err := p.closed(ctx, name); err != nil {
		return offset, false, err
	}

	if before != nil {
		if err := before(); err != nil {
			return offset, false, err
		}
	}

	// THE DEVICE BY THE NUMBER ITS NAME HAS NOW, read last; the discard reaches it
	// through the descriptor it opens, which it requires to be that device, so a path
	// that names another by then discards nothing.
	want, err := p.run(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "major,minor", name)
	if err != nil {
		return offset, false, fmt.Errorf("thinpool: read the device number of %s: %w", name, err)
	}

	discard := p.discard
	if discard == nil {
		discard = discardBlocks
	}

	length := min(DiscardChunk, size-offset)
	if err := discard(ctx, "/dev/mapper/"+name, strings.TrimSpace(string(want)), offset, length); err != nil {
		return offset, false, fmt.Errorf("thinpool: discard the blocks of %s: %w", name, err)
	}

	return offset + length, offset+length >= size, nil
}

// Holds answers whether the device name is thin id of this pool, by its table and the
// pool's device number, both read by name: positive proof that a volume billet
// recorded is in this pool, whatever its configured devices resolve to now; false
// for a device that does not exist.
func (p *Pool) Holds(ctx context.Context, id uint32, name string) (bool, error) {
	return p.ownsDevice(ctx, id, name)
}

// openSettle is how long closed waits for a device's open count to read 0, and
// openPoll how often it reads it: udev's watch probes a device-mapper device each time
// a writer closes it, so the count read at once after a blkdiscard read 1 in 51 of 100
// tries and 0 in 20 of 20 tries 200 ms later (kernel 7.0, 2026-12-04).
var (
	openSettle = 2 * time.Second
	openPoll   = 100 * time.Millisecond
)

// closed answers nil once the device name's open count reads 0 within openSettle, and
// an error while it reads anything else or cannot be read: a VMM that still holds the
// disk keeps every block.
func (p *Pool) closed(ctx context.Context, name string) error {
	deadline := time.Now().Add(openSettle)

	for {
		out, err := p.run(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "open", name)
		if err != nil {
			return fmt.Errorf("thinpool: read whether %s is open: %w", name, err)
		}

		open := strings.TrimSpace(string(out))
		if open == "0" {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("thinpool: %s is held open (%q), so none of its blocks is discarded", name, open)
		}

		timer := time.NewTimer(openPoll)
		select {
		case <-ctx.Done():
			timer.Stop()

			return fmt.Errorf("thinpool: read whether %s is open: %w", name, ctx.Err())
		case <-timer.C:
		}
	}
}

// deleteID deletes thin id from the pool; an id the pool does not have is done.
func (p *Pool) deleteID(ctx context.Context, id uint32) error {
	if _, err := p.run(ctx, "dmsetup", "message", p.Device(), "0", fmt.Sprintf("delete %d", id)); err != nil &&
		!unknownThin(err) {
		return fmt.Errorf("thinpool: delete thin id %d from %s: %w", id, p.Name, err)
	}

	return nil
}

// Status is a pool's fill and mode, as `dmsetup status` reports them.
type Status struct {
	MetadataUsed, MetadataTotal int64
	DataUsed, DataTotal         int64
	// OutOfSpace is the pool having run out of data space, or of metadata, which
	// switches it read-only: either way a guest's writes can fail.
	OutOfSpace bool
	// ReadOnly is the metadata read-only (mode ro, or a failed pool): a change the
	// pool answered for may have been rolled back. A pool out of data space alone
	// still commits metadata.
	ReadOnly bool
	// NeedsCheck is the metadata asking for thin_check before the pool is trusted.
	NeedsCheck bool
	// Failed is a pool the kernel has failed, which reports no counters: its fill
	// is unknown, not full or empty.
	Failed bool
}

// DataFill and MetadataFill are fractions of the pool used.
func (s Status) DataFill() float64     { return fraction(s.DataUsed, s.DataTotal) }
func (s Status) MetadataFill() float64 { return fraction(s.MetadataUsed, s.MetadataTotal) }

func fraction(used, total int64) float64 {
	if total <= 0 {
		return 1
	}

	return float64(used) / float64(total)
}

// BlockBytes is a data block's size in bytes: the unit of a pool's data counters.
const BlockBytes = blockSectors * 512

// Status reads the pool's fill and mode after committing its metadata, which is
// what a change is judged by (requireHealthy).
func (p *Pool) Status(ctx context.Context) (Status, error) {
	return p.status(ctx)
}

// Observe reads the pool's fill and mode without committing anything.
//
// A PLAIN STATUS WRITES: dm-thin commits the pool's metadata to answer it, and 30
// reads wrote 240 metadata sectors while 30 with --noflush wrote none (kernel 7.0,
// 2026-11-30), so a scrape, a check and a launch's admission read with --noflush.
func (p *Pool) Observe(ctx context.Context) (Status, error) {
	return p.status(ctx, "--noflush")
}

func (p *Pool) status(ctx context.Context, flags ...string) (Status, error) {
	args := append(append([]string{"status"}, flags...), p.Name)

	out, err := p.run(ctx, "dmsetup", args...)
	if err != nil {
		return Status{}, fmt.Errorf("thinpool: read the status of %s: %w", p.Name, err)
	}

	return ParseStatus(string(out))
}

// ParseStatus reads a thin-pool status line:
//
//	<start> <length> thin-pool <transaction> <used>/<total metadata> <used>/<total data> <held root>
//	ro|rw|out_of_data_space [no_]discard_passdown error|queue_if_no_space needs_check|- ...
//
// A pool whose metadata has failed reports `Fail`, which is out of space for
// billet's purposes: nothing more can be written to it.
func ParseStatus(line string) (Status, error) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 4 || fields[2] != "thin-pool" {
		return Status{}, fmt.Errorf("thinpool: %q is not a thin-pool status", line)
	}

	if fields[3] == "Fail" {
		return Status{Failed: true, OutOfSpace: true, ReadOnly: true, NeedsCheck: true}, nil
	}

	if len(fields) < 8 {
		return Status{}, fmt.Errorf("thinpool: %q is a short thin-pool status", line)
	}

	var s Status

	var err error

	if s.MetadataUsed, s.MetadataTotal, err = usedOf(fields[4]); err != nil {
		return Status{}, err
	}

	if s.DataUsed, s.DataTotal, err = usedOf(fields[5]); err != nil {
		return Status{}, err
	}

	switch fields[7] {
	case "rw":
	case "out_of_data_space":
		s.OutOfSpace = true
	case "ro":
		s.OutOfSpace = true
		s.ReadOnly = true
	default:
		return Status{}, fmt.Errorf("thinpool: %q is not a pool mode", fields[7])
	}

	for _, f := range fields[8:] {
		if f == "needs_check" {
			s.NeedsCheck = true
		}
	}

	return s, nil
}

func usedOf(field string) (int64, int64, error) {
	used, total, ok := strings.Cut(field, "/")
	if !ok {
		return 0, 0, fmt.Errorf("thinpool: %q is not used/total", field)
	}

	u, err := strconv.ParseInt(used, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("thinpool: %q is not used/total", field)
	}

	t, err := strconv.ParseInt(total, 10, 64)
	if err != nil || t <= 0 || u < 0 || u > t {
		return 0, 0, fmt.Errorf("thinpool: %q is not used/total", field)
	}

	return u, t, nil
}

// noSuchDevice reports a dmsetup failure that means the named device does not
// exist, which every removal treats as done.
func noSuchDevice(err error) bool {
	text := err.Error()

	return strings.Contains(text, "No such device or address") || strings.Contains(text, "Device does not exist")
}

// unknownThin reports a pool message refused because the thin id does not exist.
func unknownThin(err error) bool {
	return strings.Contains(err.Error(), "No data available")
}
