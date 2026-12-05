// Package nodeplane is the control plane's half of the node wire.
//
// It holds what the server knows about each registered node, hands out commands
// to nodes that are long-polling for them, and collects the results. The
// Runner it exposes is the same dispatch.Runner the in-process path implements, so
// the listener cannot tell whether the compute it is driving is a goroutine away
// or a continent away.
package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// ErrNoNode means no registered node can run a lease.
//
// Distinct from a launch failure: nothing was attempted, nothing is running, and
// the caller may release the lease without ambiguity. That certainty is the
// whole reason it is its own error.
var ErrNoNode = errors.New("nodeplane: no registered node can run this lease")

// ErrUnregistered means the node making a request is not known.
var ErrUnregistered = errors.New("nodeplane: node is not registered")

// ErrRefused means a registration was understood and rejected on its merits.
//
// PERMANENT, which is the distinction that matters: a node told this stops rather
// than retrying, so it must never carry a failure that could heal. A version
// mismatch and a foreign deployment qualify; a ledger that could not write the node
// row does not — that is an outage.
var ErrRefused = errors.New("nodeplane: registration refused")

// ErrTakeCustody answers a result for a launch the plane stopped waiting for.
//
// THE REPORT IS NOT REJECTED, IT IS REDIRECTED. The node did the work and told the
// truth, just later than the command timeout — by which point the plane had told the
// listener the lease was the node's. Answering 204 would leave the container running
// under a lease NOBODY renews, and the reaper resells that capacity a TTL later.
var ErrTakeCustody = errors.New("nodeplane: this launch's lease is now the node's to hold")

// defaultCommandTimeout bounds how long a launch waits for a node to answer.
//
// It is NOT a statement that nothing started. A command already handed to a node
// may be executing while this expires, so the caller is told the outcome is
// unknown and the lease is kept — see Runner.Launch.
const defaultCommandTimeout = 10 * time.Minute

// custodyClaimWindow is how long after a plane's first registration a completion's
// destroy is held back from a process that holds a lease only by adoption and has not
// reported it. A superseded process running that compute may not have reached this plane
// yet, and its claim comes every 10 s; the process asked here would answer truthfully
// that it has nothing to remove, and the lease would be released under the guest.
//
// IT HOLDS A DESTROY BACK AND AUTHORISES NOTHING: past it the answer is what it always
// was, and the completion is retried on its own pacing.
const custodyClaimWindow = 30 * time.Second

// defaultPollTimeout bounds a command long-poll.
//
// Short enough that a node notices a dead connection promptly, long enough that
// an idle fleet is not generating constant traffic. The node is told this value
// at registration rather than choosing it, so both sides agree on when silence
// means "nothing to do".
const defaultPollTimeout = 50 * time.Second

// Plane tracks nodes and routes commands to them.
type Plane struct {
	// memory is each guarded node's newest memory reading (#754), which the
	// allocator asks through MemoryReading.
	memory memoryReadings

	// claims is what the plane last wrote of each node's upgrade claim (#1256).
	claims upgradeClaims
	// owners records which incarnation was given the launch for each lease.
	//
	// A SUPERSEDED PROCESS MAY MAINTAIN WHAT IT HOLDS AND NOTHING ELSE. Routing by node
	// name alone lets a superseded host release the current one's leases — same name,
	// same certificate — returning capacity while a container runs.
	//
	// HELD ON THE PLANE, NOT THE NODE RECORD, which expires: a draining process outlives
	// its replacement by design, so ownership tied to liveness would vanish exactly when
	// the drain still needed to renew.
	owners map[string]leaseOwner
	// withdrawnLaunches is the leases whose launch was withdrawn before it was
	// queued (withdrawQueuedLaunch), until the listener forgets it.
	withdrawnLaunches map[string]struct{}
	// ownerSeq counts the ownership records launches have made, in the order
	// they were delivered (leaseOwner.seq).
	ownerSeq uint64
	// withdrawn names, per node, the incarnations that withdrew: processes that
	// said they will never poll again. adoptOwnershipLocked hands what one of them
	// owned to the node's next process when that process's inventory holds it.
	withdrawn map[string]map[string]bool

	log  *slog.Logger
	now  func() time.Time
	ttl  time.Duration
	poll time.Duration
	// commandTimeout bounds a caller's wait, NOT the node's work. Expiring it
	// says the outcome is unknown, never that nothing happened.
	commandTimeout time.Duration

	// firstRegistered is when this plane first accepted a registration, from which
	// custodyClaimWindow runs. Guarded by mu.
	firstRegistered time.Time

	mu    sync.Mutex
	nodes map[string]*node
	// registering counts registrations that have begun for each node but have
	// not installed their ledger epoch and inventory yet. Beginning one clears
	// prior absence evidence before it waits for an earlier registration, reads
	// the store or writes an epoch.
	registering        map[string]int
	activeRegistration map[string]uint64
	registrationGuards map[string]*sync.Mutex
	nextRegistration   uint64
	// afterRegisterNodeForTest stages the otherwise unobservable gap between a
	// durable registration and its in-memory install. Production leaves it nil.
	afterRegisterNodeForTest func(context.Context, string, int64)
	// afterAuthorizeForTest runs after the wire has authorized a lease request
	// and before it consults the ledger, so a test can stand in that window.
	afterAuthorizeForTest func(node, leaseID string)

	registrar Registrar
	// barriers is the durable half of a compute barrier, or nil for a plane that
	// is not asked to prove anything.
	barriers BarrierStore
	// barrierPace replaces the loop's own waits between rounds when set.
	barrierPace time.Duration
	// poolMu guards what the pool clearance loop knows of each release's asks: when each
	// order's node was last asked (poolAskedAt) and which asks are still out
	// (poolInFlight). Each ask runs on its own, joined through poolAsks, so a node slow
	// to answer holds up only its own release.
	poolMu       sync.Mutex
	poolAskedAt  map[string]time.Time
	poolInFlight map[string]bool
	poolAsks     sync.WaitGroup

	// deployment is the identity this control plane belongs to. A node carrying a
	// different one is refused: it would label its compute with an identity this
	// installation does not recognise, and the orphan sweeper would then find
	// containers it cannot attribute.
	deployment string

	// sites are the places this deployment declares and the storage authority
	// each one uses, or empty for a deployment that has not needed the distinction.
	// See WithSites.
	sites map[string]config.SiteStoreKind

	// tiers is the deployment's catalogue and the ONE authority on what a tier
	// is. The wire checks a JIT request against it, and a launch carries the
	// shape a node needs so that no node keeps a copy of its own.
	tiers map[string]config.Tier
	// imagesAccept is the deployment's images.accept, which a registration's
	// answer carries to the node from VersionImageAcceptance.
	imagesAccept []string
	// sshAttach is where a triggering user reaches a job's VM over SSH, which a launch
	// on a tier that lets them carries to the job's log; nil with no gateway.
	sshAttach *nodeapi.SSHAttachSpec
	// homes is the deployment's credential homes backend (WithHomes), "" for none.
	homes string
	// requireOwnAddress holds a workspace's start, a browser session's and a golden build's to a
	// process that said it refuses its own public address (WithOwnAddressRequired, #1437, #1511).
	requireOwnAddress bool
	// browserSites are the sites a browser session's start is delivered at (WithBrowserSites),
	// nil for every site.
	browserSites []string
	// logIndexID names the index of job logs this control plane holds, empty for none.
	logIndexID string
	// streams are the connections nodes below VersionRelayChannel dial back on command.
	streams streamBook
	// channels are the relay channels nodes dial after they register (VersionRelayChannel).
	channels channelBook
	// regMu guards regs, each node's registration as the relay channels read it.
	regMu sync.Mutex
	regs  map[string]*registered
	// macOSLimit is the macOS guests the deployment places on a named node, which a
	// registration's answer carries; nil answers none, as a plane in a test does.
	macOSLimit func(node string) int

	// lateResults holds the tombstones of nodes whose record is gone — withdrawn
	// or expired — so a result that was already on the wire when the node left
	// is still recognised. Guarded by mu.
	//
	// FORGETTING A NODE DELETES ITS RECORD AND THE TOMBSTONES LIVE ON IT. A node
	// reports before it withdraws, but a report cut on the client side by the
	// stop signal can still be inside the handler when the withdrawal lands; and
	// a destroy that timed out leaves nothing in flight, so the node can be
	// expired by silence before its late answer arrives. A late SUCCESSFUL
	// destroy is the only proof that compute is gone, and discarding it leaves
	// the ownership record alive after the process exits — the failure
	// re-registration keeps tombstones for. ONE BOUND FOR THE WHOLE STORE,
	// maxAbandoned entries with the oldest evicted, because a bound per node is
	// no bound at all across a long-lived control plane replacing hosts. The next
	// registration under a name adopts its entries.
	lateResults map[lateResult]abandonedCmd

	// pendingGone holds hosts the plane has forgotten but the ledger has not been told
	// about. Guarded by mu.
	//
	// A QUEUE RATHER THAN A RETURN VALUE, because expiry happens in places that cannot
	// write to a database: callers reach it incidentally while holding the mutex, so
	// handing them the fact means they drop it — and a node deleted from the map can
	// never be rediscovered, so the ledger would believe in it forever. A failed write
	// goes back on the queue.
	pendingGone []goneNode
}

type registrationIntent struct {
	generation uint64
	guard      *sync.Mutex
}

func (p *Plane) beginRegistration(node string) registrationIntent {
	p.mu.Lock()
	if p.registrationGuards == nil {
		p.registrationGuards = make(map[string]*sync.Mutex)
	}
	guard := p.registrationGuards[node]
	if guard == nil {
		guard = &sync.Mutex{}
		p.registrationGuards[node] = guard
	}
	if p.registering == nil {
		p.registering = make(map[string]int)
	}
	p.registering[node]++
	if n := p.nodes[node]; n != nil {
		n.inventoryKnown = false
		n.inventory = nil
	}
	p.mu.Unlock()

	// ONE NODE'S REGISTRATIONS COMMIT IN ONE ORDER. The guard is held across the
	// ownership read, allocator epoch and plane install, so its database row and
	// in-memory process cannot describe different registrations.
	// Guards are per node: a slow host never stalls command traffic or another
	// host's registration.
	guard.Lock()

	p.mu.Lock()
	p.nextRegistration++
	generation := p.nextRegistration
	if p.activeRegistration == nil {
		p.activeRegistration = make(map[string]uint64)
	}
	p.activeRegistration[node] = generation
	p.mu.Unlock()

	return registrationIntent{generation: generation, guard: guard}
}

func (p *Plane) finishRegistration(node string, intent registrationIntent) {
	p.mu.Lock()
	if p.activeRegistration[node] == intent.generation {
		delete(p.activeRegistration, node)
	}
	if p.registering[node] <= 1 {
		delete(p.registering, node)
	} else {
		p.registering[node]--
	}
	p.mu.Unlock()
	intent.guard.Unlock()
}

// node is one registered compute host.
type node struct {
	name string
	// incarnation is the node PROCESS currently registered under this name.
	//
	// The name is configuration and a certificate can be copied, so the name
	// alone cannot say whether a second registration is the same host restarting
	// or a different host arriving. This can: a restart brings a new value and
	// the old process is gone, while a duplicate brings a new value and the old
	// process keeps talking. Only the second produces requests carrying an
	// incarnation that is no longer current, and those are refused.
	incarnation string
	provider    config.ProviderKind
	guestOS     []config.GuestOS
	// wireVersion is the version registration settled on with this incarnation.
	//
	// KEPT HERE NOW THAT DISPATCH DECIDES FROM IT. It used to be deliberately
	// absent — the ledger is what `billet status` reads, and this map is not
	// visible from another process — but the compute barrier must not send an
	// inventory command to a host whose wire has none, and that choice is made
	// here, while the queue is held.
	wireVersion int
	// forks is whether this registration said it forks a workspace (or suspends one, which
	// forks too): a view, a release or a fork goes only to a process that said it.
	forks bool
	// site is where its newest registration said the machine is, "" for none.
	site string
	// ownAddress is what its newest registration said of refusing its own public address
	// (#1437), as negotiatedWorkspaces reads it: under the deployment's requirement a
	// workspace's start, a browser session's and a golden build's go only to a process that
	// said yes (#1511).
	ownAddress string
	// homes are the homes backends this registration listed, none below VersionHomes:
	// a home and its credential go only to a process that said it attaches its backend.
	homes []string
	// architectures is what this registration reported its provider launches,
	// none below VersionArchitectures. Dispatch and delivery hold a launch of a
	// tier naming an architecture to it: placement chose the node from the ledger
	// at escrow, and the host may have re-registered since (ADR-022).
	architectures []config.Arch
	lastSeen      time.Time
	// inventoryKnown says this incarnation supplied the complete provider inventory
	// in inventory. The set is evidence about one lease only by membership, never
	// merely because some inventory exists.
	inventoryKnown bool
	inventory      map[string]bool

	// ledgerEpoch is the fencing token the ledger gave this registration.
	//
	// Carried so expiry can say WHICH incarnation it is giving up on. Without it
	// a "this node is gone" written after the host has already come back would
	// mark the live one dead — registration commits to the ledger before taking
	// this mutex, so that ordering is reachable rather than theoretical.
	ledgerEpoch int64

	// queue holds commands not yet handed to the node.
	queue []*pending
	// inflight holds commands handed over but not yet answered, by command id.
	//
	// Kept SEPARATE from the queue so a redelivery is a deliberate act rather
	// than an accident of leaving things on a list. A command moves back only if
	// the node reconnects and asks for it again.
	inflight map[string]*pending

	// abandoned holds launches the plane stopped waiting for, by command id, with
	// the moment it gave up.
	//
	// A TOMBSTONE, and what it records is the lease changing hands. Abandoning a
	// delivered launch tells the listener the node has custody; if that launch
	// then succeeds and reports, this is the only thing left that can tell the
	// node it owns what it started.
	abandoned map[string]abandonedCmd

	// waiting is signalled when a command arrives for a node that is polling.
	waiting chan struct{}

	// waiters counts pollers parked on this node, so a test can synchronise on a
	// poll that is genuinely blocked rather than on a sleep.
	waiters int
}

// lateResult keys a tombstone that has outlived its node record.
type lateResult struct {
	node string
	id   string
}

// abandonedCmd is a command the plane stopped waiting for.
//
// The KIND and the REQUEST matter, not just the fact. A late launch result hands
// the node custody; a late DESTROY result is the opposite — it is the only proof
// that compute is gone, and discarding it left the plane reporting custody
// forever for a container that no longer existed.
type abandonedCmd struct {
	kind nodeapi.CommandKind
	// incarnation is the process that TOOK the command, without which a late result
	// cannot be attributed.
	//
	// A destroy answered by a process that is not the owner proves nothing about the
	// owner's container: A owns a running container, B supersedes A and takes a
	// destroy, truthfully finds nothing, and C supersedes B before B reports. B's late
	// success would end A's ownership, and the next completion would accept a no-op
	// destroy and release capacity while A's container still runs.
	incarnation string
	requestID   int64
	at          time.Time
	// ownersBefore is pending.ownersBefore, for a late destroy's answer.
	ownersBefore uint64
	// leaseID is a launch's lease, for a late failure, which ends that lease's
	// ownership and no other of its request's.
	leaseID string
}

// rememberAbandoned records a command the plane gave up waiting for.
func (n *node) rememberAbandoned(cmd nodeapi.Command, takenBy string, at time.Time, ownersBefore uint64) {
	// ONLY THE KINDS WHOSE LATE ANSWER MEANS SOMETHING. A sweep or a tend result
	// arriving late tells the plane nothing it acts on, and letting them share a
	// bounded budget with launches and destroys let a burst of them EVICT a
	// safety-critical entry: the launch that then reported success was answered
	// with an ordinary 204, so the node never adopted the lease the listener had
	// already stopped renewing, and it expired under a running container.
	if cmd.Kind != nodeapi.CommandLaunch && cmd.Kind != nodeapi.CommandDestroy {
		return
	}

	if n.abandoned == nil {
		n.abandoned = make(map[string]abandonedCmd)
	}

	if len(n.abandoned) >= maxAbandoned {
		// Drop the oldest. The newer entries are the launches still likely to
		// report, and an unbounded map on a node whose every launch outlasts the
		// command timeout is a slow leak in the one process that must not fall over.
		var (
			oldest string
			when   time.Time
		)

		for id, entry := range n.abandoned {
			if oldest == "" || entry.at.Before(when) {
				oldest, when = id, entry.at
			}
		}

		delete(n.abandoned, oldest)
	}

	n.abandoned[cmd.ID] = abandonedCmd{
		kind:         cmd.Kind,
		incarnation:  takenBy,
		requestID:    cmd.RequestIDOf(),
		at:           at,
		ownersBefore: ownersBefore,
	}
	if cmd.Lease != nil {
		entry := n.abandoned[cmd.ID]
		entry.leaseID = cmd.Lease.ID
		n.abandoned[cmd.ID] = entry
	}
}

