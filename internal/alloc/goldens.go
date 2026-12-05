package alloc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// A golden's ledger record is its manifest (#508, decided 2026-10-22): the
// evidence its builder's node reported over its authenticated connection, accepted
// only from the node and the process holding the golden-build compute the control
// plane admitted, and carried back by every restore for the node to compare. The
// authority is the plane's admission of the build, the proof billet trusts for
// everything else; no signature stands in for it.

// GoldenBuildRequest asks for a golden of one repository, or a browser golden, booted
// from an image.
type GoldenBuildRequest struct {
	// Kind is what the golden is restored as: a repository's workspaces (the zero
	// value) or an application's browser sessions (#1022).
	Kind workspace.GoldenKind
	// Scope is the repository a repository's golden is admitted for, owner/name. A
	// browser golden names none: its scope is workspace.BrowserScope of its image.
	Scope string
	// RepositoryID is GitHub's id for Scope, read through the target's workspaces
	// App before the build is asked for (#512); required of a repository's golden, and
	// refused of a browser golden.
	RepositoryID int64
	Image        string
	VCPU         int
	// Memory is the guest's memory; a restore runs at exactly this shape.
	Memory      config.ByteSize
	RequestedBy string
	// Network is the default network of every workspace created from a repository's
	// golden without naming its own (#1013): recorded with the golden and never changed,
	// so a create reads it outside its own transaction. The caller held it to the
	// configured one; nil declares none. A browser golden names none: its sessions take
	// no workspace's network.
	Network *workspace.Network
	// Application is the canonical encoding of the repository's .billet/golden.yaml the
	// golden is built from (#518, goldenspec), read at ApplicationCommit, a whole commit,
	// whose file's digest as read is ApplicationDigest; empty builds a golden of the
	// image alone. A browser golden names none.
	Application       string
	ApplicationCommit string
	ApplicationDigest string
}

