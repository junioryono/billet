package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// A fork's view of its source's checkout, and its copy (#1150, ADR-017). The view is a
// snapshot of the source's checkout volume taken while the source's guest held every
// write to its checkout (guestcheckout's hold), stamped with the source owner's GitHub id
// from the source's own jail record; the fork's host gives its own VMM a clone of that
// snapshot in its second cache slot, only for a fork of the same owner, and the fork's
// guest copies it into its own checkout before anything of its owner's runs, which the
// clone's status service says the outcome of. Nothing of the view is read by this host's
// kernel but the block device it maps.
var _ provider.WorkspaceForker = (*Provider)(nil)

// WorkspaceViews is a root disk whose store keeps views of workspaces' checkouts: what a
// Firecracker host takes views and forks with. Its absence refuses both, as
// could-not-tell.
type WorkspaceViews interface {
	// SnapshotWorkspaceView takes the view's snapshot of deployment's volume, stamped
	// with owner, refusing one already there.
	SnapshotWorkspaceView(ctx context.Context, volume, deployment, view string, owner int64) error
	// WorkspaceView answers the owner the view's snapshot is stamped with (zero for none)
	// and whether the snapshot is there: false for one, or a volume, proved absent.
	WorkspaceView(ctx context.Context, volume, deployment, view string) (int64, bool, error)
	// RemoveWorkspaceView removes the view's snapshot and stamp; one gone is success.
	RemoveWorkspaceView(ctx context.Context, volume, deployment, view string) error
	// CloneWorkspaceView makes clone, a fork's clone of the view, labelled for deployment,
	// and answers its image's immutable id.
	CloneWorkspaceView(ctx context.Context, volume, deployment, view, clone string) (string, error)
	// MapForkView answers the device the clone is mapped at here, mapping it once.
	MapForkView(ctx context.Context, clone, deployment string) (string, error)
	// ReleaseForkView unmaps the clone here and removes it, only while it is the image
	// imageID (or, with none recorded, a clone of volume's view); one gone is success.
	ReleaseForkView(ctx context.Context, clone, deployment, imageID, volume, view string) error
}

// viewSlot is the cache slot a fork's view is given in: /dev/vdc in the guest, which its
// agent mounts read-only.
const viewSlot = 1

// checkoutForkKey is the metadata key that tells a fork's guest to copy its view, written
// after the view is in its slot and before the guest is told its checkout.
const checkoutForkKey = "checkout-fork"

// forkViewPrefix begins a fork's clone of its view: the store's ceph.ForkViewPrefix,
// spelled here because a provider imports no store; a test pins the spelling.
const forkViewPrefix = "forkview-"

// viewSnapPrefix begins a view's snapshot's name, as the store names it.
const viewSnapPrefix = "@view-"

// ForkWait bounds how long one ask of a fork's copy waits on its guest before it answers
// the copy not yet made, and the control plane asks again: short, since a node answers its
// workspace commands one at a time, so a large copy is followed across asks rather than
// holding every other command of the node behind it.
const ForkWait = 20 * time.Second

// forkPoll is how often a fork's guest is asked what became of its copy.
const forkPoll = 2 * time.Second

func (p *Provider) workspaceViews() (WorkspaceViews, error) {
	views, ok := p.disk.(WorkspaceViews)
	if !ok {
		return nil, fmt.Errorf("%w: this node's root disk keeps no views of workspaces' checkouts",
			provider.ErrWorkspaceNotReady)
	}

	return views, nil
}

// forksCheckout reports whether the fork's proof says its guest holds its checkout for a
// view and copies one when asked.
func (u *uniqueRecord) forksCheckout() bool {
	return u != nil && guesthold.ForksCheckout(u.Barrier)
}

// refused is a view or a fork refused for good, for reason.
func refused(reason string) error { return &provider.ForkRefused{Reason: reason} }

