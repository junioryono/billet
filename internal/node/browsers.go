package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strconv"
	"sync"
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

// browserStart is one start a launch answered: what it asked, the engine's launch, and the
// answer it gave, timings and all.
type browserStart struct {
	asked  string
	launch string
	answer nodeapi.BrowserStarted
}

// browserStarts are the browser sessions' starts this process answered, by compute.
type browserStarts struct {
	mu     sync.Mutex
	starts map[string]browserStart
}

func (b *browserStarts) get(compute string) (browserStart, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s, ok := b.starts[compute]

	return s, ok
}

func (b *browserStarts) put(compute string, s browserStart) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.starts == nil {
		b.starts = map[string]browserStart{}
	}

	b.starts[compute] = s
}

func (b *browserStarts) forget(compute string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.starts, compute)
}

// askedOf is what a start asks, as one comparable value: its session, its identity as the
// engine is sent it (defaults filled, spelling aside, and a learning start's chosen fields
// alone) and whether it learns.
func askedOf(b *nodeapi.BrowserStart, id guestbrowser.Identity) (string, error) {
	if b.Learn {
		id = id.Chosen()
	}

	identity, err := json.Marshal(id)
	if err != nil {
		return "", fmt.Errorf("encode the browser session's identity: %w", err)
	}

	// AND THE PROFILE IT RESTORES: a start from another pack is another start.
	var profile string
	if b.Profile != nil {
		profile = strconv.FormatInt(b.Profile.Size, 10) + ":" + b.Profile.Digest
	}

	return b.Session + "\x00" + strconv.FormatBool(b.Learn) + "\x00" + string(identity) + "\x00" + profile, nil
}

// browserSpec is the spec a browser session's VMM is started from: its namespace, with no
// volume and no preview port, and its egress a full workspace's.
//
// REFUSED WHAT A WORKSPACE IS (#1469): every public destination as a listed policy, whose
// own chain refuses the internal ranges, the host's networks, this node's own public
// addresses and the operator's deny list, rewritten at every sweep and closed when they
// cannot be read. A start names its network so (VersionBrowserPublic); one an older plane
// said Open runs the same, with no deny list, which that plane never sent. A LIST IS
// REFUSED, not compiled: egress.Compile adds GitHub's runner endpoints to every list,
// which a browser session's own list must not carry unseen.
func browserSpec(name string, cmd nodeapi.WorkspaceCommand) (provider.Spec, error) {
	b := cmd.Browser

	policy, err := browserPolicy(b, cmd.Network)
	if err != nil {
		return provider.Spec{}, err
	}

	return provider.Spec{
		Name: name, Image: cmd.Image, VCPU: cmd.VCPU, Memory: cmd.Memory, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadBrowser, Egress: policy,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: b.Session},
		Browser:   &provider.BrowserSpec{SessionID: b.Session},
	}, nil
}

