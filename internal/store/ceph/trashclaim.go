package ceph

import (
	"context"
	"crypto/rand"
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
//   - CLAIMED FIRST, by restoring it by id under a name of this client's own (trashClaimName),
//     once the trash still lists the id under the name the purge was refused for: a restore of
//     one id succeeds once, so a person's `trash restore` or another node's purge racing it
//     takes the entry instead, and this purge then does nothing (measured on the reference node,
//     Ceph 20.2.0, 2026-12-03: a second restore of the id exits 2, one onto a name the pool
//     holds exits 17 and leaves the entry in the trash);
//   - MARKED ACTIVE at once (claimActiveKey), the mark recovery adopts a claim by and the only
//     one: it is taken off before the claim goes back to the trash, so a person's restore of a
//     returned claim, whose name is still a claim's, is never adopted;
//   - checked again on the claim, by name (`snap ls --all`), with no child of any snapshot
//     (`children --all`): `snap rm` of a snapshot a clone-v2 child reads does not refuse, it
//     moves the snapshot to the trash namespace and exits 0 (the same measurement), so a child
//     is asked about before anything is removed;
//   - each generation removed by its exact name, the claim found carrying none, unmarked and
//     moved back to the trash, where the purge deletes it by the id the restore and the move
//     keep.
//
// NO RENAME: a claim goes back to the trash under its claim's name, which encodes the name the
// entry had, so the purge can settle it again (settleableName) and the builder's teardown still
// finds it there (trashMayHold, claimCarries). A positive refusal (another namespace, a name outside the grammar,
// a child) returns it untouched and is reported; an answer that cannot be read leaves it in the
// pool, marked, for this client's next pass to finish (finishOwnTrashClaims), as it finishes one
// a crash left; a claim of this client's in the pool with no mark (a person's restore, or a
// return cut short between the unmark and the move) is said once and left for a person.

// trashClaimPrefix begins every name a purge restores a trash entry under.
const trashClaimPrefix = "billet-trashclaim-"

// claimActiveKey is the image metadata a claim carries while its client works on it, its value
// claimActivePrefix and the token of the one write that set it.
const claimActiveKey = "billet.trash-claim"

// claimActivePrefix begins every value of a claim's mark.
const claimActivePrefix = "active"

// isClaimMark reports whether value marks a claim active, whichever write set it.
func isClaimMark(value string) bool {
	return value == claimActivePrefix || strings.HasPrefix(value, claimActivePrefix+":")
}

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
// tag, the id, and the original name.
func (c *Client) trashClaimName(id, original string) string {
	return c.trashClaimTag() + id + "." + original
}

// parseTrashClaim reads any client's claim name: its tag, the trash id it holds and the name the
// entry had, which must be a builder's clone, as only such an entry is ever claimed.
func parseTrashClaim(name string) (string, string, string, bool) {
	rest, ok := strings.CutPrefix(name, trashClaimPrefix)
	if !ok {
		return "", "", "", false
	}

	tag, rest, ok := strings.Cut(rest, "-")
	if !ok || len(tag) != 16 || strings.ToLower(tag) != tag {
		return "", "", "", false
	}

	if _, err := hex.DecodeString(tag); err != nil {
		return "", "", "", false
	}

	id, original, ok := strings.Cut(rest, ".")

	return tag, id, original, ok && checkTrashEntryID(id) == nil && checkBuilderClone(original) == nil
}

// ownTrashClaim reads one of this client's claim names.
func (c *Client) ownTrashClaim(name string) (string, string, bool) {
	tag, id, original, ok := parseTrashClaim(name)

	return id, original, ok && trashClaimPrefix+tag+"-" == c.trashClaimTag()
}

// settleableName is the builder's clone a trash entry named name is, or was before a claim of it
// went back to the trash: what the purge settles.
func settleableName(name string) (string, bool) {
	if checkBuilderClone(name) == nil {
		return name, true
	}

	_, _, original, ok := parseTrashClaim(name)

	return original, ok
}

// claimCarries reports whether any purge's claim of the clone name in the pool listing images
// carries generation, by each claim's own listing: a claim that no longer carries it (one a
// return cut short left, unmarked) holds nothing of it. A listing that cannot be read is
// could-not-tell.
func (c *Client) claimCarries(ctx context.Context, images []string, name, generation string) (bool, error) {
	for _, image := range images {
		if _, _, of, ok := parseTrashClaim(image); !ok || of != name {
			continue
		}

		snaps, err := c.claimSnapshots(ctx, c.cfg.CachePool+"/"+image)
		if err != nil {
			return false, err
		}

		// ANY SNAPSHOT OF ANOTHER NAMESPACE MAY BE IT: one a child reads is moved to the trash
		// namespace under a name of Ceph's own, keeping the generation's only as its original.
		if slices.ContainsFunc(snaps, func(s claimSnapshot) bool {
			return s.Name == generation || s.Namespace.Type != "user"
		}) {
			return true, nil
		}
	}

	return false, nil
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
// capture grammar, or a child reading it. A positive refusal, which returns the claim untouched.
var errNotACapture = errors.New("left for a person")

// errClaimForAPerson is a claim of this client's that it may not finish: one that is not the
// entry it names, or one in the pool with no active mark. Said once, then left.
var errClaimForAPerson = errors.New("left for a person to settle")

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

// settleCarriedGenerations settles the trash entry id, listed as name (a builder's clone, or a
// claim of one a pass returned), which `trash rm` refused with 39: true once its claim carries
// no generation and is back in the trash for `trash rm`; false with no error when it carries none
// (a child holds it, as before), another took it first, it is no longer listed as name, or this
// client has no claimer.
func (c *Client) settleCarriedGenerations(ctx context.Context, name, id string) (bool, error) {
	if c.claimer() == "" {
		return false, nil
	}

	original, ok := settleableName(name)
	if !ok {
		return false, fmt.Errorf("ceph: %s is not a builder's clone or a claim of one", bounded(name))
	}

	if err := checkTrashEntryID(id); err != nil {
		return false, err
	}

	// A RETURNED CLAIM'S NAME ENCODES THE ENTRY IT WAS: listed for another id, it is another
	// image under that name, a person's.
	if checkBuilderClone(name) != nil {
		if _, claimed, _, _ := parseTrashClaim(name); claimed != id {
			return false, fmt.Errorf("ceph: %s is listed for the trash entry %s, not the one its name says, so it "+
				"is %w", bounded(name), bounded(id), errNotACapture)
		}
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

	claim := c.trashClaimName(id, original)
	handle := pool + "/" + claim

	// A CLAIM THAT MAY HAVE LANDED IS ONE TO FINISH, so the next pass looks for it whatever
	// this one learns.
	c.claimsUnsettled.Store(true)

	// NO CLAIM STARTED ONCE THE PASS HAS ENDED.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// THE RESTORE AND ITS MARK AS ONE PAIR, on contexts of their own: a pass that ends between
	// them would leave a claim with no mark, which recovery leaves for a person.
	pair := context.WithoutCancel(ctx)

	// UNWRITTEN FROM BEFORE THE RESTORE, so one that answered an error and landed is marked by a
	// later pass rather than left for a person.
	c.setUnwritten(handle, true)

	err = c.rbdCmdWithin(pair, PurgeTimeout, "trash", "restore", "-p", pool, "--image-id", id, "--image", claim)

	switch {
	case exitedWith(err, enoent):
		// ANOTHER RESTORE TOOK IT: a person's, or another node's purge.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("ceph: claim %s (%s/%s) from the trash: %w", name, pool, id, err)
	}

	// MARKED BEFORE ANYTHING ELSE, AT MOST ONE WRITE, with a bound of its own after the restore's.
	// A write that answered an error is never sent again: it may land late, after a later unmark,
	// and a marked claim a person restores from the trash would be taken for this client's. It is
	// read back instead, which cannot land late, and proves only its own token. A mark the image
	// already carries is not written over, so nothing of this attempt is left to land. Otherwise
	// the claim stays in the pool, where recovery finishes it if it is marked and says it if it
	// is not.
	if err := c.markClaim(pair, handle); err != nil {
		return false, fmt.Errorf("ceph: mark the claim %s, which stays in the pool: %w", handle, err)
	}

	if err := c.finishTrashClaim(ctx, claim, id); err != nil {
		return false, err
	}

	return true, nil
}

// finishTrashClaim removes the capture generations the marked claim of the trash entry id carries,
// and returns it to the trash. A positive refusal returns it untouched; an answer that cannot be
// read leaves it in the pool, marked, for the next pass. nil only once it is back in the trash
// carrying none.
func (c *Client) finishTrashClaim(ctx context.Context, claim, id string) error {
	handle := c.cfg.CachePool + "/" + claim

	// THE CLAIM IS THE ENTRY IT WAS RESTORED FROM, by the id the restore keeps; an answer that
	// cannot be read is could-not-tell, and only a different id is another image.
	out, err := c.rbdCmd(ctx, true, "info", handle)
	if err != nil {
		return fmt.Errorf("ceph: read the claim %s: %w", handle, err)
	}

	var image struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(trimSpace(out), &image) != nil || image.ID == "" {
		return fmt.Errorf("ceph: %s did not say which image the claim %s is", c.bin, handle)
	}

	if image.ID != id {
		return fmt.Errorf("ceph: the claim %s is not the trash entry %s, so it is %w", handle, bounded(id),
			errClaimForAPerson)
	}

	snaps, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if err := captureGenerationsOnly(handle, snaps); err != nil {
		return errors.Join(err, c.returnToTrash(ctx, handle))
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
				len(children), errNotACapture), c.returnToTrash(ctx, handle))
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
	// namespace by a child that came since) returns it untouched.
	left, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if len(left) != 0 {
		return errors.Join(fmt.Errorf("ceph: %s still carries %d snapshots after its generations' removal, so "+
			"it is %w", handle, len(left), errNotACapture), c.returnToTrash(ctx, handle))
	}

	return c.returnToTrash(ctx, handle)
}

// markClaim proves a claim marked active: a mark it already carries, which a claim of it carried
// into the trash and which has landed, or one write of a token of this attempt's own, read back if
// it answered an error and proved only by that token. (An rbd killed at its bound answers no exit
// status either, so a write that never started cannot be told from one that may still land, and
// neither is sent again.)
//
// NOTHING IS WRITTEN UNTIL THE MARK IS READ: a claim carrying one a read could not show would be
// finished by recovery under it while this attempt's write is still on its way, and that write
// could land after its unmark. The read is asked up to claimMarkReads times, since a read cannot
// land late; a claim it never reads stays unwritten, and a later pass marks it.
func (c *Client) markClaim(ctx context.Context, handle string) error {
	var (
		mark string
		err  error
	)

	for range claimMarkReads {
		if mark, err = c.claimMark(ctx, handle); err == nil {
			break
		}
	}

	if err != nil {
		return err
	}

	if isClaimMark(mark) {
		c.setUnwritten(handle, false)

		return nil
	}

	token := claimActivePrefix + ":" + rand.Text()

	// SENT: from here a write of this process's may be on its way to the claim.
	c.setUnwritten(handle, false)

	_, err = c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", handle, claimActiveKey, token)...)
	if err == nil {
		return nil
	}

	mark, readErr := c.claimMark(ctx, handle)
	if readErr == nil && mark == token {
		return nil
	}

	return errors.Join(err, readErr)
}

// claimMarkReads is how many times a claim's mark is read before it is marked.
const claimMarkReads = 3

// setUnwritten records whether handle is a claim this process restored and sent no mark write for.
func (c *Client) setUnwritten(handle string, unwritten bool) {
	c.claimsUnwrittenMu.Lock()
	defer c.claimsUnwrittenMu.Unlock()

	if !unwritten {
		delete(c.claimsUnwritten, handle)

		return
	}

	if c.claimsUnwritten == nil {
		c.claimsUnwritten = map[string]bool{}
	}

	c.claimsUnwritten[handle] = true
}

// unwritten reports whether handle is a claim this process restored and sent no mark write for.
func (c *Client) unwritten(handle string) bool {
	c.claimsUnwrittenMu.Lock()
	defer c.claimsUnwrittenMu.Unlock()

	return c.claimsUnwritten[handle]
}

// returnToTrash takes a claim's active mark off and moves it to the trash under its claim's name.
// THE MARK FIRST, so nothing a person restores from the trash carries it.
//
// AS ONE PAIR, on a context of its own. A move that fails is said, and the claim is not marked
// again: the move may have landed, and a person's restore of it would then carry the mark.
func (c *Client) returnToTrash(ctx context.Context, handle string) error {
	pair := context.WithoutCancel(ctx)

	if _, err := c.rbdCmd(pair, false, noBlocklist("image-meta", "remove", handle, claimActiveKey)...); err != nil {
		return fmt.Errorf("ceph: unmark the claim %s: %w", handle, err)
	}

	if err := c.rbdCmdWithin(pair, PurgeTimeout, noBlocklist("trash", "mv", handle)...); err != nil {
		return fmt.Errorf("ceph: move the claim %s back to the trash, which is left for a person if it is still "+
			"in the pool: %w", handle, err)
	}

	return nil
}

// claimMarked reads whether a claim carries its active mark, from its metadata's whole listing.
func (c *Client) claimMarked(ctx context.Context, handle string) (bool, error) {
	mark, err := c.claimMark(ctx, handle)

	return err == nil && isClaimMark(mark), err
}

// claimMark reads the value of a claim's mark: empty when it carries none.
func (c *Client) claimMark(ctx context.Context, handle string) (string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", handle)
	if err != nil {
		return "", fmt.Errorf("ceph: read the metadata of the claim %s: %w", handle, err)
	}

	// AN ANSWER OF NOTHING, as an image with no metadata may give, is no mark.
	if len(trimSpace(out)) == 0 {
		return "", nil
	}

	var meta map[string]string
	if err := json.Unmarshal(trimSpace(out), &meta); err != nil || meta == nil {
		return "", fmt.Errorf("ceph: %s did not answer with the json metadata of the claim %s", c.bin, handle)
	}

	return meta[claimActiveKey], nil
}

// finishOwnTrashClaims finishes the marked claims this client's purge left in the pool, as a crash
// or an answer that could not be read leaves them. A claim name is this client's own, so no other
// client finishes it; one with no mark, or that is not its entry, is said once and left.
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
		reported = map[string]bool{}
	)

	// SAID ALREADY, AND STILL IN THE POOL, it stays said, whatever this pass reads of it.
	for _, name := range names {
		if c.claimsReported[name] {
			reported[name] = true
		}
	}

	// A NAME SAID BEFORE AND NO LONGER IN THE POOL IS FORGOTTEN, so a later claim under it is
	// said again if it must be.
	defer func() { c.claimsReported = reported }()

	for _, name := range names {
		id, _, ok := c.ownTrashClaim(name)
		if !ok {
			continue
		}

		handle := c.cfg.CachePool + "/" + name

		err := c.finishMarkedClaim(ctx, handle, name, id)
		if err == nil {
			// DUE THIS PASS: the hold a pass that could not finish it set is over.
			c.trashHeldMu.Lock()
			delete(c.trashHeld, c.cfg.CachePool+"/"+id)
			c.trashHeldMu.Unlock()

			continue
		}

		left = true

		// SAID ONCE: a claim left for a person is asked about every pass, and reported only
		// the first time.
		if errors.Is(err, errClaimForAPerson) {
			reported[name] = true

			if c.claimsReported[name] {
				continue
			}
		}

		failures = append(failures, err)
	}

	if !left {
		c.claimsUnsettled.Store(false)
	}

	return failures
}

// finishMarkedClaim finishes one of this client's claims in the pool, only while it is marked.
func (c *Client) finishMarkedClaim(ctx context.Context, handle, name, id string) error {
	marked, err := c.claimMarked(ctx, handle)
	if err != nil {
		return err
	}

	// ONE THIS PROCESS RESTORED AND SENT NO WRITE FOR is marked now, as its restore would have:
	// nothing of this process's is on its way to it.
	if !marked && c.unwritten(handle) {
		if err := c.markClaim(context.WithoutCancel(ctx), handle); err != nil {
			return fmt.Errorf("ceph: mark the claim %s, which stays in the pool: %w", handle, err)
		}

		marked = true
	}

	if !marked {
		return fmt.Errorf("ceph: %s is in the pool with no active mark (a person's restore, or a return cut "+
			"short), so it is %w", handle, errClaimForAPerson)
	}

	return c.finishTrashClaim(ctx, name, id)
}
