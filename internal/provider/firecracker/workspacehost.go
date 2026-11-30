package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/provider"
)

var _ provider.WorkspaceHost = (*Provider)(nil)

// A WORKSPACE IS A RESTORE OF A GOLDEN WITH A CHECKOUT OF ITS OWN (ADR-017, #976): a
// fork in a network namespace of its own (#510), and a volume in the site's Ceph cache
// pool, named for the workspace, that no golden ever saw. The volume is attached after
// the restore by replacing cache slot 0, whose placeholder every golden declares, and
// the guest mounts it only once the host has said so (checkout-bytes) and the device
// has that size, which the empty placeholder never has. Measured on ubuntu-01
// (Firecracker v1.16.1, 2026-11-30): the restored guest saw the replaced slot's new
// capacity with no rescan and mounted it within about a second.

// checkoutSlot is the cache slot a workspace's checkout replaces: /dev/vdb in the
// guest, which is what the agent waits on.
const checkoutSlot = 0

// checkoutBytesKey is the metadata key that tells the guest its checkout is attached,
// and how large it is. Written only after the slot holds the volume.
const checkoutBytesKey = "checkout-bytes"

// workspaceVolumePrefix begins a workspace volume's name: the store's
// ceph.WorkspaceVolumePrefix and the control plane's workspace.VolumeName, spelled here
// because a provider imports neither; a test on each side pins the spelling.
const workspaceVolumePrefix = "workspace-"

// WorkspaceVolumes is a root disk whose store keeps workspaces' checkout volumes: a
// volume created on its first use, mapped on one host at a time, and discarded through
// the store's trash. A disk without it runs no workspace.
type WorkspaceVolumes interface {
	// ClaimWorkspaceVolume makes the volume deployment's, creating it at sizeBytes if
	// it does not exist, and refuses one another deployment holds. It maps nothing.
	ClaimWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) error
	// MapWorkspaceVolume answers the host device deployment's volume is mapped at here,
	// mapping it, and refuses one another host or client has open.
	MapWorkspaceVolume(ctx context.Context, name, deployment string) (string, error)
	// UnmapWorkspaceVolume lets go of every mapping of deployment's volume on this
	// host, keeping the volume, and answers nil only once none is left.
	UnmapWorkspaceVolume(ctx context.Context, name, deployment string) error
	// DiscardWorkspaceVolume removes deployment's volume, which nothing may have
	// open; one already gone is success.
	DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error
}

// workspaceVolumes is this provider's disk as WorkspaceVolumes, or why it cannot be.
func (p *Provider) workspaceVolumes() (WorkspaceVolumes, error) {
	volumes, ok := p.disk.(WorkspaceVolumes)
	if !ok {
		return nil, fmt.Errorf("%w: this node's root disk keeps no workspace volumes",
			provider.ErrWorkspaceNotReady)
	}

	return volumes, nil
}

