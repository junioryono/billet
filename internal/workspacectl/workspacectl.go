// Package workspacectl is the control plane's workspace and golden controller
// (ADR-017, #509): the requests an owner or an operator makes, and the reconciler
// that carries each out over the node wire and records in the ledger only what a
// node's answer proves.
//
// NOTHING HERE STOPS A WORKSPACE ON ITS OWN. A suspend, a resume and a deletion are
// carried out only for an explicit request the ledger holds; idle time produces a
// warning and a recommendation, never an action. And capacity a workspace holds
// comes back only on a proof its compute is gone (alloc.MarkComputeGone).
package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// Wire is the node wire as the controller uses it.
type Wire interface {
	WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool)
	WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
		fence nodeplane.WorkspaceDispatch) (nodeapi.CommandResult, string, error)
}

// The plane is the wire; this fails the build if it stops being one.
var _ Wire = (*nodeplane.Plane)(nil)

// Notifier tells a workspace's owner it has been idle. Best effort: a warning that
// cannot be delivered is logged, and its record in the ledger stands.
type Notifier interface {
	NotifyIdle(ctx context.Context, idle alloc.IdleWorkspace, since, now time.Time) error
}

// WriteAccess proves a workspace's owner may write to its repository, through the
// workspaces App of the target the repository belongs to (ADR-017, #512). The App
// alone entitles no one: an installation covering a repository says nothing about
// who may use it, so a workspace is created, and forked, only on GitHub's word that
// its owner may write.
type WriteAccess interface {
	// ResolveRepository names a repository by GitHub's id, read by its owner/name:
	// what a golden is built for, and what every workspace restored from it is
	// compared with. It proves nothing about anyone's access.
	ResolveRepository(ctx context.Context, repository string) (int64, error)
	// ProveNewOwner resolves the owner's login, the organisation and the repository
	// to GitHub's ids, once, and proves by those ids that the owner may write. A
	// refusal and could-not-tell are both errors.
	ProveNewOwner(ctx context.Context, owner, organisation, repository string) (alloc.ProvedOwner, error)
	// ProveOwner proves, by the ids recorded when the workspace was created, that
	// its owner may still write to its repository, named as it was then.
	ProveOwner(ctx context.Context, repository string, owner alloc.ProvedOwner) error
	// Mint proves, by the ids the workspace recorded, that its owner may still write,
	// and mints its repository token for that one repository (#1001). GitHub's refusal
	// is github.ErrNoWriteAccess, ErrNotCovered or ErrOutsideTarget; a grant other than
	// the one asked is github.ErrScopeMismatch; anything else is could-not-tell.
	Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error)
	// Revoke ends a repository token at GitHub.
	Revoke(ctx context.Context, tok github.RepositoryToken) error
}

// ErrNoWriteProof is a create or a fork asked of a controller that can prove
// nothing about who may write: no target's workspaces App serves workspaces.
var ErrNoWriteProof = errors.New("workspacectl: nothing here can prove a workspace's owner may write to its " +
	"repository: no target has a workspaces_app")

// ErrNotProved is a create, a fork or a resume refused because its owner was not
// proved able to write: GitHub's refusal, or GitHub not answering, which the error
// it wraps tells apart. Either way nothing was recorded.
var ErrNotProved = errors.New("workspacectl: the owner was not proved able to write to the repository")

// ErrNotConfigured is a request to a control plane whose server.workspaces is absent.
var ErrNotConfigured = errors.New("workspacectl: this control plane runs no workspaces " +
	"(server.workspaces is not configured)")

// Requests is the request side of the controller: the creates, forks and explicit
// requests an owner or an operator makes, each recorded in the ledger for the
// reconciler to carry out. It needs no node wire, so the edge holds one of its own,
// built before scheduling starts (#517).
type Requests struct {
	alloc *alloc.Allocator
	cfg   *config.WorkspacesConfig
	// access proves an owner may write before a create, a fork or a resume; nil
	// refuses all three.
	access WriteAccess
}

// NewRequests is the request side alone, over the ledger, configured by the same
// options a Controller takes (only those that touch requests have any effect), so
// what steers a harness's controller steers the edge's requests too.
func NewRequests(a *alloc.Allocator, cfg *config.WorkspacesConfig, opts ...Option) (*Requests, error) {
	if a == nil {
		return nil, errors.New("workspacectl: requests need the ledger")
	}

	c := &Controller{Requests: &Requests{alloc: a, cfg: cfg}}
	for _, opt := range opts {
		opt(c)
	}

	return c.Requests, nil
}

