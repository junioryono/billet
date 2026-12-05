// Package browserctl is the control plane's browser session controller (#1022): it
// carries each application's browser session from its placed compute to a running
// browser and back, recording in the ledger only what a node's answer proves.
//
// A SESSION IS ENDED ONLY BY ITS COMPUTE'S PROOF. A release asked (by its application,
// a timeout, its application's removal, or a start that never proved itself) stops its
// compute, and the session ends in the transaction that records the compute gone. Time
// asks; it never destroys.
//
// It runs on a loop of its own, apart from the workspace controller's, so a session's
// start and release never wait behind a workspace's command, and carries each host's
// sessions on a worker of its own, so one host that does not answer holds up only its
// own. It is built only by internal/app.
package browserctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// ErrNotConfigured is a session asked of a control plane whose server.browsers is
// absent.
var ErrNotConfigured = errors.New("browserctl: this control plane runs no browser sessions " +
	"(server.browsers is not configured)")

// ErrNoGolden is a session asked while no browser golden of a configured image is
// published.
var ErrNoGolden = errors.New("browserctl: no published browser golden is of an image " +
	"server.browsers.golden_images names, within its max_vcpu and max_memory")

// controllerName is who the controller's own release requests name.
const controllerName = "billet browser session controller"

// Requests is the request side: a session started or released, each recorded in the
// ledger for the controller to carry out. It needs no node wire, so the edge holds one
// of its own.
type Requests struct {
	alloc *alloc.Allocator
	cfg   *config.BrowsersConfig
	now   func() time.Time
	// kick wakes the controller at once, so a start is not left for the next tick.
	kick chan struct{}
	// profiles carries a context's profiles (#1023), nil where none are kept.
	profiles Profiles
}

// Option configures Requests and a Controller.
type Option func(*options)

type options struct {
	now              func() time.Time
	every            time.Duration
	findEvery, grace time.Duration
	kick             chan struct{}
	profiles         Profiles
	deny             []string
}

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithInterval sets how often the controller passes when nothing wakes it.
func WithInterval(every time.Duration) Option { return func(o *options) { o.every = every } }

// WithAbsence sets how often a running session's host is asked whether its VMM exists,
// and the grace two absences must span to prove it gone.
func WithAbsence(every, grace time.Duration) Option {
	return func(o *options) { o.findEvery, o.grace = every, grace }
}

// WithKick is the channel that wakes the controller, shared by every Requests and the
// Controller one control plane builds, so a start recorded through the edge's wakes
// the loop.
func WithKick(kick chan struct{}) Option { return func(o *options) { o.kick = kick } }

// WithDeny is the operator's deny list (server.workspaces.network.egress.deny), which every
// session's start carries and its node refuses it, as it does every workspace (#1469).
func WithDeny(deny []string) Option { return func(o *options) { o.deny = slices.Clone(deny) } }

func resolve(opts []Option) options {
	o := options{now: time.Now, every: 2 * time.Second, findEvery: 30 * time.Second, grace: 2 * time.Minute}
	for _, opt := range opts {
		opt(&o)
	}

	if o.kick == nil {
		o.kick = make(chan struct{}, 1)
	}

	return o
}

// NewRequests is the request side alone, over the ledger. cfg nil refuses every start
// with ErrNotConfigured and still releases.
func NewRequests(a *alloc.Allocator, cfg *config.BrowsersConfig, opts ...Option) (*Requests, error) {
	if a == nil {
		return nil, errors.New("browserctl: requests need the ledger")
	}

	o := resolve(opts)

	return &Requests{alloc: a, cfg: cfg, now: o.now, kick: o.kick, profiles: o.profiles}, nil
}

// Configured reports whether this control plane starts sessions.
func (r *Requests) Configured() bool { return r.cfg != nil }

// StartRequest asks for an application's session.
type StartRequest struct {
	ApplicationID string
	// KeyID is the key that asked, which a stream to the session is held to.
	KeyID       string
	Interactive bool
	// Identity is the identity the session's browser chooses, one JSON object of
	// guestbrowser.Identity's chosen fields; nil is DefaultIdentity. The guest's own
	// fields are learned from the guest, never offered.
	Identity []byte
	// IdleTimeout and Lifetime are what the request asks; zero is server.browsers'
	// default, and more than its maximum is refused.
	IdleTimeout, Lifetime time.Duration
	// ContextID is the context the session starts from (#1023), empty for a fresh
	// profile; such a session takes its context's identity, and Identity is nil. Persist
	// saves the context when the session is released, which makes the session its one
	// writer.
	ContextID string
	Persist   bool
}

