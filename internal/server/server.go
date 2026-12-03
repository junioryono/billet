package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/rollout"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/supervise"
)

// ScaleSet is one provisioned scale set.
type ScaleSet struct {
	ID    int
	Name  string
	Group string
}

// Provisioner creates scale sets and opens message sessions on them.
//
// Billet's own interface, implemented by internal/scaleset. Two methods is the
// whole of what the control plane needs from GitHub's API, and keeping it that
// small is what lets the scheduler be tested against a fake.
type Provisioner interface {
	// EnsureScaleSet makes a tier's scale set exist. It must be idempotent: it is
	// called on every start, and a scale set an operator created by hand is
	// adopted rather than treated as a conflict.
	EnsureScaleSet(ctx context.Context, name, group string, labels []string) (*ScaleSet, error)
	// Session opens a long-poll session on one scale set.
	Session(ctx context.Context, scaleSetID int, owner string) (Session, error)
	RunnerRegistry
}

type trustedRunnerGroupValidator interface {
	ValidateTrustedRunnerGroup(ctx context.Context, group string, wantWorkflows []string) error
}

// privatePoolValidator proves GitHub keeps public repositories out of an
// untrusted pool a container may serve.
type privatePoolValidator interface {
	ValidatePrivatePool(ctx context.Context, group string, scaleSetID int) error
}

// Server is billet's control plane: one listener per tier, one shared capacity
// budget between them.
type Server struct {
	// warnNoSweeper makes the missing-capability warning appear once rather than
	// on every tick, which would bury it.
	warnNoSweeper sync.Once

	alloc *alloc.Allocator
	prov  Provisioner
	tiers []config.Tier
	log   *slog.Logger
	// detailRetention is how long a job's series, destinations and guest report
	// are kept; zero is config.DefaultJobDetailRetention.
	detailRetention time.Duration
	// testRetention and testBound are how long a job's test results are kept and how
	// many bytes of them in all; zero is config's default for each.
	testRetention time.Duration
	testBound     int64
	// owner identifies this process to GitHub's message queue, so a session left
	// by a crashed run can be told apart from a live one.
	owner string

	// targets are the GitHub organizations and repositories this control plane
	// serves, each with the provisioner that reaches it. Empty means every tier
	// goes through prov, which is what a test assembling one provisioner wants;
	// see WithTargets.
	targets []Target
	// maxCapacity, when set, caps every listener. See WithMaxCapacity.
	maxCapacity *int
	// order is the admission order every listener of this control plane shares.
	order *admissionQueue
	// reapEvery is how often abandoned capacity is reclaimed.
	reapEvery time.Duration
	// hurry, when closed, ends every listener's drain wait early.
	hurry <-chan struct{}
	// foregroundLaunches is set by WithForegroundLaunches.
	foregroundLaunches bool
	// listenerTimings is set by WithListenerTimings.
	listenerTimings *ListenerTimings
	// listenerClock is set by WithListenerClock; nil is the wall clock.
	listenerClock func() time.Time
	// restartHandoff makes an unsealed stop a handoff; see WithRestartHandoff.
	restartHandoff bool

	// leadershipLost reports that this process has stopped being this
	// deployment's controller, so no listener may act on what it holds. Nil
	// outside the control plane; see WithLeadershipLost.
	leadershipLost func() bool
	// heartbeatOverrun is handed to every listener; see WithHeartbeatOverrun.
	heartbeatOverrun func()
	// drainTimeout is when every listener starts REPORTING that it is still
	// waiting for its running jobs. It bounds nothing.
	//
	// A POINTER so "never configured" is distinguishable from "configured as
	// zero". Guarding on `> 0` instead made WithDrainTimeout(0) silently select
	// the default — which is the exact substitution checkGrace refuses to make,
	// for the reason it gives: omitting the option already selects the default,
	// so passing zero is an explicit instruction and swallowing it removes the
	// evidence of the mistake.
	drainTimeout *time.Duration
	// runner is handed to every listener, so an assigned lease becomes compute.
	// nil means none is attached and the listeners fail closed.
	runner dispatch.Runner
	// completionStore is shared by listeners but rows are scoped by tier.
	completionStore *state.DB
	// cleanupRetry, when set, paces every listener's cleanup retries. Tests
	// only: the defaults are minutes, and a scenario about a completion that
	// settles on a later attempt would otherwise wait them out for real.
	cleanupRetry *[2]time.Duration

	// onReap, when set, is called with the number of leases each reap pass
	// reclaimed. Tests only, and it exists because a test of what the reaper must
	// NOT reclaim passes trivially against a reaper that was never started.
	onReap func(int)

	// credentialSweeper removes staged runner registrations the ledger has proved
	// dead, or is nil when nothing in this deployment stages one outside its
	// compute. See WithStagedCredentialSweeper.
	credentialSweeper StagedCredentialSweeper
	// onCredentialSweep, when set, is called after each pass with its error.
	// Tests only, for the reason onReap exists.
	onCredentialSweep func(error)

	// converge drives the durable fleet rollout, or is nil when this deployment
	// has no way to reach its nodes.
	//
	// NIL IS A REAL CASE rather than a test convenience: a control plane whose
	// runner is not the node plane — an in-process docker runner on one machine —
	// has nobody to send an upgrade command to, and starting a coordinator that
	// could never dispatch would leave a rollout open forever reporting nothing.
	converge *rollout.Coordinator
	// convergeEvery paces the coordinator. Zero selects the default.
	convergeEvery time.Duration

	// starter begins a rollout when the channel advances, or is nil for a
	// deployment assembled without one — the same nil case converge has.
	starter *rollout.Starter
	// startEvery paces the starter. Zero selects the starter's default.
	startEvery time.Duration

	// rerunEvery and rerunSettle pace the re-run loop; see WithRerunPacing.
	rerunEvery, rerunSettle time.Duration
	// strandedAfterOverride replaces how long a launch that started nothing waits
	// before its job is asked about; zero is strandedAfter. See WithStrandedAfter.
	strandedAfterOverride time.Duration

	// alerts is `server.alerts`, or nil where it names no rule; see WithAlerts.
	alerts *Alerts
	// alertEvaluateEvery, alertDeliverEvery and alertRetryFirst pace the alert loops;
	// see WithAlertPacing. Zero selects each default.
	alertEvaluateEvery, alertDeliverEvery, alertRetryFirst time.Duration
	// alertElapsed is how long a delivery pass has taken since it began, which a failed
	// try's wait is counted after: time.Since where nil, and a fixed span in a test, so a
	// loaded runner's slow pass never moves the instant a retry is due.
	alertElapsed func(began time.Time) time.Duration
}