// Controller is the workspace and golden controller.
type Controller struct {
	*Requests

	wire       Wire
	deployment string
	log        *slog.Logger
	now        func() time.Time
	notify     Notifier
	every      time.Duration
	sweepEvery time.Duration
	lastSweep  time.Time

	// findEvery is how often a running compute's host is asked whether its instance
	// exists, and absenceGrace how far apart two absences must be to prove it gone.
	// absentSince and lastFind are this process's observations, kept only in memory:
	// a restarted controller starts each run again, which delays a proof and never
	// makes one.
	findEvery    time.Duration
	absenceGrace time.Duration
	absentSince  map[string]time.Time
	lastFind     map[string]time.Time

	// previewOrigin is each preview port's URL, nil when the edge serves no previews.
	previewOrigin func(port uint16, workspace string) string

	// secrets opens each workspace's secrets, nil for a controller that delivers none.
	secrets SecretSets

	// tokens is every workspace compute's repository tokens, by compute id, and
	// revoking the tokens whose revocation GitHub did not confirm (tokens.go). Only the
	// pass reads or writes them, and passes are serial.
	tokens   map[string]*computeTokens
	revoking []pendingRevocation
	// renewNext is where the next pass's renewals begin, so a pass that ran out of time
	// leaves none to wait behind the same ones again.
	renewNext int
	// startMints is the wall-clock time this pass has spent minting starts' tokens, and
	// revokesLeft how many revocations it may still ask: each is the pass's whole
	// allowance, so neither a backlog of starts nor two sweeps of the queue take the time
	// a running guest's renewal needs.
	startMints  time.Duration
	renewSpent  time.Duration
	revokesLeft int
}

// Option configures a Controller.
type Option func(*Controller)

// WithNotifier delivers idle warnings.
func WithNotifier(n Notifier) Option { return func(c *Controller) { c.notify = n } }

// WithWriteAccess is what proves an owner may write before a workspace is created
// or forked. Without it both are refused.
func WithWriteAccess(w WriteAccess) Option { return func(c *Controller) { c.access = w } }

// WithPreviewOrigins names each preview port's URL as a browser opens it, the edge's own
// spelling (config.EdgeConfig.PreviewOrigin), which a workspace's guest is told. Without
// it the guest is told none.
func WithPreviewOrigins(origin func(port uint16, workspace string) string) Option {
	return func(c *Controller) { c.previewOrigin = origin }
}

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(c *Controller) { c.now = now } }

// WithAbsence sets how often a running compute's host is asked whether its instance
// exists, and the grace two absences must span to prove it gone.
func WithAbsence(every, grace time.Duration) Option {
	return func(c *Controller) { c.findEvery, c.absenceGrace = every, grace }
}

// WithInterval sets how often the reconciler passes, and how often the reclaim sweep
// runs inside a pass.
func WithInterval(pass, sweep time.Duration) Option {
	return func(c *Controller) { c.every, c.sweepEvery = pass, sweep }
}