// DefaultIdentity is the identity a session that names none starts with: a desktop
// browser in English, at UTC.
func DefaultIdentity() guestbrowser.Identity {
	return guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1, Device: guestbrowser.DeviceDesktop, Mode: guestbrowser.ModeHeadful,
		Rendering: guestbrowser.RenderingSoftware,
	}
}

// Start records a session for the controller to start: its identity checked as its
// engine will read it, its timeouts within server.browsers', from the newest browser
// golden of a configured image. A quota's refusal is the *application.Exceeded the
// ledger answered.
func (r *Requests) Start(ctx context.Context, req StartRequest) (browser.Session, error) {
	if r.cfg == nil {
		return browser.Session{}, ErrNotConfigured
	}

	t := r.cfg.Timeouts()

	// AN INTERACTIVE SESSION'S IDLE TIMEOUT IS ITS OWN: a person signing in is slower than
	// a program, and its viewer keeps it in use.
	defIdle, maxIdle := t.IdleFor(req.Interactive)

	idle, lifetime := req.IdleTimeout, req.Lifetime
	if idle == 0 {
		idle = defIdle
	}

	if lifetime == 0 {
		lifetime = t.Lifetime
	}

	// THE CONFIGURATION'S FLOOR, for what a request asks too: less would end a session
	// before its start could be proved, and spend its application's rate for nothing.
	switch {
	case idle < config.MinBrowserTimeout || idle > maxIdle:
		ceiling := "server.browsers.max_idle_timeout"
		if req.Interactive {
			ceiling = "server.browsers.max_interactive_idle_timeout"
		}

		return browser.Session{}, fmt.Errorf("%w: an idle timeout of %s is outside %s to %s, %s",
			alloc.ErrBrowserRefused, idle, config.MinBrowserTimeout, maxIdle, ceiling)
	case lifetime < config.MinBrowserTimeout || lifetime > t.MaxLifetime:
		return browser.Session{}, fmt.Errorf("%w: a lifetime of %s is outside %s to %s, "+
			"server.browsers.max_lifetime", alloc.ErrBrowserRefused, lifetime, config.MinBrowserTimeout,
			t.MaxLifetime)
	}

	if req.Persist && req.ContextID == "" {
		return browser.Session{}, fmt.Errorf("%w: a session persists only a context it names", alloc.ErrBrowserRefused)
	}

	if req.ContextID != "" {
		return r.contextStart(ctx, req, idle, lifetime, t.Start)
	}

	asked, err := askedIdentity(req.Identity)
	if err != nil {
		return browser.Session{}, err
	}

	goldens, err := r.browserGoldens(ctx)
	if err != nil {
		return browser.Session{}, err
	}

	// THE NEWEST GOLDEN THAT CAN BE PLACED: one just published may not yet have a host's
	// fingerprint, or may be on a store no host that runs sessions shares, while an older
	// one can start now.
	var (
		s     browser.Session
		tried []error
	)

	for i, golden := range goldens {
		// EPHEMERAL SESSIONS LEARN (#1022): nothing kept pins the guest's own fields, so the
		// engine reads them from its page and answers them, labelled as the guest's report.
		s, _, err = r.alloc.CreateBrowserSession(ctx, alloc.BrowserSessionRequest{
			ApplicationID: req.ApplicationID, KeyID: req.KeyID, Interactive: req.Interactive, GoldenID: golden,
			Asked: asked, Learn: true, IdleTimeout: idle, Lifetime: lifetime, StartWithin: t.Start,
		})
		if err == nil && i > 0 {
			slog.Default().Info("a browser session starts from an older golden, since no host can restore a newer "+
				"one yet", "session", s.ID, "golden", golden, "newest", goldens[0])
		}

		if !errors.Is(err, alloc.ErrNoCapacity) {
			break
		}

		tried = append(tried, err)
	}

	// EVERY GOLDEN TRIED IS SAID: a refusal of an older one after a newer one found no
	// room answers both.
	if err != nil {
		if !errors.Is(err, alloc.ErrNoCapacity) && len(tried) > 0 {
			err = errors.Join(append(tried, err)...)
		} else if len(tried) > 1 {
			err = errors.Join(tried...)
		}

		return browser.Session{}, err
	}

	r.wake()

	return s, nil
}

