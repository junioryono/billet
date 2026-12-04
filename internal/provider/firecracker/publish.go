package firecracker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// What a capture asks the VMM to write, inside its chroot.
//
// NOT THE NAMES A RESTORE LINKS. A restored microVM holds its snapshot as read-only
// links named snapshot.state and snapshot.mem, owned by billet; a capture of it
// asked to write those names would be refused, after the guest was already paused.
const (
	captureStateFile  = "capture.state"
	captureMemoryFile = "capture.mem"
)

var (
	_ provider.GoldenCapturer = (*Provider)(nil)
	_ provider.GoldenRestorer = (*Provider)(nil)
)

// maxCapturedState bounds the state file a capture may publish. Measured at tens of
// kibibytes on v1.16.1; the bound is far above that, and exists because the VMM that
// writes the file is not trusted to stop.
const maxCapturedState = 64 << 20

// copyChunk is how much of a capture is copied between checks for cancellation.
const copyChunk = 64 << 20

// Capture snapshots a running microVM and publishes it under a snapshot name a
// later Restore can name.
//
// CAPTURE ONLY A GUEST YOU TRUST. Every fork restored from the snapshot resumes as
// that guest was, and a VMM that has been taken over writes the snapshot it likes.
// billet keeps such a snapshot from harming the host (see Restore); it cannot make it
// a good golden.
//
// THE GUEST IS LEFT PAUSED. Whether a captured state runs again is the caller's
// decision, because running it duplicates everything in it; Destroy is how it ends.
//
// PUBLISHED BY COPY, NEVER BY RENAME. The VMM wrote the state and memory into its
// jail as the account it runs as, and that account may still hold a descriptor to
// either. A file renamed out of the jail is the same inode, so a descriptor opened
// before would still write to what every later fork maps. A copy is an inode the
// jail has never seen, made by billet, read-only from the moment it is published.
//
// WHOLE OR NOT AT ALL. The copies and their compatibility record are written into a
// staging directory in the store and renamed into place in one step that refuses an
// existing name, so a restore never finds half of a snapshot and a capture never
// replaces one somebody may be running from.
//
// AND WITH ITS OWN SYSTEM DISK. A restored kernel's page cache describes the disk it
// was captured with, so while the guest is paused the root disk is flushed and
// published as the golden's (GoldenRootDisk.PublishRoot), and the record names it. A
// publication of the memory that fails withdraws the disk, so the builder's
// teardown discards it as it would any clone.
//
// IT ANSWERS THE EVIDENCE of what it published, which the caller keeps for every
// Restore of the golden (provider.SnapshotEvidence), and records scope, what the
// control plane admitted the build for, in it. A snapshot that is published and not
// yet durable answers its evidence with errPublishedNotDurable, because a restore can
// already find it.
func (p *Provider) Capture(ctx context.Context, id, snapshot, scope string) (provider.SnapshotEvidence, error) {
	return p.capture(ctx, id, snapshot, scope, nil, nil)
}