// WorkspaceReady is nil when this node can start a workspace now: a range for its
// veths, an egress host that can apply its list, the routes and the host's rules
// around every workspace proved in force, a root disk that restores goldens and one
// that keeps checkout volumes. Anything missing or unproved refuses every launch
// (ADR-017).
func (p *Provider) WorkspaceReady(ctx context.Context) error {
	if !p.pool.IsValid() {
		return fmt.Errorf("%w: this node has no node.firecracker.workspace_network to give a workspace's veth "+
			"an address in", provider.ErrWorkspaceNotReady)
	}

	if err := p.EgressReady(); err != nil {
		return fmt.Errorf("%w: a workspace's allowlist cannot be applied: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return fmt.Errorf("%w: the host's rules around workspaces are not in force: %w",
			provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.goldens(); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.workspaceVolumes(); err != nil {
		return err
	}

	return nil
}

// checkWorkspaceLaunch refuses a launch that is not a workspace's with its own
// checkout, before anything is asked of the host.
func checkWorkspaceLaunch(spec provider.Spec) error {
	switch {
	case spec.Workload != provider.WorkloadWorkspace:
		return fmt.Errorf("firecracker: %s asks LaunchWorkspace to run a %s", spec.Name, spec.Workload)
	case spec.Workspace == nil:
		return fmt.Errorf("firecracker: %s asks to run a workspace and names none", spec.Name)
	case !isWorkspaceID(spec.Workspace.WorkspaceID):
		return fmt.Errorf("firecracker: %s names workspace %s, which is not a workspace's id", spec.Name,
			bounded(spec.Workspace.WorkspaceID))
	case spec.Workspace.Volume != workspaceVolumePrefix+spec.Workspace.WorkspaceID:
		// THE VOLUME IS DERIVED FROM THE WORKSPACE, never taken as given: a command
		// naming another workspace's volume would attach its checkout to this one.
		return fmt.Errorf("firecracker: workspace %s names volume %s, and a workspace's checkout is %s%s",
			spec.Workspace.WorkspaceID, bounded(spec.Workspace.Volume), workspaceVolumePrefix,
			spec.Workspace.WorkspaceID)
	}

	return nil
}

// isWorkspaceID reports whether id has the shape the control plane gives one: 32
// lower-case hex characters, the same as a lease's.
func isWorkspaceID(id string) bool {
	if len(id) != 32 {
		return false
	}

	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// LaunchWorkspace restores the golden want names as spec's VMM, in a network namespace
// of its own, and attaches the workspace's checkout once the fork runs.
//
// ASKED AGAIN, IT FINISHES: a launch whose answer was lost, or whose attach failed after
// the restore, finds its fork by name and attaches what it has not, since the control
// plane asks again whenever an answer is lost.
//
// A FORK WITHOUT ITS CHECKOUT IS NOT A WORKSPACE, so one whose attach fails is ended,
// and the error says so only once the end is proved; a fork that could not be ended
// is left for the caller's could-not-tell. ONLY ON PROOF NOTHING OF THE GUEST'S CAN BE ON
// IT: its record, read under the same hold of the lease's lock as the teardown
// (destroyNeverAttached), saying its checkout was never attached. A fork whose checkout
// is attached, or whose record cannot be read, answers its error and is left running,
// since its guest may have written to it; whether this call restored it decides
// nothing, since a launch asked twice at once can restore in one and attach in the
// other.
func (p *Provider) LaunchWorkspace(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	if err := checkWorkspaceLaunch(spec); err != nil {
		return nil, err
	}

	if _, err := p.workspaceVolumes(); err != nil {
		return nil, err
	}

	inst, found, err := p.Find(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	if !found {
		// THE RESTORE ATTACHES NOTHING: its VMM's slots are the golden's empty
		// placeholders, and the checkout replaces one below.
		restore := spec
		ws := *spec.Workspace
		ws.Volume = ""
		restore.Workspace = &ws

		if inst, err = p.Restore(ctx, restore, snapshot, want); err != nil {
			return nil, err
		}
	} else if !inst.Running {
		// A FORK THAT IS NOT EXECUTING IS TORN DOWN, ITS CHECKOUT KEPT: Find answers not
		// running only for a VMM proved gone or one not executing its guest (paused, as a
		// restore cut short between its load and its resume leaves one), so nothing of
		// the guest's is being written, and a fork left so would be asked to launch again
		// for ever. Its end proved, the caller can say nothing started.
		if _, err := p.Destroy(context.WithoutCancel(ctx), spec.Name); err != nil {
			return nil, fmt.Errorf("firecracker: %s exists and is not running, and could not be torn down: %w",
				spec.Name, err)
		}

		return nil, fmt.Errorf("firecracker: %s had ended, and was torn down, its checkout kept", spec.Name)
	}

	if err := p.attachCheckout(ctx, spec.Name, spec.Workspace.Volume); err != nil {
		if derr := p.destroyNeverAttached(context.WithoutCancel(ctx), spec.Name); derr != nil {
			return nil, errors.Join(err, fmt.Errorf("firecracker: %s may have its checkout attached, and "+
				"finishing its launch failed, so it is left running: %w", spec.Name, derr))
		}

		return nil, fmt.Errorf("firecracker: %s was ended, because its checkout could not be attached: %w",
			spec.Name, err)
	}

	return inst, nil
}

// errAttachedSince refuses the end of a fork whose checkout a concurrent launch attached
// after the failed one read its record.
var errAttachedSince = errors.New("its checkout was attached by another launch since, so it is left running")

// destroyNeverAttached ends a fork only while its record, read under the same hold of
// the lease's lock as the teardown, still says its checkout was never attached: a
// launch asked twice at once may attach in one while the other fails.
func (p *Provider) destroyNeverAttached(ctx context.Context, name string) error {
	return p.destroyGuarded(ctx, name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if res.CheckoutDevice != "" {
			return errAttachedSince
		}

		return nil
	})
}

// attachCheckout gives a running workspace fork its checkout, under the lease's lock:
//   - the volume claimed for this deployment, which maps nothing;
//   - only then named in the jail's resources, so a teardown after a crash knows to
//     let go of its mapping, and never of a volume a refused claim named;
//   - mapped, and refused while another VMM on this host names it;
//   - swapped into the checkout slot, and the PATCH's answer recorded as the
//     attachment (CheckoutDevice), unless that record and the slot both already say
//     so: the device node is renamed into the slot before the PATCH, so a slot that
//     holds the device proves nothing about what the VMM has open;
//   - and only then the guest told.
//
// AN ATTACHED CHECKOUT IS FINISHED WITHOUT THE STORE: a re-asked launch of a fork whose
// recorded attachment the slot still holds only tells the guest again.
func (p *Provider) attachCheckout(ctx context.Context, name, volume string) error {
	volumes, err := p.workspaceVolumes()
	if err != nil {
		return err
	}

	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	j, res, err := p.volumeJail(name, checkoutSlot)
	if err != nil {
		return err
	}

	switch {
	case res.Workspace == nil:
		return fmt.Errorf("firecracker: %s is not a workspace's microVM", name)
	case res.Checkout != "" && res.Checkout != volume:
		return fmt.Errorf("firecracker: %s holds the checkout %s, not %s", name, bounded(res.Checkout), volume)
	}

	device := res.CheckoutDevice

	if device == "" || !p.slotHolds(j.volumePath(checkoutSlot), device) {
		if device, err = p.mapCheckout(ctx, volumes, j, &res, volume); err != nil {
			return err
		}
	}

	// THE SIZE THE GUEST WILL SEE, read from the device itself: a volume from an earlier
	// VMM keeps the size it was made at, and the store rounds a new one up.
	size, err := p.deviceBytes(device)
	if err != nil {
		return fmt.Errorf("firecracker: read the size of the checkout of %s at %s: %w", name, device, err)
	}

	return p.mergeMetadataLocked(ctx, j, checkoutBytesKey, strconv.FormatInt(size, 10), "checkout's size")
}

// mapCheckout claims, records, maps and swaps in a fork's checkout, recording the
// attachment once the VMM answered the PATCH, and answers the device. It is reached only
// when the recorded attachment and the slot do not both say attached, so it always
// swaps.
func (p *Provider) mapCheckout(ctx context.Context, volumes WorkspaceVolumes, j jail, res *resources,
	volume string,
) (string, error) {
	if err := volumes.ClaimWorkspaceVolume(ctx, volume, p.owner, int64(p.cfg.WorkspaceVolume)); err != nil {
		return "", fmt.Errorf("firecracker: claim the checkout of %s: %w", j.id, err)
	}

	if res.Checkout == "" {
		res.Checkout = volume

		if err := p.writeResources(j, *res); err != nil {
			return "", err
		}
	}

	device, err := volumes.MapWorkspaceVolume(ctx, volume, p.owner)
	if err != nil {
		return "", fmt.Errorf("firecracker: map the checkout of %s: %w", j.id, err)
	}

	// ONE VMM OF A WORKSPACE AT A TIME ON THIS HOST TOO: a mapping here is one device
	// whichever VMM opens it, so another jail naming the volume would be a second
	// writer the store's watchers cannot show.
	if err := p.checkoutHeldOnlyBy(volume, j.id); err != nil {
		return "", err
	}

	// THE DEVICE IS HELD OPEN UNTIL THE VMM HAS IT, and the kernel's table asked again
	// while it is: an unmap in between (another jail's teardown of the same volume) would
	// let the kernel give the number to another image, whose node the slot would then
	// get. A held device cannot be unmapped, so the answer stays true through the swap.
	hold, err := p.openDisk(device)
	if err != nil {
		return "", fmt.Errorf("firecracker: hold the checkout of %s open: %w", j.id, err)
	}
	defer hold.Close()

	if again, err := volumes.MapWorkspaceVolume(ctx, volume, p.owner); err != nil || again != device {
		return "", fmt.Errorf("firecracker: the checkout of %s was mapped at %s and is now at %q (%v), so which "+
			"device is its is not known", j.id, device, again, err)
	}

	if err := p.replaceVolumePath(j, *res, checkoutSlot, device); err != nil {
		return "", err
	}

	id := provider.VolumeSlotID(checkoutSlot)
	if err := p.apiAs(j.socket(), res.UID).patch(ctx, "/drives/"+id, map[string]string{
		"drive_id": id, "path_on_host": "/" + id,
	}); err != nil {
		return "", fmt.Errorf("firecracker: attach the checkout of %s: %w", j.id, err)
	}

	res.CheckoutDevice = device

	if err := p.writeResources(j, *res); err != nil {
		return "", err
	}

	return device, nil
}

// checkoutHeldOnlyBy refuses a checkout another jail on this host names, and could-not-
// tell when a jail's record cannot be read.
func (p *Provider) checkoutHeldOnlyBy(volume, self string) error {
	dirs, err := p.execDirs()
	if err != nil {
		return err
	}

	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(p.cfg.ChrootBase, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("firecracker: list the microVMs under %s: %w", filepath.Join(p.cfg.ChrootBase, dir),
				err)
		}

		for _, entry := range entries {
			if _, ours := provider.LeaseOf(entry.Name()); !ours || !entry.IsDir() || entry.Name() == self {
				continue
			}

			res, err := resourcesOf(jail{base: p.cfg.ChrootBase, execName: dir, id: entry.Name()})

			switch {
			case errors.Is(err, os.ErrNotExist):
				continue
			case err != nil:
				return fmt.Errorf("firecracker: tell whether %s holds the checkout %s: %w", entry.Name(), volume, err)
			case res.Checkout == volume:
				return fmt.Errorf("firecracker: the checkout %s is still held by %s on this host", volume,
					entry.Name())
			}
		}
	}

	return nil
}

// blockDeviceBytes reads a block device's size from sysfs, in 512-byte sectors
// whatever its logical block size.
func blockDeviceBytes(device string) (int64, error) {
	base := filepath.Base(device)
	if !strings.HasPrefix(device, "/dev/") || base == "" || strings.ContainsAny(base, "/.") {
		return 0, fmt.Errorf("%s is not a device under /dev", bounded(device))
	}

	raw, err := os.ReadFile("/sys/class/block/" + base + "/size")
	if err != nil {
		return 0, err
	}

	sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || sectors <= 0 || sectors > (1<<62)/512 {
		return 0, fmt.Errorf("the kernel names no usable size for %s", device)
	}

	return sectors * 512, nil
}

// releaseCheckout lets go of a workspace's checkout on this host once its VMM is proved
// gone, keeping the volume for DiscardWorkspace. Nothing to let go of is nil.
func (p *Provider) releaseCheckout(ctx context.Context, res resources) error {
	if res.Checkout == "" {
		return nil
	}

	volumes, err := p.workspaceVolumes()
	if err != nil {
		return fmt.Errorf("firecracker: the checkout %s cannot be unmapped: %w", res.Checkout, err)
	}

	if err := volumes.UnmapWorkspaceVolume(ctx, res.Checkout, p.owner); err != nil {
		return fmt.Errorf("firecracker: unmap the checkout %s: %w", res.Checkout, err)
	}

	return nil
}

// DiscardWorkspace removes a destroyed workspace's checkout volume. Generations are
// #514's, and a discard naming any is refused rather than half-done.
func (p *Provider) DiscardWorkspace(ctx context.Context, workspace, volume string, generations []string) error {
	if !isWorkspaceID(workspace) || volume != workspaceVolumePrefix+workspace {
		return fmt.Errorf("firecracker: workspace %s's volume is not %s", bounded(workspace), bounded(volume))
	}

	if len(generations) > 0 {
		return fmt.Errorf("firecracker: workspace %s names %d generations, and this node keeps none until "+
			"suspend lands (#514)", workspace, len(generations))
	}

	volumes, err := p.workspaceVolumes()
	if err != nil {
		return err
	}

	if err := volumes.DiscardWorkspaceVolume(ctx, volume, p.owner); err != nil {
		return fmt.Errorf("firecracker: discard workspace %s's volume: %w", workspace, err)
	}

	return nil
}

// errNotYet is a workspace operation this backend does not carry out yet.
var errNotYet = errors.New("firecracker: not yet carried out by this backend")

// SuspendWorkspace is #514's.
func (p *Provider) SuspendWorkspace(context.Context, string, string) (provider.GenerationEvidence,
	provider.Teardown, error,
) {
	return provider.GenerationEvidence{}, provider.TeardownRequested,
		fmt.Errorf("%w: suspending a workspace is #514", errNotYet)
}

// ResumeWorkspace is #514's.
func (p *Provider) ResumeWorkspace(context.Context, provider.Spec, provider.GenerationEvidence) (*Instance,
	error,
) {
	return nil, fmt.Errorf("%w: resuming a workspace is #514", errNotYet)
}

// TakeView is #515's.
func (p *Provider) TakeView(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("%w: a view of a checkout is #515", errNotYet)
}

// ReleaseView is #515's.
func (p *Provider) ReleaseView(context.Context, provider.CheckoutView) error {
	return fmt.Errorf("%w: a view of a checkout is #515", errNotYet)
}

// ForkCheckout is #515's.
func (p *Provider) ForkCheckout(context.Context, string, provider.CheckoutView, string) error {
	return fmt.Errorf("%w: forking a checkout is #515", errNotYet)
}