// askedIdentity is the identity a session's start sends, as its engine reads a learning
// start's: the caller's choices, its defaults filled, and none of the guest's fields.
func askedIdentity(raw []byte) (string, error) {
	id := DefaultIdentity()

	if raw != nil {
		decoded, err := guestbrowser.DecodeChosenIdentity(raw)
		if err != nil {
			if gerr, ok := errors.AsType[*guestbrowser.Error](err); ok && gerr.Field != "" {
				return "", fmt.Errorf("%w: the identity's %s is not one a browser can be given",
					alloc.ErrBrowserRefused, gerr.Field)
			}

			return "", fmt.Errorf("%w: the identity is not one JSON object of a browser's chosen fields",
				alloc.ErrBrowserRefused)
		}

		id = decoded
	}

	encoded, err := json.Marshal(id.Chosen())
	if err != nil {
		return "", fmt.Errorf("browserctl: encode the identity: %w", err)
	}

	return string(encoded), nil
}

// browserGoldens is every published browser golden of an image server.browsers still
// names, newest first.
func (r *Requests) browserGoldens(ctx context.Context) ([]string, error) {
	goldens, err := r.alloc.PublishedGoldens(ctx)
	if err != nil {
		return nil, err
	}

	// AN IMAGE STILL NAMED, AT A SHAPE STILL ALLOWED: a golden built before its limits
	// were lowered starts no new session.
	goldens = slices.DeleteFunc(goldens, func(g workspace.Golden) bool {
		return g.Kind != workspace.GoldenBrowser || !r.cfg.AllowsGoldenImage(g.Image) ||
			r.cfg.FitsGoldenShape(g.VCPU, g.Memory) != nil
	})

	if len(goldens) == 0 {
		return nil, ErrNoGolden
	}

	slices.SortStableFunc(goldens, func(a, b workspace.Golden) int {
		return strings.Compare(b.PublishedAt, a.PublishedAt)
	})

	ids := make([]string, 0, len(goldens))
	for i := range goldens {
		ids = append(ids, goldens[i].ID)
	}

	return ids, nil
}

// Release records that a session's release was asked, and wakes the controller to
// carry it out. It ends nothing itself.
func (r *Requests) Release(ctx context.Context, id string, reason browser.ReleaseReason, by string) error {
	if err := r.alloc.RequestBrowserRelease(ctx, id, reason, by); err != nil {
		return err
	}

	r.wake()

	return nil
}

// Session reads one session.
func (r *Requests) Session(ctx context.Context, id string) (browser.Session, error) {
	return r.alloc.BrowserSession(ctx, id)
}

// BuildGolden records a browser golden's build of image, for the workspace controller's
// golden pipeline to carry out: an image server.browsers names, at a shape within it.
func (r *Requests) BuildGolden(ctx context.Context, image string, vcpu int, memory config.ByteSize,
	by string,
) (workspace.Golden, error) {
	if r.cfg == nil {
		return workspace.Golden{}, ErrNotConfigured
	}

	if !r.cfg.AllowsGoldenImage(image) {
		return workspace.Golden{}, fmt.Errorf("%w: image %q is not in server.browsers.golden_images",
			alloc.ErrWorkspaceRefused, image)
	}

	if err := r.cfg.FitsGoldenShape(vcpu, memory); err != nil {
		return workspace.Golden{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	g, _, err := r.alloc.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Kind: workspace.GoldenBrowser, Image: image, VCPU: vcpu, Memory: memory, RequestedBy: by,
	})

	return g, err
}

func (r *Requests) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Controller carries every open session one step at a time.
type Controller struct {
	*Requests

	computes *workspacectl.Computes

	wire  workspacectl.Wire
	log   *slog.Logger
	every time.Duration
	// deny is the operator's deny list every session's start carries (#1469).
	deny []string

	// mu guards busy and failures. busy is the hosts whose worker is still carrying
	// what a pass gave it, which a later pass leaves to it rather than waiting on it;
	// failures is what workers met since the last Wait.
	mu       sync.Mutex
	busy     map[string]bool
	failures []error
	workers  sync.WaitGroup
	// swept is when the last sweep of contexts' objects began, and sweeping whether one
	// runs, under mu.
	swept    time.Time
	sweeping bool
	// busySessions is the context sessions whose own worker is still carrying a step.
	busySessions map[string]bool
}