// TakeView takes view of instance's checkout, every write to it held by its guest while
// the snapshot is taken, and answers the snapshot, its volume's and the view's names.
//
// UNDER THE LEASE'S LOCK, FROM THE RECORD'S READ TO THE HOLD'S END: a teardown of the
// source waits for the view, and the view is taken of the VMM the record describes.
//
// THE HOLD IS PROVED BY TIME, as a removal's freeze is (DestroySaved): the guest held every
// write when it answered, lets go no sooner than guestcheckout.FreezeBound after it held
// them but for its asker's end, and the snapshot is confirmed taken before
// guestcheckout.StopWithin has passed since the hold was asked, with the connection seen
// still held after (StillHeld, a second line). Between the answer and the snapshot, the
// host's mapping of the checkout is written back (#871), so the snapshot holds every write
// the guest's frozen filesystem completed. A snapshot not proved taken while held is
// removed, and the view asked again.
//
// A SNAPSHOT OF THE NAME ALREADY THERE is an earlier ask's, whose answer was lost: nothing
// was given it, so it is removed and taken again under this hold, never answered.
//
// A SOURCE WHOSE GUEST HOLDS NOTHING FOR A VIEW (a golden before guesthold.ForkRevision),
// or that was started with no owner's id recorded, is refused for good (source_predates).
func (p *Provider) TakeView(ctx context.Context, instance, workspace, view string) (string, error) {
	if !isWorkspaceID(view) {
		return "", fmt.Errorf("firecracker: %s does not name a view", bounded(view))
	}

	views, err := p.workspaceViews()
	if err != nil {
		return "", err
	}

	unlock, err := p.lockLease(ctx, instance)
	if err != nil {
		return "", err
	}
	defer unlock()

	j, err := p.jailOf(instance)
	if err != nil {
		return "", err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return "", fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err)
	}

	switch {
	case res.Workspace == nil || res.Browser != "":
		return "", fmt.Errorf("firecracker: %w: %s", provider.ErrNotWorkspace, instance)
	case res.Workspace.WorkspaceID != workspace || res.Checkout != workspaceVolumePrefix+workspace:
		// THE VMM THE COMMAND NAMES IS THE WORKSPACE'S, by the host's record, and its checkout
		// is the workspace's own: a view is never taken of another's.
		return "", fmt.Errorf("firecracker: %s is not recorded as workspace %s's with its checkout: %w", instance,
			bounded(workspace), errNotThisWorkspace)
	case !res.Unique.proved() || !res.Released || res.Checkout == "" || res.CheckoutDevice == "" ||
		!res.CheckoutMarked:
		return "", fmt.Errorf("firecracker: %w: %s is not yet a running workspace with its checkout",
			provider.ErrWorkspaceNotRunning, instance)
	case !res.Unique.forksCheckout() || res.Workspace.OwnerID <= 0:
		return "", fmt.Errorf("firecracker: %s holds nothing for a view: %w", instance,
			refused(string(forkSourcePredates)))
	}

	volume := res.Checkout

	if err := views.RemoveWorkspaceView(ctx, volume, p.owner, view); err != nil {
		return "", fmt.Errorf("firecracker: remove an earlier view %s of %s: %w", view, instance, err)
	}

	stream, sent, err := p.askHeld(ctx, j, res)
	if err != nil {
		return "", err
	}

	// LET GO ON EVERY PATH, with the snapshot taken or removed.
	defer func() {
		if err := stream.Close(); err != nil {
			p.log.Debug("could not close a checkout's hold", "instance", instance, "error", err)
		}
	}()

	within := p.checkoutStopWithin
	if within <= 0 {
		within = guestcheckout.StopWithin
	}

	// A CHECKOUT THAT LOST WRITES IS NEVER VIEWED: a later write-back that succeeds says
	// nothing of pages already lost and clean, so the loss is kept for the device's disk
	// and refuses every view of it for good.
	if p.lostWrites(res.CheckoutDevice) {
		return "", fmt.Errorf("firecracker: %s's checkout lost writes: %w", instance, refused(forkSourceUnwritten))
	}

	if err := p.writeBackCheckout(ctx, res.CheckoutDevice, sent.Add(within)); err != nil {
		if errors.Is(err, provider.ErrWritesLost) {
			p.keepLostWrites(res.CheckoutDevice)

			return "", fmt.Errorf("firecracker: %s's checkout lost writes: %w: %w", instance,
				refused(forkSourceUnwritten), err)
		}

		return "", fmt.Errorf("firecracker: write back %s's checkout before its view: %w", instance, err)
	}

	// THE SNAPSHOT'S OWN WORK BOUNDED BY THE HOLD'S WINDOW TOO, so none of it is begun after
	// the guest may have let go.
	snapCtx, cancelSnap := context.WithDeadline(ctx, sent.Add(within))
	defer cancelSnap()

	if err := views.SnapshotWorkspaceView(snapCtx, volume, p.owner, view, res.Workspace.OwnerID); err != nil {
		return "", errors.Join(fmt.Errorf("firecracker: take the view %s of %s: %w", view, instance, err),
			views.RemoveWorkspaceView(context.WithoutCancel(ctx), volume, p.owner, view))
	}

	// PROVED HELD BY THE GUEST'S OWN ANSWER, asked once the snapshot is taken and read within
	// the window: it answers only while it has not begun to let go.
	if !time.Now().Before(sent.Add(within)) || !guestcheckout.ConfirmHeld(stream, sent.Add(within)) {
		return "", errors.Join(fmt.Errorf("firecracker: the view %s of %s could not be proved taken while its "+
			"guest held its checkout, so it is taken again", view, instance),
			views.RemoveWorkspaceView(context.WithoutCancel(ctx), volume, p.owner, view))
	}

	return volume + viewSnapPrefix + view, nil
}