// browserPolicy is a session's egress from what its start says: a network that is every
// public destination, with its deny list, or Open from an older plane; nothing else.
func browserPolicy(b *nodeapi.BrowserStart, network *nodeapi.WorkspaceNetwork) (*egress.Policy, error) {
	switch {
	case network == nil && b.Open:
		return egress.Public(), nil
	case network == nil || b.Open:
		return nil, errors.New("a browser session's command names its network or says its egress open, and this " +
			"one says both or neither")
	case !network.Public || len(network.Allow) > 0:
		return nil, errors.New("a browser session's network is every public destination, and this one names a " +
			"list")
	case len(network.PreviewPorts) > 0 || len(network.Previews) > 0:
		return nil, errors.New("a browser session's network names preview ports, which only a workspace has")
	}

	return withDeny(egress.Public(), network.Deny, "browser session")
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
	// AN ID THAT NAMES NO INSTANCE PROVES NOTHING: no instance can be asked about it, so the
	// launch answers neither started nor absent.
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// REFUSED BEFORE ANYTHING IS ASKED, and answered nothing started only where nothing is
	// there: a launch asked again may find what the first one started.
	refuse := func(err error) error {
		out.NothingStarted = r.nothingStarted(ctx, name)

		if out.NothingStarted {
			r.forgetProfiles(cmd.Compute)
		}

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

	if cmd.Browser.Launch != "" {
		return refuse(errors.New("a browser session's start names a launch, which only a save stops"))
	}

	// A PROFILE THE START RESTORES IS HERE, VERIFIED, BEFORE ANYTHING IS ASKED (#1023),
	// whenever its spool holds it. One absent is said so, nothing done, for the plane to
	// push again, unless this process answered the start already, which it answers again
	// without it while its engine runs that launch.
	var pack *os.File

	if p := cmd.Browser.Profile; p != nil {
		pack, err = r.loadedProfile(ctx, cmd.Compute, cmd.Browser.Session, *p)

		_, answered := r.browsers.get(cmd.Compute)

		switch {
		case errors.Is(err, errProfileAbsent) && !answered:
			out.ProfileAbsent, out.NotAttempted = true, true

			return err
		case err != nil && !errors.Is(err, errProfileAbsent):
			return err
		case pack != nil:
			defer func() { _ = pack.Close() }()
		}
	}

	inst, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	// READ ONCE, BEFORE THE BACKEND IS ASKED (#1511): a node may learn its address while a refused
	// restore unwinds, and only what it said before decides what a failure proves.
	learning := ownAddressLearned(r.provider) != nil

	if !found {
		if err := host.BrowserReady(ctx); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}

		if err := ownAddressLearned(r.provider); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}
	} else if learning && (inst == nil || !inst.Running) {
		// A FORK THERE AND NOT RUNNING IS ENDED AND RESTORED AFRESH BY THE BACKEND, which its egress
		// would refuse: could-not-tell, and asked again. THE ERROR OF THE READ ALREADY MADE, never a
		// second read, which a node that learned meanwhile would answer nil, a start answered as done.
		return egress.ErrOwnAddressUnlearned
	}

	if r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, cmd.Compute)
	}

	began := time.Now()

	if _, err := host.LaunchBrowser(ctx, spec, cmd.Snapshot, providerSnapshotEvidence(*cmd.Golden)); err != nil {
		out.Absent = errors.Is(err, provider.ErrGoldenAbsent)
		// A NODE STILL LEARNING ITS OWN ADDRESS SAYS NOTHING OF IT (#1511): the backend may have
		// ended a session's fork an earlier process left and restored it afresh, which its egress
		// refused, and the start is asked again, its profile kept.
		out.NothingStarted = !learning && r.nothingStarted(ctx, name)

		// A START THAT PROVED NOTHING STARTED IS ENDED, and no destroy follows it: its
		// profile goes now, never left on the node.
		if out.NothingStarted {
			r.forgetProfiles(cmd.Compute)
		}

		return fmt.Errorf("start browser session %s: %w", cmd.Browser.Session, err)
	}

	restored := time.Now()

	asked, err := askedOf(cmd.Browser, id)
	if err != nil {
		return err
	}

	// A START THIS PROCESS ANSWERED IS ANSWERED AGAIN, its own timings and all, while the
	// engine runs that launch.
	if known, ok := r.browsers.get(cmd.Compute); ok {
		if again, err := r.answeredAgain(ctx, host, name, cmd.Browser.Session, asked, known); err != nil || again {
			if err == nil {
				answer := known.answer
				out.Browser = &answer
			}

			return err
		}
	}

	// A START ASKED AGAIN AFTER THIS PROCESS ANSWERED IT, whose engine no longer runs it,
	// needs its profile again, which the plane pushes before it asks again.
	if cmd.Browser.Profile != nil && pack == nil {
		out.ProfileAbsent = true

		return errProfileAbsent
	}

	started, err := r.startEngine(ctx, host, cmd.Compute, name, cmd.Browser.Session, id, cmd.Browser.Learn, pack,
		profileSize(cmd.Browser.Profile))
	if err != nil {
		// AN ENGINE THAT WILL NEVER START IS ENDED WITH ITS FORK, which holds nothing of
		// anyone's: the session fails rather than being asked again for ever. Anything
		// else is could-not-tell, and the launch is asked again, finding its fork.
		if engineWillNeverStart(err) {
			r.endBrowserFork(ctx, name, out)

			// ITS PROFILE GOES WITH IT once nothing started is proved, since no destroy follows
			// that proof.
			if out.NothingStarted {
				r.forgetProfiles(cmd.Compute)
			}
		}

		return fmt.Errorf("start the browser of session %s: %w", cmd.Browser.Session, err)
	}

	identity, err := json.Marshal(started.Identity)
	if err != nil {
		return fmt.Errorf("encode the browser session's identity: %w", err)
	}

	answer := nodeapi.BrowserStarted{
		Launch: started.Launch, Product: started.Product, Identity: string(identity),
		RestoreMillis: restored.Sub(began).Milliseconds(), StartMillis: time.Since(restored).Milliseconds(),
	}

	r.browsers.put(cmd.Compute, browserStart{asked: asked, launch: started.Launch, answer: answer})
	out.Browser = &answer

	// THE PROFILE IS THE ENGINE'S NOW: its spool is removed, and a start asked again is
	// answered by the launch it made.
	if cmd.Browser.Profile != nil {
		if path, err := r.profilePath(cmd.Compute, cmd.Browser.Session, profileLoaded); err == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.log.Warn("could not remove a restored browser profile", "compute", cmd.Compute, "error", err)
			}
		}
	}

	return nil
}