// RequestGoldenBuild places and charges a golden-build compute and records the
// golden building, in one transaction. The build is the one compute allowed to
// publish this golden.
func (a *Allocator) RequestGoldenBuild(ctx context.Context, req GoldenBuildRequest) (workspace.Golden, workspace.Compute, error) {
	if strings.TrimSpace(req.Image) == "" || strings.TrimSpace(req.Image) != req.Image {
		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a golden names the image it boots, "+
			"unpadded", ErrWorkspaceRefused)
	}

	switch req.Kind {
	case workspace.GoldenRepository:
		if err := config.CheckRepository(req.Scope); err != nil {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: the golden's scope: %w",
				ErrWorkspaceRefused, err)
		}

		// THE REPOSITORY BY ITS ID, which every workspace restored from the golden is
		// compared with: a name can be renamed and given to another repository.
		if req.RepositoryID <= 0 {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a golden's repository is named by "+
				"GitHub's id, read through the target's workspaces App", ErrWorkspaceRefused)
		}
	case workspace.GoldenBrowser:
		// A BROWSER GOLDEN IS NO REPOSITORY'S: its scope is its image's, which its capture
		// records and no repository's scope can equal.
		if req.Scope != "" || req.RepositoryID != 0 {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a browser golden names no repository",
				ErrWorkspaceRefused)
		}

		// A SCOPE A NODE CAN RECORD, or the build's capture is refused for ever while its
		// builder stays charged.
		if !config.BrowserImageScoped(req.Image) {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a browser golden's image is at most %d "+
				"bytes of printable ASCII", ErrWorkspaceRefused, config.MaxBrowserImage)
		}

		req.Scope = workspace.BrowserScope(req.Image)

		if req.Network != nil {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a browser golden declares no "+
				"workspace's network", ErrWorkspaceRefused)
		}

		if req.Application != "" || req.ApplicationCommit != "" || req.ApplicationDigest != "" {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a browser golden is built from no "+
				"application", ErrWorkspaceRefused)
		}
	default:
		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a golden of kind %q, which billet does "+
			"not build", ErrWorkspaceRefused, req.Kind)
	}

	if strings.TrimSpace(req.RequestedBy) == "" {
		return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: a golden build names who asked for it",
			ErrWorkspaceRefused)
	}

	application, err := checkApplication(req)
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	// THE OLDEST WIRE ITS BUILD IS PLACED AT: an application's, and one naming registries a host
	// that reaches them (#1513), which an older one would refuse unread.
	var minWire int64

	switch {
	case application != nil && len(application.Build.Registries) > 0:
		minWire = RegistriesGoldenWireVersion
	case application != nil:
		minWire = ApplicationGoldenWireVersion
	}

	var network string

	if req.Network != nil {
		if err := req.Network.Check(); err != nil {
			return workspace.Golden{}, workspace.Compute{}, fmt.Errorf("%w: the golden's network: %w",
				ErrWorkspaceRefused, err)
		}

		var err error
		if network, err = req.Network.Encode(); err != nil {
			return workspace.Golden{}, workspace.Compute{}, err
		}
	}

	var golden workspace.Golden

	var compute workspace.Compute

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		var chosen workspaceCaps

		var provider config.ProviderKind

		node, site, cost, ok, err := a.placeWorkspaceCompute(ctx, tx, req.VCPU, req.Memory,
			func(n nodeRow, c workspaceCaps) bool {
				// AN APPLICATION ONLY WHERE ONE IS BUILT (#518): a host below the wire would
				// build the image alone. A BROWSER GOLDEN ONLY AT A SITE ITS SESSIONS RUN AT
				// (server.browsers.sites): one built elsewhere is kept in a store no session there
				// restores from. ONLY ON A HOST THAT REFUSES ITS OWN ADDRESS where that is required
				// (#1511), as everything a person or a repository drives there is.
				return c.builds && c.store != "" && c.wire >= minWire && a.ownAddressAdmits(c) &&
					(req.Kind != workspace.GoldenBrowser || a.browserSiteOffered(n.site))
			})
		if err != nil {
			return err
		}

		if !ok {
			at := ""
			if minWire > 0 {
				at = fmt.Sprintf(" at wire %d or newer", minWire)
			}

			if req.Kind == workspace.GoldenBrowser {
				at += a.browserSiteWords()
			}

			at += a.ownAddressWords()

			return fmt.Errorf("%w for a golden build: no host that builds goldens%s has %d vCPU and %s free",
				ErrNoCapacity, at, req.VCPU, req.Memory)
		}

		caps, err := readWorkspaceCaps(ctx, tx)
		if err != nil {
			return err
		}

		chosen = caps[node]

		registered, err := q.ReadNodeProvider(ctx, node)
		if err != nil {
			return fmt.Errorf("alloc: read node %s's provider: %w", node, err)
		}

		provider = config.ProviderKind(registered)

		goldenID, err := newLeaseID()
		if err != nil {
			return err
		}

		computeID, err := newLeaseID()
		if err != nil {
			return err
		}

		now := ts(a.now())

		golden = workspace.Golden{
			ID: goldenID, Kind: req.Kind, Scope: req.Scope, RepositoryID: req.RepositoryID, Image: req.Image,
			VCPU:     req.VCPU,
			Memory:   req.Memory,
			Provider: provider, BuilderCompute: computeID, Node: node, StoreID: chosen.store,
			Snapshot: goldenID, State: workspace.GoldenBuilding, RequestedBy: req.RequestedBy, CreatedAt: now,
			Network: network, Application: req.Application, ApplicationCommit: req.ApplicationCommit,
			ApplicationDigest: req.ApplicationDigest,
		}

		if err := q.InsertGolden(ctx, ledgerdb.InsertGoldenParams{
			ID: golden.ID, Scope: golden.Scope, Image: golden.Image, Vcpu: int64(golden.VCPU),
			Memory: int64(golden.Memory), Provider: string(golden.Provider), BuilderCompute: computeID,
			Node: node, StoreID: golden.StoreID, Snapshot: golden.Snapshot, RequestedBy: golden.RequestedBy,
			CreatedAt: now, RepositoryID: golden.RepositoryID, Kind: string(golden.Kind), Network: golden.Network,
			Application: golden.Application, ApplicationCommit: golden.ApplicationCommit,
			ApplicationDigest: golden.ApplicationDigest,
		}); err != nil {
			return fmt.Errorf("alloc: record golden of %s: %w", req.Scope, err)
		}

		compute = workspace.Compute{
			ID: computeID, Kind: workspace.KindGoldenBuild, GoldenID: goldenID, Node: node, Site: site,
			Provider: provider, StoreID: chosen.store, VCPU: cost.vcpu, Memory: cost.memory,
			Phase: workspace.PhasePlaced, CreatedAt: now,
		}

		return insertComputeTx(ctx, q, compute)
	})
	if err != nil {
		return workspace.Golden{}, workspace.Compute{}, err
	}

	return golden, compute, nil
}

