package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UntrackedSnapshot is one of an image's snapshots that is neither a generation nor a
// completion root, and why it is kept, or empty when it is taken (#1525).
type UntrackedSnapshot struct {
	Name string
	// ID is its id within the image, which a snapshot made again under its name does
	// not keep; Size its provisioned size in bytes.
	ID   uint64
	Size uint64
	// Protected says rbd protects it, as clone v1 needed before a clone; it is
	// unprotected only once nothing reads it.
	Protected bool
	Reason    string
}

// untrackedSnapshot is a snapshot as `rbd snap ls --format json` gives it, with the
// fields an untracked reap reads.
type untrackedSnapshot struct {
	Name      string `json:"name"`
	ID        uint64 `json:"id"`
	Size      uint64 `json:"size"`
	Protected string `json:"protected"`
}

// PlanUntracked decides which of image's untracked snapshots may be removed: the same
// function answers a dry run and the reap, as PlanReap does. One is kept when it is the
// image's newest snapshot by id, when any of the image's metadata names it (a key ending
// `.<snapshot>`), when a tier pins it, or when anything clones it, the trash's clones
// included (`rbd children --all`). Any of those it cannot read refuses the whole plan:
// a snapshot it could not judge is never taken.
//
// AND ANY METADATA VALUE THAT IS ITS NAME, as `billet.last_build_generation`'s is.
//
// MEASURED ON THE REFERENCE CLUSTER ON 2026-12-05 (Ceph 20.2): billet-images/
// ubuntu-2404-x64 held twelve snapshots, eleven of them generations with their records,
// and one, g1, from before generations were named by their build time, with no metadata
// and no clone; `rbd children --all` answers `[]` for a snapshot nothing clones.
func (c *Client) PlanUntracked(ctx context.Context, image string, pinned []string) ([]UntrackedSnapshot, error) {
	name, _, _ := strings.Cut(strings.TrimSpace(image), "@")
	if name == "" {
		return nil, errors.New("ceph: no image to plan the untracked snapshots of")
	}

	out, err := c.rbdCmd(ctx, true, "-p", c.cfg.ImagePool, "snap", "ls", name)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the snapshots of %s/%s: %w", c.cfg.ImagePool, name, err)
	}

	var snaps []untrackedSnapshot
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("ceph: %s did not list the snapshots of %s/%s as json", c.bin, c.cfg.ImagePool, name)
	}

	var newest uint64
	for _, s := range snaps {
		newest = max(newest, s.ID)
	}

	out, err = c.rbdCmd(ctx, true, "-p", c.cfg.ImagePool, "image-meta", "list", name)
	if err != nil {
		return nil, fmt.Errorf("ceph: read the metadata of %s/%s: %w", c.cfg.ImagePool, name, err)
	}

	metadata := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &metadata); err != nil || metadata == nil {
			return nil, fmt.Errorf("ceph: %s did not give the metadata of %s/%s as a json object", c.bin,
				c.cfg.ImagePool, name)
		}
	}

	pins := map[string]bool{}
	for _, pin := range pinned {
		pinnedImage, snap, found := strings.Cut(strings.TrimSpace(pin), "@")
		if found && pinnedImage == name {
			pins[snap] = true
		}
	}

	var plan []UntrackedSnapshot
	for _, s := range snaps {
		if _, generation := ParseGeneration(s.Name); generation || IsCompletionRoot(s.Name) {
			continue
		}

		item := UntrackedSnapshot{Name: s.Name, ID: s.ID, Size: s.Size, Protected: s.Protected == "true"}

		switch {
		case s.ID == newest:
			item.Reason = "it is the image's newest snapshot"
		case pins[s.Name]:
			item.Reason = "a tier pins it"
		case namedIn(metadata, s.Name):
			item.Reason = "the image's metadata names it"
		default:
			children, err := c.allChildren(ctx, c.cfg.ImagePool+"/"+name+"@"+s.Name)
			if err != nil {
				return nil, err
			}

			if len(children) > 0 {
				item.Reason = fmt.Sprintf("%d clone(s) read it, %s among them", len(children), children[0])
			}
		}

		plan = append(plan, item)
	}

	return plan, nil
}