// capture is Capture held to what the build's jail records of an application: app and
// cleared are an application build's (CaptureApplication), nil for a build of an image alone.
func (p *Provider) capture(ctx context.Context, id, snapshot, scope string, app *provider.GoldenApplication,
	cleared []provider.ClearedToken,
) (provider.SnapshotEvidence, error) {
	if err := checkSnapshotName(snapshot); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if err := provider.CheckScope(scope); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: capture %s: %w", bounded(id), err)
	}

	goldenName, err := goldenNameFor(id)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	goldens, err := p.goldens()
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	lease, _ := provider.LeaseOf(id)

	// THE HOLD IS WAITED FOR BEFORE THE LEASE IS LOCKED: a lease's lock is part of the
	// node's lifecycle gate, which a List takes whole, and a guest still booting (or one
	// whose image's agent never holds) would keep every launch and teardown on the node
	// waiting behind it. Everything is judged again under the lock below.
	if err := p.goldenBuildAtHold(ctx, id); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	unlock, err := p.lockLease(ctx, id)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}
	defer unlock()

	j, found, err := p.findJail(id)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if !found {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: there is no microVM %s to capture", id)
	}

	owner, err := ownerOf(j)
	if err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}

	if owner != p.owner {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %s belongs to deployment %s, not this one", id,
			bounded(owner))
	}

	// THE VMM A RESTORE WOULD RUN. A jail started by another build is a snapshot no
	// restore here could load, so it is refused before the guest is paused.
	if j.execName != p.execName {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %w: %s runs %s, and a restore here runs %s",
			errSnapshotIncompatible, id, bounded(j.execName), p.execName)
	}

	res, err := resourcesOf(j)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	// AN APPLICATION'S BUILD ONLY BY A CAPTURE THAT NAMES IT AND CLEARS EVERY TOKEN ITS GUEST
	// WAS PUSHED (#518), judged under the lock a push takes: a control plane that never
	// proved them ended, a stale one or an older one, captures nothing that may hold one live.
	if err := admitCapture(id, res, app, cleared, p.buildNow()); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	shape, err := shapeOf(j)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if shape.Image == "" || shape.Device == "" {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %s was launched before billet recorded what it booted, "+
			"so its system disk cannot be published as a golden's", id)
	}

	// ONLY A GOLDEN BUILD, which was given nothing per-lease and holds before it reads
	// anything (ADR-017): a guest that ran a job holds its registration, its cache
	// bearer and whatever it did with them, and every fork would resume holding them.
	if !shape.GoldenBuild {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %s was not launched as a golden build, "+
			"and only a golden build, which holds nothing per-lease, is captured", id)
	}

	// THE DRIVES ITS VMM WAS GIVEN, as its launch recorded them: a golden build launched
	// by a billet that gave it another count would restore against placeholders its
	// state file names no drives for.
	if shape.DriveSlots != provider.MaxVolumes {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %s was launched with %d cache drive slots, "+
			"and a fork here has %d; launch the golden build again", id, shape.DriveSlots, provider.MaxVolumes)
	}

	// STILL AT ITS HOLD, now that the lease is locked: asked once more, briefly, so a
	// guest that left it since (it never does but on a release) is never paused. AN
	// APPLICATION'S BUILD CLAIMING THE APPLICATION THE CAPTURE NAMES (#518), asked by this
	// host itself, never taken on the control plane's word.
	recheck := guesthold.AwaitHeld
	if app != nil {
		recheck = claimsApplication(*app)
	}

	if err := p.askHold(ctx, id, holdRecheck, holdExchange, recheck); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: %w: %s no longer answers at its hold: %w",
			errNeverHeld, id, err)
	}

	guest, err := p.jailKernelDigest(j)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	// BEFORE THE PAUSE, so a host that cannot describe itself never stops a guest.
	record, err := p.hostCompatibility(guest)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	record.Deployment, record.Builder, record.Scope = p.owner, lease, scope
	record.Fingerprint = record.fingerprint()

	// THE BINARY THIS VMM IS RUNNING, NOT THE ONE AT ITS PATH NOW. A build replaced
	// under the same name while the guest ran would otherwise label this snapshot
	// with a VMM it was not taken by, and a restore with the new build would pass.
	//
	// A LABEL, NOT AN AUTHENTICATION. This catches an honest VMM whose binary was
	// upgraded under it. It does not try to prove which process sends the capture's
	// bytes against a VMM that has been taken over, because such a VMM already writes
	// every byte of the snapshot: the label would protect nothing it could not
	// already change. What contains a hostile snapshot is the restore side, which runs
	// billet's own build jailed and refuses a loaded guest of another shape.
	if err := p.checkRunningVMM(ctx, j, res, record.VMM); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	record.VCPUs, record.Memory = shape.VCPUs, shape.Memory

	record.DriveSlots = shape.DriveSlots

	// THE GUEST'S NETWORK, which a fork resumes holding and a workspace's namespace
	// recreates. Read from the host's records, never the guest; a capture that cannot
	// read it publishes a golden no workspace can be restored from, and says so.
	if network, err := p.goldenNet(res); err != nil {
		p.log.Warn("captured a golden without its network, so it restores on a bridge and never as a workspace",
			"runner", id, "error", err)
	} else {
		record.Network = network
	}

	// THE NAME FREE, BEFORE THE GUEST IS PAUSED: PublishRoot refuses a name a reclaim
	// retired, for good, and finding that out after the pause would have stopped the
	// guest for nothing.
	if err := goldens.GoldenNameFree(ctx, goldenName); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: capture %s: %w", id, err)
	}

	// AND ITS GENERATION STILL LIVE, for the same reason: one a reap removed is refused
	// by PublishRoot, after the pause.
	if err := goldens.GoldenSourceLive(ctx, id); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: capture %s: %w", id, err)
	}

	// WHAT BILLET INSTALLED INTO THE GENERATION THE BUILDER BOOTED (#1230), BEFORE THE PAUSE:
	// the plane adds its coding agents' hosts to its workspaces' egress. A read that fails
	// fails the capture, asked again, rather than a golden recorded as carrying nothing; a
	// ref naming no generation billet published records none.
	components, recorded, err := goldens.GenerationComponents(ctx, shape.Image)
	if err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("firecracker: capture %s: read what its generation "+
			"carries: %w", id, err)
	}

	if !recorded {
		p.log.Warn("a golden's capture source is an image billet did not publish, which has no record of its "+
			"components: the golden records none, and its workspaces are given no coding agent's hosts",
			"builder", id, "snapshot", snapshot, "image", shape.Image)
	}

	// THE STORE IS TAKEN BEFORE THE GUEST IS PAUSED, and the wait for it can be
	// abandoned: a capture queued behind another's multi-GiB copy holds this lease's
	// lock while it waits, and a guest paused for that long has stopped for nothing.
	store, err := p.openStore(ctx)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}
	defer store.close()

	// THE GENERATION IS NAMED AND RECORDED BEFORE IT IS CREATED, BEFORE THE PAUSE (#1267),
	// and after the store is held, so a capture that could not take it spends none of the
	// record's bound. A `snap create` whose answer is lost leaves a snapshot on the
	// builder's clone that nothing else names, and the trash refuses to delete a clone
	// that carries one; with its name in the jail's record, the builder's teardown removes
	// it by that name before the clone goes. One an earlier attempt recorded is settled
	// first, so a retry never carries it into the golden.
	generation, err := p.recordCaptureGeneration(ctx, goldens, j, res)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	// AN APPLICATION'S CLAIM ASKED AGAIN, IMMEDIATELY BEFORE THE PAUSE (#518): its hold
	// records what its warm stack keeps as it answers, in the memory every fork resumes,
	// and the wait for the store above may have been long; asked now, that record is what
	// the snapshot holds, and a guest that no longer claims the build is never paused.
	if app != nil {
		if err := p.askHold(ctx, id, holdRecheck, holdExchange, claimsApplication(*app)); err != nil {
			err = fmt.Errorf("firecracker: %w: %s no longer answers at its hold: %w", errNeverHeld, id, err)

			// NOTHING CREATED, SO NOTHING RECORDED: the generation this attempt named is
			// forgotten, so a guest that recovers is not left past its attempts.
			if forgetErr := p.forgetCaptureGeneration(j, res, generation); forgetErr != nil {
				return provider.SnapshotEvidence{}, errors.Join(err, forgetErr)
			}

			return provider.SnapshotEvidence{}, err
		}
	}

	// EVERY CONNECTION CHECKED FOR WHOSE VMM ANSWERS (newVMMAPIAs): this guest has
	// run, so the socket's name is no longer evidence of where it leads.
	if err := capture(ctx, p.apiAs(j.socket(), res.UID),
		snapshotFiles{State: "/" + captureStateFile, Memory: "/" + captureMemoryFile}); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	// THE DISK, WHILE THE GUEST IS PAUSED: flushed, so the cluster holds every write
	// the memory remembers, then published in place.
	if err := p.flushDisk(shape.Device); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	disk, err := goldens.PublishRoot(ctx, id, goldenName, generation, map[string]string{
		"deployment": p.owner, "node": p.nodeName, "snapshot": snapshot, "scope": scope, "builder": lease,
	})
	if err != nil {
		// A GENERATION THAT WAS ALREADY THERE IS NOT THIS CAPTURE'S: the record no longer
		// names it, so no teardown removes a snapshot on this capture's say.
		if errors.Is(err, ErrGenerationTaken) {
			if forgetErr := p.forgetCaptureGeneration(j, res, generation); forgetErr != nil {
				return provider.SnapshotEvidence{}, errors.Join(err, forgetErr)
			}

			return provider.SnapshotEvidence{}, err
		}

		// A GENERATION ANSWERED WITH THE ERROR IS A DISK PUBLISHED, which nothing will
		// name: withdrawn, so the builder's teardown discards it.
		if disk != "" {
			if withdrawErr := goldens.WithdrawRoot(context.WithoutCancel(ctx), disk, id); withdrawErr != nil {
				return provider.SnapshotEvidence{}, errors.Join(err, fmt.Errorf("firecracker: and the golden's "+
					"system disk %s stays published with no snapshot naming it: %w", disk, withdrawErr))
			}
		}

		return provider.SnapshotEvidence{}, err
	}

	record.Image, record.Disk = shape.Image, disk

	published, digest, err := p.publishCapture(ctx, j, res, shape, store, snapshot, record)
	if err != nil {
		// A SNAPSHOT ALREADY VISIBLE KEEPS ITS DISK: a restore of it clones that disk,
		// so only a publication that never reached its name is withdrawn.
		if errors.Is(err, errPublishedNotDurable) {
			ev := published.evidence(digest)
			if recorded {
				ev.Components = &components
			}

			return ev, err
		}

		// ON A CONTEXT OF ITS OWN: the usual reason the publication failed is that
		// the caller's context ended.
		if withdrawErr := goldens.WithdrawRoot(context.WithoutCancel(ctx), disk, id); withdrawErr != nil {
			return provider.SnapshotEvidence{}, errors.Join(err, fmt.Errorf("firecracker: and the golden's system disk %s "+
				"stays published with no snapshot naming it: %w", disk, withdrawErr))
		}

		return provider.SnapshotEvidence{}, err
	}

	ev := published.evidence(digest)
	if recorded {
		ev.Components = &components
	}

	return ev, nil
}

