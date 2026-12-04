// Package node turns assigned leases into running compute.
//
// It is the in-process half of what will become `billet node`: the control plane
// hands it a lease, it mints a single-use runner registration, and it asks a
// provider to start something that consumes it. When the node splits out over
// mTLS, the remote side implements the same two methods and this becomes the
// local case rather than the only one.
package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// JITSource mints single-use credentials for ephemeral pool registrations and
// finds the scale set to mint them against.
//
// An interface rather than the concrete client so this package does not depend
// on the preview scale-set API, and so a test can drive the whole launch path
// without a GitHub organization.
type JITSource interface {
	// Describe finds a tier's scale set. Returns a nil set when there is none.
	Describe(ctx context.Context, name, group string) (*Set, []string, error)
	// JITConfig mints a registration for one runner against one scale set.
	JITConfig(ctx context.Context, scaleSetID int, runnerName, workFolder string) (Registration, error)
	// RemoveRunner removes routing before failed-launch compute is touched.
	RemoveRunner(ctx context.Context, leaseID string, runnerID int64, runnerName string) error
	// EnsureRunnerRemoved resolves a restart-surviving registration by lease.
	EnsureRunnerRemoved(ctx context.Context, leaseID string) error
	// RecoverRunner preserves an exact busy legacy registration or removes it
	// while idle before quarantined compute is adopted.
	RecoverRunner(ctx context.Context, leaseID, tier string, requestID int64,
		runnerName string) (RunnerRecovery, error)
}

// RunnerRecovery is the safe disposition of a quarantined runner registration.
type RunnerRecovery string

const (
	RunnerRecoveryTracked RunnerRecovery = "tracked"
	RunnerRecoveryBusy    RunnerRecovery = "busy"
	RunnerRecoveryRetired RunnerRecovery = "retired"
)

// trustedRunnerGroupValidator revalidates a tier's runner-group policy with
// the credential of that tier's target, which is why the tier travels with the
// group: a control plane serving several targets cannot tell from a group name
// alone whose App to ask.
type trustedRunnerGroupValidator interface {
	ValidateTrustedRunnerGroup(ctx context.Context, tier, group string, wantWorkflows []string) error
}

// wireVersioned is a registration source across the node wire, which reports the
// version it negotiated with the plane that mints.
type wireVersioned interface {
	WireVersion() int
}

// privatePoolValidator is a registration source that mints in this process, and
// so proves a container pool private itself (ADR-034).
type privatePoolValidator interface {
	ValidatePrivatePool(ctx context.Context, tier, group string, scaleSetID int) error
}

// Set is the part of a scale set this package needs.
type Set struct {
	ID   int
	Name string
}

// Registration is a minted runner registration. The config inside is a
// CREDENTIAL until the runner consumes it.
type Registration interface {
	// Config returns the encoded JIT configuration.
	Config() string
	// RunnerName is what GitHub registered, which is what teardown needs.
	RunnerName() string
	// ID is GitHub's durable runner identity.
	ID() int64
}

// LeaseStore is the part of the capacity ledger the runner uses.
//
// An interface rather than *alloc.Allocator because the runner's hardest paths
// are the ones where the ledger REFUSES, and a concrete allocator gives a test
// no way to produce that. Custody exists to keep a lease held when compute is
// unaccounted for; the branch that keeps holding it when the release itself
// fails was untestable and therefore untested, which in this codebase has
// reliably meant wrong.
//
// It is deliberately the whole set the runner calls and nothing more, so the
// dependency is legible at a glance.
type LeaseStore interface {
	Bind(ctx context.Context, leaseID string, epoch int64, node string) error
	Advance(ctx context.Context, leaseID string, epoch int64, to alloc.Phase) error
	Heartbeat(ctx context.Context, leaseID string, epoch int64) error
	MarkFailure(ctx context.Context, leaseID string, epoch int64, reason string) error
	Resize(ctx context.Context, leaseID string, epoch int64, instanceType string,
		vcpu int, memory config.ByteSize) error
	Release(ctx context.Context, leaseID string, epoch int64, outcome alloc.Phase) error
	// RecordCacheObservation writes what this host saw the cache do for a
	// lease's job, fenced on the epoch; the ledger keeps the first observation.
	RecordCacheObservation(ctx context.Context, leaseID string, epoch int64,
		obs alloc.CacheObservation) error
	Lease(ctx context.Context, leaseID string) (*alloc.Lease, error)
	LaunchedLeaseIDs(ctx context.Context, node string) (map[string]bool, error)
	QuarantinedLeaseIDs(ctx context.Context, node string) (map[string]bool, error)
	Reconcile(ctx context.Context, node string, running []string) (int, error)

	// LeaseTTL is how long a lease survives without a heartbeat, and it sets the
	// cadence for renewing held ones. READ FROM THE LEDGER, never assumed: the
	// last time a heartbeat interval was derived from a constant that no longer
	// matched, advertised capacity climbed to six times the configured budget
	// before anyone noticed.
	LeaseTTL() time.Duration
}

// Runner starts and stops the compute for assigned leases.
type Runner struct {
	// browsers are the browser sessions' starts this process answered (#1022), each by its
	// compute, so a launch asked again finds the start it answered and answers it again.
	browsers browserStarts
	// savedStops are the computes whose VMM this process stopped on a saved checkout
	// (#1039), so a removal asked again after its answer was lost is answered by that stop.
	savedStops savedStops
	// settleHolds is how long a settle holds before the stop it came before must be proved
	// (#1316): provider.SettleHolds unless a test says otherwise.
	settleHolds time.Duration
	// givenElsewhere holds each compute whose home an attach said it gave somewhere other
	// than its record names, as the homeRecord marking it (#513): every start and release of
	// that compute is refused while the process lives, whether or not its record could be
	// written so.
	givenElsewhere sync.Map
	// profiles is where browser contexts' profiles are spooled (#1023, WithBrowserProfiles),
	// empty for a node that keeps none.
	profiles string
	// generationSealers makes a suspend's and a resume's sealer from their command's key
	// (#514, WithGenerationSealers); nil suspends and resumes nothing.
	generationSealers GenerationSealers
	// born is when this process's runner was made: a staged profile written before it is an
	// earlier process's, which no write of this one finishes.
	born time.Time
	// notedSpools is each other node name's spool directory this process has said it keeps.
	notedSpools sync.Map
	// purging is set while a background purge of discarded storage runs, so a
	// sweep starts at most one.
	purging atomic.Bool
	// recovered is set by the first Recover that succeeds; see Idle.
	recovered atomic.Bool
	// spawn runs the purge in the background; a seam so a test controls when it
	// runs instead of racing a goroutine. Nil is `go`.
	spawn func(func())
	// beforeCustodyAnswer runs between a destroy's tend of a request's custody and
	// its answer for what that tend left; a seam so a test can put an adoption in
	// the gap the two once had between them. Nil in production.
	beforeCustodyAnswer func()

	jit               JITSource
	provider          provider.Provider
	alloc             LeaseStore
	log               *slog.Logger
	cache             *CacheService
	registryMirrors   config.RegistryMirrors
	registryMirrorsCA func() (string, error)
	// monitor measures each running job from the host; nil measures nothing.
	monitor JobMonitor
	// checkpoints is where a handover keeps what the sampler knew of each job,
	// for the next process; empty keeps nothing.
	checkpoints string
	// egress is the host's record of each guest's network, and observeNames says
	// an open guest's DNS is watched for it; nil refuses a listed tier.
	egress       EgressHost
	observeNames bool
	// flows totals each job's traffic by destination, and leaseDir is where it
	// learns a guest's address; nil measures none.
	flows    FlowWatcher
	leaseDir string
	// upgrader replaces this node's own billet. Nil means it cannot, which the
	// upgrade command reports rather than silently ignoring.
	upgrader Upgrader
	// power puts back the host's full CPU ceiling before a launch; nil on a
	// node with no idle power policy.
	power PowerRestorer
	// homes attach a workspace owner's home on each backend this node provisions,
	// by the backend's kind (#513); none attaches no home, and a start carrying one is
	// refused before anything is asked of the backend.
	homes map[string]HomeAttacher
	// homeRecords is where this node records what each compute was given to a home.
	homeRecords string

	// tending serializes Tend, which mutates custody entries in place and issues
	// backend calls between reads. Separate from mu, which guards the map itself
	// for the brief moments it is read or written.
	tending sync.Mutex
	// lifecycle serializes a normal completion with an external interruption for
	// the same instance. Whichever records the outcome first owns it.
	lifecycle sync.Mutex

	// custody holds leases whose compute is unaccounted for, keyed by lease id.
	// See custody.go — it is what stops a launch failure or a restart from
	// handing back capacity that something may still be using.
	custody map[string]*custody

	// launching holds leases whose compute is being created right now.
	//
	// SEPARATE FROM custody because it means something different: custody is
	// compute billet cannot account for, and this is compute it is deliberately
	// creating. They are renewed identically and for the same reason — something
	// has to hold the lease while nobody else can — but an entry here is expected
	// to disappear within one launch, and an entry in custody is a problem.
	launching map[string]*custody

	// now is time.Now, replaceable so a test can age a custody entry without
	// sleeping.
	now func() time.Time

	// ttl reports the lease TTL, which sets the heartbeat cadence for held
	// leases. Read from the ledger rather than assumed: a heartbeat interval
	// derived from a constant that no longer matches the allocator's TTL is how
	// capacity quietly climbed to six times its budget once already.
	ttl func() time.Duration

	// maxCustody optionally bounds how long compute may be held. Zero means no
	// bound; see DefaultMaxCustody for why that is the default.
	maxCustody time.Duration

	// node is this host's name, which is what leases are bound to. Placement is
	// enforced against the node REGISTERED under this name, so it has to match a
	// row in the nodes table rather than being decorative.
	node string

	mu sync.Mutex
	// runningLease is the lease each running request holds, kept because renewing
	// or releasing one needs its epoch and the instance name carries only the id.
	runningLease map[int64]*alloc.Lease

	// running maps a request to what was started for it, which is the only way
	// Destroy knows what to remove.
	running map[int64]*provider.Instance
	// stoppedSince dates the first sweep that listed a running entry's instance as
	// not running, and stoppedProved marks one a later sweep still saw stopped
	// strayGrace on. Both guarded by mu; see noteStopped.
	stoppedSince  map[string]time.Time
	stoppedProved map[string]bool
	// everStopped marks an instance a sweep has seen stopped, until its running
	// entry goes: a guest seen stopped is never named running in a memory reading
	// again (#754), even when a later sweep no longer lists it and stoppedSince is
	// forgotten. Under mu.
	everStopped map[string]bool
	// sets caches tier to scale-set id. Looked up once per tier rather than per
	// launch, because it does not change while the process runs and a lookup on
	// the launch path is a round trip in front of every job.
	sets map[string]int
}

// strayCleanupTimeout bounds the check after a failed launch. Short: it runs on
// an error path the caller is waiting on, and a provider that cannot answer
// quickly is better logged than waited for.
const strayCleanupTimeout = 30 * time.Second

// Option configures a Runner.
type Option func(*Runner)

