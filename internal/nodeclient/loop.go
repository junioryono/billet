package nodeclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/imageaccept"
	"github.com/junioryono/billet/internal/macoslimit"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeending"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/wirecert"
)

// logReadsAtOnce bounds the log reads a node serves beside its loop, and probesAtOnce the
// browser sessions' signed-in probes (#1032), which take slots of their own: one holds its
// slot for its whole bound on a page that never decides, and should leave a terminal or a
// log read its own.
const (
	logReadsAtOnce = 4
	probesAtOnce   = 4
)

// LogReader is a Compute that keeps its jobs' logs.
type LogReader interface {
	ReadJobLog(ctx context.Context, spec nodeapi.LogReadSpec) (nodeapi.LogReadResult, error)
}

// Compute is the part of internal/node.Runner the loop drives.
//
// An interface so the loop can be tested without a container runtime, and so the
// loop cannot quietly grow a dependency on anything else the runner exposes.
//
// KEEPALIVE AND TEND ARE HERE BECAUSE CUSTODY NEEDS AN OWNER, and leaving them
// out silently broke the whole custody design across the split. In one process
// the runner's janitor renews the leases of compute it could not confirm gone;
// a node that never runs it hands the server ErrCustody — "I am holding this" —
// while holding nothing. The server stops heartbeating, the reaper releases the
// capacity a TTL later, and a container keeps running on capacity that has been
// sold to somebody else. That is precisely the failure custody was built to
// prevent, reintroduced by moving the runner behind a network.
// WorkspaceCompute is a Compute whose runtime runs workspaces and goldens
// (nodeapi.VersionWorkspaces). It answers each command whole, its outcome in the
// result's own fields; draining says the node takes no new work, which refuses
// every command that would start a VMM.
type WorkspaceCompute interface {
	WorkspaceCommand(ctx context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
		draining bool) nodeapi.CommandResult
}

type Compute interface {
	Launch(ctx context.Context, lease *alloc.Lease, tier *nodeapi.TierSpec, job dispatch.Job) error
	Destroy(ctx context.Context, requestID int64) error
	Recover(ctx context.Context) error

	// Instances are the lease ids this host is actually running, read from the
	// provider rather than from anything the control plane said.
	//
	// SENT AT REGISTRATION AS PROOF. A lease whose holder stopped heartbeating is
	// quarantined rather than terminalized, so its capacity stays charged until
	// the compute is confirmed gone — and the sweep that would confirm it only
	// fires for a container that still exists. A host that rebooted has none, so
	// without this its quarantined capacity would never come back.
	Instances(ctx context.Context) ([]string, error)
	Sweep(ctx context.Context) error

	// KeepAlive renews held leases on its own clock until the context ends.
	KeepAlive(ctx context.Context)
	// Tend advances custody entries: adopted work that finished, discarded work
	// whose cleanup is now confirmed.
	Tend(ctx context.Context) error

	// AssumeCustody takes a lease whose launch succeeded but whose result could
	// not be delivered, because the control plane will assume custody too.
	AssumeCustody(ctx context.Context, lease *alloc.Lease, requestID int64) error

	// Holding reports whether this node is still responsible for compute, which
	// is what decides whether a superseded process may stop.
	Holding() bool

	// Superseded moves running work into custody, because after supersession the
	// control plane routes its completions to somebody else.
	Superseded()
}

type completionAwareCompute interface {
	DestroyCompleted(ctx context.Context, requestID int64, result string,
		authority dispatch.CacheAuthority) error
}

// HandingOver keeps, for the next node process, what this one knows of the
// jobs a handoff leaves running. Optional: compute that keeps nothing hands
// its jobs over unmeasured, which costs a measurement and nothing else.
type HandingOver interface {
	HandOver(ctx context.Context)
}

// CustodyFollower says which leases a superseded process holds compute for. Optional:
// compute that cannot say keeps what it holds on the controller it knew, and waits as
// a superseded process always did when that controller goes.
type CustodyFollower interface {
	CustodyLeases() []string
}

// upgradableCompute can replace this node's own billet.
//
// OPTIONAL, AND ITS ABSENCE IS A REFUSAL rather than a silent no-op. A build or a
// deployment shape with no updater — a node run out of a working directory, a
// test harness — must say so, because the alternative is a rollout recording a
// node as instructed while nothing ever happens to it, and then waiting forever
// for a convergence that cannot come.
//
// AN OPTIONAL CAPABILITY CANNOT CARRY A SAFETY INVARIANT, which is why this one
// carries none: everything about whether the upgrade is safe — the drain, the
// snapshot, the rollback — lives in the updater it starts, and this interface
// only decides whether there is one.
type upgradableCompute interface {
	// StartUpgrade launches the transactional updater DETACHED and returns as
	// soon as it is running.
	//
	// IT MUST NOT WAIT. A node executes commands one at a time and each command's
	// timeout starts when it is QUEUED, so an upgrade carried out inline would
	// hold the node's single slot for as long as the drain takes — which is as
	// long as the longest job, and there is no bound on that. Every other command
	// to this host would expire in the queue behind it, including the destroys
	// that let the drain finish.
	StartUpgrade(ctx context.Context, spec nodeapi.UpgradeSpec) error
}

// defaultDrainTimeout is when a stopping node starts REPORTING that its wait is
// long. It bounds nothing: the node waits for the compute it is holding for as
// long as that compute runs.
//
// SIX HOURS BECAUSE THAT IS THE LENGTH OF A JOB: GitHub's
// jobs.<job_id>.timeout-minutes defaults to 360, so a wait shorter than that is
// unremarkable and a longer one is worth a line in the log.
const defaultDrainTimeout = 6 * time.Hour

// LoopOptions configures Run.
type LoopOptions struct {
	Provider   config.ProviderKind
	GuestOS    []config.GuestOS
	Deployment string
	// Site is where this machine is, or empty in a deployment with one place.
	Site string
	// SiteStore is the store this node's caches use when its provider's own is not
	// the one (nodeapi.VersionSiteStore), empty otherwise.
	SiteStore config.SiteStoreKind
	// VCPU and Memory are what this host CONTRIBUTES, which is what it detected
	// unless its own config said otherwise.
	//
	// Required. The control plane refuses a registration that offers nothing,
	// because a node contributing zero joins the fleet, is never chosen, and
	// produces no error for anyone to find.
	VCPU   int
	Memory config.ByteSize
	// EC2Shapes are the ordered purchasable shapes of whichever REMOTE backend this
	// node runs. Empty for a host-backed provider.
	EC2Shapes []config.RemoteShape
	// Architectures are what this node's provider can launch, reported at every
	// registration so placement matches a tier's arch against them (ADR-022).
	Architectures []config.Arch
	// CodeBuildFleet is the reserved-capacity CodeBuild fleet this node draws on,
	// or empty for on-demand compute.
	CodeBuildFleet string
	// CodeBuildJITParameterPath and CodeBuildRegion are where a codebuild node
	// stages runner registrations, reported so the control plane can sweep the
	// ones a dead node left behind. Empty for every other backend.
	CodeBuildJITParameterPath string
	CodeBuildRegion           string
	// Workspaces is what this node's provider can do with workspaces, nil for
	// nothing, reported on every registration.
	Workspaces *nodeapi.WorkspaceCapability
	// WorkspacesNow reads what the provider can do with workspaces now, asked after each
	// sweep: what it adds to what was published is registered again (#1302). Nil asks
	// nothing, and Workspaces is all a registration says.
	WorkspacesNow func(ctx context.Context) *nodeapi.WorkspaceCapability
	// workspaces is what every registration of this process says, made by Run from
	// Workspaces and grown by WorkspacesNow.
	workspaces *workspaceCapability
	// MemoryGuard is what this node's memory guard holds its purchases to (#754), and
	// ReadMemory what reads its host's memory and the launches it has in progress,
	// false when it cannot tell; both nil for a node that is not guarded.
	MemoryGuard *nodeapi.MemoryGuard
	ReadMemory  func() (nodeapi.MemoryReportRequest, bool)
	// MemoryEvery is how often a guarded node reports its memory.
	MemoryEvery time.Duration
	// ReadUpgradeClaim reads what claims this node's host's upgrade root (#1256),
	// reported every UpgradeClaimEvery (nodeapi.UpgradeClaimEvery when zero); nil
	// reports nothing.
	ReadUpgradeClaim  func() nodeapi.UpgradeClaimRequest
	UpgradeClaimEvery time.Duration
	Log               *slog.Logger
	// SweepEvery bounds how often the node looks for compute nothing is asking
	// about. Zero disables it.
	SweepEvery time.Duration
	// Identity is this node's rotating certificate, when it has one. Nil on a
	// loopback wire, where there are no certificates to renew.
	//
	// GIVEN TO THE LOOP RATHER THAN RENEWED BY THE CALLER, because renewal has to
	// happen while the node is RUNNING. A check at startup would leave a host that
	// is up for a year to expire in place, and the failure is total: an expired
	// certificate cannot renew — renewal is authenticated by the certificate being
	// renewed — so the node has to be re-enrolled by hand.
	Identity *wirecert.Rotating

	// Hurry, when closed, ends the drain's wait early, and cancels a launch the
	// stop was letting finish (#393). It is the operator's second signal: stop
	// waiting, but still stop properly.
	Hurry <-chan struct{}
	// DrainTimeout is when a stopping node starts REPORTING that it is still
	// waiting for the compute it holds. It is not a deadline — nothing bounds
	// that wait but the work finishing or a second signal. Zero uses a default of
	// six hours, which is how long GitHub lets a job run.
	DrainTimeout time.Duration
	// HandOverOnStop makes a stop while compute is held leave it running for the
	// next node process to adopt, instead of waiting for it (node.stop: handoff,
	// #374). It is the second signal's ending, taken at once.
	HandOverOnStop bool
	// DrainRequested reports whether the stop under way was asked to be a drain,
	// which a stop that removes the node or its guests' networking does first.
	// Read when the stop begins, and it overrides HandOverOnStop: a host that is
	// leaving, or whose bridges are about to go, must not leave guests behind.
	// Nil is never.
	DrainRequested func() bool
	// Backoff is how long to wait after a failed registration or poll. Zero uses
	// five seconds, or one with several controllers (backoffFor).
	//
	// It governs BOTH registration and poll failures, so a caller lengthening it
	// to calm a flapping link is not left hammering the poll endpoint.
	Backoff time.Duration
	// LaunchConcurrency is how many launches may run at once. One or less runs
	// every command in order, as a node always did; more lets consecutive
	// launches overlap, and is given only for a provider whose launches of
	// different leases are safe to run together.
	LaunchConcurrency int

	// Ready is called once, after the first registration whose recovery
	// succeeded, which is the first moment this process can answer for the
	// compute on its host. The node's guest cache starts serving there: a
	// handed-over guest asking earlier would be judged by a process the control
	// plane does not know yet (#374). Nil does nothing.
	Ready func()

	// Recovered is told after each registration of this loop's whose recovery
	// succeeded: the moment the control plane has accepted what this host lists under
	// its name (#1081). Unlike Ready, never on a path where no recovery succeeded, a
	// superseded process's or a stop's. An error is a recovery that did not finish:
	// the node takes no work, and registers and recovers again. Nil tells nobody.
	Recovered func() error

	// RegistrationRecordPath is where the node publishes its registration
	// record after every successful registration (see record.go), or empty to
	// publish nothing, which is what a Mac's launch agent passes: no manager
	// makes a runtime directory there.
	RegistrationRecordPath string
	// ImageAcceptanceDir is node.state_dir, where the node records what its
	// deployment accepts for its guest images, or that its control plane does not
	// say, after every accepted registration (internal/imageaccept), and its macOS
	// limit (internal/macoslimit); empty records neither.
	ImageAcceptanceDir string
	// Registered is told of every accepted registration, for what the node reports
	// once per registration because the ledger keeps it only under the one in force.
	// Nil tells nobody.
	Registered func()
	// Now is the clock the record's registered_at is read from. Nil is the
	// wall clock.
	Now func() time.Time

	// Ended is told how this process's stop ended, once, on every way Run
	// returns nil, with whether the stop was asked to drain; a Run that returns
	// an error reports nothing, and its caller records the failure. Nil records
	// nothing.
	Ended func(ending nodeending.Ending, drainRequested bool)

	// inLine is told of each command the loop runs in line, as it begins to wait for
	// what runs beside it, and of a tend or a sweep in the destroys' line, as it begins
	// to wait for custody: a test's proof of where the node is. Set only by
	// SetInLineHookForTest.
	inLine func(nodeapi.CommandKind)
	// waitsBehind is told of each launch, by request, as it begins to wait for a
	// destroy of its request this node holds. Set only by SetWaitsBehindHookForTest.
	waitsBehind func(request int64)
	// channelDecided is told, at each registration's serve, whether it started the worker
	// that dials a relay channel. Set only by SetChannelDecidedHookForTest.
	channelDecided func(dials bool)
}

// ended reports how the stop ended, when the caller asked.
func (o LoopOptions) ended(ending nodeending.Ending, drainRequested bool) {
	if o.Ended != nil {
		o.Ended(ending, drainRequested)
	}
}