// maxCaptureAttempts bounds the generations one golden build's captures may name, each of
// which its record keeps for its teardown: far more than the attempts a build is retried
// for, and a bound on a record that only grows.
const maxCaptureAttempts = 16

// recordCaptureGeneration names the generation a capture of j publishes its root disk
// under and records it in j's resources, durably, before anything creates it, settling
// first every one an earlier attempt recorded: removed from the builder's clone by its
// exact name, absent only on the store's proof. The record keeps them all, since a
// create cut short can land after a removal found it absent. Anything failing refuses
// the capture, whose guest has not been paused. The caller holds the lease's lock.
//
// A REAL RETRY RARELY GETS HERE: a capture that failed after its pause leaves its guest
// paused, and a paused guest does not answer its hold, which a capture asks first. The
// settling is for one that does, and the teardown (removeCaptureGenerations) for the rest.
func (p *Provider) recordCaptureGeneration(ctx context.Context, goldens GoldenRootDisk, j jail,
	claimed resources,
) (string, error) {
	res, err := claimedResources(j, claimed)
	if err != nil {
		return "", err
	}

	if len(res.Captures) >= maxCaptureAttempts {
		return "", fmt.Errorf("firecracker: capture %s: its record already names %d generations, the most one "+
			"golden build's captures may; launch the golden build again", j.id, len(res.Captures))
	}

	// ONLY WHERE THE CLONE WAS MADE (#1285), before a generation is chosen or its guest paused:
	// what the capture settles, flushes and publishes is that clone's.
	if err := p.rootStoreHolds(ctx, j.id, res); err != nil {
		return "", fmt.Errorf("firecracker: capture %s: %w", j.id, err)
	}

	if err := removeGenerations(ctx, goldens, j.id, res.Captures); err != nil {
		return "", fmt.Errorf("firecracker: capture %s: %w", j.id, err)
	}

	generation, err := goldens.FreeGeneration(ctx, j.id, time.Now())
	if err != nil {
		return "", fmt.Errorf("firecracker: capture %s: name the generation it creates: %w", j.id, err)
	}

	res.Captures = append(res.Captures, generation)

	if err := p.writeResources(j, res); err != nil {
		return "", fmt.Errorf("firecracker: capture %s: record the generation it creates: %w", j.id, err)
	}

	return generation, nil
}

