package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A workspace's checkout volume (ADR-017, "a workspace's checkout is on a volume the
// golden never saw"): an image of its own in the cache pool, named for the workspace,
// created on the workspace's first VMM, mapped on the one host that runs it, and
// kept across every VMM of it until a discard removes it through the trash.

// WorkspaceVolumePrefix begins every workspace volume's name, which the control plane
// derives from the workspace's id (workspace.VolumeName).
const WorkspaceVolumePrefix = "workspace-"

// workspaceDeploymentKey is the metadata naming the deployment a workspace volume is
// for: a cache pool can be shared, and only that deployment may map or discard it.
const workspaceDeploymentKey = "billet.workspace.deployment"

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

// EnsureWorkspaceVolume answers the host device a workspace's checkout volume is
// mapped at on this host: created at sizeBytes on its first use, labelled for
// deployment, and mapped. A volume already mapped here is answered as it is, since a
// launch is asked again whenever its answer is lost.
//
// ONE HOST AT A TIME. A volume another client still watches is refused with
// ErrWorkspaceVolumeInUse rather than mapped a second time, because two kernels
// writing one ext4 corrupt it; the control plane runs one VMM of a workspace at a
// time, and a stale mapping elsewhere is that host's to let go.
//
// A VOLUME WITH NO LABEL IS CLAIMED, not refused: the label is written right after the
// create, and a create cut short between them leaves one only this deployment's
// ledger could have named, its id being a random 128 bits it minted.
func (c *Client) EnsureWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) (string,
	error,
) {
	if err := checkWorkspaceVolumeName(name); err != nil {
		return "", err
	}

	if strings.TrimSpace(deployment) == "" {
		return "", errors.New("ceph: a workspace volume must name the deployment it is for")
	}

	if sizeBytes <= 0 {
		return "", fmt.Errorf("ceph: workspace volume %s asks for %d bytes", name, sizeBytes)
	}

	handle := c.cfg.CachePool + "/" + name

	if err := c.claimWorkspaceVolume(ctx, handle, deployment, sizeBytes); err != nil {
		return "", err
	}

	// MAPPED HERE ALREADY: the launch asked again finds the device it mapped.
	rows, incomplete, err := c.cacheMappings(ctx, name)
	if err != nil {
		return "", err
	}

	if incomplete {
		return "", fmt.Errorf("ceph: %s listed a mapped device without its pool and image, so whether %s is "+
			"mapped here is unknown", c.bin, handle)
	}

	var devices []string

	for _, row := range rows {
		if row.Snap == "-" && row.Device != "" {
			devices = append(devices, row.Device)
		}
	}

	switch len(devices) {
	case 0:
	case 1:
		return devices[0], nil
	default:
		return "", fmt.Errorf("ceph: %s is mapped here more than once, at %v, so which is the workspace's is "+
			"unknown", handle, devices)
	}

	if err := c.workspaceVolumeUnwatched(ctx, handle); err != nil {
		return "", err
	}

	return c.mapCache(ctx, handle)
}

// claimWorkspaceVolume creates the volume when the pool does not list it and labels it
// for deployment, and refuses one another deployment labelled. A volume that will not
// open, or an answer that cannot tell, is refused.
func (c *Client) claimWorkspaceVolume(ctx context.Context, handle, deployment string, sizeBytes int64) error {
	meta, err := c.rawMeta(ctx, handle)

	switch {
	case err == nil:
		owner := meta[workspaceDeploymentKey]
		if owner != "" && owner != deployment {
			return fmt.Errorf("ceph: %s is deployment %s's workspace volume, not %s's", handle, bounded(owner),
				bounded(deployment))
		}

		if owner == "" {
			return c.metaSet(ctx, handle, workspaceDeploymentKey, deployment)
		}

		return nil
	case !errors.Is(err, ErrNoSuchGolden):
		return fmt.Errorf("ceph: read whose workspace volume %s is: %w", handle, err)
	}

	listed, err := c.imageExists(ctx, handle)

	switch {
	case err != nil:
		return fmt.Errorf("ceph: tell whether workspace volume %s exists: %w", handle, err)
	case listed:
		return fmt.Errorf("ceph: %s is listed in the pool but cannot be opened, so it is not mapped", handle)
	}

	mebibytes := (sizeBytes + (1 << 20) - 1) / (1 << 20)

	if _, err := c.rbdCmd(ctx, false, "create", handle, "--size", strconv.FormatInt(mebibytes, 10)+"M",
		"--image-feature", cacheImageFeatures); err != nil && !exitedWith(err, 17) {
		return fmt.Errorf("ceph: create workspace volume %s: %w", handle, err)
	}

	// A CREATE THAT RACED ANOTHER (exit 17) IS JUDGED AS IT STANDS: read again, so a
	// volume another deployment made at the same moment is still refused.
	return c.claimExisting(ctx, handle, deployment)
}