// commitRule is a whole commit, as GitHub names one.
var commitRule = regexp.MustCompile(`^[0-9a-f]{40}$`)

// digestRule is a file's digest as goldenspec.FileDigest writes it.
var digestRule = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// checkApplication is the application a golden is built from, refused when a golden could
// not be built from it: one the rules refuse, or one without the whole commit and the file's
// digest it was read with; nil, none at all, is a golden of its image alone.
func checkApplication(req GoldenBuildRequest) (*goldenspec.Spec, error) {
	if req.Application == "" && req.ApplicationCommit == "" && req.ApplicationDigest == "" {
		return nil, nil //nolint:nilnil // no application is a state, not an error
	}

	spec, err := goldenspec.Decode([]byte(req.Application))
	if err != nil {
		return nil, fmt.Errorf("%w: the golden's application: %w", ErrWorkspaceRefused, err)
	}

	if !commitRule.MatchString(req.ApplicationCommit) {
		return nil, fmt.Errorf("%w: a golden's application is read at a whole commit, 40 lower-case hexadecimal "+
			"digits", ErrWorkspaceRefused)
	}

	if !digestRule.MatchString(req.ApplicationDigest) {
		return nil, fmt.Errorf("%w: a golden's application names its file's digest, sha256:<64 hexadecimal digits>",
			ErrWorkspaceRefused)
	}

	return &spec, nil
}

// RecordGoldenEvidence records what a golden build's capture published, from the
// node process that holds the build's compute, and from nothing else.
//
// THE PERMISSION IS THE ADMISSION: the compute must be this golden's builder, still
// running, under the epoch the caller read and taken by the incarnation that reports
// (holder), and the evidence must name that builder, this deployment and the
// golden's scope. Anything else is refused before a byte is written, so a node that
// merely holds a certificate cannot publish a golden every other node trusts.
func (a *Allocator) RecordGoldenEvidence(
	ctx context.Context, computeID string, epoch int64, holder, deployment string, ev workspace.GoldenEvidence,
) error {
	return a.RecordGoldenEvidenceWith(ctx, computeID, epoch, holder, deployment, ev, nil)
}

