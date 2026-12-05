package nodeplane

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/wirecert"
)

// A relay channel is one connection a node dials after it registers, on which the plane
// opens streams to the node's guests without a command for each (#511, ADR-040): a job's
// terminal, a workspace's terminal, a workspace's preview port. The node dials and the
// plane opens, so nothing on the node listens, and an open is the plane's asking, which
// the node answers only for an instance it holds. NEITHER END READS WHAT A STREAM CARRIES.

// channelWait bounds how long an open waits for a node that should have a channel and has
// not dialled it yet: one that registered a moment ago, or whose channel just dropped.
const channelWait = 5 * time.Second

// maxStreamsPerChannel bounds the streams one channel carries at once, which with the mux's
// window bounds what one node can make the plane hold.
const maxStreamsPerChannel = mux.DefaultMaxStreams

var (
	// ErrNoChannel says a node has no relay channel to open a stream on: one older than
	// VersionRelayChannel, which never dials one, or one that did not dial in time. It
	// says nothing about the guest.
	ErrNoChannel = errors.New("nodeplane: the node has no relay channel")
	// ErrChannelTooOld is ErrNoChannel for a node whose wire is older than the channel.
	ErrChannelTooOld = fmt.Errorf("%w: its wire is older than the relay channel", ErrNoChannel)
	// ErrChannelRevoked is ErrNoChannel for a channel whose certificate was revoked, or
	// has expired, since it was dialled: it is closed, and the node dials again with
	// whatever it holds.
	ErrChannelRevoked = fmt.Errorf("%w: its certificate has been revoked", ErrNoChannel)
	// errChannelExpired is ErrChannelRevoked for a certificate past its NotAfter: the
	// handshake checked it once, and a channel outlives the handshake.
	errChannelExpired = fmt.Errorf("%w, or has expired", ErrChannelRevoked)

	// The node's refusals of a stream, by its code (nodeapi.Stream*).
	ErrStreamNotFound     = errors.New("nodeplane: the node holds no such instance")
	ErrStreamNotPermitted = errors.New("nodeplane: the workspace does not permit that port")
	ErrStreamNoListener   = errors.New("nodeplane: nothing in the guest is serving on that port")
	// ErrStreamNotRunning is a workspace the node could not prove running yet: not a no,
	// and asked again later.
	ErrStreamNotRunning  = errors.New("nodeplane: the workspace could not be proved running yet")
	ErrStreamUnknownKind = errors.New("nodeplane: the node does not know that kind of stream")
	ErrStreamBusy        = errors.New("nodeplane: the node holds as many relay streams as it may")
	// ErrStreamUnavailable is could-not-tell: a node that could not reach the guest or
	// could not tell, a refusal whose code this plane does not know, and a channel whose
	// certificate could not be checked.
	ErrStreamUnavailable = errors.New("nodeplane: the guest could not be reached")
)

// refusalSentinels maps a node's code to what the plane answers. THE NODE'S REASON IS NOT
// SHOWN: a faulty or compromised node could put anything in it, and the code is the answer.
var refusalSentinels = map[string]error{
	nodeapi.StreamNotFound:     ErrStreamNotFound,
	nodeapi.StreamNotPermitted: ErrStreamNotPermitted,
	nodeapi.StreamNoListener:   ErrStreamNoListener,
	nodeapi.StreamNotRunning:   ErrStreamNotRunning,
	nodeapi.StreamUnknownKind:  ErrStreamUnknownKind,
	nodeapi.StreamUnavailable:  ErrStreamUnavailable,
	mux.RefuseBusy:             ErrStreamBusy,
}

// channelKey is one node's channel of one class.
type channelKey struct {
	node  string
	class nodeapi.ChannelClass
}

// admission says whether a channel may still be opened on: nil, ErrChannelRevoked for a
// certificate revoked since it was dialled, or any other error for could-not-tell.
type admission func(ctx context.Context) error

// channel is a node process's relay channel. dial is the process's own number for the
// dial that made it: one older than a dial already taken never replaces that dial's
// channel. open, when session is nil, starts the session once the book takes the channel,
// so a dial it refuses carries nothing.
type channel struct {
	incarnation string
	session     *mux.Session
	open        func() *mux.Session
	admit       admission
	dial        uint64
	// gone is closed when the registration the channel was taken under ends; nil never.
	gone <-chan struct{}
}

