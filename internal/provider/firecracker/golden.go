package firecracker

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

// goldenDiskPrefix begins the name of a golden's system disk. It is the store's
// ceph.GoldenPrefix, spelled here because the provider may not import the store;
// a test on each side pins the spelling.
const goldenDiskPrefix = "golden-"

// GoldenRootDisk is a root disk that can publish a builder's root disk as a golden's
// system disk, withdraw a publication that did not complete, and clone a golden's
// generation for a restore. A disk without it cannot capture or restore.
type GoldenRootDisk interface {
	// FreeGeneration is the name, in the store's grammar, of the generation a capture
	// taken at the time at publishes the builder's root disk clone name under: one the
	// clone's own listing
	// proves it does not hold, so a name the capture records is never a snapshot that was
	// already there. A capture records it before it asks PublishRoot to create it (#1267).
	FreeGeneration(ctx context.Context, name string, at time.Time) (string, error)
	// PublishRoot snapshots the clone name as generation, makes it the system disk of
	// golden, labels it with meta (deployment, node, snapshot, scope and builder), and
	// answers the generation, written golden@generation, without copying it.
	PublishRoot(ctx context.Context, name, golden, generation string, meta map[string]string) (string, error)
	// RemoveRootGeneration removes the snapshot generation from the builder's root disk
	// clone name by that exact name, an absent clone or snapshot being nothing to
	// remove: what a capture whose snapshot lost its answer may have left on it.
	RemoveRootGeneration(ctx context.Context, name, generation string) error
	// WithdrawRoot makes a golden's disk the clone name again, so the builder's
	// teardown discards it.
	WithdrawRoot(ctx context.Context, ref, name string) error
	// CloneGolden clones a golden's generation for a restore and maps it, answering
	// the host device.
	CloneGolden(ctx context.Context, ref, name string) (string, error)
	// GoldenNameFree answers nil when golden may be published, and
	// provider.ErrGoldenRetired for a name a reclaim retired; PublishRoot refuses the
	// same, and this asks before a guest is paused.
	GoldenNameFree(ctx context.Context, golden string) error
	// GenerationComponents are the names of the image components billet installed into
	// the generation ref (image@generation), sorted (#1230): none for a generation billet
	// installed nothing into; recorded false for a ref that names no generation billet
	// published (an image pinned to a snapshot of its own), which has no record to read;
	// and an error for a record that could not be read.
	GenerationComponents(ctx context.Context, ref string) (components []string, recorded bool, err error)
	// GoldenSourceLive answers nil when the root disk name is still a clone of a live
	// generation of its image; PublishRoot refuses the same, and this asks before a
	// guest is paused.
	GoldenSourceLive(ctx context.Context, name string) error
}

// GoldenFileStore is a root disk whose store keeps goldens' files beside their disks, so
// a golden captured on one node can be restored on another of the same store, and
// which lists and reclaims them. A disk without it shares, fetches, lists and
// reclaims nothing, and refuses each.
type GoldenFileStore interface {
	// StoreID names the store.
	StoreID(ctx context.Context) (string, error)
	// ShareGoldenFiles copies a golden's state and memory, read from state and memory
	// (exactly stateSize and memorySize bytes), with its record, into the store beside
	// its disk; idempotent.
	ShareGoldenFiles(
		ctx context.Context, builder, deployment string, state io.Reader, stateSize int64, memory io.Reader,
		memorySize int64, record []byte,
	) error
	// SharedGolden reads a share before anything is copied: its record, the deployment
	// that shared it and the exact size of each file.
	SharedGolden(ctx context.Context, builder string) ([]byte, string, int64, int64, error)
	// FetchGoldenFiles copies a share's state and memory to state and memory, refusing
	// a byte past stateSize or memorySize, and anything short of them.
	FetchGoldenFiles(ctx context.Context, builder string, state, memory io.Writer, stateSize, memorySize int64) error
	// GoldenDisks lists the store's goldens.
	GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error)
	// ReclaimGolden removes a golden deployment published from the store.
	ReclaimGolden(ctx context.Context, builder, deployment string) error
	// TrashedGoldenClones lists the clones still reading a reclaimed golden of builder
	// that waits in the store's trash, none when the trash holds no such golden.
	TrashedGoldenClones(ctx context.Context, builder string) ([]string, error)
}

