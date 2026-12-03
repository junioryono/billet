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
	"syscall"
)

// A BUILDER'S CLONE THE TRASH HOLDS CARRYING ITS CAPTURE GENERATIONS (#1282). A `snap create`
// whose rbd process was killed can still be applied by its OSD after the builder's teardown last
// looked, so the clone reaches the trash carrying a generation, and `trash rm` refuses it with 39
// for ever, as it does one a child reads. The purge settles such an entry, and only one whose
// every snapshot is a capture generation of the user namespace:
//
//   - CLAIMED FIRST, by restoring it by id under a name of this client's own (trashClaimName),
//     once the trash still lists the id under the name the purge was refused for: a restore of
//     one id succeeds once, so a person's `trash restore` or another node's purge racing it
//     takes the entry instead, and this purge then does nothing (measured on the reference node,
//     Ceph 20.2.0, 2026-12-03: a second restore of the id exits 2, one onto a name the pool
//     holds exits 17 and leaves the entry in the trash);
//   - checked again on the claim, by name (`snap ls --all`), with no child of any snapshot
//     (`children --all`): `snap rm` of a snapshot a clone-v2 child reads does not refuse, it
//     moves the snapshot to the trash namespace and exits 0 (the same measurement), so a child
//     is asked about before anything is removed;
//   - each generation removed by its exact name, the claim found carrying none, then renamed
//     back to the name it had and moved back to the trash, where the purge deletes it by the id
//     the restore and the move keep.
//
// EVERY RETURN TO THE TRASH IS UNDER THE NAME THE ENTRY HAD, so the builder's teardown still
// finds it there (generationProvedAbsent), a later pass can settle it again, and a person's
// restore of it gets back that name, never one this client would take for its own. A positive
// refusal (another namespace, a name outside the grammar, a child) puts the claim back untouched
// and is reported. An answer that cannot be read leaves the claim in the pool, for this client's
// next pass to finish (finishOwnTrashClaims), as it finishes one a crash left.

// trashClaimPrefix begins every name a purge restores a trash entry under.
const trashClaimPrefix = "billet-trashclaim-"

// claimer is the identity a client claims trash entries under: its claim owner, else its map
// owner, else none, and then it claims nothing.
func (c *Client) claimer() string {
	if c.claimOwner != "" {
		return c.claimOwner
	}

	return c.owner
}

// trashClaimTag is this client's part of a claim's name: a tag of its claimer, so a client
// finishes only its own claims.
func (c *Client) trashClaimTag() string {
	sum := sha256.Sum256([]byte(c.claimer()))

	return trashClaimPrefix + hex.EncodeToString(sum[:8]) + "-"
}

// trashClaimName is the name this client restores the trash entry id, named original, under: its
// tag, the id, and the original name, which every return to the trash takes back.
func (c *Client) trashClaimName(id, original string) string {
	return c.trashClaimTag() + id + "." + original
}

// ownTrashClaim reads one of this client's claim names: the trash id it holds and the name the
// entry had.
func (c *Client) ownTrashClaim(name string) (string, string, bool) {
	rest, ok := strings.CutPrefix(name, c.trashClaimTag())
	if !ok {
		return "", "", false
	}

	id, original, ok := strings.Cut(rest, ".")

	return id, original, ok && id != "" && original != "" && checkTrashEntryID(id) == nil &&
		checkCloneName(original) == nil
}

// claimedIn reports whether images holds any purge's claim of the entry named name.
func claimedIn(images []string, name string) bool {
	return slices.ContainsFunc(images, func(image string) bool {
		return strings.HasPrefix(image, trashClaimPrefix) && strings.HasSuffix(image, "."+name)
	})
}