// RecordGoldenEvidenceWith is RecordGoldenEvidence with the image components the capture's
// node read for the golden's generation (#1230), written in the same update and never
// after: nil records none (a node that could not tell, or one before the wire carried
// them), and an unknown name refuses the record. A repeat with the same evidence changes
// nothing, components included.
func (a *Allocator) RecordGoldenEvidenceWith(
	ctx context.Context, computeID string, epoch int64, holder, deployment string, ev workspace.GoldenEvidence,
	components *[]config.ImageComponent,
) error {
	encoded, err := encodeComponents(components)
	if err != nil {
		return err
	}

	if missing := ev.Complete(); missing != "" {
		return fmt.Errorf("%w: the golden's evidence has no %s", ErrEvidenceRefused, missing)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, computeID)
		if err != nil {
			return err
		}

		switch {
		case c.Kind != workspace.KindGoldenBuild:
			return fmt.Errorf("%w: compute %s is a %s, not a golden build", ErrEvidenceRefused, c.ID, c.Kind)
		case c.Epoch != epoch:
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, c.ID, c.Epoch, epoch)
		case c.Phase != workspace.PhaseRunning:
			return fmt.Errorf("%w: golden build %s is %s, and only a running build captures", ErrEvidenceRefused,
				c.ID, c.Phase)
		case holder == "" || c.HolderIncarnation != holder:
			return fmt.Errorf("%w: golden build %s is held by another node process", ErrEvidenceRefused, c.ID)
		}

		golden, err := readGoldenTx(ctx, q, c.GoldenID)
		if err != nil {
			return err
		}

		switch {
		case golden.BuilderCompute != c.ID:
			return fmt.Errorf("%w: golden %s was admitted for builder %s, not %s", ErrEvidenceRefused,
				golden.ID, golden.BuilderCompute, c.ID)
		case ev.Builder != c.ID:
			return fmt.Errorf("%w: the evidence names builder %s, and the build is %s", ErrEvidenceRefused,
				ev.Builder, c.ID)
		case deployment == "" || ev.Deployment != deployment:
			return fmt.Errorf("%w: the evidence names deployment %s, not this one", ErrEvidenceRefused, ev.Deployment)
		case ev.Scope != golden.Scope:
			return fmt.Errorf("%w: the evidence names scope %s, and golden %s was admitted for %s",
				ErrEvidenceRefused, ev.Scope, golden.ID, golden.Scope)
		}

		if golden.State == workspace.GoldenPublishing && golden.Evidence == ev {
			return nil
		}

		rows, err := q.RecordGoldenEvidence(ctx, ledgerdb.RecordGoldenEvidenceParams{
			ID: golden.ID, Deployment: ev.Deployment, Disk: ev.Disk, Fingerprint: ev.Fingerprint,
			RecordDigest: ev.Record, StateDigest: ev.State, MemoryDigest: ev.Memory, Components: encoded,
		})
		if err != nil {
			return fmt.Errorf("alloc: record golden %s's evidence: %w", golden.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: golden %s is %s, and evidence is recorded once, while it builds",
				ErrEvidenceRefused, golden.ID, golden.State)
		}

		return nil
	})
}

// PublishGolden makes a golden restorable once its builder is proved gone: the VMM
// that produced a golden is terminated and never resumed (ADR-017). The builder's
// node holds the first published copy.
func (a *Allocator) PublishGolden(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		golden, err := readGoldenTx(ctx, q, id)
		if err != nil {
			return err
		}

		if golden.State == workspace.GoldenPublished {
			return nil
		}

		builder, err := readComputeTx(ctx, q, golden.BuilderCompute)
		if err != nil {
			return err
		}

		if builder.Phase != workspace.PhaseGone {
			return fmt.Errorf("%w: golden %s's builder is %s, and a golden is published only once its "+
				"builder is proved gone", ErrWorkspaceRefused, golden.ID, builder.Phase)
		}

		now := ts(a.now())

		rows, err := q.SetGoldenState(ctx, ledgerdb.SetGoldenStateParams{
			ID: golden.ID, FromState: string(workspace.GoldenPublishing), ToState: string(workspace.GoldenPublished),
			PublishedAt: now,
		})
		if err != nil {
			return fmt.Errorf("alloc: publish golden %s: %w", golden.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: golden %s is %s, not publishing", ErrWorkspaceRefused, golden.ID, golden.State)
		}

		return q.UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
			GoldenID: golden.ID, Node: golden.Node, State: string(workspace.CopyPresent), UpdatedAt: now,
		})
	})
}

// MarkGoldenShared records a golden made fetchable through its store.
func (a *Allocator) MarkGoldenShared(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).MarkGoldenShared(ctx, id)
	})
}

