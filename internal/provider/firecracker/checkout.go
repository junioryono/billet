package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A workspace's checkout, as its guest reports it (#1039). The guest's checkout service
// listens on vsock guestcheckout.Port; no stream a node relays reaches it but through
// OpenCheckoutReport, which asks only for a report, so the freeze is the provider's own, and
// OpenAgentStart, which asks only its owner's start of its agent (#1462).

var (
	_ provider.CheckoutKeeper = (*Provider)(nil)
	_ provider.AgentStarter   = (*Provider)(nil)
)

// OpenCheckoutReport asks instance's guest what its checkout holds, and answers the
// connection its answer comes on, unread.
func (p *Provider) OpenCheckoutReport(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
	return p.askCheckoutService(ctx, instance, guestcheckout.RequestReport)
}

// OpenAgentStart asks instance's guest for its owner's start of its agent, a restart when
// restart, and answers the connection its answer comes on, unread.
func (p *Provider) OpenAgentStart(ctx context.Context, instance string, restart bool) (io.ReadWriteCloser, error) {
	request := guestcheckout.RequestStartAgent
	if restart {
		request = guestcheckout.RequestRestartAgent
	}

	return p.askCheckoutService(ctx, instance, request)
}

// askCheckoutService reaches the checkout service of instance, a workspace's VMM proved unique
// and released, writes request once, and answers the connection unread.
func (p *Provider) askCheckoutService(ctx context.Context, instance, request string) (io.ReadWriteCloser, error) {
	j, err := p.jailOf(instance)
	if err != nil {
		return nil, err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return nil, fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err)
	}

	if res.Workspace == nil || res.Browser != "" {
		return nil, fmt.Errorf("firecracker: %w: %s", provider.ErrNotWorkspace, instance)
	}

	stream, err := p.dialCheckout(ctx, j, res)
	if err != nil {
		return nil, err
	}

	return writeRequest(ctx, stream, instance, request)
}

// writeRequest writes request on stream within ctx, and answers the stream once it is written: A
// WRITE THAT BLOCKS IS ENDED WITH ITS ASKER'S CONTEXT, the stream closed under it, never left holding
// the asker.
func writeRequest(ctx context.Context, stream io.ReadWriteCloser, instance, request string) (io.ReadWriteCloser,
	error,
) {
	// AN ASKER GONE ALREADY SENDS NOTHING: the request changes the guest.
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("firecracker: ask %s's checkout service: %w", instance, context.Cause(ctx)),
			stream.Close())
	}

	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })

	_, err := io.WriteString(stream, request+"\n")

	if !stop() {
		return nil, errors.Join(fmt.Errorf("firecracker: ask %s's checkout service: %w", instance, context.Cause(ctx)),
			stream.Close())
	}

	if err != nil {
		return nil, errors.Join(fmt.Errorf("firecracker: ask %s's checkout service: %w", instance, err),
			stream.Close())
	}

	return stream, nil
}

