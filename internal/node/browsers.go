package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// The node runtime's half of an application's browser session (#1022): a restore of a
// browser golden in a namespace of its own, the same restore a workspace's fork is, and
// then its guest engine (#1021, ADR-042) started over the engine's control port, which no
// stream ever reaches. Like a workspace's VMM it has no request, no runner and no TTL:
// only the control plane's destroy ends it, and its capacity leaves only on that proof.

// Timing for reaching a session's engine, whose unit the guest's agent starts without
// waiting on it once the fork is released.
var (
	// engineWait bounds how long a launch waits for the engine to listen.
	engineWait = 90 * time.Second
	// engineRetry is how often the engine's port is asked again meanwhile.
	engineRetry = 250 * time.Millisecond
)

// errEngineBusy is an engine starting or stopping a launch already, which a launch asked
// again answers as could-not-tell.
var errEngineBusy = errors.New("the session's browser engine is starting or stopping a launch already")

// browserSpec is the spec a browser session's VMM is started from: its namespace, with no
// volume and no preview port, and its egress, a list or said open.
func browserSpec(name string, cmd nodeapi.WorkspaceCommand) (provider.Spec, error) {
	b := cmd.Browser

	// OPEN IS SAID, NEVER INFERRED: a session with no list is not thereby open.
	var (
		policy *egress.Policy
		err    error
	)

	switch {
	case b.Open && cmd.Network == nil:
		policy = egress.Observe()
	case !b.Open && cmd.Network != nil && len(cmd.Network.PreviewPorts) == 0:
		if policy, err = egress.Compile(cmd.Network.Allow); err != nil {
			return provider.Spec{}, fmt.Errorf("the browser session's egress list: %w", err)
		}
	default:
		return provider.Spec{}, errors.New("a browser session's command names its egress as one list or says " +
			"it is open, and this one does not")
	}

	return provider.Spec{
		Name: name, Image: cmd.Image, VCPU: cmd.VCPU, Memory: cmd.Memory, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadBrowser, Egress: policy,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: b.Session},
		Browser:   &provider.BrowserSpec{SessionID: b.Session},
	}, nil
}

// browserIdentity is the identity a session's engine starts from, read as the engine
// reads it: whole when pinned, its chosen fields alone when it learns.
func browserIdentity(b *nodeapi.BrowserStart) (guestbrowser.Identity, error) {
	decode := guestbrowser.DecodeIdentity
	if b.Learn {
		decode = guestbrowser.DecodeChosenIdentity
	}

	id, err := decode([]byte(b.Identity))
	if err != nil {
		return guestbrowser.Identity{}, fmt.Errorf("the browser session's identity: %w", err)
	}

	return id, nil
}

func (r *Runner) browserLaunch(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		out.NothingStarted = true

		return err
	}

	// REFUSED BEFORE ANYTHING IS ASKED, and answered nothing started only where nothing is
	// there: a launch asked again may find what the first one started.
	refuse := func(err error) error {
		absent := r.provablyAbsent(ctx, cmd.Compute)
		out.NothingStarted = absent

		return err
	}

	if cmd.Browser == nil {
		return refuse(errors.New("a browser session's launch names no session"))
	}

	if err := workspace.CheckID(cmd.Browser.Session); err != nil {
		return refuse(fmt.Errorf("the command's session: %w", err))
	}

	id, err := browserIdentity(cmd.Browser)
	if err != nil {
		return refuse(err)
	}

	spec, err := browserSpec(name, cmd)
	if err != nil {
		return refuse(err)
	}

	if cmd.Golden == nil {
		return refuse(errors.New("a browser session starts from a golden, and the command names none"))
	}

	host, err := capability[provider.BrowserHost](r.provider, "run a browser session")
	if err != nil {
		return refuse(err)
	}

	_, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	if !found {
		if err := host.BrowserReady(ctx); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}
	}

	if r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, cmd.Compute)
	}

	began := time.Now()

	if _, err := host.LaunchBrowser(ctx, spec, cmd.Snapshot, providerSnapshotEvidence(*cmd.Golden)); err != nil {
		out.Absent = errors.Is(err, provider.ErrGoldenAbsent)
		out.NothingStarted = r.nothingStarted(ctx, name)

		return fmt.Errorf("start browser session %s: %w", cmd.Browser.Session, err)
	}

	restored := time.Now()

	started, err := r.startEngine(ctx, name, id, cmd.Browser.Learn)
	if err != nil {
		// AN ENGINE THAT WILL NEVER START IS ENDED WITH ITS FORK, which holds nothing of
		// anyone's: the session fails rather than being asked again for ever. Anything
		// else is could-not-tell, and the launch is asked again, finding its fork.
		if engineWillNeverStart(err) {
			r.endBrowserFork(ctx, name, out)
		}

		return fmt.Errorf("start the browser of session %s: %w", cmd.Browser.Session, err)
	}

	identity, err := json.Marshal(started.Identity)
	if err != nil {
		return fmt.Errorf("encode the browser session's identity: %w", err)
	}

	out.Browser = &nodeapi.BrowserStarted{
		Launch: started.Launch, Product: started.Product, Identity: string(identity),
		RestoreMillis: restored.Sub(began).Milliseconds(), StartMillis: time.Since(restored).Milliseconds(),
	}

	return nil
}