// registration is what this node tells the control plane about itself.
//
// Built in one place so the first registration and every re-registration after a
// reconnect describe the same machine. A drain re-registers too, and a node that
// came back claiming different capacity would move the fleet's arithmetic
// underneath work it is still holding.
func (o LoopOptions) registration() Registration {
	return Registration{
		Provider:   o.Provider,
		GuestOS:    o.GuestOS,
		Deployment: o.Deployment,
		Site:       o.Site,
		SiteStore:  o.SiteStore,
		VCPU:       o.VCPU,
		Memory:     o.Memory,
		EC2Shapes:  o.EC2Shapes,
		// THE SAME MACHINE ON EVERY RE-REGISTRATION, for this function's reason:
		// placement reads the list the host last reported.
		Architectures: o.Architectures,
		// CARRIED ON EVERY RE-REGISTRATION, not just the first, for the reason this
		// function exists: a node that reconnected without it would look like an
		// on-demand host to the uniqueness check and free the fleet for a second
		// node while still drawing on it itself.
		CodeBuildFleet: o.CodeBuildFleet,
		// AND THE GUARD, which the plane overwrites with whatever the host last said.
		MemoryGuard: o.MemoryGuard,
		// AND THE PATH, on every re-registration for the same reason: the control
		// plane overwrites it with whatever the host last said, so a reconnect that
		// omitted it would take the path out of the sweep.
		CodeBuildJITParameterPath: o.CodeBuildJITParameterPath,
		CodeBuildRegion:           o.CodeBuildRegion,
		Workspaces:                o.workspaceCapability(),
	}
}

// workspaceCapability is what a registration says of workspaces: what this process has
// published, or Workspaces where Run made no record of it.
func (o LoopOptions) workspaceCapability() *nodeapi.WorkspaceCapability {
	if o.workspaces == nil {
		return o.Workspaces
	}

	return o.workspaces.get()
}

// registrationWithInventory is this node's registration, carrying what it is
// actually running when it can say.
//
// AN UNREADABLE PROVIDER SENDS NOTHING RATHER THAN AN EMPTY LIST, because those
// mean opposite things. A host genuinely running nothing must be able to free
// the capacity its quarantined leases hold — that is the reboot case. A host
// that could not reach its provider knows nothing, and letting its silence read
// as "running nothing" would free capacity for containers that are still there.
func registrationWithInventory(
	ctx context.Context, compute Compute, log *slog.Logger, opts LoopOptions,
) Registration {
	reg := opts.registration()

	ids, err := compute.Instances(ctx)
	if err != nil {
		log.Warn("could not read what this host is running, so the control plane keeps "+
			"charging for anything it cannot account for here until the next sweep",
			"error", err)

		return reg
	}

	reg.Instances, reg.InventoryKnown = ids, true

	return reg
}

// pollBackoff is how long to wait after a failed poll.
//
// Shorter than the registration backoff on purpose — a poll failure is usually a
// blink and the node should be back in line quickly — but derived from the
// caller's setting rather than fixed, so raising Backoff raises this too.
func (o LoopOptions) pollBackoff() time.Duration {
	if o.Backoff <= 0 {
		return time.Second
	}

	if o.Backoff < 5*time.Second {
		return o.Backoff
	}

	return o.Backoff / 5
}

// Run registers this node and serves commands until the context ends.
//
// RECOVERY HAPPENS BEFORE THE FIRST POLL, and the order is not incidental. A
// node that starts taking new work while its previous incarnation's containers
// are unaccounted for will double-count the host: the ledger believes that
// capacity is free, and it is not. Recover adopts what is still running so the
// leases behind it stay alive.
func Run(ctx context.Context, c *Client, compute Compute, opts LoopOptions) error {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	backoff := backoffFor(opts, c)

	if opts.Ready == nil {
		opts.Ready = func() {}
	}
	opts.Ready = sync.OnceFunc(opts.Ready)

	if opts.Recovered == nil {
		opts.Recovered = func() error { return nil }
	}

	// ONE RECORD OF WHAT IS PUBLISHED, shared by every copy of opts below.
	opts.workspaces = newWorkspaceCapability(opts.Workspaces)

	// STARTED ONCE, AFTER THE FIRST SUCCESSFUL REGISTRATION, and stopped with Run.
	//
	// Custody outlives any single registration: a lease held because a container could
	// not be confirmed gone must keep being renewed while the node re-registers or waits
	// out a restarting control plane. But it cannot start BEFORE the first one either —
	// the janitor reads the lease TTL to pick its cadence, and starting first means
	// reading a zero and renewing on a one-second fallback forever.
	//
	// AND IT DOES NOT INHERIT THE CALLER'S CANCELLATION, which is what makes the drain
	// mean anything: as a child of ctx it would stop renewing at the exact moment the
	// drain began waiting on that compute, and another tier could escrow capacity while
	// the container was still here. Cancelled when Run RETURNS instead.
	janitorCtx, stopJanitor := context.WithCancel(context.WithoutCancel(ctx))

	var (
		janitor     sync.WaitGroup
		startedOnce sync.Once
		watcherOnce sync.Once
	)

	// ONE DEFER, IN ONE ORDER, because two were silently the wrong way round.
	// Deferred calls run last-in-first-out, so `defer stopJanitor()` followed by
	// `defer janitor.Wait()` waits FIRST and cancels afterwards — and Run hangs
	// forever on any exit its parent context did not cause. A registration refused
	// after the janitor had started is exactly that exit, and it is the one a node
	// takes when a control plane is replaced.
	defer func() {
		stopJanitor()
		janitor.Wait()
	}()

	startJanitor := func() {
		startedOnce.Do(func() {
			janitor.Add(1)

			go func() {
				defer janitor.Done()

				compute.KeepAlive(janitorCtx)
			}()
		})
	}

	startWatcher := func() {
		watcher, ok := compute.(interface{ WatchInterruptions(ctx context.Context) })
		if !ok {
			return
		}
		watcherOnce.Do(func() {
			janitor.Add(1)

			go func() {
				defer janitor.Done()
				watcher.WatchInterruptions(janitorCtx)
			}()
		})
	}

	// A GUARDED NODE REPORTS ITS MEMORY FOR AS LONG AS IT RUNS, joined with the
	// janitor: a reading before the first registration is refused as unregistered and
	// the next one is sent, and the plane sells the host nothing without one.
	if opts.MemoryGuard != nil && opts.ReadMemory != nil {
		janitor.Add(1)

		go func() {
			defer janitor.Done()

			reportMemory(janitorCtx, c, log, opts)
		}()
	}

	// THE HOST'S UPGRADE CLAIM IS REPORTED FOR AS LONG AS THE NODE RUNS, so a rollout
	// sees a claim a cordoned transaction kept, and sees an operator's resume
	// release it, without the node registering again.
	if opts.ReadUpgradeClaim != nil {
		janitor.Add(1)

		go func() {
			defer janitor.Done()

			reportUpgradeClaim(janitorCtx, c, log, opts)
		}()
	}

	// recovered says a Recover succeeded in this process, which is the moment it
	// first knows what this host runs; startWatcher is called exactly then.
	var recovered atomic.Bool

	err := register(ctx, c, compute, log, opts, backoff, startJanitor, func() {
		recovered.Store(true)
		startWatcher()
	})

	// ONE PLACE DECIDES THAT A STOP MEANS A DRAIN, and it is here because there
	// are five ways out of the loop below and only one of them used to.
	//
	// A node notices its context has ended wherever it happens to be: inside the
	// registration call, inside a backoff after one failed, inside the backoff
	// after Recover failed, inside serve, or in the backoff after serve returned
	// something else. Only the serve path drained, and the rest are not idle
	// states — the ordinary route into them is a control plane restarting, which
	// leaves a node with containers running and a registration it cannot renew.
	// Stopping there renewed nothing, so the reaper reclaimed those leases at the
	// TTL and the capacity was sold to a second job while the first still ran.
	//
	// Draining when the node is holding nothing costs nothing: stopGracefully
	// returns immediately.
	// A SUPERSEDED NODE HAS ALREADY DRAINED, AND DRAINING AGAIN NEVER ENDS.
	//
	// The superseded branch waits on the CALLER's context, so a first signal ends
	// that wait and register returns. Falling through to stopGracefully then
	// starts a SECOND drain on a context built with WithoutCancel — and since
	// nothing bounds a drain any more, that one waits forever for completions
	// routed to the process that replaced this one. The operator's stop is
	// answered by a hang until the supervisor SIGKILLs it, which is exactly the
	// bookkeeping loss the drain exists to avoid.
	//
	// It was survivable while a drain had a deadline; removing the deadline is
	// what made this path a wedge.
	//
	// NIL, because this is a deliberate stop that did what it was asked: the work
	// is in custody, Tend advanced what it could, and anything still running is
	// re-adopted when this node starts again. A non-zero exit would additionally
	// have systemd mark the unit failed — the same reasoning as stopGracefully's
	// own returns.
	if errors.Is(err, ErrSuperseded) && ctx.Err() != nil {
		opts.ended(nodeending.Superseded, opts.DrainRequested != nil && opts.DrainRequested())

		return nil
	}

	if ctx.Err() != nil {
		return stopGracefully(ctx, c, compute, log, opts, recovered.Load(), startJanitor)
	}

	return err
}

// register keeps this node registered and serving until its context ends or it
// meets something no retry can fix.
func register(
	ctx context.Context,
	c *Client,
	compute Compute,
	log *slog.Logger,
	opts LoopOptions,
	backoff time.Duration,
	startJanitor func(),
	startWatcher func(),
) error {
	for {
		if err := c.Register(ctx, registrationWithInventory(ctx, compute, log, opts)); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			// A REFUSAL IS NOT AN OUTAGE, and treating them alike was the bug. A
			// version mismatch or a foreign deployment identity is refused the same
			// way forever; retrying it every few seconds produces a process that
			// looks alive, never works, and crashes nothing that would draw
			// attention. Stopping is the honest outcome — a supervisor restarting
			// it will meet the same wall and say so again.
			if errors.Is(err, ErrRefused) {
				return fmt.Errorf("this node cannot join that control plane: %w", err)
			}

			log.Error("could not register with the control plane; retrying",
				"error", err, "retry_in", backoff)

			if !sleep(ctx, backoff) {
				return ctx.Err()
			}

			continue
		}

		// THE NEGOTIATED VERSION IS IN THIS LINE, because it is the one place a
		// node says which protocol it is actually serving on. A fleet mid-rollout
		// is otherwise only visible from the control plane.
		log.Info("registered with the control plane",
			"node", c.node, "control_plane", c.Endpoint().String(), "provider", opts.Provider,
			"lease_ttl", c.LeaseTTL(), "protocol", c.WireVersion())

		// PUBLISHED RIGHT HERE, after the acceptance and before recovery: an
		// accepted registration whose recovery then fails is still a registration
		// the control plane holds, and the record is evidence of it. A failure to
		// record is logged on every registration that fails to record and the
		// node keeps serving, because a node that stopped over evidence of itself
		// would be worse evidence; the write is tried again at the next
		// registration and never without one.
		recordRegistration(c, log, opts)

		// Now that the TTL is known, the janitor can pick a cadence that matches
		// the deadline the reaper on the other side actually enforces.
		startJanitor()

		if err := compute.Recover(ctx); err != nil {
			// SUPERSEDED WHILE RECOVERING IS STILL SUPERSEDED, and going round again would
			// register, which takes the name back from the process that holds it.
			//
			// AND WHAT IT RECOVERED BEFORE HEARING IS ANSWERED: the guests this wait is for
			// reach the caches Ready opens, which nothing else in this path reaches.
			if errors.Is(err, ErrSuperseded) {
				if opts.Ready != nil {
					opts.Ready()
				}

				drain(ctx, c, compute, log, opts)

				return fmt.Errorf("this node has been superseded: %w", err)
			}

			log.Error("could not reconcile with what is already running; not taking work "+
				"until this succeeds, because starting fresh work while the previous "+
				"incarnation's containers are unaccounted for double-counts the host",
				"error", err)

			if !sleep(ctx, backoff) {
				return ctx.Err()
			}

			continue
		}
		// Only after recovery: before this point an interruption for an instance
		// left by an earlier process has no in-memory owner and would be discarded
		// as unrelated.
		startWatcher()

		if err := opts.Recovered(); err != nil {
			log.Error("could not keep what this recovery established; not taking work until it is kept",
				"error", err, "retry_in", backoff)

			if !sleep(ctx, backoff) {
				return ctx.Err()
			}

			continue
		}

		opts.Ready()

		err := serve(ctx, c, compute, log, opts, false)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// SUPERSEDED IS NOT SOMETHING TO RETRY, and re-registering is the specific
		// wrong move. It would take the name back from whichever host holds it now,
		// that host would take it back in turn, and the control plane's accounting
		// would follow neither while both ran containers against the same leases.
		// Two hosts under one node name is a configuration mistake — a certificate
		// bundle copied to both, or the same node.name in two files — and an
		// operator has to fix it.
		//
		// STOPPING IMMEDIATELY IS ALSO WRONG. This process may be holding compute
		// right now, and the control plane keeps its heartbeat and result routes
		// open precisely so it can finish. Exiting cancels the janitor, and the
		// replacement cannot adopt what it cannot see — the container is on this
		// machine — so the lease is renewed by nobody and its capacity is resold
		// under a running job.
		if errors.Is(err, ErrSuperseded) {
			drain(ctx, c, compute, log, opts)

			return fmt.Errorf("this node has been superseded: %w", err)
		}

		// A NODE THAT CAN NOW DO MORE SAYS SO, by registering again with it (#1302).
		if errors.Is(err, errCapabilityGained) {
			continue
		}

		// RE-REGISTERING IS THE ONLY ANSWER to being unknown, and it is what a node
		// meets after the control plane restarts. Anything else is retried in
		// place by serve itself.
		if errors.Is(err, ErrUnregistered) {
			log.Warn("the control plane no longer knows this node; registering again")

			continue
		}

		// AND TO A CONTROLLER THAT STOPPED ANSWERING, when there is another: the
		// registration tries each in turn. serve said so when it returned.
		if errors.Is(err, errControlPlaneLost) {
			continue
		}

		log.Error("the command loop stopped; registering again", "error", err)

		if !sleep(ctx, backoff) {
			return ctx.Err()
		}
	}
}