// WithMaxCustody bounds how long compute may be held before billet destroys it
// and reclaims the capacity.
//
// Zero, the default, means no bound — see DefaultMaxCustody for why. This exists
// because the previous commit's message claimed an operator could configure the
// limit while nothing in the package let them: the field was private and New
// took no option, so the only configuration was a same-package test writing to
// it directly. A capability described in a comment and absent from the API is
// worse than one that was never claimed.
func WithMaxCustody(d time.Duration) Option {
	return func(r *Runner) { r.maxCustody = d }
}

// WithCacheService gives Firecracker guests the node-local sticky-disk endpoint.
//
// THE RUNNER IS THE CACHE'S OBSERVER, because only the runner knows which lease
// an instance name belongs to, and that is what a cache observation is recorded
// against.
func WithCacheService(cache *CacheService) Option {
	return func(r *Runner) {
		r.cache = cache
		cache.SetCacheObserver(r)
	}
}

// ObserveCache records what the cache did for one instance against its lease.
//
// THIS PROCESS'S OWN MAPPING FIRST, wherever it holds the instance: a request
// that is running, a launch still in progress, or compute in custody. That
// carries the epoch in force now, which the session's record does not once a
// quarantine has moved it. The session's lease is what a process that never
// launched the guest, or has already forgotten it, attributes with; a session
// from before the record carried one names nothing, and the observation is
// kept against the next attempt.
func (r *Runner) ObserveCache(
	ctx context.Context, instance, leaseID string, epoch int64, obs alloc.CacheObservation,
) error {
	if held, heldEpoch, ok := r.leaseForInstance(instance); ok {
		leaseID, epoch = held, heldEpoch
	}

	if leaseID == "" {
		return fmt.Errorf("node: no lease is known here for %s", instance)
	}

	return r.alloc.RecordCacheObservation(ctx, leaseID, epoch, obs)
}

// leaseForInstance is the lease and epoch this process holds for an instance
// name, or false when it holds none.
func (r *Runner) leaseForInstance(name string) (string, int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for requestID, inst := range r.running {
		if inst.Name != name {
			continue
		}

		if lease := r.runningLease[requestID]; lease != nil {
			return lease.ID, lease.Epoch, true
		}
	}

	for _, c := range r.launching {
		if c.name == name {
			return c.leaseID, c.epoch.Load(), true
		}
	}

	for _, c := range r.custody {
		if c.name == name {
			return c.leaseID, c.epoch.Load(), true
		}
	}

	return "", 0, false
}

// PowerRestorer puts back the host's full CPU ceiling before a launch starts
// its compute. It waits a short bound at most and refuses nothing: a launch on
// a host still capped runs slower, not wrong. internal/power satisfies it.
type PowerRestorer interface {
	RestoreBeforeLaunch(ctx context.Context, lease string)
}

// WithPower restores the host's CPU ceiling on every launch, before the
// provider is asked to start anything.
func WithPower(p PowerRestorer) Option {
	return func(r *Runner) { r.power = p }
}

// WithRegistryMirrors gives managed guests their site's public pull-through
// caches, and what reads the PEM authority they trust those caches by, empty for
// caches a public authority signs.
//
// READ AT EACH LAUNCH, so an authority a converge installs or replaces reaches the
// next guest with no drain, and one that cannot be read costs that guest its mirror
// and not its job: it cannot verify one and pulls from the registry.
func WithRegistryMirrors(mirrors config.RegistryMirrors, authority func() (string, error)) Option {
	return func(r *Runner) { r.registryMirrors, r.registryMirrorsCA = mirrors, authority }
}

// registryMirrorAuthority is what the next guest trusts its mirrors by.
func (r *Runner) registryMirrorAuthority() string {
	if r.registryMirrorsCA == nil {
		return ""
	}
	authority, err := r.registryMirrorsCA()
	if err != nil {
		r.log.Error("the registry mirrors' authority could not be read, so this guest will pull from "+
			"the registry if it cannot verify a mirror", "error", err)

		return ""
	}

	return authority
}

// New builds a runner over a provider.
func New(
	a LeaseStore, node string, jit JITSource, p provider.Provider,
	log *slog.Logger, opts ...Option,
) *Runner {
	if log == nil {
		log = slog.Default()
	}

	r := &Runner{
		born:     time.Now(),
		jit:      jit,
		provider: p,
		alloc:    a,
		node:     node,
		custody:  make(map[string]*custody),
		now:      time.Now,
		ttl:      a.LeaseTTL,

		maxCustody:   DefaultMaxCustody,
		log:          log,
		running:      make(map[int64]*provider.Instance),
		runningLease: make(map[int64]*alloc.Lease),
		sets:         make(map[string]int),
	}

	for _, opt := range opts {
		opt(r)
	}

	// EACH NODE NAME'S SPOOLS ARE ITS OWN: a host that restarts under another name judges only
	// what that name wrote, and leaves the spools of a session charged to its old name, whose
	// save may yet be pulled, for that name to judge.
	if r.profiles != "" {
		r.profiles = filepath.Join(r.profiles, spoolDirOf(node))
	}

	return r
}