// engineWillNeverStart says a start's refusal is one no asking again changes: an image
// whose engine cannot learn or carries no Chrome, an identity the guest cannot apply, or
// a fork the engine does not find unique.
func engineWillNeverStart(err error) bool {
	for _, never := range []error{guestbrowser.ErrEngineTooOld, guestbrowser.ErrChromeAbsent,
		guestbrowser.ErrIdentityInvalid, guestbrowser.ErrIdentityMismatch, guestbrowser.ErrNotUnique} {
		if errors.Is(err, never) {
			return true
		}
	}

	return false
}

// endBrowserFork destroys a session's fork whose engine will never start, and says nothing
// started only once Find positively finds no instance: a destroy that could not be proved
// leaves the start to be asked again, and the plane's destroy to end it.
func (r *Runner) endBrowserFork(ctx context.Context, name string, out *nodeapi.WorkspaceResult) {
	ctx = context.WithoutCancel(ctx)

	inst, found, err := r.provider.Find(ctx, name)
	if err == nil && found {
		_, err = r.provider.Destroy(ctx, inst.ID)
	}

	if err != nil {
		r.log.Warn("a browser session's fork whose engine will never start could not be ended", "instance", name,
			"error", err)

		return
	}

	out.NothingStarted = r.nothingStarted(ctx, name)
}

// startEngine starts the session's engine, over its control port, from id: learning the
// guest's fields when learn. The engine's unit starts once the fork is released, so its
// port is asked again until it listens. A launch asked again after its answer was lost
// finds the engine running one already, and ends it before it starts another: a session's
// profile is fresh, so nothing is lost, and its identity is read again rather than
// remembered.
func (r *Runner) startEngine(ctx context.Context, name string, id guestbrowser.Identity, learn bool,
) (guestbrowser.Started, error) {
	report, err := engineCall(ctx, r, name, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return guestbrowser.Started{}, fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	switch report.State {
	case guestbrowser.StateIdle:
	case guestbrowser.StateRunning, guestbrowser.StateExited, guestbrowser.StateUnsaved:
		if _, err := engineCall(ctx, r, name, func(conn net.Conn) (int64, error) {
			return guestbrowser.Stop(ctx, conn, report.Launch, false, nil)
		}); err != nil && !errors.Is(err, guestbrowser.ErrNotRunning) {
			return guestbrowser.Started{}, fmt.Errorf("end the browser an earlier start left: %w", err)
		}
	default:
		return guestbrowser.Started{}, errEngineBusy
	}

	start := guestbrowser.Start
	if learn {
		start = guestbrowser.StartLearning
	}

	return engineCall(ctx, r, name, func(conn net.Conn) (guestbrowser.Started, error) {
		return start(ctx, conn, id, nil, 0)
	})
}

// engineCall runs one request on a connection of its own to the session's engine's
// control port, asking again while nothing listens there, within engineWait. A
// connection that cannot carry the engine's deadlines is refused.
func engineCall[T any](ctx context.Context, r *Runner, name string, call func(net.Conn) (T, error)) (T, error) {
	var zero T

	dialer, ok := r.provider.(provider.GuestDialer)
	if !ok {
		return zero, fmt.Errorf("this node's %s backend cannot reach a guest's engine", r.provider.Kind())
	}

	wait, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()

	for {
		stream, err := dialer.DialGuest(wait, name, guestbrowser.ControlPort)
		if err == nil {
			conn, ok := stream.(net.Conn)
			if !ok {
				_ = stream.Close()

				return zero, errors.New("the guest's connection cannot carry the engine's deadlines")
			}

			got, err := call(conn)
			_ = conn.Close()

			return got, err
		}

		if !errors.Is(err, provider.ErrNoGuestListener) {
			return zero, fmt.Errorf("reach the browser engine: %w", err)
		}

		retry := time.NewTimer(engineRetry)

		select {
		case <-wait.Done():
			retry.Stop()

			return zero, fmt.Errorf("the browser engine did not listen within %s: %w", engineWait, err)
		case <-retry.C:
		}
	}
}