// channelBook is each node's channels, on a lock of its own: dispatch holds the plane's
// mutex, and a channel arriving must not wait behind it.
type channelBook struct {
	mu sync.Mutex
	// channels is the one each node's process opens on now.
	channels map[channelKey]*channel
	// changed is closed, and replaced, whenever a channel arrives.
	changed chan struct{}
	// closed refuses every channel after the plane stopped serving: a connection hijacked
	// while it stopped would otherwise outlive it.
	closed bool
	// opts bounds every session; zero in production.
	opts mux.Options
	// closing counts the channels taken out of the book and not yet closed, and askers the
	// channels' watchers and the certificate checks in progress, so a stopped plane
	// returns only once nothing it held still carries a stream or asks the ledger.
	closing sync.WaitGroup
	askers  sync.WaitGroup
	// claim records a dial as its process's newest taken, and answers the channel closed
	// when that registration ends, or nil for a dial not taken; a nil claim takes every
	// dial, and nothing ends its registration (a book without a plane, in tests).
	claim func(node, incarnation string, class nodeapi.ChannelClass, dial uint64) <-chan struct{}
	// leaving is every channel taken out of the book whose close has not returned, so a
	// registration can wait for its predecessor's whoever is closing it.
	leaving map[*channel]channelKey
	// upgrading is every connection hijacked for a channel and not yet a session, and
	// upgrades every channel handler running, so a stop can cut the one and wait for the
	// other: between the hijack and the install nothing else owns the connection.
	upgrading map[net.Conn]struct{}
	upgrades  sync.WaitGroup
}

// detachLocked takes c out of the book, as closing: the caller closes it with
// closeDetached once the book's lock is let go. Caller holds b.mu.
func (b *channelBook) detachLocked(key channelKey, c *channel) {
	if b.channels[key] == c {
		delete(b.channels, key)
	}

	if b.leaving == nil {
		b.leaving = map[*channel]channelKey{}
	}

	b.leaving[c] = key
	b.closing.Add(1)
}

// closeDetached closes a channel detachLocked took out, and marks it closed.
func (b *channelBook) closeDetached(c *channel) {
	_ = c.session.Close()

	b.mu.Lock()
	delete(b.leaving, c)
	b.mu.Unlock()

	b.closing.Done()
}

// registration is what the plane knows of a node's registered process now: its
// incarnation and negotiated wire, or false for a node not registered.
type registration func() (incarnation string, version int, ok bool)

// THE LOCK ORDER IS THE BOOK'S, THEN regMu: a registration is read under the book's lock,
// from the channels' own record (Plane.regs, under regMu, a leaf), so that whether a channel
// is the registered process's and what the book does about it are one decision. The book
// never takes the plane's mutex, which a registration holds across a ledger write, and
// nothing holding the plane's mutex takes the book's.

// install takes a channel a node process dialled, in place of any it had, and answers
// false when the plane has stopped serving or the process that dialled it is not the one
// registered now: a dial validated before a successor registered never displaces the
// successor's channel.
//
// THE CHANNEL IT REPLACES IS CLOSED, with every stream on it. A node process holds one
// channel and dials again only once that one has ended, and its streams with it, so the
// channel replaced is one the node has already let go and the plane has not yet heard
// end (a connection cut on the way), or a superseded process's. Neither is one a stream
// may go on through.
func (b *channelBook) install(ctx context.Context, key channelKey, c *channel, registered registration) bool {
	replaced, ok := b.take(ctx, key, c, registered)

	// CLOSED WITH THE BOOK'S LOCK LET GO: a close waits for its session's reader, and one
	// node's must not hold up every other node's opens and dials.
	if replaced != nil {
		b.closeDetached(replaced)
	}

	return ok
}