// Launch mints a registration and starts something that will consume it.
func (r *Runner) Launch(
	ctx context.Context, lease *alloc.Lease, tier *nodeapi.TierSpec, job Job,
) error {
	launchStarted := time.Now()

	// SENT BY THE CONTROL PLANE, not read from a file here. A node with its own
	// catalogue needed it to agree with the server's, and a drifted `image:` ran
	// the wrong image with nothing reporting it.
	if tier == nil {
		return fmt.Errorf("node: the launch for lease %s carried no tier shape; this node and "+
			"its control plane are not speaking the same protocol version", lease.ID)
	}

	// THE LEASE'S OWN LIST, NOT THE LIVE CATALOGUE.
	//
	// The ledger deliberately snapshots a tier's acceptable backends when the
	// lease is reserved, so that editing the config under an in-flight lease
	// cannot reclassify it. Checking the catalogue here contradicted that on both
	// sides: remove a provider and the runner refuses a lease the ledger still
	// permits, so the listener releases it and GitHub has to reassign; add one
	// and the runner waves through a lease that Bind will refuse.
	//
	// Two authorities for one fact is the bug. The lease is the authority,
	// because it is the thing that was actually placed.
	if !slices.Contains(lease.Providers, r.provider.Kind()) {
		// Placement should have caught this, so reaching it means the ledger and
		// the host disagree. Refusing is the only safe answer: the alternative is
		// running a job on a backend its lease was never sized or trusted for.
		return fmt.Errorf("node: lease %s accepts %v but this host runs %q",
			lease.ID, lease.Providers, r.provider.Kind())
	}

	// ASKED BEFORE ANYTHING IRREVERSIBLE HAPPENS. Minting the registration first and
	// being refused afterwards leaves a runner registered on GitHub with nothing to
	// consume it — one orphan per pull request, since every PR is refused by a
	// container backend, accumulating until somebody notices the runner list.
	//
	// ALREADY RUNNING SOMEWHERE. A crash before an assignment is acknowledged means
	// GitHub redelivers it, and the restarted listener has empty maps — so without
	// this it escrows a second lease and starts a second container for a job the
	// adopted one is still running. The extra runner is a live registration that can
	// pick up unrelated work, and the original's completion may then destroy it.
	//
	// An ordinary error, deliberately, not ErrCustody: the caller must release the
	// lease it just took, because the capacity for this job is already held by the
	// custody entry.
	if leaseID, held := r.heldForRequest(job.RequestID); held {
		return fmt.Errorf("node: request %d is already running under lease %s, which billet "+
			"adopted from an earlier run; not starting a second runner for it",
			job.RequestID, leaseID)
	}

	var trust provider.TrustClass
	switch tier.Trust.Effective() {
	case config.WorkloadTrusted:
		trust = provider.TrustTrusted
	case config.WorkloadUntrusted:
		trust = provider.TrustUntrusted
	default:
		return fmt.Errorf("node: tier %q has unknown pool trust %q", tier.Label, tier.Trust)
	}

	if err := r.provider.Accepts(trust); err != nil {
		return fmt.Errorf("node: %w", err)
	}

	// A CONTAINER RUNS UNTRUSTED WORK ONLY FOR A PLANE THAT PROVES THE POOL
	// PRIVATE before it mints (ADR-034). An older plane mints without asking, so
	// below VersionPrivatePool, or where the version cannot be told, this node
	// refuses before anything is minted.
	if trust == provider.TrustUntrusted && r.provider.Kind() == config.ProviderDocker {
		if err := r.privatePoolMintable(tier.Label); err != nil {
			return err
		}
	}

	// ASKED HERE FOR ACCEPTS' REASON: a list this host cannot apply is refused before
	// a registration is minted for a guest that will never start.
	guestPolicy, err := r.egressPolicy(tier)
	if err != nil {
		return fmt.Errorf("node: tier %q: %w", tier.Label, err)
	}

	// BOUND TO THIS HOST BEFORE IT RUNS ANYWHERE.
	//
	// Bind is where the allocator enforces placement: the node's guest-OS
	// allowlist, its registered provider, the macOS licence cap, and the tier's
	// own pin. Launching without it meant `leases.node` stayed NULL and every one
	// of those checks was skipped — a tier pinned to another host would have run
	// here purely because the provider kinds happened to match.
	if err := r.alloc.Bind(ctx, lease.ID, lease.Epoch, r.node); err != nil {
		return fmt.Errorf("node: place lease %s on %s: %w", lease.ID, r.node, err)
	}

	if err := r.alloc.Advance(ctx, lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
		return fmt.Errorf("node: mark lease %s launching: %w", lease.ID, err)
	}

	// RENEWED FROM THE MOMENT THE LEASE SAYS "LAUNCHING", not from the moment the
	// provider is called. Everything between those two points is a REMOTE call —
	// resolving the scale set, minting a registration — and each can block for as
	// long as GitHub takes. The plane gives up on an unanswered command after its
	// timeout and tells the listener the node has custody, which stops the
	// listener heartbeating; if the node has not started renewing yet, the lease
	// has no owner for the whole of that window and its capacity is resold before
	// the container even exists.
	//
	// The hold was placed just above provider.Launch first, which closed the long
	// half of the gap and left the remote half open. The transition above is the
	// right anchor: it is the first moment the ledger says this node is doing
	// something with the lease.
	stopHolding := r.holdWhileLaunching(lease, provider.InstanceName(lease.ID))
	defer stopHolding()

	// THE FULL CPU CEILING BEFORE THE VMM, and after the hold above: the hold is
	// what makes this node busy to the idle policy, so no cap can land between
	// this restore and the compute starting. Bounded, and never a refusal.
	if r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, lease.ID)
	}

	setID, err := r.scaleSetID(ctx, tier)
	if err != nil {
		return err
	}

	// A LOCAL SOURCE PROVES THE POOL ITSELF, for the scale set this registration
	// joins, whenever a container may serve the tier, wherever this lease landed;
	// across the wire the plane proves it at the mint.
	if trust == provider.TrustUntrusted && slices.Contains(lease.Providers, config.ProviderDocker) {
		if local, ok := r.jit.(privatePoolValidator); ok {
			if _, remote := r.jit.(wireVersioned); !remote {
				if err := local.ValidatePrivatePool(ctx, tier.Label, tier.RunnerGroup, setID); err != nil {
					// The cached id is dropped, as a failed mint drops it: a set
					// recreated under the same name has another id.
					r.forgetScaleSet(tier.Label)

					return fmt.Errorf("node: tier %q runs untrusted work in a container, and its pool is not "+
						"proved private: %w", tier.Label, err)
				}
			}
		}
	}

	// NAMED AFTER THE LEASE, which is unique and already exists.
	//
	// Reusing a name across launches is what made docker refuse to start a
	// container after a crash left one behind, and GitHub has the same problem
	// from the other side — GenerateJitRunnerConfig fails with RunnerExistsError
	// on a name that is already registered. A lease id is unique by construction,
	// so neither collision is reachable.
	//
	// It also carries the only durable link between an instance and its lease.
	// Nothing writes "this container belongs to that lease" anywhere, so after a
	// crash the name is what reconciliation reads to decide whether a surviving
	// instance is still wanted. See provider.InstanceName.
	name := provider.InstanceName(lease.ID)
	if tier.Trust.Effective() == config.WorkloadTrusted {
		validator, ok := r.jit.(trustedRunnerGroupValidator)
		if !ok {
			return fmt.Errorf("node: trusted runner-group policy cannot be verified before registration")
		}
		if err := validator.ValidateTrustedRunnerGroup(ctx, tier.Label, tier.RunnerGroup, tier.Workflows); err != nil {
			return fmt.Errorf("node: trusted runner-group policy drifted: %w", err)
		}
	}

	registrationStarted := time.Now()
	reg, err := r.jit.JITConfig(ctx, setID, name, "_work")
	registration := time.Since(registrationStarted)
	if err != nil {
		// The cached scale-set id is dropped, not reused. If the set was deleted
		// and recreated — a teardown plus another control plane — every later
		// launch would keep targeting the id that no longer exists. Clearing it
		// makes the NEXT job re-resolve; this one is not retried, because JIT
		// creation has an ambiguous-success case and a blind retry is how one job
		// becomes two runners.
		r.forgetScaleSet(tier.Label)

		return fmt.Errorf("node: mint a registration for %s: %w", name, err)
	}

	cacheEndpoint, cacheToken := "", ""
	actionsProxy, npmProxy, actionsCAPEM := "", "", ""
	var buildKitCacheMountLimit config.ByteSize
	var guestCaches []provider.GuestCache
	// NO BEARER FOR A GUEST WITH NOTHING TO SPEND IT: every cache's client is in a
	// Linux guest, and config refuses a cache block on a Windows tier (ADR-026).
	if r.cache != nil && lease.GuestOS != config.GuestWindows {
		var credentials CacheCredentials
		scope := CacheSessionScope{
			Trust: trust, Intercept: interceptsFor(tier, trust),
			LeaseID: lease.ID, Epoch: lease.Epoch, Cache: tier.Cache,
		}
		if tier.CacheScope != nil {
			scope.Owner = tier.CacheScope.Owner
			scope.Repository = tier.CacheScope.Repository
			scope.WorkflowRef = tier.CacheScope.WorkflowRef
		}
		credentials, err = r.cache.PrepareScoped(name, scope)
		if err != nil {
			r.log.Warn("cache access is unavailable; this job will continue cold",
				"instance", name, "error", err)
		} else {
			cacheEndpoint = r.cache.Endpoint()
			cacheToken = credentials.Token
			actionsProxy, npmProxy = credentials.ActionsProxy, credentials.NpmProxy
			actionsCAPEM = credentials.ActionsCAPEM
			buildKitCacheMountLimit = tier.BuildKitCacheMountLimit
			guestCaches = guestCachesFor(tier.Cache)
		}
	}

	// TAKEN BEFORE THE LAUNCH, because a guest opens connections while it
	// boots: what separates its flows from the previous holder of its address
	// is that they started after this.
	launchedAt := time.Now()

	inst, err := r.provider.Launch(ctx, provider.Spec{
		// BILLET's name, not GitHub's. reg.RunnerName() is what GitHub called the
		// runner, and using it here would have left the instance carrying a name
		// with no lease in it — unattributable to reconciliation, which is the one
		// reader that has nothing else to go on. The JIT config carries GitHub's
		// identity into the guest; the instance carries billet's.
		Name: name,

		// SIZE COMES FROM THE LEASE, not the catalogue, and this is the same
		// two-authorities defect that was just fixed for providers — one field
		// over.
		//
		// The ledger ESCROWED these numbers when the lease was reserved and is
		// still accounting for them. Reading the live tier meant a label edited
		// from 2 vCPU to 16 would start a 16-vCPU guest against 2 vCPU of
		// reservation, and enough of those physically over-commit the machine
		// while every ledger total still balances.
		VCPU:         lease.RequestedVCPU,
		Memory:       lease.RequestedMemory,
		InstanceType: lease.InstanceType,
		Arch:         tier.Arch,
		Egress:       guestPolicy,
		GuestOS:      lease.GuestOS,
		AuthorizeShape: func(ctx context.Context, instanceType string, vcpu int,
			memory config.ByteSize,
		) (bool, error) {
			err := r.alloc.Resize(ctx, lease.ID, lease.Epoch, instanceType, vcpu, memory)
			if errors.Is(err, alloc.ErrNoCapacity) {
				// SAID WITH THE PLANE'S REASON, which the provider's own line
				// cannot carry: the budget, or room the admission order is
				// holding for a waiting tier (#172).
				r.log.Info("the control plane refused a fallback shape for this lease",
					"lease", lease.ID, "type", instanceType, "reason", err)

				return false, nil
			}

			return err == nil, err
		},

		// Disk, SHM and image come from the CATALOGUE, deliberately, and the
		// distinction is what the ledger accounts for. Billet's budget is vCPU and
		// memory; nothing reserves disk, so a change to these cannot over-commit
		// anything — it only means a job launched after an edit uses the new
		// value. Snapshotting them would make the lease the authority on facts the
		// lease has no column for, which is how the provider list ended up
		// duplicated in the first place.
		Image: tier.Image,
		Disk:  tier.Disk,
		SHM:   tier.SHM,

		// Static authority for every workflow GitHub may route to this pool. The
		// zero value is unknown and backends refuse it.
		Trust: trust,

		JITConfig:     reg.Config(),
		CacheEndpoint: cacheEndpoint,
		CacheToken:    cacheToken,
		GuestCaches:   guestCaches,
		// ONLY WITH A SESSION TO REPORT TO, whose bearer is the agent's.
		GuestMonitor:            cacheToken != "" && r.cache.GuestMonitoring(),
		GuestAttach:             tier.Attach,
		GuestHold:               tier.HoldOnFailure,
		GuestSSH:                guestSSH(tier),
		ActionsProxy:            actionsProxy,
		NpmProxy:                npmProxy,
		ActionsCAPEM:            actionsCAPEM,
		BuildKitCacheMountLimit: buildKitCacheMountLimit,
		RegistryMirrors:         r.registryMirrors,
		RegistryMirrorsCA:       r.registryMirrorAuthority(),

		// What actually starts the runner. Backends refuse an empty command
		// because a container image's default is a shell, which exits at once and
		// leaves the job queued while every signal says the launch worked.
		Command: tier.Command,
	})
	if err != nil {
		// SAID HERE, ON THE NODE. Everything below is about custody, and the
		// reason the launch failed is carried away in the report — so an
		// operator watching the machine that actually tried to start the guest
		// saw only "a failed launch had in fact started something" with no
		// cause, while the plane logged a cancelled job. Two logs, neither
		// naming the fault. The backend's own error is the one thing that says
		// what to fix.
		r.log.Error("could not launch the compute for a job",
			"lease", lease.ID, "name", name, "error", err)

		// A LAUNCH ERROR IS NOT PROOF NOTHING STARTED. A cancelled context can kill the CLI
		// after the daemon accepted the create; a remote API can commit and lose the
		// response. The error says the caller does not KNOW.
		//
		// So ask, and destroy whatever is found rather than adopting it: the lease is about
		// to be failed, so an instance for it has no future.
		//
		// If the stray could not be confirmed gone the LEASE STAYS HELD — releasing it would
		// hand back capacity a container may still be using. CUSTODY UNLESS THE CLEANUP WAS
		// CAUSAL: a successful synchronous Destroy or an explicit terminal record proves
		// the compute is gone; an absent snapshot does not.
		if removeErr := r.removeRegistration(ctx, lease.ID, reg.ID(), reg.RunnerName()); removeErr != nil {
			r.holdWithRegistration(lease, name, job.RequestID, reg.ID(), reg.RunnerName())

			return errCustody(name, errors.Join(err, removeErr))
		}
		if cleanup, cleanupErr := r.destroyStray(ctx, name); !cleanup.confirmed {
			r.holdWithEvidence(lease, name, job.RequestID, cleanup.evidence)

			return errCustody(name, errors.Join(err, cleanupErr))
		}

		// THIS EXIT CARRIES THE SAME PROOF CUSTODY SETTLES ON, so it owes the same
		// cleanup — and it was the one path that skipped it.
		//
		// destroyStray confirms on an explicit TERMINAL RECORD without calling
		// Destroy at all, which is right (there is nothing to destroy) and is
		// exactly how a staged credential got orphaned: Destroy is where the
		// ordinary teardown removes it, custody's finish is where the reaper runs,
		// and this returns before either. It is the SECOND authorised caller, and
		// what authorises it is the same thing that authorises the first — proof
		// the compute is gone, which is what `confirmed` means here. For an ambiguous CodeBuild launch whose
		// build was already over by the time Find looked, the SecureString the
		// launch path deliberately preserved then stayed forever — and repeated fast
		// failures walk the account into its Parameter Store quota.
		r.reapStagedCredential(ctx, name)
		r.cleanupCache(ctx, name)

		return fmt.Errorf("node: start %s: %w", name, err)
	}

	r.mu.Lock()
	r.running[job.RequestID] = inst
	// A proof about an earlier instance of this name is not one about this one.
	delete(r.stoppedSince, inst.Name)
	delete(r.stoppedProved, inst.Name)
	delete(r.everStopped, inst.Name)
	// THE LEASE IS KEPT WITH THE INSTANCE, because renewing or releasing it needs
	// the epoch and the instance name carries only the id. It is needed exactly
	// once — when this process is superseded and everything it is running becomes
	// compute nobody else can account for.
	r.runningLease[job.RequestID] = lease
	r.mu.Unlock()

	r.startMonitoring(ctx, lease, inst, launchedAt)

	r.log.Info("started a runner",
		"tier", lease.Tier, "request", job.RequestID, "runner", inst.Name,
		"instance", inst.ID, "trust", trust,
		"took", time.Since(launchStarted).Round(time.Millisecond),
		"registration", registration.Round(time.Millisecond))

	return nil
}

// forgetRunning drops this process's running entry for an instance a recovery or
// a sweep has proved destroyed.
//
// BOTH RUN WHILE THIS PROCESS STILL HOLDS ITS OWN JOBS: recovery at every
// registration, the sweep on its tick. An entry left behind keeps Holding() true
// for compute that is gone, and a drain waits on it forever.
func (r *Runner) forgetRunning(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.forgetRunningLocked(name)
}