// errCapabilityGained ends serve when a sweep finds this node can do more with
// workspaces than its registration said: the answer is to register again, which says it.
var errCapabilityGained = errors.New("nodeclient: this node can do more with workspaces than it registered")

// errControlPlaneLost ends serve when the controller a node is registered with
// has stopped answering and the node knows another: the answer is to register
// again, which tries each controller in turn.
var errControlPlaneLost = errors.New("nodeclient: the control plane stopped answering")

// lostAfter is how many polls in a row must go unanswered before a node with
// another controller to try registers again.
const lostAfter = 2

// drainServingDone is a test hook the drain's serving worker calls as it
// returns; nil in production.
var drainServingDone func()

// recordRegistration publishes the record for an accepted registration, or
// logs why it could not, with the path and the operation, on every failure.
func recordRegistration(c *Client, log *slog.Logger, opts LoopOptions) {
	if opts.Registered != nil {
		opts.Registered()
	}

	err := publishRegistration(c, opts)

	switch {
	case err == nil:
	// A NODE RUN BY HAND, NOT BY ITS UNIT: no systemd invocation, and no runtime
	// directory, which only the unit's RuntimeDirectory makes. Nothing inspects a
	// record for such a process, so its absence is reported, not raised. Only the
	// log's level changes: the write was attempted as for any node, and every
	// other failure, a unit's own included, stays an error.
	case errors.Is(err, errNoRegistrationDirectory) && invocationID() == "":
		log.Info("no registration record is kept: this node is not running under its service unit, "+
			"whose runtime directory holds it", "path", opts.RegistrationRecordPath)
	default:
		log.Error("could not record this registration; the node keeps serving and tries "+
			"again at its next registration", "path", opts.RegistrationRecordPath, "error", err)
	}

	if opts.ImageAcceptanceDir == "" {
		return
	}

	// THE DEPLOYMENT'S IMAGE ACCEPTANCE, from the same accepted registration, or
	// that its control plane does not say: silence is not "accepts none". A
	// record that could not be replaced is removed, so the image commands refuse
	// rather than complete a generation by an answer this node no longer holds.
	accepted, carried := c.ImageAcceptance()
	if err := imageaccept.Write(opts.ImageAcceptanceDir, opts.Deployment, carried, accepted, opts.now()); err != nil {
		log.Error("could not record which image components the deployment accepts; the image "+
			"commands refuse until the node records it at its next registration", "error", err)

		if err := imageaccept.Remove(opts.ImageAcceptanceDir); err != nil {
			log.Error("could not remove the earlier record of which image components the "+
				"deployment accepts, which the image commands may still read", "error", err)
		}
	}

	// THE NODE'S MACOS LIMIT, from the same registration. A record that could not be
	// replaced is removed, so a verification refuses rather than count its probe against
	// a limit this node no longer holds.
	limit, said := c.MacOSLimit()
	if err := macoslimit.Write(opts.ImageAcceptanceDir, opts.Deployment, said, limit, opts.now()); err != nil {
		log.Error("could not record this node's macOS limit; a macOS verification refuses until "+
			"the node records it at its next registration", "error", err)

		if err := macoslimit.Remove(opts.ImageAcceptanceDir); err != nil {
			log.Error("could not remove the earlier record of this node's macOS limit, which a "+
				"verification may still read", "error", err)
		}
	}
}

// drain keeps a superseded node's obligations alive until it has none.
//
// It takes no new work — the control plane refuses it — and does the two things
// that let compute finish and be accounted for: renew what is held, and tend it
// so a lease is released once its container is confirmed gone. When nothing is
// held, this process has nothing left that anybody depends on.
//
// Bounded by the caller's context and nothing else, deliberately. A time limit
// here would be a limit on how long a job may run, which billet does not impose
// anywhere: the operator's fix is to stop the duplicate host, and until they do,
// holding the lease is the safe direction.
func drain(ctx context.Context, c *Client, compute Compute, log *slog.Logger, opts LoopOptions) {
	// EVERYTHING RUNNING HERE IS NOW UNACCOUNTED FOR, which is what custody
	// means. The completion of a job running on this host is routed to whichever
	// process owns the name — the replacement — which cannot see it, reports the
	// destroy as done, and lets the lease go. Nothing would ever finish this work
	// otherwise: Tend is what confirms compute gone and releases its lease, and
	// Tend only looks at custody.
	compute.Superseded()

	if !compute.Holding() {
		return
	}

	log.Warn("another process has registered as this node; not taking further work, but " +
		"keeping the leases of compute already running here renewed until it finishes. " +
		"Stop whichever host is not meant to be this node")

	grace := opts.DrainTimeout
	if grace <= 0 {
		grace = defaultDrainTimeout
	}

	followCtx, stopFollowing := context.WithCancel(ctx)

	var following sync.WaitGroup

	following.Go(func() { followCustody(followCtx, c, compute, log, opts) })

	defer func() {
		stopFollowing()
		following.Wait()
	}()

	if waitForHolding(ctx, compute, log, opts, grace,
		"stop this process; it has been superseded and is only finishing what it holds") {
		log.Info("everything this node was holding has finished; stopping")
	}
}

// custodyClaimEvery is the pause between one finished claim and the next. Each costs the
// controller a ledger read per lease, and one that has to pass over a controller that has
// gone takes that controller's dial as well. A lease's default TTL, which a claim has to
// beat for the next renewal to land, is nine of these.
const custodyClaimEvery = 10 * time.Second

// followCustody keeps what a superseded process holds known to the controller that
// serves, for as long as the wait lasts (#685). A controller's ownership record
// does not survive it, so a promoted or restarted one would refuse this process
// its own leases, and it must not register: that would take the name back from the
// process that holds it. So it says what it holds on a route that takes no name, to
// whichever controller answers.
//
// BEST EFFORT, as custody's other calls are: a claim that fails is asked again, and
// what it leaves is the wait a superseded process always had.
func followCustody(ctx context.Context, c *Client, compute Compute, log *slog.Logger, opts LoopOptions) {
	follower, ok := compute.(CustodyFollower)
	if !ok {
		return
	}

	every := custodyClaimEvery
	if opts.Backoff > 0 {
		every = opts.Backoff
	}

	failing := false

	for ctx.Err() == nil {
		if leases := follower.CustodyLeases(); len(leases) > 0 {
			_, err := c.ClaimCustody(ctx, leases)

			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				// ONCE, AND AGAIN ONLY AFTER IT HAS WORKED: this repeats for as long as
				// a controller is away, and an operator already has the wait's warning.
				if !failing {
					log.Warn("could not tell the control plane what this superseded process still holds; "+
						"asking again", "error", err)
				}

				failing = true
			default:
				failing = false
			}
		}

		if !sleep(ctx, every) {
			return
		}
	}
}