// pending is a command and the caller waiting for its result.
type pending struct {
	cmd  nodeapi.Command
	done chan nodeapi.CommandResult
	// expectedProvider is the immutable backend placement selected. Registration
	// may update the node object before this command is queued; dispatch refuses
	// that stale choice rather than sending one backend's launch shape to another.
	expectedProvider config.ProviderKind
	// saveBy is a save's bound, which its delivery is held to and its SaveWithin is set from
	// (WorkspaceDispatch.SaveBy). Zero is none.
	saveBy time.Time
	// probeBy is a probe's bound, which its delivery is held to and its probe's bound is cut
	// to (WorkspaceDispatch.ProbeBy). Zero is none.
	probeBy time.Time
	// minWire is the oldest wire the taking process may speak, checked again
	// at delivery: a process that re-registered under the same name after
	// dispatch on an older wire must not take a command it cannot honour.
	minWire int
	// arch is the architecture the taking process must have reported, checked
	// again at delivery for the same reason. Empty means the command does not care.
	arch config.Arch
	// home is the homes backend the taking process must have listed, checked again at
	// delivery: a command carrying a home and its credential goes only to a process
	// that said it attaches that backend. Empty means the command carries no home.
	home string
	// needsForks holds a view, a release or a fork to a process that said it forks,
	// checked again at delivery: an older replacement of a host that forks and does not
	// suspend would be asked of a backend that never said it can.
	needsForks bool
	// needsOwnAddress holds a workspace's start, a fork's or a resume's, a browser session's
	// and a golden build's, to a process that said it refuses its own public address (#1437,
	// #1511, WithOwnAddressRequired), checked at delivery: placement read the process that was
	// registered then, and a replacement may say less.
	needsOwnAddress bool
	// needsBrowserSite holds a browser session's start to a process registered at a site
	// server.browsers.sites names (WithBrowserSites), checked at delivery.
	needsBrowserSite bool
	// expectedIncarnation fences a bound destroy to the process that adopted its
	// lease. A replacement sharing the node name must never take that command.
	expectedIncarnation string
	// expectedLedgerEpoch fences a compute-barrier inventory to the registration
	// whose epoch the caller captured. Zero means the command does not care.
	//
	// REGISTRATION COMMITS THE LEDGER EPOCH BEFORE IT INSTALLS THE NEW
	// INCARNATION, and those are deliberately not one act — the ledger write must
	// not happen under this mutex. So there is a window in which the ledger reads
	// the NEW epoch while the plane still routes to the OLD process, and a
	// barrier that captured the fence in it would credit that process's answer to
	// a registration it never belonged to. Two hosts sharing one name is the case
	// that makes it matter: the run's two ends would come from two machines.
	expectedLedgerEpoch int64
	// incarnation is the node PROCESS that took this command.
	//
	// The node NAME is not enough. A superseded process and its replacement share
	// a name and a certificate, so an entitlement looked up by name hands one
	// process the other's work — and the JIT route, which must stay open so a
	// launch already under way can finish, is exactly where that matters.
	incarnation string
	// takenLedgerEpoch is the ledger epoch of that process's registration, read
	// with incarnation in one hold of the mutex, so what the command's result
	// says about its process is fenced to that process and not to one that has
	// registered under the name since.
	takenLedgerEpoch int64
	// delivered records that a node took this command. After that point a
	// timeout is AMBIGUOUS rather than a failure, because the node may be acting
	// on it right now.
	delivered bool
	// withdrawn records a launch taken back before any node took it
	// (withdrawQueuedLaunch), which its caller is told as dispatch.ErrWithdrawn.
	withdrawn bool
	// ownersBefore is Plane.ownerSeq when a node took this command: a destroy
	// answers for the launches of its request delivered before it, and never for
	// one delivered after, which the node ran behind it.
	ownersBefore uint64
}

// leaseOwner is the node process responsible for a lease.
type leaseOwner struct {
	node        string
	incarnation string
	// requestID is the job this lease was launched for, so the destroy that ends
	// an ordinary job can end its ownership too. That destroy is the only signal
	// the wire gets: the lease itself is released in-process by the listener.
	requestID int64
	// seq is when a launch's delivery made this record (Plane.ownerSeq), and zero
	// for one an adoption or a claim made, which every destroy of its request ends.
	seq uint64
}

// Option configures a Plane.
type Option func(*Plane)

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) Option { return func(p *Plane) { p.now = now } }

// CurrentIncarnationForTest reports the process a node's name currently
// resolves to on this plane, or "" for a node it does not know.
func (p *Plane) CurrentIncarnationForTest(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	if n := p.nodes[name]; n != nil {
		return n.incarnation
	}

	return ""
}

// ForgetForTest drops a node, as a control-plane restart would.
//
// Exported for tests only. It stages the one state a node cannot produce for
// itself: being unknown to a server that is still answering, which is what makes
// its next write fail with "register again" rather than with a transport error.
func (p *Plane) ForgetForTest(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.nodes, name)
	p.unpublishRegistration(name)
}

// RegistrationSettledForTest reports whether the named node is installed and no
// registration of it is in flight.
//
// Exported for tests only. A node is installed before its registration finishes,
// and until then the plane refuses to ask it anything, so a test that asks as soon
// as the node is listed can land in that window under load.
func (p *Plane) RegistrationSettledForTest(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	_, registering := p.registering[name]

	return p.nodes[name] != nil && !registering
}

// ReconciledForTest reports whether the live incarnation has vouched for a
// complete inventory.
//
// Exported for tests because the state it exposes is otherwise invisible from
// outside the package and is what a refusal must not disturb: only a SUCCESSFUL
// registration restores it, and a completion may settle a lease from absence
// only while it holds.
func (p *Plane) ReconciledForTest(name string) bool { return p.reconciledNode(name) }

// OwnsForTest reports whether a process is recorded as a lease's owner.
func (p *Plane) OwnsForTest(leaseID, node, incarnation string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	owner, ok := p.owners[leaseID]

	return ok && owner.node == node && owner.incarnation == incarnation
}

// WaitersForTest reports how many pollers are parked on this node.
//
// Exported for tests so they can synchronise on a poll that is genuinely WAITING
// rather than sleeping and hoping — the difference between testing what happens
// to a woken poll and testing what happens to a poll that never blocked.
func (p *Plane) WaitersForTest(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return 0
	}

	return n.waiters
}

// InflightForTest reports how many commands a node has taken and not answered.
//
// Exported for tests only, for QueuedForTest's reason: a test that needs a command
// to be in the node's hands before it queues the next cannot see that otherwise.
func (p *Plane) InflightForTest(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return 0
	}

	return len(n.inflight)
}

// QueuedForTest reports how many commands are waiting to be taken.
//
// Exported for tests only. Expiry and dispatch race unless a test can see that
// the command it queued has actually arrived, and polling for that is the only
// way to make the ordering deterministic without inventing a hook production
// would never use.
func (p *Plane) QueuedForTest(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return 0
	}

	return len(n.queue)
}

// QueuedLaunchForTest reports whether a launch of the job with this request id is
// waiting to be taken by the named node. A count cannot tell it from the
// maintenance commands a harness's reaper queues beside it.
func (p *Plane) QueuedLaunchForTest(name string, request int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return false
	}

	for _, q := range n.queue {
		if q.cmd.Kind == nodeapi.CommandLaunch && q.cmd.Job != nil && q.cmd.Job.RequestID == request {
			return true
		}
	}

	return false
}

// SetPollWindowForTest shortens the long-poll window.
//
// Exported for tests only, and named so nobody mistakes it for configuration:
// the window is part of the contract a node is told at registration, so a
// deployment that wants a different one changes it in one place rather than
// having each side pick.
func (p *Plane) SetPollWindowForTest(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.poll = d
}

// WithCommandTimeout bounds how long a launch waits for its result.
func WithCommandTimeout(d time.Duration) Option {
	return func(p *Plane) {
		if d > 0 {
			p.commandTimeout = d
		}
	}
}

// New builds a Plane.
func New(log *slog.Logger, deployment string, leaseTTL time.Duration, opts ...Option) *Plane {
	p := &Plane{
		log:            log,
		now:            time.Now,
		ttl:            leaseTTL,
		poll:           defaultPollTimeout,
		nodes:          map[string]*node{},
		deployment:     deployment,
		commandTimeout: defaultCommandTimeout,
	}

	for _, o := range opts {
		o(p)
	}

	p.channels.claim = p.claimDial

	return p
}

// registered is what the relay channels read of a node's registration, kept apart from the
// node's record: the channel book reads it under its own lock, and the plane's mutex may be
// held across a ledger write. regMu is a leaf, never held across anything.
type registered struct {
	incarnation string
	version     int
	// dials are the newest relay channel dial of each class this incarnation's process
	// numbered that the plane took, none for a class never dialled; they start again with
	// each incarnation, as the process's numbering does, and go with the registration. PER
	// CLASS, since a process dials its interactive and its bulk channel side by side
	// (VersionBrowserSessions) from one numbering, and one class's newer dial says nothing
	// of whether the other's was given up on.
	dials map[nodeapi.ChannelClass]uint64
	// gone is closed when this registration ends, by a successor's or by the node being
	// forgotten: every channel taken under it closes then.
	gone chan struct{}
	// forgotten is a record kept after its node was forgotten, for its dial number alone:
	// the same process registering again goes on from it, so a dial it gave up on before
	// is never taken. Kept per node name, as the plane's tombstones are.
	forgotten bool
}

// publishRegistration records n's registration for the relay channels. Caller holds p.mu,
// so the record changes in the order the registrations do.
func (p *Plane) publishRegistration(n *node) {
	p.regMu.Lock()
	defer p.regMu.Unlock()

	if p.regs == nil {
		p.regs = map[string]*registered{}
	}

	r, ok := p.regs[n.name]

	switch {
	case !ok || r.incarnation != n.incarnation:
		if ok && !r.forgotten {
			close(r.gone)
		}

		r = &registered{gone: make(chan struct{})}
		p.regs[n.name] = r
	case r.forgotten:
		// THE SAME PROCESS, REGISTERED AGAIN: its dial number goes on.
		r.gone, r.forgotten = make(chan struct{}), false
	}

	r.incarnation, r.version = n.incarnation, n.wireVersion
}

// unpublishRegistration forgets a node's registration for the relay channels.
func (p *Plane) unpublishRegistration(name string) {
	p.regMu.Lock()
	defer p.regMu.Unlock()

	r, ok := p.regs[name]
	if !ok || r.forgotten {
		return
	}

	close(r.gone)

	// KEPT ONLY FOR A DIAL NUMBER TO GO ON FROM: a node that never dialled leaves nothing.
	if len(r.dials) == 0 {
		delete(p.regs, name)

		return
	}

	r.forgotten = true
}

// claimDial records dial as the newest relay channel dial of class of node's process
// incarnation, and answers the channel closed when that registration ends; nil for another
// process, for a wire below the channel's, and for a dial no newer than one of its class
// already taken, all read in the one critical section.
func (p *Plane) claimDial(nodeName, incarnation string, class nodeapi.ChannelClass, dial uint64) <-chan struct{} {
	p.regMu.Lock()
	defer p.regMu.Unlock()

	r, ok := p.regs[nodeName]
	if !ok || r.forgotten || r.incarnation != incarnation || r.version < nodeapi.VersionRelayChannel ||
		dial <= r.dials[class] {
		return nil
	}

	if r.dials == nil {
		r.dials = map[nodeapi.ChannelClass]uint64{}
	}

	r.dials[class] = dial

	return r.gone
}

// Watch expires silent nodes until the context ends.
//
// A TIMER, BECAUSE NOTHING ELSE ASKS. A node's liveness decides what its tier
// ADVERTISES, and an idle deployment never picks a node, lists the fleet or
// destroys anything — so expiry driven only by those would leave a host that
// crashed on a quiet afternoon advertising its capacity until somebody happened
// to launch something.
//
// Half the silence window, so a node is noticed within about one and a half of
// them rather than up to two.
func (p *Plane) Watch(ctx context.Context) {
	every := p.staleAfter() / 2
	if every <= 0 {
		return
	}

	t := time.NewTicker(every)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.mu.Lock()
			p.expireStaleLocked()

			pending := p.pendingGone
			p.pendingGone = nil
			p.mu.Unlock()

			if failed := p.recordGone(ctx, pending); len(failed) > 0 {
				// BACK ON THE QUEUE. A database that was briefly unavailable must not
				// cost the ledger a permanent belief in a machine that is gone.
				p.mu.Lock()
				p.pendingGone = append(failed, p.pendingGone...)
				p.mu.Unlock()
			}
		}
	}
}

// liveNode returns one host if it is currently live, or nil.
//
// Expiry runs first, so a name that belongs to a machine the plane has given up
// on answers nil rather than a corpse — which is the whole reason a destroy
// cannot simply trust a name it was handed.
func (p *Plane) liveNode(name string) *node {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.expireStaleLocked()

	return p.nodes[name]
}

// reconciledNode reports whether the current live incarnation vouched for a
// complete inventory during registration.
func (p *Plane) reconciledNode(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expireStaleLocked()
	n := p.nodes[name]

	return n != nil && n.inventoryKnown
}

// goneNode is a host the plane has given up on, with the epoch it had.
//
// The epoch travels with the name because by the time this is written the node
// may have registered again — a fast restart — and the write must then match
// nothing rather than kill the incarnation that replaced it.
type goneNode struct {
	name  string
	epoch int64
}

// recordGone tells the ledger about hosts the plane has forgotten.
//
// OUTSIDE p.mu, which is the whole reason expiry reports rather than writes: a
// database write while holding that mutex stalls every launch and every poll for
// as long as the database takes.
//
// Best effort. A failure leaves the ledger believing in a node for longer than
// it should — corrected by the next registration, the next tick, or a restart —
// and there is nobody here to return an error to.
func (p *Plane) recordGone(ctx context.Context, gone []goneNode) []goneNode {
	if p.registrar == nil {
		return nil
	}

	var failed []goneNode

	for _, g := range gone {
		if err := p.registrar.NodeGone(ctx, g.name, g.epoch); err != nil {
			p.log.Warn("could not record that a node is gone; retrying, and its capacity "+
				"stays advertised until that succeeds",
				"node", g.name, "error", err)

			failed = append(failed, g)
		}
	}

	return failed
}

// Registrar is the ledger's node table.
//
// A NODE IS NOT REGISTERED UNTIL THE LEDGER SAYS SO. The plane's own map decides
// where commands go; the allocator's node row is what Bind checks before it will
// place a lease. Registering in one and not the other produced a node that took
// commands and then had every Bind refused — which looked like a broken node
// rather than a missing row.
type Registrar interface {
	// Lease supplies durable placement before a reported inventory grants ownership.
	Lease(ctx context.Context, leaseID string) (*alloc.Lease, error)

	// WorkspaceCompute supplies the host a reported instance that is a workspace's
	// VMM is charged to (#1081), alloc.ErrComputeNotFound when it is none. ON THE
	// INTERFACE, NOT ASSERTED: a store found without it would answer every compute
	// unknown, and the inventory naming another host's would be accepted.
	WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error)

	// RegisterNode records the host and returns the row's new fencing epoch, which
	// NodeGone must present to prove which incarnation it is talking about.
	RegisterNode(ctx context.Context, reg alloc.NodeRegistration) (int64, error)

	// NodeGone records that this control plane has given up on a host. Fenced on
	// the epoch, so an expiry that lands after the node has already come back
	// matches nothing.
	NodeGone(ctx context.Context, name string, epoch int64) error

	// NodeWithdrawn records that a host said it is leaving, fenced on the epoch
	// AND the incarnation, and answers alloc.ErrWithdrawalStale when the fence
	// has moved. It releases nothing and marks no disruption; see Plane.Withdraw.
	NodeWithdrawn(ctx context.Context, name string, epoch int64, incarnation string) error

	// RecordUpgradeClaim keeps the upgrade claim a host's node reported, encoded,
	// fenced on the registration epoch: alloc.ErrUpgradeClaimStale when the host
	// has registered again since (#1256).
	RecordUpgradeClaim(ctx context.Context, name string, epoch int64, claim string) error

	// ForgetEveryNode marks the whole fleet unreachable, for a plane that has just
	// started and has no judgement about anything yet.
	ForgetEveryNode(ctx context.Context) error

	// BumpDispatch advances a host's durable launch-dispatch fence.
	//
	// ON THIS INTERFACE RATHER THAN A SEPARATE ONE, because it is not optional:
	// the plane must be unable to hand a host a launch without advancing it. A
	// compute barrier's acknowledgement is accepted only while that number is
	// where it was when the barrier was issued, so a launch that skipped this
	// would be running behind an answer somebody is about to call proof.
	BumpDispatch(ctx context.Context, node string) (int64, error)

	// ResolveQuarantineFor frees capacity held for compute a returning host says
	// it is not running, and reports how many leases it released.
	// The epoch fences it: an overtaken registration must not terminalize a lease
	// a newer one has just vouched for, using a listing taken before that
	// container was visible.
	ResolveQuarantineFor(ctx context.Context, node string, running []string, epoch int64) (int, error)

	// SettleCompletionOnTerminalLease records GitHub's outcome against a lease
	// something else has already settled, and reports whether it was. It never
	// terminalizes an open lease: every completion path that cannot reach the
	// holder waits for the host's inventory, or an operator, to settle the
	// lease and only corrects the verdict.
	SettleCompletionOnTerminalLease(
		ctx context.Context, leaseID string, leaseEpoch int64, outcome alloc.Phase,
	) (bool, error)
}

// sortedSites lists the declared places in a stable order, so a refusal naming
// what IS valid reads the same on every run.
func sortedSites(set map[string]config.SiteStoreKind) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// WithTierCatalog gives the plane the deployment's tiers.
//
// HELD HERE RATHER THAN ON THE NODE, because a node with its own copy needs that
// copy to agree with the server's and nothing checks: a missing tier refuses the
// launch loudly, but a drifted `image:` runs the wrong image silently. The plane
// puts the shape on the launch command instead.
func WithTierCatalog(tiers []config.Tier) Option {
	return func(p *Plane) {
		p.tiers = make(map[string]config.Tier, len(tiers))
		for i := range tiers {
			p.tiers[tiers[i].Label] = tiers[i]
		}
	}
}