// ControlPlaneOption configures a Server.
type ControlPlaneOption func(*Server)

// WithReapInterval sets how often abandoned capacity is reclaimed.
//
// Exposed so a test can make the reaper actually fire: the default is slow
// relative to any test, so a reaper/heartbeat test left on it never reaches the
// reaper and proves nothing while passing.
func WithReapInterval(d time.Duration) ControlPlaneOption {
	return func(s *Server) { s.reapEvery = d }
}

// StagedCredentialSweeper removes runner registrations that were staged OUTSIDE
// the compute they were minted for and that nothing else will ever remove.
//
// A CodeBuild build cannot be handed a secret, so its registration lives in
// Parameter Store and outlives the build; a node that dies between staging one
// and settling its lease leaks it. Only the ledger can authorise the delete — the
// lease terminal, and closed longer ago than any build could still be running —
// and only this process holds the ledger, which is why the sweep runs here on the
// reaper's clock rather than on a node.
type StagedCredentialSweeper interface {
	// SweepStagedCredentials runs one pass. An error is reported and the next
	// tick tries again; it never stops the control plane.
	SweepStagedCredentials(ctx context.Context) error
}

// WithStagedCredentialSweeper attaches the sweep. Without it nothing is swept,
// which is right for a deployment with no backend that stages a credential.
func WithStagedCredentialSweeper(s StagedCredentialSweeper) ControlPlaneOption {
	return func(srv *Server) { srv.credentialSweeper = s }
}

// WithAdmissionOrder sets which waiting tier takes the room a finished job
// leaves. See config.AdmissionOrder; empty is fair.
func WithAdmissionOrder(order config.AdmissionOrder) ControlPlaneOption {
	return func(s *Server) { s.order = newAdmissionQueue(order) }
}

// WithNodeRunner attaches the compute every listener launches onto.
//
// Without it the listeners fail closed: they account for capacity and decline
// the work, rather than accepting jobs nothing can run.
func WithNodeRunner(r dispatch.Runner) ControlPlaneOption {
	return func(s *Server) { s.runner = r }
}

// Target is one GitHub organization or repository this control plane serves,
// and the provisioner holding that target's credential.
type Target struct {
	Config      config.GitHubTarget
	Provisioner Provisioner
}

// WithTargets names the targets this control plane serves.
//
// A TIER IS RESOLVED TO ITS TARGET, AND EVERYTHING ABOUT ITS SCALE SET GOES
// THROUGH THAT TARGET'S PROVISIONER: reconciliation, the session, the runner
// registry and the recorded provenance, keyed by the target's GitHub path so a
// record of one can be told apart from another target's under the same state
// directory. A tier naming no target resolves to the only one; with several, a
// tier naming none or naming one not listed here stops Run before any listener
// starts, because a scale set created with the wrong credential is a scale set
// on the wrong owner.
func WithTargets(targets ...Target) ControlPlaneOption {
	return func(s *Server) { s.targets = targets }
}

// targetFor resolves the target a tier belongs to.
//
// With no targets declared every tier goes through the constructor's
// provisioner, which is the single-target assembly every unit test uses.
func (s *Server) targetFor(t *config.Tier) (Target, bool) {
	if len(s.targets) == 0 {
		return Target{Provisioner: s.prov}, true
	}

	if t.Target == "" {
		if len(s.targets) == 1 {
			return s.targets[0], true
		}

		return Target{}, false
	}

	for i := range s.targets {
		if s.targets[i].Config.Name == t.Target {
			return s.targets[i], true
		}
	}

	return Target{}, false
}

// WithCompletionLedger durably preserves authoritative results until nodes accept them.
func WithCompletionLedger(db *state.DB) ControlPlaneOption {
	return func(s *Server) { s.completionStore = db }
}

// WithCleanupRetry sets how soon, and at most how far apart, every
// listener retries a cleanup obligation whose destroy or release failed.
//
// Exposed for the same reason WithReapInterval is: the defaults are sized for a
// node that will not answer sooner for being asked more often, and a test of a
// completion that settles on a LATER attempt proves nothing if the later attempt
// never comes.
func WithCleanupRetry(first, ceiling time.Duration) ControlPlaneOption {
	return func(s *Server) { s.cleanupRetry = &[2]time.Duration{first, ceiling} }
}

// WithDrainTimeout sets when every listener starts REPORTING that its drain is
// running long.
//
// IT IS NOT A DEADLINE. A drain waits for the jobs already running for as long as
// they run, and nothing destroys one on the way out. This is the operator's key —
// server.drain_timeout — reaching the code that honours it; see defaultDrainGrace
// for why the default is the length of a job rather than the length of a
// shutdown.
func WithDrainTimeout(d time.Duration) ControlPlaneOption {
	return func(s *Server) { s.drainTimeout = &d }
}

// WithJobDetailRetention is server.job_detail_retention reaching the loop that
// deletes a job's detail past it.
func WithJobDetailRetention(d time.Duration) ControlPlaneOption {
	return func(s *Server) { s.detailRetention = d }
}

// WithRerunPacing sets how often the re-run loop looks for jobs to decide about,
// and how long after a job's result its run waits, which is also when a run found
// unfinished is read again.
//
// Exposed for WithCleanupRetry's reason: the defaults are minutes, and a scenario
// about a request that settles on a later pass would otherwise wait them out.
func WithRerunPacing(every, settle time.Duration) ControlPlaneOption {
	return func(s *Server) { s.rerunEvery, s.rerunSettle = every, settle }
}