// FailGolden records a build that will not publish: one whose capture failed, or
// whose evidence was refused. Its builder is stopped and released on its own proof.
func (a *Allocator) FailGolden(ctx context.Context, id string, from workspace.GoldenState, detail string) error {
	return a.setGolden(ctx, id, from, workspace.GoldenFailed, boundDetail(detail))
}

// RetireGolden stops new workspaces from starting from a golden. It removes nothing:
// removal waits until nothing restored from it is still charged.
func (a *Allocator) RetireGolden(ctx context.Context, id string) error {
	return a.setGolden(ctx, id, workspace.GoldenPublished, workspace.GoldenRetired, "")
}

// BeginGoldenRemoval moves a retired golden to removing, only when nothing still
// needs it: no charged compute restored from it and no workspace that names it and
// has not started. Decided in the transaction that writes it.
func (a *Allocator) BeginGoldenRemoval(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		holders, err := q.CountGoldenHolders(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: count what holds golden %s: %w", id, err)
		}

		if holders.Computes > 0 || holders.Creating > 0 || holders.Generations > 0 {
			return fmt.Errorf("%w: golden %s is still held by %d running restores, %d workspaces starting from "+
				"it and %d suspensions of its workspaces", ErrWorkspaceRefused, id, holders.Computes,
				holders.Creating, holders.Generations)
		}

		return setGoldenTx(ctx, q, a, id, workspace.GoldenRetired, workspace.GoldenRemoving, "")
	})
}

// MarkGoldenCopy records where a golden is published, or that a node's copy went.
func (a *Allocator) MarkGoldenCopy(ctx context.Context, id, node string, st workspace.CopyState) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
			GoldenID: id, Node: node, State: string(st), UpdatedAt: ts(a.now()),
		})
	})
}

// FinishGoldenRemoval records a golden removed, once every node's copy is proved
// removed and its store's family reclaimed (the caller's proof, reclaimed).
func (a *Allocator) FinishGoldenRemoval(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		copies, err := q.ListGoldenCopies(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", id, err)
		}

		for _, c := range copies {
			if workspace.CopyState(c.State) != workspace.CopyRemoved {
				return fmt.Errorf("%w: golden %s's copy on %s is %s", ErrWorkspaceRefused, id, c.Node, c.State)
			}
		}

		return setGoldenTx(ctx, q, a, id, workspace.GoldenRemoving, workspace.GoldenRemoved, "")
	})
}

func (a *Allocator) setGolden(ctx context.Context, id string, from, to workspace.GoldenState, detail string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return setGoldenTx(ctx, state.WriteQueries(tx), a, id, from, to, detail)
	})
}

func setGoldenTx(ctx context.Context, q state.WriteOps, a *Allocator, id string, from, to workspace.GoldenState,
	detail string,
) error {
	golden, err := readGoldenTx(ctx, q, id)
	if err != nil {
		return err
	}

	if golden.State == to {
		return nil
	}

	p := ledgerdb.SetGoldenStateParams{
		ID: id, FromState: string(from), ToState: string(to), PublishedAt: golden.PublishedAt,
		RetiredAt: golden.RetiredAt, RemovedAt: golden.RemovedAt, Detail: detail,
	}

	switch to {
	case workspace.GoldenRetired:
		p.RetiredAt = ts(a.now())
	case workspace.GoldenRemoved:
		p.RemovedAt = ts(a.now())
	}

	if p.Detail == "" {
		p.Detail = golden.Detail
	}

	rows, err := q.SetGoldenState(ctx, p)
	if err != nil {
		return fmt.Errorf("alloc: move golden %s to %s: %w", id, to, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: golden %s is %s, not %s", ErrWorkspaceRefused, id, golden.State, from)
	}

	return nil
}

// Golden reads one golden.
func (a *Allocator) Golden(ctx context.Context, id string) (workspace.Golden, error) {
	var g workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		g, err = readGoldenTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return g, err
}

// Goldens lists goldens, newest first, at most limit.
func (a *Allocator) Goldens(ctx context.Context, includeRemoved bool, limit int) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldens(ctx, ledgerdb.ListGoldensParams{
			IncludeRemoved: boolInt(includeRemoved), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list goldens: %w", err)
		}

		for idx := range rows {
			out = append(out, goldenFrom(rows[idx]))
		}

		return nil
	})

	return out, err
}