// WithSSHAttach gives the plane its SSH gateway as a job's log prints it (#744): every
// launch on a tier that sets debug.ssh carries it to a node that speaks VersionSSHAttach.
// A spec that is not Valid is not carried.
func WithSSHAttach(spec nodeapi.SSHAttachSpec) Option {
	return func(p *Plane) {
		if spec.Valid() {
			p.sshAttach = &spec
		}
	}
}

// SSHGateway is the gateway a launch on an SSH tier carries to its job's log, false with
// none.
func (p *Plane) SSHGateway() (nodeapi.SSHAttachSpec, bool) {
	if p.sshAttach == nil {
		return nodeapi.SSHAttachSpec{}, false
	}

	return *p.sshAttach, true
}

// WithImageAcceptance gives the plane the licensed image components the
// deployment's images.accept names, which every registration's answer carries so
// a node completes its generations with them (#584).
func WithImageAcceptance(accepted []config.ImageComponent) Option {
	return func(p *Plane) {
		p.imagesAccept = make([]string, 0, len(accepted))
		for _, c := range accepted {
			p.imagesAccept = append(p.imagesAccept, string(c))
		}
	}
}

// WithMacOSLimits gives the plane the limit it places each node's macOS guests against,
// which every registration's answer carries, so a verification beside the node counts
// its probe against the same number (ADR-021).
func WithMacOSLimits(limit func(node string) int) Option {
	return func(p *Plane) { p.macOSLimit = limit }
}

// WithHomes gives the plane the deployment's credential homes backend
// (server.workspaces.homes.backend, #513): a node whose registration does not list it is
// recorded as running no workspace, so none is placed where its owner's home could not be
// attached. Empty gives no workspace a home and places them as before.
func WithHomes(backend string) Option {
	return func(p *Plane) { p.homes = backend }
}

// WithOwnAddressRequired delivers a workspace's start, a fork's or a resume's, a browser
// session's and a golden build's (#1511), only to a process whose registration said it refuses
// its own public address (server.workspaces.network.egress.require_own_address, #1437), as
// placement chose its host:
// a process that replaced the one placement read, and says less, is answered not attempted.
func WithOwnAddressRequired(require bool) Option {
	return func(p *Plane) { p.requireOwnAddress = require }
}

// WithBrowserSites delivers a browser session's start only to a process registered at one of
// sites (server.browsers.sites), as placement chose its host: a session placed before the list
// changed, and queued since, is answered not attempted rather than started where it may no
// longer run. Nil delivers at any site.
func WithBrowserSites(sites []string) Option {
	return func(p *Plane) { p.browserSites = slices.Clone(sites) }
}

// tierFor reports a tier from the catalogue.
func (p *Plane) tierFor(label string) (config.Tier, bool) {
	t, ok := p.tiers[label]

	return t, ok
}

// WithSites declares the places this deployment has compute in and each site's
// authoritative storage backend.
//
// THE CONTROL PLANE IS THE AUTHORITY, and this is the only place the rule can be
// enforced: a node names a site in ITS OWN config, on another machine, in a file
// with no reason to list the deployment's places, so it cannot check itself.
// Every remote claim arrives at Register.
//
// Empty means the deployment has declared no sites, in which case a node claiming
// one is refused: there is nothing it could correctly mean.
//
// A NAME IS KEYED EXACTLY AS DECLARED, and nothing here normalizes one. That is
// the whole rule rather than an omission: config validation refuses a site name
// with surrounding whitespace (see checkIdentityPadding), so the bytes in this
// map are the bytes an operator wrote and the bytes Register compares req.Site
// against. Trimming on one side of that comparison and not the other is what
// made a site declared as " home " authorise `tiers[].site: home` at load and
// then refuse every node reporting `home`, forever.
func WithSites(sites []config.SiteConfig) Option {
	return func(p *Plane) {
		p.sites = make(map[string]config.SiteStoreKind, len(sites))
		for _, site := range sites {
			p.sites[site.Name] = site.Store
		}
	}
}

// usedStore names the store a node's caches use, for a refusal: its own word, or what its
// provider has always used.
func usedStore(provider config.ProviderKind, uses config.SiteStoreKind) string {
	switch {
	case uses != "":
		return string(uses)
	case provider == config.ProviderFirecracker:
		return string(config.SiteStoreCeph) + ", its provider's own"
	case provider == config.ProviderEC2:
		return string(config.SiteStoreEBSS3) + ", its provider's own"
	default:
		return "none"
	}
}

// siteAcceptsProvider is whether a node of provider, whose caches use uses, may serve a
// site whose store is store. uses is the registration's own word (SiteStore), empty for
// a node whose caches use what its provider always has.
//
// A FIRECRACKER NODE AT AN EBS-S3 SITE ONLY ON ITS WORD THAT ITS CACHES ARE THERE. Its
// guests' root disks stay on its own Ceph on AWS metal (ADR-030), so its provider alone
// says nothing about where its caches go, and one that kept them on that Ceph would split
// the site, with one half on a host the pool may release.
func siteAcceptsProvider(store config.SiteStoreKind, provider config.ProviderKind, uses config.SiteStoreKind) bool {
	switch store {
	case config.SiteStoreCeph:
		return provider == config.ProviderFirecracker && (uses == "" || uses == config.SiteStoreCeph)
	case config.SiteStoreEBSS3:
		switch provider {
		case config.ProviderEC2:
			return uses == "" || uses == config.SiteStoreEBSS3
		case config.ProviderFirecracker:
			return uses == config.SiteStoreEBSS3
		}

		return false
	default:
		return false
	}
}

// WithRegistrar makes registration durable in the ledger as well as in memory.
func WithRegistrar(r Registrar) Option { return func(p *Plane) { p.registrar = r } }

// WithPollTimeout sets the long-poll window a node is told to wait out.
//
// It also sets how long silence has to last before a node is forgotten, and
// therefore how often Watch looks — see staleAfter. Shortening it in a test is
// what makes expiry observable without waiting out the real window.
func WithPollTimeout(d time.Duration) Option {
	return func(p *Plane) {
		if d > 0 {
			p.poll = d
		}
	}
}

// Register records a node's claim about itself.
//
// EVERY FIELD IS A CLAIM. What a node says about its provider and guest-OS
// support decides only what the server will ASK it to do; it can never widen the
// capacity ledger, whose limits come from the server's own configuration. A node
// that lies gets commands it cannot execute and fails them, which is a bad node
// rather than an over-committed host.
func (p *Plane) Register(
	ctx context.Context, req nodeapi.RegisterRequest,
) (nodeapi.RegisterResponse, error) {
	// BEFORE beginRegistration, WHICH IS ALREADY A MUTATION. That call clears the
	// incumbent process's inventory, and nothing restores it until a registration
	// SUCCEEDS — so a permanently refused request used to leave the live host's
	// inventory unknown indefinitely, which is the one fact a completion needs
	// before it may settle a lease from absence. Every check in checkRegistration
	// is pure, so running it first costs nothing and makes "a refusal changes
	// nothing" true rather than nearly true.
	if err := p.ArrivingForRegistration(ctx, req.Node); err != nil {
		return nodeapi.RegisterResponse{}, err
	}

	negotiated, nodeWire, err := p.checkRegistration(req)
	if err != nil {
		return nodeapi.RegisterResponse{}, err
	}

	intent := p.beginRegistration(req.Node)
	defer p.finishRegistration(req.Node, intent)

	resp, err := p.register(ctx, req, intent, negotiated, nodeWire)
	if err == nil {
		p.registered(req.Node)
	}

	return resp, err
}

// registered is what follows every accepted registration, on each path that accepts one
// (Register, and the wire's handler.register), once register has let the plane's mutex go:
// the book's lock comes first. A SUPERSEDED PROCESS'S RELAY CHANNEL GOES WITH ITS
// REGISTRATION, with every stream on it, not at the next open that finds it.
func (p *Plane) registered(node string) {
	p.channels.dropSuperseded(node, p.registrationOf(node))
}

// ArrivingForRegistration discards what a host had PROVED to a compute barrier,
// and is what every registration path must call FIRST.
//
// BEFORE THE SEMANTIC CHECKS, AND THAT ORDERING IS THE WHOLE POINT. A
// registration carries the host's own live inventory, and a PERMANENTLY refused
// one — zero capacity, a protocol range this build no longer overlaps, a site
// nobody declared — is still an authenticated host saying what it is running.
// Refusing the request does not make that claim untrue, and the node stops
// retrying, so a proof left standing there can stay standing forever. Rolling a
// control plane past an old node's protocol range is exactly that shape, and it
// is the operation during which somebody is most likely to run `local down`.
//
// IT IS DELIBERATELY NOT SUBJECT TO "A REFUSAL CHANGES NOTHING", which governs
// the IN-MEMORY inventory beginRegistration clears. The two are restored
// differently: that one comes back only from a SUCCESSFUL registration, so
// clearing it on a doomed request leaves a live host's inventory unknown
// indefinitely, and a completion needs it. A barrier run comes back from the
// barrier loop asking again on its own cadence, with nobody involved — so
// discarding one that did not need discarding costs a single round.
//
// SHARED BECAUSE THERE ARE TWO REGISTRATION PATHS AND ONLY ONE IS THE REAL ONE.
// `Plane.Register` is the in-process and test entry point; every node on the
// wire arrives through `handler.register`, which assembles the sequence itself
// so it can read the launched leases in between. An earlier version of this ran
// on `Plane.Register` alone and therefore never ran in production, and its test
// passed because the test called the wrong one.
func (p *Plane) ArrivingForRegistration(ctx context.Context, node string) error {
	if p.barriers == nil {
		return nil
	}

	// A FAILURE FAILS THE REGISTRATION, because the alternative is a proof
	// surviving the arrival that contradicts it. The node retries, exactly as it
	// does when the ledger cannot record the registration itself.
	if err := p.barriers.InvalidateBarrierRun(ctx, node); err != nil {
		return fmt.Errorf(
			"nodeplane: could not discard node %q's idle proof as it re-registered: %w",
			node, err)
	}

	return nil
}

// ArrivalWasUnreadable discards what EVERY host had proved, for an arrival whose
// identity could not be established.
//
// THE LOOPBACK CASE, AND ONLY IT. That wire requires no certificate, so a
// registration whose body will not decode — an unknown field from a node rolled
// ahead of this control plane, an oversized body — names nobody. Those are
// permanent refusals a node does not retry, so leaving every proof standing on
// one is the same defect as leaving one standing, minus the ability to say whose.
//
// Over-invalidation is the point, and it costs one barrier round on what is by
// definition a single-machine deployment.
func (p *Plane) ArrivalWasUnreadable(ctx context.Context) error {
	if p.barriers == nil {
		return nil
	}

	if err := p.barriers.InvalidateEveryBarrierRun(ctx); err != nil {
		return fmt.Errorf(
			"nodeplane: could not discard the fleet's idle proofs after an unreadable "+
				"registration: %w", err)
	}

	return nil
}

// checkRegistration decides everything about a registration that can be decided
// from the request alone.
//
// PURE, AND THAT IS THE POINT. It reads the request, the deployment identity and
// the declared sites — the last two fixed when the Plane was built — so it
// touches no node, no lock and no ledger. That is what lets every permanent
// refusal happen before the first mutation, and it is why the returned values
// are handed to register rather than recomputed there: a caller cannot reach the
// mutating half without having passed this.
func (p *Plane) checkRegistration(req nodeapi.RegisterRequest) (int, nodeapi.Range, error) {
	negotiated, nodeWire, err := negotiateWire(req)
	if err != nil {
		return 0, nodeWire, err
	}

	if req.Node == "" {
		return 0, nodeWire, fmt.Errorf("%w: a node must have a name", ErrRefused)
	}

	if req.Deployment != p.deployment {
		return 0, nodeWire, fmt.Errorf(
			"%w: node %q belongs to deployment %s, this control plane is %s; a node labels its "+
				"compute with its own identity, so accepting it would produce containers this "+
				"installation cannot attribute",
			ErrRefused, req.Node, req.Deployment, p.deployment)
	}

	// REFUSED HERE, PERMANENTLY, rather than by the ledger. The allocator rejects
	// a contribution of nothing as well, but an error from the registrar is
	// treated as an OUTAGE and answered 503, so the node retries — a node whose
	// config offers no capacity would retry forever, every backoff, with nothing
	// in the loop ever saying why.
	if req.VCPU <= 0 || req.Memory <= 0 {
		return 0, nodeWire, fmt.Errorf(
			"%w: node %q contributes %d vcpu and %s of memory; a host that offers nothing "+
				"can never be given work, so set node.max_vcpu and node.max_memory or leave "+
				"them unset to contribute what the machine has",
			ErrRefused, req.Node, req.VCPU, req.Memory)
	}

	// REFUSED RATHER THAN RECORDED, because a site nobody declared is
	// indistinguishable afterwards from a real one. A typo becomes a place of a
	// single machine, with a cache of its own that is always empty, and every job
	// sent there runs cold while the fleet looks perfectly healthy.
	//
	// PERMANENT, like the version and deployment checks above it. The same node
	// with the same config will be refused forever, so a node that treated this as
	// an outage would retry until someone read a log.
	// THE NODE'S WORD ABOUT ITS STORE IS CHECKED WHEREVER IT APPEARS: a word the wire it
	// negotiated cannot carry, one that names no store, or one with no site to be about is
	// refused, never dropped. Dropped, it would read as "the provider's own store", which a
	// Ceph site accepts from a Firecracker node that said it uses ebs-s3.
	if req.SiteStore != "" {
		switch {
		case negotiated < nodeapi.VersionSiteStore:
			return 0, nodeWire, fmt.Errorf("%w: node %q says its caches use %q on wire version %d, which "+
				"cannot carry that (it is %d's)", ErrRefused, req.Node, req.SiteStore, negotiated,
				nodeapi.VersionSiteStore)
		case !req.SiteStore.Valid():
			return 0, nodeWire, fmt.Errorf("%w: node %q says its caches use %q, which is not a store",
				ErrRefused, req.Node, req.SiteStore)
		case req.Site == "":
			return 0, nodeWire, fmt.Errorf("%w: node %q says its caches use its site's %s store, and "+
				"names no site", ErrRefused, req.Node, req.SiteStore)
		}
	}

	if req.Site != "" {
		store, declared := p.sites[req.Site]
		if !declared {
			if len(p.sites) == 0 {
				return 0, nodeWire, fmt.Errorf(
					"%w: node %q is at site %q, but this control plane declares no sites; add a "+
						"sites block naming it, or remove node.site",
					ErrRefused, req.Node, req.Site)
			}

			return 0, nodeWire, fmt.Errorf(
				"%w: node %q is at site %q, which this control plane does not declare (have %s)",
				ErrRefused, req.Node, req.Site, strings.Join(sortedSites(p.sites), ", "))
		}
		uses := req.SiteStore
		if !siteAcceptsProvider(store, req.Provider, uses) {
			return 0, nodeWire, fmt.Errorf(
				"%w: node %q reports provider %s at site %q, whose authoritative store is %s, and "+
					"says its caches use %s; that pairing would split one site across independent "+
					"cache authorities", ErrRefused, req.Node, req.Provider, req.Site, store,
				usedStore(req.Provider, uses))
		}
	}

	// AN ARCHITECTURE REPORT PLACEMENT COULD BE MISLED BY IS REFUSED HERE,
	// PERMANENTLY, rather than by the ledger, whose errors this plane answers as an
	// outage the node retries forever. The same rule runs again where the row is
	// written, because that half is exported.
	if err := config.CheckNodeArchitectures(req.Provider,
		negotiatedArchitectures(req.Architectures, negotiated), req.EC2Shapes); err != nil {
		return 0, nodeWire, fmt.Errorf("%w: node %q: %w", ErrRefused, req.Node, err)
	}

	// A CODEBUILD NODE SERVES ONE TRUST CLASS. Config load refuses the pairing
	// where the file is written; this is the same rule where the catalogue lives,
	// because the node's file may be the node's alone. PERMANENT, like the site
	// check: the same catalogue refuses the same node forever.
	if req.Provider == config.ProviderCodeBuild && len(p.tiers) > 0 {
		if err := config.CodeBuildTrustConflict(p.tierList(), req.Node); err != nil {
			return 0, nodeWire, fmt.Errorf("%w: %w", ErrRefused, err)
		}
	}

	return negotiated, nodeWire, nil
}

// tierList is the catalogue as a slice, in label order, for the rules that take
// one.
func (p *Plane) tierList() []config.Tier {
	labels := make([]string, 0, len(p.tiers))
	for label := range p.tiers {
		labels = append(labels, label)
	}

	sort.Strings(labels)

	tiers := make([]config.Tier, 0, len(labels))
	for _, label := range labels {
		tiers = append(tiers, p.tiers[label])
	}

	return tiers
}