// take is install's decision, under the book's lock: whether the channel is taken, and the
// one it replaces, which the caller closes and then marks done in b.closing.
func (b *channelBook) take(ctx context.Context, key channelKey, c *channel, registered registration) (*channel,
	bool,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// A STOPPED PLANE ANSWERS BEFORE IT ASKS: reading the registration takes the plane's
	// mutex, which another node's registration may hold across a ledger write, and a stop
	// waiting for this handler must not wait for that.
	if b.closed {
		return nil, false
	}

	incarnation, version, ok := registered()
	if !ok || incarnation == "" || incarnation != c.incarnation || version < nodeapi.VersionRelayChannel {
		return nil, false
	}

	// A DIAL NO NEWER THAN ONE ALREADY TAKEN IS NOT TAKEN: it was stalled on the way, and
	// the node has since let it go and dialled again, or the later dial's channel would be
	// closed under the terminal on it. The record is on the node's, and goes with it.
	if b.claim != nil {
		c.gone = b.claim(key.node, c.incarnation, key.class, c.dial)
		if c.gone == nil {
			return nil, false
		}
	}

	// STARTED ONLY NOW THE DIAL IS TAKEN: mux.Open waits for nothing, and a refused dial
	// never sends a frame.
	if c.session == nil {
		c.session = c.open()
	}

	if b.channels == nil {
		b.channels = map[channelKey]*channel{}
	}

	replaced := b.channels[key]
	if replaced != nil {
		b.detachLocked(key, replaced)
	}

	b.channels[key] = c

	if b.changed != nil {
		close(b.changed)
	}

	b.changed = make(chan struct{})

	b.askers.Add(1)

	go b.watch(ctx, key, c)

	return replaced, true
}

// readmitEvery is how often a channel's certificate is asked about while nothing is
// opened on it: a revocation reaches the streams it carries within it.
const readmitEvery = 30 * time.Second

// watch forgets a channel once it ends, closes it when the registration it was taken under
// ends, and asks about its certificate every readmitEvery while it lives: one proved revoked is closed, with every stream on it.
// Could-not-tell closes nothing, as it opens nothing: the next open asks again and
// refuses. ctx is the channel's own, which outlives the request that dialled it.
func (b *channelBook) watch(ctx context.Context, key channelKey, c *channel) {
	defer b.askers.Done()

	tick := time.NewTicker(readmitEvery)
	defer tick.Stop()

	gone := c.gone

	for {
		select {
		case <-c.session.Done():
			b.forget(key, c)

			return
		case <-gone:
			// THE REGISTRATION THAT TOOK IT ENDED, the node forgotten or another process
			// registered: no stream goes on through a channel nothing registered stands
			// behind.
			gone = nil

			b.remove(key, c)
		case <-tick.C:
			if c.admit != nil {
				b.readmit(ctx, key, c)
			}
		}
	}
}

// readmit asks about c's certificate once and closes c if it is proved revoked.
func (b *channelBook) readmit(ctx context.Context, key channelKey, c *channel) {
	asking, cancel := context.WithTimeout(ctx, readmitEvery)
	defer cancel()

	if errors.Is(askWhileOpen(asking, c), ErrChannelRevoked) {
		b.remove(key, c)
	}
}

// askWhileOpen asks about c's certificate under ctx, ended early if c closes or the
// registration it was taken under ends: no check goes on asking the ledger about a channel
// that has gone, or holds up the close of one whose registration has.
func askWhileOpen(ctx context.Context, c *channel) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-c.session.Done():
			cancel()
		case <-c.gone:
			cancel()
		case <-ctx.Done():
		}
	}()

	return c.admit(ctx)
}

// registrationEnded says the registration c was taken under has ended, whatever a
// registration of the same process since says: a channel is never chosen again for it.
func (c *channel) registrationEnded() bool {
	select {
	case <-c.gone:
		return true
	default:
		return false
	}
}

// asking counts a certificate check of c an open makes, which a stop waits for, and
// answers errStopping instead once the plane has stopped. The caller calls the answered
// done when the check has returned.
func (b *channelBook) asking() (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil, errStopping
	}

	b.askers.Add(1)

	return b.askers.Done, nil
}

// forget drops a channel that ended, if the book still holds it.
func (b *channelBook) forget(key channelKey, c *channel) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.channels[key] == c {
		delete(b.channels, key)
	}
}