// stopGracefully waits for the compute this node is holding to finish before
// letting the process exit.
//
// THE SAME WAIT AS A SUPERSEDED NODE'S, WITHOUT THE HAND-OVER, and the missing
// call is the whole difference. drain opens with compute.Superseded() because
// after supersession the control plane routes those completions to whichever
// process now holds the name; moving the work into custody is what stops this
// process waiting for reports that will never come to it.
//
// A SIGTERM is not that. Nobody is taking over, the completions still belong
// here, and calling Superseded would strand the very reports this wait exists
// for. The work stays exactly where it is and Holding() drains it.
//
// Nothing is served during this wait, so no new launch can arrive: serve has
// already returned, which is what brought us here.
func stopGracefully(
	ctx context.Context, c *Client, compute Compute, log *slog.Logger, opts LoopOptions, recovered bool,
	startJanitor func(),
) error {
	drainRequested := opts.DrainRequested != nil && opts.DrainRequested()

	// A HANDOFF ENDS HERE, exactly as a second signal ends the wait below: the
	// compute keeps running, its leases stay charged, the host leaves placement,
	// and the next node process adopts what it finds (Recover runs at every
	// registration). The VMMs live in cgroups of their own, outside the unit's,
	// so stopping the service does not stop them.
	//
	// ONLY ONCE THE WITHDRAWAL HAS LANDED. The next process takes over what this
	// one owned only from a process the plane recorded as withdrawn; without that
	// record the leases stay with this exited process and a completion's destroy
	// never reaches the guest, so a withdrawal that did not land drains instead.
	// That holds whether or not this process knows what it holds: a successor
	// stopped before its first recovery may already own what it registered with.
	if opts.HandOverOnStop && !drainRequested {
		if withdraw(ctx, c, log, opts) {
			// WHAT IS KNOWN OF THE JOBS IS KEPT FOR THE NEXT PROCESS, which adopts
			// them and continues measuring them from it (#384). Only now: a
			// withdrawal that did not land drains instead, and measures them here.
			if h, ok := compute.(HandingOver); ok {
				h.HandOver(context.WithoutCancel(ctx))
			}
			log.Info("handing over to the next node process: the compute running here keeps " +
				"running and is adopted when billet node starts again")
			opts.ended(nodeending.HandedOff, drainRequested)

			return nil
		}

		log.Warn("the withdrawal did not land, so the next node process could not take over " +
			"what this one runs; draining instead")
	}

	// AN UNRECOVERED PROCESS DOES NOT KNOW IT HOLDS NOTHING (#374). Until its
	// first recovery Holding() cannot see the guests a previous process left, and
	// a process that registered may already own them, so it recovers before an
	// empty answer is believed. A stop asked to drain keeps trying for as long as
	// it takes, because the operation that asked is about to take the host or its
	// networking apart; any other stop tries unrecoveredStopAttempts times and
	// then stops as it always did, so a node whose provider is broken can still
	// be stopped to be mended, and its next process adopts what it leaves. A
	// process that never registered was given nothing; one the plane has since
	// forgotten was, which is why this asks EverRegistered and not the wire
	// version a forgotten registration clears. A second signal ends the attempt
	// either way.
	//
	// SUPERSEDED THERE IS SUPERSEDED FOR THE REST OF THE STOP. Another process
	// holds the name, so this one hands what it runs to custody once, here, and
	// neither polls, registers nor withdraws again: a registration after a
	// failover would take the name back from the process that holds it.
	supersededBefore := false

	if !recovered && (drainRequested || c.EverRegistered()) {
		attempts := 0
		if !drainRequested {
			attempts = unrecoveredStopAttempts
		}
		recovered, supersededBefore = recoverBeforeDrain(ctx, c, compute, log, opts, startJanitor, attempts)
	}

	if supersededBefore {
		compute.Superseded()
	}

	// A node holding nothing stops at once. The drain is for work in flight, not
	// a delay every restart pays.
	//
	// AND IT SAYS IT IS LEAVING. Stopping is the one moment the control plane
	// cannot tell from a partition on its own, and until it is told it goes on
	// placing work here for a whole silence window.
	//
	// Nil for the same reason as the two paths below: this is the shutdown
	// succeeding, and the caller turns what comes back into a process exit status.
	if !compute.Holding() {
		if !supersededBefore {
			withdraw(ctx, c, log, opts)
		}

		// HOLDING NOTHING IS A DRAIN ONLY WHEN THIS PROCESS KNEW WHAT ITS HOST RUNS.
		// One that never registered was given nothing; one that registered and
		// never recovered may own guests it cannot see, and leaves them running.
		switch {
		case recovered:
			opts.ended(nodeending.Drained, drainRequested)
		case supersededBefore:
			opts.ended(nodeending.Superseded, drainRequested)
		case !c.EverRegistered():
			opts.ended(nodeending.Idle, drainRequested)
		default:
			opts.ended(nodeending.LeftRunning, drainRequested)
		}

		return nil
	}

	// THE GUESTS THIS DRAIN WAITS FOR ARE ANSWERED. A stop that arrived while
	// recovery kept failing never reached Ready, and a recovered guest's cache
	// would otherwise wait unanswered for the whole drain.
	if opts.Ready != nil {
		opts.Ready()
	}

	grace := opts.DrainTimeout
	if grace <= 0 {
		grace = defaultDrainTimeout
	}

	// NO DEADLINE. This waits for the compute already running here for as long as
	// it runs. A job may run for days, billet imposes no limit on one, and elapsed
	// time is not evidence that a job stopped making progress — so a timer here
	// was deciding when to stop answering the control plane, which is when a
	// FINISHED job's Destroy can no longer be delivered and its container is left
	// for the next start to re-adopt.
	//
	// `grace` survives as the point where this starts SAYING the drain is long;
	// see the warning inside waitForHolding.
	drainCtx, endDrain := context.WithCancel(context.WithoutCancel(ctx))
	defer endDrain()

	// A SECOND SIGNAL ENDS THE WAIT, not the process. The goroutine also selects
	// on drainCtx so it cannot outlive the drain — one parked on a hurry channel
	// nobody closes would leak in every node that drains normally, which is all
	// of them.
	if opts.Hurry != nil {
		go func() {
			select {
			case <-opts.Hurry:
				endDrain()
			case <-drainCtx.Done():
			}
		}()
	}

	log.Info("draining: not taking new work, waiting for the compute already running "+
		"here for as long as it takes", "report_after", grace)

	// IT KEEPS ANSWERING THE CONTROL PLANE, without which the drain is useless in
	// the ordinary case.
	//
	// Tend advances CUSTODY: work this node adopted or could not account for. A
	// job running normally is not custody, and what removes it is a Destroy, which
	// arrives over this command poll after the control plane learns from GitHub
	// that the job finished. Stop polling and that message can never be delivered,
	// so Holding() stays true until the whole grace expires — a node that always
	// waits its maximum, which is the opposite of draining.
	//
	// Launches are refused while this runs; see execute.
	var serving sync.WaitGroup

	// superseded records that another process took the name during the drain,
	// after which this one has nothing to withdraw: the plane places on the
	// replacement, and asking would only be refused.
	var superseded atomic.Bool

	superseded.Store(supersededBefore)

	// follow starts following custody once this process is known to be superseded,
	// joined with the worker, which is what ends it.
	follow := sync.OnceFunc(func() {
		serving.Go(func() { followCustody(drainCtx, c, compute, log, opts) })
	})

	serving.Add(1)

	go func() {
		defer serving.Done()
		// A test hook, closed as the worker returns, so a fixture can observe
		// the worker's completion independently of the shutdown join.
		defer func() {
			if drainServingDone != nil {
				drainServingDone()
			}
		}()

		// A PROCESS SUPERSEDED BEFORE THE DRAIN SERVES NOTHING: its commands go to
		// the process that holds the name, and what it runs is custody, which
		// the wait below tends.
		if supersededBefore {
			follow()

			return
		}

		// register is a registration this drain still needs: once the control
		// plane forgot this node or its controller stopped answering, it asks
		// again until one accepts, and polls only then. Polling the controller it
		// lost between two failed rounds would take two more unanswered polls to
		// notice it again.
		register := false

		for drainCtx.Err() == nil {
			if register {
				if err := c.Register(drainCtx, opts.registration()); err != nil {
					// SUPERSEDED BY THE REGISTRATION ITSELF IS STILL SUPERSESSION: the
					// plane rejecting this registration because another process
					// holds the name is the same fact a poll answers with, and is
					// handled the same way, at once, rather than retried into a
					// second refusal.
					if errors.Is(err, ErrSuperseded) {
						log.Warn("another process registered as this node while it was draining; " +
							"keeping its leases renewed until what is running here finishes")
						compute.Superseded()
						superseded.Store(true)
						follow()

						return
					}

					log.Error("could not register again while draining", "error", err)

					if !sleep(drainCtx, backoffFor(opts, c)) {
						return
					}

					continue
				}

				// A DRAIN'S RE-REGISTRATION IS A REGISTRATION, and publishes.
				recordRegistration(c, log, opts)

				register = false
			}

			err := serve(drainCtx, c, compute, log, opts, true)
			if drainCtx.Err() != nil {
				return
			}

			// SUPERSEDED DURING A DRAIN IS STILL SUPERSESSION. Another process now
			// owns this name, so the completions this wait depends on are being
			// routed there instead. Handing the work to custody is what lets Tend
			// finish it here rather than waiting for reports that will never come.
			if errors.Is(err, ErrSuperseded) {
				log.Warn("another process registered as this node while it was draining; " +
					"keeping its leases renewed until what is running here finishes")
				compute.Superseded()
				superseded.Store(true)
				follow()

				return
			}

			if errors.Is(err, ErrUnregistered) || errors.Is(err, errControlPlaneLost) {
				log.Warn("the control plane no longer knows this node, or stopped answering; registering " +
					"again so it can still be told to destroy what is running here")

				register = true

				continue
			}

			if !sleep(drainCtx, backoffFor(opts, c)) {
				return
			}
		}
	}()

	drained := waitForHolding(drainCtx, compute, log, opts, grace,
		"send a second signal; the wait ends and the compute is left running")

	// Stop serving before returning, and JOIN it: a command still in flight would
	// otherwise outlive Run and act on a node that has stopped.
	endDrain()
	serving.Wait()

	// AFTER THE WAIT, NEVER DURING IT, and on both ways out of it. A withdrawal
	// says this process will not poll again, which is only true once serving has
	// stopped; and it removes the host from placement without touching a lease,
	// so it is as right for a drain the operator cut short — the compute stays
	// running, its leases stay charged, and nothing new should be aimed here —
	// as for one that finished. A superseded process is the exception: the name
	// is somebody else's now and the plane would refuse it.
	if !superseded.Load() {
		withdraw(ctx, c, log, opts)
	}

	// A WAIT THAT EMPTIED IS A DRAIN ONLY WHEN THIS PROCESS KNEW WHAT ITS HOST
	// RUNS: a recovery that adopted one guest and failed on the next leaves the
	// second outside Holding() for the whole wait.
	switch {
	case drained && recovered:
		opts.ended(nodeending.Drained, drainRequested)
	case superseded.Load():
		opts.ended(nodeending.Superseded, drainRequested)
	default:
		opts.ended(nodeending.LeftRunning, drainRequested)
	}

	if drained {
		log.Info("everything running here has finished; stopping")

		// NIL, NOT ctx.Err(). A cancelled context is how this stops ON PURPOSE, and
		// returning it makes the process exit 1 for a shutdown that did exactly what
		// it was asked. Measured on a packaged host: `systemctl stop billet-node`
		// left the unit Result=exit-code, ExecMainStatus=1, ActiveState=failed, so
		// `systemctl is-failed` answered yes after every clean drain and any
		// monitoring watching unit state reported a crash. The control plane already
		// takes this position for the same reason — see Server.Run.
		return nil
	}

	// NO TEARDOWN FOLLOWS THIS, and saying so plainly is better than implying one.
	// A node does not destroy its own compute on the way out: the containers
	// outlive this process, Recover re-adopts them when it starts again, and the
	// control plane's reaper reclaims the leases once they expire. Destroying them
	// here would kill jobs that are still running to save capacity that comes back
	// on its own.
	log.Warn("stopped waiting for the compute still running here; it keeps running and " +
		"will be re-adopted when this node starts again, and its capacity is held " +
		"until the reaper reclaims it")

	// ALSO NIL, and this is the less obvious half. Compute was left running, which
	// reads like a failure — but it is the documented outcome of an operator
	// escalating a drain, the containers are re-adopted on the next start, and the
	// warning above is how it is reported. Exiting non-zero would additionally
	// have systemd mark the unit failed, which is a claim about the SERVICE rather
	// than about the compute, and the service did what it was told.
	return nil
}

// withdrawAttempts bounds how many times a stopping node asks to be taken out of
// placement.
//
// A FEW, NOT FOREVER. The node is exiting, and a control plane that cannot
// record the withdrawal falls back to forgetting the host by silence — the
// behaviour this replaces, not a new failure. Three attempts cover a ledger
// blip; anything longer would hold up a stop to shave minutes off a window
// that closes on its own.
const withdrawAttempts = 3

// withdraw tells the control plane this node will not poll again.
//
// ONLY ONCE THE NODE HOLDS NOTHING IT IS STILL SERVING, which is why it is
// called from stopGracefully alone and after its wait. A node that says it is
// leaving while a launch is in flight would have its queued commands answered
// "nothing started" by the plane while its own report was about to say
// otherwise.
//
// BEST EFFORT, AND SAID SO. What a withdrawal buys is placement moving to the
// other hosts at once rather than after the silence window; what it can never
// change is the exit status, because a stop that did what it was asked is not a
// failure — so every outcome here ends in a log line and a return.
func withdraw(ctx context.Context, c *Client, log *slog.Logger, opts LoopOptions) bool {
	wire := c.WireVersion()

	// NEVER REGISTERED, so nothing to withdraw: the plane does not know this
	// process, and asking would only be answered "register again".
	if wire == 0 {
		return false
	}

	// CHECKED WHERE IT IS EMITTED. An older control plane has no route for this
	// and answers it with a bare 404, which would read here as a decode failure
	// on every clean stop of every node in the fleet.
	if wire < nodeapi.VersionNodeWithdrawal {
		log.Info("this control plane is too old to be told that this node is leaving, so it "+
			"will keep placing work here until it forgets the node by silence",
			"protocol", wire, "needs", nodeapi.VersionNodeWithdrawal)

		return false
	}

	// THE CALLER'S CONTEXT IS THE CANCELLED ONE — that is what brought the node
	// here. Each request still carries the client's own deadline.
	withdrawCtx := context.WithoutCancel(ctx)

	var err error

	for attempt := 1; attempt <= withdrawAttempts; attempt++ {
		err = c.Withdraw(withdrawCtx)

		switch {
		case err == nil:
			log.Info("withdrew from placement; the control plane will not aim work here " +
				"until this node registers again")

			return true

		case errors.Is(err, ErrUnregistered):
			// The plane forgot this node already, so there is nothing to withdraw.
			return false

		case errors.Is(err, ErrSuperseded):
			log.Info("another process is registered as this node, so this one has nothing "+
				"to withdraw", "error", err)

			return false

		case errors.Is(err, ErrRefused):
			// A verdict rather than an outage; asking again cannot change it.
			log.Warn("the control plane refused this node's withdrawal; it keeps placing "+
				"work here until it forgets the node by silence", "error", err)

			return false
		}

		if attempt < withdrawAttempts {
			sleep(withdrawCtx, opts.pollBackoff())
		}
	}

	log.Warn("could not withdraw from placement; the control plane keeps placing work "+
		"here until it forgets this node by silence",
		"attempts", withdrawAttempts, "error", err)

	return false
}

// unrecoveredStopAttempts is how often an ordinary stop of a process that never
// recovered tries to, before it believes an empty Holding().
const unrecoveredStopAttempts = 3

// recoverBeforeDrain registers if this process never did and recovers, until it
// succeeds, a second signal arrives, another process is found to hold this
// node's name or, when attempts is positive, that many attempts have failed,
// and says whether it recovered and whether it was superseded. The janitor starts once a
// registration has told it the lease TTL and before anything is recovered,
// exactly as at an ordinary registration: recovery adopts leases, and a drain
// can outlast their TTL many times over while Tend's provider calls are not
// what renews them.
func recoverBeforeDrain(
	ctx context.Context, c *Client, compute Compute, log *slog.Logger, opts LoopOptions,
	startJanitor func(), attempts int,
) (bool, bool) {
	recoverCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	if opts.Hurry != nil {
		go func() {
			select {
			case <-opts.Hurry:
				cancel()
			case <-recoverCtx.Done():
			}
		}()
	}

	// lost is a controller that gave no answer to the last attempt, where the
	// node knows another: the registration it holds is with a controller that
	// may be gone, so it registers again, which tries every controller from that
	// one. Without it a drain recovering across a failover asks the dead one for
	// as long as the drain lasts.
	lost := false

	for attempt := 1; recoverCtx.Err() == nil; attempt++ {
		var err error
		if c.WireVersion() == 0 || lost {
			err = c.Register(recoverCtx, registrationWithInventory(recoverCtx, compute, log, opts))
			if err == nil {
				recordRegistration(c, log, opts)
			}
		}
		if err == nil {
			startJanitor()
			err = compute.Recover(recoverCtx)
		}
		if err == nil {
			return true, false
		}

		// SUPERSEDED IS A VERDICT, NOT AN OUTAGE. Another process holds this
		// name, so registering again would take it back from the host that has
		// it, and asking again would be refused for as long as the drain lasts.
		if errors.Is(err, ErrSuperseded) {
			log.Warn("another process registered as this node before this one knew what its host "+
				"runs; not recovering further, and keeping what runs here in custody", "error", err)

			return false, true
		}

		lost = c.Controllers() > 1 && errors.Is(err, errNoAnswer)

		if attempts > 0 && attempt >= attempts {
			log.Error("could not learn what this host runs before stopping; stopping anyway, "+
				"and the next node process adopts what it finds", "attempts", attempt, "error", err)

			return false, false
		}

		log.Error("stopping before this process knew what its host runs; recovering before "+
			"deciding whether it holds anything", "error", err)

		if !sleep(recoverCtx, backoffFor(opts, c)) {
			return false, false
		}
	}

	return false, false
}

// backoffFor is the pause after a failed registration or poll.
//
// A SECOND WITH SEVERAL CONTROLLERS, five with one. A failover is a node
// registering with whichever controller serves, and every round of the backoff
// is time after the promotion that no node is registered; a round costs little,
// because a standby serves no wire and refuses the connection at once and a
// controller that is gone is bounded by the dial timeout. With one controller
// there is nowhere else to go and the pace stays what it was.
func backoffFor(opts LoopOptions, c *Client) time.Duration {
	if opts.Backoff > 0 {
		return opts.Backoff
	}

	if c.Controllers() > 1 {
		return time.Second
	}

	return 5 * time.Second
}

