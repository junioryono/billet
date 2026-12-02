package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// A workspace's checkout volume (ADR-017, "a workspace's checkout is on a volume the
// golden never saw"): an image of its own in the cache pool, named for the workspace,
// created on the workspace's first VMM, mapped on the one host that runs it, and
// kept across every VMM of it until a discard removes it through the trash.

// WorkspaceVolumePrefix begins every workspace volume's name, which the control plane
// derives from the workspace's id (workspace.VolumeName).
const WorkspaceVolumePrefix = "workspace-"

// workspaceDeploymentKey is the metadata naming the deployment a workspace volume is
// for: a cache pool can be shared, and only that deployment may map, unmap or discard
// it.
const workspaceDeploymentKey = "billet.workspace.deployment"

// workspaceAttachedKey marks a workspace volume whose guest was told it, or was about to
// be, as its checkout, so what the guest may have written outlives every record on the
// host that attached it (MarkWorkspaceVolumeAttached).
const workspaceAttachedKey = "billet.workspace.attached"

// ErrWorkspaceVolumeInUse is a workspace volume another host, or another client,
// still has open: mapping it here too would put two writers on one filesystem.
var ErrWorkspaceVolumeInUse = errors.New("the workspace volume is open elsewhere")

// checkWorkspaceVolumeName refuses a name that is not workspace-<id>, the one shape
// the control plane gives a checkout volume and a sweep of the cache pool leaves alone.
func checkWorkspaceVolumeName(name string) error {
	id, ok := strings.CutPrefix(name, WorkspaceVolumePrefix)
	if !ok || !isLeaseID(id) {
		return fmt.Errorf("ceph: %s does not name a workspace volume", bounded(name))
	}

	return nil
}

// workspaceTrashName reports whether a trash entry is a workspace volume a discard
// moved there, which the trash purge then deletes.
func workspaceTrashName(name string) bool { return checkWorkspaceVolumeName(name) == nil }

func checkWorkspaceCall(name, deployment string) error {
	if err := checkWorkspaceVolumeName(name); err != nil {
		return err
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a workspace volume is always named with the deployment it is for")
	}

	return nil
}

// ClaimWorkspaceVolume makes the volume deployment's: created at sizeBytes when the
// pool does not list it, labelled for deployment, and refused when another deployment
// labelled it. It maps nothing, so a caller records the volume only once it is its
// own.
//
// A VOLUME WITH NO LABEL IS CLAIMED, not refused: the label is written right after the
// create, and a create cut short between them leaves one only this deployment's
// ledger could have named, its id being a random 128 bits it minted. THE LABEL IS READ
// BACK after it is written, so of two claims that raced, the one whose write was
// overwritten refuses. That narrows the race and does not close it: rbd offers no
// conditional write of metadata, and a client with write access to the pool can do
// anything to the image anyway, so the label guards against a mistake, not an
// adversary.
func (c *Client) ClaimWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) error {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return err
	}

	if sizeBytes <= 0 {
		return fmt.Errorf("ceph: workspace volume %s asks for %d bytes", name, sizeBytes)
	}

	handle := c.cfg.CachePool + "/" + name

	owner, err := c.workspaceOwner(ctx, handle)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		if err := c.createWorkspaceVolume(ctx, handle, sizeBytes); err != nil {
			return err
		}
	case err != nil:
		return err
	case owner == deployment:
		return nil
	}

	// ANOTHER'S IS REFUSED THERE, and an unlabelled one labelled.
	return c.labelWorkspaceVolume(ctx, handle, deployment)
}