// goldenFiles is this provider's disk as a GoldenFileStore, or why it cannot be one.
func (p *Provider) goldenFiles() (GoldenFileStore, error) {
	store, ok := p.disk.(GoldenFileStore)
	if !ok {
		return nil, fmt.Errorf("firecracker: this node's root disk keeps no golden's files in its store, " +
			"so a golden can be neither shared, fetched, listed nor reclaimed here")
	}

	return store, nil
}

// goldens is this provider's disk as a GoldenRootDisk, or why it cannot be one.
func (p *Provider) goldens() (GoldenRootDisk, error) {
	disk, ok := p.disk.(GoldenRootDisk)
	if !ok {
		return nil, fmt.Errorf("firecracker: this node's root disk cannot keep a golden's system disk, " +
			"so a microVM can be neither captured nor restored here")
	}

	return disk, nil
}

// goldenNameFor is the name of the system disk the microVM id's golden is published
// under: the prefix and the builder's lease id.
//
// THE LEASE, NOT THE SNAPSHOT'S NAME. A snapshot is named by whoever captures it and
// its store is this node's, but the cache pool is shared by every node of a site and
// can be by several deployments, so two captures named alike would claim one disk.
// A lease id is 32 random hex characters, the derivation that keeps root clones
// (billet-<lease>) apart, and the record names the disk for the restore that needs it.
//
// THE LEASE IS PROVED A LEASE ID HERE, before the guest is paused: LeaseOf strips a
// prefix and nothing more, and a name the store would refuse is refused after the
// pause, by which time the guest has stopped for nothing.
func goldenNameFor(id string) (string, error) {
	lease, ok := provider.LeaseOf(id)
	if !ok || !isLeaseID(lease) {
		return "", fmt.Errorf("firecracker: %s does not name a lease, so it is not a microVM billet started",
			bounded(id))
	}

	return goldenDiskPrefix + lease, nil
}

// isLeaseID reports whether s has the shape alloc mints: 32 lowercase hex characters.
func isLeaseID(s string) bool {
	if len(s) != 32 {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// flushDevice writes a mapped disk's dirty host pages back to the device.
//
// A GUEST'S WRITES SIT IN THE HOST'S PAGE CACHE: Firecracker's default block cache
// type (Unsafe, which billet configures) advertises no flush to the guest and never
// fsyncs the backing file, so until the host writes them back a snapshot of the
// device taken from the cluster does not hold them, and the VMM's last close of the
// device, when its drive is replaced, writes every one of them back before the VMM
// answers. This is that write-back, asked for while the guest is paused or done with
// the device.
//
// THE DEVICE COMES FROM billet's OWN RECORD, the shape beside the jail root or the
// cache session's volume, and is opened only if it is a block device under /dev: a
// path inside the jail root is the jailed account's to replace, and root opening it
// would follow whatever it became.
func flushDevice(device string) error {
	disk, err := openDiskDevice(device)
	if err != nil {
		return err
	}
	defer disk.Close()

	if err := disk.Sync(); err != nil {
		return fmt.Errorf("firecracker: flush the disk %s: %w", device, err)
	}

	return nil
}

// diskHandle is an open disk a write-back is made through.
type diskHandle interface {
	Sync() error
	Close() error
}

// openDiskDevice opens device to write it back: a block device under /dev, never
// followed, and never waited on.
func openDiskDevice(device string) (diskHandle, error) {
	if !filepath.IsAbs(device) || filepath.Dir(device) != "/dev" {
		return nil, fmt.Errorf("firecracker: %s is not a device billet mapped", bounded(device))
	}

	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("firecracker: open the disk %s to flush it: %w", device, err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)

		return nil, fmt.Errorf("firecracker: stat the disk %s: %w", device, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		unix.Close(fd)

		return nil, fmt.Errorf("firecracker: %s is not a block device", device)
	}

	return os.NewFile(uintptr(fd), device), nil
}