// checkTrashEntryID refuses an id that could be read as something other than one trash entry.
func checkTrashEntryID(id string) error {
	if id == "" || strings.ContainsAny(id, "/@.") || strings.HasPrefix(id, "-") || strings.TrimSpace(id) != id {
		return fmt.Errorf("ceph: %q is not a trash entry's id", bounded(id))
	}

	return nil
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

// errNotACapture is a snapshot a claim may not remove: another namespace, a name outside the
// capture grammar, or a child reading it. A positive refusal, which puts the claim back.
var errNotACapture = errors.New("left for a person")

// captureGenerationsOnly refuses a snapshot that is not a capture generation of the user
// namespace.
func captureGenerationsOnly(where string, snaps []claimSnapshot) error {
	for _, s := range snaps {
		if s.Namespace.Type != "user" || checkCaptureGeneration(s.Name) != nil {
			return fmt.Errorf("ceph: %s carries %s in the %q namespace, which is not a capture's generation, so "+
				"it is %w", where, bounded(s.Name), bounded(s.Namespace.Type), errNotACapture)
		}
	}

	return nil
}

// settleCarriedGenerations settles the trash entry id, named name, which `trash rm` refused with
// 39: true once its claim carries no generation and is back in the trash under name for `trash
// rm`, false with no error when it carries none (a child holds it, as before), another took it
// first, it is no longer listed under name, or this client has no claimer.
func (c *Client) settleCarriedGenerations(ctx context.Context, name, id string) (bool, error) {
	if c.claimer() == "" {
		return false, nil
	}

	if err := errors.Join(checkTrashEntryID(id), checkCloneName(name)); err != nil {
		return false, err
	}

	pool := c.cfg.CachePool

	snaps, err := c.claimSnapshots(ctx, "-p", pool, "--image-id", id)
	if err != nil || len(snaps) == 0 {
		return false, err
	}

	if err := captureGenerationsOnly(name, snaps); err != nil {
		return false, err
	}

	// STILL THE ENTRY THE PURGE WAS REFUSED FOR, by the name it is listed under now: one a person
	// restored and trashed again under another name is theirs.
	entries, err := c.trashEntries(ctx)
	if err != nil {
		return false, err
	}

	if !slices.Contains(entries, cacheTrashImage{ID: id, Name: name}) {
		return false, nil
	}

	claim := c.trashClaimName(id, name)

	// A CLAIM THAT MAY HAVE LANDED IS ONE TO FINISH, so the next pass looks for it whatever
	// this one learns.
	c.claimsUnsettled.Store(true)

	err = c.rbdCmdWithin(ctx, PurgeTimeout, "trash", "restore", "-p", pool, "--image-id", id, "--image", claim)

	switch {
	case exitedWith(err, enoent):
		// ANOTHER RESTORE TOOK IT: a person's, or another node's purge.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("ceph: claim %s (%s/%s) from the trash: %w", name, pool, id, err)
	}

	if err := c.finishTrashClaim(ctx, claim, id, name); err != nil {
		return false, err
	}

	return true, nil
}

// finishTrashClaim removes the capture generations the claim of the trash entry id, named original,
// carries, and returns it to the trash under original. A positive refusal returns it there
// untouched; an answer that cannot be read leaves it in the pool for the next pass. nil only once
// it is back in the trash carrying none.
func (c *Client) finishTrashClaim(ctx context.Context, claim, id, original string) error {
	handle := c.cfg.CachePool + "/" + claim

	// THE CLAIM IS THE ENTRY IT WAS RESTORED FROM, by the id the restore keeps.
	out, err := c.rbdCmd(ctx, true, "info", handle)
	if err != nil {
		return fmt.Errorf("ceph: read the claim %s: %w", handle, err)
	}

	var image struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(trimSpace(out), &image) != nil || image.ID != id {
		return fmt.Errorf("ceph: the claim %s is not the trash entry %s, so it is %w", handle, bounded(id),
			errNotACapture)
	}

	snaps, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if err := captureGenerationsOnly(handle, snaps); err != nil {
		return errors.Join(err, c.returnToTrash(ctx, claim, original))
	}

	// NO CHILD OF ANY: `snap rm` of a snapshot a child reads moves it to the trash namespace
	// rather than refusing, so a child is asked about before anything is removed.
	for _, s := range snaps {
		out, err := c.rbdCmd(ctx, true, "children", "--all", handle+"@"+s.Name)
		if err != nil {
			return fmt.Errorf("ceph: list the children of %s@%s: %w", handle, s.Name, err)
		}

		var children []json.RawMessage
		if json.Unmarshal(trimSpace(out), &children) != nil || children == nil {
			return fmt.Errorf("ceph: %s did not answer with a json list of the children of %s@%s", c.bin, handle,
				s.Name)
		}

		if len(children) != 0 {
			return errors.Join(fmt.Errorf("ceph: %s@%s has %d children, so it is %w", handle, s.Name,
				len(children), errNotACapture), c.returnToTrash(ctx, claim, original))
		}
	}

	// EACH BY ITS EXACT NAME; one already gone, by rbd's exit status, is proved by the listing
	// below.
	for _, s := range snaps {
		if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", handle+"@"+s.Name)...); err != nil &&
			!exitedWith(err, enoent) {
			return fmt.Errorf("ceph: remove %s@%s: %w", handle, s.Name, err)
		}
	}

	// CARRYING NONE, ON THE CLAIM'S OWN LISTING: anything else (a snapshot moved to the trash
	// namespace by a child that came since) is put back.
	left, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if len(left) != 0 {
		return errors.Join(fmt.Errorf("ceph: %s still carries %d snapshots after its generations' removal, so "+
			"it is %w", handle, len(left), errNotACapture), c.returnToTrash(ctx, claim, original))
	}

	return c.returnToTrash(ctx, claim, original)
}

// returnToTrash renames a claim back to the name its entry had and moves it to the trash. A name
// the pool holds again (a relaunch of the lease) keeps the claim's name, and says so.
func (c *Client) returnToTrash(ctx context.Context, claim, original string) error {
	pool := c.cfg.CachePool
	handle := pool + "/" + claim

	err := c.rbdCmdWithin(ctx, PurgeTimeout, "rename", handle, pool+"/"+original)

	switch {
	case err == nil:
		handle = pool + "/" + original
	case exitedWith(err, int(syscall.EEXIST)):
		err = fmt.Errorf("ceph: %s is in the pool again, so its claim %s goes back to the trash under its "+
			"claim's name, for a person", original, claim)
	default:
		return fmt.Errorf("ceph: rename the claim %s back to %s: %w", handle, original, err)
	}

	if mvErr := c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "mv", handle)...); mvErr != nil {
		return errors.Join(err, fmt.Errorf("ceph: move %s back to the trash: %w", handle, mvErr))
	}

	return err
}