// forgetRunningLocked requires r.mu. An instance is running or in custody, never
// both: custody's finish removes only the custody entry, so a running entry beside
// it would outlive the compute.
func (r *Runner) forgetRunningLocked(name string) {
	r.dropRunningLocked(name)
	r.forgetMonitoring(name)
}

// dropRunningLocked is forgetRunningLocked for a job that goes on being
// measured, which an adoption into custody is (#384). Requires r.mu.
func (r *Runner) dropRunningLocked(name string) {
	for requestID, inst := range r.running {
		if inst != nil && inst.Name == name {
			delete(r.running, requestID)
			delete(r.runningLease, requestID)
		}
	}
	delete(r.stoppedSince, name)
	delete(r.stoppedProved, name)
	delete(r.everStopped, name)
}

func (r *Runner) removeRegistration(
	ctx context.Context, leaseID string, runnerID int64, runnerName string,
) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), strayCleanupTimeout)
	defer cancel()

	return r.jit.RemoveRunner(cleanupCtx, leaseID, runnerID, runnerName)
}

// ensureRegistrationRemoved restores the routing-before-compute ordering after
// a restart, when custody no longer has the exact identity it originally held.
//
// A REFUSAL IS NOT A REMOVAL, whatever it says about the lease. A "not found"
// from the control plane means the registration was not withdrawn, and
// destroying the guest on that would leave a runner GitHub can still route
// work to — so it is retried like any other failure. The wire performs the
// removal for a superseded process whose lease the ledger has ended, which is
// what keeps a drain from retrying this forever.
func (r *Runner) ensureRegistrationRemoved(ctx context.Context, c *custody) error {
	if c.registrationRemoved {
		return nil
	}
	if c.registrationPending {
		if err := r.removeRegistration(ctx, c.leaseID, c.runnerID, c.runnerName); err != nil {
			return err
		}
	} else {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), strayCleanupTimeout)
		defer cancel()
		if err := r.jit.EnsureRunnerRemoved(cleanupCtx, c.leaseID); err != nil {
			return err
		}
	}
	c.registrationPending = false
	c.registrationRemoved = true

	return nil
}

// Destroy removes whatever Launch started for a request.
//
// Idempotent: a request nothing was started for is success, because this runs on
// redelivered completions, on shutdown, and after a failure.
func (r *Runner) Destroy(ctx context.Context, requestID int64) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()

	return r.destroy(ctx, requestID)
}

// A COMPILE-TIME PROMISE: the node loop finds this by type assertion, and a
// signature that drifted would compile and quietly lose every completion's
// result and cache authority.
var _ dispatch.CompletionAwareRunner = (*Runner)(nil)

// DestroyCompleted settles result-dependent cache state before removing compute.
func (r *Runner) DestroyCompleted(ctx context.Context, requestID int64, result string,
	authority dispatch.CacheAuthority,
) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()

	if r.cache != nil {
		if instance := r.cacheInstanceForRequest(requestID); instance != "" {
			succeeded := result == "succeeded"
			r.log.Info("settling a Docker image store from a completed job",
				"request", requestID, "instance", instance, "result", result,
				"succeeded", succeeded)
			if err := r.cache.SettleCompleted(ctx, instance, succeeded, authority); err != nil {
				r.log.Warn("Docker image store was not published; compute teardown will discard it",
					"request", requestID, "instance", instance, "result", result, "error", err)
			}
		}
	}

	return r.destroy(ctx, requestID)
}

func (r *Runner) cacheInstanceForRequest(requestID int64) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if inst := r.running[requestID]; inst != nil {
		return inst.Name
	}
	for _, held := range r.custody {
		if held.requestID == requestID {
			return held.name
		}
	}

	return ""
}

// settleCustodyFor tends whatever custody this runner holds for a request and
// answers, under the same hold of tending, what that left: the request's running
// instance, or with none, a lease whose compute is not confirmed gone. A failure
// to finish the custody is logged, not returned; destroy says why.
//
// ONE HOLD FOR THE TEND AND THE ANSWER. An adoption takes tending too, and
// recovery reads a survivor's lease before it does. Released between the two, an
// adoption that read the lease while the tend was settling it recorded a fresh,
// unconfirmed entry for compute the tend had just destroyed, built from that stale
// read, and the answer then called a lease the tend had already released held
// here. The answer is about what survived this tend; an entry an adoption records
// afterwards is the next tend's to settle, and that tend finds its lease gone.
//
// It answers the running instance and true, or nil, false and whether a lease
// is still held, and which.
func (r *Runner) settleCustodyFor(ctx context.Context, requestID int64,
) (*provider.Instance, bool, string, bool) {
	r.tending.Lock()
	defer r.tending.Unlock()

	if err := r.releaseRequestLocked(ctx, requestID); err != nil {
		r.log.Error("could not finish releasing compute billet was holding for a finished job; "+
			"its lease still holds the capacity and the next sweep will retry",
			"request", requestID, "error", err)
	}
	if r.beforeCustodyAnswer != nil {
		r.beforeCustodyAnswer()
	}

	r.mu.Lock()
	inst, running := r.running[requestID]
	r.mu.Unlock()
	if running {
		return inst, true, "", false
	}

	heldLease, held := r.unconfirmedForRequest(requestID)

	return nil, false, heldLease, held
}

func (r *Runner) destroy(ctx context.Context, requestID int64) error {
	// BOTH ARE ATTEMPTED, whatever either of them does. A request can have compute in
	// the running map AND a custody entry — a redelivered assignment after a crash
	// produces exactly that — and returning on the first error leaves the other half
	// running while the listener, which treats this error as non-fatal, acknowledges
	// the completion.
	//
	// THE CUSTODY FAILURE IS NOT RETURNED. The caller is a listener that reads any
	// error as "the compute for MY lease may still exist" and therefore keeps its
	// lease and heartbeats it, so a custody-only failure would strand a lease whose
	// compute had just been destroyed successfully. Custody does not need the
	// listener's help: its entry holds its own lease, and Tend retries it every tick.
	// So it is logged here, where the context is, and the return value speaks for the
	// running half alone.
	//
	// STILL HELD? THEN SAY SO, EVERY TIME — not only on the destroy that took
	// custody.
	//
	// settleCustodyFor below tends any custody entry for this request first. If
	// one SURVIVED that, its compute is not confirmed gone and its capacity is
	// still charged, so this call must answer ErrCustody exactly as the first one
	// did.
	//
	// Returning nil here instead was a hole with no floor under it. The first
	// destroy on an asynchronous backend moves the request out of `running` and
	// into custody; a SECOND destroy — a redelivered completion, a cleanup retry,
	// a shutdown, or a broadcast leg whose sibling failed — then found `running`
	// empty, read that as "nothing was ever started here", and returned success.
	// The caller released the lease on it, which is precisely the release this
	// whole change exists to prevent, reached one call later.
	inst, ok, leaseID, held := r.settleCustodyFor(ctx, requestID)

	if !ok {
		// AND ONLY HERE, WITH NOTHING RUNNING FOR THIS REQUEST.
		//
		// Checked in this branch rather than ahead of it, because a request can have
		// BOTH — a redelivered assignment after a crash produces exactly that — and
		// answering ErrCustody before looking would skip the running instance
		// entirely. That is worse than a missed destroy: the listener reads
		// ErrCustody as "the node holds MY lease" and drops its record, so the
		// custody entry (which may hold a DIFFERENT lease) keeps its own capacity
		// while the running instance is left alive with no owner and nothing that
		// will ever come back for it.
		//
		// The rule the enclosing function already states is what this obeys: the
		// return value speaks for the RUNNING half. Custody speaks for itself only
		// when there is no running half to speak for.
		if held {
			return fmt.Errorf("%w: lease %s is held here until its compute is confirmed gone",
				dispatch.ErrCustody, leaseID)
		}

		// Idempotent: a request nothing was started for is success, because this
		// runs on redelivered completions, on shutdown, and after a failure.
		return nil
	}

	// THE LAST SAMPLE IS TAKEN BEFORE THE DESTROY, because the cgroup and the
	// VMM's threads it reads go with the compute.
	measured, hasUsage := r.finalUsage(inst.Name)

	// A FLOW THAT STARTS AFTER THIS IS NOT THE JOB'S: the destroy below releases
	// the guest's tap, and with it the MAC and address, to the next launch.
	destroyAt := time.Now()

	state, err := r.provider.Destroy(ctx, inst.ID)
	if err != nil {
		// KEPT in the map. The instance may still be running, and forgetting it
		// here is how it becomes an orphan nobody can find by request id.
		return fmt.Errorf("node: stop %s for request %d: %w", inst.Name, requestID, err)
	}

	// READ BEFORE ANYTHING IS FORGOTTEN, and forgotten only once there is
	// somewhere for the obligation to go.
	//
	// Deleting first and discovering the missing lease afterwards left the retry
	// path worse than the call it was meant to protect: the first Destroy returned
	// its error, and the SECOND arrived to empty maps, took the idempotent branch,
	// and reported success without reissuing the terminate or proving anything.
	// The caller released on that — the same hole, one call later.
	r.mu.Lock()
	lease, holdable := r.runningLease[requestID]
	r.mu.Unlock()

	// WHAT THE CACHE DID IS SETTLED WHILE THIS REQUEST IS STILL MAPPED TO ITS
	// LEASE. The cleanup below runs after the mapping is gone, and a report
	// needs the lease; the job is over either way, so what the guest never
	// asked for is known now.
	if r.cache != nil {
		r.cache.SettleObservation(ctx, inst.Name)
	}
	// AND SO IS WHAT THE JOB DID TO THE HOST, for the same reason: the report is
	// fenced on the lease, which the plane releases only after this returns.
	// THE FLOWS ARE READ AFTER THE DESTROY, when the guest can open no more and
	// every counter it left is final.
	destinations := r.finalFlows(ctx, inst.Name, destroyAt, measured, hasUsage)

	if hasUsage && holdable {
		r.reportUsage(ctx, lease, inst.Name, measured, destinations)
	}
	// AND WHAT THE HOST SAW OF ITS NETWORK, which no sampler is needed for: a tier's
	// list is enforced whether or not the node measures anything.
	if holdable {
		r.reportEgress(ctx, lease, inst.Name, destinations)
	}
	// AND WHAT ITS GUEST SAID, once the destroy above has ended the guest; a
	// batch still in flight is refused once the report is taken.
	if holdable {
		r.reportGuest(ctx, lease, inst.Name)
	}

	if state != provider.TeardownStopped && !holdable {
		// KEPT IN THE MAPS, so the retry re-enters here rather than through the
		// idempotent branch. A terminate is idempotent, so re-issuing costs one
		// call; forgetting the instance costs the capacity of a guest that may
		// still be running.
		r.log.Error("a teardown was requested but not confirmed and there is no lease "+
			"recorded here to hold the capacity with; keeping the instance so this is retried",
			"name", inst.Name, "request", requestID)

		return fmt.Errorf("node: %s was asked to stop and has not been confirmed gone, "+
			"and no lease is recorded here to hold its capacity", inst.Name)
	}

	r.mu.Lock()
	delete(r.running, requestID)
	delete(r.runningLease, requestID)
	delete(r.stoppedSince, inst.Name)
	delete(r.stoppedProved, inst.Name)
	delete(r.everStopped, inst.Name)
	r.mu.Unlock()
	r.forgetMonitoring(inst.Name)

	// THE BACKEND DID NOT CONFIRM THE GUEST HAD STOPPED.
	//
	// The caller is a listener that releases the lease the moment this returns
	// nil, and its own comment explains why it destroys first: freeing the
	// capacity while a guest is still on the host over-commits the machine. That
	// reasoning was written against a backend whose teardown is synchronous.
	// EC2's is not — TerminateInstances can return after accepting a request while
	// the instance runs on through `shutting-down`, and an eventually consistent
	// NotFound is not proof that it accepted anything.
	//
	// And Destroy is reached on paths where the guest is genuinely still working:
	// a drain, a custody teardown, an operator killing a job. So the failure is
	// not a bigger bill, it is a second job starting for the same repository while
	// the first is still finishing a deploy.
	//
	// Custody is the machinery for precisely this and it already exists: hold the
	// lease, keep heartbeating it so the reaper leaves it alone, look again every
	// tick, and release only once the compute is provably gone. ErrCustody is how
	// the listener is told to stand down — the same answer an ambiguous launch
	// gives, for the same reason.
	if state != provider.TeardownStopped {
		r.holdWithOutcomeAndEvidence(lease, inst.Name, requestID, alloc.PhaseDone,
			custodyEvidence{observed: r.provider.Kind().RunsOnHost()})

		r.log.Info("teardown did not confirm the guest had stopped; holding the capacity "+
			"until it is provably gone",
			"name", inst.Name, "lease", lease.ID, "request", requestID)

		return fmt.Errorf("%w: %s was asked to stop and has not been confirmed gone",
			dispatch.ErrCustody, inst.Name)
	}

	r.cleanupCache(ctx, inst.Name)

	return nil
}