// createWorkspaceVolume creates handle when the pool proves it absent; a create that
// raced another (exit 17) leaves the claim to judge what exists.
func (c *Client) createWorkspaceVolume(ctx context.Context, handle string, sizeBytes int64) error {
	listed, err := c.imageExists(ctx, handle)

	switch {
	case err != nil:
		return fmt.Errorf("ceph: tell whether workspace volume %s exists: %w", handle, err)
	case listed:
		return fmt.Errorf("ceph: %s is listed in the pool but cannot be opened, so it is not claimed", handle)
	}

	mebibytes := (sizeBytes + (1 << 20) - 1) / (1 << 20)

	if _, err := c.rbdCmd(ctx, false, "create", handle, "--size", strconv.FormatInt(mebibytes, 10)+"M",
		"--image-feature", cacheImageFeatures); err != nil && !exitedWith(err, 17) {
		return fmt.Errorf("ceph: create workspace volume %s: %w", handle, err)
	}

	return nil
}

// labelWorkspaceVolume labels handle for deployment unless another deployment has,
// and reads the label back.
func (c *Client) labelWorkspaceVolume(ctx context.Context, handle, deployment string) error {
	owner, err := c.workspaceOwner(ctx, handle)
	if err != nil {
		return err
	}

	if owner == "" {
		if err := c.metaSet(ctx, handle, workspaceDeploymentKey, deployment); err != nil {
			return err
		}

		if owner, err = c.workspaceOwner(ctx, handle); err != nil {
			return err
		}
	}

	if owner != deployment {
		return fmt.Errorf("ceph: %s is deployment %s's workspace volume, not %s's", handle, bounded(owner),
			bounded(deployment))
	}

	return nil
}

// workspaceOwner reads the deployment a workspace volume is labelled for: "" for none,
// ErrNoSuchGolden (wrapped) for an image that will not open, and any other error for
// an answer that could not be had.
func (c *Client) workspaceOwner(ctx context.Context, handle string) (string, error) {
	meta, err := c.rawMeta(ctx, handle)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		return "", err
	case err != nil:
		return "", fmt.Errorf("ceph: read whose workspace volume %s is: %w", handle, err)
	}

	return meta[workspaceDeploymentKey], nil
}

// requireWorkspaceOwner answers nil only for a volume labelled for deployment.
func (c *Client) requireWorkspaceOwner(ctx context.Context, handle, deployment string) error {
	owner, err := c.workspaceOwner(ctx, handle)
	if err != nil {
		return err
	}

	if owner != deployment {
		return fmt.Errorf("ceph: %s is labelled for deployment %s, not %s, so this deployment does not touch it",
			handle, bounded(owner), bounded(deployment))
	}

	return nil
}

// MapWorkspaceVolume answers the host device deployment's claimed volume is mapped at
// here, mapping it when the kernel holds no mapping of it. A mapping already here is
// answered only while the only clients watching the volume are this host's own
// kernel's, since a launch is asked again whenever its answer is lost.
//
// ONE HOST AT A TIME. A volume another client watches is refused with
// ErrWorkspaceVolumeInUse rather than mapped a second time, because two kernels
// writing one ext4 corrupt it; the control plane runs one VMM of a workspace at a
// time, and a stale mapping elsewhere is that host's to let go. Watchers that cannot
// be named, and a kernel table that cannot be read, refuse as could-not-tell.
func (c *Client) MapWorkspaceVolume(ctx context.Context, name, deployment string) (string, error) {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return "", err
	}

	handle := c.cfg.CachePool + "/" + name

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return "", err
	}

	mapped, err := c.mappingsOfThisImage(ctx, handle, name)
	if err != nil {
		return "", err
	}

	if len(mapped) > 1 {
		return "", fmt.Errorf("ceph: %s is mapped here more than once, as devices %v, so which is the "+
			"workspace's is unknown", handle, mapped)
	}

	ours := make([]int64, 0, len(mapped))
	for _, m := range mapped {
		ours = append(ours, m.client)
	}

	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, ours); err != nil {
		return "", err
	}

	if len(mapped) == 1 {
		return "/dev/rbd" + mapped[0].id, nil
	}

	return c.mapCache(ctx, handle)
}