// waitForHolding tends custody until this node is holding nothing, reporting
// whether it got there before the context ended.
//
// Shared by the supersession drain and the signal drain so the two cannot drift.
// What they must NOT share is the step before it — see stopGracefully.
// stopHint names what ends this particular wait, because the two callers differ
// and neither answer is right for both: a drain is ended by an operator's second
// signal, while a superseded process has had no signal at all and is ended by the
// first one. A warning that prescribes the wrong lever is worse than one that
// prescribes none.
func waitForHolding(
	ctx context.Context, compute Compute, log *slog.Logger, opts LoopOptions,
	reportAfter time.Duration, stopHint string,
) bool {
	every := opts.SweepEvery
	if every <= 0 {
		every = time.Second
	}

	// A DRAIN THAT CANNOT END ITSELF HAS TO BE AUDIBLE. Nothing bounds this wait,
	// so the only thing that can tell an operator their node has been draining for
	// a day is the node saying so on a cadence — and a node that looks wedged is
	// one somebody kills, which is the outcome the whole change exists to avoid.
	started := time.Now()

	// HOLDING IS ASKED OFTEN AND TEND ONLY ON THE SWEEP CADENCE. Holding is an
	// in-memory read; Tend asks the provider and writes the ledger. Asking Holding
	// only once per sweep kept every drained host out of service for up to a whole
	// sweep interval (five minutes in production) after its last job's compute was
	// destroyed, and a rollout paid that once per host.
	check := min(every, holdingCheckEvery)

	var warnedAt, tendAt time.Time

	for compute.Holding() {
		if !time.Now().Before(tendAt) {
			err := compute.Tend(ctx)

			// CANCELLATION FIRST, BECAUSE BOTH LINES BELOW WOULD BE WRONG. A Tend
			// that was still running when the wait ended returns context.Canceled,
			// which is not a custody failure — and the overrun warning would tell an
			// operator to send a signal they have already sent. Neither is a lie
			// worth logging at the moment somebody is watching a shutdown.
			if ctx.Err() != nil {
				return false
			}

			if err != nil {
				log.Error("could not advance custody while draining", "error", err)
			}

			tendAt = time.Now().Add(every)
		}

		if waited := time.Since(started); waited >= reportAfter &&
			(warnedAt.IsZero() || time.Since(warnedAt) >= drainWarnEvery) {
			warnedAt = time.Now()

			log.Warn("still waiting for the compute running here, and this will not "+
				"time out: a node waits for as long as the work runs. Nothing is "+
				"destroyed by waiting",
				"waited", waited.Truncate(time.Second), "report_after", reportAfter,
				"stop_waiting", stopHint)
		}

		if !sleep(ctx, check) {
			return false
		}
	}

	return true
}

// holdingCheckEvery bounds how long a draining node goes on waiting after the
// last compute it held is gone.
const holdingCheckEvery = 2 * time.Second

// drainWarnEvery bounds how often an overrunning node drain repeats itself.
//
// Often enough that an operator watching a log learns the node is still waiting,
// rarely enough that a multi-day drain does not write a book. The control plane
// uses the same interval for the same reason.
const drainWarnEvery = 15 * time.Minute

// renewIfDue replaces this node's certificate before it expires.
//
// BEST EFFORT, AND QUIET WHEN IT FAILS. The window is a third of the
// certificate's remaining life — months, not hours — so a control plane that is
// down for a week costs nothing but a retry on the next pass. Making a renewal
// failure fatal would take a node out of the fleet over something it has ample
// time to do later.
//
// It is loud when it SUCCEEDS, because a certificate changing under a running
// host is exactly the kind of thing an operator wants in the log when they are
// working out why a fingerprint moved.
func renewIfDue(ctx context.Context, c *Client, log *slog.Logger, opts LoopOptions) {
	if opts.Identity == nil {
		return
	}

	left, due := wirecert.RenewalDue(opts.Identity.Leaf())
	if !due {
		return
	}

	certPEM, keyPEM, caPEM, err := c.Renew(ctx, c.node)
	if err != nil {
		log.Warn("could not renew this node's certificate; will try again",
			"expires_in", left.Round(time.Hour), "error", err)

		return
	}

	if err := opts.Identity.Replace(certPEM, keyPEM, caPEM); err != nil {
		// The OLD certificate is still in force: Replace verifies before it
		// installs, so a bad renewal leaves a working node working.
		log.Error("the control plane signed a certificate this node cannot use; keeping the "+
			"current one", "expires_in", left.Round(time.Hour), "error", err)

		return
	}

	// THE CLEANUP IS SEPARATE FROM THE RENEWAL. Installing succeeded; failing to
	// delete the generation it replaced leaves a second copy of this node's
	// private key on disk, which is worth saying now rather than at the next
	// restart — the process may not restart for months.
	if stale := opts.Identity.StaleCopies(); stale != nil {
		log.Warn("renewed this node's certificate, but the generation it replaced could not "+
			"be removed; a second copy of this node's private key is still on disk. Delete it",
			"error", stale)
	}

	log.Info("renewed this node's certificate",
		"not_after", opts.Identity.Leaf().NotAfter)
}