// PublishedGoldens is every published golden, unbounded.
func (a *Allocator) PublishedGoldens(ctx context.Context) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListPublishedGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list published goldens: %w", err)
		}

		for i := range rows {
			out = append(out, goldenFrom(rows[i]))
		}

		return nil
	})

	return out, err
}

// UnsettledGoldens is every golden the reconciler still has something to do for.
func (a *Allocator) UnsettledGoldens(ctx context.Context) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListUnsettledGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list unsettled goldens: %w", err)
		}

		for idx := range rows {
			out = append(out, goldenFrom(rows[idx]))
		}

		return nil
	})

	return out, err
}

// GoldenCopies is where one golden is published.
func (a *Allocator) GoldenCopies(ctx context.Context, id string) (map[string]workspace.CopyState, error) {
	out := map[string]workspace.CopyState{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenCopies(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", id, err)
		}

		for _, r := range rows {
			out[r.Node] = workspace.CopyState(r.State)
		}

		return nil
	})

	return out, err
}

// GoldenBuilders is every golden builder this deployment's ledger still names: the
// reclaim sweep's permission is that a family's builder is not among them.
func (a *Allocator) GoldenBuilders(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenBuilders(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the golden builders the ledger names: %w", err)
		}

		for _, b := range rows {
			out[b] = true
		}

		return nil
	})

	return out, err
}

// RecordNodeFingerprint records a host's fingerprint for an image, as of the
// registration it was asked under.
func (a *Allocator) RecordNodeFingerprint(ctx context.Context, node string, nodeEpoch int64, image, fingerprint string) error {
	if fingerprint == "" {
		return fmt.Errorf("%w: an empty fingerprint is no fingerprint", ErrEvidenceRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).UpsertNodeFingerprint(ctx, ledgerdb.UpsertNodeFingerprintParams{
			Node: node, Image: image, Fingerprint: fingerprint, NodeEpoch: nodeEpoch, ObservedAt: ts(a.now()),
		})
	})
}

// NodeFingerprints is each host's fingerprint for an image, asked under its current
// registration.
func (a *Allocator) NodeFingerprints(ctx context.Context, image string) (map[string]string, error) {
	out := map[string]string{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListNodeFingerprintsFor(ctx, image)
		if err != nil {
			return fmt.Errorf("alloc: read fingerprints for %s: %w", image, err)
		}

		for _, r := range rows {
			out[r.Node] = r.Fingerprint
		}

		return nil
	})

	return out, err
}

// WorkspaceNode is what a host's registration said it can do with workspaces.
type WorkspaceNode struct {
	Name     string
	Provider config.ProviderKind
	Runs     bool
	Builds   bool
	Store    string
	Wire     int
	// Browsers is whether it runs an application's browser sessions (#1022), which a
	// host may without running workspaces: a session takes no checkout.
	Browsers bool
}

// WorkspaceNodes is every placeable host and its workspace capability.
func (a *Allocator) WorkspaceNodes(ctx context.Context) ([]WorkspaceNode, error) {
	var out []WorkspaceNode

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the hosts that run workspaces: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, WorkspaceNode{
				Name: r.Name, Provider: config.ProviderKind(r.Provider), Runs: r.RunsWorkspaces == 1,
				Browsers: r.RunsBrowsers == 1,
				Builds:   r.BuildsGoldens == 1, Store: r.GoldenStore, Wire: int(r.WireVersion),
			})
		}

		return nil
	})

	return out, err
}