// dropSuperseded closes every channel of node that may no longer be opened on, its process
// not the one registered now or its wire below the channel's, and returns once each has
// closed, whoever is closing it: a registration that returned has no predecessor's stream
// still running.
func (b *channelBook) dropSuperseded(node string, registered registration) {
	b.mu.Lock()

	// A STOPPED BOOK HAS TAKEN EVERY CHANNEL OUT ALREADY: the registration waits for its
	// node's to close, and reads nothing that takes the plane's mutex under the book's.
	if b.closed {
		var closing []*channel

		for c, key := range b.leaving {
			if key.node == node {
				closing = append(closing, c)
			}
		}
		b.mu.Unlock()

		for _, c := range closing {
			<-c.session.Done()
		}

		return
	}

	incarnation, version, ok := registered()
	ineligible := func(c *channel) bool {
		return !ok || c.incarnation != incarnation || version < nodeapi.VersionRelayChannel || c.registrationEnded()
	}

	var stale, closing []*channel

	for key, c := range b.channels {
		if key.node == node && ineligible(c) {
			b.detachLocked(key, c)
			stale = append(stale, c)
		}
	}

	for c, key := range b.leaving {
		if key.node == node && ineligible(c) && !containsChannel(stale, c) {
			closing = append(closing, c)
		}
	}

	// THE WAITERS READ THE REGISTRATION AGAIN: one that no longer has a channel to wait
	// for, a successor below the channel's wire among them, hears so now rather than at
	// the end of its wait.
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
	b.mu.Unlock()

	for _, c := range stale {
		b.closeDetached(c)
	}

	for _, c := range closing {
		<-c.session.Done()
	}
}

// containsChannel says cs holds c.
func containsChannel(cs []*channel, c *channel) bool {
	for _, x := range cs {
		if x == c {
			return true
		}
	}

	return false
}

// errStopping is the book's answer once the plane has stopped serving.
var errStopping = fmt.Errorf("%w: the control plane is stopping", ErrNoChannel)

// current is the channel the node's registered process dialled, waiting up to channelWait
// for one. The registration is read on every pass and under the book's lock, so an open
// that began before the node registered again finds the new process's channel and never
// takes it for a stale one. Only a channel whose process is not the registered one is
// closed when found.
func (b *channelBook) current(ctx context.Context, key channelKey, registered registration) (*channel, error) {
	wait := time.NewTimer(channelWait)
	defer wait.Stop()

	for {
		b.mu.Lock()

		if b.closed {
			b.mu.Unlock()

			return nil, errStopping
		}

		incarnation, version, ok := registered()

		switch {
		case !ok:
			b.mu.Unlock()

			return nil, fmt.Errorf("%w: node %s is not registered", ErrNoNode, key.node)
		case version < nodeapi.VersionRelayChannel:
			b.mu.Unlock()

			return nil, ErrChannelTooOld
		}

		c := b.channels[key]

		if c != nil && c.incarnation != incarnation {
			// A PROCESS THAT IS NOT THE REGISTERED ONE reaches only what it held, and a
			// stream is not one: its channel is closed, since nothing will be opened on it,
			// and a registration still running waits for the close.
			b.detachLocked(key, c)

			go b.closeDetached(c)

			c = nil
		}

		if c != nil && c.session.Err() == nil && !c.registrationEnded() {
			b.mu.Unlock()

			return c, nil
		}

		if b.changed == nil {
			b.changed = make(chan struct{})
		}

		changed := b.changed
		b.mu.Unlock()

		select {
		case <-changed:
		case <-wait.C:
			return nil, fmt.Errorf("%w: none was dialled within %s", ErrNoChannel, channelWait)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// stillCurrent says c is still the channel of the node's registered process, read again
// after anything that let the book's lock go.
func (b *channelBook) stillCurrent(key channelKey, c *channel, registered registration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	// A STOPPED BOOK ANSWERS BEFORE IT ASKS, as take does.
	if b.closed {
		return false
	}

	incarnation, version, ok := registered()

	return ok && version >= nodeapi.VersionRelayChannel && incarnation == c.incarnation &&
		b.channels[key] == c && c.session.Err() == nil && !c.registrationEnded()
}

// closeAll ends every channel and refuses any that arrives after, for a plane that stops
// serving.
func (b *channelBook) closeAll() { b.end(true) }

// end ends every channel. With stopping it refuses any that arrives after, wakes every
// open waiting for one, which then hears that the plane is stopping rather than waiting
// out its bound, and returns only once every channel taken out of the book is closed too.
func (b *channelBook) end(stopping bool) {
	b.mu.Lock()
	b.closed = b.closed || stopping

	// COUNTED BEFORE THE LOCK IS LET GO, one by one, so a second stop finds them closing.
	taken := make([]*channel, 0, len(b.channels))
	for key, c := range b.channels {
		b.detachLocked(key, c)
		taken = append(taken, c)
	}

	// A CONNECTION BETWEEN ITS HIJACK AND ITS INSTALL IS CUT, which ends its upgrade; its
	// handler then finds the plane stopped and installs nothing.
	var cut []net.Conn

	if stopping {
		for conn := range b.upgrading {
			cut = append(cut, conn)
		}
	}

	if stopping && b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
	b.mu.Unlock()

	for _, conn := range cut {
		_ = conn.Close()
	}

	for _, c := range taken {
		b.closeDetached(c)
	}

	if stopping {
		b.upgrades.Wait()
		b.closing.Wait()
		b.askers.Wait()
	}
}

// beginUpgrade counts a channel handler about to hijack its connection, which a stop
// waits for, and says false once the plane has stopped. The caller calls upgrades.Done
// when the handler returns.
func (b *channelBook) beginUpgrade() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return false
	}

	b.upgrades.Add(1)

	return true
}

// holdUpgrading records conn as hijacked and not yet a session, which a stop cuts, and
// says false, the caller closing it, once the plane has stopped.
func (b *channelBook) holdUpgrading(conn net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return false
	}

	if b.upgrading == nil {
		b.upgrading = map[net.Conn]struct{}{}
	}

	b.upgrading[conn] = struct{}{}

	return true
}