// workspaceVolumeWatchedOnlyBy answers nil only when every watcher rbd names is one of
// clients (none, for a volume this host does not map); another is
// ErrWorkspaceVolumeInUse, naming who has it, and watchers that cannot be named are
// refused as could-not-tell.
func (c *Client) workspaceVolumeWatchedOnlyBy(ctx context.Context, handle string, clients []int64) error {
	out, err := c.rbdCmd(ctx, true, "status", handle)
	if err != nil {
		return fmt.Errorf("ceph: could not tell whether anything has %s open: %w", handle, err)
	}

	var status struct {
		Watchers *[]struct {
			Address string `json:"address"`
			Client  int64  `json:"client"`
		} `json:"watchers"`
	}
	if err := json.Unmarshal(out, &status); err != nil || status.Watchers == nil {
		return fmt.Errorf("ceph: %s did not name the watchers of %s", c.bin, handle)
	}

	var others []string

	for _, w := range *status.Watchers {
		if !slices.Contains(clients, w.Client) {
			others = append(others, fmt.Sprintf("client.%d at %s", w.Client, bounded(w.Address)))
		}
	}

	if len(others) > 0 {
		return fmt.Errorf("ceph: %w: %s is open by %s", ErrWorkspaceVolumeInUse, handle, strings.Join(others, ", "))
	}

	return nil
}

// kernelMapping is one of this host's kernel mappings of an image's head: its device
// id (/dev/rbd<id>), the id of the kernel client that holds it, and the image's own
// id as the kernel recorded it at the map.
type kernelMapping struct {
	id      string
	client  int64
	imageID string
}

// mappingsOfThisImage reads this host's mappings of name and refuses any that is not
// of the image handle names now, by the image's immutable id: the kernel keeps the
// name an image was mapped under through a rename, so a mapping of a renamed image and
// one of a new image given its name read the same but for the id.
func (c *Client) mappingsOfThisImage(ctx context.Context, handle, name string) ([]kernelMapping, error) {
	info, err := c.originInfo(ctx, handle)
	if err != nil {
		return nil, err
	}

	mapped, err := c.kernelMappings(name)
	if err != nil {
		return nil, err
	}

	for _, m := range mapped {
		if m.imageID != info.ID {
			return nil, fmt.Errorf("ceph: rbd device %s is mapped from an image named %s whose id is %s, and %s is "+
				"now %s, so it is not this volume's mapping", m.id, handle, bounded(m.imageID), handle, info.ID)
		}
	}

	return mapped, nil
}

// kernelMappings reads this host's kernel mappings of name's head in the cache pool's
// default namespace from the kernel's own table, /sys/bus/rbd/devices.
//
// THE KERNEL'S TABLE, NOT `rbd device list`, which skips a device whose attributes it
// could not read and still succeeds (MappedDevice). A device whose attributes this
// cannot read is could-not-tell, and one that went while it was read is gone: an
// attribute answering ENOENT or ENODEV (which kernfs answers for a node it is
// removing), with the device's own directory then gone.
func (c *Client) kernelMappings(name string) ([]kernelMapping, error) {
	root := c.sysfs
	if root == "" {
		root = "/sys"
	}

	dir := filepath.Join(root, "bus", "rbd", "devices")

	read := c.readSysfs
	if read == nil {
		read = os.ReadFile
	}

	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("ceph: read the kernel's rbd devices: %w", err)
	}

	var found []kernelMapping

	for _, e := range entries {
		device := filepath.Join(dir, e.Name())

		attrs := map[string]string{}
		gone := false

		for _, attr := range []string{"pool", "pool_ns", "name", "current_snap", "client_id", "image_id"} {
			raw, err := read(filepath.Join(device, attr))
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
				if _, statErr := os.Stat(device); errors.Is(statErr, os.ErrNotExist) {
					gone = true

					break
				}
			}

			if err != nil {
				return nil, fmt.Errorf("ceph: read the kernel's record of rbd device %s: %w", bounded(e.Name()), err)
			}

			attrs[attr] = string(bytes.TrimSuffix(raw, []byte("\n")))
		}

		if gone || attrs["pool"] != c.cfg.CachePool || attrs["pool_ns"] != "" || attrs["name"] != name ||
			attrs["current_snap"] != "-" {
			continue
		}

		client, err := strconv.ParseInt(strings.TrimPrefix(attrs["client_id"], "client"), 10, 64)
		if err != nil || !strings.HasPrefix(attrs["client_id"], "client") {
			return nil, fmt.Errorf("ceph: the kernel names no client for rbd device %s", bounded(e.Name()))
		}

		found = append(found, kernelMapping{id: e.Name(), client: client, imageID: attrs["image_id"]})
	}

	return found, nil
}