// ErrGenerationTaken is a generation a publication found already on its builder's clone,
// which it neither created nor removes: the disk answers it, through the error it wraps.
var ErrGenerationTaken = errors.New("the generation was already on the builder's root disk")

// forgetCaptureGeneration takes generation out of j's record, whose capture found it
// already on the clone and so did not create it. The caller holds the lease's lock.
func (p *Provider) forgetCaptureGeneration(j jail, claimed resources, generation string) error {
	res, err := claimedResources(j, claimed)
	if err != nil {
		return err
	}

	i := slices.Index(res.Captures, generation)
	if i < 0 {
		return nil
	}

	res.Captures = slices.Delete(res.Captures, i, i+1)

	if err := p.writeResources(j, res); err != nil {
		return fmt.Errorf("firecracker: capture %s: the record still names the generation %s it did not create, "+
			"which a teardown would remove: %w", j.id, generation, err)
	}

	return nil
}

// CaptureGenerations is a root disk that can remove a capture's generation from a
// builder's clone: every disk that can capture (GoldenRootDisk), and one a node moved
// to a root pool after a capture on the store (thinroot), whose clone it still discards.
type CaptureGenerations interface {
	RemoveRootGeneration(ctx context.Context, name, generation string) error
}

// removeCaptureGenerations removes from j's root disk every generation its record says a
// capture named, each by its exact name, before the disk itself goes: a clone that still
// carries one is one the store's trash cannot delete (#1267). Nothing for a jail whose
// record names none; a disk that cannot remove one keeps the jail that names it.
func (p *Provider) removeCaptureGenerations(ctx context.Context, j jail, res resources) error {
	if len(res.Captures) == 0 {
		return nil
	}

	disk, ok := p.disk.(CaptureGenerations)
	if !ok {
		return fmt.Errorf("firecracker: %s's record names the generations %v its captures named, and this node's "+
			"root disk cannot remove one", j.id, res.Captures)
	}

	return removeGenerations(ctx, disk, j.id, res.Captures)
}

// rootStoreHolds answers nil when a teardown of the jail id's root disk acts where its
// record says the disk was made (#1285). Elsewhere, or where that cannot be told, keeps the
// jail for a person to decide; a jail whose record names none is judged as it was before
// stores were recorded.
func (p *Provider) rootStoreHolds(ctx context.Context, id string, res resources) error {
	if res.RootStore == "" {
		return nil
	}

	stores, ok := p.disk.(RootStores)
	if !ok {
		return fmt.Errorf("firecracker: %s's root disk was made in %s, and this node's root disk cannot say where "+
			"it is kept now, so its jail is kept for a person to decide", id, res.RootStore)
	}

	if err := stores.RootStoreHolds(ctx, id, res.RootStore); err != nil {
		return fmt.Errorf("firecracker: %s's root disk was made in %s, and is not let go of here; its jail is kept "+
			"for a person to decide: %w", id, res.RootStore, err)
	}

	return nil
}