// New builds the controller. cfg nil is a control plane that runs no workspaces:
// every request is refused with ErrNotConfigured, and the reconciler still settles
// what an earlier configuration left, because a charged compute is released only
// on proof.
func New(a *alloc.Allocator, wire Wire, cfg *config.WorkspacesConfig, deployment string, log *slog.Logger,
	opts ...Option,
) (*Controller, error) {
	if a == nil || wire == nil {
		return nil, errors.New("workspacectl: a controller needs the ledger and the node wire")
	}

	if strings.TrimSpace(deployment) == "" {
		return nil, errors.New("workspacectl: a controller needs the deployment identity a golden's evidence names")
	}

	if log == nil {
		log = slog.Default()
	}

	c := &Controller{
		Requests: &Requests{alloc: a, cfg: cfg}, wire: wire, deployment: deployment, log: log, now: time.Now,
		every: 5 * time.Second, sweepEvery: 10 * time.Minute,
		findEvery: 30 * time.Second, absenceGrace: 2 * time.Minute,
		absentSince: map[string]time.Time{}, lastFind: map[string]time.Time{},
		tokens: map[string]*computeTokens{},
	}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// CreateRequest asks for a workspace.
type CreateRequest struct {
	Owner, Organisation, Repository, Name, GoldenID, By string
	// OwnerID, when positive, is GitHub's id for the person asking, as their
	// sign-in proved it: the owner's login must resolve to it, or the create is
	// refused, so a login renamed and taken by somebody else gives nobody a
	// workspace of another's (#517).
	OwnerID int64

	// Network is the egress list and preview ports the workspace asks for, which the
	// configured server.workspaces.network must cover; nil is the configured one.
	Network *workspace.Network
}

// configuredNetwork is server.workspaces.network as a workspace's: the most any
// workspace may reach, now.
func (c *Requests) configuredNetwork() (workspace.Network, error) {
	// A CONTROLLER WITH NO CONFIGURATION ONLY SETTLES WHAT IS OUTSTANDING, and starts
	// nothing.
	if c.cfg == nil {
		return workspace.Network{}, ErrNotConfigured
	}

	if c.cfg.Network == nil || c.cfg.Network.Egress == nil {
		return workspace.Network{}, errors.New("server.workspaces.network names no egress list, and a " +
			"workspace's egress is always one")
	}

	return workspace.Network{Allow: c.cfg.Network.Egress.Allow, PreviewPorts: c.cfg.Network.PreviewPorts}, nil
}

// withinConfigured refuses a recorded network wider than the configured one is now: a
// narrowed configuration reaches every VMM started after it, a fork's included, never
// only the workspaces created after it.
func (c *Requests) withinConfigured(raw string) (workspace.Network, error) {
	recorded, err := workspace.ParseNetwork(raw)
	if err != nil {
		return workspace.Network{}, err
	}

	configured, err := c.configuredNetwork()
	if err != nil {
		return workspace.Network{}, err
	}

	if err := recorded.Within(configured); err != nil {
		return workspace.Network{}, fmt.Errorf("its recorded network is wider than server.workspaces.network now: "+
			"%w", err)
	}

	return recorded, nil
}

// resolveNetwork is the network a workspace is recorded with: the configured one when
// the request names none, and the request's only when the configured one covers it.
func (c *Requests) resolveNetwork(requested *workspace.Network) (workspace.Network, error) {
	configured, err := c.configuredNetwork()
	if err != nil {
		return workspace.Network{}, err
	}

	if requested == nil {
		return configured, nil
	}

	if err := requested.Check(); err != nil {
		return workspace.Network{}, err
	}

	if err := requested.Within(configured); err != nil {
		return workspace.Network{}, err
	}

	return *requested, nil
}

// ErrNoGolden is a create that names no golden, of a repository with none
// published.
var ErrNoGolden = errors.New("workspacectl: no golden of the repository is published")

// ErrNotTheOwner is a create whose owner's login GitHub resolves to somebody other
// than the person who asked.
var ErrNotTheOwner = errors.New("workspacectl: the owner's login names another GitHub user than the one asking")

// Create records a workspace from a published golden, its first compute placed and
// charged. The reconciler starts it.
func (c *Requests) Create(ctx context.Context, req CreateRequest) (workspace.Workspace, error) {
	if c.cfg == nil {
		return workspace.Workspace{}, ErrNotConfigured
	}

	if c.access == nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	// THE SHAPE FIRST, so a request GitHub could not name is refused before GitHub is
	// asked about it, and so is a network the configuration does not allow.
	if err := workspace.CheckOwner(req.Owner, req.Organisation, req.Repository); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	network, err := c.resolveNetwork(req.Network)
	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	// BEFORE THE LEDGER IS TOUCHED, because a proof asks GitHub and a write
	// transaction holds the single writer slot; and every refusal, could-not-tell
	// included, records nothing.
	proved, err := c.access.ProveNewOwner(ctx, req.Owner, req.Organisation, req.Repository)
	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w: %s may not be given a workspace of %s: %w",
			alloc.ErrWorkspaceRefused, ErrNotProved, req.Owner, req.Repository, err)
	}

	if req.OwnerID > 0 && proved.User != req.OwnerID {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNotTheOwner)
	}

	// THE GOLDEN IS CHOSEN, OR THE ONE NAMED IS READ, ONLY ONCE THE OWNER IS PROVED,
	// and only among the proved repository's: what goldens another repository has
	// is told to nobody, whatever id a request names.
	if req.GoldenID == "" {
		golden, err := c.newestGolden(ctx, req.Repository, proved.Repository)
		if err != nil {
			return workspace.Workspace{}, err
		}
		req.GoldenID = golden
	} else if err := c.ownGolden(ctx, req.GoldenID, req.Repository, proved.Repository); err != nil {
		return workspace.Workspace{}, err
	}

	ws, _, err := c.alloc.CreateWorkspace(ctx, alloc.CreateRequest{
		Owner: req.Owner, Organisation: req.Organisation, OwnerID: proved.User, OrganisationID: proved.Organisation,
		Repository: req.Repository, RepositoryID: proved.Repository, Name: req.Name, GoldenID: req.GoldenID,
		CreatedBy: req.By, MaxPerOwner: c.cfg.MaxPerOwner, Network: network,
	})

	return ws, err
}