// keepLostWrites keeps, for the life of device's disk, that it lost writes; lostWrites
// answers it. A disk whose sequence number cannot be read is kept by its name alone, which
// refuses views of whatever has the name since, the safe side.
func (p *Provider) keepLostWrites(device string) {
	seq, _ := p.diskSeqOf(device)

	p.flushMu.Lock()
	defer p.flushMu.Unlock()

	if p.viewLosses == nil {
		p.viewLosses = map[string]string{}
	}

	p.viewLosses[device] = seq
}

func (p *Provider) lostWrites(device string) bool {
	seq, known := p.diskSeqOf(device)

	p.flushMu.Lock()
	defer p.flushMu.Unlock()

	kept, ok := p.viewLosses[device]

	return ok && (kept == "" || !known || kept == seq)
}

// writeBackCheckout writes back what the host holds of a checkout's device before a view
// of it is taken, strictly (flushStrict: one write-back a device, its loss kept until a
// caller is told, and a failed open an error, since no PATCH follows to write it back as a
// detach's does). It waits no later than by, the end of the hold's window: a store that
// has stopped answering holds no lease's lock past it, and the write-back it left running
// is the next view's to wait for, and its loss the next view's to be told.
func (p *Provider) writeBackCheckout(ctx context.Context, device string, by time.Time) error {
	wait, cancel := context.WithDeadline(ctx, by)
	defer cancel()

	if err := p.flushStrict(wait, device); err != nil {
		return fmt.Errorf("its write-back did not end inside the hold's window, or failed: %w", err)
	}

	return nil
}

// forkSourcePredates and the host's other reasons, spelled as the wire's closed set
// (nodeapi.ForkRefusal), which a provider does not import; a test pins the spelling.
const (
	forkGoldenPredates  = "golden_predates"
	forkSourcePredates  = "source_predates"
	forkNotSameOwner    = "not_same_owner"
	forkViewGone        = "view_gone"
	forkSourceUnwritten = "source_unwritten"
)