// WithStrandedAfter sets how long after a launch that started nothing its job is
// first asked about.
//
// Exposed for WithRerunPacing's reason: the default is two of GitHub's five-minute
// cancellations and a margin, which a scenario of a stranded job would otherwise
// wait out. Every other condition of a stranded decision still holds.
func WithStrandedAfter(d time.Duration) ControlPlaneOption {
	return func(s *Server) { s.strandedAfterOverride = d }
}

// WithTestResultsRetention is server.test_results_retention and
// server.test_results_max_bytes reaching the loop that deletes test results past them.
func WithTestResultsRetention(d time.Duration, maxBytes int64) ControlPlaneOption {
	return func(s *Server) { s.testRetention, s.testBound = d, maxBytes }
}

// WithHurry gives every listener the channel that ends its drain wait early.
//
// This is the operator's second signal reaching the code that honours it. See
// WithHurrySignal for what a listener does with it.
func WithHurry(c <-chan struct{}) ControlPlaneOption {
	return func(s *Server) { s.hurry = c }
}

// WithForegroundLaunches makes every listener wait for each launch, which only a
// harness wants: a deployment's listener must go on hearing GitHub through a slow launch
// (listener_flight.go), but a replay delivers one event at a time to quiescence so that
// goroutine order cannot decide what a run did, and a listener parked on its poll with
// a launch still out is not quiet.
func WithForegroundLaunches() ControlPlaneOption {
	return func(s *Server) { s.foregroundLaunches = true }
}

// WithListenerTimings has every listener report how long its loop's steps take.
func WithListenerTimings(t *ListenerTimings) ControlPlaneOption {
	return func(s *Server) { s.listenerTimings = t }
}

// WithListenerClock sets every listener's clock, which dates what a listener times
// itself (a kept assignment's turn, the offline watch, a reinstated member's
// recheck and when GitHub last answered). Only a harness steering time sets it; nil
// is the wall clock. The admission order stays on the wall clock either way.
func WithListenerClock(now func() time.Time) ControlPlaneOption {
	return func(s *Server) { s.listenerClock = now }
}

// WithStopHandoff makes every listener hand over to the next control plane, rather
// than drain, when it is stopped while the deployment admits work. See the
// listener's WithRestartHandoff.
func WithStopHandoff() ControlPlaneOption {
	return func(s *Server) { s.restartHandoff = true }
}

// WithLeadershipLost gives every listener the question that decides whether its
// teardown may act on anything at all.
//
// SUPPLIED BY cmd/billet RATHER THAN DERIVED HERE, because the fact belongs to
// the ledger handle: `state.DB.LeadershipLost` latches inside the write
// transaction that was refused, which is before the refusal reaches any listener
// and therefore before any of them starts unwinding. A server that inferred it
// from an error would tell the one listener that saw it and leave its siblings
// tearing down as if nothing had happened.
func WithLeadershipLost(fn func() bool) ControlPlaneOption {
	return func(s *Server) { s.leadershipLost = fn }
}

// WithHeartbeatOverrun tells fn whenever one of the listeners' heartbeat passes
// is still running as its next falls due, while it runs. fn must return at once.
func WithHeartbeatOverrun(fn func()) ControlPlaneOption {
	return func(s *Server) { s.heartbeatOverrun = fn }
}

// OptionsFromConfig is the control-plane configuration implied by billet.yaml.
//
// It lives here rather than in cmd/billet so the whole chain — the YAML key, the
// parse, the control-plane option, and the listener it configures — is one
// package's worth of code and can be tested end to end. Assembling it at the
// call site left the only link that matters, a value reaching a listener,
// spanning two packages with a test on neither side of the join.
func OptionsFromConfig(cfg *config.Config) ([]ControlPlaneOption, error) {
	if cfg == nil {
		return nil, nil
	}

	drain, err := cfg.Server.DrainTimeoutDuration()
	if err != nil {
		return nil, err
	}
	retention, err := cfg.Server.JobDetailRetentionDuration()
	if err != nil {
		return nil, err
	}
	testRetention, err := cfg.Server.TestResultsRetentionDuration()
	if err != nil {
		return nil, err
	}
	testBound, err := cfg.Server.TestResultsBound()
	if err != nil {
		return nil, err
	}

	return []ControlPlaneOption{
		WithDrainTimeout(drain),
		WithAdmissionOrder(cfg.Server.Order()),
		WithJobDetailRetention(retention),
		WithTestResultsRetention(testRetention, int64(testBound)),
	}, nil
}

// Owner is the name this control plane gives GitHub's message queue.
func (s *Server) Owner() string { return s.owner }

// AdvertiseNothing makes every listener advertise zero capacity.
//
// It exists so the whole path — App auth, scale-set reconciliation, session,
// long poll — can be exercised against a REAL organization without accepting a
// job that nothing in this repository can yet launch. Accepting one would strand
// somebody's CI, which is a worse first contact than not connecting at all.
func AdvertiseNothing() ControlPlaneOption {
	return func(s *Server) {
		zero := 0
		s.maxCapacity = &zero
	}
}

// New builds a control plane over a configured tier catalog.
func New(
	a *alloc.Allocator, prov Provisioner, tiers []config.Tier,
	owner string, log *slog.Logger, opts ...ControlPlaneOption,
) *Server {
	if log == nil {
		log = slog.Default()
	}

	s := &Server{
		alloc: a, prov: prov, tiers: tiers, log: log, owner: owner,
		reapEvery: defaultReapInterval,
	}

	for _, opt := range opts {
		opt(s)
	}

	// AFTER THE OPTIONS AND ONCE, because listenerOpts runs on every tier's own
	// goroutine (runTier) and a queue built lazily there is two listeners racing
	// to create it — and, whoever won, two halves of one fleet being fair about
	// different things. Measured by -race on this package's own e2e suite.
	if s.order == nil {
		s.order = newAdmissionQueue(config.AdmissionFair)
	}
	if s.log != nil {
		s.order.log = s.log
	}

	return s
}