// negotiateWire picks the version this registration will be served at.
//
// THE REFUSAL NAMES WHICH SIDE TO UPGRADE. "Upgrade whichever is older" is not
// actionable from a log line — an operator reading it on the node still has to
// go and find out what the control plane speaks — and the two ranges already
// decide it, because once they do not overlap there is no third possibility.
func negotiateWire(req nodeapi.RegisterRequest) (int, nodeapi.Range, error) {
	self := nodeapi.Self()

	// A DECLARATION THAT IS NOT A RANGE IS REFUSED BEFORE ANYTHING ELSE RUNS.
	// Normalising it would settle on a version the peer has just said it does not
	// implement, and registration's side effects — the ledger epoch, supersession,
	// the inventory snapshot — all lie past this point.
	node, declared := nodeapi.DeclaredRange(req.MinVersion, req.Version)
	if !declared {
		return 0, node, fmt.Errorf(
			"%w: node %q declared protocol minimum %d and newest %d, which is not a range; "+
				"this control plane speaks %s and cannot tell what that host implements",
			ErrRefused, req.Node, req.MinVersion, req.Version, self)
	}

	negotiated, ok := nodeapi.Negotiate(node, self)
	if !ok {
		if node.Max < self.Min {
			return 0, node, fmt.Errorf(
				"%w: node %q speaks wire protocol %s and this control plane speaks %s; "+
					"UPGRADE THAT NODE — its build is older than the oldest protocol this "+
					"control plane still supports",
				ErrRefused, req.Node, node, self)
		}

		return 0, node, fmt.Errorf(
			"%w: node %q speaks wire protocol %s and this control plane speaks %s; "+
				"UPGRADE THIS CONTROL PLANE FIRST — a node is never rolled ahead of it, "+
				"because an older control plane refuses a newer node's registration before "+
				"any version check can run",
			ErrRefused, req.Node, node, self)
	}

	// AN ABSENT RELEASE IS DELIBERATELY NOT CHECKED HERE. Refusal is for a claim
	// that makes a host unusable or unaccountable — no capacity, a foreign
	// deployment, a protocol nobody shares. The release decides nothing about
	// capacity, fencing, identity, custody or destruction, so taking a working
	// machine out of the fleet over it would cost more than the field is worth.
	// The version it arrived at is recorded beside it, and that is what lets the
	// REPORT tell an old build with none to give from a current one that owes it.
	return negotiated, node, nil
}

// maxRelease bounds a node's release claim.
//
// Long enough for any semver a build could carry (`v1.2.3-rc.1+build.5`) and
// short enough that it cannot push anything else out of a status line.
const maxRelease = 64

// safeRelease reduces a node's release claim to something safe to print.
//
// THE RELEASE IS THE ONE FREE-FORM STRING A NODE PUTS IN AN OPERATOR'S REPORT,
// and a node is authenticated without being trusted to be well behaved. Stored
// verbatim it is a newline away from forging a whole row of `billet status`:
// a laggard could render itself, or another host, as converged — in the exact
// report an operator reads to decide whether a protocol is safe to retire.
//
// REDUCED RATHER THAN REFUSED, because the field authorises nothing and taking a
// working host out of the fleet over it would cost more than it is worth. What
// survives is a version token; everything else becomes a visible '?' rather than
// disappearing, so a mangled claim reads as mangled instead of as a shorter
// version somebody might believe.
func safeRelease(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxRelease {
		trimmed = trimmed[:maxRelease]
	}

	var b strings.Builder

	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune(".-+_()", r):
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}

	return b.String()
}

// safeDigest reduces a node's claimed manifest digest to one or to nothing.
//
// IT REFUSES RATHER THAN REPAIRS, WHICH IS THE OPPOSITE OF safeRelease, and the
// difference is what the two fields DO. A release is a diagnostic: mangling an
// odd one into a safe token keeps it printable and costs nothing. A digest is
// COMPARED — a host whose digest disagrees with the rollout's target is blocked
// — so a mangled one would not be a harmless string, it would be a disagreement
// this node never claimed, and the host would be cordoned over a character.
//
// A sha256 has exactly one shape: 64 lowercase hex characters. Anything else is
// not a digest, and the safe reading of "not a digest" is the one billet already
// has for a host that cannot say — empty, which converges on the version and
// records that nothing proved it. Uppercase is accepted and folded, because a hex
// digest is the same digest however it was rendered and refusing over that would
// block a host for a formatting difference.
func safeDigest(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != sha256HexLen {
		return ""
	}

	var b strings.Builder

	for _, r := range trimmed {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
			b.WriteRune(r)
		case r >= 'A' && r <= 'F':
			b.WriteRune(r + ('a' - 'A'))
		default:
			return ""
		}
	}

	return b.String()
}

// sha256HexLen is how long a sha256 is when written as hex.
const sha256HexLen = 64

// negotiatedArchitectures is what a registration's architectures mean at the wire
// it was served at: nothing below VersionArchitectures, where a node reports none
// and is placed only for tiers that name no architecture, as every node was.
func negotiatedArchitectures(archs []config.Arch, negotiated int) []config.Arch {
	if negotiated < nodeapi.VersionArchitectures {
		return nil
	}

	return archs
}

// negotiatedDigest takes a manifest digest only from a pairing that has one.
//
// CHECKED WHERE IT IS READ, which is the rule the wire's own documentation states
// for every field introduced above MinVersion. Below VersionNodeDigest the field
// does not exist in the protocol this registration settled on, so a value in it
// is not something that pairing can mean — and taking it anyway would let a
// caller speaking wire 12 supply evidence a rollout treats as proof, or as
// grounds to BLOCK a host. Neither is an outcome that protocol can ask for.
//
// DROPPED RATHER THAN REFUSED, because the absence is already a state everything
// downstream reads correctly: a host that cannot say. Refusing the registration
// would take a working node out of the fleet over a field that authorises
// nothing about capacity, and the bridge runs one way — an older node is exactly
// what a control plane is expected to keep serving.
func negotiatedDigest(raw string, negotiated int) string {
	if negotiated < nodeapi.VersionNodeDigest {
		return ""
	}

	return safeDigest(raw)
}

// register performs the half of registration that MUTATES: the ledger epoch, the
// supersession of whatever process held this name, and the inventory adoption.
//
// negotiated and nodeWire come from checkRegistration rather than being derived
// here, so this cannot be reached by a request that has not already been judged.
func (p *Plane) register(
	ctx context.Context, req nodeapi.RegisterRequest, intent registrationIntent,
	negotiated int, nodeWire nodeapi.Range,
) (nodeapi.RegisterResponse, error) {
	if req.InventoryKnown && p.registrar != nil {
		if err := checkInventoryPlacement(ctx, req.Node, req.Instances, p.registrar); err != nil {
			return nodeapi.RegisterResponse{}, err
		}
	}
	p.mu.Lock()
	currentIntent := p.activeRegistration[req.Node]
	p.mu.Unlock()
	if currentIntent != intent.generation {
		return nodeapi.RegisterResponse{}, fmt.Errorf(
			"%w: a newer registration for node %q overtook this one",
			ErrSuperseded, req.Node)
	}

	// THE LEDGER FIRST, outside the mutex but after the intent is visible. A node
	// that appears in the plane's map but not in the allocator's node table takes
	// commands and then has every Bind refused — the failure looks like a broken
	// node instead of a missing row. The intent has already invalidated prior
	// absence evidence, so a blocked epoch write cannot race an old inventory into
	// releasing this process's live compute. A ledger refusal leaves membership
	// unchanged and inventory unknown, so the node retries without an unsafe old
	// snapshot becoming authoritative.
	// Scoped outside the registrar block: a plane without one (tests, and the
	// in-process path) has no ledger to fence against, and zero is the epoch a
	// node that was never recorded would carry anyway.
	var epoch int64

	if p.registrar != nil {
		reg := alloc.NodeRegistration{
			Name:      req.Node,
			Provider:  req.Provider,
			Site:      req.Site,
			VCPU:      req.VCPU,
			Memory:    req.Memory,
			EC2Shapes: req.EC2Shapes,
			// A CLAIM ON SHARED CAPACITY, so the ledger adjudicates it rather than
			// this plane: two nodes naming one reserved fleet are only visible from
			// the node TABLE, and only inside the transaction that writes a row.
			CodeBuildFleet: req.CodeBuildFleet,
			Incarnation:    req.Incarnation,
			// WHERE THE CONTROL PLANE SWEEPS for registrations a dead node left
			// behind. The ledger validates and records it; a duplicate path is not
			// a conflict the way a duplicate fleet is, because sweeping a path twice
			// deletes nothing the first pass would not.
			CodeBuildJITPath: req.CodeBuildJITParameterPath,
			CodeBuildRegion:  req.CodeBuildRegion,
			Release:          safeRelease(req.Release),
			Digest:           negotiatedDigest(req.InstalledDigest, negotiated),
			Architectures:    negotiatedArchitectures(req.Architectures, negotiated),
			MemoryGuard:      negotiatedMemoryGuard(req.MemoryGuard, negotiated),
			WireMin:          nodeWire.Min,
			WireMax:          nodeWire.Max,
			WireVersion:      negotiated,
		}

		// WHAT IT CAN DO WITH WORKSPACES, only at the wire that carries their
		// commands: a capability from a pairing below it would place a workspace on a
		// node the plane will never send one.
		capability := negotiatedWorkspaces(req.Workspaces, negotiated)
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = capability.Runs, capability.Builds, capability.Store
		reg.SuspendsWorkspaces, reg.ForksWorkspaces = capability.Suspends, capability.Forks
		reg.SaidSuspends = capability.Runs && req.Workspaces != nil && req.Workspaces.Suspends &&
			negotiated >= nodeapi.VersionWorkspaceSuspends
		reg.RunsBrowsers = capability.Browsers
		reg.OwnAddress = ownAddressSaid(req, capability)

		// A WORKSPACE NEVER RUNS WITHOUT ITS OWNER'S HOME (#513): on a deployment whose
		// workspaces have homes, a node that does not list its backend runs none, so
		// placement never picks it. A browser session has no home and is unchanged.
		if p.homes != "" && (!capability.ServesHome(p.homes) || req.Incarnation == "") {
			if reg.RunsWorkspaces {
				p.log.Warn("a node that runs workspaces attaches no home of this deployment's backend, so it "+
					"is placed none", "node", req.Node, "homes", p.homes)
			}

			reg.RunsWorkspaces = false
		}

		var err error

		epoch, err = p.registrar.RegisterNode(ctx, reg)

		// ONE LEDGER ERROR IS A VERDICT AND THE REST ARE OUTAGES, and collapsing the
		// two is the mistake this branch exists to avoid in both directions.
		//
		// A fleet another live node already draws on cannot be resolved by anything
		// on the refused machine: the same node with the same config will be refused
		// forever, and reporting it as an outage sends that node into a retry loop
		// whose log says the database is unwell. So it is wrapped in ErrRefused,
		// which stops the node with the operator's actual next step.
		//
		// Everything else stays UNWRAPPED, deliberately. A ledger that cannot write
		// is an outage rather than a judgement — the same registration succeeds once
		// the database answers — and a node that treated it as permanent would stay
		// down after the control plane recovered.
		switch {
		case errors.Is(err, alloc.ErrFleetHeld), errors.Is(err, alloc.ErrPoolHostReleased),
			errors.Is(err, alloc.ErrWorkspacesHeld):
			return nodeapi.RegisterResponse{}, fmt.Errorf("%w: %w", ErrRefused, err)

		case err != nil:
			return nodeapi.RegisterResponse{}, fmt.Errorf(
				"nodeplane: the ledger could not record node %q: %w", req.Node, err)
		}
		if p.afterRegisterNodeForTest != nil {
			p.afterRegisterNodeForTest(ctx, req.Node, epoch)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeRegistration[req.Node] != intent.generation {
		return nodeapi.RegisterResponse{}, fmt.Errorf(
			"%w: a newer registration for node %q overtook this one after its ledger write",
			ErrSuperseded, req.Node)
	}

	n, ok := p.nodes[req.Node]
	if !ok {
		n = &node{name: req.Node, inflight: map[string]*pending{}, waiting: make(chan struct{}, 1)}
		p.nodes[req.Node] = n

		// A NAME THAT WAS FORGOTTEN TAKES ITS TOMBSTONES BACK, so a late result
		// for a command the departed process took is settled the same way whether
		// it arrives before or after this registration.
		for key, entry := range p.lateResults {
			if key.node != req.Node {
				continue
			}

			if n.abandoned == nil {
				n.abandoned = make(map[string]abandonedCmd)
			}

			n.abandoned[key.id] = entry

			delete(p.lateResults, key)
		}
	}

	// A REGISTRAR TOKEN NEVER MOVES BACKWARDS, and this has to be decided BEFORE
	// anything below it runs.
	//
	// The per-node guard makes this defensive for the allocator used in production,
	// but Registrar is an interface and the epoch still decides whether everything
	// below may treat this request as current.
	if epoch > 0 && epoch < n.ledgerEpoch {
		p.log.Warn("ignoring a registration that was overtaken by a newer one from the same "+
			"node; the newer process keeps its commands",
			"node", req.Node, "arrived_at_epoch", epoch, "current", n.ledgerEpoch)

		return p.wireResponse(negotiated, req.Node), nil
	}
	if n.incarnation != "" && n.incarnation != req.Incarnation {
		// SAID OUT LOUD, because the two causes need different fixes and look
		// identical from here. A restart is ordinary. A SECOND HOST arriving under
		// a name that is already taken is a configuration mistake — one bundle
		// copied to two machines, or one name in two config files — and the first
		// symptom otherwise is compute nobody can attribute.
		p.log.Warn("a different process has registered under this node's name; if the previous "+
			"one is still running, two hosts are sharing one identity and their compute "+
			"cannot be told apart",
			"node", req.Node, "was", n.incarnation, "now", req.Incarnation)
	}

	// A RE-REGISTRATION IS A RESTART, and its in-flight commands are lost.
	//
	// The node that took them is gone, so nothing will ever report their results.
	// They are failed with custody rather than silently dropped or retried: a
	// launch that was handed over may have started something, and the node's own
	// recovery is what finds it. Retrying here would risk a second container for
	// one job.
	for id, pend := range n.inflight {
		// TOMBSTONED, EXACTLY AS A TIMEOUT IS, AND FOR EVERY KIND.
		//
		// A LAUNCH in flight across a re-registration would otherwise report success
		// afterwards, find no inflight entry and no tombstone, and be answered 204 — while
		// the listener had already stopped heartbeating the custody it was told about.
		//
		// A DESTROY is the easy case to miss: the process that took it can succeed and be
		// superseded before it reports, and discarding that late result leaves the
		// ownership record alive after that process exits, so the plane reports custody
		// forever for a container that has already been removed.
		n.rememberAbandoned(pend.cmd, pend.incarnation, p.now(), pend.ownersBefore)

		p.answerLocked(pend, nodeapi.CommandResult{
			ID:      id,
			Custody: pend.cmd.Kind == nodeapi.CommandLaunch,
			Error: fmt.Sprintf("node %q re-registered while this command was in flight, so its "+
				"outcome is unknown", req.Node),
		})
	}

	n.inflight = map[string]*pending{}

	// AN EMPTY CLAIM DOES NOT TAKE THE NAME. An older node registering beside a
	// current one would otherwise blank the stored incarnation, after which every
	// process passes the check and the fence is gone — the same bypass as an
	// absent header, arriving through registration instead.
	if req.Incarnation != "" {
		n.incarnation = req.Incarnation
	}
	// THE NEGOTIATED VERSION IS KEPT IN BOTH PLACES, and they answer different
	// questions. The ledger's copy is what `billet status` reads, since that runs
	// in a separate process with no view of this map; this copy is what dispatch
	// consults before sending a command a host's wire may not have.
	n.wireVersion = negotiated
	p.publishRegistration(n)
	// NOR DOES IT SAY WHAT THE NAME'S PROCESS LAUNCHES, which a registration
	// claiming no incarnation does not replace. Below VersionArchitectures it
	// still clears the list, the direction that refuses rather than misplaces.
	if req.Incarnation != "" || negotiated < nodeapi.VersionArchitectures {
		n.architectures = negotiatedArchitectures(req.Architectures, negotiated)
	}
	n.provider = req.Provider
	n.guestOS = req.GuestOS
	// WHAT A NAMED PROCESS ATTACHES, said by that process: a registration claiming no
	// incarnation keeps the name's process and so does not replace what it attaches, and
	// one below the homes' wire clears it, the direction that refuses rather than sends.
	// WHETHER IT FORKS, said by every registration, named or not: a capability, not a
	// credential, and the one placement read from the same registration.
	n.forks = negotiatedWorkspaces(req.Workspaces, negotiated).Forks
	// WHETHER IT REFUSES ITS OWN ADDRESS, said by a named process for itself: one that names none
	// keeps the name's process, so it may say less of it and never more (#1437).
	n.ownAddress = ownAddressSaid(req, negotiatedWorkspaces(req.Workspaces, negotiated))
	// WHERE IT IS, said by a named process for itself, as its own address is: one that names none
	// keeps the name's process, and so its site (a browser session's start is held to it).
	if req.Incarnation != "" {
		n.site = req.Site
	}

	if req.Incarnation != "" || negotiated < nodeapi.VersionHomes {
		n.homes = nil

		if req.Incarnation != "" {
			for _, h := range negotiatedWorkspaces(req.Workspaces, negotiated).Homes {
				n.homes = append(n.homes, h.Kind)
			}
		}
	}
	if p.firstRegistered.IsZero() {
		p.firstRegistered = p.now()
	}

	n.lastSeen = p.now()

	// NEVER BACKWARDS. Expiry presents this token to its fenced ledger write, so
	// installing a stale value would leave the node live in the ledger after the
	// plane had forgotten it.
	if epoch > n.ledgerEpoch {
		n.ledgerEpoch = epoch
	}

	// INVENTORY AND ITS LEDGER CONSEQUENCE LINEARIZE WITH THIS INCARNATION.
	// A completion is allowed to treat an absent instance as gone only after the
	// quarantine resolver has made that fact durable. Keeping the resolver under
	// the plane lock prevents an old known-empty snapshot from being consumed
	// while a replacement is registering or a newer inventory is being adopted.
	n.inventoryKnown = false
	n.inventory = nil
	if req.InventoryKnown {
		if p.registrar != nil {
			if freed, err := p.registrar.ResolveQuarantineFor(
				ctx, req.Node, req.Instances, n.ledgerEpoch); err != nil {
				// Best effort: failing registration over accounting cleanup would keep
				// a healthy host out of the fleet. The exact inventory is still kept,
				// and a completion retries the same fenced reconciliation before it can
				// accept absence.
				p.log.Warn("could not reconcile quarantined capacity with what this host "+
					"reports running", "node", req.Node, "error", err)
			} else if freed > 0 {
				p.log.Info("freed capacity held for compute this host is no longer running",
					"node", req.Node, "leases", freed)
			}
		}
		p.adoptOwnershipLocked(req.Node, req.Incarnation, req.Instances, true, nil)
	}

	return p.wireResponse(negotiated, req.Node), nil
}

// wireResponse answers a registration with the version it settled on.
//
// NEGOTIATED, NOT nodeapi.Version, AND FROM EVERY RETURN PATH. The overtaken
// registration above returns early, and answering this control plane's own
// preference there would tell a node it had agreed to a version it does not
// implement — for the one registration that is least able to complain, since
// nothing further in that path runs.
func (p *Plane) wireResponse(negotiated int, node string) nodeapi.RegisterResponse {
	res := nodeapi.RegisterResponse{
		Version:         negotiated,
		MinVersion:      nodeapi.MinVersion,
		MaxVersion:      nodeapi.Version,
		LeaseTTLSeconds: int(p.ttl.Seconds()),
		PollSeconds:     int(p.poll.Seconds()),
	}

	if negotiated >= nodeapi.VersionJobLogs {
		res.LogIndexID = p.logIndexID
	}

	switch {
	case len(p.imagesAccept) == 0:
	case negotiated >= nodeapi.VersionImageAcceptance:
		res.ImagesAccept = slices.Clone(p.imagesAccept)
	default:
		p.log.Warn("this node's wire does not carry the deployment's images.accept, so it completes "+
			"guest images with its own list alone until it is upgraded", "protocol", negotiated,
			"images_accept", p.imagesAccept)
	}

	if p.macOSLimit != nil && negotiated >= nodeapi.VersionTartVerified {
		limit := p.macOSLimit(node)
		res.MacOSVMLimit = &limit
	}

	return res
}

// answerLocked delivers a result to whoever is waiting, without blocking.
//
// The channel is buffered and written once; a caller that has already given up
// leaves nobody reading, and this must not stall the plane's mutex on that.
// withdrawQueuedLaunch takes back a launch of leaseID that no node has taken, and
// reports whether it found one. ONLY ONE NO NODE HAS: a launch already handed over may
// be starting compute, and its answer is the node's to give. The queue holds only
// commands no node has taken (takeLocked moves one to inflight as it hands it over),
// and this looks in one hold of the mutex, so no poll can take it between the look
// and the removal.
//
// AND ONE NOT QUEUED YET: the listener publishes a launch before it has a slot to send
// it, so a cancellation can come first. The withdrawal is then remembered, and the
// launch is refused as it arrives (queueLocked), until the listener says that launch's
// call has returned (forgetWithdrawal); no clock ends it, since a launch can wait for a
// slot for as long as the launches ahead of it take. Only a launch some node is holding
// is not withdrawn.
func (p *Plane) withdrawQueuedLaunch(leaseID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	isLaunch := func(pend *pending) bool {
		return pend.cmd.Kind == nodeapi.CommandLaunch && pend.cmd.Lease != nil && pend.cmd.Lease.ID == leaseID
	}

	for _, n := range p.nodes {
		for _, pend := range n.inflight {
			if isLaunch(pend) {
				return false
			}
		}
	}

	for _, n := range p.nodes {
		for i, pend := range n.queue {
			if !isLaunch(pend) {
				continue
			}

			n.queue = slices.Delete(n.queue, i, i+1)
			pend.withdrawn = true
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID, Error: "withdrawn before any node took it",
			})

			return true
		}
	}

	if p.withdrawnLaunches == nil {
		p.withdrawnLaunches = make(map[string]struct{})
	}
	p.withdrawnLaunches[leaseID] = struct{}{}

	return true
}