// New builds the controller. cfg nil is a control plane that starts no session: every
// start is refused with ErrNotConfigured, and the controller still settles what an
// earlier configuration left, since a session's compute is released only on proof.
func New(a *alloc.Allocator, wire workspacectl.Wire, cfg *config.BrowsersConfig, log *slog.Logger,
	opts ...Option,
) (*Controller, error) {
	if a == nil || wire == nil {
		return nil, errors.New("browserctl: a controller needs the ledger and the node wire")
	}

	if log == nil {
		log = slog.Default()
	}

	o := resolve(opts)

	computes, err := workspacectl.NewComputes(a, wire, log, o.now, o.findEvery, o.grace)
	if err != nil {
		return nil, err
	}

	return &Controller{
		Requests: &Requests{alloc: a, cfg: cfg, now: o.now, kick: o.kick, profiles: o.profiles},
		computes: computes, wire: wire, log: log, every: o.every, deny: o.deny, busy: map[string]bool{},
		busySessions: map[string]bool{},
	}, nil
}

// Run passes until ctx ends, on its interval and whenever a request wakes it, and waits
// for its workers before it returns. A step that fails is logged and asked again on a
// later pass: every step is asked again until what it waits on is proved.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.every)
	defer ticker.Stop()

	defer func() {
		// WHAT THE WORKERS MET WAS LOGGED AS THEY MET IT; this only waits for them.
		if err := c.Wait(); err != nil {
			c.log.Debug("the browser session workers ended", "error", err)
		}
	}()

	for {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a browser session pass could not read what is open; the next one carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.kick:
		}
	}
}

// Pass reads every open session and hands each host's to a worker of its own, which
// carries them one step further; it waits for none of them. A host whose worker is still
// carrying an earlier pass's is left to it, so a host that answers slowly, or not at all,
// holds up only its own sessions, and never another host's start, release or timeout. It
// answers what it could not read; what a worker meets is logged and kept for Wait.
func (c *Controller) Pass(ctx context.Context) error {
	sessions, err := c.alloc.OpenBrowserSessions(ctx)
	if err != nil {
		return err
	}

	byNode := map[string][]sessionAndCompute{}
	open := make(map[string]bool, len(sessions))

	var errs []error

	for i := range sessions {
		s := sessions[i]

		cmp, err := c.alloc.WorkspaceCompute(ctx, s.ComputeID)
		if err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", s.ID, err))

			continue
		}

		open[cmp.ID] = true

		// A CONTEXT'S SESSION ON A WORKER OF ITS OWN, started here and never behind its host's:
		// its push and its save each move up to a whole profile and are held to its save's
		// bound, which no other session's step, and no busy host, may spend.
		if s.ContextID != "" {
			c.startSessionWorker(ctx, cmp.Node, s.ID, cmp.ID)

			continue
		}

		byNode[cmp.Node] = append(byNode[cmp.Node], sessionAndCompute{s, cmp})
	}

	c.computes.Forget(open)

	nodes := make([]string, 0, len(byNode))
	for node := range byNode {
		nodes = append(nodes, node)
	}

	slices.Sort(nodes)

	for _, node := range nodes {
		c.mu.Lock()
		if c.busy[node] {
			c.mu.Unlock()

			continue
		}

		c.busy[node] = true
		c.mu.Unlock()

		c.workers.Add(1)

		go c.work(ctx, node, byNode[node])
	}

	c.startSweep(ctx)

	// KEEP-ALIVES FIRE AFTER THE OPEN SESSIONS ARE HANDED OUT (#1032): a slot's session is
	// carried from the next pass, on a worker of its own as any context's session is.
	if err := c.fireKeepAlives(ctx); err != nil && ctx.Err() == nil {
		c.log.Warn("a browser context keep-alive pass did not finish; the next one carries on", "error", err)
	}

	return errors.Join(errs...)
}