// Run reconciles a scale set per tier and listens on all of them until the
// context is done.
//
// Reconciliation happens FIRST and for every tier, before any listener starts.
// Starting listeners as their scale sets appear would mean a tier whose
// reconciliation fails leaves the others running against a budget they are
// quietly splitting with a tier that will never take work — and the operator
// sees a half-configured control plane reported as healthy.
//
// A stop returns nil wherever it lands, startup included, and only a stop does:
// both exits ask state.StoppedBy, so a fault joined to the stop, or a
// cancellation while ctx is still live, is returned.
func (s *Server) Run(ctx context.Context) error {
	if len(s.tiers) == 0 {
		// REPORTED EVEN HERE, and especially here. Removing the LAST tier is the
		// config edit most likely to strand a scale set, and returning first made
		// the one case that guarantees an orphan the one case that never named it.
		// The refusal still stands — a control plane with nothing to listen for is
		// a mistake — but the operator leaves with what they left behind.
		if err := s.judgeUndeclaredScaleSets(ctx, nil); err != nil {
			return err
		}

		return errors.New("server: no tiers configured; there is nothing to listen for")
	}

	// EVERY LOOP THIS STARTS IS JOINED BEFORE IT RETURNS, on every path out:
	// the tiers and the reaper are essential and the first of them to fail
	// stops the others; the keep-alive, the coordinator and the starter run
	// beside them until they have all returned, so a lease is still renewed
	// while a tier stopped by another's failure unwinds.
	group := supervise.New(ctx, s.log)
	defer group.Wait()

	// STARTED BEFORE ANYTHING SLOW, and before the first reap.
	//
	// Recovery renews each adopted lease once as it adopts, but scale-set
	// reconciliation runs between that and the startup reap — a network round
	// trip per tier against GitHub, which can exceed a lease TTL on a bad day.
	// The reaper would then terminalize a lease billet is deliberately holding,
	// and a listener would advertise its capacity while the container ran on.
	if sweeper, ok := s.runner.(Sweeper); ok {
		group.Background("lease keep-alive", sweeper.KeepAlive)
	}

	// THE ROLLOUT IS DRIVEN BY THE CONTROL PLANE, which is what makes
	// `billet rollout start` mean anything. Without this the decision is a durable
	// record nobody acts on: every rollout stays open forever and blocks the next.
	//
	// IT RUNS BESIDE THE LISTENERS AND CANNOT STOP THEM. A pass that fails is
	// logged and retried on the next tick — an upgrade that cannot proceed must
	// never take a scheduler down with it, because a control plane that stopped
	// scheduling to report an upgrade problem has turned a slow rollout into an
	// outage.
	if s.converge != nil {
		group.Background("rollout coordinator", func(ctx context.Context) {
			s.converge.Run(ctx, s.convergeInterval())
		})
	}

	// AND THE STARTER BESIDE IT, under the same rule: a tick that fails is
	// logged and retried, and nothing it does can stop a listener. It is what
	// makes `release.automatic` mean anything — without it the channel could
	// advance forever and no rollout would ever exist to converge.
	if s.starter != nil {
		group.Background("rollout starter", func(ctx context.Context) {
			s.starter.Run(ctx, s.startEvery)
		})
	}

	sets, targets, err := s.reconcile(ctx)
	if err != nil {
		// A STOP DURING STARTUP IS A STOP, asked of the same rule as the listeners'
		// ending below. These errors return before any listener exists, so nothing
		// else would ever classify them, and a stop landing in a GitHub round trip
		// or the startup reap would leave the service manager holding a failed unit.
		if state.StoppedBy(ctx, err) {
			s.log.Info("stopped while reconciling this control plane's scale sets", "detail", err.Error())

			return nil
		}

		return err
	}

	// GITHUB'S QUEUE TIME COMES FROM ITS REST RECORD, after the start, beside
	// the listeners and unable to stop them: it decides nothing.
	group.Background("github queue times", func(ctx context.Context) {
		s.fillQueueTimes(ctx, targets)
	})

	// AND A JOB BILLET ENDED IS RE-RUN WHERE A TIER ASKS, under the same rule: GitHub
	// slow, refusing or gone costs the re-run and never a job waiting to start.
	limits := s.rerunLimits()
	group.Background("disrupted job re-runs", func(ctx context.Context) {
		s.rerunDisrupted(ctx, targets, limits)
	})

	// AND A JOB IS TOLD ABOUT WHERE A RULE ASKS, under the same rule, with one loop
	// per destination, so a destination that hangs delays only its own notices. A
	// destination is delivered to while it is configured, rule or no rule, and what is
	// owed to one no longer configured is given up on once, here, even with no
	// server.alerts left at all.
	group.Background("alert notices of removed destinations", s.settleRemovedDestinations)
	if s.alerts != nil {
		if len(s.alerts.Rules) > 0 {
			group.Background("alert evaluation", func(ctx context.Context) {
				s.evaluateAlerts(ctx, targets)
			})
		}

		for _, name := range slices.Sorted(maps.Keys(s.alerts.Destinations)) {
			sender := s.alerts.Destinations[name].Sender
			group.Background("alert delivery to "+name, func(ctx context.Context) {
				s.deliverAlerts(ctx, name, sender)
			})
		}
	}

	// AND A JOB'S DETAIL IS DELETED PAST ITS RETENTION, under the same rule.
	group.Background("job detail retention", s.retireJobDetail)
	group.Background("test results retention", s.retireTestResults)
	group.Background("usage numbering", s.numberUsage)

	// Cancelled together. One listener failing takes the others down rather than
	// leaving a control plane that is advertising for some tiers and silent for
	// others — a state whose only symptom is jobs queueing forever on the tiers
	// nobody is listening to.
	//
	// SO ONLY WHAT THE DEPLOYMENT MUST STOP FOR REACHES HERE. A poll that fails
	// past the client's retries is one target's broker, not the deployment, and
	// the listener reopens its session with backoff and says so on every attempt
	// (WithSessionReopen) rather than stopping every tier of every target (#207).
	// A lost controller claim, a session response billet cannot act on, and a
	// misconfigured listener still return, and still stop everything.
	group.Essential(func(ctx context.Context) error {
		s.reapPeriodically(ctx)

		return nil
	})

	for i := range s.tiers {
		t := &s.tiers[i]

		group.Essential(func(ctx context.Context) error {
			return s.runTier(ctx, t, sets[t.Label], targets[t.Label].Provisioner)
		})
	}

	// A cancelled context is how this stops on purpose, so it is not an error to
	// report — but a listener that failed for its own reason is, even if the
	// cancellation it triggered arrived at the others first. And a context still
	// live is never a stop: every tier returning a cancellation while nobody
	// asked this process to stop is a failure, and reporting it as a clean stop
	// would leave the service manager nothing to restart.
	if errs := group.Wait(); !allStopped(ctx, errs) {
		return errors.Join(errs...)
	}

	return nil
}