// doneUpgrading forgets conn as upgrading, once it is a session or has failed.
func (b *channelBook) doneUpgrading(conn net.Conn) {
	b.mu.Lock()
	delete(b.upgrading, conn)
	b.mu.Unlock()
}

// remove closes and drops a node's channel that may no longer be opened on.
func (b *channelBook) remove(key channelKey, c *channel) {
	b.mu.Lock()
	held := b.channels[key] == c

	// COUNTED WHILE IT IS CLOSED, as a replaced channel is: a stop between the forget and
	// the close waits for it, and so does a registration.
	if held {
		b.detachLocked(key, c)
	}
	b.mu.Unlock()

	if held {
		b.closeDetached(c)

		return
	}

	_ = c.session.Close()
}

// CloseChannels ends every relay channel and every stream on them, and refuses any dialled
// after, for a control plane that is stopping: the nodes dial again wherever the controller
// is next.
func (p *Plane) CloseChannels() { p.channels.closeAll() }

// DropChannelsForTest ends every relay channel as a dropped connection would, and goes on
// taking the ones the nodes dial again.
//
// Exported for tests only: a dropped connection is what a node's redial answers, and a
// test cannot cut one from outside.
func (p *Plane) DropChannelsForTest() { p.channels.end(false) }

// registeredFor is the node's registered process, as the relay channels read it: under
// regMu, a leaf, never under the plane's mutex, which may be held across a ledger write.
func (p *Plane) registeredFor(nodeName string) (string, int, bool) {
	p.regMu.Lock()
	defer p.regMu.Unlock()

	r, ok := p.regs[nodeName]
	if !ok || r.forgotten {
		return "", 0, false
	}

	return r.incarnation, r.version, true
}

// registrationOf is a node's registration as the book reads it.
func (p *Plane) registrationOf(nodeName string) registration {
	return func() (string, int, bool) { return p.registeredFor(nodeName) }
}

// openAttempts bounds how often an open chooses its channel again because the node
// registered again while its certificate was asked about.
const openAttempts = 3

