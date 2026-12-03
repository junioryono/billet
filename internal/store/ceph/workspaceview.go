package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A fork's view of its source's checkout (#1150): a snapshot of the source's workspace
// volume, view-<view id>, taken while the source's guest held every write to its
// checkout, and stamped on the volume with the source owner's GitHub id; and, on the
// fork's host, a clone of that snapshot for the fork's compute, forkview-<compute id>,
// which the fork's VMM reads its source's files from and which is removed once the copy
// is made. A view's name is made from ids alone, never from what a command carried.

// ForkViewPrefix begins the name of a fork's clone of its source's view, named for the
// fork's compute.
const ForkViewPrefix = "forkview-"

// viewSnapPrefix begins a view's snapshot's name on its source's volume.
const viewSnapPrefix = "view-"

// viewOwnerKey is the metadata stamping a view with its source owner's GitHub id.
func viewOwnerKey(view string) string { return "billet.view." + view + ".owner" }

// checkViewCall refuses a call naming a volume or a deployment checkWorkspaceCall refuses,
// or a view that is not an id.
func checkViewCall(volume, deployment, view string) error {
	if err := checkWorkspaceCall(volume, deployment); err != nil {
		return err
	}

	if !isLeaseID(view) {
		return fmt.Errorf("ceph: %s does not name a view", bounded(view))
	}

	return nil
}

// checkForkViewCall refuses a clone's name that is not forkview-<id>, or no deployment.
func checkForkViewCall(clone, deployment string) error {
	id, ok := strings.CutPrefix(clone, ForkViewPrefix)
	if !ok || !isLeaseID(id) {
		return fmt.Errorf("ceph: %s does not name a fork's view", bounded(clone))
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a fork's view is always named with the deployment it is for")
	}

	return nil
}

// SnapshotWorkspaceView takes the view's snapshot of deployment's volume, stamped with
// owner, the source owner's GitHub id, which is written and read back before the snapshot
// is taken. A snapshot of the name already there is refused: the caller removes one an
// earlier attempt left, and takes it again under its own hold.
func (c *Client) SnapshotWorkspaceView(ctx context.Context, volume, deployment, view string, owner int64) error {
	if err := checkViewCall(volume, deployment, view); err != nil {
		return err
	}

	if owner <= 0 {
		return fmt.Errorf("ceph: a view of %s names no owner", volume)
	}

	handle := c.cfg.CachePool + "/" + volume

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return err
	}

	if err := c.metaSet(ctx, handle, viewOwnerKey(view), strconv.FormatInt(owner, 10)); err != nil {
		return err
	}

	if stamped, err := c.viewOwner(ctx, handle, view); err != nil || stamped != owner {
		return errors.Join(fmt.Errorf("ceph: %s does not read back stamped with the view's owner", handle), err)
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", handle+"@"+viewSnapPrefix+view)...); err != nil {
		return fmt.Errorf("ceph: take the view %s of %s: %w", view, handle, err)
	}

	return nil
}

// viewOwner reads the owner a view of handle is stamped with: zero for none.
func (c *Client) viewOwner(ctx context.Context, handle, view string) (int64, error) {
	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return 0, err
	}

	raw, ok := meta[viewOwnerKey(view)]
	if !ok {
		return 0, nil
	}

	owner, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || owner <= 0 {
		return 0, fmt.Errorf("ceph: %s's view %s is stamped with an owner that is no GitHub id", handle, view)
	}

	return owner, nil
}

// WorkspaceView answers whether deployment's volume holds the view's snapshot, and the
// owner it is stamped with, zero for none. A volume the pool does not hold holds none; one
// another deployment labelled, or that cannot be read, is an error.
func (c *Client) WorkspaceView(ctx context.Context, volume, deployment, view string) (int64, bool, error) {
	if err := checkViewCall(volume, deployment, view); err != nil {
		return 0, false, err
	}

	handle := c.cfg.CachePool + "/" + volume

	switch err := c.requireWorkspaceOwner(ctx, handle, deployment); {
	case errors.Is(err, ErrNoSuchGolden):
		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return 0, false, goneErr
		}

		return 0, false, nil
	case err != nil:
		return 0, false, err
	}

	held, err := c.holdsSnapshot(ctx, handle, viewSnapPrefix+view)
	if err != nil || !held {
		return 0, false, err
	}

	owner, err := c.viewOwner(ctx, handle, view)
	if err != nil {
		return 0, false, err
	}

	return owner, true, nil
}