// cleanupCache closes a stopped instance's cache session. Its volumes are
// discarded by the cache service's own retry loop, never on this path.
func (r *Runner) cleanupCache(ctx context.Context, instance string) {
	if r.cache == nil {
		return
	}

	if err := r.cache.Close(ctx, instance); err != nil {
		r.log.Warn("compute stopped but its cache session could not be closed; its volumes "+
			"are discarded when the node next recovers",
			"instance", instance, "error", err)
	}
}

// WatchInterruptions consumes provider reclaim warnings until the context ends.
var errInterruptionNotOwned = errors.New("node: interruption belongs to another node")

func (r *Runner) WatchInterruptions(ctx context.Context) {
	source, ok := r.provider.(provider.InterruptionSource)
	if !ok {
		return
	}

	for ctx.Err() == nil {
		notice, err := source.NextInterruption(ctx)
		if err != nil {
			if ctx.Err() == nil {
				r.log.Error("could not read provider interruption warnings; retrying", "error", err)
				timer := time.NewTimer(time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
				case <-timer.C:
				}
			}
			continue
		}
		if notice == nil {
			continue
		}

		if err := r.handleInterruption(ctx, notice); err != nil {
			if errors.Is(err, errInterruptionNotOwned) {
				r.log.Info("leaving an interruption warning for the node that owns it",
					"instance", notice.InstanceID, "action", notice.Action)

				continue
			}
			r.log.Error("could not act on a provider interruption warning; leaving it for retry",
				"instance", notice.InstanceID, "action", notice.Action, "error", err)
			continue
		}
		if err := source.AcknowledgeInterruption(ctx, notice); err != nil && ctx.Err() == nil {
			r.log.Warn("acted on a provider interruption warning but could not acknowledge it; "+
				"a duplicate is harmless", "instance", notice.InstanceID, "error", err)
		}
	}
}

func (r *Runner) handleInterruption(ctx context.Context, notice *provider.InterruptionNotice) error {
	if notice.Problem != "" {
		r.log.Error("discarding an unusable provider interruption message", "problem", notice.Problem)

		return nil
	}

	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()

	r.mu.Lock()
	var (
		requestID int64
		lease     *alloc.Lease
		inst      *provider.Instance
	)
	for id, candidate := range r.running {
		if candidate.ID == notice.InstanceID {
			requestID, inst, lease = id, candidate, r.runningLease[id]
			break
		}
	}
	r.mu.Unlock()

	reason := "ec2 spot interruption: " + notice.Action
	if notice.Reason != "" {
		reason = notice.Reason
	}
	if lease != nil {
		if err := r.alloc.MarkFailure(ctx, lease.ID, lease.Epoch, reason); err != nil {
			return fmt.Errorf("node: record interruption of lease %s: %w", lease.ID, err)
		}

		r.mu.Lock()
		delete(r.running, requestID)
		delete(r.runningLease, requestID)
		// ITS STOPPED MARK GOES WITH THE ENTRY, as everywhere a running entry goes: a
		// mark left here would never be cleared.
		delete(r.everStopped, inst.Name)
		entry := &custody{
			leaseID:  lease.ID,
			name:     inst.Name,
			instance: inst.ID,

			requestID: requestID,
			outcome:   alloc.PhaseFailed,
			phase:     alloc.PhaseTeardown,
			discard:   true,
			observed:  true,
			since:     r.now(),
			// The interruption's own reason was just written above.
			failureReason:   reason,
			failureRecorded: true,
		}
		entry.epoch.Store(lease.Epoch)
		entry.unconfirmed.Store(true)
		// A JOB THAT RAN, measured here, whose usage the custody that ends it
		// reports (#384).
		entry.measured.Store(true)
		r.custody[lease.ID] = entry
		r.mu.Unlock()

		r.log.Warn("provider will reclaim a running job; recording the reason and starting teardown",
			"instance", notice.InstanceID, "lease", lease.ID, "request", requestID,
			"action", notice.Action)

		return r.Tend(ctx)
	}

	// Recovery may already have moved the instance into custody. A warning for a
	// normal teardown must not rewrite a completed job as failed.
	r.tending.Lock()
	defer r.tending.Unlock()

	for _, entry := range r.custodySnapshot() {
		if entry.instance != notice.InstanceID || entry.discard {
			continue
		}
		if err := r.alloc.MarkFailure(ctx, entry.leaseID, entry.epoch.Load(), reason); err != nil {
			return fmt.Errorf("node: record interruption of held lease %s: %w", entry.leaseID, err)
		}
		entry.discard = true
		entry.outcome = alloc.PhaseFailed
		entry.failureReason, entry.failureRecorded = reason, true
		if entry.phase != "" {
			entry.phase = alloc.PhaseTeardown
		}

		return r.tendOne(ctx, entry)
	}

	return fmt.Errorf("%w: %s", errInterruptionNotOwned, notice.InstanceID)
}

// strayCleanup is the proof and provider evidence gathered while reconciling an
// ambiguous launch.
type strayCleanup struct {
	confirmed bool
	evidence  custodyEvidence
}

// destroyStray removes an instance a failed launch may have left behind.
//
// Best-effort by construction, and the errors are logged rather than returned:
// the caller is already failing, and replacing its error with this one would
// hide why the launch failed in the first place. What must not happen is
// silence — an operator who has to find an orphan by hand needs to know it
// might exist.
func (r *Runner) destroyStray(ctx context.Context, name string) (strayCleanup, error) {
	// A fresh context, because the usual reason a launch failed is that the
	// caller's was cancelled — and asking a cancelled context to clean up
	// guarantees the cleanup fails too.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), strayCleanupTimeout)
	defer cancel()

	inst, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return strayCleanup{}, fmt.Errorf(
			"could not tell whether a failed launch left %s behind: %w", name, err)
	}

	if !found {
		// NOT CONFIRMED. Absence in one observation is not proof that nothing will
		// appear: the create may be in flight inside the daemon. The caller keeps
		// the capacity and looks again.
		return strayCleanup{
				evidence: custodyEvidence{absentSince: r.now()},
			}, fmt.Errorf("no instance named %s is visible yet, which does not prove the "+
				"daemon is not still starting one", name)
	}

	if inst.Terminal {
		return strayCleanup{confirmed: true, evidence: custodyEvidence{observed: true}}, nil
	}

	r.log.Warn("a failed launch had in fact started something; removing it",
		"name", name, "instance", inst.ID)

	state, err := r.provider.Destroy(ctx, inst.ID)
	if err != nil {
		return strayCleanup{evidence: custodyEvidence{observed: true}},
			fmt.Errorf("could not remove %s, which a failed launch had started: %w", name, err)
	}

	// CONFIRMATION IS EXPLICIT, which is what makes this fit without changing the
	// caller's decision: it keeps capacity in custody when this is false, and that
	// is the correct treatment of an unconfirmed teardown. It is also the right
	// answer for a create the backend has not yet listed — this is the path most
	// likely to be destroying an instance EC2 launched moments ago, so it is the
	// one whose "already gone" is least trustworthy.
	if state != provider.TeardownStopped {
		return strayCleanup{evidence: custodyEvidence{observed: true}},
			fmt.Errorf("%s was asked to stop but the backend did not confirm it had, "+
				"so it may still be running", name)
	}

	return strayCleanup{confirmed: true, evidence: custodyEvidence{observed: true}}, nil
}

// Recover is recoverLeftovers, and records the first that succeeds: until one
// has, this process has not looked at what an earlier run left, so it cannot
// call itself idle.
func (r *Runner) Recover(ctx context.Context) error {
	// ANOTHER NODE NAME'S SPOOLS ARE SAID WHATEVER THE PLANE ANSWERS: reading them removes
	// nothing, and a host renamed is the one whose list the plane may refuse.
	r.noteOtherNamesSpools()

	if err := r.recoverLeftovers(ctx); err != nil {
		return err
	}
	r.recovered.Store(true)

	// BROWSER PROFILES NO SESSION HERE HOLDS ANY LONGER, an earlier process's included,
	// go too (#1023): a ledger that cannot say removes none.
	r.sweepProfiles(ctx)

	return nil
}

// Idle reports whether this node holds nothing, as far as it can tell: it has
// recovered what an earlier run left, and holds no compute (Holding). The idle
// power policy asks it before lowering the CPU's ceiling.
//
// NOT IDLE BEFORE THE FIRST RECOVERY: a restarted node's maps are empty while
// the guests an earlier process launched are still running, and a registration
// that keeps failing delays the recovery that would adopt them for as long as
// it fails.
func (r *Runner) Idle() bool {
	return r.recovered.Load() && !r.Holding()
}