// askHeld asks j's guest to hold its checkout and answers the connection that holds it,
// with when it was asked. A guest that does not know the request is refused for good; any
// other answer is could-not-tell, its connection closed.
func (p *Provider) askHeld(ctx context.Context, j jail, res resources) (io.ReadWriteCloser, time.Time, error) {
	dial, cancel := context.WithTimeout(ctx, guestcheckout.AnswerBound)
	defer cancel()

	stream, err := p.dialCheckout(dial, j, res)
	if err != nil {
		return nil, time.Time{}, err
	}

	sent := time.Now()

	if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
		if err := d.SetDeadline(sent.Add(guestcheckout.AnswerBound)); err != nil {
			return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: bound its hold's answer: %w", j.id, err),
				stream.Close())
		}
	}

	rep, err := guestcheckout.Ask(stream, guestcheckout.RequestHold)

	switch {
	case err != nil:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: hold its checkout: %w", j.id, err),
			stream.Close())
	case rep.State == guestcheckout.Unread && rep.Why == guestcheckout.WhyRequest:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s's guest holds nothing for a view: %w", j.id,
			refused(forkSourcePredates)), stream.Close())
	case rep.State != guestcheckout.Held:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s's guest did not hold its checkout (%s)",
			j.id, rep.Why), stream.Close())
	}

	return stream, sent, nil
}

// ReleaseView removes a view's snapshot of its source's volume, named from its ids alone,
// never from the snapshot a command names. One gone is success.
func (p *Provider) ReleaseView(ctx context.Context, from provider.CheckoutView) error {
	if !isWorkspaceID(from.ID) || !isWorkspaceID(from.Workspace) {
		return fmt.Errorf("firecracker: %s of %s does not name a view of a workspace", bounded(from.ID),
			bounded(from.Workspace))
	}

	views, err := p.workspaceViews()
	if err != nil {
		return err
	}

	return views.RemoveWorkspaceView(ctx, workspaceVolumePrefix+from.Workspace, p.owner, from.ID)
}

// attachForkViewLocked gives a fork's VMM its view, under the lease's lock and before its
// checkout is marked, and asks its guest to copy it:
//   - only a guest that copies one, for a fork of the same owner as the view's stamp, by
//     GitHub's ids, read from the store: another's view, or one gone, is refused for good;
//   - the clone recorded in the jail before it is made, so a teardown lets go of it;
//   - cloned, mapped, held open and swapped into the view's slot, the VMM's answer
//     recorded as its attachment, unless that record and the slot both already say so;
//   - and then the request in the guest's metadata, which its agent reads once its
//     checkout is mounted, before anything of its owner's.
func (p *Provider) attachForkViewLocked(ctx context.Context, j jail, res *resources, workspaceID string,
	ownerID int64, fork provider.CheckoutFork,
) error {
	switch {
	case !res.Unique.forksCheckout():
		return fmt.Errorf("firecracker: %s's guest copies no view: %w", j.id, refused(forkGoldenPredates))
	case ownerID <= 0 || res.Workspace.OwnerID != ownerID:
		// THE OWNER THE HOST RECORDED as it started this VMM, and the command's, are one.
		return fmt.Errorf("firecracker: %s is a fork with no owner's id recorded as the command's to match its "+
			"view's: %w", j.id, refused(forkNotSameOwner))
	case !isWorkspaceID(fork.View.ID) || !isWorkspaceID(fork.View.Workspace) || fork.View.Workspace == workspaceID:
		return fmt.Errorf("firecracker: %s is given no view of another workspace", j.id)
	}

	source := workspaceVolumePrefix + fork.View.Workspace
	if fork.View.Snap != source+viewSnapPrefix+fork.View.ID {
		return fmt.Errorf("firecracker: %s's view names the snapshot %s, not its own", j.id, bounded(fork.View.Snap))
	}

	request, err := (guestclone.ForkRequest{Branch: fork.Branch}).Encode()
	if err != nil {
		return fmt.Errorf("firecracker: %s's branch: %w", j.id, err)
	}

	views, err := p.workspaceViews()
	if err != nil {
		return err
	}

	// THE STAMP, FROM THE STORE, AGAINST THE FORK'S OWNER: a view is given only to a fork of
	// the owner of the checkout it was taken of.
	switch owner, held, err := views.WorkspaceView(ctx, source, p.owner, fork.View.ID); {
	case err != nil:
		return fmt.Errorf("firecracker: read %s's view: %w: %w", j.id, errViewUnattached, err)
	case !held:
		return fmt.Errorf("firecracker: %s's view is gone: %w", j.id, refused(forkViewGone))
	case owner != ownerID:
		return fmt.Errorf("firecracker: %s's view is of another owner's checkout: %w", j.id, refused(forkNotSameOwner))
	}

	lease, ok := provider.LeaseOf(j.id)
	if !ok {
		return fmt.Errorf("firecracker: %s is no lease's microVM", j.id)
	}

	clone := forkViewPrefix + lease

	switch {
	case res.ForkView == "" && res.ForkFrom == "":
		res.ForkView, res.ForkFrom, res.ForkSource = clone, fork.View.ID, source

		if err := p.writeResources(j, *res); err != nil {
			return fmt.Errorf("%w: %w", errViewUnattached, err)
		}
	case res.ForkView != clone || res.ForkFrom != fork.View.ID || res.ForkSource != source:
		return fmt.Errorf("firecracker: %s holds the view %s of %s, not %s of %s", j.id, bounded(res.ForkView),
			bounded(res.ForkFrom), clone, fork.View.ID)
	}

	if res.ForkViewDevice == "" || !p.slotHolds(j.volumePath(viewSlot), res.ForkViewDevice) {
		if err := p.mapForkView(ctx, views, j, res, source, fork.View.ID, clone); err != nil {
			return fmt.Errorf("%w: %w", errViewUnattached, err)
		}
	}

	if err := p.mergeMetadataLocked(ctx, j, checkoutForkKey, request, "fork's view"); err != nil {
		return fmt.Errorf("%w: %w", errViewUnattached, err)
	}

	return nil
}