// serve polls for commands until something needs the caller to re-register.
func serve(ctx context.Context, c *Client, compute Compute, log *slog.Logger, opts LoopOptions, draining bool) error {
	sweepAt := time.Now().Add(opts.SweepEvery)

	// A LAUNCH ALREADY EXECUTING FINISHES; THE STOP DOES NOT CANCEL IT (#393). A
	// stop cut the first live handover's launch off while it sized its root disk,
	// which wasted the launch, held its capacity in quarantine for minutes and
	// read like a storage fault, when the launch was seconds of work. Only the
	// operator's second signal cancels one.
	launchCtx, endLaunches := launchContext(ctx, opts.Hurry)

	// SAID WHEN THE STOP ARRIVES, while the launches it waits for run, whether
	// they overlap or run inline: a stop that waits in silence is one somebody
	// kills.
	var executing atomic.Int32
	stopSaying := context.AfterFunc(ctx, func() {
		if n := executing.Load(); n > 0 {
			log.Info("waiting for the launches already running to finish before stopping; a second "+
				"signal cancels them", "launches", n)
		}
	})

	// EVERY LAUNCH STARTED HERE IS REPORTED BEFORE serve RETURNS, so a
	// re-registration never runs beside a launch begun under the last one. The
	// wait comes before the cancel: the other order would cancel what it waits for.
	launches := newLaunchSet(opts.LaunchConcurrency)
	// DESTROYS RUN BESIDE THE LOOP where launches may overlap (destroyQueue), and on
	// it where the provider runs one command at a time, as a node always did.
	destroys := newDestroyQueue(opts.Hurry)
	// ONLY WHERE THE PLANE IS TOLD WHICH IT HOLDS (VersionDestroysBeside): an older
	// plane gives back a destroy polled past as lost, on every poll.
	destroysBeside := opts.LaunchConcurrency > 1 && c.WireVersion() >= nodeapi.VersionDestroysBeside
	// A SESSION ENDS WITH THIS serve, not only with ctx: a node superseded or unregistered returns
	// from here with ctx still live, and an idle terminal must not hold up what its caller does
	// next. Cancelled before the join, once the reads that start sessions have finished.
	var sessions sync.WaitGroup
	defer sessions.Wait()

	sessionCtx, endSessions := context.WithCancel(ctx)
	defer endSessions()

	reads := newLaunchSet(logReadsAtOnce)
	defer reads.wait()

	probes := newLaunchSet(probesAtOnce)
	defer probes.wait()

	defer func() {
		launches.wait()
		destroys.wait()
		stopSaying()
		endLaunches()
	}()

	// THE RELAY CHANNEL LIVES AS LONG AS THIS REGISTRATION, and ENDS FIRST when serve
	// returns, before what it waits for: a registration the plane has said is gone must
	// not go on serving streams while launches and destroys finish. A node registered
	// again dials one for its new registration (VersionRelayChannel).
	channelCtx, endChannel := context.WithCancel(sessionCtx)
	defer endChannel()

	// WHAT THE HOOK IS TOLD IS WHETHER THE WORKER WAS STARTED, set where it is started, not
	// the condition read again.
	started := false

	if opener, ok := compute.(StreamOpener); ok && c.WireVersion() >= nodeapi.VersionRelayChannel {
		sessions.Go(func() { keepChannel(channelCtx, c, nodeapi.ChannelInteractive, opener, log, mux.Options{}) })

		// AND THE BULK CHANNEL, for a browser session's live view (VersionBrowserSessions):
		// a connection of its own, so a screencast never sits in front of a keystroke.
		if c.WireVersion() >= nodeapi.VersionBrowserSessions {
			sessions.Go(func() { keepChannel(channelCtx, c, nodeapi.ChannelBulk, opener, log, mux.Options{}) })
		}

		started = true
	}

	if opts.channelDecided != nil {
		opts.channelDecided(started)
	}

	// CUSTODY IS ADVANCED BY ONE CALLER AT A TIME. A launch whose report is lost
	// takes custody from its own goroutine, and the custody it creates can settle
	// at once; Tend and Sweep, on this loop, read and settle the same entries.
	// Before launches overlapped all three ran on this goroutine.
	var custody sync.Mutex

	// unanswered counts the polls in a row the controller gave no answer to.
	unanswered := 0

	// gained says a sweep found this node can do more with workspaces than it registered.
	var gained atomic.Bool

	tend := func() error {
		custody.Lock()
		defer custody.Unlock()

		return compute.Tend(ctx)
	}

	maintain := func() {
		custody.Lock()
		err := compute.Sweep(ctx)
		custody.Unlock()
		// NOT FATAL. A sweep that fails leaves orphans for the next one; a node
		// that stopped serving because of it would leave every job queued
		// instead. AND NOT A FAILURE WHEN THE NODE IS STOPPING: a sweep or a
		// Tend still running when the signal lands returns the cancellation,
		// and logging that as a failure puts a broken-looking line in front of
		// whoever is watching the stop. The drain's Tend keeps the same rule.
		if err != nil && ctx.Err() == nil {
			log.Error("sweep failed; orphaned compute may be left behind", "error", err)
		}

		// TENDED ON THE SAME CADENCE. Custody entries are what let go of a
		// lease once the compute behind it is confirmed gone; without this the
		// janitor renews them forever and the capacity is never returned. The
		// keepalive goroutine only holds them — this is what ends them.
		if err := tend(); err != nil && ctx.Err() == nil {
			log.Error("could not advance custody; leases for compute that may already be "+
				"gone will keep being renewed until this succeeds", "error", err)
		}

		// ONCE THE SWEEP HAS RUN, which is what readies an egress host whose namespace's
		// tables another node held (#1302), whether it ran here or in the destroys' line:
		// what it adds is registered again, after the next poll this process is still
		// answered by. Not while draining, which takes no work.
		if !draining && opts.WorkspacesNow != nil && opts.workspaces.awaiting() &&
			opts.workspaces.gain(opts.WorkspacesNow(ctx)) {
			gained.Store(true)
		}
	}

	for {
		if err := launches.failed(); err != nil {
			return err
		}

		if err := destroys.failed(); err != nil {
			return err
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// ON THE SAME PASS AS THE SWEEP, so renewal needs no clock of its own. The
		// window is a third of the certificate's life, so a node that polls at all
		// in that time renews; one that does not is not running anyway.
		renewIfDue(ctx, c, log, opts)

		// NOT BESIDE A DESTROY: a sweep reads the host's compute against the leases,
		// and one mid-teardown is neither. While destroys run beside the loop the
		// sweep takes its turn in their line, behind those queued now and ahead of
		// any that come after, so a node always tearing down still sweeps. Only this
		// goroutine queues destroys, so none starts beside a sweep run here.
		if opts.SweepEvery > 0 && time.Now().After(sweepAt) {
			if destroys.busy() {
				destroys.turn(maintain)
			} else {
				maintain()
			}

			sweepAt = time.Now().Add(opts.SweepEvery)
		}

		cmd, ok, err := c.PollHolding(ctx, destroys.held())
		if err != nil {
			if errors.Is(err, ErrUnregistered) || errors.Is(err, ErrSuperseded) || ctx.Err() != nil {
				return err
			}

			// A CONTROLLER THAT TWICE GIVES NO ANSWER IS LOST, where the node knows
			// another: it registers again, which tries every controller from this
			// one, and the one that accepts is the one serving. Twice rather than
			// once, so a blink costs a retry rather than a registration; with one
			// controller there is nowhere else to go and the poll is asked again
			// as it always was.
			//
			// IN A ROW MEANS WITH NO ANSWER BETWEEN THEM, and an error the
			// controller answered with is an answer: a 503 from a controller whose
			// ledger blinked says it is there.
			switch {
			case c.Controllers() > 1 && errors.Is(err, errNoAnswer):
				unanswered++

				if unanswered >= lostAfter {
					log.Warn("lost the control plane; registering again, with whichever controller serves",
						"control_plane", c.Endpoint().String(), "error", err)

					return fmt.Errorf("%w: %w", errControlPlaneLost, err)
				}
			default:
				unanswered = 0
			}

			// A POLL THAT FAILS IS ORDINARY. The control plane may be restarting or
			// the network may have blinked, and the node's job is to keep asking.
			log.Warn("command poll failed; retrying", "error", err, "retry_in", opts.pollBackoff())

			if !sleep(ctx, opts.pollBackoff()) {
				return ctx.Err()
			}

			continue
		}

		unanswered = 0

		// A GAIN IS REGISTERED AT A POLL THAT CAME BACK EMPTY (#1302): the plane answered this
		// process, so no other has taken its name since the last, and nothing it handed out is
		// left unrun; a registration after that is the same as one after the plane restarted.
		if !ok && gained.Load() {
			log.Info("this node can now do more with workspaces than it registered; registering again",
				"workspaces", opts.workspaces.get())

			return errCapabilityGained
		}

		if !ok {
			// A LONG POLL IS ALSO THE CUSTODY CLOCK. Whole-host orphan inventory is
			// intentionally sparse, but known held entries are cheap to check and may
			// be the only thing preventing this node from advertising capacity. EC2
			// commonly finishes an asynchronous termination between two sweeps; waiting
			// for the next five-minute sweep keeps a slot charged after its instance is
			// already gone.
			// AND NOT BESIDE A DESTROY, for the same reason as the sweep: the next idle
			// poll after it tends.
			if compute.Holding() && !destroys.busy() {
				if err := tend(); err != nil && ctx.Err() == nil {
					log.Error("could not advance custody after the command poll; leases for "+
						"compute that may already be gone will keep being renewed until this succeeds",
						"error", err)
				}
			}

			continue
		}

		// A COMMAND CAN WIN THE SAME SELECT AS CANCELLATION. The HTTP server may
		// wake an already-parked poll while the caller is stopping; net/http then
		// returns the command even though this context has just become cancelled.
		// Treat that boundary as part of the drain: refuse a launch, but let a
		// destroy run under a fresh, bounded context so shutdown can still converge.
		run := func() error {
			return reportOutcome(ctx, launchCtx, c, compute, log, &custody, cmd,
				executePolled(ctx, launchCtx, &executing, compute, cmd, draining, c.reqTimeout, c.WireVersion()))
		}

		// A LOG READ RUNS BESIDE THE LOOP ALWAYS: it touches no compute and takes no
		// lease, and a search should not wait out a destroy or an upgrade. NOR THE LOOP
		// FOR A READ: with every slot taken it is answered busy at once, since a destroy
		// behind it matters more, and a reader can ask again.
		// A PROBE OF THE EFS HOMES THE SAME (#1184): it makes a tunnel of its own and
		// touches no compute, and the plane's answer is bounded by its own wait. AND A
		// BROWSER SESSION'S SIGNED-IN PROBE (#1032): it reads a page in a browser already
		// running, changes no compute or custody (the engine orders it against a stop
		// itself), and runs to its whole bound on a page that never decides, which no launch,
		// stop or save on this node should wait out.
		if cmd.Kind == nodeapi.CommandReadLog || cmd.Kind == nodeapi.CommandHomesProbe ||
			cmd.Kind == nodeapi.CommandBrowserProbe {
			slots := reads
			if cmd.Kind == nodeapi.CommandBrowserProbe {
				slots = probes
			}

			if !slots.tryStart(run) {
				busy := "this node is reading as many logs as it may; ask again"

				switch cmd.Kind {
				case nodeapi.CommandHomesProbe:
					busy = "this node is reading as many logs and probes as it may; ask again"
				case nodeapi.CommandBrowserProbe:
					busy = "this node is running as many browser probes as it may; ask again"
				}

				err := reportOutcome(ctx, launchCtx, c, compute, log, &custody, cmd, nodeapi.CommandResult{
					ID: cmd.ID, Error: busy,
				})
				if err != nil {
					return err
				}
			}

			continue
		}

		// AN ATTACH THE SAME: reaching a guest should not wait out a destroy, nor one wait
		// for it, and its session runs on beside everything once it is joined.
		if cmd.Kind == nodeapi.CommandAttach {
			attach := func() error {
				return reportOutcome(ctx, launchCtx, c, compute, log, &custody, cmd,
					attachGuest(sessionCtx, c, compute, cmd, &sessions))
			}

			if !reads.tryStart(attach) {
				err := reportOutcome(ctx, launchCtx, c, compute, log, &custody, cmd, nodeapi.CommandResult{
					ID: cmd.ID, Error: "this node is opening as many terminals as it may; ask again",
				})
				if err != nil {
					return err
				}
			}

			continue
		}

		// A LAUNCH RUNS BESIDE THE LOOP when the provider allows it, and the poll
		// that follows can hand over the next one at once. A draining node refuses
		// launches, which is immediate, so that stays in line. A LAUNCH AFTER A
		// DESTROY OF ITS OWN REQUEST waits for it, read here, on the goroutine that
		// queues destroys, so it names only those queued before it; it holds no slot
		// while it waits, and counts as in flight for the destroys queued after it.
		if cmd.Kind == nodeapi.CommandLaunch && opts.LaunchConcurrency > 1 && !draining {
			if earlier := destroys.pending(cmd.RequestIDOf()); len(earlier) > 0 {
				launches.startBehind(earlier, run)
				if opts.waitsBehind != nil {
					opts.waitsBehind(cmd.RequestIDOf())
				}

				continue
			}

			if launches.start(ctx, run) {
				continue
			}
		}

		// A DESTROY RUNS BESIDE THE LOOP where launches may overlap, behind the
		// launches in flight now and every destroy before it (destroyQueue), so a
		// teardown that waits on a guest never keeps the next launch from being
		// taken. A draining node keeps it on the loop, where a stop's ordering was
		// measured. One past the most a poll names, which a plane counting what this
		// node names never gives, waits for a place, so its poll can name it.
		if cmd.Kind == nodeapi.CommandDestroy && destroysBeside && !draining {
			destroys.waitRoom()
			destroys.submit(cmd.ID, cmd.RequestIDOf(), launches.inFlight(), run)

			continue
		}

		// THE CONTROL PLANE'S TEND AND SWEEP TAKE A TURN IN THE DESTROYS' LINE, behind
		// the launches in flight now, as they waited for both in line: the reaper sends
		// both every thirty seconds, and in line each held the loop until every queued
		// teardown had settled, which is the stall the line exists to end. An
		// inventory and an upgrade still wait on the loop: what they answer is the
		// node as it stands once everything before them has run.
		// UNDER THE CUSTODY MUTEX, as the node's own sweep and tend run: a launch taken
		// since may be taking custody of its own lost report, and in line neither could
		// overlap the other. Released before the report, which may take it.
		if (cmd.Kind == nodeapi.CommandTend || cmd.Kind == nodeapi.CommandSweep) && destroysBeside && !draining {
			destroys.after(launches.inFlight(), func() error {
				if opts.inLine != nil {
					opts.inLine(cmd.Kind)
				}

				custody.Lock()
				// THE SECOND SIGNAL MAY HAVE COME while it waited for custody: then it
				// does not start, as nothing queued does.
				if destroys.stopped() {
					custody.Unlock()

					return nil
				}
				res := executePolled(ctx, launchCtx, &executing, compute, cmd, draining, c.reqTimeout, c.WireVersion())
				custody.Unlock()

				return reportOutcome(ctx, launchCtx, c, compute, log, &custody, cmd, res)
			})

			continue
		}

		// EVERYTHING ELSE WAITS FOR THE LAUNCHES AND DESTROYS IN FLIGHT, so it acts
		// on the node as it would have when commands ran one at a time.
		taken := time.Now()

		if opts.inLine != nil {
			opts.inLine(cmd.Kind)
		}
		launches.wait()
		destroys.wait()

		// A SAVE'S BOUND RUNS FROM WHEN THIS PROCESS TOOK IT, not from when it runs: what it
		// waited behind the launches and destroys in flight is taken off it, so the stop its
		// plane sends once the bound has passed is not held behind a save still running.
		cmd = saveLeft(cmd, time.Since(taken))
		if err := launches.failed(); err != nil {
			return err
		}
		if err := destroys.failed(); err != nil {
			return err
		}

		if err := run(); err != nil {
			return err
		}
	}
}

// saveLeft is cmd with waited taken off its save's bound; a save whose bound passed while
// it waited is marked spent (-1), which its runtime answers at once, touching nothing. Any
// other command is cmd.
func saveLeft(cmd nodeapi.Command, waited time.Duration) nodeapi.Command {
	if cmd.Kind != nodeapi.CommandBrowserSave || cmd.Workspace == nil || cmd.Workspace.Browser == nil ||
		cmd.Workspace.Browser.SaveWithin <= 0 {
		return cmd
	}

	browser := *cmd.Workspace.Browser
	if browser.SaveWithin -= waited.Milliseconds(); browser.SaveWithin <= 0 {
		browser.SaveWithin = -1
	}

	ws := *cmd.Workspace
	ws.Browser = &browser
	cmd.Workspace = &ws

	return cmd
}

// launchContext is what a launch runs under once it has begun: ctx's values
// without its cancellation, ended by hurry (the operator's second signal) or by
// the returned cancel, which the caller runs once every launch has returned.
func launchContext(ctx context.Context, hurry <-chan struct{}) (context.Context, context.CancelFunc) {
	launchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if hurry != nil {
		go func() {
			select {
			case <-hurry:
				cancel()
			case <-launchCtx.Done():
			}
		}()
	}

	return launchCtx, cancel
}

// reportAttempts is how many times a destroy's outcome is sent before the loop
// gives up on it, and reportRetryWait the wait before the second; each later
// wait is one more of it.
const (
	reportAttempts  = 3
	reportRetryWait = time.Second
)

// reportOutcome reports what one command did, taking custody of a launch whose
// report was lost. It returns an error only when the loop must stop serving.
// hurry ends a wait between two reports of a destroy: the operator's second
// signal, which the loop carries as the launches' context.
func reportOutcome(
	ctx, hurry context.Context, c *Client, compute Compute, log *slog.Logger, custody *sync.Mutex,
	cmd nodeapi.Command, res nodeapi.CommandResult,
) error {
	// REPORT AN OUTCOME EVEN IF SHUTDOWN LANDED WHILE THE COMMAND RAN. Using
	// the cancelled polling context here made a successful destroy disappear;
	// the plane waited its whole command timeout while the node had already done
	// exactly what it asked. Report applies its own ordinary request deadline.
	reportCtx := ctx
	if ctx.Err() != nil {
		reportCtx = context.WithoutCancel(ctx)
	}

	err := c.Report(reportCtx, res)

	// A DESTROY'S OUTCOME IS SENT AGAIN, because it may be the last thing a
	// stopping node says: no poll follows to be given the command again (#408),
	// so a report lost to a busy plane left its lease launching until the plane's
	// ten-minute command timeout (#188). The plane takes a repeat as already
	// accounted for and a late one as the proof it is, so sending it twice is
	// safe. Only a failure to be heard is retried: a verdict the plane gave is
	// the same the next time. A launch is never retried here; a lost launch
	// report is custody, below.
	//
	// EVERY RESEND IS DETACHED FROM THE STOP. A first signal landing during the
	// first send or a wait is exactly the stopping node this exists for, and a
	// resend on the cancelled poll context would fail before it left. Each send
	// keeps Report's own deadline; the second signal ends the waits.
retry:
	for attempt := 1; err != nil && attempt < reportAttempts && retriesReport(cmd, err); attempt++ {
		log.Warn("could not report a destroy's outcome; sending it again",
			"command", cmd.ID, "attempt", attempt, "error", err)

		wait := time.NewTimer(time.Duration(attempt) * reportRetryWait)
		select {
		case <-wait.C:
		case <-hurry.Done():
			wait.Stop()

			break retry
		}

		// ASKED AGAIN, because a select with both ready picks either: a timer
		// that fired with the second signal must not start a send after it.
		if hurry.Err() != nil {
			break retry
		}

		err = c.Report(context.WithoutCancel(ctx), res)
	}

	if err == nil {
		return nil
	}

	// THE WORK IS DONE AND THE ANSWER DID NOT LAND. The report was lost and the
	// plane timed the command out, or it arrived late and was answered with
	// ErrCustody — either way the plane has stopped heartbeating the lease while
	// the node holds the instance in its ordinary running set, which nothing
	// renews. The lease is then reaped while the container runs and its capacity
	// is sold twice, so the party that failed to report takes custody.
	//
	// Done before the ErrUnregistered check on purpose: being unknown to the
	// control plane is when custody matters most, and returning first would skip it.
	if res.OK && cmd.Kind == nodeapi.CommandLaunch && cmd.Lease != nil {
		// A FAILURE HERE IS RENEWAL FAILING, NOT CUSTODY FAILING. The
		// runner records the lease before it tries to renew it, precisely
		// because this call happens during the outage that lost the report
		// — so the janitor already owns it and will keep retrying. Never on
		// the poll's context, which a stop may end before or during the
		// report, and a launch the stop let finish lands here: its first
		// renewal would fail on it. The renewal bounds its own request.
		custody.Lock()
		custodyErr := compute.AssumeCustody(context.WithoutCancel(ctx), cmd.Lease, cmd.RequestIDOf())
		custody.Unlock()
		if custodyErr != nil {
			log.Warn("took custody of a launch whose result was lost, but could not "+
				"renew its lease yet; the janitor will keep trying",
				"command", cmd.ID, "lease", cmd.Lease.ID, "error", custodyErr)
		}
	}

	if errors.Is(err, ErrUnregistered) {
		return err
	}

	// No COMMAND is run again here: retrying a launch risks a second container
	// for one job. Only a destroy's report was sent again, above.
	log.Error("could not report a command's outcome; the control plane will treat "+
		"it as unknown, and a launch as custody",
		"command", cmd.ID, "kind", cmd.Kind, "error", err)

	return nil
}

// retriesReport reports whether a command's report that failed with err is sent
// again: a destroy's, when the plane did not answer with a verdict about this
// node, which a second request would only hear again.
func retriesReport(cmd nodeapi.Command, err error) bool {
	if cmd.Kind != nodeapi.CommandDestroy {
		return false
	}

	for _, verdict := range []error{ErrUnregistered, ErrRefused, ErrSuperseded, ErrUnauthenticated} {
		if errors.Is(err, verdict) {
			return false
		}
	}

	return true
}

// ExecuteForTest runs one command, for tests that need the command semantics
// without a control plane to deliver them.
//
// Exported for tests only. The refusal paths — an unknown command kind, a launch
// with no lease — are reachable only from a server that is newer or broken, and
// staging either over a real wire would mean building a deliberately wrong
// control plane to test a node.
func ExecuteForTest(ctx context.Context, compute Compute, cmd nodeapi.Command) nodeapi.CommandResult {
	return executePolled(ctx, ctx, nil, compute, cmd, false, requestTimeout, nodeapi.Version)
}

// executePolled settles the shutdown boundary before a command starts: the
// poll's context decides it, and a launch that passes it runs under launchCtx,
// which the stop does not cancel, counted in executing while it runs (nil
// counts nothing).
func executePolled(
	ctx, launchCtx context.Context,
	executing *atomic.Int32,
	compute Compute,
	cmd nodeapi.Command,
	draining bool,
	shutdownTimeout time.Duration,
	negotiated int,
) nodeapi.CommandResult {
	if ctx.Err() == nil {
		if cmd.Kind != nodeapi.CommandLaunch && !finishedOnceBegun(cmd.Kind) {
			return execute(ctx, compute, cmd, draining, negotiated)
		}
		if executing != nil {
			executing.Add(1)
			defer executing.Add(-1)
		}

		return execute(launchCtx, compute, cmd, draining, negotiated)
	}

	commandCtx, finishCommand := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer finishCommand()

	return execute(commandCtx, compute, cmd, true, negotiated)
}

// finishedOnceBegun is a workspace command that, once begun, a stop lets finish as it
// does a launch: a start or a resume cut off part-way leaves a VMM that never ran,
// its generation used, and a suspend cut off part-way a generation half written.
func finishedOnceBegun(kind nodeapi.CommandKind) bool {
	switch kind {
	case nodeapi.CommandGoldenBuild, nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceResume,
		nodeapi.CommandWorkspaceFork, nodeapi.CommandWorkspaceSuspend, nodeapi.CommandBrowserLaunch,
		nodeapi.CommandBrowserSave:
		return true
	default:
		return false
	}
}

// execute runs one command and describes what happened.
//
// negotiated is the wire version this node's registration settled on. It is
// carried rather than read from the package constant because what a node may be
// asked to do is decided by that agreement, not by what this build prefers.
func execute(
	ctx context.Context, compute Compute, cmd nodeapi.Command, draining bool, negotiated int,
) nodeapi.CommandResult {
	res := nodeapi.CommandResult{ID: cmd.ID}

	// A WORKSPACE OR GOLDEN COMMAND, only on the wire that carries it and only to a
	// node whose runtime runs them; anything else is refused by name, as an unknown
	// kind is, so the plane's reconciler records nothing it would prove.
	if nodeapi.IsWorkspaceCommand(cmd.Kind) {
		runner, ok := compute.(WorkspaceCompute)

		switch {
		case negotiated < nodeapi.VersionWorkspaces:
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionWorkspaces, negotiated)
		case !ok:
			res.Error = fmt.Sprintf("this node runs no workspaces, so it cannot %s", cmd.Kind)
		case cmd.Workspace == nil:
			res.Error = fmt.Sprintf("command %q arrived without what it asks", cmd.Kind)
		case (cmd.Kind == nodeapi.CommandWorkspaceDeliver || len(cmd.Workspace.Deliveries) > 0) &&
			negotiated < nodeapi.VersionRepositoryToken:
			// A TOKEN ONLY ON THE WIRE THAT CARRIES IT (#1001): a plane that negotiated below
			// it never sends one, and one that does is refused rather than believed. A start
			// with nothing to deliver goes on as an older plane sends it.
			res.Error = fmt.Sprintf("command %q delivers to a workspace, which needs protocol %d, and this "+
				"registration negotiated %d", cmd.Kind, nodeapi.VersionRepositoryToken, negotiated)
		case cmd.Workspace.Deliveries.Has(nodeapi.DeliveryWorkspaceSecrets) &&
			negotiated < nodeapi.VersionWorkspaceSecrets:
			// SECRETS ONLY ON THE WIRE THAT CARRIES THEM (#1008), for the same reason.
			res.Error = fmt.Sprintf("command %q delivers secrets to a workspace, which needs protocol %d, and "+
				"this registration negotiated %d", cmd.Kind, nodeapi.VersionWorkspaceSecrets, negotiated)
		case cmd.Kind == nodeapi.CommandWorkspaceDestroySaved && negotiated < nodeapi.VersionWorkspaceCheckout:
			// A REMOVAL ON A SAVED CHECKOUT ONLY ON THE WIRE THAT CARRIES IT (#1039): its
			// answer carries what a plane below it cannot read.
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionWorkspaceCheckout, negotiated)
		case (cmd.Workspace.Deliveries.Has(nodeapi.DeliveryHome) || cmd.Workspace.Name != "" ||
			cmd.Workspace.AgentConversation != "" || cmd.Workspace.AgentResume) && negotiated < nodeapi.VersionHomes:
			// A HOME AND AN AGENT'S START ONLY ON THE WIRE THAT CARRIES THEM (#513), for the
			// same reason. A destroy's home is not refused: this node lets go of what its own
			// record names, and the field is only a hint.
			res.Error = fmt.Sprintf("command %q carries a home or an agent's start, which needs protocol %d, and "+
				"this registration negotiated %d", cmd.Kind, nodeapi.VersionHomes, negotiated)
		case (cmd.Workspace.AgentPrompt != "" || cmd.Workspace.AgentPermissionMode != "") &&
			negotiated < nodeapi.VersionAgentPrompt:
			// AN AGENT'S PROMPT ONLY ON THE WIRE THAT CARRIES IT (#1321): a plane below it never
			// sends one, so one that does is not to be trusted with what it meant.
			res.Error = fmt.Sprintf("command %q carries an agent's prompt, which needs protocol %d, and this "+
				"registration negotiated %d", cmd.Kind, nodeapi.VersionAgentPrompt, negotiated)
		case cephHomeOf(cmd.Workspace) && negotiated < nodeapi.VersionPlaneHomes:
			// A CEPHFS HOME ONLY ON THE WIRE AT WHICH THE CONTROL PLANE PROVISIONS IT (#1157): a
			// plane below it sends the owner alone, for a node that provisions its own, which
			// this one does not, so it is refused by its protocol and the operator told why.
			res.Error = fmt.Sprintf("command %q carries a cephfs home, which the control plane provisions from "+
				"protocol %d, and this registration negotiated %d; upgrade the control plane", cmd.Kind,
				nodeapi.VersionPlaneHomes, negotiated)

			// NOTHING WAS ASKED OF THE RUNTIME, and said so: a resume refused here keeps its
			// generation, and a start goes back to placed rather than read as one that ran.
			if nodeapi.LaunchesWorkspace(cmd.Kind) {
				res.Workspace = &nodeapi.WorkspaceResult{NotAttempted: true}
			}
		case homePersistOf(cmd.Workspace) && negotiated < nodeapi.VersionHomePersist:
			// WHAT A HOME PERSISTS ONLY ON THE WIRE THAT CARRIES IT (#1339): a plane below it never
			// sends a list, and could not read the answer that says its guest predates them.
			res.Error = fmt.Sprintf("command %q carries a home's persisted directories, which need protocol %d, "+
				"and this registration negotiated %d", cmd.Kind, nodeapi.VersionHomePersist, negotiated)

			// NOTHING WAS ASKED OF THE RUNTIME, and said so, as a cephfs home's refusal says it.
			if nodeapi.LaunchesWorkspace(cmd.Kind) {
				res.Workspace = &nodeapi.WorkspaceResult{NotAttempted: true}
			}
		case (cmd.Kind == nodeapi.CommandWorkspaceClone || cmd.Workspace.Clone != nil) &&
			negotiated < nodeapi.VersionWorkspaceClone:
			// A CLONE, AND WHAT BECAME OF ONE, ONLY ON THE WIRE THAT CARRIES THEM (#1150): a
			// plane below it never sends either, and the answer would carry what it cannot read.
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionWorkspaceClone, negotiated)
		case (cmd.Kind == nodeapi.CommandHomesProbe || cmd.Workspace.HomeProbe != nil) &&
			negotiated < nodeapi.VersionHomesProbe:
			// A PROBE OF THE EFS HOMES ONLY ON THE WIRE THAT CARRIES IT (#1184): a plane below it
			// never sends one, and its answer would carry what that plane cannot read.
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionHomesProbe, negotiated)
		case (cmd.Kind == nodeapi.CommandGoldenHeld || cmd.Workspace.Application != nil ||
			len(cmd.Workspace.ClearedTokens) > 0 || cmd.Workspace.Deliveries.Has(nodeapi.DeliveryGoldenBuildToken)) &&
			negotiated < nodeapi.VersionApplicationGolden:
			// AN APPLICATION'S BUILD ONLY ON THE WIRE THAT CARRIES IT (#518): a plane below it
			// never sends one, and one that did would have its application built as an image
			// alone, which a golden recording one must never be.
			res.Error = fmt.Sprintf("command %q carries an application golden's build, which needs protocol %d, "+
				"and this registration negotiated %d", cmd.Kind, nodeapi.VersionApplicationGolden, negotiated)

			if cmd.Kind == nodeapi.CommandGoldenBuild {
				res.Workspace = &nodeapi.WorkspaceResult{NotAttempted: true}
			}
		case cmd.Workspace.Application != nil && negotiated < nodeapi.VersionBuildRegistries &&
			cmd.Workspace.Application.NamesRegistries():
			// AN APPLICATION NAMING REGISTRIES ONLY ON THE WIRE THAT CARRIES THEM (#1513): a plane
			// below it never sends one, and one that does is not to be trusted with its reach.
			res.Error = fmt.Sprintf("command %q carries an application naming build.registries, which needs "+
				"protocol %d, and this registration negotiated %d", cmd.Kind, nodeapi.VersionBuildRegistries,
				negotiated)

			if cmd.Kind == nodeapi.CommandGoldenBuild {
				res.Workspace = &nodeapi.WorkspaceResult{NotAttempted: true}
			}
		case cmd.Kind == nodeapi.CommandBrowserLaunch && negotiated < nodeapi.VersionBrowserSessions:
			// A BROWSER SESSION ONLY ON THE WIRE THAT CARRIES IT (#1022): a plane below it
			// never sends one, and its answer would carry what that plane cannot read.
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionBrowserSessions, negotiated)
		case (cmd.Kind == nodeapi.CommandBrowserSave || (cmd.Workspace.Browser != nil &&
			cmd.Workspace.Browser.Profile != nil)) && negotiated < nodeapi.VersionBrowserContexts:
			// A CONTEXT ONLY ON THE WIRE THAT CARRIES IT (#1023): a plane below it never sends
			// a save or a profile, and the answer would carry what that plane cannot read.
			res.Error = fmt.Sprintf("command %q carries a browser context, which needs protocol %d, and this "+
				"registration negotiated %d", cmd.Kind, nodeapi.VersionBrowserContexts, negotiated)
		case cmd.Kind == nodeapi.CommandBrowserProbe && negotiated < nodeapi.VersionBrowserProbe:
			// A PROBE ONLY ON THE WIRE THAT CARRIES IT (#1032): a plane below it never sends one,
			// and its answer would carry what that plane cannot read.
			res.Error = fmt.Sprintf("command %q needs protocol %d, and this registration negotiated %d",
				cmd.Kind, nodeapi.VersionBrowserProbe, negotiated)
		default:
			out := runner.WorkspaceCommand(ctx, cmd.Kind, *cmd.Workspace, draining)
			out.ID = cmd.ID

			// A REFUSAL ONLY ON THE WIRE THAT CARRIES IT (#1150): a plane below it would refuse
			// the whole answer, so it reads the refusal as the error it also is, and asks again.
			if out.Workspace != nil && negotiated < nodeapi.VersionForkRefusals {
				out.Workspace.ForkRefused = ""
			}

			// WHAT A BUILD'S RESOLVER REFUSED, ONLY ON THE WIRE THAT CARRIES IT (#1513): a plane
			// below it would refuse the whole answer, and fails the build without the names.
			if out.Workspace != nil && out.Workspace.Hold != nil && negotiated < nodeapi.VersionBuildRegistries {
				out.Workspace.Hold.Refused, out.Workspace.Hold.RefusedIncomplete = nil, false
			}

			// WHAT BECAME OF A HOME'S SETTLEMENT ONLY ON THE WIRE THAT CARRIES IT (#1316): a plane
			// below it would refuse the whole answer, and records the stop as too old to settle.
			if out.Workspace != nil && negotiated < nodeapi.VersionHomeSettle {
				out.Workspace.HomeUnsettled, out.Workspace.HomeSettled = "", false
				out.Workspace.AgentRestarted, out.Workspace.AgentNotRestarted = false, false
			}

			// A TOKEN ITS GUEST CANNOT HOLD, ONLY ON THE WIRE THAT CARRIES IT (#1191): a plane
			// below it would refuse the whole answer, so it is answered as the error it is,
			// which that plane reads as could-not-tell and asks again.
			if out.Workspace != nil && out.Workspace.TokenUnsupported && negotiated < nodeapi.VersionTokenReceiver {
				out.Workspace.TokenUnsupported = false

				// AN ERROR IT ALREADY CARRIES IS KEPT, the token's only added beside it.
				unheld := "the workspace's golden predates the repository token's receiver, so its guest holds no " +
					"token; create the workspace again from a golden built again"
				if out.Error != "" {
					unheld = out.Error + "; and " + unheld
				}

				out.OK, out.Error = false, unheld
			}

			// WHAT A GOLDEN'S GENERATION CARRIES, ONLY ON THE WIRE THAT CARRIES IT (#1230): a plane
			// below it would refuse the whole answer, and records the golden as carrying nothing
			// it was told.
			if out.Workspace != nil && negotiated < nodeapi.VersionGoldenComponents {
				out.Workspace.GoldenComponents = nil
			}

			// A HOME THAT PERSISTS NOTHING, ONLY ON THE WIRE THAT CARRIES IT (#1339): a plane below
			// it would refuse the whole answer, and sent no list to persist.
			if out.Workspace != nil && negotiated < nodeapi.VersionHomePersist {
				out.Workspace.HomePersistUnsupported = false
			}

			return out
		}

		return res
	}

	switch cmd.Kind {
	case nodeapi.CommandLaunch:
		// NO NEW WORK ON A NODE THAT IS STOPPING. It answers commands during a
		// drain so the control plane can still destroy what is here and hear that
		// it is gone; accepting a launch as well would mean the drain never
		// converges, since each new job extends the wait it is trying to finish.
		//
		// Refused rather than silently dropped: the control plane already knows
		// how to handle a launch that failed — it hands the capacity back and
		// GitHub reassigns — and no custody is claimed, because nothing started.
		if draining {
			res.Error = "this node is draining and will not start new work"
			// Only where the wire has the field: the plane decodes a result strictly.
			res.Draining = negotiated >= nodeapi.VersionNodeDraining

			return res
		}

		if cmd.Lease == nil || cmd.Job == nil {
			res.Error = "launch command arrived without a lease or a job"

			return res
		}

		err := compute.Launch(ctx, cmd.Lease, cmd.Tier, dispatch.Job{
			RequestID:   cmd.Job.RequestID,
			RunID:       cmd.Job.RunID,
			Event:       cmd.Job.Event,
			Owner:       cmd.Job.Owner,
			Repository:  cmd.Job.Repository,
			WorkflowRef: cmd.Job.WorkflowRef,
			JobID:       cmd.Job.JobID,
		})
		if err == nil {
			res.OK = true

			return res
		}

		res.Error = err.Error()

		// CUSTODY IS CARRIED ACROSS AS A FLAG, not left in the message. The server
		// branches on it to decide whether the lease may be released, and matching
		// that out of prose is how a reworded error re-advertises capacity that a
		// container is still using.
		res.Custody = errors.Is(err, dispatch.ErrCustody)

		return res

	case nodeapi.CommandDestroy:
		var err error
		if completed, ok := compute.(completionAwareCompute); ok && cmd.JobResult != "" {
			err = completed.DestroyCompleted(ctx, cmd.RequestID, cmd.JobResult,
				ServerCacheAuthority(cmd.CacheAuthority))
		} else {
			err = compute.Destroy(ctx, cmd.RequestID)
		}
		if err != nil {
			res.Error = err.Error()

			// CUSTODY IS CARRIED HERE TOO, and its absence was the other half of the
			// unconfirmed-teardown gap.
			//
			// An unconfirmed teardown leaves the node holding the lease because the
			// compute may still exist and its capacity must stay charged until it is
			// provably gone. Without this flag the plane reads a plain
			// failure, which it treats as "the compute may still exist, keep the
			// lease and retry the destroy". That is safe in the same direction, but
			// it is wrong about who owns the lease: BOTH sides then hold it, the
			// listener heartbeats a lease the node's janitor is also renewing and
			// will release, and the retry re-issues a terminate on every pass for
			// the life of the process.
			res.Custody = errors.Is(err, dispatch.ErrCustody)

			return res
		}

		res.OK = true

		return res

	case nodeapi.CommandSweep:
		if err := compute.Sweep(ctx); err != nil {
			res.Error = err.Error()

			return res
		}

		res.OK = true

		return res

	case nodeapi.CommandTend:
		if err := compute.Tend(ctx); err != nil {
			res.Error = err.Error()

			return res
		}

		res.OK = true

		return res

	case nodeapi.CommandUpgrade:
		if cmd.Upgrade == nil || cmd.Upgrade.Version == "" {
			res.Error = "upgrade command arrived without a release to install"

			return res
		}

		upgradable, ok := compute.(upgradableCompute)
		if !ok {
			// SAID OUT LOUD. A rollout that recorded this node as instructed while
			// nothing happened to it would wait forever for a convergence that
			// cannot come.
			res.Error = "this node has no transactional updater, so it cannot replace " +
				"its own billet; upgrade it out of band"

			return res
		}

		// DETACHED, AND THE RESULT SAYS ONLY THAT IT STARTED. Where the upgrade got
		// to is read from the rollout rather than from this command: the updater
		// outlives the process that started it, which is the whole reason it is a
		// separate program.
		if err := upgradable.StartUpgrade(ctx, *cmd.Upgrade); err != nil {
			res.Error = err.Error()

			return res
		}

		res.OK = true

		return res

	case nodeapi.CommandReadLog:
		// A NODE THAT KEEPS NO LOGS ANSWERS THAT IT HOLDS NOTHING: an error would read as
		// could-not-tell, and asking again would change nothing.
		res.OK = true
		res.Log = &nodeapi.LogReadResult{}

		reader, ok := compute.(LogReader)
		if !ok || cmd.LogRead == nil {
			return res
		}

		log, err := reader.ReadJobLog(ctx, *cmd.LogRead)
		if err != nil {
			res.OK, res.Log, res.Error = false, nil, err.Error()

			return res
		}

		res.Log = &log

		return res

	case nodeapi.CommandInventory:
		// ANSWERED WHILE DRAINING, unlike a launch. A stopping node is exactly the
		// one a barrier is asking about, and a drain that refused the question
		// would make `billet local down` unable to prove the machine it is about
		// to stop.
		//
		// FROM THE PROVIDER, never from anything the control plane said: the whole
		// point is to report compute the ledger has lost sight of, which by
		// definition is compute the control plane cannot enumerate for itself.
		ids, err := compute.Instances(ctx)
		if err != nil {
			// NOT OK, AND THAT IS THE ANSWER. "I could not read my provider" and "I
			// am running nothing" must never arrive as the same message; the plane
			// treats anything but OK as an interruption and starts the host's
			// continuous-empty run again.
			res.Error = err.Error()

			return res
		}

		res.OK = true
		res.BarrierID = cmd.BarrierID
		res.Instances = ids

		return res

	default:
		// A COMMAND FROM A NEWER SERVER, refused rather than ignored. Ignoring it
		// would leave the caller waiting for a result that never comes, and its
		// launch would eventually be assumed to be in custody — holding capacity
		// for compute that was never started.
		// THE NEGOTIATED VERSION, NOT THIS BUILD'S PREFERENCE. A command outside
		// what registration settled on is the control plane sending something this
		// pairing never agreed to, and naming the agreed version is what says so.
		res.Error = fmt.Sprintf(
			"unknown command kind %q; this registration negotiated protocol version %d "+
				"and this node speaks %s",
			cmd.Kind, negotiated, nodeapi.Self())

		return res
	}
}