// DestroySaved stops instance's VMM only once its guest, every write to its checkout held,
// reports the checkout saved, and the VMM is paused while the guest still holds them.
//
// THE FREEZE AND THE KILL ARE ONE ACT, under the lease's lock that every teardown of this
// jail takes, from the first look at what an earlier removal left to the signal. The
// guard asks the guest to freeze and report and keeps the connection, which is the
// freeze; on "saved" it pauses the VMM, confirmed by the VMM's own account, after which
// nothing in the guest runs to thaw or write. The freeze is proved held to the pause by
// time: the pause was confirmed before guestcheckout.StopWithin had passed since the
// freeze was asked, and the guest lets go no sooner than FreezeBound after it froze, but
// for its asker's close (guestcheckout.StillHeld looks for that too, a second line).
//
// TWO RECORDS IN THE JAIL, EACH DURABLE BEFORE THE STEP IT COVERS. The intent
// (savedPauseFile) is written before the pause, so a VMM this left paused, by a crash or a
// resume that failed, is known for this removal's and resumed by the next ask, while one a
// suspend paused is never touched. The mark (savedStopFile) is written once the freeze is
// proved held, and is one-way: a VMM marked is never resumed, so a mark means the VMM has
// not run since its checkout was proved saved, and the next ask of a marked jail finishes
// the teardown, with no guest, of a VMM proved not executing. Before the mark, a failure
// resumes the VMM, confirmed, and is unread; a resume that fails is could-not-tell, asked
// again. After it, a failure leaves the VMM paused and marked, and is could-not-tell.
//
// A teardown that does not reach the guard (no jail, or one this deployment may not end)
// is unread, never a stop: no checkout was read.
func (p *Provider) DestroySaved(ctx context.Context, instance string) (provider.Teardown, error) {
	var held io.Closer

	var stopped bool

	defer func() {
		if held == nil {
			return
		}

		// A FREEZE NOT ENDED WITH ITS VMM IS LET GO BY A BYTE, which its guest takes as its
		// asker letting go however the close that follows reaches it.
		if !stopped {
			// ITS OWN DEADLINE: the ask's own may have passed.
			if d, ok := held.(interface{ SetWriteDeadline(t time.Time) error }); ok {
				if err := d.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
					p.log.Debug("could not bound a checkout's release", "instance", instance, "error", err)
				}
			}

			if w, ok := held.(io.Writer); ok {
				if _, err := w.Write([]byte{'\n'}); err != nil {
					p.log.Debug("could not let go of a checkout's freeze", "instance", instance, "error", err)
				}
			}
		}

		if err := held.Close(); err != nil {
			p.log.Debug("could not close a checkout's freeze", "instance", instance, "error", err)
		}
	}()

	var (
		guarded, marked bool
		sent, paused    time.Time
	)

	err := p.destroyGuardedBy(ctx, instance, func(j jail) (func(), error) {
		guarded = true

		proved, err := p.settleEarlierRemoval(ctx, j)
		if err != nil {
			return nil, err
		}

		if proved {
			marked = true

			return func() { stopped = true }, nil
		}

		stream, asked, err := p.askFrozen(ctx, j)
		if err != nil {
			return nil, err
		}

		sent, held = asked, stream

		if err := p.pauseHeld(ctx, j, stream, sent); err != nil {
			return nil, err
		}

		paused = time.Now()

		return func() { stopped = true }, nil
	})

	switch {
	case err == nil && marked:
		p.log.Info("finished stopping a workspace's VMM its checkout was proved saved for", "instance", instance)

		return provider.TeardownStopped, nil
	case err == nil && guarded:
		// HOW LONG THE CHECKOUT WAS FROZEN BEFORE ITS VMM WAS PAUSED, and before it was gone,
		// the measurements the freeze's bounds are sized from.
		p.log.Info("stopped a workspace's VMM on its saved checkout", "instance", instance,
			"paused_after", paused.Sub(sent).Round(time.Millisecond),
			"stopped_after", time.Since(sent).Round(time.Millisecond))

		return provider.TeardownStopped, nil
	case err == nil:
		return provider.TeardownRequested, fmt.Errorf("firecracker: %s: %w: no microVM of this deployment's was "+
			"there to ask", instance, provider.ErrCheckoutUnread)
	case stopped:
		// STOPPED, AND WHAT FOLLOWED FAILED: the stop is answered with what failed after it.
		return provider.TeardownStopped, err
	}

	return provider.TeardownRequested, err
}

// FinishSaved finishes the teardown of instance, which the caller stopped on a saved
// checkout: a teardown that never stops a VMM it finds executing.
func (p *Provider) FinishSaved(ctx context.Context, instance string) error {
	return p.destroyNotExecuting(ctx, instance)
}