// startSweep starts a sweep of contexts' objects on a worker of its own, at most one at a
// time and once every sweepEvery, so a store that answers slowly holds up no session.
func (c *Controller) startSweep(ctx context.Context) {
	if c.profiles == nil {
		return
	}

	c.mu.Lock()
	if c.sweeping || c.now().Sub(c.swept) < sweepEvery {
		c.mu.Unlock()

		return
	}

	c.sweeping, c.swept = true, c.now()
	c.mu.Unlock()

	c.workers.Add(1)

	go func() {
		defer c.workers.Done()

		if err := c.sweep(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a sweep of browser contexts' objects did not finish; a later one carries on", "error", err)
		}

		c.mu.Lock()
		c.sweeping = false
		c.mu.Unlock()
	}()
}

// work carries one host's sessions one step each, and frees the host for the next pass.
func (c *Controller) work(ctx context.Context, node string, work []sessionAndCompute) {
	defer c.workers.Done()

	var errs []error

	for i := range work {
		w := &work[i]

		if err := c.freshStep(ctx, w.s.ID, w.cmp.ID); err != nil && ctx.Err() == nil {
			c.log.Warn("a browser session's step did not finish; a later pass asks again", "session", w.s.ID,
				"node", node, "error", err)

			errs = append(errs, fmt.Errorf("session %s: %w", w.s.ID, err))
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.busy, node)

	// THE NEWEST ONLY: each was logged as it was met, and a host that stays down meets
	// one every pass for as long as the controller lives.
	c.failures = append(c.failures, errs...)
	if over := len(c.failures) - maxFailures; over > 0 {
		c.failures = slices.Delete(c.failures, 0, over)
	}
}

// startSessionWorker carries one session a step on a worker of its own, unless one still
// carries it, which a later pass leaves to it.
func (c *Controller) startSessionWorker(ctx context.Context, node, session, compute string) {
	c.mu.Lock()
	if c.busySessions[session] {
		c.mu.Unlock()

		return
	}

	c.busySessions[session] = true
	c.mu.Unlock()

	c.workers.Add(1)

	go func() {
		defer c.workers.Done()

		err := c.freshStep(ctx, session, compute)
		if err != nil && ctx.Err() == nil {
			c.log.Warn("a browser session's step did not finish; a later pass asks again", "session", session,
				"node", node, "error", err)
		}

		c.mu.Lock()
		defer c.mu.Unlock()

		delete(c.busySessions, session)

		if err != nil && ctx.Err() == nil {
			c.failures = append(c.failures, fmt.Errorf("session %s: %w", session, err))
			if over := len(c.failures) - maxFailures; over > 0 {
				c.failures = slices.Delete(c.failures, 0, over)
			}
		}
	}()
}

// maxFailures bounds what workers met that Wait answers.
const maxFailures = 64

// freshStep carries one session a step from what the ledger holds now, never from the
// pass's reading of it: a worker behind a slow host reaches a session minutes after it
// was read, and activity recorded meanwhile must keep an active session from being
// judged idle.
func (c *Controller) freshStep(ctx context.Context, session, compute string) error {
	s, err := c.alloc.BrowserSession(ctx, session)
	if err != nil {
		return err
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, compute)
	if err != nil {
		return err
	}

	return c.session(ctx, s, cmp)
}

// Wait waits for every worker a pass started, and answers what they met since the last
// Wait.
func (c *Controller) Wait() error {
	c.workers.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()

	errs := c.failures
	c.failures = nil

	return errors.Join(errs...)
}

type sessionAndCompute struct {
	s   browser.Session
	cmp workspace.Compute
}

// session carries one session one step: a due timeout or its application's removal
// asks for its release, a release asked stops its compute, a placed compute is started,
// and a running one is asked after.
func (c *Controller) session(ctx context.Context, s browser.Session, cmp workspace.Compute) error {
	// ITS COMPUTE'S PROOF ENDED IT, in the transaction that recorded the proof.
	if !cmp.Phase.Charged() {
		return nil
	}

	s, err := c.askForRelease(ctx, s, cmp)
	if err != nil {
		return err
	}

	if s.Request == browser.RequestRelease {
		// A PERSISTING SESSION SAVES FIRST (#1023), within its bound: only a settled save,
		// READY or failed, lets its compute stop, and its bound keeps a save that never
		// settles from holding the compute's capacity.
		if done, err := c.saved(ctx, s, cmp); err != nil || !done {
			return err
		}

		return c.computes.Stop(ctx, cmp)
	}

	switch cmp.Phase {
	case workspace.PhasePlaced, workspace.PhaseLaunching:
		return c.start(ctx, s, cmp)
	case workspace.PhaseRunning:
		if gone, err := c.computes.Presence(ctx, cmp); err != nil || gone {
			return err
		}

		// A START WHOSE COMPUTE WAS RECORDED RUNNING AND WHOSE SESSION WAS NOT: its node
		// answers the same start again with what it answered first.
		if s.State == browser.StateStarting {
			return c.answeredAgain(ctx, s, cmp)
		}

		// A KEEP-ALIVE'S SESSION IS PROBED, THEN RELEASED (#1032), by nobody but billet.
		if s.KeepAliveRun != "" {
			return c.keepAliveStep(ctx, s, cmp)
		}
	case workspace.PhaseStopping:
		return c.computes.Stop(ctx, cmp)
	}

	return nil
}

// askForRelease records the release a due timeout, its application's removal or its site's
// leaving server.browsers.sites asks for, and answers the session as it now is.
func (c *Controller) askForRelease(ctx context.Context, s browser.Session, cmp workspace.Compute,
) (browser.Session, error) {
	if s.Request == browser.RequestRelease {
		return s, nil
	}

	reason, due := s.Due(c.now())

	// A SESSION NOT YET RECORDED RUNNING, AT A SITE THE CONFIGURATION NO LONGER OFFERS, is released
	// at once, whatever its compute's phase: its start is never delivered there, nor asked again,
	// so no profile is pushed to that host, and a start already taken ends on its VMM's proof
	// rather than at its start_timeout. One recorded running runs on until something else
	// releases it.
	if !due && s.State == browser.StateStarting && !c.cfg.OffersSite(cmp.Site) {
		reason, due = browser.ReleaseSiteNotOffered, true
	}

	if !due {
		app, err := c.alloc.Application(ctx, s.ApplicationID)

		switch {
		case errors.Is(err, alloc.ErrApplicationNotFound):
			reason, due = browser.ReleaseApplicationRemoved, true
		case err != nil:
			return s, err
		case !app.Stands():
			reason, due = browser.ReleaseApplicationRemoved, true
		}
	}

	if !due {
		return s, nil
	}

	c.log.Info("a browser session's release is asked", "session", s.ID, "reason", reason)

	if err := c.alloc.RequestBrowserRelease(ctx, s.ID, reason, controllerName); err != nil {
		return s, err
	}

	return c.alloc.BrowserSession(ctx, s.ID)
}

// start asks the session's host to restore its golden and start its browser, and
// records what the answer proves.
func (c *Controller) start(ctx context.Context, s browser.Session, cmp workspace.Compute) error {
	// A HOST WHOSE PROCESS COULD NOT TAKE THE START IS ASKED NOTHING FOR IT (launchWire): no golden
	// fetched and no profile pushed to a node that would never be handed the start, which waits
	// for its start_timeout (#1469). A host not reached now is the start's own to find out.
	if target, ok := c.wire.WorkspaceTargetOf(cmp.Node); ok && target.Wire < launchWireOf(s) {
		return fmt.Errorf("session %s's host %s runs node wire %d, and its start needs %d", s.ID, cmp.Node,
			target.Wire, launchWireOf(s))
	}

	g, err := c.alloc.Golden(ctx, s.GoldenID)
	if err != nil {
		return err
	}

	// A FETCH ONLY FOR A START NOT YET HANDED TO ITS HOST, OF A GOLDEN ITS STORE SHARES,
	// as a workspace's start asks it.
	if cmp.Phase == workspace.PhasePlaced && g.Shared {
		if ready, err := c.computes.EnsureGolden(ctx, cmp.Node, g); err != nil || !ready {
			return err
		}
	}

	// A CONTEXT'S PROFILE IS ON ITS NODE, VERIFIED, BEFORE EVERY ASKING OF ITS START
	// (#1023): a node that holds none answers its start without asking its backend.
	profile, err := c.profileOf(ctx, s, cmp)
	if err != nil {
		return err
	}

	res, started, err := c.computes.StartAt(ctx, cmp, nodeapi.CommandBrowserLaunch, c.launchBody(s, g, profile),
		launchWireOf(s))
	if err != nil || !started {
		return err
	}

	return c.markStarted(ctx, s, res)
}

// startRecordTries bounds the records of a start a session moving under it refuses.
const startRecordTries = 4

// launchBody is a session's start: the same bytes every time it is asked, its profile
// the READY version it started from; but for the deny list, which is the configuration's
// now. A start asked again after the list changed ends its fork, never recorded running,
// and restores it under the list configured now (#1469).
func (c *Controller) launchBody(s browser.Session, g workspace.Golden, profile *nodeapi.BrowserProfile,
) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{
		Image: g.Image, VCPU: g.VCPU, Memory: g.Memory, Snapshot: g.Snapshot, Golden: workspacectl.GoldenEvidence(g),
		Browser: &nodeapi.BrowserStart{Session: s.ID, Identity: s.Asked, Learn: s.Learn, Profile: profile},
		// A FULL WORKSPACE'S EGRESS AND THE OPERATOR'S DENY LIST (#1469), which only a process at
		// VersionBrowserPublic applies, so none is sent below it (launchWire).
		Network: &nodeapi.WorkspaceNetwork{Public: true, Deny: slices.Clone(c.deny)},
	}
}