// Fork records a fork of a running workspace for the same owner, on branch (empty
// is billet/<name>).
func (c *Requests) Fork(ctx context.Context, sourceID, name, branch, by string) (workspace.Workspace, error) {
	if c.cfg == nil {
		return workspace.Workspace{}, ErrNotConfigured
	}

	if c.access == nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	source, err := c.alloc.Workspace(ctx, sourceID)
	if err != nil {
		return workspace.Workspace{}, err
	}

	// A FORK REACHES WHAT ITS SOURCE DOES, and only while the configuration still allows
	// it: refused before GitHub is asked.
	if _, err := c.withinConfigured(source.Network); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: a fork of %s: %w", alloc.ErrWorkspaceRefused, source.ID, err)
	}

	proved := alloc.ProvedOwner{User: source.OwnerID, Organisation: source.OrganisationID,
		Repository: source.RepositoryID}

	if proved.User <= 0 || proved.Organisation <= 0 || proved.Repository <= 0 {
		return workspace.Workspace{}, fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids, so "+
			"nothing can prove they may still write to %s", alloc.ErrWorkspaceRefused, source.ID, source.Repository)
	}

	// A FORK IS A NEW WORKSPACE, so its owner is proved again, by the ids the
	// source recorded; the fork's transaction refuses a source that is not theirs.
	if err := c.access.ProveOwner(ctx, source.Repository, proved); err != nil {
		return workspace.Workspace{}, fmt.Errorf("%w: %w: %s may not be given a fork of %s: %w",
			alloc.ErrWorkspaceRefused, ErrNotProved, source.Owner, source.ID, err)
	}

	ws, _, _, err := c.alloc.ForkWorkspace(ctx, sourceID, name, branch, by, c.cfg.MaxPerOwner, proved)

	return ws, err
}

// newestGolden is the most recently published golden built for repository, by
// GitHub's id for it.
func (c *Requests) newestGolden(ctx context.Context, repository string, repositoryID int64) (string, error) {
	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return "", err
	}

	var (
		newest string
		at     time.Time
	)

	for i := range published {
		g := &published[i]
		if g.RepositoryID != repositoryID || !strings.EqualFold(g.Scope, repository) {
			continue
		}

		when, err := time.Parse(time.RFC3339Nano, g.PublishedAt)
		if err != nil {
			// The ledger wrote it, so one that does not read is the ledger's fault,
			// and skipping it could choose an older golden or say there is none.
			return "", fmt.Errorf("workspacectl: golden %s's publication time %q: %w", g.ID, g.PublishedAt, err)
		}

		if newest == "" || when.After(at) {
			newest, at = g.ID, when
		}
	}

	if newest == "" {
		return "", fmt.Errorf("%w: %w: %s", alloc.ErrWorkspaceRefused, ErrNoGolden, repository)
	}

	return newest, nil
}

// ownGolden says a golden a request names is a published golden of repository,
// by GitHub's id for it. One that does not exist, is another repository's, or is
// not published is refused in the same words, which name nothing of it.
func (c *Requests) ownGolden(ctx context.Context, id, repository string, repositoryID int64) error {
	g, err := c.alloc.Golden(ctx, id)
	switch {
	case errors.Is(err, alloc.ErrGoldenNotFound):
	case err != nil:
		return err
	case g.RepositoryID == repositoryID && strings.EqualFold(g.Scope, repository) &&
		g.State == workspace.GoldenPublished:
		return nil
	}

	return fmt.Errorf("%w: %w: golden %s is not a published golden of %s", alloc.ErrWorkspaceRefused, ErrNoGolden,
		id, repository)
}