// errViewUnattached is a fork's view not yet given it for a reason that may pass (a store
// that did not answer, a write the VMM did not answer): the fork is kept, held at its
// checkout, and the launch asked again, as one whose clone was not asked is.
var errViewUnattached = errors.New("the fork's view could not be given it yet")

// mapForkView clones, maps and swaps a fork's view into its slot, recording the attachment
// once the VMM answered.
func (p *Provider) mapForkView(ctx context.Context, views WorkspaceViews, j jail, res *resources, source, view,
	clone string,
) error {
	imageID, err := views.CloneWorkspaceView(ctx, source, p.owner, view, clone)
	if err != nil {
		return fmt.Errorf("firecracker: clone %s's view: %w", j.id, err)
	}

	// ITS IMAGE BY ITS ID, which its release holds it to once the view's snapshot may have
	// moved; recorded once, and a clone of the name with another id is never given the fork.
	switch res.ForkViewImage {
	case imageID:
	case "":
		res.ForkViewImage = imageID

		if err := p.writeResources(j, *res); err != nil {
			return err
		}
	default:
		return fmt.Errorf("firecracker: %s's view is image %s, not the %s it was recorded as", j.id, bounded(imageID),
			bounded(res.ForkViewImage))
	}

	device, err := views.MapForkView(ctx, clone, p.owner)
	if err != nil {
		return fmt.Errorf("firecracker: map %s's view: %w", j.id, err)
	}

	// HELD OPEN UNTIL THE VMM HAS IT, and the kernel's table asked again while it is, as a
	// checkout is (mapCheckout).
	hold, err := p.openDisk(device)
	if err != nil {
		return fmt.Errorf("firecracker: hold %s's view open: %w", j.id, err)
	}
	defer hold.Close()

	if again, err := views.MapForkView(ctx, clone, p.owner); err != nil || again != device {
		return fmt.Errorf("firecracker: %s's view was mapped at %s and is now at %q (%v), so which device is its is "+
			"not known", j.id, device, again, err)
	}

	if err := p.replaceVolumePath(j, *res, viewSlot, device); err != nil {
		return err
	}

	id := provider.VolumeSlotID(viewSlot)
	if err := p.apiAs(j.socket(), res.UID).patch(ctx, "/drives/"+id, map[string]string{
		"drive_id": id, "path_on_host": "/" + id,
	}); err != nil {
		return fmt.Errorf("firecracker: give %s its view: %w", j.id, err)
	}

	res.ForkViewDevice = device

	return p.writeResources(j, *res)
}