// forgetWithdrawal drops what withdrawQueuedLaunch remembered for leaseID, once the
// launch it was for has returned.
func (p *Plane) forgetWithdrawal(leaseID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.withdrawnLaunches, leaseID)
}

func (p *Plane) answerLocked(pend *pending, res nodeapi.CommandResult) {
	select {
	case pend.done <- res:
	default:
	}
}

// ErrSuperseded means the request came from a node process that is no longer the
// registered one.
//
// TWO HOSTS UNDER ONE NAME is what this catches, and it is the shape a copied
// certificate bundle produces. Both authenticate — the certificate is genuine —
// and both claim the same node. Without this the control plane's answer to
// "whose compute is this" is whichever host polled last, and each host's
// reconciliation reasons about leases the other one owns.
var ErrSuperseded = errors.New("nodeplane: another process is registered as this node")

// ReconcileInventory frees capacity held for compute this host says it is not
// running.
//
// THE SAME PROOF AS REGISTRATION, ON A CADENCE THAT ACTUALLY MEETS IT. A lease
// is quarantined by the reaper, whose clock is the lease TTL — and a node that
// reconnects after a control-plane restart does so within seconds, long before
// the leases it was holding expire. So the inventory that arrives with a
// registration is almost always taken BEFORE the quarantine it would resolve,
// and nothing looked again.
//
// Fenced by the wire rather than by an epoch: this route refuses a superseded
// incarnation, which is a stronger statement than the registration epoch — it is
// about the process, not the registration.
func (p *Plane) ReconcileInventory(
	ctx context.Context, node, incarnation string, running []string,
) (int, error) {
	freed, err := p.reconcileInventory(ctx, node, incarnation, running)
	if err != nil {
		return freed, err
	}

	p.forgetEndedAdoptions(ctx, node, incarnation)

	return freed, nil
}

func (p *Plane) reconcileInventory(
	ctx context.Context, node, incarnation string, running []string,
) (int, error) {
	if p.registrar == nil {
		return 0, nil
	}

	// Placement reads may wait on the ledger; unrelated nodes must keep polling.
	if err := checkInventoryPlacement(ctx, node, running, p.registrar); err != nil {
		return 0, err
	}

	// THE INVENTORY, ITS FENCED LEDGER DECISION AND ITS OWNERSHIP ADOPTION ARE
	// ONE ORDERED FACT. A completion cannot consume the previous snapshot in the
	// gap, and a replacement cannot install a new incarnation while the old one
	// is terminalizing capacity under its epoch.
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, pending := p.registering[node]; pending {
		return 0, fmt.Errorf(
			"nodeplane: node %q has a registration in progress; retry this inventory after it settles",
			node)
	}

	n, ok := p.nodes[node]
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrUnregistered, node)
	}
	if err := supersededLocked(n, node, incarnation); err != nil {
		return 0, err
	}

	// THE CLEANUP IS BEST EFFORT, THE AUTHORITY IS NOT. The list's placement is judged
	// above, and an answer is what its node destroys orphans on (#1081): a failure to
	// free some unrelated quarantined lease would otherwise hold every orphan, and
	// every recovery, on the host for as long as it lasted. But the resolver's write
	// transaction is also what proves this controller still holds the claim, so a
	// failure before its body ran (the claim lost or unreadable, the transaction not
	// begun) answers nothing and adopts nothing: could-not-tell is never yes.
	freed, err := p.registrar.ResolveQuarantineFor(ctx, node, running, n.ledgerEpoch)

	switch {
	case errors.Is(err, alloc.ErrQuarantineUnresolved):
		p.log.Warn("could not reconcile quarantined capacity with what this host reports running",
			"node", node, "error", err)

		freed = 0
	case err != nil:
		return 0, err
	}
	p.adoptOwnershipLocked(node, incarnation, running, true, nil)

	return freed, nil
}

// forgetEndedAdoptions drops a withdrawn process's snapshot adoption on this node
// once the ledger says its lease ended (#374).
//
// ON PROOF, AND ONLY FOR A PROCESS THAT WITHDREW. A superseded process that did
// not withdraw may still be draining, and an ended lease does not prove its
// cleanup is done: its heartbeats and runner removal for that lease need the
// ownership, and nothing would give it back. Registration keeps a superseded
// process's adoption of a quarantined lease, because the launched set leaves
// quarantine out; when a reconciliation later ends that lease, nothing names the
// adoption again: it carries no request id, and only a registration prunes
// another process's adoptions. Left, it and the withdrawal record it keeps alive
// would outlive the lease until the node next registers. Registrar.Lease answers
// ErrLeaseNotFound for a lease that is absent or terminal, which is that proof;
// any other answer is could-not-tell and keeps the record for the next pass.
//
// The reads run outside the plane's mutex, and a record is forgotten only if it
// is still the one that was read about.
func (p *Plane) forgetEndedAdoptions(ctx context.Context, node, incarnation string) {
	if p.registrar == nil {
		return
	}

	p.mu.Lock()
	candidates := make(map[string]leaseOwner)
	for id, owner := range p.owners {
		if owner.node == node && owner.requestID == 0 && owner.incarnation != incarnation &&
			p.withdrawn[node][owner.incarnation] {
			candidates[id] = owner
		}
	}
	p.mu.Unlock()

	ended := make(map[string]leaseOwner, len(candidates))
	for id, owner := range candidates {
		if _, err := p.registrar.Lease(ctx, id); errors.Is(err, alloc.ErrLeaseNotFound) {
			ended[id] = owner
		}
	}
	if len(ended) == 0 {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for id, owner := range ended {
		if p.owners[id] == owner {
			delete(p.owners, id)
		}
	}
	p.pruneWithdrawnLocked()
}

// checkInventoryPlacement is alloc.CheckInventoryPlacement on the wire: an inventory
// naming an instance the ledger charges to another node is a verdict the node does not
// retry (ErrRefused), and every other failure is could-not-tell, which it does.
func checkInventoryPlacement(ctx context.Context, node string, ids []string, ledger alloc.InventoryLedger) error {
	err := alloc.CheckInventoryPlacement(ctx, node, ids, ledger)
	if errors.Is(err, alloc.ErrChargedElsewhere) {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}

	return err
}

// CheckIncarnation reports whether a request came from the current node process.
//
// COMPATIBILITY IS SCOPED TO NODES THAT HAVE NOT CLAIMED ONE, not to the REQUEST:
// scoping it to the request would let an absent header bypass the check entirely,
// so an older node beside a current one would never send the header and both would
// take work as the same node forever.
//
// So absence is accepted only while the registered node is also absent — a fleet
// mid-upgrade. Once a process has claimed an incarnation, every later request must
// carry it.
func (p *Plane) CheckIncarnation(name, claimed string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok || n.incarnation == "" || n.incarnation == claimed {
		return nil
	}

	if claimed == "" {
		return fmt.Errorf(
			"%w: node %q is registered by process %s and this request carried no incarnation. "+
				"An older billet is running under the same node name — upgrade it, or check "+
				"for a certificate bundle copied to two machines",
			ErrSuperseded, name, n.incarnation)
	}

	return fmt.Errorf(
		"%w: node %q is registered by process %s, and this request came from %s. Two hosts "+
			"are configured as the same node — check for a certificate bundle copied to both, "+
			"or the same node.name in two config files",
		ErrSuperseded, name, n.incarnation, claimed)
}

// ErrNotEntitled means a node asked for something no command it holds allows.
var ErrNotEntitled = errors.New("nodeplane: this node holds no command that entitles it to that")

// ownedByLocked reports whether this process is the one recorded as holding a
// request's compute.
//
// A DESTROY ONLY PROVES SOMETHING ABOUT THE PROCESS THAT RAN IT. Any other
// process answering "nothing to remove" is telling the truth about itself and
// saying nothing about the container, which is on a machine it cannot see.
func (p *Plane) ownedByLocked(requestID int64, node, incarnation string) bool {
	if incarnation == "" {
		return false
	}

	for _, owner := range p.owners {
		if owner.requestID == requestID {
			return owner.node == node && owner.incarnation == incarnation
		}
	}

	// Nothing recorded, so there is nothing to contradict and nothing to end.
	return false
}

// forgetForRequest drops the ownership of whatever lease a request was launched
// under.
//
// The listener destroys a job's compute when it completes, which is the ONLY
// signal for an ordinary successful job: its lease is then released through the
// allocator, in-process, without ever touching this wire. Without this, every
// completed job left an entry for the life of the installation.
//
// ONLY THE RECORDS MADE BY THE TIME upTo (Plane.ownerSeq when the destroy that proves
// it was taken): a launch of the same request delivered after that destroy ran
// after it, on compute the destroy never touched, and forgetting its record would
// leave its compute owned by no process.
func (p *Plane) forgetForRequest(requestID int64, upTo uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.forgetForRequestLocked(requestID, upTo)
}

func (p *Plane) forgetForRequestLocked(requestID int64, upTo uint64) {
	for id, owner := range p.owners {
		if owner.requestID == requestID && owner.seq <= upTo {
			delete(p.owners, id)
		}
	}
}

// forgetForRequestOn is forgetForRequest for a destroy asked of every node, each of
// which took it at its own moment: a record on a node is forgotten up to when that
// node took it, and one no delivery made (seq zero) wherever it is.
func (p *Plane) forgetForRequestOn(requestID int64, upTo map[string]uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for id, owner := range p.owners {
		if owner.requestID != requestID {
			continue
		}

		if took, answered := upTo[owner.node]; owner.seq == 0 || answered && owner.seq <= took {
			delete(p.owners, id)
		}
	}
}

// forgetOwnedBy drops a lease's record if it still names this process, and reports
// whether nothing else holds it: false when a claim landed while a destroy was out, whose
// answer then says nothing about the claimant's compute. ONE HOLD OF THE MUTEX, because a
// claim landing between a comparison and a forgetting would be the record removed.
func (p *Plane) forgetOwnedBy(node, leaseID, incarnation string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	owner, owned := p.owners[leaseID]
	if !owned {
		return true
	}

	if owner.node != node || owner.incarnation != incarnation {
		return false
	}

	delete(p.owners, leaseID)

	return true
}

// tookCommand reports which process was handed this command.
func (p *Plane) tookCommand(pend *pending) (string, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return pend.incarnation, pend.ownersBefore
}

// OwnerOfRequest reports which process holds the compute a request was launched
// under, and whether that process is still the node's current one.
//
// A DESTROY IS ONLY CONFIRMED BY THE PROCESS THAT HAS THE CONTAINER. The wire
// broadcasts to whoever is polling, which is the CURRENT incarnation — so a
// superseded process draining its custody is never asked, answers nothing, and
// its replacement reports the destroy as done because it genuinely has nothing
// to remove. Believing that answer releases the lease under a live job.
func (p *Plane) OwnerOfRequest(requestID int64) (RequestOwner, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, owner := range p.owners {
		if owner.requestID != requestID {
			continue
		}

		n, live := p.nodes[owner.node]

		return RequestOwner{
			Node:        owner.node,
			Incarnation: owner.incarnation,
			Current:     live && n.incarnation == owner.incarnation,
		}, true
	}

	return RequestOwner{}, false
}

// OwnerOfLease reports the process that adopted or launched one fenced lease.
func (p *Plane) OwnerOfLease(leaseID string) (RequestOwner, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, ok := p.owners[leaseID]
	if !ok {
		return RequestOwner{}, false
	}
	n, live := p.nodes[owner.node]

	return RequestOwner{
		Node: owner.node, Incarnation: owner.incarnation,
		Current: live && n.incarnation == owner.incarnation,
	}, true
}

// RequestOwner is the process holding a request's compute, and whether it is
// still the one its node's commands reach.
type RequestOwner struct {
	Node string
	// Incarnation is the process itself, which is what a destroy's confirmation
	// must be compared against.
	//
	// CURRENCY IS A SNAPSHOT AND CANNOT BE TRUSTED LATER. It is read before the
	// command is dispatched and can change while the command is in flight: a
	// replacement registers, TAKES the destroy, truthfully reports it has nothing
	// to remove, and a decision made on the earlier reading treats that as the
	// owner confirming. The lease is released under a live container.
	Incarnation string
	// Current is false for a superseded process that is draining: it does not
	// poll, so it never sees a destroy and cannot confirm one. Useful for
	// deciding whether to bother asking, never for deciding who answered.
	Current bool
}

// ForgetLease drops the ownership record for a lease that has ended.
//
// BOUNDED, because the alternative is one map entry per job for the life of the
// installation. A node that never goes quiet is never expired, so nothing else
// would ever remove them.
func (p *Plane) ForgetLease(node, leaseID string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if owner, ok := p.owners[leaseID]; ok && owner.node == node {
		delete(p.owners, leaseID)
	}
}

// AdoptOwnership records that this process is responsible for leases the ledger
// already places on its node.
//
// A CONTROL PLANE RESTART FORGETS EVERYTHING, and a superseded process then
// cannot finish. The sequence: a node is holding compute, the plane restarts, the
// node re-registers and adopts what it finds, a second host supersedes it — and
// the new plane never saw the launch, so it has no owner for that lease. The
// draining process is refused its own release, custody is never given up, and
// the drain runs forever.
//
// The ledger knows what it forgot: a lease bound to this node and still open is
// this node's, and the process registering now is the one holding it.
func (p *Plane) AdoptOwnership(node, incarnation string, leaseIDs []string) {
	p.AdoptOwnershipKeeping(node, incarnation, leaseIDs, nil)
}

// AdoptOwnershipKeeping is AdoptOwnership for the registration handler, whose ids
// are the ledger's launched set plus the process's report, with keep the leases
// the ledger holds in quarantine. keep is never adopted; it only stops another
// process's adoption of a quarantined lease being pruned as ended, because the
// launched set leaves quarantine out and a still-draining process would lose the
// right to maintain or release that compute.
func (p *Plane) AdoptOwnershipKeeping(node, incarnation string, leaseIDs []string, keep map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.adoptOwnershipLocked(node, incarnation, leaseIDs, false, keep)
}

// AdoptOwnershipWithInventory atomically restores owners and records whether
// the registering process supplied a complete provider inventory.
func (p *Plane) AdoptOwnershipWithInventory(
	node, incarnation string,
	leaseIDs []string,
	inventoryKnown bool,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.adoptOwnershipLocked(node, incarnation, leaseIDs, inventoryKnown, nil)
}

func (p *Plane) adoptOwnershipLocked(
	node, incarnation string,
	leaseIDs []string,
	inventoryKnown bool,
	keep map[string]bool,
) {
	n := p.nodes[node]
	if n == nil || n.incarnation != incarnation {
		return
	}
	if inventoryKnown {
		n.inventoryKnown = true
		n.inventory = make(map[string]bool, len(leaseIDs))
		for _, id := range leaseIDs {
			n.inventory[id] = true
		}
	}

	if p.owners == nil {
		p.owners = make(map[string]leaseOwner, len(leaseIDs))
	}

	open := make(map[string]bool, len(leaseIDs))

	for _, id := range leaseIDs {
		open[id] = true

		if incarnation == "" {
			continue
		}

		// GAPS ONLY, never a claim. Every registration runs this, so overwriting
		// would let a REPLACEMENT take ownership of the leases the process it
		// superseded is still draining — which is the exact situation this exists
		// to survive. A lease already attributed to a process stays with it; the
		// current incarnation is permitted anyway, by name.
		//
		// EXCEPT FROM A PROCESS THAT WITHDREW, and only on the process's own
		// report (#374). inventoryKnown is set exactly where leaseIDs is what this
		// process says it holds, at registration and at every reconciliation, never
		// where it is the ledger's launched set. Withdrawal is the process saying,
		// authenticated and fenced to its incarnation, that it will never poll
		// again, so nothing of it is still draining, and the report is the
		// observation that the compute is on this process's host: a host sharing
		// the name that does not report the lease never becomes what a completion's
		// destroy reaches. The request id moves too, so the destroy that ends the
		// job still ends the ownership.
		owner, taken := p.owners[id]
		switch {
		case !taken:
			p.owners[id] = leaseOwner{node: node, incarnation: incarnation}
		case inventoryKnown && owner.node == node && owner.incarnation != incarnation &&
			p.withdrawn[node][owner.incarnation]:
			p.owners[id] = leaseOwner{node: node, incarnation: incarnation, requestID: owner.requestID, seq: owner.seq}
		}
	}

	// AND STALE ADOPTIONS ARE DROPPED — but ONLY adoptions.
	//
	// An entry adopted from a snapshot carries no request id, so nothing can ever
	// name it again: no destroy matches it, and this map outlives node expiry. A
	// lease that ends between the read and the adopt leaves exactly that, and
	// repeated races accumulate them forever.
	//
	// A record created by DELIVERY is a different thing and must not be touched
	// here. Absence from the snapshot does not prove terminality: LaunchedLeaseIDs
	// reports only phases that may have compute, so a lease that was delivered and is
	// still `assigned` is legitimately missing — and deleting its owner would let
	// somebody else answer a destroy for a container that is about to exist.
	//
	// Runs even for an empty snapshot: one-to-zero is exactly the shape that
	// strands an entry for the life of the process.
	//
	// A REPORT SPEAKS ONLY FOR THE PROCESS THAT SENT IT. With inventoryKnown the
	// ids are this process's own report, and pruning a superseded process's
	// adoption on it let the ledger's launched set hand that lease to the
	// replacement a moment later, so a replacement reporting nothing answered its
	// destroy with a no-op over a guest still running elsewhere. Without it the
	// ids include the ledger's launched set (the registration handler's call),
	// and keep its quarantined set, so another process's snapshot adoption missing
	// from both is a lease the ledger no longer holds open on this node: pruned,
	// or a withdrawn process's stale adoption, and its withdrawal record, would
	// outlive everything that could ever name it. Quarantine is the case the
	// launched set alone gets wrong: it leaves quarantine out.
	for id, owner := range p.owners {
		if owner.node != node || owner.requestID != 0 || open[id] {
			continue
		}
		if owner.incarnation == incarnation || (!inventoryKnown && !keep[id]) {
			delete(p.owners, id)
		}
	}

	p.pruneWithdrawnLocked()
}

// CustodyClaim is a lease a superseded process says it holds, which the ledger
// places on its node, and the request the ledger says it was launched under.
type CustodyClaim struct {
	LeaseID   string
	RequestID int64
}

// ClaimCustody records that a superseded process holds these leases, restoring on
// this plane what the plane that gave them to it knew (#685). OWNERSHIP DOES NOT
// SURVIVE A CONTROLLER: a promoted or restarted plane either has no owner for a
// lease, or has as its owner the node's current process, adopted from the ledger's
// launched set at its registration, and would refuse the process that runs the
// compute its own lease. An adoption is a guess from the ledger, and the claim is the
// word of a process that holds the compute, so the claim wins; the current process
// may hold the compute too, on a shared machine or a remote backend, and goes on
// being admitted to it as the node's current process, which is the state a
// supersession on the plane before left them in.
//
// A claim takes nothing another process was given. A launch this plane delivered
// stays with the process it went to, an earlier claim or adoption by a process that
// is not current stays with it, and another host's lease stays that host's. Each is
// not granted, and asked again.
//
// It answers what the claimant now holds, and which of those this call recorded.
func (p *Plane) ClaimCustody(node, incarnation string, claims []CustodyClaim) ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.owners == nil {
		p.owners = make(map[string]leaseOwner, len(claims))
	}

	current := p.nodes[node]

	held := make([]string, 0, len(claims))
	added := make([]string, 0, len(claims))

	for _, claim := range claims {
		id := claim.LeaseID
		owner, taken := p.owners[id]

		switch {
		case !taken:
		case owner.node != node:
			continue
		case owner.incarnation == incarnation:
			// ITS OWN ADOPTION CARRIES NO REQUEST, from a registration it made before it
			// learned it was superseded, and a destroy cannot find it without one.
			if owner.requestID == 0 {
				owner.requestID = claim.RequestID
				p.owners[id] = owner
			}

			held = append(held, id)

			continue
		case owner.requestID != 0:
			continue
		case current == nil || current.incarnation != owner.incarnation:
			continue
		}

		p.owners[id] = leaseOwner{node: node, incarnation: incarnation, requestID: claim.RequestID, seq: owner.seq}
		held = append(held, id)
		added = append(added, id)
	}

	return held, added
}