// markRootDiscarded records in j's record that its root disk, and what its microVM held of its
// store, is let go of: a Destroy after it skips all of it, rather than ask a store configured
// since and act there by name. A record that cannot be written (a filesystem out of inodes)
// does not stop the jail's removal, which may free what it needs; a Destroy after a removal
// that also failed lets go of it again, as one did before this was recorded.
func (p *Provider) markRootDiscarded(j jail, res *resources) {
	// THE RECORD AS IT IS NOW, its flag the one change: a launch's unwind holds the copy it
	// started with, and what its restore wrote since stays.
	current, err := claimedResources(j, *res)
	if err != nil {
		p.log.Warn("could not read a microVM's record to say its root disk is discarded; a Destroy after a "+
			"removal that fails lets go of it again", "runner", j.id, "error", err)

		return
	}

	*res = current
	res.RootDiscarded = j.id

	if err := p.writeResources(j, *res); err != nil {
		p.log.Warn("could not record that a microVM's root disk is discarded; a Destroy after a removal that "+
			"fails lets go of it again", "runner", j.id, "error", err)
	}
}

// removeGenerations removes each of generations from the root disk clone name.
func removeGenerations(ctx context.Context, disk CaptureGenerations, name string, generations []string) error {
	for _, generation := range generations {
		if err := disk.RemoveRootGeneration(ctx, name, generation); err != nil {
			return fmt.Errorf("remove the generation %s a capture of %s may have left on its root disk: %w",
				generation, name, err)
		}
	}

	return nil
}

// goldenBuildAtHold refuses id unless it is a golden build of this deployment whose
// guest answers at its hold, waiting for that within ctx and the hold's bound. It reads
// only billet's own records and asks the guest; Capture judges all of it again under
// the lease's lock.
func (p *Provider) goldenBuildAtHold(ctx context.Context, id string) error {
	j, found, err := p.findJail(id)
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("firecracker: there is no microVM %s to capture", id)
	}

	shape, err := shapeOf(j)
	if err != nil {
		return err
	}

	if !shape.GoldenBuild {
		return fmt.Errorf("firecracker: %s was not launched as a golden build, and only a golden build, "+
			"which holds nothing per-lease, is captured", id)
	}

	return p.awaitHold(ctx, id)
}

// errPublishedNotDurable is a snapshot renamed into place whose directories could not
// be synced after: it is visible and may be restored, and may not survive a crash.
var errPublishedNotDurable = fmt.Errorf("the snapshot is published and not yet durable: %w",
	provider.ErrGoldenNotDurable)

// heldStore is the snapshot store, open and locked for one publish.
type heldStore struct {
	path   string
	fd     int
	unlock func()
}

func (s heldStore) close() {
	s.unlock()
	_ = unix.Close(s.fd)
}

// openStore opens the snapshot store, creating it if need be, and takes its publish
// lock, giving up when ctx does.
func (p *Provider) openStore(ctx context.Context) (heldStore, error) {
	store := p.snapshotsDir()

	if err := os.MkdirAll(store, 0o755); err != nil {
		return heldStore{}, fmt.Errorf("firecracker: create the snapshot store %s: %w", store, err)
	}

	fd, err := openOwnedDir(unix.AT_FDCWD, store)
	if err != nil {
		return heldStore{}, err
	}

	unlock, err := lockStore(ctx, fd, store)
	if err != nil {
		return heldStore{}, errors.Join(err, unix.Close(fd))
	}

	return heldStore{path: store, fd: fd, unlock: unlock}, nil
}

// maxSnapshotName bounds a snapshot's name, which the golden's disk records.
const maxSnapshotName = 200

// checkSnapshotName refuses a snapshot name that is not one plain directory entry of
// printable ASCII, at most maxSnapshotName bytes, that begins with neither a dot nor a
// dash: the golden's disk records it as a positional argument, and a capture finding
// that out after the pause would have stopped its guest for nothing.
func checkSnapshotName(name string) error {
	if err := checkLabel(name, maxSnapshotName); err != nil || name != filepath.Base(name) ||
		strings.HasPrefix(name, ".") {
		return fmt.Errorf("firecracker: %w: %s is not a plain snapshot name", errSnapshotNotPublished,
			bounded(name))
	}

	return nil
}

// checkLabel refuses a value a golden's disk could not record as it is: empty, longer
// than limit, beginning with a dash or a space, or holding anything but printable ASCII.
func checkLabel(value string, limit int) error {
	if value == "" || len(value) > limit || value[0] == '-' || value[0] == ' ' {
		return fmt.Errorf("%s is empty, longer than %d bytes, or begins with a dash or a space", bounded(value),
			limit)
	}

	for i := range len(value) {
		if b := value[i]; b < 0x20 || b > 0x7e {
			return fmt.Errorf("%s holds a byte that is not printable ASCII", bounded(value))
		}
	}

	return nil
}

