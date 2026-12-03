package ceph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A BUILDER'S CLONE THE TRASH HOLDS CARRYING ITS CAPTURE GENERATIONS (#1282). A `snap create`
// whose rbd process was killed can still be applied by its OSD after the builder's teardown last
// looked, so the clone reaches the trash carrying a generation, and `trash rm` refuses it with 39
// for ever, as it does one a child reads. The purge settles such an entry, and only one whose
// every snapshot is a capture generation of the user namespace:
//
//   - CLAIMED FIRST, by restoring it by id under a name of this node's own (trashClaimName): a
//     restore of one id succeeds once, so a person's `trash restore` or another node's purge
//     racing it takes the entry instead, and this purge then does nothing (measured on the
//     reference node, Ceph 20.2.0, 2026-12-03: a second restore of the id exits 2, and one onto
//     a name the pool holds exits 17 and leaves the entry in the trash);
//   - checked again on the claim, by name (`snap ls --all`), with no child of any snapshot
//     (`children --all`): `snap rm` of a snapshot a clone-v2 child reads does not refuse, it
//     moves the snapshot to the trash namespace and exits 0 (the same measurement), so a child
//     is asked about before anything is removed;
//   - each generation removed by its exact name, the claim found carrying none, and moved back
//     to the trash, where the purge deletes it by its id, which the restore and the move keep.
//
// Anything else (another namespace, a name outside the grammar, a child, a claim whose id is not
// the entry's) puts the claim back in the trash untouched and is reported; under its claim name
// a later pass holds it as one a child reads. A claim a crash left in the pool is finished by
// this node's next pass (finishOwnTrashClaims).

// trashClaimPrefix begins every name a purge restores a trash entry under.
const trashClaimPrefix = "billet-trashclaim-"

// trashClaimName is the name this node's purge restores the trash entry id under: the prefix, a
// tag of this node's map owner (so a node finishes only its own claims), and the id.
func (c *Client) trashClaimName(id string) string {
	sum := sha256.Sum256([]byte(c.owner))

	return trashClaimPrefix + hex.EncodeToString(sum[:4]) + "-" + id
}

// ownTrashClaim reports whether name is one of this node's claims, and the trash id it holds.
func (c *Client) ownTrashClaim(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, c.trashClaimName(""))

	return id, ok && id != "" && !strings.ContainsAny(id, "/@") && strings.TrimSpace(id) == id &&
		!strings.HasPrefix(id, "-")
}

// claimSnapshot is one snapshot `rbd snap ls --all` lists, with its namespace.
type claimSnapshot struct {
	Name      string `json:"name"`
	Namespace struct {
		Type string `json:"type"`
	} `json:"namespace"`
}

// claimSnapshots lists every snapshot of an image in any namespace, by the given selector
// (a handle, or `-p <pool> --image-id <id>` for a trash entry). An answer this cannot read
// whole is an error.
func (c *Client) claimSnapshots(ctx context.Context, selector ...string) ([]claimSnapshot, error) {
	out, err := c.rbdCmd(ctx, true, append([]string{"snap", "ls", "--all"}, selector...)...)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the snapshots of %s: %w", strings.Join(selector, " "), err)
	}

	var snaps []*claimSnapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil ||
		slices.ContainsFunc(snaps, func(s *claimSnapshot) bool { return s == nil || s.Name == "" }) {
		return nil, fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin,
			strings.Join(selector, " "))
	}

	listed := make([]claimSnapshot, 0, len(snaps))
	for _, s := range snaps {
		listed = append(listed, *s)
	}

	return listed, nil
}

// captureGenerationsOnly refuses a snapshot that is not a capture generation of the user
// namespace.
func captureGenerationsOnly(where string, snaps []claimSnapshot) error {
	for _, s := range snaps {
		if s.Namespace.Type != "user" || checkCaptureGeneration(s.Name) != nil {
			return fmt.Errorf("ceph: %s carries %s in the %q namespace, which is not a capture's generation, "+
				"so it is left for a person", where, bounded(s.Name), bounded(s.Namespace.Type))
		}
	}

	return nil
}