// recoverLeftovers decides what to do with compute an earlier run left behind,
// once, at startup and before any listener opens a session.
//
// IT DOES NOT DESTROY EVERYTHING. GitHub does not transparently retry a job a
// runner has already started: the scale-set documentation describes reassignment
// only for a job "not acquired by a runner in time". Force-killing a container
// running a twenty-minute job is therefore a deliberate job failure, not a
// recovery.
//
// So a surviving container whose lease is still open is ADOPTED. Billet cannot
// manage it — the request-id mapping and completion handling died with the last
// process — but the runner inside is talking to GitHub on its own and may well
// finish. What billet can do is keep the lease alive so the capacity is not
// resold underneath it, and clean up once it stops. That is what custody is.
//
// A container whose lease is NOT open is a genuine orphan: nothing is waiting
// for its result and its capacity has already gone back to the budget. Those are
// destroyed here rather than left for the first sweep, because until they are
// gone the host is over-committed by exactly their size; and only once the plane
// has accepted the list they are in, which it refuses when the list names anything
// the ledger charges to another node (#1081).
func (r *Runner) recoverLeftovers(ctx context.Context) error {
	instances, err := r.provider.List(ctx)
	if err != nil {
		return fmt.Errorf("node: list what is already running: %w", err)
	}

	// NOTHING IS DESTROYED AS AN ORPHAN UNTIL THE PLANE ACCEPTS THIS VERY LIST (#1081),
	// which it refuses when the list names anything the ledger charges to another
	// node: what a host that ran under another name lists, its old name's jobs and
	// workspaces' VMMs. The registration before this may have carried no list, and
	// another name's process may have started something since it did. Refused or
	// unanswered, the recovery still adopts what the ledger charges this node, which
	// destroys nothing and keeps its leases renewed, holds every orphan, and fails, so
	// the node takes no work and registers again, carrying its list; a superseded
	// process's refusal reaches its loop as one, which drains what it adopted. Asked
	// as soon as the list is taken, since the plane reads what it omits as absence. An
	// empty one too: a recovery that succeeds is the plane's acceptance of what this
	// host lists under its name, which is what its loop's Recovered records.
	reported := r.reportInventory(ctx, instances)

	// NOT A REASON TO REFUSE WORK. What this closes is storage whose compute the
	// list just proved absent, and the compute accounting below does not depend
	// on it; a node that refused work over it stopped the host for as long as its
	// storage cluster refused `rbd rm`.
	if r.cache != nil {
		if err := r.cache.ReconcileInventory(ctx, instances); err != nil {
			r.log.Warn("could not close the cache sessions of compute that is gone; their "+
				"volumes are discarded once they close", "error", err)
		}
	}

	// A HANDOVER'S CHECKPOINTS ARE FOR WHAT THE LIST STILL SHOWS; the rest
	// describe compute that is gone, which no adoption will read.
	r.pruneCheckpoints(instances)

	// AND SO ARE THE NETWORK RULES OF COMPUTE THE LIST NO LONGER SHOWS, while the
	// ones it does show get a resolver again, and a workspace its DHCP.
	r.reconcileEgress(ctx, instances)
	r.keepWorkspaces(ctx, instances)

	if len(instances) == 0 {
		if reported != nil {
			return fmt.Errorf("node: the control plane did not accept that this host lists nothing: %w", reported)
		}

		return nil
	}

	open, err := r.alloc.LaunchedLeaseIDs(ctx, r.node)
	if err != nil {
		return fmt.Errorf("node: list leases still open on %s: %w", r.node, err)
	}

	// AND THE QUARANTINED ONES, which are the case where a surviving container
	// matters MOST. A lease is quarantined because its listener stopped
	// heartbeating — nobody is managing it, and its capacity is still charged
	// precisely because a container may still be running. Reading only the
	// launched set saw that job as an orphan and destroyed it, which fails a build
	// GitHub will not requeue.
	held, err := r.alloc.QuarantinedLeaseIDs(ctx, r.node)
	if err != nil {
		return fmt.Errorf("node: list quarantined leases on %s: %w", r.node, err)
	}

	// A WORKSPACE'S VMM SURVIVES THE NODE PROCESS, and only an explicit request ends
	// it (ADR-017): it is neither an orphan nor a job to adopt. Read before anything
	// is destroyed, and a failure stops the recovery with nothing destroyed, because
	// "could not tell" is not "none".
	workspaces, err := r.workspaceComputes(ctx)
	if err != nil {
		return err
	}

	var adopted, failed, unaccepted int

	// WHAT THIS PROCESS ALREADY HOLDS IN CUSTODY, read before this recovery adopts more.
	custodyHeld := r.heldLeases()

	// EVERY SURVIVOR IS ADOPTED AND RENEWED BEFORE ANY IS MEASURED (#384), OR ITS
	// FORCE RELEASE SETTLED: finding a job's counters asks the backend and the
	// sampler, each bounded at seconds, and removing a runner asks GitHub, for up
	// to half a minute under tending; done inline, either would hold the next
	// survivor's first renewal behind it. A settlement that fails leaves the
	// entry held for the tend, which settles it again.
	// DONE HOWEVER THE RECOVERY ENDS: one that fails part way has still
	// adopted and renewed the survivors before the failure, and a job that ends
	// before the retry would otherwise settle with nothing measured and its
	// checkpoint pruned. One the stop cancelled measures too: a recovery that
	// returns has recovered, and the drain that follows does not recover again,
	// while a handoff keeps what was resumed in the checkpoint it writes.
	type survivor struct {
		adoption
		lease *alloc.Lease
		inst  *provider.Instance
	}
	var pending []survivor
	// MEASURED BEFORE ANY IS SETTLED, since a settlement can wait on GitHub and
	// a job measured late has lost what it did meanwhile.
	defer func() {
		for _, settling := range []bool{false, true} {
			for _, s := range pending {
				if (s.forced != nil) != settling {
					continue
				}
				if err := r.completeAdoption(ctx, s.adoption, s.lease, s.inst); err != nil {
					r.log.Warn("could not settle the force release of an adopted job; the next tend tries again",
						"name", s.inst.Name, "lease", s.lease.ID, "error", err)
				}
			}
		}
	}()

	for _, inst := range instances {
		leaseID, ours := provider.LeaseOf(inst.Name)

		// NOT OURS, NOT TOUCHED. The provider filters by this deployment's own
		// label, so this should be unreachable — but the action here is
		// destruction, and "should be unreachable" is a poor argument for a loop
		// that destroys. Adopting a name billet did not choose is the one mistake
		// with no undo.
		if !ours {
			r.log.Warn("ignoring an instance whose name billet did not assign",
				"name", inst.Name, "instance", inst.ID)

			continue
		}

		if kind, ok := workspaces[leaseID]; ok {
			r.log.Info("left a workspace compute running across this node's restart; only an "+
				"explicit request ends one", "name", inst.Name, "instance", inst.ID, "kind", kind)

			continue
		}

		if (open[leaseID] || held[leaseID]) && inst.Running {
			lease, err := r.alloc.Lease(ctx, leaseID)

			switch {
			case errors.Is(err, alloc.ErrLeaseNotFound):
				// The lease went terminal between the two reads. It really is an
				// orphan, and the destroy below is the right answer.
				r.log.Warn("a surviving instance's lease was terminalized while adopting it",
					"name", inst.Name, "lease", leaseID)

			case err != nil:
				// ANY OTHER ERROR MEANS "COULD NOT VERIFY", NOT "SAFE TO DESTROY".
				// Falling through here turned a transient database read failure into
				// a force-killed job, which is the single worst thing this function
				// can do. Recovery aborts instead; the caller treats that as fatal
				// and nothing has been destroyed.
				return fmt.Errorf("node: read the lease of surviving instance %s: %w", inst.Name, err)

			default:
				var a adoption
				var err error
				if lease.Phase == alloc.PhaseQuarantine {
					a, err = r.takeQuarantinedCustody(ctx, lease, inst)
				} else {
					a, err = r.takeCustody(ctx, lease, inst, true)
				}
				pending = append(pending, survivor{adoption: a, lease: lease, inst: inst})
				if err != nil {
					return err
				}
				if a.forced != nil {
					r.log.Warn("an operator forced the release of a surviving job; settling it once every "+
						"survivor is held", "name", inst.Name, "instance", inst.ID, "lease", leaseID)

					continue
				}

				adopted++

				r.log.Info("adopted a running job from an earlier run; it will be left to "+
					"finish and its capacity stays held",
					"name", inst.Name, "instance", inst.ID, "lease", leaseID)

				continue
			}
		}

		// ONE IN CUSTODY IS TEND'S, as the sweep leaves it: an earlier recovery of this
		// process adopted it, and a job that stopped since is settled there, with its
		// runner removed and its usage reported, never released here as a failure.
		if custodyHeld[leaseID] {
			continue
		}

		if reported != nil {
			unaccepted++

			continue
		}

		r.log.Warn("destroying an instance nothing is waiting for",
			"name", inst.Name, "instance", inst.ID, "lease", leaseID, "running", inst.Running)

		// AN UNCONFIRMED TEARDOWN IS NOT COUNTED AS A FAILURE. The difference matters
		// here only for the message: this instance's lease is already terminal, so
		// its capacity is back whatever happens next, and the host stays
		// over-committed by its size until it actually goes. Reporting that as a
		// failed destroy would make every startup on an EC2 host refuse to admit work
		// while the outcome is uncertain; a later inventory reconciles it.
		state, err := r.provider.Destroy(ctx, inst.ID)
		if err != nil {
			failed++

			r.log.Error("could not destroy an instance left by an earlier run",
				"name", inst.Name, "instance", inst.ID, "error", err)

			continue
		}

		// THE RELEASE WAITS FOR CONFIRMATION, exactly as Sweep's does.
		//
		// The comment on the release below assumes the lease is already terminal,
		// which is what made this look safe. It is not always: the adoption branch
		// above requires an open or quarantined lease AND inst.Running, and EC2
		// reports a `stopped` instance as NOT running on purpose — so an OPEN
		// lease whose instance is stopped falls through to here, and this call is
		// then the thing that actually hands its capacity back. Doing that on a
		// teardown AWS has not confirmed frees the machine before the instance is
		// gone.
		//
		// WHAT RESOLVES IT IS NOT THE NEXT SWEEP, and an earlier version of this
		// comment said it was. Sweep skips any instance whose lease is still open,
		// which this one's is — that is what put it on this branch. Resolution waits
		// for the lease to expire into quarantine and for the inventory a later
		// registration reports, so a teardown AWS does not confirm holds this
		// capacity longer than one sweep interval, and a held teardown is bounded by
		// nothing.
		//
		// It is still the right branch: holding capacity too long is recoverable and
		// selling a live guest's slot is not.
		if state != provider.TeardownStopped {
			continue
		}

		r.forgetRunning(inst.Name)
		r.cleanupCache(ctx, inst.Name)

		if err := r.releaseOrphanedLease(ctx, leaseID); err != nil {
			r.log.Warn("destroyed an instance but could not release its lease",
				"lease", leaseID, "error", err)
		}
	}

	if reported != nil {
		return fmt.Errorf("node: %d instance(s) left by an earlier run held, not destroyed, and %d adopted, "+
			"because the control plane did not accept the %d this host lists: %w", unaccepted, adopted,
			len(instances), reported)
	}

	if failed > 0 {
		// REPORTED, not swallowed. An instance that resists destruction is holding
		// capacity the ledger believes is free, and a caller that starts admitting
		// work anyway over-commits the host by exactly that much.
		return fmt.Errorf("node: %d instance(s) left by an earlier run could not be destroyed", failed)
	}

	r.log.Info("reconciled compute left by an earlier run",
		"found", len(instances), "adopted", adopted)

	return nil
}

// takeCustody adopts an instance and immediately renews its lease.
//
// THE RENEWAL IS THE POINT, and leaving it to the first periodic tick was a real
// hole. Billet may have been down for longer than a lease TTL, so the lease it
// is adopting can already be expired — and the control plane runs a reap BEFORE
// its first tend. The reaper would terminalize the lease it had just adopted,
// hand the capacity back, and let a listener advertise it while the container
// carried on running. It answers what the caller is left to do once its
// renewals are done (completeAdoption).
func (r *Runner) takeCustody(
	ctx context.Context, lease *alloc.Lease, inst *provider.Instance, observed bool,
) (adoption, error) {
	return r.takeCustodyWithRunnerRecovery(ctx, lease, inst, observed, RunnerRecoveryTracked)
}