// allStopped reports whether every error a tier ended with is nothing but ctx
// ending.
//
// EACH ON ITS OWN, never their join. The walk behind state.StoppedBy has a
// budget for the whole tree it is given, and a deployment with enough tiers
// would exhaust it on a join of nothing but cancellations: a clean stop read as
// a could-not-tell, and the process would exit 1 for it.
func allStopped(ctx context.Context, errs []error) bool {
	for _, err := range errs {
		if !state.StoppedBy(ctx, err) {
			return false
		}
	}

	return true
}

// reconcile resolves every tier to its target, reports scale sets no tier
// declares any more, makes each tier's scale set exist and records it, and
// reclaims the capacity a hard kill left escrowed: everything Run does before a
// listener starts.
func (s *Server) reconcile(ctx context.Context) (map[string]*ScaleSet, map[string]Target, error) {
	sets := make(map[string]*ScaleSet, len(s.tiers))

	// EVERY TIER RESOLVES TO ITS TARGET BEFORE ANYTHING IS RECONCILED, and the
	// per-target policy is re-applied here: a trusted tier under a repository
	// target is refused at load, and this is the same rule at the layer that
	// would otherwise create its scale set with the wrong credential. The
	// catalogue alloc.New was given may never have gone through Parse.
	targets := make(map[string]Target, len(s.tiers))
	declared := make(map[string]map[scaleSetKey]struct{}, len(s.targets))

	for i := range s.tiers {
		t := &s.tiers[i]

		target, ok := s.targetFor(t)
		if !ok {
			return nil, nil, fmt.Errorf("server: tier %s names target %q, which this control plane does not "+
				"serve; every tier belongs to exactly one declared target", t.Label, t.Target)
		}

		if len(s.targets) > 0 {
			if errs := config.TierTargetPolicyErrors("tier "+t.Label, *t, target.Config); len(errs) > 0 {
				return nil, nil, fmt.Errorf("server: refuse tier %s: %w", t.Label, errors.Join(errs...))
			}
		}

		targets[t.Label] = target

		path := target.Config.Path()
		if declared[path] == nil {
			declared[path] = make(map[scaleSetKey]struct{})
		}

		key := scaleSetKey{group: groupOrDefault(t.RunnerGroup), label: t.ScaleSetName()}
		if _, dup := declared[path][key]; dup {
			return nil, nil, fmt.Errorf("server: tier %s answers to %q on %s, which another tier already "+
				"does; two tiers on one scale set would each take the other's jobs", t.Label, key.label, path)
		}

		declared[path][key] = struct{}{}
	}

	if err := s.judgeUndeclaredScaleSets(ctx, declared); err != nil {
		return nil, nil, err
	}

	for i := range s.tiers {
		t := &s.tiers[i]
		prov := targets[t.Label].Provisioner

		if t.Trust == config.WorkloadTrusted {
			validator, ok := prov.(trustedRunnerGroupValidator)
			if !ok {
				return nil, nil, fmt.Errorf("server: tier %s is trusted, but its provisioner cannot verify runner-group policy", t.Label)
			}
			if err := validator.ValidateTrustedRunnerGroup(ctx, t.RunnerGroup, t.Workflows); err != nil {
				return nil, nil, fmt.Errorf("server: refuse trusted tier %s: %w", t.Label, err)
			}
		}

		set, err := prov.EnsureScaleSet(ctx, t.ScaleSetName(), t.RunnerGroup, []string{t.ScaleSetName()})
		if err != nil {
			return nil, nil, fmt.Errorf("server: reconcile scale set for tier %s: %w", t.Label, err)
		}

		if set == nil {
			return nil, nil, fmt.Errorf("server: no scale set for tier %s and no error explaining why", t.Label)
		}

		// AN UNTRUSTED POOL A CONTAINER MAY SERVE is asked about at startup, for
		// the group the scale set is in, and REPORTED, not refused: the refusal is
		// the plane's, before every registration (ADR-034). A config that carried
		// such a tier before this check existed started, and every docker node
		// refused its jobs; an automatic upgrade must not turn that into a control
		// plane that does not start.
		if config.SharesHostKernel(*t) {
			validator, ok := prov.(privatePoolValidator)

			var err error
			if !ok {
				err = errors.New("its provisioner cannot verify that GitHub keeps public repositories out")
			} else {
				err = validator.ValidatePrivatePool(ctx, t.RunnerGroup, set.ID)
			}

			if err != nil {
				s.log.Error("an untrusted docker tier's pool is not proved private, so no container will be "+
					"started for it until it is", "tier", t.Label, "error", err)
			}
		}

		sets[t.Label] = set

		if s.completionStore != nil && len(s.targets) > 0 {
			rec := state.ScaleSetRecord{
				Target: targets[t.Label].Config.Path(), RunnerGroup: set.Group, Label: t.ScaleSetName(), ID: set.ID,
			}
			if err := s.completionStore.RecordScaleSet(ctx, rec); err != nil {
				return nil, nil, fmt.Errorf("server: record scale set for tier %s: %w", t.Label, err)
			}
		}

		s.log.Info("scale set ready", "tier", t.Label, "runs_on", t.ScaleSetName(),
			"scale_set", set.ID, "group", set.Group,
			"target", targets[t.Label].Config.Path())
	}

	// Reaped ONCE before anything is escrowed, and then on a timer.
	//
	// A hard kill leaves escrowed leases in SQLite with no process behind them.
	// Nothing else ever removes those: every restart counts them against headroom,
	// so a host that was SIGKILLed while holding capacity comes back advertising
	// less, and eventually advertises nothing at all. The failure is permanent and
	// silent, which is the worst pair.
	//
	// The startup pass is what makes a restart recover rather than accumulate. The
	// timer is for a lease whose holder dies mid-run.
	if n, err := s.alloc.Reap(ctx); err != nil {
		return nil, nil, fmt.Errorf("server: reclaim abandoned capacity: %w", err)
	} else if n > 0 {
		s.log.Info("reclaimed capacity from leases with no live holder", "leases", n)
	}

	return sets, targets, nil
}