// ForkCheckout waits, at most ForkWait, for instance's guest to say what became of its
// copy of from, and answers it: nil for a copy made, a ForkRefused for one refused for
// good, and could-not-tell for one not yet made or a guest that did not answer, which the
// control plane asks again. A copy that ended either way lets go of the view.
func (p *Provider) ForkCheckout(ctx context.Context, instance string, from provider.CheckoutView, branch string) error {
	if err := guestclone.CheckBranch(branch); err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	wait := p.forkWait
	if wait <= 0 {
		wait = ForkWait
	}

	// THE POLL IS BOUNDED, THE RELEASE IS NOT CUT SHORT BY IT: a copy made lets go of its view
	// in the command's own time.
	command := ctx

	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	for {
		out, err := p.forkOutcome(ctx, instance, from)

		switch {
		case err != nil && errors.Is(err, provider.ErrForkRefused):
			return err
		case err == nil && out.State == guestclone.Cloned:
			return p.releaseForkViewOf(command, instance, from.ID)
		case err == nil && out.State == guestclone.Refused:
			reason := string(out.Reason)
			if !forkReason(out.Reason) {
				reason = "failed"
			}

			return errors.Join(fmt.Errorf("firecracker: %s's guest refused its copy: %w", instance, refused(reason)),
				p.releaseForkViewOf(command, instance, from.ID))
		}

		wait := time.NewTimer(forkPoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			if err == nil {
				err = errors.New("its guest says the copy is not yet made")
			}

			return fmt.Errorf("firecracker: %s's copy of its view is not yet known made: %w", instance, err)
		case <-wait.C:
		}
	}
}

// forkReason reports whether r is one of a fork's reasons.
func forkReason(r guestclone.Reason) bool {
	for _, reason := range guestclone.ForkReasons() {
		if r == reason {
			return true
		}
	}

	return false
}

// forkOutcome asks instance's guest what became of its copy, the record judged under the
// lease's lock and the exchange made with it let go.
func (p *Provider) forkOutcome(ctx context.Context, instance string, from provider.CheckoutView) (
	guestclone.Outcome, error,
) {
	ask, cancel := context.WithTimeout(ctx, cloneStatusBound)
	defer cancel()

	conn, res, err := p.forkConn(ask, instance, from)
	if err != nil {
		return guestclone.Outcome{}, err
	}
	defer conn.Close()

	stream := conn

	if p.cloneDialer == nil {
		raw, ok := conn.(net.Conn)
		if !ok {
			return guestclone.Outcome{}, fmt.Errorf("firecracker: %s's vsock socket is no connection", instance)
		}

		if stream, err = handshakeVsock(ask, raw, res.UID, guestclone.Port); err != nil {
			return guestclone.Outcome{}, fmt.Errorf("firecracker: reach %s's copy status: %w", instance, err)
		}
	}

	o, err := guestclone.Status(ask, stream)
	if err != nil {
		return guestclone.Outcome{}, fmt.Errorf("firecracker: %s's copy status: %w", instance, guestclone.ErrUnanswered)
	}

	return o, nil
}