func (r *Runner) takeCustodyWithRunnerRecovery(
	ctx context.Context, lease *alloc.Lease, inst *provider.Instance, observed bool,
	recovery RunnerRecovery,
) (adoption, error) {
	// RECORDED FIRST, RENEWED SECOND, and the order is the whole correctness of
	// custody across a network.
	//
	// Heartbeating first and adopting only on success would leave NOTHING holding
	// the lease when a renewal fails. That is survivable in-process, where the
	// failure is a database blip and the caller still has the lease. Over a wire
	// it is the common case: the same outage that lost the launch report loses
	// this heartbeat too, and a node just forgotten by a restarted control plane
	// has it refused outright — exactly the situation custody exists for.
	//
	// Recording locally first means the janitor OWNS the lease from this moment
	// and keeps retrying renewal on its own clock. A fenced or missing lease is
	// then discovered by Tend, which destroys the compute rather than leaving it
	// running against capacity somebody else now holds.
	entry, owes := r.adoptWithObservation(lease, inst, observed, recovery)

	err := r.alloc.Heartbeat(ctx, lease.ID, lease.Epoch)
	if errors.Is(err, alloc.ErrForceRelease) {
		return adoption{forced: entry}, nil
	}
	if err != nil {
		return adoption{measure: owes}, fmt.Errorf("node: renew the lease of adopted instance %s (it is held "+
			"in custody regardless, and renewal will be retried): %w", inst.Name, err)
	}

	return adoption{measure: owes}, nil
}

// adoption is what taking custody of a survivor leaves its caller to do once
// its renewal is done: measure the job, or settle the force release the
// renewal found. Each asks something slow, the backend for the counters or
// GitHub for the runner, so recovery renews every survivor before doing any.
type adoption struct {
	measure bool
	forced  *custody
}

// completeAdoption does what an adoption left to do.
func (r *Runner) completeAdoption(ctx context.Context, a adoption, lease *alloc.Lease,
	inst *provider.Instance,
) error {
	if a.forced != nil {
		return r.settleForceReleased(ctx, a.forced)
	}
	if a.measure {
		r.resumeMonitoring(ctx, lease, inst)
	}

	return nil
}

// settleForceReleased ends an entry just adopted whose lease an operator
// force-released: under tending, as a tend settles one, and only while it is
// still its lease's entry. One a tend settled meanwhile, or a later adoption
// replaced, is that tend's or that adoption's, and nothing is left to do here.
func (r *Runner) settleForceReleased(ctx context.Context, c *custody) error {
	r.tending.Lock()
	defer r.tending.Unlock()

	r.mu.Lock()
	current := r.custody[c.leaseID] == c
	r.mu.Unlock()
	if !current {
		return nil
	}
	if err := r.ensureRegistrationRemoved(ctx, c); err != nil {
		r.log.Warn("could not remove a force-released runner before settling it; the next tend tries again",
			"name", c.name, "lease", c.leaseID, "error", err)

		return nil
	}

	c.discard = true
	c.outcome = alloc.PhaseFailed
	c.unconfirmed.Store(false)
	r.settleHeldUsage(ctx, c, heldUsage{}, false)
	r.cleanupCache(ctx, c.name)

	return r.finish(ctx, c)
}

// AssumeCustody takes responsibility for a lease whose launch SUCCEEDED but
// whose outcome the caller could not deliver.
//
// EXISTS BECAUSE THE SPLIT CREATED A GAP IN-PROCESS OPERATION CANNOT HAVE. When
// the runner and the listener share a process, a successful launch is reported
// by returning nil and the listener keeps heartbeating the lease. Over a wire
// the report can be lost: the control plane times the command out and must
// assume custody — the only safe reading of silence — and stops heartbeating,
// because custody means the node is holding it. Meanwhile the node believes it
// merely launched something, so nothing renews the lease and the reaper releases
// capacity that a container is still using.
//
// The handoff has to be CAUSAL rather than hopeful, so the party that failed to
// report is the party that takes custody. Idempotent: adopting a lease already
// held simply refreshes it.
func (r *Runner) AssumeCustody(ctx context.Context, lease *alloc.Lease, requestID int64) error {
	r.mu.Lock()
	inst, ok := r.running[requestID]
	r.mu.Unlock()

	if !ok {
		// Nothing is running for this request, so there is nothing to hold — which
		// is what a launch that genuinely failed looks like. The control plane
		// releasing the lease is then correct, and claiming custody would strand
		// the capacity instead.
		return nil
	}

	a, err := r.takeCustody(ctx, lease, inst, r.provider.Kind().RunsOnHost())

	return errors.Join(err, r.completeAdoption(ctx, a, lease, inst))
}

// purgeDiscarded starts, in the background, the deletion of storage earlier
// destroys moved out of use, when the provider defers it and no purge is
// already running.
//
// NOT ON THE COMMAND PATH. The sweep holds the node's one command slot, and a
// large root disk takes minutes to delete; the destroy that discarded it has
// already been answered. Detached from the sweep's context, because the sweep
// ends long before the purge, and bounded per image by the provider.
func (r *Runner) purgeDiscarded(ctx context.Context) {
	purger, ok := r.provider.(provider.TrashPurger)
	if !ok || !r.purging.CompareAndSwap(false, true) {
		return
	}

	spawn := r.spawn
	if spawn == nil {
		spawn = func(f func()) { go f() }
	}

	spawn(func() {
		defer r.purging.Store(false)

		n, err := purger.PurgeDiscarded(context.WithoutCancel(ctx))
		if err != nil {
			r.log.Warn("could not delete storage discarded by earlier destroys; the next sweep "+
				"retries", "deleted", n, "error", err)

			return
		}

		if n > 0 {
			r.log.Info("deleted storage discarded by earlier destroys", "deleted", n)
		}
	})
}

// Sweep destroys instances whose lease is no longer open on this node, once the
// control plane has accepted the list they are in (#1081).
//
// The steady-state counterpart to Recover, and the reason a failed cleanup is
// survivable rather than permanent. Three things leak compute while the process
// is alive and none of them is reachable by a startup-only pass: a stray that
// Find could not confirm, a Destroy the daemon refused, and a lease reaped out
// from under a container that is still running.
//
// Safe to run concurrently with live launches, because of an ordering the launch
// path guarantees: Bind and Advance(launching) both commit BEFORE the provider
// is asked to create anything. So an instance that appears in the list already
// has a lease at launching or beyond, and a sweep cannot see compute whose lease
// has not yet been written. It cannot race a starting job either — the list is
// taken first, so anything in it predates the query that judges it.
func (r *Runner) Sweep(ctx context.Context) error {
	// HELD HOMES' MARKS FIRST, whatever the backend answers: they are this node's own
	// files, and a list that fails at every sweep must not keep one from its record (#513).
	r.repairHeldMarks(ctx)

	instances, err := r.provider.List(ctx)
	if err != nil {
		return fmt.Errorf("node: list running instances: %w", err)
	}

	// REPORTED EVERY SWEEP, INCLUDING WHEN THERE IS NOTHING TO REPORT, and as soon as
	// the list is taken, since the plane reads what it omits as absence.
	//
	// Quarantine happens on the REAPER's clock, not this one. A control plane
	// that restarts sees its nodes re-register within seconds — before the leases
	// they were holding have expired — so the inventory that arrives with a
	// registration is taken before the quarantine it would resolve, and nothing
	// looked again. The capacity of a job that finished during the outage was
	// then held until an operator ran `billet leases release --force`.
	//
	// An EMPTY list is the case that matters most: a host running nothing is
	// exactly the one whose quarantined capacity should come back, and the early
	// return for "no instances" is what made that unreachable.
	//
	// AND IT IS THE PERMISSION TO DESTROY AN ORPHAN (#1081). The plane refuses a list
	// naming anything the ledger charges to another node, which is what a host that
	// ran under another name lists, so an orphan here is destroyed only once the plane
	// accepted this very list. Refused or unanswered, every orphan is held and asked
	// about again at the next sweep.
	reported := r.reportInventory(ctx, instances)
	if reported != nil {
		r.log.Warn("could not tell the control plane what this host is running; capacity for "+
			"compute it cannot account for stays held, and no orphan is destroyed, until this succeeds",
			"error", reported)
	}

	// A HEALTHY NODE MAY NOT REGISTER AGAIN FOR THE LENGTH OF A JOB, and something that
	// took a list's rules away has left that job open until something looks. A
	// workspace whose DHCP stopped is served again on the same look.
	r.reconcileEgress(ctx, instances)
	r.keepWorkspaces(ctx, instances)
	r.releaseUnchargedHomes(ctx, instances)

	// A SPOOL A REMOVAL FAILED ON IS TRIED AGAIN HERE, not only at a registration a healthy
	// node may not make for days: it may be an end user's profile, in plaintext. ONLY ONCE THE
	// PLANE ACCEPTED THIS VERY LIST, as an orphan is destroyed only then: a refused list names
	// a session the ledger charges to another name, whose spool this host's charges omit and
	// whose save may yet be pulled from it.
	r.noteOtherNamesSpools()

	if reported == nil {
		r.sweepProfiles(ctx)
	}

	r.purgeDiscarded(ctx)

	r.noteStopped(instances)

	if len(instances) == 0 {
		return nil
	}

	open, err := r.alloc.LaunchedLeaseIDs(ctx, r.node)
	if err != nil {
		return fmt.Errorf("node: list leases still open on %s: %w", r.node, err)
	}

	// A QUARANTINED LEASE IS NOT AN ORPHAN. Its capacity is charged because
	// something may still be running for it, so its instance is adopted into
	// custody — where a live job is left to finish, a dead one is destroyed, and
	// the lease is released afterwards with a retry if that fails.
	quarantined, err := r.alloc.QuarantinedLeaseIDs(ctx, r.node)
	if err != nil {
		return fmt.Errorf("node: list quarantined leases on %s: %w", r.node, err)
	}

	// A WORKSPACE COMPUTE IS NEVER AN ORPHAN while the ledger charges it: its VMM has
	// no job lease at all, and only an explicit request ends it. A failure to read
	// them stops the sweep before anything is destroyed.
	workspaces, err := r.workspaceComputes(ctx)
	if err != nil {
		return err
	}

	// Anything in custody is Tend's business, not the sweep's. Both would
	// otherwise act on the same instance in the same tick — the sweep destroying
	// an adopted container the moment its lease went terminal, before Tend had
	// the chance to release the capacity in the right order.
	held := r.heldLeases()

	var orphans, failed, unaccepted int

	for _, inst := range instances {
		leaseID, ours := provider.LeaseOf(inst.Name)
		if !ours {
			r.log.Warn("ignoring an instance whose name billet did not assign",
				"name", inst.Name, "instance", inst.ID)

			continue
		}

		if _, ws := workspaces[leaseID]; ws || open[leaseID] || held[leaseID] {
			continue
		}

		if quarantined[leaseID] {
			if err := r.adoptQuarantined(ctx, leaseID, inst); err != nil {
				r.log.Error("could not take custody of compute whose lease is quarantined; "+
					"its capacity stays charged until this succeeds",
					"name", inst.Name, "lease", leaseID, "error", err)
			}

			continue
		}

		if reported != nil {
			unaccepted++

			continue
		}

		orphans++

		r.log.Warn("destroying an instance whose lease is gone",
			"name", inst.Name, "instance", inst.ID, "lease", leaseID)

		state, err := r.provider.Destroy(ctx, inst.ID)
		if err != nil {
			failed++

			r.log.Error("could not destroy an orphaned instance",
				"name", inst.Name, "instance", inst.ID, "error", err)

			continue
		}

		// THE RELEASE IS SKIPPED UNLESS THE GUEST IS CONFIRMED GONE.
		//
		// The comment below is right that this lease is normally already terminal,
		// which is what made the instance an orphan — and in that case the release
		// does nothing and skipping it costs nothing. The case it exists for is the
		// other one: the lease went terminal between the two reads, so this call
		// really would be the thing that hands the capacity back. Doing that on an
		// unconfirmed teardown frees the machine for another tier while the guest may
		// still exist.
		//
		// The next sweep sees the instance again and finishes the job.
		if state != provider.TeardownStopped {
			continue
		}

		r.forgetRunning(inst.Name)
		r.cleanupCache(ctx, inst.Name)

		// Its lease is already terminal — that is what made this an orphan — so
		// this is belt and braces for the window where it went terminal between
		// the two reads.
		if err := r.releaseOrphanedLease(ctx, leaseID); err != nil {
			r.log.Warn("destroyed an orphaned instance but could not release its lease",
				"lease", leaseID, "error", err)
		}
	}

	// COUNTED AND SAID, so a node whose plane stays away, or refuses what it lists, does
	// not hold its orphans in silence: the sweep's result names them every time.
	if unaccepted > 0 {
		r.log.Warn("held instances whose lease is gone rather than destroy them, because the control "+
			"plane did not accept what this host lists; the next sweep asks again",
			"held", unaccepted, "error", reported)

		return fmt.Errorf("node: %d orphaned instance(s) held, not destroyed, until the control plane "+
			"accepts what this host lists: %w", unaccepted, reported)
	}

	if failed > 0 {
		return fmt.Errorf("node: %d of %d orphaned instances could not be destroyed", failed, orphans)
	}

	if orphans > 0 {
		r.log.Info("removed orphaned instances", "count", orphans)
	}

	return nil
}