// sessionRetry is how long to wait between attempts at a session another one is
// holding.
//
// A PACE, NOT A LIMIT. What is being waited for is GitHub expiring a session an
// abandoned control plane left behind, and asking more often does not make that
// happen sooner; but asking less often opens it later, by up to the whole pace
// after GitHub let it go, and after a promotion every tier waits here. Ten
// seconds is at most ten seconds of that, for about nine more requests a tier
// across the 60 to 92 seconds measured (2026-09-04), and a session opened is
// one request whatever the pace.
//
// A VAR SO A TEST CAN DRIVE THE RETRY WITHOUT WAITING, which is the same seam
// every other pace in this repository uses.
var sessionRetryFor = 10 * time.Second

// ErrSessionHeld means a message session for this scale set is already
// outstanding, held by a control plane that did not close it.
//
// A SENTINEL BECAUSE THE ANSWER IS TO WAIT, NOT TO FAIL. Every other reason a
// session cannot open is a reason to report and stop; this one resolves by
// itself when GitHub expires the abandoned session, and it is the ordinary state
// after any restart that was not graceful.
var ErrSessionHeld = errors.New("server: this scale set already has an active message " +
	"session, held by a control plane that did not close it")

// ErrSessionUnusable means GitHub opened a message session that cannot be polled:
// no message queue URL, or no token for it. The provisioner has closed it.
//
// A SENTINEL BECAUSE THE ANSWER IS TO OPEN ANOTHER, SOON. GitHub's broker handed
// these out within the 03:00 UTC hour on 2026-11-08, 23, 24, 26 and 27, every
// one failing its first poll within a second, and a fresh open is what got a
// usable one. Accepted, each went through the poll recovery's backoff, which
// doubles to five minutes, and kept one tier out for 30.8 minutes (#943).
var ErrSessionUnusable = errors.New("server: GitHub opened a message session that cannot be polled")

// sessionUnusableRetryMax caps the wait between opens while GitHub hands out
// sessions that cannot be polled. The wait starts at sessionRetryFor and doubles:
// a broken answer comes back within a second, so asking again costs one open and
// one close, and the next usable session is at most this long after GitHub's.
//
// A VAR SO A TEST CAN DRIVE THE RETRY WITHOUT WAITING.
var sessionUnusableRetryMax = time.Minute

// unusableRetryFor is the wait before the next open after n unusable sessions in
// a row.
func unusableRetryFor(n int) time.Duration {
	delay := sessionRetryFor
	for i := 1; i < n && delay < sessionUnusableRetryMax; i++ {
		delay *= 2
	}

	return min(delay, sessionUnusableRetryMax)
}

// poolLaunchBatchFor is how many pool members a tier starts at once: as many as a
// Firecracker node launches together when that is the tier's only backend, and
// one otherwise, because the other nodes still take one command at a time and a
// launch queued behind another runs out its command timeout waiting.
func poolLaunchBatchFor(t *config.Tier) int {
	providers := t.AcceptableProviders()
	if len(providers) == 1 && providers[0] == config.ProviderFirecracker {
		return poolLaunchBatch
	}

	return 1
}

// runTier runs one listener for the tier, which opens its session on the tier's target.
//
// THE LISTENER OPENS IT, after its cleanup loop starts (#783): opened here, every completion a
// restart restored waited for GitHub to give up the stopped control plane's session before any
// of them was destroyed, a held VM past its bound included.
func (s *Server) runTier(ctx context.Context, t *config.Tier, set *ScaleSet, prov Provisioner) error {
	// The LISTENER closes the session, not this function. Closing has to happen
	// before the escrow is released, and splitting the two across functions is
	// what put them in the wrong order: Go runs Run's defer first, so the escrow
	// went back while the advertisement was still live.

	// A PROVIDER THAT CANNOT READ GITHUB'S RECORD OF A RUN hands the listener no
	// evidence, and every default-branch completion is could-not-tell.
	var evidence RunEvidence
	if reader, ok := prov.(RunEvidence); ok {
		evidence = reader
	}
	opts := append(s.listenerOpts(prov), WithCachePublication(t.EffectiveCache(), evidence),
		WithSessionReopen(func(ctx context.Context) (Session, error) {
			return s.openSession(ctx, t, set, prov)
		}),
		WithPoolLaunchBatch(poolLaunchBatchFor(t)), WithHoldOnFailure(t.HoldDuration()))
	if !s.foregroundLaunches {
		opts = append(opts, WithBackgroundLaunches())
	}
	if target, ok := s.targetFor(t); ok {
		opts = append(opts, WithGitHubTarget(target.Config.Path()))
	}

	if set != nil {
		opts = append(opts, WithScaleSetID(set.ID))
	}

	return NewListener(s.alloc, t.Label, nil, opts...).Run(ctx)
}