// settleEarlierRemoval reads what an earlier removal of j left, under the lease's lock: a
// mark on a VMM proved not executing is a removal proved, to be finished (true); a mark on
// a VMM that runs is not this removal's, and is cleared; and an intent on a VMM this
// removal left paused is resumed, so its guest can be asked again.
func (p *Provider) settleEarlierRemoval(ctx context.Context, j jail) (bool, error) {
	// COULD-NOT-TELL, NEVER UNREAD: a jail an earlier removal left paused is resumed only by
	// an ask that reads it, so one that cannot is asked again.
	res, err := resourcesOf(j)
	if err != nil {
		return false, fmt.Errorf("firecracker: %s: read what it was allocated: %w", j.id, err)
	}

	marked, err := hasRecord(j, savedStopFile)
	if err != nil {
		return false, err
	}

	if marked {
		switch err := p.notExecuting(ctx, j, res); {
		case err == nil:
			return true, nil
		case !errors.Is(err, errExecutingNow):
			return false, fmt.Errorf("firecracker: %s carries a removal's mark and %w", j.id, err)
		}

		// A MARKED VMM THAT RUNS was resumed by something other than a removal, which never
		// resumes one it marked: the mark is no proof of it, and its guest is asked afresh.
		p.log.Warn("a workspace's VMM marked for its removal runs; asking its guest again", "runner", j.id)

		if err := removeDurably(j.dir(), savedStopFile); err != nil {
			return false, err
		}
	}

	intended, err := hasRecord(j, savedPauseFile)
	if err != nil || !intended {
		return false, err
	}

	api := p.apiAs(j.socket(), res.UID)

	info, err := api.info(ctx)

	switch {
	case err != nil && p.vmmExited(j):
		// NOTHING TO RESUME: its guest cannot be asked, which the ask finds.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("firecracker: %s was paused for a removal and did not say whether it still is: %w",
			j.id, err)
	case info.ID != j.id:
		return false, fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(info.ID))
	case info.State == statePaused:
		p.log.Warn("resuming a workspace's VMM an earlier removal left paused", "runner", j.id)

		// THE MARK'S ABSENCE IS DURABLE FIRST: an unlink a crash undid would otherwise bring
		// back the proof of a removal for a guest that has run since.
		if err := (durablefile.Installer{}).SyncDirectory(j.dir()); err != nil {
			return false, fmt.Errorf("firecracker: %s: make sure it carries no removal's mark: %w", j.id, err)
		}

		if err := p.resumePaused(ctx, j, api); err != nil {
			return false, err
		}

		return false, nil
	case info.State != stateRunning:
		// ONLY RUNNING FORGETS AN INTENT: a state it does not know may still be its pause.
		return false, fmt.Errorf("firecracker: %s was paused for a removal and answers the state %s", j.id,
			bounded(info.State))
	}

	return false, removeDurably(j.dir(), savedPauseFile)
}

// pauseHeld pauses j's VMM, whose guest answered saved under the freeze stream holds,
// proves the freeze held to the pause, and marks the jail once it has. Before the mark,
// any failure resumes the VMM and is unread, or, when the resume fails, could-not-tell;
// once the mark may be there, the VMM stays paused.
func (p *Provider) pauseHeld(ctx context.Context, j jail, stream io.Reader, sent time.Time) error {
	res, err := resourcesOf(j)
	if err != nil {
		return fmt.Errorf("firecracker: %s: %w: read what it was allocated: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	api := p.apiAs(j.socket(), res.UID)

	// THIS JAIL'S VMM, RUNNING, before anything is recorded or asked of it.
	switch info, err := api.info(ctx); {
	case err != nil:
		return fmt.Errorf("firecracker: %s: %w: ask its state before its pause: %w", j.id, provider.ErrCheckoutUnread,
			err)
	case info.ID != j.id || info.State != stateRunning:
		return fmt.Errorf("firecracker: %s: %w: before its pause it reports %s in state %s, not this jail's running VMM",
			j.id, provider.ErrCheckoutUnread, bounded(info.ID), bounded(info.State))
	}

	// THE INTENT BEFORE THE PAUSE: a VMM this leaves paused is known for this removal's.
	if err := installEmpty(j.dir(), savedPauseFile); err != nil {
		return fmt.Errorf("firecracker: %s: %w: record its pause: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	undo := func(why error) error {
		if err := p.resumePaused(ctx, j, api); err != nil {
			return err
		}

		return why
	}

	// A PAUSE WHOSE DELIVERY IS UNKNOWN may yet land: its VMM is resumed if it paused, and
	// its intent kept, so a pause that lands later is still this removal's to undo. It is
	// could-not-tell, asked again.
	unsettled := func(why error) error {
		if err := p.resumeKeeping(ctx, j, api); err != nil {
			return errors.Join(why, err)
		}

		// A PAUSE THE VMM REFUSED, ITS VMM CONFIRMED RUNNING, is answered unread, so its owner
		// is told and it is not asked again for ever; its intent is kept all the same, for the
		// next ask to forget.
		if errors.Is(why, errVMMRefused) {
			if info, err := api.info(context.WithoutCancel(ctx)); err == nil && info.ID == j.id && info.State == stateRunning {
				return fmt.Errorf("firecracker: %s: %w: its pause was refused: %w", j.id, provider.ErrCheckoutUnread, why)
			}
		}

		return fmt.Errorf("firecracker: %s: its pause may yet land, and is undone by the next ask: %w", j.id, why)
	}

	// CONFIRMED BY THE VMM'S OWN ACCOUNT: an answer to the PATCH says it was taken, not
	// that the guest has stopped running. A PATCH that failed may still have landed, so it
	// is undone all the same.
	// NOT THE CALLER'S TO CANCEL: a pause whose answer is lost may land after it, so only a
	// VMM that does not answer within the API's own bound leaves it unknown.
	if err := api.patch(context.WithoutCancel(ctx), "/vm", map[string]string{"state": statePaused}); err != nil {
		// EVERY FAILED PAUSE KEEPS ITS INTENT: not even a refusal says that none of it was done.
		return unsettled(err)
	}

	info, err := api.info(ctx)

	switch {
	case err != nil:
		return undo(fmt.Errorf("firecracker: %s: %w: confirm its pause: %w", j.id, provider.ErrCheckoutUnread, err))
	case info.ID != j.id:
		// ANOTHER VMM ANSWERS FOR THIS JAIL: nothing is asked of it, the intent stays, and
		// the removal is asked again.
		return fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(info.ID))
	case info.State != statePaused:
		return undo(fmt.Errorf("firecracker: %s: %w: asked to pause, it reports the state %s", j.id,
			provider.ErrCheckoutUnread, bounded(info.State)))
	}

	within := p.checkoutStopWithin
	if within <= 0 {
		within = guestcheckout.StopWithin
	}

	switch {
	case !time.Now().Before(sent.Add(within)):
		return undo(fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, errSignalTooLate))
	case !guestcheckout.StillHeld(stream, heldProbe):
		return undo(fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, errFreezeLetGo))
	}

	// MARKED BEFORE IT IS SIGNALLED, AND ONE-WAY. A mark that could not be installed is
	// taken away before the VMM is resumed; one that cannot be taken away leaves the VMM
	// paused, which a VMM proved saved may stay.
	if err := installEmpty(j.dir(), savedStopFile); err != nil {
		if rmErr := removeDurably(j.dir(), savedStopFile); rmErr != nil {
			return fmt.Errorf("firecracker: %s was proved saved, could not be marked so, and stays paused: %w",
				j.id, errors.Join(err, rmErr))
		}

		return undo(fmt.Errorf("firecracker: %s: %w: mark it: %w", j.id, provider.ErrCheckoutUnread, err))
	}

	return nil
}