// sleep waits, reporting false if the context ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ServerCacheAuthority is an authority received on the wire, or the zero
// value, which authorises nothing, when none was sent.
func ServerCacheAuthority(a *nodeapi.CacheAuthority) dispatch.CacheAuthority {
	if a == nil {
		return dispatch.CacheAuthority{}
	}

	return dispatch.CacheAuthority{
		LeaseID: a.LeaseID, JobID: a.JobID, RunID: a.RunID, Owner: a.Owner,
		Repository: a.Repository, Event: a.Event, Ref: a.Ref, BaseRef: a.BaseRef,
		DefaultRef: a.DefaultRef, Proven: a.Proven, WriteOwnRef: a.WriteOwnRef,
		PublishDefault: a.PublishDefault, Provisional: a.Provisional,
	}
}

// upgradeClaimReporter is where a report of the host's upgrade claim is sent; the
// Client is one.
type upgradeClaimReporter interface {
	ReportUpgradeClaim(ctx context.Context, report nodeapi.UpgradeClaimRequest) error
}

// reportUpgradeClaim reads and reports the host's upgrade claim every
// opts.UpgradeClaimEvery until ctx ends, and every sixth of that until a report
// is taken, so a registration the plane holds no report for gets one soon: the
// plane reads a claim not reported under the current registration as unknown,
// which refuses nothing, and writes its ledger only when a report changes.
func reportUpgradeClaim(ctx context.Context, c upgradeClaimReporter, log *slog.Logger, opts LoopOptions) {
	every := opts.UpgradeClaimEvery
	if every <= 0 {
		every = nodeapi.UpgradeClaimEvery
	}

	for {
		reportCtx, cancel := context.WithTimeout(ctx, every)
		err := c.ReportUpgradeClaim(reportCtx, opts.ReadUpgradeClaim())
		cancel()

		// AGAIN SOON ONLY FOR AN ANSWER THAT MAY CHANGE SOON: not registered yet, or
		// no answer. A refusal, or a process another replaced, is asked at the
		// ordinary cadence, and a refusal is said where an operator looks.
		wait := every

		switch {
		case err == nil, ctx.Err() != nil:
		case errors.Is(err, ErrRefused):
			log.Warn("the control plane refused this host's upgrade claim; it is reported again", "error", err)
		case errors.Is(err, ErrSuperseded):
		case errors.Is(err, errUnregistered):
			wait = every / 6
		default:
			wait = every / 6

			log.Debug("could not report this host's upgrade claim; it is reported again", "error", err)
		}

		timer := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-timer.C:
		}
	}
}