// holdsSnapshot reports whether handle lists the snapshot name.
func (c *Client) holdsSnapshot(ctx context.Context, handle, name string) (bool, error) {
	out, err := c.rbdCmd(ctx, true, "snap", "ls", handle)
	if err != nil {
		return false, fmt.Errorf("ceph: list the snapshots of %s: %w", handle, err)
	}

	var snaps []snapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil {
		return false, fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, handle)
	}

	// A LISTING PROVES AN ABSENCE ONLY WHOLE: an entry without a name may be the one asked.
	for _, s := range snaps {
		if s.Name == "" {
			return false, fmt.Errorf("ceph: %s listed a snapshot of %s with no name", c.bin, handle)
		}

		if s.Name == name {
			return true, nil
		}
	}

	return false, nil
}

// RemoveWorkspaceView removes the view's snapshot of deployment's volume, and its stamp.
// One already gone, or a volume the pool no longer holds, is success: a discarded
// volume's views go with it (DiscardWorkspaceVolume).
func (c *Client) RemoveWorkspaceView(ctx context.Context, volume, deployment, view string) error {
	if err := checkViewCall(volume, deployment, view); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + volume

	switch err := c.requireWorkspaceOwner(ctx, handle, deployment); {
	case errors.Is(err, ErrNoSuchGolden):
		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return goneErr
		}

		return nil
	case err != nil:
		return err
	}

	if err := c.removeSnapshot(ctx, handle+"@"+viewSnapPrefix+view); err != nil {
		return err
	}

	if err := c.metaRemove(ctx, handle, viewOwnerKey(view)); err != nil {
		return err
	}

	// GONE ONLY ON THE LISTING'S WORD: rbd answers a parent it could not open as it answers
	// a snapshot already removed, so neither answer alone proves the view gone.
	switch held, err := c.holdsSnapshot(ctx, handle, viewSnapPrefix+view); {
	case err != nil:
		return err
	case held:
		return fmt.Errorf("ceph: the view %s of %s is still listed after its removal", view, handle)
	}

	return nil
}

// removeViews removes every view's snapshot of handle, before its volume is discarded:
// the trash keeps no image that still has a snapshot.
func (c *Client) removeViews(ctx context.Context, handle string) error {
	out, err := c.rbdCmd(ctx, true, "snap", "ls", handle)
	if err != nil {
		if isNoSuchFile(err) {
			return nil
		}

		return fmt.Errorf("ceph: list the views of %s: %w", handle, err)
	}

	var snaps []snapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil {
		return fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, handle)
	}

	for _, s := range snaps {
		if view, ok := strings.CutPrefix(s.Name, viewSnapPrefix); ok && isLeaseID(view) {
			if err := c.removeSnapshot(ctx, handle+"@"+s.Name); err != nil {
				return err
			}
		}
	}

	return nil
}

// CloneWorkspaceView makes clone, a fork's own clone of the view's snapshot of
// deployment's volume, labelled for deployment, and answers its image's immutable id, which
// its release holds it to once its parent may have moved; one already there and labelled
// so is answered as made.
func (c *Client) CloneWorkspaceView(ctx context.Context, volume, deployment, view, clone string) (string, error) {
	if err := checkViewCall(volume, deployment, view); err != nil {
		return "", err
	}

	if err := checkForkViewCall(clone, deployment); err != nil {
		return "", err
	}

	handle := c.cfg.CachePool + "/" + clone

	owner, err := c.workspaceOwner(ctx, handle)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		source := c.cfg.CachePool + "/" + volume + "@" + viewSnapPrefix + view
		if _, err := c.rbdCmd(ctx, false, "clone", source, handle, "--image-feature",
			cacheImageFeatures); err != nil && !exitedWith(err, 17) {
			return "", fmt.Errorf("ceph: clone the view %s of %s: %w", view, volume, err)
		}
	case err != nil:
		return "", err
	case owner != "" && owner != deployment:
		return "", fmt.Errorf("ceph: %s is labelled for deployment %s, not %s", handle, bounded(owner),
			bounded(deployment))
	}

	// A CLONE OF THE NAME ALREADY THERE, OR ONE A RACE MADE, IS THIS VIEW'S ONLY BY ITS PARENT:
	// the fork's owner was checked against this view, so a clone of anything else is never
	// given it.
	id, err := c.requireForkViewParent(ctx, handle, volume, viewSnapPrefix+view)
	if err != nil {
		return "", err
	}

	if owner != deployment {
		if err := c.labelWorkspaceVolume(ctx, handle, deployment); err != nil {
			return "", err
		}
	}

	return id, nil
}

// requireForkViewClone answers nil only for the clone whose image id is imageID, or, with
// none recorded (a clone made and never answered), for a clone of volume, whatever its
// snapshot is called now: its name is the fork's own compute's, which no other clone has,
// and the view's snapshot may since have moved to the trash, renamed.
func (c *Client) requireForkViewClone(ctx context.Context, handle, imageID, volume string) error {
	if imageID == "" {
		_, err := c.requireForkViewParent(ctx, handle, volume, "")

		return err
	}

	info, err := c.originInfo(ctx, handle)
	if err != nil {
		return err
	}

	if info.ID != imageID {
		return fmt.Errorf("ceph: %s is image %s, not the fork's view %s, so it is left", handle, info.ID, imageID)
	}

	return nil
}