// UnmapWorkspaceVolume lets go of every mapping of deployment's workspace volume on
// this host, never forced, keeping the volume, and answers nil only once the kernel's
// own table proves none is left. A volume another deployment labelled is not touched.
func (c *Client) UnmapWorkspaceVolume(ctx context.Context, name, deployment string) error {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + name

	// AN IMAGE THAT WILL NOT OPEN IS NO ONE'S TO PROTECT, and its mappings are still let
	// go of; one that opens is unmapped only when it is this deployment's, or unlabelled,
	// for the claim's reason.
	owner, err := c.workspaceOwner(ctx, handle)

	var mapped []kernelMapping

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		mapped, err = c.kernelMappings(name)
	case err != nil:
		return err
	case owner != "" && owner != deployment:
		return fmt.Errorf("ceph: %s is labelled for deployment %s, not %s, so this deployment does not unmap it",
			handle, bounded(owner), bounded(deployment))
	default:
		mapped, err = c.mappingsOfThisImage(ctx, handle, name)
	}

	if err != nil {
		return err
	}

	return c.unmapByName(ctx, handle, name, len(mapped))
}

// unmapByName asks the kernel to let go of n mappings of name, never forced, and answers
// nil only once the kernel's table shows none left.
//
// BY THE IMAGE'S NAME, NEVER A DEVICE NUMBER: between the table's read and an unmap
// (retries and their pauses included) another teardown could unmap a device and the
// kernel give its number to another image, whose mapping an unmap by number would take.
// rbd resolves a name itself, measured on ubuntu-01 on 2026-11-30: it reads
// /sys/bus/rbd/devices and writes the one id it found to remove_single_major, one
// mapping a call ("mapped more than once, unmapping /dev/rbdN only"), and exits 22 when
// nothing is mapped. So the window is narrowed to rbd's own read and write, not closed;
// it is asked once a mapping read, and the table read after says what is left.
func (c *Client) unmapByName(ctx context.Context, handle, name string, n int) error {
	var unmapErrs []error

	for range n {
		if err := c.unmapDevice(ctx, handle, name); err != nil {
			unmapErrs = append(unmapErrs, err)
		}
	}

	left, err := c.kernelMappings(name)
	if err != nil {
		return err
	}

	if len(left) > 0 {
		return errors.Join(fmt.Errorf("ceph: %s is still mapped here after its unmap, as %d devices", handle,
			len(left)), errors.Join(unmapErrs...))
	}

	return nil
}

// DiscardWorkspaceVolume moves a destroyed workspace's volume to the trash, where the
// purge deletes it. Only deployment's, and only one nothing has open; one already gone
// is success, but only as the pool's listing says.
func (c *Client) DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + name

	err := c.requireWorkspaceOwner(ctx, handle, deployment)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		gone, goneErr := c.goldenGone(ctx, handle)
		if !gone {
			return goneErr
		}

		return nil
	case err != nil:
		// AN UNLABELLED VOLUME IS STILL THIS DEPLOYMENT'S TO DISCARD, for the claim's
		// reason; another's is refused.
		if owner, ownerErr := c.workspaceOwner(ctx, handle); ownerErr != nil || owner != "" {
			return err
		}
	}

	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, nil); err != nil {
		return err
	}

	// ITS VIEWS FIRST, since the trash keeps no image that still has a snapshot (#1150).
	if err := c.removeViews(ctx, handle); err != nil {
		return err
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil {
		if !isNoSuchFile(err) {
			return fmt.Errorf("ceph: move %s to the trash: %w", handle, err)
		}

		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return goneErr
		}
	}

	return nil
}