// MayMutateLease reports whether this process may change a lease's fate.
//
// THE CURRENT PROCESS, OR THE ONE THAT WAS GIVEN THE LAUNCH. Anything else is a
// host acting on work it was never handed — which, between a superseded
// incarnation and its replacement, means releasing capacity that another host's
// container is still using.
func (p *Plane) MayMutateLease(node, incarnation, leaseID string) error {
	_, err := p.AuthorizeLease(node, incarnation, leaseID)

	return err
}

// AuthorizeLease is MayMutateLease that also says WHY it admitted: true when
// the process is the recorded owner of the lease, false when it is merely the
// node's current process with nothing recorded against the lease.
//
// ONE SNAPSHOT, BECAUSE THE TWO ANSWERS DECIDE DIFFERENT THINGS. An admission
// by ownership needs no further check; an admission by membership alone must
// be followed by the ledger's word on where the lease is placed (or, for an
// ended lease, whose job it was). Answering the second question from a second
// acquisition of the lock let an owner recorded in between — a replacement
// adopting the lease — turn "current but ownerless" into "recorded", and the
// ledger check was skipped for a lease another host's compute was still on.
func (p *Plane) AuthorizeLease(node, incarnation, leaseID string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// OWNERSHIP IS CHECKED BEFORE MEMBERSHIP, and that order is the fix. A
	// draining process outlives its replacement by design; when the replacement
	// goes silent the node record is forgotten, and requiring membership first
	// refused the drain the right to renew its own lease at exactly the moment
	// nothing else could. The lease then expired under compute that was still
	// running.
	owner, owned := p.owners[leaseID]
	if owned && owner.node == node && owner.incarnation == incarnation {
		return true, nil
	}

	// AND AN OWNER THAT NAMES ANOTHER HOST ENDS IT HERE, rather than falling
	// through to the membership check below — which admitted any current node for
	// any lease id, because being registered proves which host you are and says
	// nothing about what work you were given. EntitledToLaunch draws that line for
	// JIT credentials; this is the same line for a lease's fate.
	//
	// Lease ids are not secret — provider.InstanceName puts them in the runner
	// name, which the organisation's runner list shows — so this was reachable by
	// reading a web page: release somebody else's lease, and the ledger frees vCPU
	// that a container on another machine is still using.
	if owned && owner.node != node {
		return false, fmt.Errorf(
			"%w: lease %s was given to node %q and this request came from %q. A node may "+
				"change the fate only of work it was handed",
			ErrSuperseded, leaseID, owner.node, node)
	}

	n, ok := p.nodes[node]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrUnregistered, node)
	}

	// COMPATIBILITY IS SCOPED TO THE NODE, NOT THE REQUEST — the same correction
	// CheckIncarnation needed last round, and I did not apply it here or to
	// EntitledToLaunch. Accepting an empty claim unconditionally makes the header
	// optional, and an optional fence is no fence: a superseded process simply
	// stops sending it, reads a lease id and epoch through the open routes, and
	// releases the replacement's lease.
	if n.incarnation == "" || n.incarnation == incarnation {
		return false, nil
	}

	return false, fmt.Errorf(
		"%w: node %q is registered by process %s, this request came from %s, and that process "+
			"was not given lease %s. A superseded process may maintain what it already holds "+
			"and nothing else",
		ErrSuperseded, node, n.incarnation, incarnation, leaseID)
}

// EntitledToLaunch reports whether a node is currently executing a launch for
// this lease.
//
// A REGISTERED NODE IS NOT AN ENTITLED ONE, and conflating the two left the JIT
// endpoint open to anything holding a node certificate. A registration proves
// which host you are; it says nothing about what work you were given. Without
// this, a compromised host could ask for runner registrations in a loop — for
// any scale set, under any name — and start runners that billet never escrowed
// capacity for, never tracked, and never tears down. That contradicts the one
// containment property the design claims: that compromising a compute host does
// not let it mint runners.
//
// The lease id carries the entitlement because it is already in the runner name
// billet chooses (see provider.InstanceName), so a node can only ask for the
// registration belonging to the launch it was actually told to perform. The
// launch's tier and epoch come back: the epoch is the fence a write on the
// launch's behalf presents, so a lease reclaimed since the command was given
// refuses it.
func (p *Plane) EntitledToLaunch(node, incarnation, leaseID string) (string, int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[node]
	if !ok {
		return "", 0, fmt.Errorf("%w: %s", ErrUnregistered, node)
	}

	for _, pend := range n.inflight {
		if pend.cmd.Kind != nodeapi.CommandLaunch || pend.cmd.Lease == nil {
			continue
		}

		// THE PROCESS THAT WAS GIVEN THE COMMAND, not merely the node that was.
		// The JIT route stays open to a superseded process on purpose — a launch it
		// began must be able to finish — and looking the entitlement up by name
		// alone would hand it the CURRENT process's work instead. A long poll
		// admitted before supersession can still wake afterwards holding a command,
		// so this is reachable without anything hostile happening.
		//
		// An EMPTY claim does not match a command that has an owner. Treating it as
		// a wildcard made the header optional, which let a process mint the
		// registration for somebody else's in-flight launch by simply omitting it.
		if pend.incarnation != "" && pend.incarnation != incarnation {
			continue
		}

		if pend.cmd.Lease.ID == leaseID {
			// THE TIER COMES BACK, because the lease id alone is not the whole
			// entitlement. A node holding an ordinary launch could otherwise ask for
			// a registration in ANOTHER scale set — the lease check passes, and the
			// runner it starts joins a tier with different labels, different jobs and
			// possibly different secrets. The caller resolves this tier's own set and
			// refuses anything else.
			return pend.cmd.Lease.Tier, pend.cmd.Lease.Epoch, nil
		}
	}

	return "", 0, fmt.Errorf(
		"%w: node %q was not given a launch for lease %s, so it may not mint a runner "+
			"registration for it", ErrNotEntitled, node, leaseID)
}

// maxAbandoned bounds what one node's tombstones can cost.
//
// A node whose launches all outlast the command timeout would otherwise grow
// this without limit. Losing the OLDEST entry is the right sacrifice: the newer
// ones are the launches still likely to report.
const maxAbandoned = 1024

// Seen records that a node just spoke, whatever it said.
//
// EVERY REQUEST IS EVIDENCE OF LIFE. The node's command loop is synchronous, so
// if Recover, Sweep or Tend wedges it never reaches Poll again — while its
// custody janitor keeps heartbeating perfectly well. Taking liveness only from
// Poll and Result would let each heartbeat run expiry, so the same call that
// proved the node alive would declare it dead, and every later heartbeat would
// be refused as unregistered while its leases expired.
//
// Command eligibility is bounded by the command timeout, which is the right
// instrument for a node that takes work and never answers. Membership is bounded
// by silence, which is the right instrument for a node that has gone.
func (p *Plane) Seen(name, incarnation string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return
	}

	// ONLY THE CURRENT PROCESS VOUCHES FOR THE NODE. A superseded one draining its
	// custody keeps talking for as long as its job runs, and counting that as
	// liveness kept a DEAD replacement in the fleet: the plane went on choosing
	// that node, every launch it sent waited out the command timeout, and the
	// tier was effectively down for the length of somebody else's job.
	//
	// The draining process is not being disbelieved — its heartbeats and results
	// are still accepted. It simply is not evidence that the node is available
	// for work, because it is the one process that has been told it is not.
	if !currentLocked(n, incarnation) {
		return
	}

	n.lastSeen = p.now()
}

// NegotiatedWire is the version the process currently registered as node
// settled on. False means this plane does not know: no registration, one that
// predates the negotiated wire, or a request from a process that is not the
// current one (a superseded process draining its custody).
func (p *Plane) NegotiatedWire(node, incarnation string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[node]
	if !ok || !currentLocked(n, incarnation) || n.wireVersion <= 0 {
		return 0, false
	}

	return n.wireVersion, true
}

// Nodes reports the registered node names, for diagnostics.
func (p *Plane) Nodes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.expireStaleLocked()

	out := make([]string, 0, len(p.nodes))
	for name := range p.nodes {
		out = append(out, name)
	}

	return out
}

// Poll blocks until a command is available for this node, the context ends, or
// the poll window closes.
//
// THE "NOTHING TO DO" CASE IS A BOOL, NOT A NIL. Returning a nil command with a
// nil error would make the ordinary outcome of an idle fleet indistinguishable
// from a bug at every call site, and this codebase has already rejected that
// shape twice — in the provider's Find and in the deployment lock — for the same
// reason: it is the return value that gets logged as a shrug.
//
// An empty command with ok=false is how a quiet poll ends. The node re-polls
// immediately; that is not an error and must not be treated as one.
func (p *Plane) Poll(ctx context.Context, nodeName, incarnation string, holding ...string,
) (nodeapi.Command, bool, error) {
	p.mu.Lock()

	n, ok := p.nodes[nodeName]
	if !ok {
		p.mu.Unlock()

		return nodeapi.Command{}, false, ErrUnregistered
	}

	// CHECKED BEFORE EVERY HANDOVER, not only after a wait. The HTTP guard runs
	// before this function takes the mutex, so a supersession can land in between
	// and the fast path would hand a queued command to a process that no longer
	// owns the name — which then becomes that lease's recorded owner and holds a
	// genuine entitlement to mint its runner.
	if err := supersededLocked(n, nodeName, incarnation); err != nil {
		p.mu.Unlock()

		return nodeapi.Command{}, false, err
	}

	n.lastSeen = p.now()

	if cmd, took := p.takeLocked(n, incarnation, holding); took {
		p.mu.Unlock()

		return cmd, true, nil
	}

	wait := n.waiting
	n.waiters++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()

		if n, ok := p.nodes[nodeName]; ok {
			n.waiters--
		}

		p.mu.Unlock()
	}()

	timer := time.NewTimer(p.poll)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nodeapi.Command{}, false, ctx.Err()
		case <-timer.C:
			return nodeapi.Command{}, false, nil
		case <-wait:
		}

		cmd, took, err := p.takeAfterWake(nodeName, incarnation, holding)
		if err != nil || took {
			return cmd, took, err
		}

		// A WAKE THAT FOUND NOTHING WAITS ON. The signal is one slot sent without
		// blocking whenever a command is queued, so a command an earlier poll took
		// without waiting leaves it behind, and this poll would otherwise answer
		// empty at once instead of waiting out its window (#188).
	}
}

// takeAfterWake takes the node's next command once a poll has been woken,
// checking again that the poller still owns the name.
func (p *Plane) takeAfterWake(nodeName, incarnation string, holding []string) (nodeapi.Command, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[nodeName]
	if !ok {
		return nodeapi.Command{}, false, ErrUnregistered
	}

	// AND AGAIN AFTER WAITING, because a long poll is admitted at the start and
	// answered at the end, and a supersession can land between the two.
	if err := supersededLocked(n, nodeName, incarnation); err != nil {
		return nodeapi.Command{}, false, err
	}

	cmd, took := p.takeLocked(n, incarnation, holding)

	return cmd, took, nil
}