// answeredAgain asks a running compute's node for the start it already took, which it
// answers with its first answer, and records it.
func (c *Controller) answeredAgain(ctx context.Context, s browser.Session, cmp workspace.Compute) error {
	// ASKED OF A PROCESS THAT COULD TAKE IT ALONE, as a start is: no profile pushed to one that
	// would never be handed it (#1469).
	if target, ok := c.wire.WorkspaceTargetOf(cmp.Node); ok && target.Wire < launchWireOf(s) {
		return fmt.Errorf("session %s's host %s runs node wire %d, and its start needs %d", s.ID, cmp.Node,
			target.Wire, launchWireOf(s))
	}

	g, err := c.alloc.Golden(ctx, s.GoldenID)
	if err != nil {
		return err
	}

	// ITS PROFILE AGAIN, for a process that must start its browser anew.
	profile, err := c.profileOf(ctx, s, cmp)
	if err != nil {
		return err
	}

	body := c.launchBody(s, g, profile)
	body.Compute, body.Provider = cmp.ID, cmp.Provider

	// THE PROCESS THAT RUNS THE HOST NOW IS ASKED, whichever took the start: a node
	// answers a start it took with its first answer, and one a replaced process took by
	// what its engine runs (#1022).
	res, _, err := c.computes.Ask(ctx, cmp.Node, nodeapi.CommandBrowserLaunch, body,
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: launchWireOf(s)})
	if err != nil || !res.OK {
		return workspacectl.ResultErr(res, err)
	}

	return c.markStarted(ctx, s, res.Workspace)
}