// profileSize is the size of the profile a start restores, zero for none.
func profileSize(p *nodeapi.BrowserProfile) int64 {
	if p == nil {
		return 0
	}

	return p.Size
}

// answeredAgain says whether the start known is still the one the engine runs, so its answer
// is the launch's answer: a different start asked of it is refused, ending nothing.
func (r *Runner) answeredAgain(ctx context.Context, host provider.BrowserHost, name, session, asked string,
	known browserStart,
) (bool, error) {
	report, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return false, fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	if report.State != guestbrowser.StateRunning || report.Launch != known.launch {
		return false, nil
	}

	if known.asked != asked {
		return false, errors.New("the session's browser runs a start that is not this one")
	}

	return true, nil
}

// engineWillNeverStart says a start's refusal is one no asking again changes: an image
// whose engine cannot learn or carries no Chrome it may run, an identity the guest cannot
// apply, or a fork the engine does not find unique.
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

// startEngine starts session's engine, over its control port, from id: learning the guest's
// fields when the start says so. The engine's unit starts once the fork is released, so its
// port is asked again until it listens.
//
// A RUNNING LAUNCH THIS PROCESS HOLDS NO ANSWER FOR (a process since replaced) was never
// recorded running, since the plane asks again only for a start it recorded no answer to,
// so no client was given it: it is ended before another starts, which a session's fresh
// profile loses nothing by. One this process answered is answered again before this
// (answeredAgain), never ended.
func (r *Runner) startEngine(ctx context.Context, host provider.BrowserHost, compute, name, session string,
	id guestbrowser.Identity, learn bool, pack *os.File, size int64,
) (guestbrowser.Started, error) {
	report, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return guestbrowser.Started{}, fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	switch report.State {
	case guestbrowser.StateIdle:
	case guestbrowser.StateRunning, guestbrowser.StateExited, guestbrowser.StateUnsaved:
		if known, ok := r.browsers.get(compute); ok && known.launch == report.Launch &&
			report.State == guestbrowser.StateRunning {
			return guestbrowser.Started{}, errors.New("the session's browser runs a start that is not this one")
		}

		if err := r.endLaunch(ctx, host, name, session, report.Launch); err != nil {
			return guestbrowser.Started{}, err
		}
	default:
		return guestbrowser.Started{}, errEngineBusy
	}

	r.browsers.forget(compute)

	start := guestbrowser.Start
	if learn {
		start = guestbrowser.StartLearning
	}

	// A PROFILE IS RESTORED FROM ITS VERIFIED SPOOL, read from its start each time the
	// engine is asked; none is a fresh one.
	return engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Started, error) {
		if pack == nil {
			return start(ctx, conn, id, nil, 0)
		}

		return start(ctx, conn, id, io.NewSectionReader(pack, 0, size), size)
	})
}

// endLaunch stops a launch an earlier start left, keeping nothing of it.
func (r *Runner) endLaunch(ctx context.Context, host provider.BrowserHost, name, session, launch string) error {
	if _, err := engineCall(ctx, host, name, session, func(conn net.Conn) (int64, error) {
		return guestbrowser.Stop(ctx, conn, launch, false, nil)
	}); err != nil && !errors.Is(err, guestbrowser.ErrNotRunning) {
		return fmt.Errorf("end the browser an earlier start left: %w", err)
	}

	return nil
}

// engineCall runs one request on a connection of its own to the session's engine's
// control port, through the backend's browser dial (which reaches only a session proved
// unique and released), asking again while nothing listens there, within engineWait. A
// connection that cannot carry the engine's deadlines is refused.
func engineCall[T any](ctx context.Context, host provider.BrowserHost, name, session string,
	call func(net.Conn) (T, error),
) (T, error) {
	var zero T

	wait, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()

	for {
		stream, err := host.DialBrowser(wait, name, session, guestbrowser.ControlPort)
		if err == nil {
			return callOn(stream, call)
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

// callOn runs call on stream, which it closes.
func callOn[T any](stream io.ReadWriteCloser, call func(net.Conn) (T, error)) (T, error) {
	defer stream.Close()

	conn, ok := stream.(net.Conn)
	if !ok {
		var zero T

		return zero, errors.New("the guest's connection cannot carry the engine's deadlines")
	}

	return call(conn)
}