// forkConn judges instance's record under the lease's lock and connects to its VMM's
// vsock socket: only a fork given this view, proved unique and released, whose checkout
// is marked; one whose guest copies none is refused for good.
func (p *Provider) forkConn(ctx context.Context, instance string, from provider.CheckoutView) (
	io.ReadWriteCloser, resources, error,
) {
	unlock, err := p.lockLease(ctx, instance)
	if err != nil {
		return nil, resources{}, err
	}
	defer unlock()

	j, res, _, err := p.workspaceJail(instance)
	if err != nil {
		return nil, resources{}, err
	}

	switch {
	case res.Browser != "":
		return nil, resources{}, fmt.Errorf("firecracker: %w: %s is a browser session's microVM", provider.ErrNotWorkspace,
			instance)
	case !res.Unique.proved() || !res.Released || !res.CheckoutMarked:
		return nil, resources{}, fmt.Errorf("firecracker: %w: %s is not yet a fork told its checkout",
			provider.ErrWorkspaceNotRunning, instance)
	case !res.Unique.forksCheckout():
		return nil, resources{}, fmt.Errorf("firecracker: %s's guest copies no view: %w", instance,
			refused(forkGoldenPredates))
	case !isWorkspaceID(from.ID) || !isWorkspaceID(from.Workspace) || res.ForkFrom != from.ID:
		// ONLY A FORK GIVEN THIS VIEW is asked what became of its copy: a VMM given none, or
		// another, says nothing of it.
		return nil, resources{}, fmt.Errorf("firecracker: %s was given no view %s", instance, bounded(from.ID))
	}

	if p.cloneDialer != nil {
		stream, err := p.cloneDialer(ctx, instance)

		return stream, res, err
	}

	var d net.Dialer

	conn, err := d.DialContext(ctx, "unix", j.vsockPath())
	if err != nil {
		return nil, resources{}, fmt.Errorf("firecracker: reach %s's vsock: %w", instance, err)
	}

	return conn, res, nil
}

// releaseForkViewOf lets go of instance's view once its copy ended: the slot given back
// its placeholder, the VMM's answer recorded, and the clone unmapped and removed, each
// recorded so a teardown or an ask again finishes what this did not.
func (p *Provider) releaseForkViewOf(ctx context.Context, instance, view string) error {
	unlock, err := p.lockLease(ctx, instance)
	if err != nil {
		return err
	}
	defer unlock()

	j, err := p.jailOf(instance)
	if err != nil {
		return err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err)
	}

	// THE VMM GIVEN THIS VIEW, read again under the lock: another started since under the
	// name is not let go of for an answer about this one.
	if res.ForkFrom != view {
		return fmt.Errorf("firecracker: %s was given no view %s", instance, bounded(view))
	}

	// NOTHING LEFT TO LET GO OF is a release done before, whose answer was lost.
	if res.ForkViewDevice == "" && res.ForkView == "" {
		return nil
	}

	// ONLY WHERE ITS DISK WAS MADE (#1285), as its teardown lets go of it.
	if err := p.rootStoreHolds(ctx, j.id, res); err != nil {
		return err
	}

	if res.ForkViewDevice != "" {
		if err := p.replaceVolumePath(j, res, viewSlot, ""); err != nil {
			return err
		}

		id := provider.VolumeSlotID(viewSlot)
		if err := p.apiAs(j.socket(), res.UID).patch(ctx, "/drives/"+id, map[string]string{
			"drive_id": id, "path_on_host": "/" + id,
		}); err != nil {
			return fmt.Errorf("firecracker: take %s's view from it: %w", instance, err)
		}

		res.ForkViewDevice = ""

		if err := p.writeResources(j, res); err != nil {
			return err
		}
	}

	return p.releaseForkView(ctx, j, &res)
}

// releaseForkView removes the fork's clone its record names, which no VMM has open, and
// forgets it.
func (p *Provider) releaseForkView(ctx context.Context, j jail, res *resources) error {
	if res.ForkView == "" {
		return nil
	}

	views, err := p.workspaceViews()
	if err != nil {
		return fmt.Errorf("firecracker: %s's view cannot be released: %w", j.id, err)
	}

	if err := views.ReleaseForkView(ctx, res.ForkView, p.owner, res.ForkViewImage, res.ForkSource,
		res.ForkFrom); err != nil {
		return fmt.Errorf("firecracker: release %s's view %s: %w", j.id, res.ForkView, err)
	}

	res.ForkView = ""

	return p.writeResources(j, *res)
}