// OpenNodeStream opens a relay stream to what open names on a node's guest, on the
// channel its registered process dialled. ErrNoNode and ErrNoChannel say nothing about the
// guest; a refusal is the node's, by its sentinel, and could-not-tell is
// ErrStreamUnavailable. The caller closes the stream.
func (p *Plane) OpenNodeStream(ctx context.Context, nodeName string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	_, version, known := p.registeredFor(nodeName)

	switch {
	case !known:
		return nil, fmt.Errorf("%w: node %s is not registered", ErrNoNode, nodeName)
	case version < nodeapi.VersionRelayChannel:
		return nil, fmt.Errorf("node %s: %w", nodeName, ErrChannelTooOld)
	case workspaceStream(open.Kind) && version < minStreamWire(open.Kind):
		return nil, fmt.Errorf("node %s: %w: a %s stream goes only to a process at wire %d", nodeName,
			ErrChannelTooOld, open.Kind, minStreamWire(open.Kind))
	}

	payload, err := json.Marshal(open)
	if err != nil {
		return nil, fmt.Errorf("nodeplane: encode a stream's open: %w", err)
	}

	// THE LIVE VIEW ON THE BULK CHANNEL, so a screencast never sits in front of a
	// keystroke on the interactive one.
	key := channelKey{node: nodeName, class: nodeapi.StreamClass(open.Kind)}
	registered := p.registrationOf(nodeName)

	c, err := p.admittedChannel(ctx, key, registered)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", nodeName, err)
	}

	// A WORKSPACE'S STREAM ONLY TO A PROCESS THAT PROVES ITS FORKS (VersionRestoreBarrier),
	// asked of the process whose channel was chosen, which may have registered since the
	// version above was read: an older one reaches a fork whether or not it was proved.
	if workspaceStream(open.Kind) {
		incarnation, now, known := p.registeredFor(nodeName)
		switch {
		case !known || incarnation != c.incarnation:
			// COULD-NOT-TELL, never a no: the process registered again since its channel
			// was chosen, and the open is asked again.
			return nil, fmt.Errorf("node %s: %w: it registered again while its stream was opened", nodeName,
				ErrStreamUnavailable)
		case now < minStreamWire(open.Kind):
			return nil, fmt.Errorf("node %s: %w: a %s stream goes only to a process at wire %d", nodeName,
				ErrChannelTooOld, open.Kind, minStreamWire(open.Kind))
		}
	}

	stream, err := c.session.Open(ctx, payload)
	refused, isRefusal := errors.AsType[*mux.Refusal](err)

	switch {
	case isRefusal:
		return nil, refusedBy(nodeName, refused)
	case errors.Is(err, mux.ErrTooManyStreams):
		return nil, fmt.Errorf("node %s: %w", nodeName, ErrStreamBusy)
	case errors.Is(err, mux.ErrClosed), errors.Is(err, mux.ErrDead), errors.Is(err, mux.ErrProtocol):
		return nil, fmt.Errorf("node %s: %w: %w", nodeName, ErrNoChannel, err)
	case isReset(err), errors.Is(err, io.EOF):
		// THE NODE ENDED THE STREAM BEFORE ANSWERING IT: could-not-tell, never a no.
		return nil, fmt.Errorf("node %s: %w: %w", nodeName, ErrStreamUnavailable, err)
	case err != nil:
		return nil, fmt.Errorf("node %s: %w", nodeName, err)
	}

	return stream, nil
}

// workspaceStream says kind reaches a restored fork's guest, a workspace's or a browser
// session's, which only a process that proves its forks unique may be asked
// (VersionRestoreBarrier), re-read for the process whose channel was chosen.
func workspaceStream(kind nodeapi.StreamKind) bool {
	return kind == nodeapi.StreamWorkspaceTerminal || kind == nodeapi.StreamWorkspacePort ||
		kind == nodeapi.StreamWorkspaceCheckout || kind == nodeapi.StreamWorkspaceAgent || agentStartStream(kind) ||
		nodeapi.BrowserStream(kind) || kind == nodeapi.StreamBrowserProfile
}

// agentStartStream says kind is an owner's start of a workspace's agent (#1462).
func agentStartStream(kind nodeapi.StreamKind) bool {
	return kind == nodeapi.StreamWorkspaceAgentStart || kind == nodeapi.StreamWorkspaceAgentRestart
}