// finishOwnTrashClaims finishes the claims this client's purge left in the pool, as a crash or an
// answer that could not be read leaves them. A claim name is this client's own, so no other
// client finishes it. One that is not its entry is reported once and left.
func (c *Client) finishOwnTrashClaims(ctx context.Context) []error {
	if c.claimer() == "" || !c.claimsUnsettled.Load() {
		return nil
	}

	names, err := c.cacheImages(ctx)
	if err != nil {
		return []error{err}
	}

	var (
		failures []error
		left     bool
	)

	for _, name := range names {
		id, original, ok := c.ownTrashClaim(name)
		if !ok {
			continue
		}

		if c.claimsReported[name] {
			continue
		}

		err := c.finishTrashClaim(ctx, name, id, original)
		if err == nil {
			// DUE THIS PASS: the hold a pass that could not finish it set is over.
			c.trashHeldMu.Lock()
			delete(c.trashHeld, c.cfg.CachePool+"/"+id)
			c.trashHeldMu.Unlock()

			continue
		}

		left = true

		// A CLAIM THAT IS NOT ITS ENTRY IS SAID ONCE, then left for a person.
		if errors.Is(err, errNotACapture) {
			if c.claimsReported == nil {
				c.claimsReported = map[string]bool{}
			}

			c.claimsReported[name] = true
		}

		failures = append(failures, err)
	}

	if !left {
		c.claimsUnsettled.Store(false)
	}

	return failures
}