// Request records an explicit request that names a workspace.
func (c *Requests) Request(ctx context.Context, id string, req workspace.Request, by string) error {
	return c.alloc.RequestWorkspace(ctx, id, req, by)
}

// Resume records a resume of a suspended workspace once its owner is proved, by the
// ids it recorded, still able to write: a resume mints the guest a fresh repository
// token, so it grants access again, as a create does (#517). A workspace from
// before the ids were recorded cannot be proved, and an operator resumes it.
func (c *Requests) Resume(ctx context.Context, id, by string) error {
	if c.cfg == nil {
		return ErrNotConfigured
	}

	if c.access == nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	ws, err := c.alloc.Workspace(ctx, id)
	if err != nil {
		return err
	}

	if err := c.ProveOwner(ctx, ws, "resume"); err != nil {
		return err
	}

	return c.alloc.RequestWorkspace(ctx, id, workspace.RequestResume, by)
}

// ProveOwner proves ws's owner, by the ids it recorded, still able to write to its
// repository, before what is done to it: a resume, or a terminal in it (#511), which
// is write access to its checkout. Nothing proves an owner whose ids were never
// recorded, or a control plane with no workspaces App to ask; ErrNotProved is GitHub's
// refusal, and any other error could-not-tell.
func (c *Requests) ProveOwner(ctx context.Context, ws workspace.Workspace, what string) error {
	if c.access == nil {
		return fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	proved := alloc.ProvedOwner{User: ws.OwnerID, Organisation: ws.OrganisationID, Repository: ws.RepositoryID}
	if proved.User <= 0 || proved.Organisation <= 0 || proved.Repository <= 0 {
		return fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids; an operator may %s it",
			alloc.ErrWorkspaceRefused, ws.ID, what)
	}

	if err := c.access.ProveOwner(ctx, ws.Repository, proved); err != nil {
		return fmt.Errorf("%w: %w: %s may not %s %s: %w", alloc.ErrWorkspaceRefused, ErrNotProved, ws.Owner, what,
			ws.ID, err)
	}

	return nil
}

// Configured says this control plane runs workspaces.
func (c *Requests) Configured() bool { return c.cfg != nil }