// requireForkViewParent answers the image id of a clone whose parent is volume's snapshot
// snap in the cache pool (any snapshot of volume when snap is empty), both read from one
// `rbd info`, and refuses any other.
func (c *Client) requireForkViewParent(ctx context.Context, handle, volume, snap string) (string, error) {
	out, err := c.rbdCmd(ctx, true, "info", handle)
	if err != nil {
		return "", fmt.Errorf("ceph: inspect %s: %w", handle, err)
	}

	var info struct {
		ID     string `json:"id"`
		Parent *struct {
			Pool      string `json:"pool"`
			Namespace string `json:"pool_namespace"`
			Image     string `json:"image"`
			Snapshot  string `json:"snapshot"`
		} `json:"parent"`
	}

	if err := json.Unmarshal(out, &info); err != nil || info.ID == "" {
		return "", fmt.Errorf("ceph: %s did not describe %s as json with an id", c.bin, handle)
	}

	if p := info.Parent; p == nil || p.Pool != c.cfg.CachePool || p.Namespace != "" || p.Image != volume ||
		(snap != "" && p.Snapshot != snap) {
		return "", fmt.Errorf("ceph: %s is no clone of %s@%s, so it is not this view's", handle, volume, snap)
	}

	return info.ID, nil
}

// MapForkView answers the host device deployment's clone is mapped at here, mapping it
// when this host holds no mapping of it.
func (c *Client) MapForkView(ctx context.Context, clone, deployment string) (string, error) {
	if err := checkForkViewCall(clone, deployment); err != nil {
		return "", err
	}

	handle := c.cfg.CachePool + "/" + clone

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return "", err
	}

	mapped, err := c.mappingsOfThisImage(ctx, handle, clone)
	if err != nil {
		return "", err
	}

	switch len(mapped) {
	case 0:
		return c.mapCache(ctx, handle)
	case 1:
		return "/dev/rbd" + mapped[0].id, nil
	}

	return "", fmt.Errorf("ceph: %s is mapped here more than once, so which is the fork's is unknown", handle)
}

// ReleaseForkView lets go of every mapping of deployment's clone on this host, never
// forced, and removes it, answering nil only once the kernel's table shows none left and
// the pool holds no clone of the name. Only the clone image is touched, by its immutable id
// when one was recorded (the view's snapshot may since have moved to the trash, renamed),
// or else by its parent, volume's view: a clone another deployment labelled, a mapping of
// another image, or an image that cannot be proved the clone is not touched.
func (c *Client) ReleaseForkView(ctx context.Context, clone, deployment, imageID, volume, view string) error {
	if err := checkForkViewCall(clone, deployment); err != nil {
		return err
	}

	if err := checkViewCall(volume, deployment, view); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + clone

	owner, err := c.workspaceOwner(ctx, handle)

	var mapped []kernelMapping

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		// ONLY ONE PROVED GONE FROM THE POOL: one listed that will not open may be anyone's,
		// and is not unmapped or removed.
		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return goneErr
		}

		mapped, err = c.kernelMappings(clone)
		if err != nil {
			return err
		}

		// A MAPPING LEFT OF THE NAME IS LET GO OF ONLY AS THE CLONE'S, by its image's id: the
		// kernel keeps the name an image was mapped under through a rename.
		for _, m := range mapped {
			if imageID == "" || m.imageID != imageID {
				return fmt.Errorf("ceph: rbd device %s maps an image named %s that cannot be proved the fork's "+
					"view, so it is left", m.id, clone)
			}
		}

		return c.unmapByName(ctx, handle, clone, len(mapped))
	case err != nil:
		return err
	case owner != "" && owner != deployment:
		return fmt.Errorf("ceph: %s is labelled for deployment %s, not %s, so this deployment does not release it",
			handle, bounded(owner), bounded(deployment))
	default:
		// ONLY THIS VIEW'S CLONE, which an attach refused to give a fork otherwise: by its id,
		// or with none recorded by its parent.
		if err := c.requireForkViewClone(ctx, handle, imageID, volume); err != nil {
			return err
		}

		mapped, err = c.mappingsOfThisImage(ctx, handle, clone)
	}

	if err != nil {
		return err
	}

	if err := c.unmapByName(ctx, handle, clone, len(mapped)); err != nil {
		return err
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("rm", handle)...); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove the fork's view %s: %w", handle, err)
	}

	if gone, err := c.goldenGone(ctx, handle); !gone {
		return err
	}

	return nil
}