// checkRunningVMM refuses a microVM whose running VMM is not the build at execPath.
func (p *Provider) checkRunningVMM(ctx context.Context, j jail, res resources, want string) error {
	running, err := p.runningVMM(ctx, j, res)
	if err != nil {
		return err
	}
	defer running.Close()

	got, err := p.digests.ofOpen(running, "the running VMM")
	if err != nil {
		return fmt.Errorf("firecracker: digest the VMM %s is running: %w", j.id, err)
	}

	if got != want {
		return fmt.Errorf("firecracker: %w: %s is running a Firecracker build other than %s, which was "+
			"replaced while it ran", errSnapshotIncompatible, j.id, p.execPath)
	}

	return nil
}

// jailKernelDigest is the digest of the kernel linked into a jail, read through a
// descriptor that does not follow a link, and only if billet put it there.
//
// THE JAIL ROOT BELONGS TO THE JAILED ACCOUNT, which may rename anything in it, so the
// name alone proves nothing; a file billet's account owns is one that account cannot
// have made.
func (p *Provider) jailKernelDigest(j jail) (string, error) {
	path := filepath.Join(j.root(), guestKernel)

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("firecracker: open the guest kernel of %s: %w", j.id, err)
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", fmt.Errorf("firecracker: read the guest kernel of %s: %w", j.id, err)
	}

	if !linkedByBillet(st) {
		return "", fmt.Errorf("firecracker: the guest kernel in the jail of %s is not the file billet "+
			"linked there", j.id)
	}

	return p.digests.ofOpen(f, path)
}

// publishCapture copies a capture out of its jail into the snapshot store.
//
// ONE PUBLISHER AT A TIME, under a lock on the store, which is also what makes a
// staging directory found there provably abandoned: a capture killed mid-copy leaves
// gigabytes under a random name no later capture would choose, so each one sweeps
// them first.
//
// It answers the record as published, with the digests of the files it copied, and
// the digest of the record's own bytes.
func (p *Provider) publishCapture(
	ctx context.Context, j jail, res resources, shape guestShape, held heldStore, name string,
	record compatibility,
) (compatibility, string, error) {
	store, storeFD := held.path, held.fd

	p.sweepStaging(store)

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: name a staging directory: %w", err)
	}

	staging := stagingPrefix + hex.EncodeToString(suffix[:])
	stagingPath := filepath.Join(store, staging)

	if err := unix.Mkdirat(storeFD, staging, 0o700); err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: stage the snapshot %s: %w", name, err)
	}

	// A FAILED PUBLISH TAKES ITS STAGING WITH IT, and says so if it cannot.
	fail := func(err error) (compatibility, string, error) {
		if rmErr := os.RemoveAll(stagingPath); rmErr != nil {
			return compatibility{}, "", errors.Join(err, fmt.Errorf("firecracker: remove the staged "+
				"snapshot %s: %w", stagingPath, rmErr))
		}

		return compatibility{}, "", err
	}

	record, digest, err := p.stage(ctx, j, res, shape, storeFD, staging, record)
	if err != nil {
		return fail(err)
	}

	if err := renameNoReplace(storeFD, staging, storeFD, name); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return fail(fmt.Errorf("firecracker: a snapshot named %s is already published, and billet "+
				"never replaces one: %w", name, err))
		}

		return fail(fmt.Errorf("firecracker: publish the snapshot %s: %w", name, err))
	}

	// THE NAME AND THE STORE BOTH DURABLE before success is reported: the store may
	// have been created by this call, and its own entry is in the directory above.
	if err := p.syncDir(store); err != nil {
		return record, digest, fmt.Errorf("firecracker: %w: sync the published snapshot %s: %w",
			errPublishedNotDurable, name, err)
	}

	if err := p.syncDir(filepath.Dir(store)); err != nil {
		return record, digest, fmt.Errorf("firecracker: %w: sync the snapshot store %s: %w",
			errPublishedNotDurable, store, err)
	}

	// THE JAIL'S COPIES GO, because each is the guest's whole memory again. Not a
	// failure of the capture if they will not: Destroy removes the jail with them.
	for _, file := range []string{captureStateFile, captureMemoryFile} {
		if err := os.Remove(filepath.Join(j.root(), file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			p.log.Warn("left a captured file in its jail", "runner", j.id, "file", file, "error", err)
		}
	}

	return record, digest, nil
}