// markStarted records what a start's answer carries of the browser it started.
func (c *Controller) markStarted(ctx context.Context, s browser.Session, res *nodeapi.WorkspaceResult) error {
	// AN ANSWER THAT SAYS NOTHING OF ITS BROWSER IS NO START: the session stays starting,
	// charged, and is asked again.
	if res == nil || res.Browser == nil || res.Browser.Launch == "" || res.Browser.Product == "" ||
		res.Browser.Identity == "" {
		return fmt.Errorf("the start of session %s answered started and said nothing of its browser", s.ID)
	}

	b := res.Browser

	started := alloc.BrowserStarted{Launch: b.Launch, Product: b.Product, Identity: b.Identity,
		RestoreMillis: b.RestoreMillis, StartMillis: b.StartMillis}

	// THE SESSION AS IT IS NOW, read again each time a release moved it: the start it
	// proved is recorded all the same, and the release carried out after it.
	for range startRecordTries {
		current, err := c.alloc.BrowserSession(ctx, s.ID)
		if err != nil {
			return err
		}

		err = c.alloc.MarkBrowserStarted(ctx, s.ID, current.Epoch, started)
		if !errors.Is(err, alloc.ErrFenced) {
			return err
		}
	}

	return fmt.Errorf("the start of session %s could not be recorded; the session moved each time", s.ID)
}