// memoryReporter is where a reading is sent; the Client is one.
type memoryReporter interface {
	ReportMemory(ctx context.Context, reading nodeapi.MemoryReportRequest) error
}

// reportMemory reads and reports the host's memory every opts.MemoryEvery until ctx
// ends. A reading that cannot be taken is not sent, so the plane's last one goes
// stale and the host is sold nothing: could-not-tell, said once in the log.
func reportMemory(ctx context.Context, c memoryReporter, log *slog.Logger, opts LoopOptions) {
	every := opts.MemoryEvery
	if every <= 0 {
		every = 5 * time.Second
	}

	tick := time.NewTicker(every)
	defer tick.Stop()

	unreadable := false
	for {
		reading, ok := opts.ReadMemory()
		switch {
		case !ok && !unreadable:
			unreadable = true
			log.Warn("could not read this host's memory; the control plane sells it nothing until a reading is sent")
		case ok:
			unreadable = false
			reportCtx, cancel := context.WithTimeout(ctx, every)
			if err := c.ReportMemory(reportCtx, reading); err != nil && !errors.Is(err, errUnregistered) {
				log.Debug("could not report this host's memory; the next reading is sent", "error", err)
			}
			cancel()
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// cephHomeOf reports whether cmd delivers a cephfs home or names one with its key: what
// only a plane at VersionPlaneHomes sends.
// homePersistOf reports whether cmd carries a home naming persisted directories (#1339).
func homePersistOf(cmd *nodeapi.WorkspaceCommand) bool {
	for _, d := range cmd.Deliveries {
		if d.Kind == nodeapi.DeliveryHome && d.Home != nil && len(d.Home.Persist) > 0 {
			return true
		}
	}

	return false
}

func cephHomeOf(cmd *nodeapi.WorkspaceCommand) bool {
	if cmd.Home != nil && cmd.Home.Ceph != nil {
		return true
	}

	for _, d := range cmd.Deliveries {
		if d.Kind == nodeapi.DeliveryHome && d.Home != nil && (d.Home.Backend == config.HomesCephFS || d.Home.Ceph != nil) {
			return true
		}
	}

	return false
}