// resumePaused resumes j's VMM, paused for a removal not carried out, confirmed by its own
// account, and only then forgets the intent. A resume not confirmed is could-not-tell,
// never unread: the removal is asked again, and its next ask resumes it.
func (p *Provider) resumePaused(ctx context.Context, j jail, api *vmmAPI) error {
	ctx = context.WithoutCancel(ctx)

	// WHICH VMM ANSWERS, before anything is asked of it: another's is never resumed, and
	// one already running needs nothing.
	before, err := api.info(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and did not say its state: %w",
			j.id, err)
	case before.ID != j.id:
		return fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(before.ID))
	case before.State == stateRunning:
		return p.forgetPause(j)
	case before.State != statePaused:
		// ONLY A VMM KNOWN PAUSED IS RESUMED; any other state is told apart by the next ask.
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and answers the state %s", j.id,
			bounded(before.State))
	}

	if err := api.patch(ctx, "/vm", map[string]string{"state": stateResumed}); err != nil {
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and could not be resumed: %w",
			j.id, err)
	}

	switch info, err := api.info(ctx); {
	case err != nil:
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and did not say whether it "+
			"runs again: %w", j.id, err)
	case info.ID != j.id || info.State != stateRunning:
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and reports %s in state %s, "+
			"not running again", j.id, bounded(info.ID), bounded(info.State))
	}

	return p.forgetPause(j)
}

// resumeKeeping resumes j's VMM if it answers paused, and keeps its intent whatever it
// answers: a pause whose delivery is unknown may land after this.
func (p *Provider) resumeKeeping(ctx context.Context, j jail, api *vmmAPI) error {
	ctx = context.WithoutCancel(ctx)

	info, err := api.info(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("firecracker: %s may have been paused for a removal, and did not say its state: %w", j.id, err)
	case info.ID != j.id:
		return fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(info.ID))
	case info.State != statePaused:
		return nil
	}

	if err := api.patch(ctx, "/vm", map[string]string{"state": stateResumed}); err != nil {
		return fmt.Errorf("firecracker: %s was paused for a removal not carried out, and could not be resumed: %w",
			j.id, err)
	}

	return nil
}