// reportInventory tells the control plane which leases this host is running.
func (r *Runner) reportInventory(ctx context.Context, instances []*provider.Instance) error {
	ids := make([]string, 0, len(instances))

	for _, inst := range instances {
		if leaseID, ours := provider.LeaseOf(inst.Name); ours {
			ids = append(ids, leaseID)
		}
	}

	_, err := r.alloc.Reconcile(ctx, r.node, ids)

	return err
}

// Instances are the lease ids this host is actually running.
//
// FROM THE PROVIDER, never from the ledger: the point of sending it is to tell
// the control plane something it cannot see for itself.
func (r *Runner) Instances(ctx context.Context) ([]string, error) {
	instances, err := r.provider.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("node: list what is running here: %w", err)
	}

	ids := make([]string, 0, len(instances))

	for _, inst := range instances {
		if leaseID, ours := provider.LeaseOf(inst.Name); ours {
			ids = append(ids, leaseID)
		}
	}

	return ids, nil
}

// adoptQuarantined puts a quarantined lease's compute into custody.
//
// CUSTODY IS ALREADY THE RIGHT MACHINERY, and this is the same situation it was
// built for: compute nobody is managing, whose capacity must stay charged until
// it is provably gone. It renews the lease, leaves a running job alone, destroys
// what has exited, releases afterwards, and RETRIES a release that fails —
// which a destroy-then-release here could not, because destroying the instance
// removes the only thing that would bring the sweep back to it.
func (r *Runner) adoptQuarantined(ctx context.Context, leaseID string, inst *provider.Instance) error {
	lease, err := r.alloc.Lease(ctx, leaseID)
	if err != nil {
		if errors.Is(err, alloc.ErrLeaseNotFound) {
			// Terminalized between the two reads, so its capacity is already back.
			return nil
		}

		return fmt.Errorf("node: read quarantined lease %s: %w", leaseID, err)
	}

	a, err := r.takeQuarantinedCustody(ctx, lease, inst)

	return errors.Join(err, r.completeAdoption(ctx, a, lease, inst))
}

// takeQuarantinedCustody resolves a quarantined survivor's runner registration
// before adopting its compute. Both startup recovery and periodic inventory use
// this path: otherwise a restart can bypass the GitHub evidence that distinguishes
// a busy legacy runner from an idle or absent one.
func (r *Runner) takeQuarantinedCustody(
	ctx context.Context, lease *alloc.Lease, inst *provider.Instance,
) (adoption, error) {
	leaseID := lease.ID

	recovery, err := r.jit.RecoverRunner(ctx, lease.ID, lease.Tier, lease.RequestID, inst.Name)
	if err != nil {
		return adoption{}, fmt.Errorf("node: recover the runner registration for quarantined lease %s: %w",
			leaseID, err)
	}
	if recovery != RunnerRecoveryTracked && recovery != RunnerRecoveryBusy &&
		recovery != RunnerRecoveryRetired {
		return adoption{}, fmt.Errorf("node: recover the runner registration for quarantined lease %s: unknown disposition %q",
			leaseID, recovery)
	}

	return r.takeCustodyWithRunnerRecovery(ctx, lease, inst, true, recovery)
}

// releaseOrphanedLease terminalizes a lease whose compute has just been
// destroyed, tolerating one that is already gone.
func (r *Runner) releaseOrphanedLease(ctx context.Context, leaseID string) error {
	lease, err := r.alloc.Lease(ctx, leaseID)
	if err != nil {
		if errors.Is(err, alloc.ErrLeaseNotFound) {
			// Already terminal, or never existed. Either way there is nothing
			// holding capacity, which is the outcome this was after.
			return nil
		}

		return err
	}

	return r.alloc.Release(ctx, lease.ID, lease.Epoch, alloc.PhaseFailed)
}

// forgetScaleSet drops a cached id so the next launch re-resolves it.
func (r *Runner) forgetScaleSet(tier string) {
	r.mu.Lock()
	delete(r.sets, tier)
	r.mu.Unlock()
}

// scaleSetID resolves a tier's scale set, once.
func (r *Runner) scaleSetID(ctx context.Context, tier *nodeapi.TierSpec) (int, error) {
	r.mu.Lock()
	id, cached := r.sets[tier.Label]
	r.mu.Unlock()

	if cached {
		return id, nil
	}

	set, _, err := r.jit.Describe(ctx, tier.Label, tier.RunnerGroup)
	if err != nil {
		return 0, fmt.Errorf("node: find the scale set for tier %s: %w", tier.Label, err)
	}

	if set == nil {
		// Reconciliation creates these before any listener starts, so an absent
		// one means somebody removed it underneath a running control plane.
		return 0, fmt.Errorf("node: tier %s has no scale set on github; the control plane "+
			"creates it at startup (under the tier's runs_on, which only it knows), so "+
			"something removed it since", tier.Label)
	}

	r.mu.Lock()
	r.sets[tier.Label] = set.ID
	r.mu.Unlock()

	return set.ID, nil
}

// Job re-exports the listener's job identity so this package's signature matches
// dispatch.Runner without importing anything else from it at call sites.
type Job = dispatch.Job

// interceptsFor says whether a launch's guest gets the Actions cache
// interception: a trusted pool's legacy cache, or a default-branch tier's of
// either trust, whose writes the job's proven ref decides.
func interceptsFor(tier *nodeapi.TierSpec, trust provider.TrustClass) bool {
	// EITHER SPELLING ENABLES IT: intercept is the deprecated name of
	// cache.actions.enabled, and a spec carrying both says the same thing.
	if !tier.Intercept && (tier.Cache == nil || !tier.Cache.Actions.Enabled) {
		return false
	}
	if tier.Cache != nil && tier.Cache.Publish.Effective() == config.CachePublishDefaultBranch {
		return true
	}

	return trust == provider.TrustTrusted
}

// guestCachesFor is what the guest configures for a tier's cache block. A
// tier without one (an older plane) configures nothing new.
func guestCachesFor(spec *config.CacheSpec) []provider.GuestCache {
	if spec == nil {
		return nil
	}
	var caches []provider.GuestCache
	if spec.Go.Enabled {
		caches = append(caches, provider.GuestCacheGo)
		if spec.GoTestResults {
			caches = append(caches, provider.GuestCacheGoTestResults)
		}
	}
	if spec.Bazel.Enabled {
		caches = append(caches, provider.GuestCacheBazel)
	}
	if spec.Git.Enabled {
		caches = append(caches, provider.GuestCacheGit)
	}

	return caches
}

// privatePoolMintable refuses, before anything is bound or minted, unless the
// registration this launch will ask for can be minted only for a pool GitHub
// proves private: by a plane at VersionPrivatePool or later, which proves it
// before every mint, or by a local source, which proves it once the scale set is
// known.
func (r *Runner) privatePoolMintable(label string) error {
	switch source := r.jit.(type) {
	case wireVersioned:
		if v := source.WireVersion(); v < nodeapi.VersionPrivatePool {
			return fmt.Errorf("node: tier %q is untrusted and this host runs it in a container, and the "+
				"control plane (wire version %d) does not prove its pool private before it mints; "+
				"upgrade the control plane to wire version %d", label, v, nodeapi.VersionPrivatePool)
		}

		return nil
	case privatePoolValidator:
		return nil
	default:
		return fmt.Errorf("node: tier %q runs untrusted work in a container, and nothing here can "+
			"prove its pool private before a registration is minted", label)
	}
}

// RunningLeases are the leases whose guests this process has running: an entry is
// recorded only once the provider has returned the guest, and a recovery records what
// it adopts, and one a sweep has ever seen stopped is left out until its entry goes. A guarded node's memory reading names them, snapshotted before
// MemAvailable, as the only charges it includes (#754); custody, a launch in progress
// and anything else is counted against the reading.
func (r *Runner) RunningLeases() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]string, 0, len(r.runningLease))
	for request, lease := range r.runningLease {
		// A GUEST A SWEEP HAS SEEN STOPPED IS NOT NAMED, though its entry waits for
		// its destroy: only a guest the provider shows running is in the reading.
		if inst := r.running[request]; lease == nil || lease.ID == "" || inst == nil || r.everStopped[inst.Name] {
			continue
		}
		out = append(out, lease.ID)
	}

	return out
}

// guestSSH is where a tier's triggering user reaches its job's VM, for the job's log, or
// nil: only on a tier whose guest serves a terminal, and only what is a gateway's shape,
// since it lands in the guest's metadata and a line of its log.
func guestSSH(tier *nodeapi.TierSpec) *provider.GuestSSH {
	if tier == nil || !tier.Attach || !tier.SSH.Valid() {
		return nil
	}

	return &provider.GuestSSH{Host: tier.SSH.Host, Port: tier.SSH.Port, HostKey: tier.SSH.HostKey}
}