// BuildGolden records a golden build of an allowed image within the configured
// shape, its builder placed and charged. The reconciler builds it.
func (c *Controller) BuildGolden(ctx context.Context, req alloc.GoldenBuildRequest) (workspace.Golden, error) {
	if c.cfg == nil {
		return workspace.Golden{}, ErrNotConfigured
	}

	if !c.cfg.AllowsGoldenImage(req.Image) {
		return workspace.Golden{}, fmt.Errorf("%w: image %q is not in server.workspaces.golden_images",
			alloc.ErrWorkspaceRefused, req.Image)
	}

	if err := c.cfg.FitsGoldenShape(req.VCPU, req.Memory); err != nil {
		return workspace.Golden{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	// THE GOLDEN'S REPOSITORY BY ITS ID, read before the ledger is touched: every
	// workspace restored from it is compared with this, never with a name.
	if c.access == nil {
		return workspace.Golden{}, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	id, err := c.access.ResolveRepository(ctx, req.Scope)
	if err != nil {
		return workspace.Golden{}, fmt.Errorf("%w: %s cannot be named by its id: %w", alloc.ErrWorkspaceRefused,
			req.Scope, err)
	}

	req.RepositoryID = id

	g, _, err := c.alloc.RequestGoldenBuild(ctx, req)

	return g, err
}

// RetireGolden stops new workspaces starting from a golden; it is removed once
// nothing restored from it is still charged.
func (c *Controller) RetireGolden(ctx context.Context, id string) error {
	return c.alloc.RetireGolden(ctx, id)
}

// Run passes until ctx ends. A pass that fails is logged and the next one runs:
// every step is asked again until what it waits on is proved.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.every)
	defer ticker.Stop()

	// A CONTROLLER THAT STOPS, ITS CLAIM LOST OR ITS PROCESS ENDING, revokes every token
	// it minted and never proved delivered, which no later pass of its own will carry out
	// (#1001); a token a guest holds is left, the window #1104 names.
	defer c.revokeUndelivered(context.WithoutCancel(ctx))

	for {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a workspace pass did not finish; the next one carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// String, GoString, Format and LogValue render a Controller by name alone: it holds the
// repository tokens it minted, which nothing but the wire may carry.
func (c *Controller) String() string {
	return "workspacectl.Controller{[redacted]}"
}

func (c *Controller) GoString() string {
	return "workspacectl.Controller{[redacted]}"
}

func (c *Controller) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.Controller{[redacted]}"); err != nil {
		return
	}
}

func (c *Controller) LogValue() slog.Value {
	return slog.StringValue("workspacectl.Controller{[redacted]}")
}

// Pass carries every workspace and golden one step further, and answers every
// failure it met.
func (c *Controller) Pass(ctx context.Context) error {
	c.startMints, c.renewSpent, c.revokesLeft = 0, 0, tokenRevokesAPass

	// GOLDENS FIRST, so a golden published in this pass has its hosts' fingerprints
	// asked in this pass too, and a workspace can be created from it at once.
	//
	// TOKENS BEFORE ANYTHING ELSE, AND AGAIN AFTER THE COMPUTES: the first renews what is due
	// before any other node is asked anything, so a host that stalls a command cannot hold a
	// running guest past its token's hour; the second revokes, in this pass, the tokens of a
	// compute proved gone or stopped by it.
	errs := []error{
		c.renewTokens(ctx), c.goldens(ctx), c.fingerprints(ctx), c.workspaces(ctx), c.computes(ctx),
		c.renewTokens(ctx), c.views(ctx), c.idle(ctx),
	}

	// THE SWEEP RUNS ON ITS OWN INTERVAL WHETHER OR NOT EVERY STORE ANSWERED, so a
	// store that always fails is not asked every pass.
	if c.lastSweep.IsZero() || c.now().Sub(c.lastSweep) >= c.sweepEvery {
		c.lastSweep = c.now()

		if err := c.reclaimSweep(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// ask sends one command to a compute's host, fenced to the backend placement chose
// and, when given, to one node process.
func (c *Controller) ask(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
	fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	res, incarnation, err := c.wire.WorkspaceCommand(ctx, node, kind, body, fence)
	if err != nil {
		return res, incarnation, fmt.Errorf("%s on %s: %w", kind, node, err)
	}

	if res.Workspace == nil {
		res.Workspace = &nodeapi.WorkspaceResult{}
	}

	return res, incarnation, nil
}

// fingerprints asks every host that may run a golden's workspaces its fingerprint for
// the golden's image, under its current registration, once.
func (c *Controller) fingerprints(ctx context.Context) error {
	goldens, err := c.neededGoldens(ctx)
	if err != nil {
		return err
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range goldens {
		g := &goldens[idx]

		// A SHARE THAT FAILED AT PUBLICATION IS ASKED AGAIN, until the golden can be
		// restored by every host of its store and not only where a copy is.
		if !g.Shared && g.State == workspace.GoldenPublished {
			if _, ok := c.wire.WorkspaceTargetOf(g.Node); ok {
				res, _, err := c.ask(ctx, g.Node, nodeapi.CommandGoldenShare, nodeapi.WorkspaceCommand{
					Snapshot: g.Snapshot, Golden: goldenEvidence(*g),
				}, nodeplane.WorkspaceDispatch{})
				if err == nil && res.OK {
					errs = append(errs, c.alloc.MarkGoldenShared(ctx, g.ID))
				}
			}
		}

		known, err := c.alloc.NodeFingerprints(ctx, g.Image)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		for _, n := range nodes {
			if !n.Runs || n.Store != g.StoreID || n.Provider != g.Provider || n.Wire < nodeapi.VersionWorkspaces {
				continue
			}

			if _, ok := known[n.Name]; ok {
				continue
			}

			target, ok := c.wire.WorkspaceTargetOf(n.Name)
			if !ok {
				continue
			}

			res, _, err := c.ask(ctx, n.Name, nodeapi.CommandNodeFingerprint, nodeapi.WorkspaceCommand{Image: g.Image},
				nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation})
			if err != nil || !res.OK {
				errs = append(errs, fmt.Errorf("fingerprint %s for %s: %w", n.Name, g.Image, resultErr(res, err)))

				continue
			}

			if err := c.alloc.RecordNodeFingerprint(ctx, n.Name, target.LedgerEpoch, g.Image,
				res.Workspace.Fingerprint); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

// neededGoldens is every golden a host's fingerprint is still asked for: each one
// published, and each one an open workspace was restored from, retired or not, since a
// suspended workspace resumes only on a host whose fingerprint for its image is known
// under its current registration.
func (c *Controller) neededGoldens(ctx context.Context) ([]workspace.Golden, error) {
	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}

	out := make([]workspace.Golden, 0, len(published))

	for idx := range published {
		seen[published[idx].ID] = true
		out = append(out, published[idx])
	}

	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return nil, err
	}

	for idx := range open {
		id := open[idx].GoldenID
		if seen[id] {
			continue
		}

		seen[id] = true

		g, err := c.alloc.Golden(ctx, id)
		if err != nil {
			return nil, err
		}

		out = append(out, g)
	}

	return out, nil
}

// forgetObservations drops what this process observed of computes that are no
// longer open, so a later run of absences never pairs with an earlier one.
func (c *Controller) forgetObservations(open map[string]bool) {
	for _, m := range []map[string]time.Time{c.absentSince, c.lastFind} {
		for id := range m {
			if !open[id] {
				delete(m, id)
			}
		}
	}
}

// unattemptedRecordBudget bounds the write that records a start nothing acted on,
// which outlives a cancelled pass.
const unattemptedRecordBudget = 10 * time.Second

// resultErr is a command's failure as an error.
func resultErr(res nodeapi.CommandResult, err error) error {
	if err != nil {
		return err
	}

	if res.OK {
		return nil
	}

	return errors.New(res.Error)
}

// launch asks a compute's host to start it, recording the process that takes the
// command before it is sent, and records what the answer proves: running, refused
// only when it proved nothing started, and otherwise nothing, so the next pass asks
// again and an ambiguous start stays charged.
func (c *Controller) launch(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (bool, error) {
	started, _, err := c.launchAnswered(ctx, cmp, kind, body)

	return started, err
}

// launchAnswered is launch, answering also what the node said beyond OK.
func (c *Controller) launchAnswered(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (bool, *nodeapi.WorkspaceResult, error) {
	started, res, err := c.launchOnce(ctx, cmp, kind, body)

	return started, res.Workspace, err
}

// launchOnce is launchAnswered's body.
func (c *Controller) launchOnce(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (bool, nodeapi.CommandResult, error) {
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return false, nodeapi.CommandResult{}, nil
	}

	epoch, err := c.alloc.MarkComputeLaunching(ctx, cmp.ID, cmp.Epoch, target.Incarnation)
	if err != nil {
		return false, nodeapi.CommandResult{}, err
	}

	body.Compute, body.Provider = cmp.ID, cmp.Provider

	res, _, err := c.ask(ctx, cmp.Node, kind, body, nodeplane.WorkspaceDispatch{
		Incarnation: target.Incarnation, Provider: cmp.Provider,
	})
	if err != nil {
		return false, res, err
	}

	// WHAT THE NODE SAID IS LOGGED AND RECORDED BELOW, and never with a token the start
	// carried in it.
	res.Error = scrubbed(res.Error, body.Deliveries)

	switch {
	case res.OK:
		// RECORDED THOUGH THE PASS WAS CANCELLED: the node took the start, and whatever it
		// carried is in its guest; only the claim and the compute's epoch fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		if _, err := c.alloc.MarkComputeRunning(recordCtx, cmp.ID, epoch); err != nil {
			return false, res, err
		}

		return true, res, nil
	case res.Workspace.NotAttempted:
		// NOTHING ACTED ON THIS ATTEMPT, so the start is asked again on a later pass,
		// the compute charged throughout. It goes back to placed only when this was its
		// first attempt: a compute already launching may have been started by an
		// earlier attempt whose answer was lost, and placed would let a destroy release
		// it unasked and a golden build lose the process its evidence must come from.
		c.log.Info("a start was not attempted; it is asked again", "compute", cmp.ID, "node", cmp.Node,
			"reason", res.Error)

		if cmp.Phase != workspace.PhasePlaced {
			return false, res, nil
		}

		// RECORDED THOUGH THE PASS WAS CANCELLED: a stop that cancels a queued start is
		// when the plane proves it undelivered, and a placed compute left launching
		// would read after a restart as one that may have begun. The compute's epoch
		// and the controller's claim still fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		return false, res, c.alloc.MarkComputeUnattempted(recordCtx, cmp.ID, epoch)
	case res.Workspace.Stopped:
		// NO VMM, AND A CHECKOUT THAT MAY HOLD A GUEST'S WRITES (#976): a start whose
		// answer was lost after its guest ran, and whose VMM then ended. The compute is
		// gone on the node's proof, and the workspace goes to recovery, its checkout
		// kept, rather than destroyed as one that never ran.
		c.log.Warn("a start left no VMM and a checkout that may hold a guest's writes; the workspace needs "+
			"recovery", "compute", cmp.ID, "node", cmp.Node, "reason", res.Error)

		return false, res, c.alloc.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
	case res.Workspace.NothingStarted:
		// A HOST THAT NO LONGER HOLDS THE GOLDEN is recorded so, in the transaction that
		// refuses the start, so that no later create of an unshared golden is placed
		// where its restore cannot start and no refusal waits on a fetch that cannot be.
		goldenAbsent := res.Workspace.Absent && kind != nodeapi.CommandGoldenBuild

		return false, res, c.alloc.MarkComputeRefused(ctx, cmp.ID, epoch, "the node proved nothing started: "+res.Error,
			goldenAbsent)
	default:
		return false, res, fmt.Errorf("%s of %s on %s did not answer whether anything started: %s",
			kind, cmp.ID, cmp.Node, res.Error)
	}
}

// stop asks a compute's host to stop it, and releases its charge only on the host's
// proof it is gone.
func (c *Controller) stop(ctx context.Context, cmp workspace.Compute) error {
	if cmp.Phase == workspace.PhasePlaced {
		// NEVER ASKED OF ANY HOST, so nothing can have started for it.
		return c.alloc.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, "stopped before any host was asked to start it", false)
	}

	epoch, err := c.alloc.MarkComputeStopping(ctx, cmp.ID, cmp.Epoch)
	if err != nil {
		return err
	}

	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		return nil
	}

	// A WORKSPACE'S VMM IS TORN DOWN ONLY BY A PROCESS THAT LETS GO OF ITS CHECKOUT, AND
	// WHOSE "GONE" IS A PROOF: an older one, a host downgraded under it, would stop the
	// VMM, answer stopped and leave the checkout mapped, or answer absent a VMM under a
	// chroot base it no longer searches (#1085), so the stop waits, charged, until the
	// host speaks the store's wire.
	dispatch := nodeplane.WorkspaceDispatch{}
	if cmp.Kind == workspace.KindWorkspace {
		dispatch.MinWire = nodeapi.VersionWorkspaceStore
	}

	res, _, err := c.ask(ctx, cmp.Node, nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}, dispatch)
	if err != nil {
		return err
	}

	if !res.OK {
		return fmt.Errorf("stop %s on %s: %s", cmp.ID, cmp.Node, res.Error)
	}

	if !res.Workspace.Stopped {
		// REQUESTED IS NOT STOPPED: the charge stays until a later answer proves it.
		return nil
	}

	return c.alloc.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
}

func goldenEvidence(g workspace.Golden) *nodeapi.SnapshotEvidence {
	e := g.Evidence

	return &nodeapi.SnapshotEvidence{
		Deployment: e.Deployment, Builder: e.Builder, Scope: e.Scope, Disk: e.Disk,
		Fingerprint: e.Fingerprint, Record: e.Record, State: e.State, Memory: e.Memory,
	}
}

func generationEvidence(e workspace.GenerationEvidence) *nodeapi.GenerationEvidence {
	return &nodeapi.GenerationEvidence{
		Workspace: e.Workspace, Generation: e.Generation, Source: e.Source, Fingerprint: e.Fingerprint,
		Record: e.Record, State: e.State, Memory: e.Memory, SystemSnap: e.SystemSnap, VolumeSnap: e.VolumeSnap,
	}
}