// currentLocked reports whether this request speaks for the node's live process.
//
// AN EMPTY CLAIM IS NOT CURRENT once a process has claimed the name — the third
// place this needed saying. Treating it as eligible let a superseded process
// drop the header and keep a dead replacement schedulable indefinitely, simply
// by submitting results nobody asked for.
func currentLocked(n *node, incarnation string) bool {
	return n.incarnation == "" || n.incarnation == incarnation
}

// supersededLocked reports whether this process has lost the node's name.
//
// One place, so the fast path and the woken path cannot drift — they already had,
// which is how a queued command reached a process that no longer owned the name.
func supersededLocked(n *node, name, incarnation string) error {
	if n.incarnation == "" || n.incarnation == incarnation {
		return nil
	}

	return fmt.Errorf(
		"%w: node %q is registered by process %s and this request came from %s",
		ErrSuperseded, name, n.incarnation, incarnation)
}

// lostDestroyLocked returns a destroy this process was given and has not answered.
//
// A PROCESS THAT POLLS AGAIN HAS LOST IT, UNLESS IT NAMES IT. A node below
// VersionDestroysBeside runs a destroy in line and reports it before its next poll,
// so an unanswered one means the answer never came or the command never arrived;
// one at or above it may run destroys beside its loop and names each it holds in
// holding (HeaderDestroysRunning), and only those it does not name are lost: a long poll the node had abandoned, whose
// handler the server had not yet seen go, can take a command and write it to a
// closed connection. That happens when a node turns from its ordinary loop to a
// drain, and without this the destroy waited out the whole command timeout
// while the process that should run it polled beside it. A destroy is addressed
// by request id and is idempotent, so giving it again is safe; a launch or an
// upgrade is not, and is never given twice.
func lostDestroyLocked(n *node, incarnation string, holding []string) (nodeapi.Command, bool) {
	if incarnation == "" {
		return nodeapi.Command{}, false
	}

	var lost *pending

	for _, pend := range n.inflight {
		if pend.cmd.Kind != nodeapi.CommandDestroy || pend.incarnation != incarnation {
			continue
		}

		// A DESTROY THE NODE SAYS IT HOLDS IS NOT LOST: it is running beside the
		// node's loop, or queued there (VersionDestroysBeside).
		if slices.Contains(holding, pend.cmd.ID) {
			continue
		}

		if lost == nil || pend.cmd.ID < lost.cmd.ID {
			lost = pend
		}
	}

	if lost == nil {
		return nodeapi.Command{}, false
	}

	return lost.cmd, true
}

// takeLocked moves the first eligible command into flight, recording who took
// it. A launch is rendered for one provider before it enters this queue, so a
// replacement process using another provider gets a clean failure rather than
// a command it cannot interpret.
func (p *Plane) takeLocked(n *node, incarnation string, holding []string) (nodeapi.Command, bool) {
	if cmd, lost := lostDestroyLocked(n, incarnation, holding); lost {
		return cmd, true
	}

	// HELD BACK, AND LEFT IN THE QUEUE IN ORDER: a destroy past the most a node holds
	// (nodeapi.MaxDestroysRunning), a launch of a request whose destroy is out, and
	// everything of a request behind one of its own held back. A node may run destroys
	// beside its loop (VersionDestroysBeside): one given more than its poll names would
	// have the rest given back as lost on every poll, and a launch given while its
	// request's destroy runs could be torn down by it, since a destroy names a request.
	// NOTHING ELSE THAT IS NOT A LAUNCH OR A DESTROY passes a command held back, but a
	// log read or a terminal: an inventory or an upgrade is fenced on what was
	// dispatched before it. A node that
	// runs commands one at a time has at most one destroy out, and polls only once it
	// is answered.
	//
	// OUT IS WHAT THIS PLANE GAVE AND WHAT THE NODE SAYS IT HOLDS, together: a destroy
	// answered, or given up on after its timeout, can still be in the node's hands
	// until its report's reply reaches it, and this poll names it.
	out := map[string]bool{}
	for _, id := range holding {
		out[id] = true
	}
	destroying := map[int64]bool{}
	for _, pend := range n.inflight {
		if pend.cmd.Kind == nodeapi.CommandDestroy {
			out[pend.cmd.ID] = true
			destroying[pend.cmd.RequestIDOf()] = true
		}
	}
	destroysOut := len(out)
	behind := map[int64]bool{}
	heldBack, barrier := false, false

	for i := 0; i < len(n.queue); {
		pend := n.queue[i]
		request := pend.cmd.RequestIDOf()
		ordered := pend.cmd.Kind == nodeapi.CommandLaunch || pend.cmd.Kind == nodeapi.CommandDestroy
		// A LOG READ, A TERMINAL OR A WORKSPACE COMMAND touches no job lease and names
		// no request, so nothing a request holds back holds it back, and it holds back
		// nothing.
		independent := pend.cmd.Kind == nodeapi.CommandReadLog || pend.cmd.Kind == nodeapi.CommandAttach ||
			nodeapi.IsWorkspaceCommand(pend.cmd.Kind)

		switch {
		case independent:
		case barrier, heldBack && (!ordered || request == 0):
			// A BARRIER BEHIND A COMMAND HELD BACK, and everything behind it but the
			// independent, stays.
			barrier = true
			i++

			continue
		case request == 0 || !ordered:
		case behind[request],
			pend.cmd.Kind == nodeapi.CommandDestroy && destroysOut >= nodeapi.MaxDestroysRunning,
			pend.cmd.Kind == nodeapi.CommandLaunch && destroying[request]:
			behind[request] = true
			heldBack = true
			i++

			continue
		}

		n.queue = slices.Delete(n.queue, i, i+1)

		if pend.expectedIncarnation != "" && pend.expectedIncarnation != incarnation {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q process %s replaced the bound holder %s before taking this command",
					n.name, incarnation, pend.expectedIncarnation),
			})

			continue
		}

		if pend.minWire > 0 && n.wireVersion < pend.minWire {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q now speaks wire %d, and this command needs %d; "+
					"it was not delivered", n.name, n.wireVersion, pend.minWire),
			})

			continue
		}

		if pend.arch != "" && !slices.Contains(n.architectures, pend.arch) {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q now reports launching %v, and this command needs %s; "+
					"it was not delivered", n.name, n.architectures, pend.arch),
			})

			continue
		}

		if pend.needsOwnAddress && n.ownAddress != nodeapi.OwnAddressRefused {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q's process has not said it refuses its own public address, which this "+
					"deployment requires of a host of workspaces, browser sessions and golden builds; it was not "+
					"delivered", n.name),
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
			})

			continue
		}

		if pend.needsBrowserSite && p.browserSites != nil && (n.site == "" || !slices.Contains(p.browserSites, n.site)) {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q is registered at a site server.browsers.sites does not name, and this "+
					"browser session's start runs only at one it names; it was not delivered", n.name),
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
			})

			continue
		}

		if pend.needsForks && !n.forks {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID:        pend.cmd.ID,
				Error:     fmt.Sprintf("node %q's process does not fork a workspace, and this command needs it; it was not delivered", n.name),
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true},
			})

			continue
		}

		if pend.home != "" && !slices.Contains(n.homes, pend.home) {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q now attaches no %s home, and this command carries one; it was not "+
					"delivered", n.name, pend.home),
			})

			continue
		}

		if pend.expectedProvider != "" && pend.expectedProvider != n.provider {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q changed provider from %s to %s after dispatch and "+
					"before taking this command", n.name, pend.expectedProvider, n.provider),
			})

			continue
		}

		// A SAVE IS GIVEN THE TIME LEFT TO ITS BOUND AS IT IS TAKEN, and one past it is not
		// taken at all: its session is released without it meanwhile.
		if !pend.saveBy.IsZero() {
			left := pend.saveBy.Sub(p.now())
			if left <= 0 || pend.cmd.Workspace == nil || pend.cmd.Workspace.Browser == nil {
				p.answerLocked(pend, nodeapi.CommandResult{
					ID:    pend.cmd.ID,
					Error: "the save's bound passed before a node process took it; it was not delivered",
				})

				continue
			}

			browser := *pend.cmd.Workspace.Browser
			browser.SaveWithin = max(left.Milliseconds(), 1)

			ws := *pend.cmd.Workspace
			ws.Browser = &browser
			pend.cmd.Workspace = &ws
		}

		// A PROBE IS GIVEN NO MORE THAN THE TIME LEFT TO ITS BOUND AS IT IS TAKEN, and one with
		// less than the shortest probe left is not taken at all: its keep-alive has moved on.
		if !pend.probeBy.IsZero() {
			left := pend.probeBy.Sub(p.now())
			if left < guestbrowser.MinProbeWithin || pend.cmd.Workspace == nil || pend.cmd.Workspace.Browser == nil ||
				pend.cmd.Workspace.Browser.Probe == nil {
				p.answerLocked(pend, nodeapi.CommandResult{
					ID:    pend.cmd.ID,
					Error: "the probe's bound passed before a node process took it; it was not delivered",
				})

				continue
			}

			probe := *pend.cmd.Workspace.Browser.Probe
			probe.Within = min(probe.Within, left.Milliseconds())

			browser := *pend.cmd.Workspace.Browser
			browser.Probe = &probe

			ws := *pend.cmd.Workspace
			ws.Browser = &browser
			pend.cmd.Workspace = &ws
		}

		pend.delivered = true
		pend.incarnation = incarnation
		pend.takenLedgerEpoch = n.ledgerEpoch
		pend.ownersBefore = p.ownerSeq
		n.inflight[pend.cmd.ID] = pend

		// THE LEASE FOLLOWS THE PROCESS THAT WAS GIVEN IT. This is what lets a
		// superseded incarnation keep maintaining the launch it began — and stops it
		// touching one it was not given, which shares its node name and its
		// certificate and is otherwise indistinguishable.
		if pend.cmd.Kind == nodeapi.CommandLaunch && pend.cmd.Lease != nil && incarnation != "" {
			if p.owners == nil {
				p.owners = make(map[string]leaseOwner)
			}

			p.ownerSeq++
			p.owners[pend.cmd.Lease.ID] = leaseOwner{
				seq:         p.ownerSeq,
				node:        n.name,
				incarnation: incarnation,
				requestID:   pend.cmd.RequestIDOf(),
			}
		}

		return pend.cmd, true
	}

	return nodeapi.Command{}, false
}

// Result records what a node made of a command.
func (p *Plane) Result(nodeName, incarnation string, res nodeapi.CommandResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[nodeName]
	if !ok {
		// A NODE THAT IS GONE CAN STILL BE HEARD FROM ONCE: a report on the wire
		// before a withdrawal, or the late answer to a command that had already
		// timed out when silence forgot the node. The tombstones that outlived
		// its record say whether this is that report, and a match is settled
		// exactly as it would have been a moment earlier.
		key := lateResult{node: nodeName, id: res.ID}

		if entry, abandoned := p.lateResults[key]; abandoned {
			delete(p.lateResults, key)

			return p.settleAbandonedLocked(nodeName, entry, res)
		}

		return ErrUnregistered
	}

	// THE RESULT IS ACCEPTED FROM ANY PROCESS — it is the handover itself — but
	// only the CURRENT one is evidence that this node can be given work. A
	// superseded process draining its custody reports for as long as its job runs,
	// and counting that as liveness kept a dead replacement in the fleet.
	if currentLocked(n, incarnation) {
		n.lastSeen = p.now()
	}

	pend, ok := n.inflight[res.ID]
	if !ok {
		// A LAUNCH THE PLANE GAVE UP ON IS DIFFERENT FROM ONE NOBODY IS WAITING
		// FOR. Abandoning a delivered launch tells the listener "the node has
		// custody", and the listener stops heartbeating on the strength of it. If
		// that launch then succeeds and reports, answering with a shrug leaves the
		// container running under a lease nothing renews.
		if entry, abandoned := n.abandoned[res.ID]; abandoned {
			delete(n.abandoned, res.ID)

			return p.settleAbandonedLocked(nodeName, entry, res)
		}

		// Otherwise ordinary: the caller may have timed out on a command that is
		// not a launch, or the node may be reporting again after a reconnect.
		// Refusing would make a node retry something already accounted for.
		return nil
	}

	delete(n.inflight, res.ID)

	// A DESTROY ANSWERED MAY FREE WHAT takeLocked HELD BACK behind it, which a poll
	// parked now would otherwise not see until its window ended. A signal, not a
	// queue, as dispatch sends it.
	if pend.cmd.Kind == nodeapi.CommandDestroy && len(n.queue) > 0 {
		select {
		case n.waiting <- struct{}{}:
		default:
		}
	}

	// OWNERSHIP OUTLIVES THE COMMAND, and tying it to the command was a way to
	// lose a container. A launch that SUCCEEDS leaves a container running; deleting
	// the owner then let a second host register, take the lease through
	// AdoptOwnership, and refuse the process that is actually running it when it
	// later takes custody. A completion routed to the new owner finds nothing,
	// reports success, and the lease is released under a live job.
	//
	// So a successful launch KEEPS its owner, and the record ends where the
	// compute does: when the listener destroys it (destroyLocked below) or the
	// node releases it over the wire.
	//
	// A launch that FAILED without custody started nothing, so there is nothing
	// left to own.
	if pend.cmd.Kind == nodeapi.CommandLaunch && pend.cmd.Lease != nil &&
		!res.OK && !res.Custody {
		delete(p.owners, pend.cmd.Lease.ID)
	}

	p.answerLocked(pend, res)

	return nil
}

// drainingRecorder is the ledger's half of a node saying it is draining.
// Optional, like the provider capabilities: the allocator implements it, and a
// registrar that does not leaves the plane dispatching to the refusal, as before.
type drainingRecorder interface {
	NodeDraining(ctx context.Context, name string, epoch int64, incarnation string) error
}

// markDraining takes a host out of placement after its process refused a launch
// because it is draining. The process stays registered and polled, so the
// destroys and completions its running work needs still reach it; the ledger
// mark is cleared by its next registration.
//
// FENCED TO THE PROCESS THAT REFUSED, captured when it took the command. The
// node entry's current fence would be wrong: a replacement registering between
// the refusal and this call would be marked draining in its place, and it may
// poll for weeks without registering again to clear the mark.
//
// BEST EFFORT. A mark that does not land leaves the host placeable, which is how
// it behaved before: the next launch is refused again and tries again.
func (p *Plane) markDraining(ctx context.Context, name string, pend *pending) {
	recorder, ok := p.registrar.(drainingRecorder)
	if !ok || pend.incarnation == "" || pend.takenLedgerEpoch == 0 {
		return
	}

	if err := recorder.NodeDraining(ctx, name, pend.takenLedgerEpoch, pend.incarnation); err != nil {
		if !errors.Is(err, alloc.ErrWithdrawalStale) {
			p.log.Warn("a node refused a launch because it is draining, and taking it out "+
				"of placement did not land; the next launch will be refused too",
				"node", name, "error", err)
		}

		return
	}

	p.log.Info("a node is draining; no new work is placed on it until it registers again",
		"node", name)
}