// openSession takes this tier's message session, waiting out one an abandoned
// control plane left behind.
//
// A SESSION IS SINGLE-HOLDER AND GITHUB DOES NOT LET A SUCCESSOR DISPLACE ONE.
// Measured against a real organization rather than assumed: opening a second
// session for a scale set whose first was abandoned answers `409 Conflict ...
// already has an active session for owner`. So the recovery path a restart
// depends on is not "take over", it is "wait for the abandoned one to expire".
//
// RETURNING THE ERROR WAS WRONG, AND IT WAS THE WHOLE BEHAVIOUR BEFORE THIS. A
// control plane killed and restarted — which is every upgrade, every crash, every
// `systemctl restart` — met that 409 and FAILED TO START, taking the tier's
// listener down with it. Nothing said why, and the fix from the outside looked
// like "wait a while and try again", which is exactly what this does instead.
//
// A JOB IS NOT LOST WHILE THIS WAITS. GitHub queues a job for 24 hours when no
// runner is available, and compute already running is held by its node and
// re-adopted; what the wait costs is scheduling latency, which is the tradeoff
// ADR-001 already accepts by choosing recovery in minutes over HA. Measured on
// eight runs, 2026-09-04: the abandoned session was still refused at 60 seconds
// every time and open at 91 or 92, and the message it was holding
// unacknowledged came back to the successor each time. A
// measurement rather than a promise, which is why this is a loop and not a
// sleep, and why nothing here assumes the redelivery.
func (s *Server) openSession(ctx context.Context, t *config.Tier, set *ScaleSet, prov Provisioner) (Session, error) {
	began := time.Now()
	unusable := 0

	for attempt := 1; ; attempt++ {
		// BEFORE EVERY ATTEMPT, because a listener's recovery waits here too, and
		// a process that is no longer the controller opens nothing.
		if s.leadershipLost != nil && s.leadershipLost() {
			return nil, fmt.Errorf("server: open session for tier %s: %w", t.Label, state.ErrLeadershipLost)
		}

		session, err := prov.Session(ctx, set.ID, s.owner)
		if err == nil {
			// SAID WHEN IT OPENS, and how long GitHub held it: after a promotion
			// this is the one part of the failover billet does not own, and the
			// rehearsal measures it from this line.
			s.log.Info("opened this tier's message session", "tier", t.Label, "runs_on", t.ScaleSetName(),
				"attempts", attempt, "waited", time.Since(began).Round(time.Millisecond))

			return session, nil
		}

		wait := sessionRetryFor

		switch {
		case errors.Is(err, ErrSessionUnusable):
			unusable++
			wait = unusableRetryFor(unusable)

			s.log.Error("GitHub opened a message session for this tier that cannot be polled, "+
				"so GitHub is not assigning it work; it was closed and another is opened "+
				"shortly. Queued jobs are not lost while this waits",
				"tier", t.Label, "runs_on", t.ScaleSetName(), "attempt", attempt, "retry-in", wait,
				"error", err)
		case errors.Is(err, ErrSessionHeld):
			s.log.Warn("this scale set still has the message session an earlier control "+
				"plane left behind, so this one cannot open its own yet; waiting for GitHub "+
				"to expire it. Queued jobs are not lost while this waits",
				"tier", t.Label, "runs_on", t.ScaleSetName(), "attempt", attempt, "retry-in", wait)
		default:
			return nil, fmt.Errorf("server: open session for tier %s: %w", t.Label, err)
		}

		// A TIMER RATHER THAN time.After, WHICH THIS REPOSITORY BANS. `time.After`
		// holds its timer until it fires whatever else the select does, so a control
		// plane shut down while waiting keeps one alive for the rest of the pace. It
		// is a small leak here and the rule is not worth a local exception.
		timer := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// listenerOpts is what every listener this control plane starts is configured
// with, given the provisioner of the tier's target — the registry a listener
// removes registrations through is that target's, not a deployment-wide one.
//
// Factored out of runTier so a test can assert that a control-plane option
// actually reaches a listener. Asserting on the option alone passes while the
// value never leaves the config file, which is the whole failure worth catching
// here.
func (s *Server) listenerOpts(prov Provisioner) []Option {
	opts := []Option{WithLogger(s.log)}
	if s.maxCapacity != nil {
		opts = append(opts, WithMaxCapacity(*s.maxCapacity))
	}

	// ALWAYS, and shared: fairness between tiers is a property of the set of
	// listeners, so a control plane that handed some of them a queue and not
	// others would be fair about part of its fleet.
	opts = append(opts, WithAdmissionQueue(s.order))

	if s.listenerTimings != nil {
		opts = append(opts, WithTimings(s.listenerTimings))
	}

	if s.listenerClock != nil {
		opts = append(opts, WithClock(s.listenerClock))
	}

	if s.runner != nil {
		opts = append(opts, WithRunner(s.runner))
	}
	if prov != nil {
		opts = append(opts, WithRunnerRegistry(prov))
	}
	if s.completionStore != nil {
		opts = append(opts, WithCompletionStore(s.completionStore))
	}

	if s.cleanupRetry != nil {
		opts = append(opts, WithCleanupRetryPacing(s.cleanupRetry[0], s.cleanupRetry[1]))
	}

	// FORWARDED WHENEVER IT WAS SET, including a zero or negative one. Filtering
	// those out here would hide them from the listener's own validation and leave
	// Run using a default nobody asked for; passing them through means configError
	// refuses to start, which is what every other budget does.
	if s.hurry != nil {
		opts = append(opts, WithHurrySignal(s.hurry))
	}
	if s.restartHandoff {
		opts = append(opts, WithRestartHandoff())
	}

	if s.leadershipLost != nil {
		opts = append(opts, WithLeadershipLostCheck(s.leadershipLost))
	}

	if s.heartbeatOverrun != nil {
		opts = append(opts, WithHeartbeatOverrunReport(s.heartbeatOverrun))
	}

	if s.drainTimeout != nil {
		opts = append(opts, WithDrainGrace(*s.drainTimeout))
	}

	return opts
}

// reapPeriodically reclaims capacity from leases whose holder stopped
// heartbeating, until the context is done.
//
// It is deliberately a WARNING and not a failure: a reap that cannot run leaves
// capacity stranded, which is bad, but stopping the control plane over it strands
// all of the capacity rather than some.
func (s *Server) reapPeriodically(ctx context.Context) {
	ticker := time.NewTicker(s.reapEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := s.alloc.Reap(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}

				s.log.Warn("could not reclaim abandoned capacity", "error", err)

				continue
			}

			if n > 0 {
				s.log.Info("reclaimed capacity from leases with no live holder", "leases", n)
			}

			// SWEPT AFTER REAPING, IN THAT ORDER. The reap is what terminalizes the
			// lease of a holder that died, so a container that was legitimate a
			// moment ago becomes an orphan during this very tick. Sweeping first
			// would consistently miss exactly the case the pair exists for.
			s.sweep(ctx)

			// AND THE STAGED CREDENTIALS, LAST. Reaping is what terminalizes the
			// lease of a holder that died, and the sweep acts only on leases closed
			// for longer than a build can run, so ordering buys nothing today; it
			// is placed after the compute sweep so a tick that is slow to reach it
			// delays litter rather than capacity.
			s.sweepStagedCredentials(ctx)

			if s.onReap != nil {
				s.onReap(n)
			}
		}
	}
}