// forgetPause forgets the intent of j's VMM, confirmed running. One that cannot be
// forgotten is told apart by the next ask, which finds it running and forgets it.
func (p *Provider) forgetPause(j jail) error {
	if err := removeDurably(j.dir(), savedPauseFile); err != nil {
		p.log.Warn("resumed a workspace's VMM but could not forget its pause", "runner", j.id, "error", err)
	}

	return nil
}

// savedPauseFile records a jail whose VMM a removal pauses, before it is paused.
const savedPauseFile = "billet-saved-pause"

// savedStopFile marks a jail whose VMM was paused for a removal on a saved checkout,
// proved held to the pause: it is never resumed, and its teardown, asked again, needs no
// guest.
const savedStopFile = "billet-saved-stop"

// hasRecord reports whether j's directory holds name as a regular file: only its absence
// is no, and anything that cannot be read is an error.
func hasRecord(j jail, name string) (bool, error) {
	info, err := os.Lstat(filepath.Join(j.dir(), name))

	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("firecracker: read whether %s carries %s: %w", j.id, name, err)
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("firecracker: %s carries %s as something other than a file", j.id, name)
	}

	return true, nil
}

// installEmpty installs an empty name in dir durably.
func installEmpty(dir, name string) error {
	_, err := durablefile.Installer{}.Install(dir, name, 0o600, func(io.Writer) error { return nil })

	return err
}

// removeDurably removes name from dir, and flushes dir.
func removeDurably(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("firecracker: remove %s: %w", name, err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil {
		return fmt.Errorf("firecracker: remove %s: %w", name, err)
	}

	return nil
}

// errSignalTooLate is a VMM not stopped because its checkout's freeze could have been let
// go before it was paused: it runs on.
var errSignalTooLate = errors.New("its guest answered too late to be paused while its checkout was held")

// errFreezeLetGo is a VMM not stopped because its guest closed the connection that holds
// its checkout's freeze, which it does before every thaw: it runs on.
var errFreezeLetGo = errors.New("its guest let go of its checkout's freeze before it was paused")

// heldProbe bounds the look at whether a guest still holds a freeze's connection.
const heldProbe = 20 * time.Millisecond

// askFrozen asks j's guest to freeze its checkout and report it, and answers the
// connection that holds the freeze when the report is saved, with when the freeze was
// asked. Anything else is answered as ErrCheckoutUnsaved or ErrCheckoutUnread, its
// connection closed, which lets the guest's writes go.
func (p *Provider) askFrozen(ctx context.Context, j jail) (io.ReadWriteCloser, time.Time, error) {
	res, err := resourcesOf(j)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: read what it was allocated: %w", j.id,
			provider.ErrCheckoutUnread, err)
	}

	if res.Workspace == nil || res.Browser != "" {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: it is no workspace's microVM", j.id,
			provider.ErrCheckoutUnread)
	}

	dial, cancel := context.WithTimeout(ctx, guestcheckout.AnswerBound)
	defer cancel()

	stream, err := p.dialCheckout(dial, j, res)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	sent := time.Now()

	if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
		if err := d.SetDeadline(sent.Add(guestcheckout.AnswerBound)); err != nil {
			return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: bound its answer: %w", j.id,
				provider.ErrCheckoutUnread, err), stream.Close())
		}
	}

	rep, err := guestcheckout.Ask(stream, guestcheckout.RequestFreeze)

	switch {
	case err != nil:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread,
			err), stream.Close())
	case rep.State == guestcheckout.Unsaved:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w", j.id, provider.ErrCheckoutUnsaved),
			stream.Close())
	case rep.State != guestcheckout.Saved:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: its guest could not tell (%s)", j.id,
			provider.ErrCheckoutUnread, rep.Why), stream.Close())
	}

	return stream, sent, nil
}

// dialCheckout reaches the checkout service in j's guest: only a workspace's fork recorded
// proved unique and released, whose service is its own.
func (p *Provider) dialCheckout(ctx context.Context, j jail, res resources) (io.ReadWriteCloser, error) {
	if err := reachable(res, guestcheckout.Port); err != nil {
		return nil, fmt.Errorf("firecracker: %s: %w", j.id, err)
	}

	if p.checkoutDialer != nil {
		return p.checkoutDialer(ctx, j.id)
	}

	return p.dialJail(ctx, j, res, guestcheckout.Port)
}