// Withdraw takes a node out of placement because its current process said it
// will not poll again.
//
// SILENCE STILL MEANS NOTHING, AND THIS IS THE ONE OTHER WAY OUT. A node that
// drains and exits used to say nothing, and nothing here could tell a clean exit
// from a partition — so the plane kept choosing the stopped host until
// expireStaleLocked forgot it, and every job aimed there in that window waited
// the window out before being placed elsewhere. A partition has to stay
// conservative, because the compute barrier and custody both rest on it; what
// this adds is a deliberate message from the authority on the node's own intent,
// which is the node, and only from the process currently registered under the
// name — a superseded process withdrawing would take its replacement out of the
// fleet.
//
// LEDGER FIRST, MEMORY SECOND. Placement escrows against the ledger's live set
// long before this map is consulted, so the durable half is the one that stops
// the next job being aimed here; and a ledger that cannot record the withdrawal
// leaves the node exactly where it was — placeable until the ledger answers or
// the host goes silent — which is today's behaviour rather than a new one. The
// write happens outside the mutex, for recordGone's reason, and the in-memory
// removal re-checks the fence afterwards because a registration can land in
// between. The ledger's own fence would already have refused that one; this is
// the belt to that brace.
//
// ONE RACE IS LEFT OPEN, AND ITS OUTCOME IS TODAY'S. Between the two lock
// sections the node is still in the map, so a Watch tick can expire it if it
// has been silent for the whole window — four poll windows — during a ledger
// write the request deadline bounds to a fraction of that. When it happens the
// node is forgotten by silence, NodeGone records it and this returns
// ErrSuperseded, which is exactly what a stop used to produce. A marker that
// made expiry skip a withdrawing node would carve an exception into the silence
// rule to close a window a healthy ledger cannot open; it is documented here
// rather than written.
//
// WHAT IT DOES NOT DO. It releases no lease and appends nothing to pendingGone
// — the ledger already knows — and it touches neither the owners map nor the
// barrier run, exactly as expiry does not: a lease this process adopted stays
// attributed to it, and the next registration's ArrivingForRegistration discards
// the run. Commands the node never took are answered "nothing started", as after
// silence; a command still in flight is tombstoned and answered as a
// re-registration does it — unknown, custody for a launch — and the tombstones
// outlive the node record (lateResults), because a result cut on the client
// side by the stop signal can still be inside the handler when this runs.
func (p *Plane) Withdraw(ctx context.Context, name, incarnation string) error {
	p.mu.Lock()

	p.expireStaleLocked()

	n, ok := p.nodes[name]
	if !ok {
		p.mu.Unlock()

		return fmt.Errorf("%w: %s", ErrUnregistered, name)
	}

	if err := supersededLocked(n, name, incarnation); err != nil {
		p.mu.Unlock()

		return err
	}

	// RECORDED ON RECEIPT, BEFORE THE LEDGER IS WRITTEN. The request is the
	// process saying it will never poll again, which is true whatever the ledger
	// answers, and recording it after the write let a registration landing in
	// between adopt the process's work without seeing it, and then never.
	p.recordWithdrawnLocked(name, incarnation)

	epoch := n.ledgerEpoch

	p.mu.Unlock()

	if p.registrar != nil {
		err := p.registrar.NodeWithdrawn(ctx, name, epoch, incarnation)

		switch {
		case errors.Is(err, alloc.ErrWithdrawalStale):
			// THE LEDGER'S FENCE MOVED: the host registered again, or under another
			// process, since this plane last recorded it. The process asking is not
			// the one the fleet is placing on, so it has nothing to withdraw.
			return fmt.Errorf("%w: node %q is not registered by the process that asked to "+
				"withdraw it: %w", ErrSuperseded, name, err)

		case err != nil:
			return fmt.Errorf("nodeplane: could not record node %q's withdrawal, so it stays "+
				"placeable until the ledger answers: %w", name, err)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok = p.nodes[name]
	if !ok || !currentLocked(n, incarnation) || n.ledgerEpoch != epoch {
		return fmt.Errorf("%w: node %q registered again while its withdrawal was being "+
			"recorded, so the registration that withdrew is not the one placement sees",
			ErrSuperseded, name)
	}

	for id, pend := range n.inflight {
		// TOMBSTONED AND ANSWERED AS A RE-REGISTRATION DOES IT: unknown, and custody
		// for a launch, because a command the node took may have started something
		// and the node's next Recover is what finds it. Reachable when the node's
		// own report was lost — or is still inside the handler, cut on the client
		// side by the stop signal, which is why the tombstone has to survive the
		// record it lives on (see lateResults).
		n.rememberAbandoned(pend.cmd, pend.incarnation, p.now(), pend.ownersBefore)

		p.answerLocked(pend, nodeapi.CommandResult{
			ID:      id,
			Custody: pend.cmd.Kind == nodeapi.CommandLaunch,
			Error: fmt.Sprintf("node %q withdrew while this command was in flight, so its "+
				"outcome is unknown", name),
		})
	}

	// NOTHING STARTED, and the caller may act on that certainty: the node never
	// took these, and it is not going to. The listener hands the capacity back
	// and the job is reassigned — which is what used to happen after the silence
	// window, now happening at once.
	for _, pend := range n.queue {
		p.answerLocked(pend, nodeapi.CommandResult{
			ID: pend.cmd.ID,
			Error: fmt.Sprintf("node %q withdrew before taking this command, so nothing "+
				"started", name),
		})
	}

	p.forgetNodeLocked(n)

	p.log.Info("a node withdrew from the fleet; nothing is placed on it until it registers again",
		"node", name)

	return nil
}

// recordWithdrawnLocked remembers that a process of a node withdrew, while it
// still owns something, which is the only use the record has: the node's next
// process takes over the leases it reports (adoptOwnershipLocked). Caller holds p.mu.
func (p *Plane) recordWithdrawnLocked(node, incarnation string) {
	if incarnation == "" || !p.ownsAnythingLocked(node, incarnation) {
		return
	}
	if p.withdrawn == nil {
		p.withdrawn = make(map[string]map[string]bool)
	}
	if p.withdrawn[node] == nil {
		p.withdrawn[node] = make(map[string]bool)
	}
	p.withdrawn[node][incarnation] = true
}

// pruneWithdrawnLocked forgets withdrawn processes that own nothing any more,
// whichever path removed their last lease. Caller holds p.mu.
//
// ONE PASS OVER THE OWNERS, then the records against it, because this runs under
// the plane's mutex on every expiry check.
func (p *Plane) pruneWithdrawnLocked() {
	if len(p.withdrawn) == 0 {
		return
	}

	owning := make(map[[2]string]bool, len(p.withdrawn))
	for _, owner := range p.owners {
		owning[[2]string{owner.node, owner.incarnation}] = true
	}
	for node, gone := range p.withdrawn {
		for incarnation := range gone {
			if !owning[[2]string{node, incarnation}] {
				delete(gone, incarnation)
			}
		}
		if len(gone) == 0 {
			delete(p.withdrawn, node)
		}
	}
}

// ownsAnythingLocked reports whether an incarnation of a node is recorded as the
// owner of any lease. Caller holds p.mu.
func (p *Plane) ownsAnythingLocked(node, incarnation string) bool {
	for _, owner := range p.owners {
		if owner.node == node && owner.incarnation == incarnation {
			return true
		}
	}

	return false
}

// forgetNodeLocked removes a node's record, keeping the tombstones that must
// outlive it. Caller holds p.mu.
//
// ONE PLACE FOR BOTH WAYS OUT OF THE FLEET. Withdrawal and expiry each delete
// the record, and a late result for a command the departed process took is
// the same proof whichever way it left; a version that preserved the
// tombstones on one path and dropped them on the other was found in review.
func (p *Plane) forgetNodeLocked(n *node) {
	for id, entry := range n.abandoned {
		p.rememberLateLocked(lateResult{node: n.name, id: id}, entry)
	}

	delete(p.nodes, n.name)
	p.unpublishRegistration(n.name)
}

// rememberLateLocked keeps one tombstone past its node record, within the
// store's bound. Caller holds p.mu.
//
// INSERTED FIRST, THEN THE OLDEST GOES — THE INCOMING ONE INCLUDED. A node that
// ran for months is forgotten carrying tombstones older than anything the store
// holds, and evicting before inserting would drop a recent destroy's proof to
// make room for an entry that is itself the oldest. The newer entries are the
// ones whose answer is still likely to arrive, whichever node they came from.
func (p *Plane) rememberLateLocked(key lateResult, entry abandonedCmd) {
	if p.lateResults == nil {
		p.lateResults = make(map[lateResult]abandonedCmd)
	}

	p.lateResults[key] = entry

	if len(p.lateResults) <= maxAbandoned {
		return
	}

	var (
		oldest lateResult
		when   time.Time
		found  bool
	)

	for k, e := range p.lateResults {
		if !found || e.at.Before(when) {
			oldest, when, found = k, e.at, true
		}
	}

	delete(p.lateResults, oldest)
}

// settleAbandonedLocked answers a late result for a command the plane had
// stopped waiting for. Caller holds p.mu.
//
// ONE PLACE, because it is reached from a node that is still registered and from
// one that has withdrawn, and the two must not drift: a late successful destroy
// is the only proof its compute is gone from either.
func (p *Plane) settleAbandonedLocked(
	nodeName string, entry abandonedCmd, res nodeapi.CommandResult,
) error {
	switch {
	case entry.kind == nodeapi.CommandDestroy && res.OK &&
		p.ownedByLocked(entry.requestID, nodeName, entry.incarnation):
		// THE ONLY PROOF THE COMPUTE IS GONE, arriving late. Discarding the
		// answer of a destroy whose process was superseded before it could
		// report leaves the ownership record alive after that process exits,
		// so every later destroy is answered by its replacement — which
		// cannot confirm somebody else's ownership — and the plane reports
		// custody forever while the listener heartbeats its capacity.
		p.forgetForRequestLocked(entry.requestID, entry.ownersBefore)

		return nil

	case entry.kind == nodeapi.CommandLaunch && res.OK:
		return ErrTakeCustody

	case entry.kind == nodeapi.CommandLaunch && !res.Custody:
		// A FAILED LATE LAUNCH NEEDS NO HANDOFF: nothing is running, so there
		// is nothing to hold — and nothing left to own either. ITS OWN LEASE'S
		// RECORD ALONE, AND ONLY WHILE ITS OWN PROCESS HOLDS IT: a later launch of
		// the same request is another lease, whose compute may be running; a lease
		// since handed to the node's next process (#374) is that process's record;
		// and a failure that may have left compute (Custody) keeps whatever owns it.
		// A launch that named no lease ends nothing.
		owner, owned := p.owners[entry.leaseID]
		if entry.leaseID != "" && owned && owner.requestID == entry.requestID && owner.node == nodeName &&
			(entry.incarnation == "" || owner.incarnation == entry.incarnation) {
			delete(p.owners, entry.leaseID)
		}

		return nil

	case entry.kind == nodeapi.CommandLaunch:
		return nil
	}

	// A destroy that FAILED leaves the compute where it was, so its owner
	// keeps it.
	return nil
}

// staleWindows is how many poll windows of silence mean a node is gone.
//
// A healthy node re-polls the moment its window closes, so several missed
// windows is real absence rather than idleness. Generous by that measure on
// purpose: forgetting a live node makes its next request fail with "register
// again", which recovers in one round trip, while forgetting too slowly leaves a
// corpse in every broadcast — and it was the corpse that caused the damage.
const staleWindows = 4

// staleAfter is how long a node may be silent before the plane forgets it.
//
// DERIVED FROM THE WINDOW THE NODE WAS ACTUALLY TOLD, not from the default. A
// deployment that lengthens the poll window would otherwise have healthy nodes
// expired during the very window the server instructed them to wait out.
func (p *Plane) staleAfter() time.Duration {
	window := p.poll
	if window <= 0 {
		window = defaultPollTimeout
	}

	return staleWindows * window
}

// expireStaleLocked drops nodes that have gone silent.
//
// A NODE THAT NEVER EXPIRES POISONS THE FLEET. One host unplugged a week ago
// would stay in it, so every command aimed there waits out the full command
// timeout and returns an error — and the listener answers a destroy error by
// holding its lease and heartbeating it indefinitely, so a single dead machine
// makes every later completed job leak its capacity.
//
// A node with commands IN FLIGHT is not expired at all — see the guard below —
// so nothing here answers one, and custody is never transferred by expiry. What
// is answered is the QUEUE: those commands never reached the node, so a caller
// waiting on a machine that is gone is told plainly that nothing started.
func (p *Plane) expireStaleLocked() {
	p.pruneWithdrawnLocked()

	cutoff := p.now().Add(-p.staleAfter())

	for name, n := range p.nodes {
		if !n.lastSeen.Before(cutoff) {
			continue
		}

		// A NODE WITH WORK IN FLIGHT IS NOT SILENT, IT IS BUSY.
		//
		// The loop executes commands synchronously, so a node pulling a five-minute
		// image does not poll while it works — and expiring it there was actively
		// harmful rather than merely wrong. Expiring it WOULD answer an in-flight
		// launch with custody, the listener would stop heartbeating on that, and the
		// lease would be reaped before the provider had even returned — after which
		// the launch starts a runner on capacity already sold to somebody else.
		// This guard is what makes that conditional rather than what happens.
		//
		// The command timeout is what bounds this instead, and it is the right
		// instrument: it is already the thing that decides how long an unanswered
		// command may run before its outcome is called unknown. A node that is
		// genuinely dead has its commands timed out first and becomes expirable
		// immediately afterwards.
		if len(n.inflight) > 0 {
			continue
		}

		// NOTHING IN FLIGHT IS ANSWERED HERE, because the guard above means there
		// is nothing in flight to answer. Expiry must never hand custody of a
		// running launch to the node.
		//
		// Queued commands never reached it, so they are unambiguous: nothing
		// started, and the caller may act on that certainty.
		for _, pend := range n.queue {
			p.answerLocked(pend, nodeapi.CommandResult{
				ID: pend.cmd.ID,
				Error: fmt.Sprintf("node %q went silent before taking this command, so nothing "+
					"started", name),
			})
		}

		p.log.Warn("forgetting a node that stopped polling; it will have to register again",
			"node", name, "silent_for", p.now().Sub(n.lastSeen))

		// REPORTED, NOT WRITTEN. The ledger has to learn this too — capacity is
		// counted there, and a node the plane has forgotten while the ledger still
		// believes in it goes on backing advertisements for a machine nothing can
		// reach. But this runs holding p.mu, and a database write under that mutex
		// stalls every launch and every poll for as long as the database takes.
		//
		// So the fact is handed back and Watch records it with the lock released.
		// Callers that expire as a side effect of doing something else discard it;
		// the timer reconciles within a tick, and until it does the ledger is
		// merely behind rather than wrong.
		p.pendingGone = append(p.pendingGone, goneNode{name: name, epoch: n.ledgerEpoch})

		// THE TOMBSTONES OUTLIVE THE RECORD, here as on a withdrawal: a destroy
		// that timed out is no longer in flight, so this guard does not hold the
		// node, and its late success may still be the only proof its compute is
		// gone. See lateResults.
		p.forgetNodeLocked(n)
	}
}

// pick chooses a node for a lease.
//
// The lease's own recorded constraints decide, not the live catalogue: TargetNode
// pins it, Providers says what it may run on. That is the same rule Bind
// enforces, and it is here for the same reason — a tier edited while a lease is
// open must not move the lease.
func (p *Plane) pick(lease *alloc.Lease) (*node, config.ProviderKind, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// EXPIRED LAZILY, at the two places staleness can do harm: choosing where to
	// launch, and broadcasting a destroy. A background sweeper would need its own
	// lifecycle and would only ever run between these; doing it here means a
	// stale node cannot be picked even once.
	p.expireStaleLocked()

	// COALESCE(node, target_node), the same attribution the ledger uses. The two
	// answer different questions — target_node is where placement decided the work
	// goes, node is where it actually went — and the BOUND one wins, because that
	// is where the container already is. Resolving only the target let a bound
	// lease be launched on a different host.
	if pinned := lease.Node; pinned != "" {
		n, err := p.pinnedLocked(lease, pinned, "bound to")
		if err != nil {
			return nil, "", err
		}

		return n, n.provider, nil
	}

	if lease.TargetNode != "" {
		n, err := p.pinnedLocked(lease, lease.TargetNode, "pinned to")
		if err != nil {
			return nil, "", err
		}

		return n, n.provider, nil
	}

	// IN THE LEASE'S OWN ORDER OF PREFERENCE. Providers is most-preferred-first,
	// so walking it rather than the node map is what makes the preference mean
	// anything.
	//
	// BY NAME WITHIN A PROVIDER, because the node map iterates in hash order: two
	// identical fleets would otherwise place the same lease differently, which
	// cannot be reproduced from a log. Escrow already names a machine for every
	// reservation, so this runs only for a lease that carries neither.
	names := make([]string, 0, len(p.nodes))
	for name := range p.nodes {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, want := range lease.Providers {
		for _, name := range names {
			if n := p.nodes[name]; n.provider == want && acceptsGuestOS(n, lease) {
				return n, n.provider, nil
			}
		}
	}

	return nil, "", fmt.Errorf("%w: lease %s needs one of %v and no registered node offers it",
		ErrNoNode, lease.ID, lease.Providers)
}

// pinnedLocked resolves a lease that names its machine. Caller holds p.mu.
func (p *Plane) pinnedLocked(lease *alloc.Lease, name, how string) (*node, error) {
	n, ok := p.nodes[name]
	if !ok {
		return nil, fmt.Errorf("%w: lease %s is %s node %q, which is not registered",
			ErrNoNode, lease.ID, how, name)
	}

	if !acceptsProvider(n, lease) {
		return nil, fmt.Errorf(
			"%w: lease %s is %s node %q, which runs %s and the lease may not use it",
			ErrNoNode, lease.ID, how, n.name, n.provider)
	}

	return n, nil
}

// PickForTest reports which node a lease would be aimed at.
func (p *Plane) PickForTest(lease *alloc.Lease) (string, error) {
	n, _, err := p.pick(lease)
	if err != nil {
		return "", err
	}

	return n.name, nil
}

func acceptsProvider(n *node, lease *alloc.Lease) bool {
	for _, want := range lease.Providers {
		if n.provider == want {
			return acceptsGuestOS(n, lease)
		}
	}

	return false
}

// acceptsGuestOS reports whether a node claims to boot this lease's guest.
//
// An EMPTY allowlist means the node did not say, which is treated as "anything".
// The authoritative check is Bind, against the server's own node policy; this
// only avoids sending a command that is certain to fail.
func acceptsGuestOS(n *node, lease *alloc.Lease) bool {
	if len(n.guestOS) == 0 {
		return true
	}

	for _, os := range n.guestOS {
		if os == lease.GuestOS {
			return true
		}
	}

	return false
}

// WithLogIndexID names the index of job logs this control plane holds, which each
// registration's answer carries.
func WithLogIndexID(id string) Option {
	return func(p *Plane) { p.logIndexID = id }
}

// ReadJobLog asks the node that holds a job's log for lines of it. A node that is not
// registered here is ErrNoNode: could-not-tell, and never no such lines.
func (p *Plane) ReadJobLog(ctx context.Context, nodeName string, spec nodeapi.LogReadSpec,
) (nodeapi.LogReadResult, error) {
	p.mu.Lock()
	n, known := p.nodes[nodeName]
	p.mu.Unlock()

	if !known {
		return nodeapi.LogReadResult{}, fmt.Errorf("%w: node %s is not registered", ErrNoNode, nodeName)
	}

	id, err := commandID()
	if err != nil {
		return nodeapi.LogReadResult{}, err
	}

	res, err := p.dispatch(ctx, n, &pending{
		cmd:     nodeapi.Command{ID: id, Kind: nodeapi.CommandReadLog, LogRead: &spec},
		done:    make(chan nodeapi.CommandResult, 1),
		minWire: nodeapi.VersionJobLogs,
	})
	if err != nil {
		return nodeapi.LogReadResult{}, err
	}

	if !res.OK {
		return nodeapi.LogReadResult{}, fmt.Errorf("nodeplane: node %s could not read a job's log: %s", nodeName, res.Error)
	}

	if res.Log == nil {
		return nodeapi.LogReadResult{}, fmt.Errorf("nodeplane: node %s answered a log read with nothing", nodeName)
	}

	return *res.Log, nil
}