// namedIn says a metadata key ends `.<snapshot>`, as a generation's records do, or a
// value is the snapshot's name, as `billet.last_build_generation`'s is.
func namedIn(metadata map[string]string, snapshot string) bool {
	for key, value := range metadata {
		if strings.HasSuffix(key, "."+snapshot) || strings.TrimSpace(value) == snapshot {
			return true
		}
	}

	return false
}

// SnapshotSizes is the provisioned size in bytes of each of image's snapshots, by name.
func (c *Client) SnapshotSizes(ctx context.Context, image string) (map[string]uint64, error) {
	name, _, _ := strings.Cut(strings.TrimSpace(image), "@")

	out, err := c.rbdCmd(ctx, true, "-p", c.cfg.ImagePool, "snap", "ls", name)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the snapshots of %s/%s: %w", c.cfg.ImagePool, name, err)
	}

	var snaps []untrackedSnapshot
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("ceph: %s did not list the snapshots of %s/%s as json", c.bin, c.cfg.ImagePool, name)
	}

	sizes := make(map[string]uint64, len(snaps))
	for _, s := range snaps {
		sizes[s.Name] = s.Size
	}

	return sizes, nil
}

// allChildren is every clone of a snapshot, in any pool and the trash's too, as `rbd
// children --all` names them. An answer it cannot read is an error, never none.
func (c *Client) allChildren(ctx context.Context, snapshot string) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "children", "--all", snapshot)
	if err != nil {
		return nil, fmt.Errorf("ceph: read the clones of %s: %w", snapshot, err)
	}

	var children []struct {
		Pool  string `json:"pool"`
		Image string `json:"image"`
		Trash bool   `json:"trash"`
	}
	if err := json.Unmarshal(out, &children); err != nil {
		return nil, fmt.Errorf("ceph: %s did not list the clones of %s as json", c.bin, snapshot)
	}

	names := make([]string, 0, len(children))
	for _, child := range children {
		name := child.Pool + "/" + child.Image
		if child.Trash {
			name += " (in the trash)"
		}
		names = append(names, name)
	}

	return names, nil
}

// ReapUntracked removes the untracked snapshots plan takes, under the publish lock and
// replanned under it: only one taken in both, under the same id, so nothing goes that
// the operator was not shown, and nothing that became named, pinned or cloned since.
// A protected one is unprotected first, after its clones were read again.
func (c *Client) ReapUntracked( //nolint:nonamedreturns // the deferred release reports through the return value
	ctx context.Context, image string, plan []UntrackedSnapshot, pinned []string,
) (removed []string, err error) {
	name, _, _ := strings.Cut(strings.TrimSpace(image), "@")

	lock, err := c.TakePublishLock(ctx, time.Now())
	if err != nil {
		return nil, fmt.Errorf("ceph: could not reap the untracked snapshots of %s because the publish lock is "+
			"held: %w", name, err)
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
		defer cancel()

		if releaseErr := lock.Release(releaseCtx); releaseErr != nil && err == nil {
			err = releaseErr
		}
	}()

	fresh, err := c.PlanUntracked(ctx, name, pinned)
	if err != nil {
		return nil, err
	}

	shown := map[string]uint64{}
	for _, item := range plan {
		if item.Reason == "" {
			shown[item.Name] = item.ID
		}
	}

	for _, item := range fresh {
		id, ok := shown[item.Name]
		if item.Reason != "" || !ok || id != item.ID {
			continue
		}

		handle := c.cfg.ImagePool + "/" + name + "@" + item.Name
		if item.Protected {
			if _, err := c.rbdCmd(ctx, false, "snap", "unprotect", handle); err != nil {
				return removed, fmt.Errorf("ceph: unprotect %s: %w", handle, err)
			}
		}

		if _, err := c.rbdCmd(ctx, false, "snap", "rm", handle); err != nil {
			if isNoSuchFile(err) {
				continue
			}

			return removed, fmt.Errorf("ceph: remove %s: %w", handle, err)
		}

		removed = append(removed, item.Name)
	}

	return removed, nil
}