// minStreamWire is the oldest wire a stream of kind is opened on: a workspace's checkout
// only on one that reads it (VersionWorkspaceCheckout, #1039), its agent's state only on one
// that asks it (VersionAgentState, #1324), its owner's start of its agent only on one that asks
// it (VersionAgentStart, #1462), a browser context's profile
// only on one that carries contexts (VersionBrowserContexts), a browser session's only on
// one that knows them (VersionBrowserSessions, above the barrier's), a workspace's on one
// that proves its forks (VersionRestoreBarrier).
func minStreamWire(kind nodeapi.StreamKind) int {
	switch {
	case kind == nodeapi.StreamWorkspaceCheckout:
		return nodeapi.VersionWorkspaceCheckout
	case kind == nodeapi.StreamWorkspaceAgent:
		return nodeapi.VersionAgentState
	case agentStartStream(kind):
		return nodeapi.VersionAgentStart
	case kind == nodeapi.StreamBrowserProfile:
		return nodeapi.VersionBrowserContexts
	case nodeapi.BrowserStream(kind):
		return nodeapi.VersionBrowserSessions
	default:
		return nodeapi.VersionRestoreBarrier
	}
}

// isReset says err is the stream's reset by the node.
func isReset(err error) bool {
	reset, ok := errors.AsType[*mux.ResetError](err)

	return ok && reset != nil
}

// admittedChannel is the registered process's channel, its certificate asked about. THE
// CERTIFICATE IS ASKED ABOUT AT EVERY OPEN, as every request on the wire is: a channel
// outlives the request that dialled it, and a revocation must reach it. The asking reads
// the ledger with no lock held, so the channel is checked again after it: a node that
// registered again meanwhile has its new process's channel chosen instead, and an open
// never reaches a superseded process because its certificate check was slow.
func (p *Plane) admittedChannel(ctx context.Context, key channelKey, registered registration) (*channel, error) {
	for range openAttempts {
		c, err := p.channels.current(ctx, key, registered)
		if err != nil {
			return nil, err
		}

		done, err := p.channels.asking()
		if err != nil {
			return nil, err
		}

		admitted := askWhileOpen(ctx, c)

		done()

		current := p.channels.stillCurrent(key, c, registered)

		// A CHANNEL PROVED REVOKED IS CLOSED, whichever process it belonged to.
		if errors.Is(admitted, ErrChannelRevoked) {
			p.channels.remove(key, c)
		}

		// WHAT WAS ASKED ABOUT A CHANNEL DISPLACED MEANWHILE IS NOT THE ANSWER: the channel
		// of the process registered now is chosen and asked about instead.
		if !current {
			continue
		}

		switch {
		case errors.Is(admitted, ErrChannelRevoked):
			return nil, admitted
		case admitted != nil:
			return nil, fmt.Errorf("%w: %w", ErrStreamUnavailable, admitted)
		}

		return c, nil
	}

	return nil, fmt.Errorf("%w: the node registered again while its channel was being admitted", ErrNoChannel)
}

// refusedBy is a node's refusal as the plane answers it: by its code's sentinel, a code
// this plane does not know as could-not-tell rather than any particular no, and nothing of
// the reason the node wrote.
func refusedBy(nodeName string, refused *mux.Refusal) error {
	sentinel, ok := refusalSentinels[refused.Code]
	if !ok {
		sentinel = ErrStreamUnavailable
	}

	return fmt.Errorf("node %s: %w", nodeName, sentinel)
}