func readGoldenTx(ctx context.Context, q state.ReadOps, id string) (workspace.Golden, error) {
	row, err := q.ReadGolden(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Golden{}, fmt.Errorf("%w: %s", ErrGoldenNotFound, id)
	}

	if err != nil {
		return workspace.Golden{}, fmt.Errorf("alloc: read golden %s: %w", id, err)
	}

	return goldenFrom(row), nil
}

// goldenFrom is a golden's row as billet reads it. A record of its components that does not
// read is that golden's could-not-tell, carried on it for the one start and display that
// read it, never an error of every read of the golden: its lifecycle, the lists every other
// golden is judged in and its builder's release read nothing of it.
func goldenFrom(r ledgerdb.Golden) workspace.Golden {
	// NULL IS A GOLDEN THAT RECORDS NONE, which adds no agent's hosts.
	var components workspace.GoldenComponents

	if r.Components.Valid {
		list, err := decodeComponents(r.Components.String)
		if err != nil {
			components = workspace.UnreadableComponents(fmt.Errorf("golden %s: %w", r.ID, err))
		} else {
			components = workspace.RecordedComponents(list)
		}
	}

	return workspace.Golden{
		ID: r.ID, Kind: workspace.GoldenKind(r.Kind), Scope: r.Scope, RepositoryID: r.RepositoryID, Image: r.Image, VCPU: int(r.Vcpu),
		Memory:   config.ByteSize(r.Memory),
		Provider: config.ProviderKind(r.Provider), BuilderCompute: r.BuilderCompute, Node: r.Node,
		StoreID: r.StoreID, Snapshot: r.Snapshot, State: workspace.GoldenState(r.State), Shared: r.Shared == 1,
		RequestedBy: r.RequestedBy, CreatedAt: r.CreatedAt, PublishedAt: r.PublishedAt,
		RetiredAt: r.RetiredAt, RemovedAt: r.RemovedAt, Detail: r.Detail, Network: r.Network,
		Application: r.Application, ApplicationCommit: r.ApplicationCommit, ApplicationDigest: r.ApplicationDigest,
		Components: components,
		Evidence: workspace.GoldenEvidence{
			Deployment: r.Deployment, Builder: r.BuilderCompute, Scope: r.Scope, Disk: r.Disk,
			Fingerprint: r.Fingerprint, Record: r.RecordDigest, State: r.StateDigest, Memory: r.MemoryDigest,
		},
	}
}

// encodeComponents is a golden's components as the ledger records them: NULL for nil, and
// otherwise their names sorted and once each, an unknown name refused.
func encodeComponents(components *[]config.ImageComponent) (sql.NullString, error) {
	if components == nil {
		return sql.NullString{}, nil
	}

	names := make([]string, 0, len(*components))

	for _, c := range *components {
		if !config.IsImageComponent(string(c)) {
			return sql.NullString{}, fmt.Errorf("%w: the golden's components name %q, which this billet does not "+
				"know", ErrEvidenceRefused, c)
		}

		if !slices.Contains(names, string(c)) {
			names = append(names, string(c))
		}
	}

	slices.Sort(names)

	raw, err := json.Marshal(names)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("alloc: encode a golden's components: %w", err)
	}

	return sql.NullString{String: string(raw), Valid: true}, nil
}

// decodeComponents reads a value encodeComponents wrote, or refuses one that is not a JSON
// list of names: JSON's null, as the list or as an element, and anything outside a name's
// grammar among them, never read as none, as an empty list or as a list read past what it
// could not.
func decodeComponents(raw string) ([]config.ImageComponent, error) {
	unread := errors.New("its record of the components it carries does not read")

	var names []*string
	if err := json.Unmarshal([]byte(raw), &names); err != nil || names == nil {
		return nil, unread
	}

	out := make([]config.ImageComponent, 0, len(names))
	for _, n := range names {
		if n == nil || !componentName.MatchString(*n) {
			return nil, unread
		}

		out = append(out, config.ImageComponent(*n))
	}

	return out, nil
}

// componentName is the grammar of a component's name, as a generation's record holds it: a
// name a newer billet knows and this one does not still reads, and adds nothing.
var componentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