// claimExisting labels an existing workspace volume for deployment, refusing one
// another deployment labelled.
func (c *Client) claimExisting(ctx context.Context, handle, deployment string) error {
	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return fmt.Errorf("ceph: read whose workspace volume %s is: %w", handle, err)
	}

	switch owner := meta[workspaceDeploymentKey]; {
	case owner == deployment:
		return nil
	case owner != "":
		return fmt.Errorf("ceph: %s is deployment %s's workspace volume, not %s's", handle, bounded(owner),
			bounded(deployment))
	default:
		return c.metaSet(ctx, handle, workspaceDeploymentKey, deployment)
	}
}

// workspaceVolumeUnwatched answers nil only when rbd names no watcher of handle; a
// watched one is ErrWorkspaceVolumeInUse, naming who has it, and one whose watchers
// cannot be named is refused as could-not-tell.
func (c *Client) workspaceVolumeUnwatched(ctx context.Context, handle string) error {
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

	if len(*status.Watchers) == 0 {
		return nil
	}

	holders := make([]string, 0, len(*status.Watchers))
	for _, w := range *status.Watchers {
		holders = append(holders, fmt.Sprintf("client.%d at %s", w.Client, bounded(w.Address)))
	}

	return fmt.Errorf("ceph: %w: %s is open by %s", ErrWorkspaceVolumeInUse, handle, strings.Join(holders, ", "))
}

// UnmapWorkspaceVolume lets go of every mapping of a workspace's volume on this host,
// keeping the volume. A mapping table that cannot be read is an error, never "none".
func (c *Client) UnmapWorkspaceVolume(ctx context.Context, name string) error {
	if err := checkWorkspaceVolumeName(name); err != nil {
		return err
	}

	rows, incomplete, err := c.cacheMappings(ctx, name)
	if err != nil {
		return err
	}

	if incomplete {
		return fmt.Errorf("ceph: %s listed a mapped device without its pool and image, so whether %s is still "+
			"mapped is unknown", c.bin, name)
	}

	for _, row := range rows {
		if row.Device == "" {
			continue
		}

		if err := c.unmapDevice(ctx, row.Device, name); err != nil {
			return err
		}
	}

	return nil
}

// DiscardWorkspaceVolume moves a destroyed workspace's volume to the trash, where the
// purge deletes it. Only deployment's, and only one nothing has open; one already gone
// is success, but only as the pool's listing says.
func (c *Client) DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error {
	if err := checkWorkspaceVolumeName(name); err != nil {
		return err
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a discard must name the deployment whose workspace volume it removes")
	}

	handle := c.cfg.CachePool + "/" + name

	meta, err := c.rawMeta(ctx, handle)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		gone, goneErr := c.goldenGone(ctx, handle)
		if !gone {
			return goneErr
		}

		return nil
	case err != nil:
		return fmt.Errorf("ceph: read whose workspace volume %s is: %w", handle, err)
	}

	if owner := meta[workspaceDeploymentKey]; owner != "" && owner != deployment {
		return fmt.Errorf("ceph: %s is deployment %s's workspace volume, not %s's, and is not discarded", handle,
			bounded(owner), bounded(deployment))
	}

	if err := c.workspaceVolumeUnwatched(ctx, handle); err != nil {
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