// MarkWorkspaceVolumeAttached records on deployment's volume that its guest is about to
// be told it as its checkout, and reads the mark back. It is written before the guest
// is told, so a crash after the guest was told leaves it; a volume never marked never
// held anything of a guest's.
func (c *Client) MarkWorkspaceVolumeAttached(ctx context.Context, name, deployment string) error {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + name

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return err
	}

	if err := c.metaSet(ctx, handle, workspaceAttachedKey, "1"); err != nil {
		return err
	}

	switch attached, err := c.WorkspaceVolumeAttached(ctx, name, deployment); {
	case err != nil:
		return err
	case !attached:
		return fmt.Errorf("ceph: %s does not read back as attached after it was marked", handle)
	}

	return nil
}

// WorkspaceVolumeAttached answers whether deployment's volume was ever marked attached:
// false for one marked never or proved absent from the pool, and an error for one that
// cannot be read, will not open while listed, or is another deployment's, since each
// may hold what a guest wrote.
func (c *Client) WorkspaceVolumeAttached(ctx context.Context, name, deployment string) (bool, error) {
	if err := checkWorkspaceCall(name, deployment); err != nil {
		return false, err
	}

	handle := c.cfg.CachePool + "/" + name

	meta, err := c.rawMeta(ctx, handle)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		listed, lerr := c.imageExists(ctx, handle)

		switch {
		case lerr != nil:
			return false, fmt.Errorf("ceph: tell whether workspace volume %s exists: %w", handle, lerr)
		case listed:
			return false, fmt.Errorf("ceph: %s is listed in the pool but cannot be opened", handle)
		}

		return false, nil
	case err != nil:
		return false, fmt.Errorf("ceph: read whether workspace volume %s was attached: %w", handle, err)
	}

	if owner := meta[workspaceDeploymentKey]; owner != "" && owner != deployment {
		return false, fmt.Errorf("ceph: %s is labelled for deployment %s, not %s", handle, bounded(owner),
			bounded(deployment))
	}

	return meta[workspaceAttachedKey] != "", nil
}

// releaseTrashedWorkspace lets go of this host's mappings of a workspace volume in the
// trash, never forced, and answers nil only once the kernel's table shows none left. A
// mapping of the name is judged by the image's id, which sysfs keeps as the trash
// entry's own (measured on ubuntu-01, 2026-12-01: the name stays the image's, the id is
// the entry's, and an unmap by the name lets go of the trashed image's mapping); one of
// another image is refused, never unmapped. Its workspace is destroyed and every VMM of
// it proved gone, so a mapping left is a leftover; one a process still has open fails
// the unmap, and the purge asks again.
func (c *Client) releaseTrashedWorkspace(ctx context.Context, name, imageID string) error {
	mapped, err := c.kernelMappings(name)
	if err != nil {
		return err
	}

	if len(mapped) == 0 {
		return nil
	}

	// UNDER THE CHECKOUT'S OWN LOCK, the table read again: a discard asked again lets
	// go of the same mappings under it, and two unmaps by one name at once can each
	// resolve one device number, the second taking whatever image the kernel gave it.
	if c.workspaceLock == nil {
		return fmt.Errorf("ceph: the trashed %s is still mapped here, and this client holds no lock of its "+
			"checkout, so it is left for one that does", name)
	}

	unlock, err := c.workspaceLock(ctx, name)
	if err != nil {
		return fmt.Errorf("ceph: take the lock of the trashed %s: %w", name, err)
	}
	defer unlock()

	if mapped, err = c.kernelMappings(name); err != nil {
		return err
	}

	for _, m := range mapped {
		if m.imageID != imageID {
			return fmt.Errorf("ceph: rbd device %s maps an image named %s whose id is %s, not the trashed %s, "+
				"so it is left", m.id, name, bounded(m.imageID), imageID)
		}
	}

	if len(mapped) == 0 {
		return nil
	}

	return c.unmapByName(ctx, c.cfg.CachePool+"/"+name, name, len(mapped))
}