// settleCarriedGenerations settles the trash entry id, a builder's clone name, which `trash rm`
// refused with 39: true once its claim carries no generation and is back in the trash for
// `trash rm`, false with no error when it carries none (a child holds it, as before), another
// took it first, or this node names no owner to claim under.
func (c *Client) settleCarriedGenerations(ctx context.Context, name, id string) (bool, error) {
	if c.owner == "" {
		return false, nil
	}

	pool := c.cfg.CachePool

	snaps, err := c.claimSnapshots(ctx, "-p", pool, "--image-id", id)
	if err != nil || len(snaps) == 0 {
		return false, err
	}

	if err := captureGenerationsOnly(name, snaps); err != nil {
		return false, err
	}

	claim := c.trashClaimName(id)

	// A CLAIM THAT MAY HAVE LANDED IS ONE TO FINISH, so the next pass looks for it whatever
	// this one learns.
	c.claimsUnsettled.Store(true)

	_, err = c.rbdCmd(ctx, false, "trash", "restore", "-p", pool, "--image-id", id, "--image", claim)

	switch {
	case exitedWith(err, enoent):
		// ANOTHER RESTORE TOOK IT: a person's, or another node's purge.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("ceph: claim %s (%s/%s) from the trash: %w", name, pool, id, err)
	}

	if err := c.finishTrashClaim(ctx, claim, id); err != nil {
		return false, err
	}

	return true, nil
}

// finishTrashClaim removes the capture generations a claim carries and moves it back to the
// trash, once it is proved the entry id and carries only those, none with a child. Anything else
// puts it back in the trash untouched. nil only once it is back in the trash carrying none.
func (c *Client) finishTrashClaim(ctx context.Context, claim, id string) error {
	handle := c.cfg.CachePool + "/" + claim

	putBack := func(why error) error {
		if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil {
			return errors.Join(why, fmt.Errorf("ceph: put %s back in the trash: %w", handle, err))
		}

		return why
	}

	// THE CLAIM IS THE ENTRY IT WAS RESTORED FROM, by the id the restore keeps.
	out, err := c.rbdCmd(ctx, true, "info", handle)
	if err != nil {
		return fmt.Errorf("ceph: read the claim %s: %w", handle, err)
	}

	var image struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(trimSpace(out), &image) != nil || image.ID != id {
		return fmt.Errorf("ceph: the claim %s is not the trash entry %s, so it is left for a person", handle,
			bounded(id))
	}

	snaps, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return putBack(err)
	}

	if err := captureGenerationsOnly(handle, snaps); err != nil {
		return putBack(err)
	}

	// NO CHILD OF ANY: `snap rm` of a snapshot a child reads moves it to the trash namespace
	// rather than refusing, so a child is asked about before anything is removed.
	for _, s := range snaps {
		out, err := c.rbdCmd(ctx, true, "children", "--all", handle+"@"+s.Name)
		if err != nil {
			return putBack(fmt.Errorf("ceph: list the children of %s@%s: %w", handle, s.Name, err))
		}

		var children []json.RawMessage
		if json.Unmarshal(trimSpace(out), &children) != nil || children == nil {
			return putBack(fmt.Errorf("ceph: %s did not answer with a json list of the children of %s@%s",
				c.bin, handle, s.Name))
		}

		if len(children) != 0 {
			return putBack(fmt.Errorf("ceph: %s@%s has %d children, so it is left for a person", handle, s.Name,
				len(children)))
		}
	}

	for _, s := range snaps {
		if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", handle+"@"+s.Name)...); err != nil &&
			!isNoSuchFile(err) {
			return putBack(fmt.Errorf("ceph: remove %s@%s: %w", handle, s.Name, err))
		}
	}

	// CARRYING NONE, ON THE CLAIM'S OWN LISTING.
	left, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return putBack(err)
	}

	if len(left) != 0 {
		return putBack(fmt.Errorf("ceph: %s still carries %d snapshots after its generations' removal", handle,
			len(left)))
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil {
		return fmt.Errorf("ceph: move the settled claim %s back to the trash: %w", handle, err)
	}

	return nil
}

// finishOwnTrashClaims finishes the claims this node's purge left in the pool, as a crash or a
// failure between the restore and the move back leaves them. A claim name is this node's own, so
// no other node's purge finishes it.
func (c *Client) finishOwnTrashClaims(ctx context.Context) []error {
	if c.owner == "" || !c.claimsUnsettled.Load() {
		return nil
	}

	names, err := c.cacheImages(ctx)
	if err != nil {
		return []error{err}
	}

	var failures []error

	for _, name := range names {
		id, ok := c.ownTrashClaim(name)
		if !ok {
			continue
		}

		if err := c.finishTrashClaim(ctx, name, id); err != nil {
			failures = append(failures, err)
		}
	}

	if len(failures) == 0 {
		c.claimsUnsettled.Store(false)
	}

	return failures
}