// stage fills a staging directory with the capture's copies and its record, and
// answers the record with the digests of the copies, and the digest of the record's
// bytes as written.
func (p *Provider) stage(
	ctx context.Context, j jail, res resources, shape guestShape, storeFD int, staging string,
	record compatibility,
) (compatibility, string, error) {
	stagingFD, err := unix.Openat(storeFD, staging, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: open the staged snapshot %s: %w", staging, err)
	}
	defer unix.Close(stagingFD)

	root, err := unix.Open(j.root(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: open the jail root %s: %w", j.root(), err)
	}
	defer unix.Close(root)

	for _, c := range []struct {
		from, to string
		limit    int64
		digest   *string
	}{
		{captureStateFile, snapshotStateFile, maxCapturedState, &record.StateDigest},
		{captureMemoryFile, snapshotMemoryFile, shape.Memory, &record.MemoryDigest},
	} {
		digest, err := p.copyOut(ctx, root, stagingFD, c.from, c.to, c.limit, j, res)
		if err != nil {
			return compatibility{}, "", err
		}

		*c.digest = digest
	}

	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: encode the compatibility of %s: %w", j.id, err)
	}

	encoded = append(encoded, '\n')

	if err := p.writePublished(stagingFD, compatibilityFile, encoded); err != nil {
		return compatibility{}, "", err
	}

	if err := unix.Fchmod(stagingFD, 0o755); err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: open the staged snapshot %s for reading: %w", staging, err)
	}

	if err := unix.Fsync(stagingFD); err != nil {
		return compatibility{}, "", fmt.Errorf("firecracker: sync the staged snapshot %s: %w", staging, err)
	}

	return record, recordDigest(encoded), nil
}

// copyOut copies one file the VMM wrote in its jail into a staged snapshot.
//
// JUDGED THROUGH ITS DESCRIPTOR, opened without following a link: the jailed account
// owns the directory, so the name could be anything by now. It must be a regular file
// the jailed account owns (jailWrote), no larger than limit, and the same file, the
// same size, after the copy as before it.
//
// BOUNDED, AND STOPPABLE. The VMM that wrote it is not trusted to stop, so no more
// than limit bytes are ever read, and the copy checks for cancellation between
// chunks rather than running to the end of a file billet did not size.
//
// It answers the SHA-256 of what it wrote, taken from the bytes as they were copied,
// so the digest is of the published file and costs no second read.
func (p *Provider) copyOut(
	ctx context.Context, root, staging int, from, to string, limit int64, j jail, res resources,
) (string, error) {
	fd, err := unix.Openat(root, from, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("firecracker: open the captured %s in the jail of %s: %w", from, j.id, err)
	}

	src := os.NewFile(uintptr(fd), filepath.Join(j.root(), from))
	defer src.Close()

	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return "", fmt.Errorf("firecracker: read the captured %s of %s: %w", from, j.id, err)
	}

	if before.Mode&unix.S_IFMT != unix.S_IFREG || !p.jailWrote(before, res) {
		return "", fmt.Errorf("firecracker: the captured %s in the jail of %s is not a file its VMM wrote",
			from, j.id)
	}

	if before.Size > limit {
		return "", fmt.Errorf("firecracker: the captured %s of %s is %d bytes, more than the %d its guest "+
			"can hold", from, j.id, before.Size, limit)
	}

	dstFD, err := unix.Openat(staging, to,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o400)
	if err != nil {
		return "", fmt.Errorf("firecracker: stage %s: %w", to, err)
	}

	dst := os.NewFile(uintptr(dstFD), to)
	defer dst.Close()

	hash := sha256.New()
	out := io.MultiWriter(dst, hash)

	var copied int64

	for copied < before.Size {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("firecracker: copying the captured %s of %s was canceled: %w", from, j.id, err)
		}

		n, err := io.CopyN(out, src, min(copyChunk, before.Size-copied))
		copied += n

		if err != nil {
			return "", fmt.Errorf("firecracker: copy the captured %s of %s: %w", from, j.id, err)
		}
	}

	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return "", fmt.Errorf("firecracker: re-read the captured %s of %s: %w", from, j.id, err)
	}

	if identityOf(from, &after) != identityOf(from, &before) {
		return "", fmt.Errorf("firecracker: the captured %s of %s changed while it was copied", from, j.id)
	}

	if err := p.sealPublished(dst, to); err != nil {
		return "", err
	}

	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// writePublished writes a small file into a staged snapshot, sealed as the rest are.
func (p *Provider) writePublished(dir int, file string, content []byte) error {
	fd, err := unix.Openat(dir, file, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o400)
	if err != nil {
		return fmt.Errorf("firecracker: stage %s: %w", file, err)
	}

	f := os.NewFile(uintptr(fd), file)
	defer f.Close()

	if _, err := f.Write(content); err != nil {
		return fmt.Errorf("firecracker: write %s: %w", file, err)
	}

	return p.sealPublished(f, file)
}