// sweepStagedCredentials runs one pass of the credential sweep, if there is one.
//
// A FENCED CONTROL PLANE SWEEPS NOTHING. Deleting a parameter is an act on the
// world in this deployment's name, and once the ledger has refused this process
// as its controller the successor performs it — the same rule the listeners'
// teardown follows.
//
// WHAT THIS CHECK CANNOT DO IS FENCE A DELETE THAT IS ALREADY IN FLIGHT, and that
// is accepted rather than closed, because the delete cannot diverge from what the
// successor would do. The flag latches only when a write transaction meets the
// successor's epoch, and a pass writes only when it records itself — so a
// controller replaced mid-pass may delete a few names before it finds out. Each
// of those names passed two proofs that no controller can read differently: the
// lease is TERMINAL, which has no successor phase and no writer, and closed longer
// ago than the service window by the ledger's clock AND the parameter's own AWS
// write time. The successor reaches the same verdict on the same row and the
// delete is idempotent. Holding the single writer open across an AWS call to make
// the delete a fenced write would buy nothing and put network latency inside the
// ledger's one writer slot, which is the thing every read-only-on-View rule in
// this repository exists to keep out of it.
func (s *Server) sweepStagedCredentials(ctx context.Context) {
	if s.credentialSweeper == nil {
		return
	}

	if s.leadershipLost != nil && s.leadershipLost() {
		return
	}

	err := s.credentialSweeper.SweepStagedCredentials(ctx)
	if err != nil && ctx.Err() == nil {
		s.log.Warn("could not sweep staged runner registrations; the next tick tries again",
			"error", err)
	}

	if s.onCredentialSweep != nil {
		s.onCredentialSweep(err)
	}
}

// sweep asks the runner to destroy compute no lease is holding, if it can.
//
// Failures are logged rather than returned: this runs on a timer beside the
// reaper, and taking the control plane down because one container would not die
// would convert a bounded over-commitment into a total outage. The next tick
// tries again, which is the whole point of doing this on a timer.
func (s *Server) sweep(ctx context.Context) {
	sweeper, ok := s.runner.(Sweeper)
	if !ok {
		// SAID OUT LOUD, once per tick's worth of surprise. A runner that cannot
		// enumerate its compute has no orphan protection at all: after a reap frees
		// capacity, whatever was running under that lease stays running while
		// replacement work is admitted against the same vCPU. That is a real
		// degradation and it must not be inferable only from a missing log line.
		s.warnNoSweeper.Do(func() {
			s.log.Warn("the attached runner cannot enumerate its compute, so billet " +
				"cannot detect or remove instances whose lease is gone; a crash or a " +
				"failed cleanup will over-commit this host until it is restarted")
		})

		return
	}

	// TENDED BEFORE SWEEPING. Tend is what keeps a held lease alive and what
	// takes an adopted container out of custody when it finishes; sweeping first
	// would judge those instances against a lease set Tend was about to change.
	if err := sweeper.Tend(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}

		s.log.Warn("could not advance compute the runner is holding capacity for", "error", err)
	}

	if err := sweeper.Sweep(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}

		s.log.Warn("could not remove compute that no lease is holding", "error", err)
	}
}

// defaultReapInterval is how often abandoned capacity is reclaimed. Frequent
// enough that a crashed holder does not strand capacity for long, rare enough
// that it is not a meaningful load on the one authoritative writer.
const defaultReapInterval = 30 * time.Second

// WithRolloutCoordinator gives the control plane the driver for a fleet rollout.
//
// OPTIONAL, because a deployment whose runner is not the node plane has nobody to
// dispatch an upgrade to — and a coordinator that could never dispatch would hold
// a rollout open forever reporting nothing.
func WithRolloutCoordinator(c *rollout.Coordinator, every time.Duration) ControlPlaneOption {
	return func(s *Server) {
		s.converge = c
		s.convergeEvery = every
	}
}

// WithRolloutStarter gives the control plane the driver that begins a rollout
// when the deployment's channel advances.
//
// OPTIONAL FOR THE REASON THE COORDINATOR IS: a deployment whose runner is not
// the node plane has nobody to converge, so it has nothing to start either.
func WithRolloutStarter(s *rollout.Starter, every time.Duration) ControlPlaneOption {
	return func(srv *Server) {
		srv.starter = s
		srv.startEvery = every
	}
}

// defaultConvergeEvery is how often the rollout coordinator looks.
//
// SLOW ON PURPOSE. Every transition it makes is driven by an observation the
// ledger already holds — a host's reported release, its liveness — and none of
// them becomes true faster for being asked about more often. What it costs to ask
// is a read on the query-only pool; what it costs to ask constantly is that read
// competing with scheduling for the life of the deployment.
const defaultConvergeEvery = 30 * time.Second

func (s *Server) convergeInterval() time.Duration {
	if s.convergeEvery > 0 {
		return s.convergeEvery
	}

	return defaultConvergeEvery
}