// channel takes a relay channel a node dialled. AUTHENTICATED BEFORE IT IS TAKEN: the
// wire's guard has named the node and fenced a superseded process, and the channel is
// taken only from the process registered now, at a wire that dials one. Nothing a stream
// on it carries is read here.
func (h *handler) channel(w http.ResponseWriter, r *http.Request) {
	class := nodeapi.ChannelClass(r.PathValue("class"))
	if !class.Valid() {
		writeErr(w, http.StatusNotFound, "", "no such channel class")

		return
	}

	if r.Header.Get("Upgrade") != nodeapi.ChannelProtocol {
		writeErr(w, http.StatusBadRequest, "", "a relay channel upgrades to "+nodeapi.ChannelProtocol)

		return
	}

	node := r.PathValue("node")
	claimed := r.Header.Get(nodeapi.HeaderIncarnation)

	// THE REGISTERED PROCESS ITSELF, not merely one the guard did not fence: the guard
	// admits a request from a node no process is registered for, and one that claims no
	// incarnation while none is recorded, and neither is a process a stream may reach.
	incarnation, version, known := h.plane.registeredFor(node)
	if !known || incarnation == "" || incarnation != claimed || version < nodeapi.VersionRelayChannel {
		writeErr(w, http.StatusConflict, nodeapi.CodeSuperseded,
			"only the node process registered now, at a wire with a relay channel, may dial one")

		return
	}

	dial, err := strconv.ParseUint(r.Header.Get(nodeapi.HeaderChannelDial), 10, 64)
	if err != nil || dial == 0 {
		writeErr(w, http.StatusBadRequest, "", "a relay channel's dial carries its process's number for it")

		return
	}

	admit := h.channelAdmission(r, node)
	book := &h.plane.channels

	// A STOP WAITS FOR THIS HANDLER, and cuts its connection between the hijack and the
	// install, when nothing else owns it.
	if !book.beginUpgrade() {
		writeErr(w, http.StatusServiceUnavailable, "", "the control plane is stopping")

		return
	}
	defer book.upgrades.Done()

	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "", "this connection cannot carry a relay channel")

		return
	}

	if !book.holdUpgrading(conn) {
		_ = conn.Close()

		return
	}

	stream, err := upgraded(conn, rw, nodeapi.ChannelProtocol)

	book.doneUpgrading(conn)

	if err != nil {
		_ = conn.Close()

		return
	}

	opts := h.plane.channels.opts
	if opts.MaxStreams == 0 {
		opts.MaxStreams = maxStreamsPerChannel
	}

	// THE CHANNEL OUTLIVES ITS REQUEST, which ends when this handler returns: it ends with
	// its connection, when the plane closes it, or when the plane stops serving.
	//
	// INSTALLED ONLY IF THE PROCESS IS STILL THE REGISTERED ONE, judged again under the
	// book's lock: a successor that registered while this connection was upgraded keeps its
	// channel, and this one is closed.
	//
	// ITS SESSION STARTS ONLY ONCE IT IS TAKEN, so a dial the book refuses, one the node
	// gave up on among them, is closed having carried nothing.
	life := context.WithoutCancel(r.Context())
	c := &channel{incarnation: claimed, admit: admit, dial: dial,
		open: func() *mux.Session { return mux.Open(life, stream, opts) }}

	if !h.plane.channels.install(life, channelKey{node: node, class: class}, c, h.plane.registrationOf(node)) {
		if c.session != nil {
			_ = c.session.Close()
		} else {
			_ = stream.Close()
		}
	}
}

// channelAdmission is how a channel's certificate is asked about at each open, as the
// guard asks at each request. A wire without certificates admits; a revocation list that
// cannot be read is could-not-tell.
func (h *handler) channelAdmission(r *http.Request, node string) admission {
	if !h.requireCert || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return func(context.Context) error { return nil }
	}

	leaf := r.TLS.PeerCertificates[0]

	return certificateAdmission(node, leaf, h.revocations, time.Now)
}

// certificateAdmission asks about leaf at each open and every readmitEvery: past its
// NotAfter, or revoked, the channel is closed; a revocation list that cannot be read is
// could-not-tell. With no revocation list, only the expiry is asked about.
func certificateAdmission(node string, leaf *x509.Certificate, revocations Revocations,
	now func() time.Time,
) admission {
	serial := wirecert.Serial(leaf)
	issued := leaf.NotBefore.Add(wirecert.ClockSkew)
	expires := leaf.NotAfter

	return func(ctx context.Context) error {
		if now().After(expires) {
			return errChannelExpired
		}

		if revocations == nil {
			return nil
		}

		revoked, err := revocations.CertRevokedFor(ctx, node, serial, issued)

		// THE EXPIRY AGAIN, after the lookup: a certificate that expired while it was asked
		// about is expired, whatever the list answered, an error included.
		if now().After(expires) {
			return errChannelExpired
		}

		switch {
		case err != nil:
			return fmt.Errorf("could not check whether the channel's certificate has been revoked: %w", err)
		case revoked:
			return ErrChannelRevoked
		default:
			return nil
		}
	}
}