// sealPublished makes a staged file read-only to everyone, then durable.
//
// THE MODE BEFORE THE SYNC, because the sync is what makes the inode's metadata
// durable: a mode changed after it could be lost to a crash, leaving a published
// file a restore refuses as not read-only.
func (p *Provider) sealPublished(f *os.File, file string) error {
	if err := f.Chmod(0o444); err != nil {
		return fmt.Errorf("firecracker: make %s read-only: %w", file, err)
	}

	if err := p.syncFile(f); err != nil {
		return fmt.Errorf("firecracker: sync %s: %w", file, err)
	}

	return nil
}

// stagingPrefix names a snapshot being published. checkSnapshotName refuses any name
// beginning with a dot, so no restore can name one.
const stagingPrefix = ".staging-"

// publishLock is the store's lock file. It stays in the store for good: a lock file
// removed while somebody waits on it lets the next publisher lock a new inode
// beside them.
const publishLock = ".publish.lock"

// lockStore takes the store's publish lock, polling so the wait ends when ctx does.
func lockStore(ctx context.Context, storeFD int, store string) (func(), error) {
	fd, err := openPublishLock(storeFD)
	if err != nil {
		return nil, fmt.Errorf("firecracker: open the publish lock of %s: %w", store, err)
	}

	ticker := time.NewTicker(lifecycleLockPoll)
	defer ticker.Stop()

	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = unix.Close(fd) }, nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("firecracker: lock the snapshot store %s: %w", store, err),
				unix.Close(fd))
		}

		select {
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("firecracker: wait for the snapshot store %s: %w", store,
				ctx.Err()), unix.Close(fd))
		case <-ticker.C:
		}
	}
}

// openPublishLockAttempts bounds openPublishLock's retries. Each retry means another
// opener created or removed the name in between, which the store never does more than
// once, so a handful is ample.
const openPublishLockAttempts = 8

// openPublishLock opens the store's lock file, creating it if it is absent, without
// ever racing a plain O_CREAT: it opens an existing file, creates an absent one with
// O_EXCL, and opens again when another opener created it first.
//
// NOT A PLAIN O_CREAT, because on APFS two openat(O_CREAT) calls racing on the same
// new name fail one of them with ENOENT: measured on 2026-12-01 (darwin, macOS APFS),
// 954 to 1,761 of 2,000 fresh directories, where this sequence failed none of 12,000
// opens. Two fetches of one golden open a fresh store's lock at the same moment (#1065).
func openPublishLock(storeFD int) (int, error) {
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_CLOEXEC

	var err error

	for range openPublishLockAttempts {
		var fd int

		fd, err = unix.Openat(storeFD, publishLock, flags, 0)
		if !errors.Is(err, unix.ENOENT) {
			return fd, err
		}

		fd, err = unix.Openat(storeFD, publishLock, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
		if !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.ENOENT) {
			return fd, err
		}
	}

	return -1, err
}

// sweepStaging removes staging directories abandoned by a publish or a fetch that was
// killed, and snapshots a removal withdrew and was killed before unlinking. The caller
// holds the store's publish lock, so none of them is in use.
func (p *Provider) sweepStaging(store string) {
	entries, err := os.ReadDir(store)
	if err != nil {
		p.log.Warn("could not look for abandoned snapshot staging", "store", store, "error", err)

		return
	}

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), stagingPrefix) && !strings.HasPrefix(entry.Name(), removingPrefix) {
			continue
		}

		// A FETCH FILLS ITS STAGING WITHOUT THE PUBLISH LOCK, holding a lock on the
		// directory itself instead (publishFetched): one this cannot take is in use, and
		// one it takes is held through its removal, so no fetch can begin filling it.
		release, busy, err := lockStaging(filepath.Join(store, entry.Name()))
		if busy || err != nil {
			if err != nil {
				p.log.Warn("could not tell whether snapshot staging is in use", "store", store,
					"staging", entry.Name(), "error", err)
			}

			continue
		}

		if err := os.RemoveAll(filepath.Join(store, entry.Name())); err != nil {
			p.log.Warn("could not remove abandoned snapshot staging", "store", store,
				"staging", entry.Name(), "error", err)
		}

		release()
	}
}

// lockStaging takes the lock on a staging directory, which a fetch holds while it
// fills one, and answers how to let it go; busy when another holds it. A directory
// gone since it was listed is busy, since there is nothing to remove.
func lockStaging(path string) (func(), bool, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, true, nil
		}

		return nil, false, err
	}

	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)

		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, true, nil
		}

		return nil, false, err
	}

	return func() { _ = unix.Close(fd) }, false, nil
}

// jailWritten reports whether a file in a jail is owned by the account its VMM runs as.
func jailWritten(st unix.Stat_t, res resources) bool {
	return res.UID > 0 && int(st.Uid) == res.UID
}

// linkedByBillet reports whether a file in a jail is one billet put there: a regular
// file owned by the account billet runs as, which the jailed account cannot create.
func linkedByBillet(st unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && int(st.Uid) == os.Geteuid()
}
