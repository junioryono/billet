package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// A workspace is a resource of its own (ADR-017): it is never charged to a tier's
// escrow or advertised to GitHub, and a timer never stops one. Its compute is a
// lease kind of its own, workspace_computes, charged to its host from placement
// until a proof the compute is gone, and every capacity sum reads it beside the job
// leases, so a workspace and a tier are placed against the same room.

var (
	// ErrWorkspaceNotFound means no workspace has that id.
	ErrWorkspaceNotFound = errors.New("alloc: workspace not found")
	// ErrComputeNotFound means no workspace compute has that id.
	ErrComputeNotFound = errors.New("alloc: workspace compute not found")
	// ErrGoldenNotFound means no golden has that id.
	ErrGoldenNotFound = errors.New("alloc: golden not found")
	// ErrGenerationNotFound means no generation has that id.
	ErrGenerationNotFound = errors.New("alloc: generation not found")
	// ErrWorkspaceRefused means a request the workspace's state does not allow, or
	// one that names what it may not.
	ErrWorkspaceRefused = errors.New("alloc: the workspace refuses that request")
	// ErrHostCannot is a request refused because the workspace's host, in contact, said it
	// cannot carry it out, or speaks a wire below the one it needs: asking again changes
	// nothing until the host does. It is always wrapped beside ErrWorkspaceRefused.
	ErrHostCannot = errors.New("alloc: the workspace's host cannot carry that out")
	// ErrRemovalUnread is a removal without discard of a workspace whose checkout cannot be
	// read now, because it is not running (#1039): could-not-tell, wrapped in
	// ErrWorkspaceRefused.
	ErrRemovalUnread = errors.New("alloc: what the workspace's checkout holds cannot be read now")
	// ErrEvidenceRefused means a golden's or a generation's evidence did not come from
	// what may report it, or does not describe what it claims to.
	ErrEvidenceRefused = errors.New("alloc: evidence refused")
	// ErrNoProof means a compute was asked to be released without a proof it is gone.
	ErrNoProof = errors.New("alloc: a workspace compute is released only on proof it is gone")
)

// workspaceTransitions is the workspace state machine, written down. A transition
// not listed is refused, and terminal states have no successors.
var workspaceTransitions = map[workspace.State][]workspace.State{
	workspace.StateCreating: {workspace.StateRunning, workspace.StateDestroying,
		workspace.StateFailed, workspace.StateNeedsRecovery},
	workspace.StateRunning: {workspace.StateSuspending, workspace.StateDestroying,
		workspace.StateNeedsRecovery},
	workspace.StateSuspending: {workspace.StateSuspended, workspace.StateRunning,
		workspace.StateDestroying, workspace.StateNeedsRecovery},
	workspace.StateSuspended: {workspace.StateResuming, workspace.StateDestroying},
	workspace.StateResuming: {workspace.StateRunning, workspace.StateDestroying,
		workspace.StateNeedsRecovery},
	workspace.StateDestroying:    {workspace.StateDestroyed},
	workspace.StateNeedsRecovery: {workspace.StateDestroying},
	workspace.StateDestroyed:     nil,
	workspace.StateFailed:        nil,
}

// computeTransitions is the compute lease's state machine. Gone and refused end its
// charge and have no successors.
var computeTransitions = map[workspace.Phase][]workspace.Phase{
	workspace.PhasePlaced: {workspace.PhaseLaunching, workspace.PhaseRefused, workspace.PhaseGone},
	// Launching goes back to placed only on a node's answer that it never asked its
	// provider for anything (MarkComputeUnattempted).
	workspace.PhaseLaunching: {workspace.PhasePlaced, workspace.PhaseRunning, workspace.PhaseStopping,
		workspace.PhaseRefused, workspace.PhaseGone},
	workspace.PhaseRunning:  {workspace.PhaseStopping, workspace.PhaseGone},
	workspace.PhaseStopping: {workspace.PhaseGone},
	workspace.PhaseGone:     nil,
	workspace.PhaseRefused:  nil,
}

func workspaceMayMove(from, to workspace.State) bool {
	return slices.Contains(workspaceTransitions[from], to)
}

func computeMayMove(from, to workspace.Phase) bool {
	return slices.Contains(computeTransitions[from], to)
}

// ProvedOwner is whom a proof found may write, by GitHub's ids: the owner, their
// organisation and the repository (#512).
type ProvedOwner struct {
	User, Organisation, Repository int64
}

// CreateRequest is a request for a workspace from a golden.
type CreateRequest struct {
	Owner        string
	Organisation string
	// OwnerID and OrganisationID are GitHub's ids for the owner and the organisation,
	// which the caller proved may write to Repository (#512); both are required.
	OwnerID        int64
	OrganisationID int64
	Repository     string
	// RepositoryID is GitHub's id for Repository, read by the same proof; the
	// golden's must be the same.
	RepositoryID int64
	Name         string
	GoldenID     string
	CreatedBy    string
	// MaxPerOwner bounds an owner's open workspaces; zero is no bound.
	MaxPerOwner int
	// ForkedFrom and View name the workspace and the view of its checkout a fork
	// copies, and Branch the branch it gets; empty for a create.
	ForkedFrom string
	View       string
	Branch     string
	// Network is the workspace's egress list and preview ports, recorded with it and
	// carried to every node that runs it; the caller resolved it against the
	// configured one.
	Network workspace.Network
	// Ref is the ref a create's checkout is cloned at, empty for the repository's default
	// branch, which the caller held to the guest's grammar (#1150). A create is recorded
	// with its clone pending; a fork clones nothing, and names no ref.
	Ref string
	// Conversation is the conversation the workspace's agent is started on (#1037), a
	// lower-case UUID: a new one the caller made, or, where ConversationResumed, one of
	// the owner's earlier workspaces held, which no open workspace of theirs may still
	// hold. Empty is a new one, made in the create's transaction.
	Conversation        string
	ConversationResumed bool
	// ResumeHome is the home a create that resumes a conversation needs, its source's
	// proof of where the conversation is kept (#1037).
	ResumeHome string
	// MinWire is the oldest node wire the workspace may be placed on, beyond what every
	// workspace needs: a resumed conversation's agent is told of it only from VersionHomes,
	// and its checkout cloned only from VersionWorkspaceClone (#1037,
	// workspacectl.ResumeWire). Zero adds nothing.
	MinWire int
}

// ErrConversationHeld is a create that resumes a conversation one of its owner's
// workspaces may still have an agent on (#1037).
var ErrConversationHeld = errors.New("the conversation is held by a workspace that is not removed")

// CreateWorkspace places and charges a workspace's first compute and records the
// workspace, in one transaction: a workspace exists from the moment its compute is
// charged, before anything starts, so it can never be running on room nobody holds.
//
// It is restored from a published golden, on a host that runs workspaces, whose
// golden store is the golden's and whose fingerprint for the golden's image is the
// golden's exactly (#508). A host whose fingerprint was never asked, or was asked
// under an earlier registration, is not a candidate: could-not-tell is not a match.
func (a *Allocator) CreateWorkspace(ctx context.Context, req CreateRequest) (workspace.Workspace, workspace.Compute, error) {
	if err := workspace.CheckName(req.Name); err != nil {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
	}

	if err := workspace.CheckOwner(req.Owner, req.Organisation, req.Repository); err != nil {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
	}

	// A WORKSPACE IS RECORDED ONLY WITH ITS OWNER'S IDS, which are what proved the
	// owner may write and what every later proof asks by.
	if req.OwnerID <= 0 || req.OrganisationID <= 0 || req.RepositoryID <= 0 {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: a workspace's owner and organisation "+
			"are recorded by GitHub's ids, proved before it is created", ErrWorkspaceRefused)
	}

	if err := workspace.CheckID(req.GoldenID); err != nil {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: the golden: %w", ErrWorkspaceRefused, err)
	}

	if err := req.Network.Check(); err != nil {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
	}

	if req.Conversation != "" || req.ConversationResumed {
		if err := workspace.CheckConversation(req.Conversation); err != nil {
			return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
		}
	}

	// A RESUMED CONVERSATION IS RESUMED ONLY FROM THE HOME IT IS KEPT IN, which the create
	// names: none would be every deployment with no homes, where the agent's disk holds no
	// such conversation.
	if req.ConversationResumed && req.ResumeHome == "" {
		return workspace.Workspace{}, workspace.Compute{}, fmt.Errorf("%w: a resumed conversation names the home "+
			"it is kept in", ErrWorkspaceRefused)
	}

	var ws workspace.Workspace

	var compute workspace.Compute

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		ws, compute, err = a.createWorkspaceTx(ctx, tx, req)

		return err
	})
	if err != nil {
		return workspace.Workspace{}, workspace.Compute{}, err
	}

	return ws, compute, nil
}

// createWorkspaceTx is CreateWorkspace inside the caller's transaction, after its
// arguments were checked: the golden read, the placement and both inserts are one
// act with whatever else the caller writes.
func (a *Allocator) createWorkspaceTx(ctx context.Context, tx *sql.Tx, req CreateRequest) (
	workspace.Workspace, workspace.Compute, error,
) {
	var (
		ws      workspace.Workspace
		compute workspace.Compute
	)

	err := func() error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		golden, err := readGoldenTx(ctx, q, req.GoldenID)
		if err != nil {
			return err
		}

		if golden.State != workspace.GoldenPublished {
			return fmt.Errorf("%w: golden %s is %s, and a workspace starts only from a published one",
				ErrWorkspaceRefused, golden.ID, golden.State)
		}

		// A WORKSPACE ONLY FROM A REPOSITORY'S GOLDEN, by its kind: a browser golden is no
		// repository's, whatever its scope says (#1022).
		if golden.Kind != workspace.GoldenRepository {
			return fmt.Errorf("%w: golden %s is a %s golden, and a workspace starts only from a repository's",
				ErrWorkspaceRefused, golden.ID, golden.Kind)
		}

		// THE GOLDEN'S SCOPE IS ITS REPOSITORY, and a workspace of another repository
		// would start from data it was never admitted for (ADR-017). BY ID AS WELL AS
		// BY NAME: a repository renamed and its name given to another is the case the
		// name alone would let through (#512).
		if !strings.EqualFold(golden.Scope, req.Repository) {
			return fmt.Errorf("%w: golden %s was built for %s, not %s",
				ErrWorkspaceRefused, golden.ID, golden.Scope, req.Repository)
		}

		if golden.RepositoryID <= 0 || golden.RepositoryID != req.RepositoryID {
			return fmt.Errorf("%w: golden %s was built for repository %d, and %s is repository %d now",
				ErrWorkspaceRefused, golden.ID, golden.RepositoryID, req.Repository, req.RepositoryID)
		}

		if req.MaxPerOwner > 0 {
			open, err := q.CountOpenWorkspacesOfOwner(ctx, ledgerdb.CountOpenWorkspacesOfOwnerParams{
				OrganisationID: req.OrganisationID, OwnerID: req.OwnerID,
				Organisation: req.Organisation, Owner: req.Owner,
			})
			if err != nil {
				return fmt.Errorf("alloc: count %s's workspaces: %w", req.Owner, err)
			}

			if int(open) >= req.MaxPerOwner {
				return fmt.Errorf("%w: %w: %s already has %d open workspaces in %s, the most server.workspaces "+
					"allows one owner", ErrWorkspaceRefused, ErrOwnerCap, req.Owner, open, req.Organisation)
			}
		}

		// EVERY WORKSPACE'S AGENT STARTS ON A CONVERSATION OF BILLET'S CHOOSING (#1037): a
		// new one unless the caller resumes one, so a fork never shares its source's.
		if req.Conversation == "" {
			if req.Conversation, err = workspace.NewConversation(); err != nil {
				return err
			}
		}

		// ONE OPEN WORKSPACE OF AN OWNER HOLDS A CONVERSATION, decided in the transaction
		// that records the new one, so two creates cannot both take it; the index
		// migration 109 made refuses whatever this check could miss.
		if err := conversationFreeTx(ctx, q, req.OwnerID, req.Conversation); err != nil {
			return err
		}

		matching, err := goldenFingerprintHosts(ctx, q, golden)
		if err != nil {
			return err
		}

		// A GOLDEN NOT SHARED THROUGH ITS STORE IS RESTORED ONLY WHERE A COPY IS: a host
		// of the same store that cannot fetch it would hold the workspace's charge in
		// creating for good.
		copies, err := q.ListGoldenCopies(ctx, golden.ID)
		if err != nil {
			return fmt.Errorf("alloc: list golden %s's copies: %w", golden.ID, err)
		}

		present := map[string]bool{}
		for _, cp := range copies {
			present[cp.Node] = workspace.CopyState(cp.State) == workspace.CopyPresent
		}

		node, site, cost, ok, err := a.placeWorkspaceCompute(ctx, tx, golden.VCPU, golden.Memory,
			func(n nodeRow, c workspaceCaps) bool {
				return c.runs && n.wire >= max(WorkspaceWireVersion, req.MinWire) &&
					n.provider == golden.Provider &&
					c.store == golden.StoreID && matching[n.name] && (golden.Shared || present[n.name]) &&
					(req.ForkedFrom == "" || c.forks) && a.guestAdmits(c)
			})
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("%w for a workspace of golden %s: no host that runs workspaces on its "+
				"store, with its fingerprint%s, has %d vCPU and %s free", ErrNoCapacity, golden.ID,
				a.guestWords(), golden.VCPU, golden.Memory)
		}

		wsID, err := newLeaseID()
		if err != nil {
			return err
		}

		computeID, err := newLeaseID()
		if err != nil {
			return err
		}

		now := ts(a.now())

		network, err := req.Network.Encode()
		if err != nil {
			return err
		}

		ws = workspace.Workspace{
			ID: wsID, Owner: req.Owner, Organisation: req.Organisation, OwnerID: req.OwnerID,
			OrganisationID: req.OrganisationID, Repository: req.Repository, RepositoryID: req.RepositoryID,
			Name: req.Name, GoldenID: golden.ID, Volume: workspace.VolumeName(wsID), Network: network,
			VolumeHolder: computeID, State: workspace.StateCreating, CurrentCompute: computeID,
			ForkedFrom: req.ForkedFrom, ForkView: req.View, Branch: req.Branch,
			CreatedBy: req.CreatedBy, CreatedAt: now, UpdatedAt: now, Ref: req.Ref,
			Conversation: req.Conversation, ConversationResumed: req.ConversationResumed,
			ResumeHome: req.ResumeHome,
		}

		// A CREATE'S CHECKOUT IS CLONED; A FORK'S IS ITS SOURCE'S COPY (#1150).
		if req.ForkedFrom == "" {
			ws.Clone = workspace.ClonePending
		}

		if err := q.InsertWorkspace(ctx, ledgerdb.InsertWorkspaceParams{
			ID: ws.ID, Owner: ws.Owner, Organisation: ws.Organisation, Repository: ws.Repository,
			Name: ws.Name, GoldenID: ws.GoldenID, Volume: ws.Volume, VolumeHolder: ws.VolumeHolder,
			State: string(ws.State), CurrentCompute: ws.CurrentCompute, ForkedFrom: ws.ForkedFrom,
			ForkView: ws.ForkView, Branch: ws.Branch, CreatedBy: ws.CreatedBy, CreatedAt: now, UpdatedAt: now,
			OwnerID: ws.OwnerID, OrganisationID: ws.OrganisationID, RepositoryID: ws.RepositoryID,
			Network: ws.Network, Ref: ws.Ref, CloneState: string(ws.Clone),
			Conversation: ws.Conversation, ConversationResumed: boolInt(ws.ConversationResumed),
			ResumeHome: ws.ResumeHome,
		}); err != nil {
			return fmt.Errorf("alloc: record workspace %s: %w", ws.Name, err)
		}

		compute = workspace.Compute{
			ID: computeID, Kind: workspace.KindWorkspace, WorkspaceID: wsID, GoldenID: golden.ID,
			Node: node, Site: site, Provider: golden.Provider, StoreID: golden.StoreID,
			VCPU: cost.vcpu, Memory: cost.memory, Phase: workspace.PhasePlaced, CreatedAt: now,
		}

		return insertComputeTx(ctx, q, compute)
	}()

	return ws, compute, err
}

// goldenFingerprintHosts is the hosts whose fingerprint for the golden's image, asked
// under their current registration, is the golden's.
func goldenFingerprintHosts(ctx context.Context, q state.ReadOps, golden workspace.Golden) (map[string]bool, error) {
	rows, err := q.ListNodeFingerprintsFor(ctx, golden.Image)
	if err != nil {
		return nil, fmt.Errorf("alloc: read the hosts' fingerprints for %s: %w", golden.Image, err)
	}

	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		if golden.Evidence.Fingerprint != "" && row.Fingerprint == golden.Evidence.Fingerprint {
			out[row.Node] = true
		}
	}

	return out, nil
}

// ForkWorkspace records a fork of a running workspace: a new workspace of the same
// owner from the source's golden, and the view of the source's checkout it copies
// (ADR-017, "fork is a new workspace for the same owner"), in one transaction with
// the read of the source, so a fork never exists without its view, nor a view of a
// source that stopped running before it was recorded. The view is taken on the
// source's host; the fork's compute is placed like any create. provedOwner and
// provedOrganisation are the ids the caller proved may write to the source's
// repository, read before this transaction because a proof asks GitHub; the source
// must be theirs (#512).
func (a *Allocator) ForkWorkspace(ctx context.Context, sourceID, name, branch, by string, maxPerOwner int,
	proved ProvedOwner,
) (
	workspace.Workspace, workspace.Compute, workspace.View, error,
) {
	if err := workspace.CheckName(name); err != nil {
		return workspace.Workspace{}, workspace.Compute{}, workspace.View{}, fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
	}

	if branch == "" {
		branch = "billet/" + name
	}

	var (
		ws      workspace.Workspace
		compute workspace.Compute
		view    workspace.View
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		source, err := readWorkspaceTx(ctx, q, sourceID)
		if err != nil {
			return err
		}

		if source.State != workspace.StateRunning || source.CurrentCompute == "" {
			return fmt.Errorf("%w: workspace %s is %s, and only a running workspace has a checkout to fork",
				ErrWorkspaceRefused, source.ID, source.ShownState())
		}

		// THE FORK BELONGS TO THE SOURCE'S OWNER, BY THE IDS THE CALLER PROVED: a
		// source recorded before its ids were is one nobody can prove anything about.
		if source.OwnerID <= 0 || source.OrganisationID <= 0 || source.RepositoryID <= 0 {
			return fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids, so nothing can prove "+
				"they may still write to %s", ErrWorkspaceRefused, source.ID, source.Repository)
		}

		if (ProvedOwner{User: source.OwnerID, Organisation: source.OrganisationID,
			Repository: source.RepositoryID}) != proved {
			return fmt.Errorf("%w: workspace %s belongs to user %d of organisation %d on repository %d, and the "+
				"proof was of user %d of organisation %d on repository %d", ErrWorkspaceRefused, source.ID,
				source.OwnerID, source.OrganisationID, source.RepositoryID, proved.User, proved.Organisation,
				proved.Repository)
		}

		// A FORK REACHES WHAT ITS SOURCE DOES, AND NO MORE: its network is the source's,
		// and a source recorded with none has nothing a fork could be given. ITS LIST IS
		// ADMITTED NOW, so it keeps room for its coding agents' hosts (#1230): a source an
		// earlier billet recorded past a workspace's bound is read, and never forked.
		network, err := workspace.ParseNetwork(source.Network)
		if err != nil {
			return fmt.Errorf("%w: workspace %s: %w", ErrWorkspaceRefused, source.ID, err)
		}

		if err := network.Check(); err != nil {
			return fmt.Errorf("%w: a fork of workspace %s, whose network an earlier billet recorded: %w",
				ErrWorkspaceRefused, source.ID, err)
		}

		srcCompute, err := readComputeTx(ctx, q, source.CurrentCompute)
		if err != nil {
			return err
		}

		// THE VIEW IS TAKEN ON THE SOURCE'S HOST, so only one that takes views is asked:
		// refused before the fork or its view is recorded (#1070). The fork itself is placed
		// on whichever host can run it, a full one's only where every public destination is
		// applied (createWorkspaceTx, from its network).
		if err := hostForks(ctx, tx, srcCompute.Node, "take a view of a workspace's checkout",
			WorkspaceRecoveryWireVersion); err != nil {
			return err
		}

		viewID, err := newLeaseID()
		if err != nil {
			return err
		}

		ws, compute, err = a.createWorkspaceTx(ctx, tx, CreateRequest{
			Owner: source.Owner, Organisation: source.Organisation, OwnerID: source.OwnerID,
			OrganisationID: source.OrganisationID, Repository: source.Repository, RepositoryID: source.RepositoryID,
			Name: name, GoldenID: source.GoldenID, CreatedBy: by, MaxPerOwner: maxPerOwner,
			ForkedFrom: source.ID, View: viewID, Branch: branch, Network: network,
		})
		if err != nil {
			return err
		}

		view = workspace.View{
			ID: viewID, WorkspaceID: source.ID, ComputeID: srcCompute.ID, Node: srcCompute.Node,
			StoreID: srcCompute.StoreID, ForWorkspace: ws.ID, State: workspace.ViewTaking,
			CreatedAt: ts(a.now()),
		}

		if err := q.InsertWorkspaceView(ctx, ledgerdb.InsertWorkspaceViewParams{
			ID: view.ID, WorkspaceID: view.WorkspaceID, ComputeID: view.ComputeID, Node: view.Node,
			StoreID: view.StoreID, ForWorkspace: view.ForWorkspace, CreatedAt: view.CreatedAt,
		}); err != nil {
			return fmt.Errorf("alloc: record fork view: %w", err)
		}

		return nil
	})
	if err != nil {
		return workspace.Workspace{}, workspace.Compute{}, workspace.View{}, err
	}

	return ws, compute, view, nil
}

// RequestWorkspace records an explicit request that names a workspace, made by its
// owner or an operator. It is the only thing that may lead to a suspend, a resume or
// a deletion (ADR-017): idle time never does.
func (a *Allocator) RequestWorkspace(ctx context.Context, id string, req workspace.Request, by string) error {
	return a.requestWorkspace(ctx, id, req, by, false)
}

// RequestRemoval records a destroy, guarded when it is its owner's removal without
// discard (#1039): carried out only once its guest, every write to its checkout held,
// reports the checkout saved (Workspace.GuardedRemoval). A guarded removal is taken only
// by a running workspace with no other request outstanding, so one refused when it is
// carried out takes no suspend or resume down with it. An unguarded removal (discard, an
// operator's, billet's own) outranks every other request, a guarded removal outstanding
// among them; a guarded one asked while any removal is outstanding is that one.
func (a *Allocator) RequestRemoval(ctx context.Context, id, by string, guarded bool) error {
	return a.requestWorkspace(ctx, id, workspace.RequestDestroy, by, guarded)
}

func (a *Allocator) requestWorkspace(ctx context.Context, id string, req workspace.Request, by string,
	guarded bool,
) error {
	if req == workspace.RequestNone || !req.Valid() {
		return fmt.Errorf("%w: %q is not a request", ErrWorkspaceRefused, req)
	}

	if guarded && req != workspace.RequestDestroy {
		return fmt.Errorf("%w: only a removal is guarded", ErrWorkspaceRefused)
	}

	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a request names who made it", ErrWorkspaceRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		// THE SAME REQUEST AGAIN IS THE SAME ACT while the workspace is carrying it
		// out, and so is a destroy of a workspace already being destroyed: nothing
		// more is recorded, so who asked first, and when, stands, and the epoch does
		// not move. A request left on a workspace that can no longer carry it out (one
		// that needs recovery) is no act, and asking again is refused below. AN
		// UNGUARDED REMOVAL OVER A GUARDED ONE NOT YET UNDER WAY is not the same act: it
		// lifts the guard.
		upgrade := req == workspace.RequestDestroy && !guarded && ws.GuardedRemoval() &&
			ws.State != workspace.StateDestroying
		if carries(ws, req) && !upgrade {
			return nil
		}

		if guarded {
			switch {
			case ws.State != workspace.StateRunning:
				return fmt.Errorf("%w: %w: workspace %s is %s; remove it with discard", ErrWorkspaceRefused,
					ErrRemovalUnread, ws.ID, ws.ShownState())
			case ws.Request != workspace.RequestNone:
				return fmt.Errorf("%w: workspace %s has a %s request outstanding; wait for it, or remove it with "+
					"discard", ErrWorkspaceRefused, ws.ID, ws.Request)
			}
		}

		allowed := false

		switch req {
		case workspace.RequestSuspend:
			allowed = ws.State == workspace.StateRunning

			// ONLY WHERE A SUSPEND CAN BE CARRIED OUT, refused before it is recorded: a
			// request on a host that cannot would be asked of it for ever (#1070).
			if allowed {
				c, err := readComputeTx(ctx, q, ws.CurrentCompute)
				if err != nil {
					return err
				}

				if err := hostSuspends(ctx, tx, c.Node, "suspend a workspace", max(SuspendsWireVersion, WorkspaceWireVersion)); err != nil {
					return err
				}

				if err := suspensionSealable(ctx, tx); err != nil {
					return err
				}
			}
		case workspace.RequestResume:
			allowed = ws.State == workspace.StateSuspended
		case workspace.RequestDestroy:
			allowed = !ws.State.Terminal()
		}

		if !allowed {
			return fmt.Errorf("%w: workspace %s is %s, which does not take a %s request",
				ErrWorkspaceRefused, ws.ID, ws.ShownState(), req)
		}

		// A DESTROY OUTRANKS ANY OTHER REQUEST: deleting is always allowed, and an
		// outstanding suspend or resume would otherwise hold it out.
		if req == workspace.RequestDestroy && ws.Request != workspace.RequestNone &&
			ws.Request != workspace.RequestDestroy {
			if _, err := q.SetWorkspaceState(ctx, setStateParams(ws, ws.State, a.now())); err != nil {
				return fmt.Errorf("alloc: clear the earlier request of %s: %w", ws.ID, err)
			}
		}

		rows, err := q.RequestWorkspace(ctx, ledgerdb.RequestWorkspaceParams{
			ID: ws.ID, Request: string(req), RequestedBy: by, RequestedAt: ts(a.now()),
			RequestGuarded: boolInt(guarded),
		})
		if err != nil {
			return fmt.Errorf("alloc: record the %s request for %s: %w", req, ws.ID, err)
		}

		// A REMOVAL FORGETS THE BRANCH ITS GUEST CLAIMED BEFORE (#1037), in the transaction
		// that accepts it, so a claim from an earlier refused removal is never what a resume
		// clones once the guest has moved on; what the guest says now is recorded after, and
		// a record that never comes leaves none, so a resume asks for its ref. One lifting a
		// guarded removal keeps the claim that removal's read recorded moments before.
		if req == workspace.RequestDestroy && !upgrade {
			if _, err := q.SetWorkspaceCheckoutBranch(ctx, ledgerdb.SetWorkspaceCheckoutBranchParams{
				ID: ws.ID, CheckoutBranch: "",
			}); err != nil {
				return fmt.Errorf("alloc: forget workspace %s's checkout branch: %w", ws.ID, err)
			}
		}

		if rows == 0 {
			return fmt.Errorf("%w: workspace %s already has a %s request outstanding",
				ErrWorkspaceRefused, ws.ID, ws.Request)
		}

		// A REQUEST IS SOMEONE USING IT.
		return recordActivityTx(ctx, q, ws.ID, ts(a.now()))
	})
}

// setStateParams is the write that keeps everything of a workspace but its state
// and clears its request.
func setStateParams(ws workspace.Workspace, to workspace.State, now time.Time) ledgerdb.SetWorkspaceStateParams {
	return ledgerdb.SetWorkspaceStateParams{
		ID: ws.ID, Epoch: ws.Epoch, State: string(to), CurrentCompute: ws.CurrentCompute,
		VolumeHolder: ws.VolumeHolder, Request: "", Recovery: ws.Recovery, ForkView: ws.ForkView,
		UpdatedAt: ts(now.UTC()), DestroyedAt: ws.DestroyedAt,
	}
}

// WorkspaceChange is one fenced move of a workspace, and what moves with it.
type WorkspaceChange struct {
	ID    string
	Epoch int64
	To    workspace.State
	// Answers is the request this move carries out, cleared when it is the one
	// outstanding. Any other request is kept: a destroy recorded while a start or a
	// suspend was in flight outlives that operation's end.
	Answers        workspace.Request
	CurrentCompute *string
	VolumeHolder   *string
	Recovery       *string

	// saved is the proof a guarded removal's destroy is begun on (DestroySavedStopped):
	// without it, no move begins one.
	saved bool
}

// MoveWorkspace moves a workspace, fenced on the epoch it was read at, along the
// written state machine.
func (a *Allocator) MoveWorkspace(ctx context.Context, ch WorkspaceChange) error {
	// DESTROYED ONLY BY FinishDestroy, which records how its storage was settled and shreds
	// its generations' key in the same transaction (#514): a move there that did neither
	// would leave a key opening every suspension it made.
	if ch.To == workspace.StateDestroyed {
		return fmt.Errorf("%w: workspace %s is destroyed only once its storage is settled (FinishDestroy)",
			ErrBadTransition, ch.ID)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return a.moveWorkspaceTx(ctx, state.WriteQueries(tx), ch)
	})
}

func (a *Allocator) moveWorkspaceTx(ctx context.Context, q state.WriteOps, ch WorkspaceChange) error {
	ws, err := readWorkspaceTx(ctx, q, ch.ID)
	if err != nil {
		return err
	}

	if ws.Epoch != ch.Epoch {
		return fmt.Errorf("%w: workspace %s is at epoch %d, not %d", ErrFenced, ws.ID, ws.Epoch, ch.Epoch)
	}

	if ws.State != ch.To && !workspaceMayMove(ws.State, ch.To) {
		return fmt.Errorf("%w: workspace %s: %s -> %s", ErrBadTransition, ws.ID, ws.State, ch.To)
	}

	// A GUARDED REMOVAL IS BEGUN ONLY ON ITS PROOF (#1039), whatever asks for the move: its
	// VMM is stopped only once its checkout is proved saved.
	if ch.To == workspace.StateDestroying && ws.State != workspace.StateDestroying && ws.GuardedRemoval() && !ch.saved {
		return fmt.Errorf("%w: workspace %s's removal is carried out only on a saved checkout",
			ErrWorkspaceRefused, ws.ID)
	}

	p := setStateParams(ws, ch.To, a.now())
	if ch.Answers == workspace.RequestNone || ws.Request != ch.Answers {
		p.Request = string(ws.Request)
	}

	if ch.CurrentCompute != nil {
		p.CurrentCompute = *ch.CurrentCompute
	}

	if ch.VolumeHolder != nil {
		p.VolumeHolder = *ch.VolumeHolder
	}

	if ch.Recovery != nil {
		p.Recovery = *ch.Recovery
	}

	if ch.To == workspace.StateDestroyed {
		p.DestroyedAt = ts(a.now())
	}

	rows, err := q.SetWorkspaceState(ctx, p)
	if err != nil {
		return fmt.Errorf("alloc: move workspace %s to %s: %w", ws.ID, ch.To, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: workspace %s moved while it was being changed", ErrFenced, ws.ID)
	}

	return nil
}

// insertComputeTx records a compute lease, charged from this write.
func insertComputeTx(ctx context.Context, q state.WriteOps, c workspace.Compute) error {
	if err := q.InsertWorkspaceCompute(ctx, ledgerdb.InsertWorkspaceComputeParams{
		ID: c.ID, Kind: string(c.Kind), WorkspaceID: c.WorkspaceID, GoldenID: c.GoldenID,
		GenerationID: c.GenerationID, Node: c.Node, Site: c.Site, Provider: string(c.Provider),
		StoreID: c.StoreID, Vcpu: int64(c.VCPU), Memory: int64(c.Memory), Phase: string(c.Phase),
		CreatedAt: c.CreatedAt,
	}); err != nil {
		return fmt.Errorf("alloc: record workspace compute %s: %w", c.ID, err)
	}

	return nil
}

// MarkComputeLaunching records that the compute's host is being asked to start it,
// by the node process that will take the command. Asking again under the same
// process is the same act.
func (a *Allocator) MarkComputeLaunching(ctx context.Context, id string, epoch int64, incarnation string) (int64, error) {
	var next int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		if c.Phase == workspace.PhaseLaunching && c.HolderIncarnation == incarnation {
			next = c.Epoch

			return nil
		}

		// A GOLDEN BUILD STAYS WITH THE PROCESS IT WAS HANDED TO: its evidence is
		// accepted only from that process, and another that found its VMM running would
		// vouch for compute it never started.
		if c.Phase == workspace.PhaseLaunching && c.Kind == workspace.KindGoldenBuild && c.HolderIncarnation != "" {
			return fmt.Errorf("%w: golden build %s was handed to process %s, not %s", ErrEvidenceRefused, id,
				c.HolderIncarnation, incarnation)
		}

		// A WORKSPACE'S START ASKED AGAIN OF ANOTHER PROCESS, after the one that took it
		// was replaced: the new process is the one whose answer about it is recorded
		// from now on.
		if c.Phase != workspace.PhaseLaunching && !computeMayMove(c.Phase, workspace.PhaseLaunching) {
			return fmt.Errorf("%w: compute %s: %s -> %s", ErrBadTransition, id, c.Phase, workspace.PhaseLaunching)
		}

		c.Phase, c.HolderIncarnation, c.LaunchedAt = workspace.PhaseLaunching, incarnation, ts(a.now())

		next, err = setComputeTx(ctx, q, c)
		if err != nil {
			return err
		}

		// HANDED TO A HOST, RECORDED ONCE AND NEVER CLEARED (#1085): an unattempted answer
		// to a later attempt clears launched_at, but this one may have claimed its
		// checkout.
		if c.Kind == workspace.KindWorkspace && c.WorkspaceID != "" {
			if err := q.RecordWorkspaceDispatch(ctx, ledgerdb.RecordWorkspaceDispatchParams{
				WorkspaceID: c.WorkspaceID, FirstAt: c.LaunchedAt,
			}); err != nil {
				return fmt.Errorf("alloc: record that a start of workspace %s was handed to a host: %w",
					c.WorkspaceID, err)
			}
		}

		return nil
	})

	return next, err
}

// MarkComputeUnattempted records a start the node declined before asking its provider
// for anything, which proves nothing began: the compute goes back to placed, still
// charged, to be started again. A resume's generation stays claimed for it.
func (a *Allocator) MarkComputeUnattempted(ctx context.Context, id string, epoch int64) error {
	_, err := a.moveCompute(ctx, id, epoch, workspace.PhasePlaced, func(c *workspace.Compute) {
		c.HolderIncarnation, c.LaunchedAt = "", ""
	})

	return err
}

// MarkComputeRunning records that the compute's host said it runs.
func (a *Allocator) MarkComputeRunning(ctx context.Context, id string, epoch int64) (int64, error) {
	return a.moveCompute(ctx, id, epoch, workspace.PhaseRunning, func(*workspace.Compute) {})
}

// MarkComputeStopping records that the compute's host was asked to stop it.
func (a *Allocator) MarkComputeStopping(ctx context.Context, id string, epoch int64) (int64, error) {
	return a.moveCompute(ctx, id, epoch, workspace.PhaseStopping, func(c *workspace.Compute) {
		if c.StoppingAt == "" {
			c.StoppingAt = ts(a.now())
		}
	})
}

// MarkComputeRefused records a launch whose result proved nothing started, which
// ends its charge. A launch whose result was lost or ambiguous is never refused: it
// may be running, and it stays charged until something proves it gone.
//
// goldenAbsent records, in the same transaction, that the compute's host no longer
// holds the golden it was to restore: the reason its start proved nothing.
func (a *Allocator) MarkComputeRefused(ctx context.Context, id string, epoch int64, detail string,
	goldenAbsent bool,
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if goldenAbsent && c.GoldenID != "" &&
			(c.Kind == workspace.KindWorkspace || c.Kind == workspace.KindBrowserSession) {
			if err := q.UpsertGoldenCopy(ctx, ledgerdb.UpsertGoldenCopyParams{
				GoldenID: c.GoldenID, Node: c.Node, State: string(workspace.CopyRemoved), UpdatedAt: ts(a.now()),
			}); err != nil {
				return fmt.Errorf("alloc: record golden %s gone from %s: %w", c.GoldenID, c.Node, err)
			}
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		if !computeMayMove(c.Phase, workspace.PhaseRefused) {
			return fmt.Errorf("%w: compute %s: %s -> %s", ErrBadTransition, id, c.Phase, workspace.PhaseRefused)
		}

		c.Phase, c.Detail, c.GoneAt = workspace.PhaseRefused, boundDetail(detail), ts(a.now())

		if _, err := setComputeTx(ctx, q, c); err != nil {
			return err
		}

		return a.afterComputeEndedTx(ctx, q, c)
	})
}

// MarkComputeGone records a proof that a compute is gone, which ends its charge. It
// is the only way capacity a workspace held comes back, and it refuses a missing
// proof (ErrNoProof): a timer, a silent host and a requested teardown are none.
//
// An operator's assertion is accepted only for a compute on a host an operator has
// already taken out of the fleet, the one case a proof can never arrive for.
func (a *Allocator) MarkComputeGone(ctx context.Context, id string, epoch int64, proof workspace.GoneProof, operator string) error {
	if !proof.Valid() {
		return fmt.Errorf("%w: %q is not a proof", ErrNoProof, proof)
	}

	if proof == workspace.ProofOperatorForced && strings.TrimSpace(operator) == "" {
		return fmt.Errorf("%w: an operator's assertion names the operator", ErrNoProof)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if c.Phase == workspace.PhaseGone {
			return nil
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		return a.markComputeGoneTx(ctx, q, c, proof, operator)
	})
}

// markComputeGoneTx records c gone on proof, read at its epoch in this transaction, and
// carries what its end decides.
func (a *Allocator) markComputeGoneTx(ctx context.Context, q state.WriteOps, c workspace.Compute,
	proof workspace.GoneProof, operator string,
) error {
	if !computeMayMove(c.Phase, workspace.PhaseGone) {
		return fmt.Errorf("%w: compute %s: %s -> %s", ErrBadTransition, c.ID, c.Phase, workspace.PhaseGone)
	}

	// AN OPERATOR'S ASSERTION COUNTS ONLY FOR A HOST AN OPERATOR DECOMMISSIONED, the one
	// case a proof can never arrive for. Not for one that is merely not live: a
	// control-plane start marks every host not live until it registers again, which is
	// could-not-tell. A decommission does not wait on workspace computes, so it is the
	// way out for a machine that never comes back.
	if proof == workspace.ProofOperatorForced {
		if err := operatorMayAssertTx(ctx, q, c.Node); err != nil {
			return err
		}
	}

	c.Phase, c.GoneAt, c.GoneProof, c.Operator = workspace.PhaseGone, ts(a.now()), proof, operator

	if _, err := setComputeTx(ctx, q, c); err != nil {
		return err
	}

	return a.afterComputeEndedTx(ctx, q, c)
}

// operatorMayAssertTx refuses an operator's assertion that a compute is gone unless
// its host was decommissioned. A host the ledger cannot read is could-not-tell.
func operatorMayAssertTx(ctx context.Context, q state.ReadOps, node string) error {
	at, err := q.ReadNodeDecommissionedAt(ctx, node)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: host %s is not one this deployment registered, so nothing says it is gone",
			ErrNoProof, node)
	case err != nil:
		return fmt.Errorf("alloc: read whether %s was decommissioned: %w", node, err)
	case at == "":
		return fmt.Errorf("%w: host %s is still in the fleet; an operator may assert a compute gone only on a "+
			"host it has decommissioned (`billet decommission`, which a workspace compute does not hold back)",
			ErrNoProof, node)
	}

	return nil
}

// afterComputeEndedTx carries what a compute's end decides, in the transaction that
// recorded the proof: a generation whose source is now proved gone becomes eligible,
// a suspension completes, a deletion finishes, and a golden whose builder never
// reported evidence fails.
func (a *Allocator) afterComputeEndedTx(ctx context.Context, q state.WriteOps, c workspace.Compute) error {
	// A BROWSER SESSION ENDS WITH ITS COMPUTE'S PROOF, and is no workspace's (#1022).
	if c.Kind == workspace.KindBrowserSession {
		return a.sessionEndedTx(ctx, q, c)
	}

	if c.Kind == workspace.KindGoldenBuild {
		golden, err := readGoldenTx(ctx, q, c.GoldenID)
		if errors.Is(err, ErrGoldenNotFound) {
			return nil
		}

		if err != nil {
			return err
		}

		if golden.State == workspace.GoldenBuilding {
			_, err := q.SetGoldenState(ctx, ledgerdb.SetGoldenStateParams{
				ID: golden.ID, FromState: string(workspace.GoldenBuilding), ToState: string(workspace.GoldenFailed),
				Detail: "its builder ended before it reported what it captured",
			})
			if err != nil {
				return fmt.Errorf("alloc: fail golden %s: %w", golden.ID, err)
			}
		}

		return nil
	}

	gens, err := q.ListWorkspaceGenerations(ctx, c.WorkspaceID)
	if err != nil {
		return fmt.Errorf("alloc: read the generations of %s: %w", c.WorkspaceID, err)
	}

	eligible := ""

	for idx := range gens {
		g := &gens[idx]
		if g.SourceCompute != c.ID {
			continue
		}

		switch workspace.GenerationState(g.State) {
		case workspace.GenerationComplete:
			// A GENERATION RUNS ONLY ONCE ITS SOURCE CANNOT (ADR-017), and this is the
			// proof it cannot.
			if _, err := q.SetWorkspaceGenerationState(ctx, ledgerdb.SetWorkspaceGenerationStateParams{
				ID: g.ID, FromState: string(workspace.GenerationComplete), ToState: string(workspace.GenerationEligible),
			}); err != nil {
				return fmt.Errorf("alloc: make generation %s eligible: %w", g.ID, err)
			}

			eligible = g.ID
		case workspace.GenerationWriting:
			// The source ended before the suspend recorded the generation complete, so
			// nothing proves the generation whole.
			if _, err := q.SetWorkspaceGenerationState(ctx, ledgerdb.SetWorkspaceGenerationStateParams{
				ID: g.ID, FromState: string(workspace.GenerationWriting), ToState: string(workspace.GenerationInvalid),
				Detail: "its source ended before it was recorded complete",
			}); err != nil {
				return fmt.Errorf("alloc: invalidate generation %s: %w", g.ID, err)
			}
		}
	}

	ws, err := readWorkspaceTx(ctx, q, c.WorkspaceID)
	if errors.Is(err, ErrWorkspaceNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	none := ""

	switch {
	// A DELETION IS FINISHED BY FinishDestroy, once the workspace's storage is
	// discarded too: the last compute's proof is not the end of what it holds.
	case ws.State == workspace.StateDestroying:
		return nil

	case ws.CurrentCompute != c.ID:
		return nil

	case ws.State == workspace.StateSuspending && eligible != "":
		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: ws.Epoch,
			To: workspace.StateSuspended, CurrentCompute: &none, VolumeHolder: &eligible,
			Answers: workspace.RequestSuspend})

	case ws.State == workspace.StateCreating && c.Phase == workspace.PhaseRefused:
		// A RESTORE THAT PROVABLY NEVER STARTED leaves a workspace that never ran, and
		// may have left its volume: it is destroyed, its storage discarded on its host
		// before it is terminal, and an outstanding destroy is answered by that.
		reason := "its restore never started: " + boundDetail(c.Detail)

		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: ws.Epoch,
			To: workspace.StateDestroying, CurrentCompute: &none, Recovery: &reason})

	case ws.State == workspace.StateRunning, ws.State == workspace.StateResuming,
		ws.State == workspace.StateCreating, ws.State == workspace.StateSuspending:
		// A RUNNING WORKSPACE WHOSE VMM ENDED WITHOUT A SUSPENSION IS NOT SUSPENDED,
		// and a resume whose VMM ended after it may have run cannot run its
		// generation again: either needs a person's decision.
		reason := fmt.Sprintf("its compute %s ended while it was %s", c.ID, ws.State)

		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: ws.Epoch,
			To: workspace.StateNeedsRecovery, CurrentCompute: &none, Recovery: &reason})
	}

	return nil
}

// moveCompute moves a compute lease along its state machine, fenced on its epoch.
func (a *Allocator) moveCompute(ctx context.Context, id string, epoch int64, to workspace.Phase,
	edit func(*workspace.Compute),
) (int64, error) {
	var next int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		if c.Phase == to {
			next = c.Epoch

			return nil
		}

		if !computeMayMove(c.Phase, to) {
			return fmt.Errorf("%w: compute %s: %s -> %s", ErrBadTransition, id, c.Phase, to)
		}

		c.Phase = to
		edit(&c)

		next, err = setComputeTx(ctx, q, c)

		return err
	})

	return next, err
}

// setComputeTx writes a compute lease's phase and facts, fenced on the epoch it
// carries, and answers its next epoch.
func setComputeTx(ctx context.Context, q state.WriteOps, c workspace.Compute) (int64, error) {
	rows, err := q.SetWorkspaceComputePhase(ctx, ledgerdb.SetWorkspaceComputePhaseParams{
		ID: c.ID, Epoch: c.Epoch, Phase: string(c.Phase), HolderIncarnation: c.HolderIncarnation,
		LaunchedAt: c.LaunchedAt, StoppingAt: c.StoppingAt, GoneAt: c.GoneAt,
		GoneProof: string(c.GoneProof), Operator: c.Operator, Detail: c.Detail,
	})
	if err != nil {
		return 0, fmt.Errorf("alloc: move compute %s to %s: %w", c.ID, c.Phase, err)
	}

	if rows == 0 {
		return 0, fmt.Errorf("%w: compute %s moved while it was being changed", ErrFenced, c.ID)
	}

	return c.Epoch + 1, nil
}

// BeginSuspend answers a suspend request: the workspace moves to suspending and a
// generation of its running compute is opened for writing. At most one generation
// is written at a time (the ledger's unique index).
func (a *Allocator) BeginSuspend(ctx context.Context, id string, epoch int64) (workspace.Generation, error) {
	var (
		gen        workspace.Generation
		unsealable error
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		if ws.Request != workspace.RequestSuspend || ws.State != workspace.StateRunning {
			return fmt.Errorf("%w: workspace %s is %s with request %q; a suspend needs a running "+
				"workspace and a suspend request", ErrWorkspaceRefused, ws.ID, ws.State, ws.Request)
		}

		c, err := readComputeTx(ctx, q, ws.CurrentCompute)
		if err != nil {
			return err
		}

		if c.Phase != workspace.PhaseRunning {
			return fmt.Errorf("%w: workspace %s's compute is %s, not running", ErrWorkspaceRefused, ws.ID, c.Phase)
		}

		// AND AGAIN WHERE THE GENERATION WOULD BE MADE, in its transaction: a host that
		// registered since the request saying it no longer suspends is asked nothing; nor is one
		// that could not resume it, below WorkspaceWireVersion (#1320).
		if err := hostSuspends(ctx, tx, c.Node, "suspend a workspace", max(SuspendsWireVersion, WorkspaceWireVersion)); err != nil {
			return err
		}

		// A SUSPEND NOTHING CAN SEAL IS ANSWERED, NOT HELD (#514): one an earlier billet
		// recorded on a ledger with no sealing key would otherwise stand for ever, and its
		// running workspace go without its renewals. Answered in this transaction, the
		// workspace running on, and refused after it commits.
		if err := suspensionSealable(ctx, tx); errors.Is(err, ErrWorkspaceRefused) {
			unsealable = err

			return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: id, Epoch: epoch, To: workspace.StateRunning,
				Answers: workspace.RequestSuspend})
		} else if err != nil {
			return err
		}

		genID, err := newLeaseID()
		if err != nil {
			return err
		}

		gen = workspace.Generation{
			ID: genID, WorkspaceID: ws.ID, SourceCompute: c.ID, Node: c.Node, StoreID: c.StoreID,
			State: workspace.GenerationWriting, CreatedAt: ts(a.now()),
		}

		if err := q.InsertWorkspaceGeneration(ctx, ledgerdb.InsertWorkspaceGenerationParams{
			ID: gen.ID, WorkspaceID: gen.WorkspaceID, SourceCompute: gen.SourceCompute, Node: gen.Node,
			StoreID: gen.StoreID, CreatedAt: gen.CreatedAt,
		}); err != nil {
			return fmt.Errorf("alloc: open a generation of %s: %w", ws.ID, err)
		}

		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: epoch,
			To: workspace.StateSuspending})
	})

	if err == nil && unsealable != nil {
		return workspace.Generation{}, unsealable
	}

	return gen, err
}

// CompleteGeneration records what a suspend captured, durably, from writing only.
// The evidence must describe this generation of this workspace and its source. It
// does not make the generation eligible: only the proof its source is gone does.
func (a *Allocator) CompleteGeneration(ctx context.Context, id string, ev workspace.GenerationEvidence) error {
	if missing := ev.Complete(); missing != "" {
		return fmt.Errorf("%w: generation %s's evidence has no %s", ErrEvidenceRefused, id, missing)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		g, err := readGenerationTx(ctx, q, id)
		if err != nil {
			return err
		}

		if ev.Generation != g.ID || ev.Workspace != g.WorkspaceID || ev.Source != g.SourceCompute {
			return fmt.Errorf("%w: the evidence names generation %s of %s from %s, and the ledger's is %s "+
				"of %s from %s", ErrEvidenceRefused, ev.Generation, ev.Workspace, ev.Source, g.ID,
				g.WorkspaceID, g.SourceCompute)
		}

		if g.State == workspace.GenerationComplete && g.Evidence == ev {
			return nil
		}

		rows, err := q.CompleteWorkspaceGeneration(ctx, ledgerdb.CompleteWorkspaceGenerationParams{
			ID: g.ID, Fingerprint: ev.Fingerprint, RecordDigest: ev.Record, StateDigest: ev.State,
			MemoryDigest: ev.Memory, SystemSnap: ev.SystemSnap, VolumeSnap: ev.VolumeSnap,
			CompletedAt: ts(a.now()),
		})
		if err != nil {
			return fmt.Errorf("alloc: complete generation %s: %w", g.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: generation %s is %s, and only one being written is completed",
				ErrEvidenceRefused, g.ID, g.State)
		}

		return nil
	})
}

// AbortSuspend records a suspend that failed. The generation is made unloadable
// first, under the same fence a claim takes, and the workspace goes back to running
// only when the node proved its original VMM resumed; otherwise it needs recovery,
// its capacity still charged.
func (a *Allocator) AbortSuspend(ctx context.Context, id string, epoch int64, genID string, resumed bool, detail string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		g, err := readGenerationTx(ctx, q, genID)
		if err != nil {
			return err
		}

		if g.WorkspaceID != id {
			return fmt.Errorf("%w: generation %s is not %s's", ErrWorkspaceRefused, genID, id)
		}

		if g.State == workspace.GenerationWriting || g.State == workspace.GenerationComplete {
			if _, err := q.SetWorkspaceGenerationState(ctx, ledgerdb.SetWorkspaceGenerationStateParams{
				ID: g.ID, FromState: string(g.State), ToState: string(workspace.GenerationInvalid),
				Detail: boundDetail(detail),
			}); err != nil {
				return fmt.Errorf("alloc: invalidate generation %s: %w", g.ID, err)
			}
		}

		if resumed {
			return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: id, Epoch: epoch, To: workspace.StateRunning,
				Answers: workspace.RequestSuspend})
		}

		reason := "a suspend failed and the original VMM was not proved resumed: " + boundDetail(detail)

		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: id, Epoch: epoch,
			To: workspace.StateNeedsRecovery, Recovery: &reason})
	})
}

// BeginResume answers a resume request: the newest eligible generation is claimed,
// and a compute for it is placed and charged on the host that holds it, in one
// transaction. A claim is never undone, so a generation runs at most once, however
// many times a resume is retried or its answer lost (ADR-017).
func (a *Allocator) BeginResume(ctx context.Context, id string, epoch int64) (workspace.Compute, workspace.Generation, error) {
	var compute workspace.Compute

	var gen workspace.Generation

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		if ws.Epoch != epoch {
			return fmt.Errorf("%w: workspace %s is at epoch %d, not %d", ErrFenced, ws.ID, ws.Epoch, epoch)
		}

		if ws.Request != workspace.RequestResume || ws.State != workspace.StateSuspended {
			return fmt.Errorf("%w: workspace %s is %s with request %q; a resume needs a suspended "+
				"workspace and a resume request", ErrWorkspaceRefused, ws.ID, ws.State, ws.Request)
		}

		rows, err := q.ListWorkspaceGenerations(ctx, ws.ID)
		if err != nil {
			return fmt.Errorf("alloc: read the generations of %s: %w", ws.ID, err)
		}

		found := false

		for i := len(rows) - 1; i >= 0; i-- {
			if workspace.GenerationState(rows[i].State) == workspace.GenerationEligible && rows[i].ID == ws.VolumeHolder {
				gen, found = generationFrom(rows[i]), true

				break
			}
		}

		if !found {
			return fmt.Errorf("%w: workspace %s holds no eligible generation", ErrWorkspaceRefused, ws.ID)
		}

		golden, err := readGoldenTx(ctx, q, ws.GoldenID)
		if err != nil {
			return err
		}

		// ON THE HOST THAT HOLDS THE GENERATION, and only while it is still one that can
		// load it: its provider, its store and its fingerprint for the golden's image,
		// asked under its current registration, the generation's exactly. Checked
		// before the claim, so a host reconfigured under a suspension leaves the
		// generation eligible rather than claimed and unloadable.
		fingerprints, err := q.ListNodeFingerprintsFor(ctx, golden.Image)
		if err != nil {
			return fmt.Errorf("alloc: read the hosts' fingerprints for %s: %w", golden.Image, err)
		}

		matches := false

		for _, f := range fingerprints {
			if f.Node == gen.Node && gen.Evidence.Fingerprint != "" && f.Fingerprint == gen.Evidence.Fingerprint {
				matches = true
			}
		}

		node, site, cost, ok, err := a.placeWorkspaceCompute(ctx, tx, golden.VCPU, golden.Memory,
			func(n nodeRow, c workspaceCaps) bool {
				return matches && c.runs && c.suspends && n.wire >= max(SuspendsWireVersion, WorkspaceWireVersion) &&
					n.name == gen.Node && a.guestAdmits(c) &&
					n.provider == golden.Provider && c.store == gen.StoreID
			})
		if err != nil {
			return err
		}

		if !ok {
			unsaid := ", is still learning its own public address (node.egress.own_address)"
			if a.requireOwnAddress {
				unsaid = ", has not said it refuses its own public address " +
					"(server.workspaces.network.egress.require_own_address)"
			}

			return fmt.Errorf("%w to resume workspace %s: host %s, which holds its generation, does not have "+
				"%d vCPU and %s free, does not run workspaces now%s, or is no longer a host that can load it "+
				"(its provider, store or fingerprint changed)", ErrNoCapacity, ws.ID, gen.Node,
				golden.VCPU, golden.Memory, unsaid)
		}

		computeID, err := newLeaseID()
		if err != nil {
			return err
		}

		claimed, err := q.ClaimWorkspaceGeneration(ctx, ledgerdb.ClaimWorkspaceGenerationParams{
			ID: gen.ID, ClaimedBy: computeID, ClaimedAt: ts(a.now()),
		})
		if err != nil {
			return fmt.Errorf("alloc: claim generation %s: %w", gen.ID, err)
		}

		if claimed == 0 {
			return fmt.Errorf("%w: generation %s was claimed by another resume", ErrFenced, gen.ID)
		}

		gen.State, gen.ClaimedBy = workspace.GenerationClaimed, computeID

		compute = workspace.Compute{
			ID: computeID, Kind: workspace.KindWorkspace, WorkspaceID: ws.ID, GoldenID: golden.ID, GenerationID: gen.ID,
			Node: node, Site: site, Provider: golden.Provider, StoreID: gen.StoreID,
			VCPU: cost.vcpu, Memory: cost.memory, Phase: workspace.PhasePlaced, CreatedAt: ts(a.now()),
		}

		if err := insertComputeTx(ctx, q, compute); err != nil {
			return err
		}

		return a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: ws.Epoch,
			To: workspace.StateResuming, CurrentCompute: &computeID, VolumeHolder: &computeID})
	})

	return compute, gen, err
}

// FinishStart records that a workspace's compute runs what it was started for: a
// create's or a fork's restore, or a resume, whose claimed generation is then
// consumed. It answers the request a resume carried.
func (a *Allocator) FinishStart(ctx context.Context, id string, epoch int64, computeID string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		if ws.CurrentCompute != computeID {
			return fmt.Errorf("%w: workspace %s now runs %s, not %s", ErrFenced, ws.ID, ws.CurrentCompute, computeID)
		}

		c, err := readComputeTx(ctx, q, computeID)
		if err != nil {
			return err
		}

		if c.Phase != workspace.PhaseRunning {
			return fmt.Errorf("%w: compute %s is %s, not running", ErrWorkspaceRefused, c.ID, c.Phase)
		}

		if c.GenerationID != "" {
			if _, err := q.SetWorkspaceGenerationState(ctx, ledgerdb.SetWorkspaceGenerationStateParams{
				ID: c.GenerationID, FromState: string(workspace.GenerationClaimed),
				ToState: string(workspace.GenerationConsumed),
			}); err != nil {
				return fmt.Errorf("alloc: consume generation %s: %w", c.GenerationID, err)
			}
		}

		if err := a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: epoch, To: workspace.StateRunning,
			Answers: workspace.RequestResume}); err != nil {
			return err
		}

		// A START IS ACTIVITY: a workspace just started or resumed is not idle, whatever
		// its age.
		return recordActivityTx(ctx, q, ws.ID, ts(a.now()))
	})
}

// recordActivityTx records a running workspace seen used at at, and lets a later idle
// spell warn again.
func recordActivityTx(ctx context.Context, q state.WriteOps, id, at string) error {
	if _, err := q.RecordWorkspaceActivity(ctx, ledgerdb.RecordWorkspaceActivityParams{ID: id, At: at}); err != nil {
		return fmt.Errorf("alloc: record activity of %s: %w", id, err)
	}

	if err := q.ClearWorkspaceIdleWarning(ctx, id); err != nil {
		return fmt.Errorf("alloc: clear the idle warning of %s: %w", id, err)
	}

	return nil
}

// BeginDestroy answers a destroy request: the workspace moves to destroying. Its
// computes are then stopped and each released on its own proof; the workspace is
// destroyed in the transaction that proves its last one gone, or here when it holds
// none.
func (a *Allocator) BeginDestroy(ctx context.Context, id string, epoch int64) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		// A GUARDED REMOVAL IS BEGUN ONLY BY ITS PROOF (DestroySavedStopped): begun here, its
		// VMM would be stopped whatever its checkout holds.
		if ws.GuardedRemoval() {
			return fmt.Errorf("%w: workspace %s's removal is carried out only on a saved checkout",
				ErrWorkspaceRefused, ws.ID)
		}

		return a.beginDestroyTx(ctx, q, ws, epoch, false)
	})
}

// beginDestroyTx moves ws, which carries a destroy request, to destroying, and makes its
// generations ones nothing loads again.
func (a *Allocator) beginDestroyTx(ctx context.Context, q state.WriteOps, ws workspace.Workspace,
	epoch int64, saved bool,
) error {
	if ws.Request != workspace.RequestDestroy {
		return fmt.Errorf("%w: workspace %s has no destroy request", ErrWorkspaceRefused, ws.ID)
	}

	if err := a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: ws.ID, Epoch: epoch,
		To: workspace.StateDestroying, saved: saved}); err != nil {
		return err
	}

	// ITS GENERATIONS ARE NEVER LOADED AGAIN: a destroyed workspace resumes nothing.
	if _, err := q.InvalidateWorkspaceGenerations(ctx, ledgerdb.InvalidateWorkspaceGenerationsParams{
		WorkspaceID: ws.ID, Detail: "its workspace is being destroyed",
	}); err != nil {
		return fmt.Errorf("alloc: invalidate the generations of %s: %w", ws.ID, err)
	}

	return nil
}

// RefuseRemoval refuses a guarded removal when it is carried out (#1039), for why: its
// request is cleared and the workspace goes on as it was, its VMM untouched, the refusal
// recorded for its owner to read. Fenced on the epoch the removal was read at, so a
// removal asked again since, or with discard, is not refused by an answer about an
// earlier one.
func (a *Allocator) RefuseRemoval(ctx context.Context, id string, epoch int64, why workspace.RemovalRefusal) error {
	if !why.Valid() {
		return fmt.Errorf("%w: %q is not a reason a removal is refused", ErrWorkspaceRefused, why)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		if ws.Epoch != epoch {
			return fmt.Errorf("%w: workspace %s is at epoch %d, not %d", ErrFenced, ws.ID, ws.Epoch, epoch)
		}

		if !ws.GuardedRemoval() || ws.State == workspace.StateDestroying || ws.State.Terminal() {
			return fmt.Errorf("%w: workspace %s carries no guarded removal to refuse", ErrWorkspaceRefused, ws.ID)
		}

		rows, err := q.SetWorkspaceState(ctx, setStateParams(ws, ws.State, a.now()))
		if err != nil {
			return fmt.Errorf("alloc: clear the removal of %s: %w", ws.ID, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: workspace %s moved while its removal was refused", ErrFenced, ws.ID)
		}

		if _, err := q.SetWorkspaceRemovalRefusal(ctx, ledgerdb.SetWorkspaceRemovalRefusalParams{
			ID: ws.ID, RemovalRefusal: string(why),
		}); err != nil {
			return fmt.Errorf("alloc: record why the removal of %s was refused: %w", ws.ID, err)
		}

		return nil
	})
}

// DestroySavedStopped records a guarded removal carried out (#1039): its node stopped the
// workspace's running VMM, computeID, once its guest, every write to its checkout held,
// reported the checkout saved. In one transaction the workspace begins its destroy, as
// BeginDestroy begins one, and the compute is gone on the node's proof, so its checkout is
// then discarded as any destroyed workspace's is. Fenced on both epochs.
func (a *Allocator) DestroySavedStopped(ctx context.Context, id string, epoch int64, computeID string,
	computeEpoch int64,
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, q, id)
		if err != nil {
			return err
		}

		switch {
		case ws.Epoch != epoch:
			return fmt.Errorf("%w: workspace %s is at epoch %d, not %d", ErrFenced, ws.ID, ws.Epoch, epoch)
		case !ws.GuardedRemoval() || ws.State != workspace.StateRunning || ws.CurrentCompute != computeID:
			return fmt.Errorf("%w: workspace %s carries no guarded removal of a VMM it runs on %s",
				ErrWorkspaceRefused, ws.ID, computeID)
		}

		c, err := readComputeTx(ctx, q, computeID)
		if err != nil {
			return err
		}

		if c.Epoch != computeEpoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, c.ID, c.Epoch, computeEpoch)
		}

		if err := a.beginDestroyTx(ctx, q, ws, epoch, true); err != nil {
			return err
		}

		return a.markComputeGoneTx(ctx, q, c, workspace.ProofTeardownStopped, "")
	})
}

// FinishDestroy destroys a workspace in destroying that holds no charged compute, on the
// proof its storage was settled on (#1085), which it reads in its own transaction and
// records: discarded, which the caller saw a host of its store do; never dispatched,
// which the ledger proves by no start of it ever handed to a host, no generation and no
// fork; or its store acknowledged lost, by an acknowledgement no registration has ended
// since, for the one store its VMMs were placed on, every start of it store-checked. A
// proof without a discard is refused while any host not decommissioned is a member of
// the store: that host can discard, and a ledger restored from before a start would
// otherwise read as one that never had one.
func (a *Allocator) FinishDestroy(ctx context.Context, id string, epoch int64, proof workspace.DestroyProof) error {
	if !proof.Valid() {
		return fmt.Errorf("%w: %q proves nothing about workspace %s's storage", ErrWorkspaceRefused, proof, id)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		charged, err := q.CountChargedComputesOfWorkspace(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: count the computes of %s: %w", id, err)
		}

		if charged > 0 {
			return fmt.Errorf("%w: workspace %s still holds %d charged computes", ErrWorkspaceRefused, id, charged)
		}

		lost, err := settledTx(ctx, q, id, proof)
		if err != nil {
			return err
		}

		none := ""

		if err := a.moveWorkspaceTx(ctx, q, WorkspaceChange{ID: id, Epoch: epoch,
			To: workspace.StateDestroyed, CurrentCompute: &none, Answers: workspace.RequestDestroy}); err != nil {
			return err
		}

		if err := q.InsertWorkspaceDestroyProof(ctx, ledgerdb.InsertWorkspaceDestroyProofParams{
			WorkspaceID: id, Proof: string(proof), LostStore: lost, RecordedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record how workspace %s's storage was settled: %w", id, err)
		}

		// ITS GENERATIONS' KEY DESTROYED WITH IT (#514), in the same transaction: whatever
		// copy of a suspension's sealed files a node kept never opens from this ledger again.
		// A workspace never suspended has none, and its destruction records no shred.
		shredded, err := q.ShredSealingDataKey(ctx, ledgerdb.ShredSealingDataKeyParams{
			Domain: workspaceGenerationsDomain, Owner: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: shred workspace %s's generation key: %w", id, err)
		}

		if shredded == 0 {
			return nil
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventShred, Domain: workspaceGenerationsDomain,
			Owner: id, Actor: generationShredActor, Detail: "the workspace is destroyed and its generations' key destroyed"})
	})
}

// workspaceGenerationsDomain is sealing's domain for a workspace's generations, spelled as
// the ledger keeps it (sealing.DomainWorkspaceGenerations, which a ledger writer does not
// import).
const workspaceGenerationsDomain = "workspace-generations"

// generationShredActor is who a destroyed workspace's generation key is shredded by: its
// destruction, which no person asks of the ledger directly.
const generationShredActor = "billet: workspace destroyed"

// settledTx refuses unless the ledger proves proof of workspace id, and answers the
// acknowledgement a lost store's proof names.
func settledTx(ctx context.Context, q state.WriteOps, id string, proof workspace.DestroyProof) (string, error) {
	if proof == workspace.DestroyDiscarded {
		return "", nil
	}

	ws, err := readWorkspaceTx(ctx, q, id)
	if err != nil {
		return "", err
	}

	gens, err := q.ListWorkspaceGenerations(ctx, id)
	if err != nil {
		return "", fmt.Errorf("alloc: list the generations of %s: %w", id, err)
	}

	// A GENERATION IS A HOST'S FILES, settled by nothing but a discard.
	if len(gens) > 0 {
		return "", fmt.Errorf("%w: workspace %s holds %d generations, so only a discard settles it",
			ErrWorkspaceRefused, id, len(gens))
	}

	stores, err := q.ListWorkspaceComputeStores(ctx, id)
	if err != nil {
		return "", fmt.Errorf("alloc: list the stores workspace %s was placed on: %w", id, err)
	}

	// A HOST OF ITS STORE CAN DISCARD, and is asked to.
	for _, store := range stores {
		n, err := q.CountStoreMembers(ctx, store)
		if err != nil {
			return "", fmt.Errorf("alloc: count the hosts on store %s: %w", store, err)
		}

		if n > 0 {
			return "", fmt.Errorf("%w: %d hosts not decommissioned are on store %s, so a discard settles workspace %s",
				ErrWorkspaceRefused, n, store, id)
		}
	}

	dispatch, err := q.ReadWorkspaceDispatch(ctx, id)
	dispatched := err == nil

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("alloc: read whether a start of %s was ever handed to a host: %w", id, err)
	}

	if proof == workspace.DestroyNeverDispatched {
		// A FORK'S CHECKOUT IS A COPY MADE BEFORE ITS START.
		if dispatched || ws.ForkedFrom != "" {
			return "", fmt.Errorf("%w: a start of workspace %s was handed to a host, or it is a fork, so a checkout "+
				"of it may exist", ErrWorkspaceRefused, id)
		}

		return "", nil
	}

	// A START NOT STORE-CHECKED MAY HAVE CLAIMED ITS CHECKOUT IN ANOTHER STORE.
	if dispatched && dispatch.StoreChecked != 1 {
		return "", fmt.Errorf("%w: a start of workspace %s was handed to a host that did not check its store, so "+
			"its checkout may be in another", ErrWorkspaceRefused, id)
	}

	if len(stores) != 1 {
		return "", fmt.Errorf("%w: workspace %s was placed on %d stores, and its store's loss settles it only "+
			"when it was placed on one", ErrWorkspaceRefused, id, len(stores))
	}

	ack, err := q.ReadOpenLostWorkspaceStore(ctx, stores[0])
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: store %s is not acknowledged lost", ErrWorkspaceRefused, stores[0])
	}

	if err != nil {
		return "", fmt.Errorf("alloc: read whether store %s is acknowledged lost: %w", stores[0], err)
	}

	return ack.ID, nil
}

// LostStore is an operator's acknowledgement that a store is gone for good.
type LostStore struct {
	ID, Store, Reason, By, At string
}

// AcknowledgeLostStore records an operator's acknowledgement that store is gone for good
// (#1085), refused while any host not decommissioned registers it, live or not, and
// while one is open already. A registration naming the store ends it. Destroys waiting
// only on the store then settle without its discard, never shown as destroyed.
func (a *Allocator) AcknowledgeLostStore(ctx context.Context, store, by, reason string) (LostStore, error) {
	store, by, reason = strings.TrimSpace(store), strings.TrimSpace(by), strings.TrimSpace(reason)
	if store == "" || by == "" || reason == "" {
		return LostStore{}, fmt.Errorf("%w: a lost store's acknowledgement names the store, who and why",
			ErrWorkspaceRefused)
	}

	id, err := newLeaseID()
	if err != nil {
		return LostStore{}, err
	}

	ack := LostStore{ID: id, Store: store, Reason: reason, By: by, At: ts(a.now())}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		n, err := q.CountStoreMembers(ctx, store)
		if err != nil {
			return fmt.Errorf("alloc: count the hosts on store %s: %w", store, err)
		}

		if n > 0 {
			return fmt.Errorf("%w: %d hosts not decommissioned are still on store %s, so it is not lost",
				ErrWorkspaceRefused, n, store)
		}

		if open, err := q.ReadOpenLostWorkspaceStore(ctx, store); err == nil {
			return fmt.Errorf("%w: store %s was acknowledged lost already, by %s at %s", ErrWorkspaceRefused, store,
				open.AcknowledgedBy, open.AcknowledgedAt)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read whether store %s is acknowledged lost: %w", store, err)
		}

		if err := q.InsertLostWorkspaceStore(ctx, ledgerdb.InsertLostWorkspaceStoreParams{
			ID: ack.ID, StoreID: store, Reason: reason, AcknowledgedBy: by, AcknowledgedAt: ack.At,
		}); err != nil {
			return fmt.Errorf("alloc: record store %s acknowledged lost: %w", store, err)
		}

		return nil
	})
	if err != nil {
		return LostStore{}, err
	}

	return ack, nil
}

// StoreAcknowledgedLost reports whether store has an acknowledgement no registration
// has ended since.
func (a *Allocator) StoreAcknowledgedLost(ctx context.Context, store string) (bool, error) {
	var lost bool

	err := a.db.View(ctx, func(tx querier) error {
		_, err := state.ReadQueries(tx).ReadOpenLostWorkspaceStore(ctx, store)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read whether store %s is acknowledged lost: %w", store, err)
		}

		lost = true

		return nil
	})

	return lost, err
}

// StoreHost is a host in contact on a store, and the wire it speaks.
type StoreHost struct {
	Name string
	Wire int
}

// StoreHosts lists the hosts in contact that say they are on store, drained or not, by
// name.
func (a *Allocator) StoreHosts(ctx context.Context, store string) ([]StoreHost, error) {
	var out []StoreHost

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListStoreHosts(ctx, store)
		if err != nil {
			return fmt.Errorf("alloc: list the hosts on store %s: %w", store, err)
		}

		for i := range rows {
			out = append(out, StoreHost{Name: rows[i].Name, Wire: int(rows[i].WireVersion)})
		}

		return nil
	})

	return out, err
}

// WorkspaceDispatched reports whether a start of a VMM of workspace id was ever handed
// to a host.
func (a *Allocator) WorkspaceDispatched(ctx context.Context, id string) (bool, error) {
	var dispatched bool

	err := a.db.View(ctx, func(tx querier) error {
		_, err := state.ReadQueries(tx).ReadWorkspaceDispatch(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read whether a start of %s was ever handed to a host: %w", id, err)
		}

		dispatched = true

		return nil
	})

	return dispatched, err
}

// MarkViewReady records the snapshot a fork's view is, or invalidates the view.
func (a *Allocator) MarkViewReady(ctx context.Context, id, snap string) error {
	return a.setView(ctx, id, workspace.ViewTaking, workspace.ViewReady, snap)
}

// ReleaseView records that a view's snapshot was released.
func (a *Allocator) ReleaseView(ctx context.Context, id string, from workspace.ViewState) error {
	return a.setView(ctx, id, from, workspace.ViewReleased, "")
}

// InvalidateView records a view that could not be taken.
func (a *Allocator) InvalidateView(ctx context.Context, id string) error {
	return a.setView(ctx, id, workspace.ViewTaking, workspace.ViewInvalid, "")
}

func (a *Allocator) setView(ctx context.Context, id string, from, to workspace.ViewState, snap string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		v, err := q.ReadWorkspaceView(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: view %s", ErrWorkspaceRefused, id)
		}

		if err != nil {
			return fmt.Errorf("alloc: read view %s: %w", id, err)
		}

		if snap == "" {
			snap = v.Snap
		}

		released := v.ReleasedAt
		if to == workspace.ViewReleased {
			released = ts(a.now())
		}

		rows, err := q.SetWorkspaceViewState(ctx, ledgerdb.SetWorkspaceViewStateParams{
			ID: id, FromState: string(from), ToState: string(to), Snap: snap, ReleasedAt: released,
		})
		if err != nil {
			return fmt.Errorf("alloc: move view %s to %s: %w", id, to, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: view %s is %s, not %s", ErrFenced, id, v.State, from)
		}

		return nil
	})
}

// RecordWorkspaceActivity records when a workspace was last seen doing something. An
// observation: it decides no transition and stops nothing.
func (a *Allocator) RecordWorkspaceActivity(ctx context.Context, id string, at time.Time) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return recordActivityTx(ctx, state.WriteQueries(tx), id, ts(at))
	})
}

// SetWorkspaceTokenRefusal records why a workspace's running VMM was given no repository
// token (#1001), or clears it with the zero refusal once one is delivered. An
// observation: it moves no epoch, so it never fences a decision another writer read the
// row for, and a value the ledger already holds writes nothing. A reason outside the
// closed set is refused, so nothing but a reason is ever kept.
func (a *Allocator) SetWorkspaceTokenRefusal(ctx context.Context, id string, why workspace.TokenRefusal) error {
	if why != "" && !why.Valid() {
		return errors.New("alloc: a workspace's token refusal is one of its closed reasons, and this is none")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceTokenRefusal(ctx, ledgerdb.SetWorkspaceTokenRefusalParams{
			ID: id, TokenRefusal: string(why),
		}); err != nil {
			return fmt.Errorf("alloc: record why workspace %s has no repository token: %w", id, err)
		}

		return nil
	})
}

// SetWorkspaceSecretsRefusal records why a workspace's running VMM holds none of its
// secrets (#1008), or clears it with the zero refusal once a set is applied: an
// observation, as the token's refusal is, which moves no epoch and writes nothing the
// ledger already holds. A reason outside the closed set is refused.
func (a *Allocator) SetWorkspaceSecretsRefusal(ctx context.Context, id string, why workspace.SecretsRefusal) error {
	if why != "" && !why.Valid() {
		return errors.New("alloc: a workspace's secrets refusal is one of its closed reasons, and this is none")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceSecretsRefusal(ctx, ledgerdb.SetWorkspaceSecretsRefusalParams{
			ID: id, SecretsRefusal: string(why),
		}); err != nil {
			return fmt.Errorf("alloc: record why workspace %s holds none of its secrets: %w", id, err)
		}

		return nil
	})
}

// SetWorkspaceHomePersistRefusal records why a workspace's home persists none of its
// directories (#1339), or clears it with the zero refusal, which records no refusal and
// never a link: an observation, as the secrets' refusal is, which moves no epoch and writes
// nothing the ledger already holds. A reason outside the closed set is refused.
func (a *Allocator) SetWorkspaceHomePersistRefusal(ctx context.Context, id string,
	why workspace.HomePersistRefusal,
) error {
	if why != "" && !why.Valid() {
		return errors.New("alloc: a workspace's home persist refusal is one of its closed reasons, and this is none")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceHomePersistRefusal(ctx,
			ledgerdb.SetWorkspaceHomePersistRefusalParams{ID: id, HomePersistRefusal: string(why)}); err != nil {
			return fmt.Errorf("alloc: record why workspace %s's home persists none of its directories: %w", id, err)
		}

		return nil
	})
}

// SetWorkspaceClone records what became of a workspace's clone (#1150), over a clone
// still pending and only when it changes: an observation, as a refusal is, which moves no
// epoch. A state that is not an outcome, or a refusal whose reason is outside the closed
// set (or a reason on anything but a refusal), is refused.
func (a *Allocator) SetWorkspaceClone(ctx context.Context, id string, outcome workspace.CloneState,
	why workspace.CloneRefusal,
) error {
	switch {
	case outcome == workspace.CloneCloned && why == "":
	case outcome == workspace.CloneRefused && why.Valid():
	default:
		return errors.New("alloc: a workspace's clone is recorded cloned, or refused for one of its closed reasons")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceClone(ctx, ledgerdb.SetWorkspaceCloneParams{
			ID: id, CloneState: string(outcome), CloneRefusal: string(why),
		}); err != nil {
			return fmt.Errorf("alloc: record what became of workspace %s's clone: %w", id, err)
		}

		return nil
	})
}

// IdleWorkspace is a running workspace nothing has been seen to use.
type IdleWorkspace struct {
	ID, Owner, Organisation, Repository, Name string
	// Since is when it was last seen used, or created.
	Since time.Time
}

// DueIdleWarnings is every running workspace idle since before cutoff and not yet
// warned. A warning recommends a suspension; it never makes one (ADR-017).
func (a *Allocator) DueIdleWarnings(ctx context.Context, cutoff time.Time) ([]IdleWorkspace, error) {
	var out []IdleWorkspace

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListIdleWorkspaces(ctx, ts(cutoff))
		if err != nil {
			return fmt.Errorf("alloc: list idle workspaces: %w", err)
		}

		for _, r := range rows {
			stamp := r.LastActivityAt
			if stamp == "" {
				stamp = r.CreatedAt
			}

			since, err := time.Parse(timestampFormat, stamp)
			if err != nil {
				return fmt.Errorf("alloc: read when workspace %s was last used: %w", r.ID, err)
			}

			out = append(out, IdleWorkspace{ID: r.ID, Owner: r.Owner, Organisation: r.Organisation,
				Repository: r.Repository, Name: r.Name, Since: since})
		}

		return nil
	})

	return out, err
}

// MarkIdleWarned records that a workspace's owner was warned, once per idle spell.
// It answers false when another pass already did.
func (a *Allocator) MarkIdleWarned(ctx context.Context, id string) (bool, error) {
	var marked bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := state.WriteQueries(tx).MarkWorkspaceIdleWarned(ctx, ledgerdb.MarkWorkspaceIdleWarnedParams{
			ID: id, At: ts(a.now()),
		})
		if err != nil {
			return fmt.Errorf("alloc: mark %s warned: %w", id, err)
		}

		marked = rows == 1

		return nil
	})

	return marked, err
}

// Workspace reads one workspace.
func (a *Allocator) Workspace(ctx context.Context, id string) (workspace.Workspace, error) {
	var ws workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		ws, err = readWorkspaceTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return ws, err
}

// Workspaces lists workspaces, newest first: the open ones, and the ended ones when
// asked, at most limit.
func (a *Allocator) Workspaces(ctx context.Context, includeEnded bool, limit int) ([]workspace.Workspace, error) {
	var out []workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaces(ctx, ledgerdb.ListWorkspacesParams{
			IncludeEnded: boolInt(includeEnded), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list workspaces: %w", err)
		}

		q := state.ReadQueries(tx)

		for idx := range rows {
			ws := workspaceFrom(rows[idx])
			if err := withDestroyProof(ctx, q, &ws); err != nil {
				return err
			}

			out = append(out, ws)
		}

		return nil
	})

	return out, err
}

// WorkspacesOfOwner lists one person's workspaces by GitHub's id for them, newest
// first: the open ones, and the ended ones when asked, at most limit. An id that is
// not positive is nobody's, and lists nothing.
func (a *Allocator) WorkspacesOfOwner(ctx context.Context, ownerID int64, includeEnded bool, limit int,
) ([]workspace.Workspace, error) {
	if ownerID <= 0 {
		return nil, nil
	}

	var out []workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspacesOfOwner(ctx, ledgerdb.ListWorkspacesOfOwnerParams{
			OwnerID: ownerID, IncludeEnded: boolInt(includeEnded), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the workspaces of GitHub user %d: %w", ownerID, err)
		}

		q := state.ReadQueries(tx)

		for idx := range rows {
			ws := workspaceFrom(rows[idx])
			if err := withDestroyProof(ctx, q, &ws); err != nil {
				return err
			}

			out = append(out, ws)
		}

		return nil
	})

	return out, err
}

// OpenWorkspaces is every open workspace, oldest first, unbounded: the controller's
// work set.
func (a *Allocator) OpenWorkspaces(ctx context.Context) ([]workspace.Workspace, error) {
	var out []workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOpenWorkspaces(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the open workspaces: %w", err)
		}

		for i := range rows {
			out = append(out, workspaceFrom(rows[i]))
		}

		return nil
	})

	return out, err
}

// NodeDecommissioned reports whether an operator took a host out of the fleet.
func (a *Allocator) NodeDecommissioned(ctx context.Context, node string) (bool, error) {
	var gone bool

	err := a.db.View(ctx, func(tx querier) error {
		at, err := state.ReadQueries(tx).ReadNodeDecommissionedAt(ctx, node)
		if err != nil {
			return fmt.Errorf("alloc: read whether %s was decommissioned: %w", node, err)
		}

		gone = at != ""

		return nil
	})

	return gone, err
}

// WorkspaceCompute reads one compute lease.
func (a *Allocator) WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error) {
	var c workspace.Compute

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		c, err = readComputeTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return c, err
}

// ConfirmComputeRunning answers whether a workspace compute is still running at epoch,
// read in a write transaction: under the controller's claim fence, which refuses a
// controller a successor has replaced before the read is made (#1001). A renewal asks
// it after minting and before delivering, so a superseded controller hands no guest a
// token it minted after the takeover. ErrFenced is a compute that moved on.
func (a *Allocator) ConfirmComputeRunning(ctx context.Context, id string, epoch int64) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		c, err := readComputeTx(ctx, state.ReadQueries(tx), id)
		if err != nil {
			return err
		}

		if c.Phase != workspace.PhaseRunning || c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is %s at epoch %d, not running at %d", ErrFenced, id, c.Phase, c.Epoch,
				epoch)
		}

		return nil
	})
}

// WorkspaceComputesOf is every compute lease a workspace has had, oldest first.
func (a *Allocator) WorkspaceComputesOf(ctx context.Context, id string) ([]workspace.Compute, error) {
	var out []workspace.Compute

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceComputesOf(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list the computes of %s: %w", id, err)
		}

		for idx := range rows {
			r := &rows[idx]
			out = append(out, computeFrom(*r))
		}

		return nil
	})

	return out, err
}

// OpenWorkspaceComputes is every compute lease still charged, oldest first.
func (a *Allocator) OpenWorkspaceComputes(ctx context.Context) ([]workspace.Compute, error) {
	var out []workspace.Compute

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOpenWorkspaceComputes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the open workspace computes: %w", err)
		}

		for idx := range rows {
			r := &rows[idx]
			out = append(out, computeFrom(*r))
		}

		return nil
	})

	return out, err
}

// OpenWorkspaceComputeIDs is the compute leases still charged to one host, which its
// node must never sweep as orphans or adopt as jobs. An error is could-not-tell, and
// a caller deciding what to destroy stops on it.
func (a *Allocator) OpenWorkspaceComputeIDs(ctx context.Context, node string) (map[string]workspace.Kind, error) {
	out := map[string]workspace.Kind{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOpenWorkspaceComputeIDsOn(ctx, node)
		if err != nil {
			return fmt.Errorf("alloc: list the workspace computes on %s: %w", node, err)
		}

		for _, r := range rows {
			out[r.ID] = workspace.Kind(r.Kind)
		}

		return nil
	})

	return out, err
}

// Generations is every generation of a workspace, oldest first.
func (a *Allocator) Generations(ctx context.Context, id string) ([]workspace.Generation, error) {
	var out []workspace.Generation

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceGenerations(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list the generations of %s: %w", id, err)
		}

		for idx := range rows {
			r := &rows[idx]
			out = append(out, generationFrom(*r))
		}

		return nil
	})

	return out, err
}

// Generation reads one generation.
func (a *Allocator) Generation(ctx context.Context, id string) (workspace.Generation, error) {
	var g workspace.Generation

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		g, err = readGenerationTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return g, err
}

// View reads one fork view.
func (a *Allocator) View(ctx context.Context, id string) (workspace.View, error) {
	var v workspace.View

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).ReadWorkspaceView(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: view %s", ErrWorkspaceRefused, id)
		}

		if err != nil {
			return fmt.Errorf("alloc: read view %s: %w", id, err)
		}

		v = viewFrom(row)

		return nil
	})

	return v, err
}

// OpenViews is every fork view still being taken or held.
func (a *Allocator) OpenViews(ctx context.Context) ([]workspace.View, error) {
	var out []workspace.View

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOpenWorkspaceViews(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the open fork views: %w", err)
		}

		for idx := range rows {
			r := &rows[idx]
			out = append(out, viewFrom(*r))
		}

		return nil
	})

	return out, err
}

func readWorkspaceTx(ctx context.Context, q state.ReadOps, id string) (workspace.Workspace, error) {
	row, err := q.ReadWorkspace(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Workspace{}, fmt.Errorf("%w: %s", ErrWorkspaceNotFound, id)
	}

	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("alloc: read workspace %s: %w", id, err)
	}

	ws := workspaceFrom(row)
	if err := withDestroyProof(ctx, q, &ws); err != nil {
		return workspace.Workspace{}, err
	}

	return ws, nil
}

// withDestroyProof adds to a destroyed workspace what its storage was settled on,
// nothing for one destroyed before it was recorded.
func withDestroyProof(ctx context.Context, q state.ReadOps, ws *workspace.Workspace) error {
	if ws.State != workspace.StateDestroyed {
		return nil
	}

	p, err := q.ReadWorkspaceDestroyProof(ctx, ws.ID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("alloc: read how workspace %s's storage was settled: %w", ws.ID, err)
	}

	ws.DestroyProof = workspace.DestroyProof(p.Proof)

	return nil
}

func readComputeTx(ctx context.Context, q state.ReadOps, id string) (workspace.Compute, error) {
	row, err := q.ReadWorkspaceCompute(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Compute{}, fmt.Errorf("%w: %s", ErrComputeNotFound, id)
	}

	if err != nil {
		return workspace.Compute{}, fmt.Errorf("alloc: read workspace compute %s: %w", id, err)
	}

	return computeFrom(row), nil
}

func readGenerationTx(ctx context.Context, q state.ReadOps, id string) (workspace.Generation, error) {
	row, err := q.ReadWorkspaceGeneration(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Generation{}, fmt.Errorf("%w: %s", ErrGenerationNotFound, id)
	}

	if err != nil {
		return workspace.Generation{}, fmt.Errorf("alloc: read generation %s: %w", id, err)
	}

	return generationFrom(row), nil
}

func workspaceFrom(r ledgerdb.Workspace) workspace.Workspace {
	return workspace.Workspace{
		ID: r.ID, Owner: r.Owner, Organisation: r.Organisation, OwnerID: r.OwnerID,
		OrganisationID: r.OrganisationID, Repository: r.Repository, RepositoryID: r.RepositoryID, Name: r.Name,
		GoldenID: r.GoldenID, Volume: r.Volume, VolumeHolder: r.VolumeHolder, Network: r.Network,
		State: workspace.State(r.State),
		Epoch: r.Epoch, CurrentCompute: r.CurrentCompute, Request: workspace.Request(r.Request),
		RequestedBy: r.RequestedBy, RequestedAt: r.RequestedAt, ForkedFrom: r.ForkedFrom,
		ForkView: r.ForkView, Branch: r.Branch, Recovery: r.Recovery, LastActivityAt: r.LastActivityAt,
		IdleWarnedAt: r.IdleWarnedAt, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt, DestroyedAt: r.DestroyedAt,
		TokenRefusal:   workspace.TokenRefusal(r.TokenRefusal),
		SecretsRefusal: workspace.SecretsRefusal(r.SecretsRefusal),
		RequestGuarded: r.RequestGuarded == 1,
		RemovalRefusal: workspace.RemovalRefusal(r.RemovalRefusal),
		Ref:            r.Ref, Clone: workspace.CloneState(r.CloneState),
		CloneRefusal: workspace.CloneRefusal(r.CloneRefusal),
		Conversation: r.Conversation, ConversationResumed: r.ConversationResumed == 1,
		CheckoutBranch: r.CheckoutBranch, ConversationHome: r.ConversationHome, ResumeHome: r.ResumeHome,
		HomeUnsettled:      r.HomeUnsettled,
		HomePersistRefusal: workspace.HomePersistRefusal(r.HomePersistRefusal),
	}
}

// conversationFreeTx refuses a conversation one of owner's workspaces may still have an
// agent on: any but a destroyed or a failed one, whose computes are all proved gone.
func conversationFreeTx(ctx context.Context, q state.ReadOps, owner int64, conversation string) error {
	rows, err := q.ListOpenWorkspacesOfConversation(ctx, ledgerdb.ListOpenWorkspacesOfConversationParams{
		OwnerID: owner, Conversation: conversation,
	})
	if err != nil {
		return fmt.Errorf("alloc: read the open workspaces of conversation %s: %w", conversation, err)
	}

	if len(rows) > 0 {
		return fmt.Errorf("%w: %w: workspace %s (%s) is %s; remove it first", ErrWorkspaceRefused,
			ErrConversationHeld, rows[0].Name, rows[0].ID, rows[0].State)
	}

	return nil
}

// ConversationHolders is the newest of owner's workspaces that were started on
// conversation, and the newest that proved it kept the conversation in their home, each
// nil when there is none (#1037); another person's are never among them.
func (a *Allocator) ConversationHolders(ctx context.Context, owner int64, conversation string) (
	*workspace.Workspace, *workspace.Workspace, error,
) {
	if owner <= 0 {
		return nil, nil, nil
	}

	var newest, kept *workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		for _, read := range []struct {
			keptOnly int64
			into     **workspace.Workspace
		}{{0, &newest}, {1, &kept}} {
			rows, err := q.ListWorkspacesOfConversation(ctx, ledgerdb.ListWorkspacesOfConversationParams{
				OwnerID: owner, Conversation: conversation, KeptOnly: read.keptOnly,
			})
			if err != nil {
				return fmt.Errorf("alloc: read the workspaces of conversation %s: %w", conversation, err)
			}

			if len(rows) > 0 {
				ws := workspaceFrom(rows[0])
				*read.into = &ws
			}
		}

		return nil
	})

	return newest, kept, err
}

// SetConversationHome records that a launch or fork of a workspace its node accepted
// carried its owner's home of backend beside its conversation (#1037): its agent kept the
// conversation there. Set once, never moved; it moves no epoch.
func (a *Allocator) SetConversationHome(ctx context.Context, id, backend string) error {
	if backend == "" {
		return fmt.Errorf("alloc: workspace %s's conversation home names no backend", id)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceConversationHome(ctx, ledgerdb.SetWorkspaceConversationHomeParams{
			ID: id, ConversationHome: backend,
		}); err != nil {
			return fmt.Errorf("alloc: record workspace %s's conversation in its owner's home: %w", id, err)
		}

		return nil
	})
}

// SetCheckoutBranch records the branch a workspace's guest said its checkout is on, or
// none (#1037): the guest's claim, which the caller held to the ref grammar. An
// observation: it moves no epoch.
func (a *Allocator) SetCheckoutBranch(ctx context.Context, id, branch string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceCheckoutBranch(ctx, ledgerdb.SetWorkspaceCheckoutBranchParams{
			ID: id, CheckoutBranch: branch,
		}); err != nil {
			return fmt.Errorf("alloc: record workspace %s's checkout branch: %w", id, err)
		}

		return nil
	})
}

// SetHomeUnsettled records why the last stop of a VMM of workspace id did not settle its
// owner's home, or empty when it did (#1316): what its node answered, which the caller held
// to the node's closed set. An observation: it moves no epoch.
func (a *Allocator) SetHomeUnsettled(ctx context.Context, id, why string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).SetWorkspaceHomeUnsettled(ctx, ledgerdb.SetWorkspaceHomeUnsettledParams{
			ID: id, HomeUnsettled: why,
		}); err != nil {
			return fmt.Errorf("alloc: record workspace %s's home unsettled: %w", id, err)
		}

		return nil
	})
}

func computeFrom(r ledgerdb.WorkspaceCompute) workspace.Compute {
	return workspace.Compute{
		ID: r.ID, Kind: workspace.Kind(r.Kind), WorkspaceID: r.WorkspaceID, GoldenID: r.GoldenID,
		GenerationID: r.GenerationID, Node: r.Node, Site: r.Site, Provider: config.ProviderKind(r.Provider),
		StoreID: r.StoreID, VCPU: int(r.Vcpu), Memory: config.ByteSize(r.Memory),
		Phase: workspace.Phase(r.Phase), Epoch: r.Epoch, HolderIncarnation: r.HolderIncarnation,
		CreatedAt: r.CreatedAt, LaunchedAt: r.LaunchedAt, StoppingAt: r.StoppingAt, GoneAt: r.GoneAt,
		GoneProof: workspace.GoneProof(r.GoneProof), Operator: r.Operator, Detail: r.Detail,
	}
}

func generationFrom(r ledgerdb.WorkspaceGeneration) workspace.Generation {
	return workspace.Generation{
		ID: r.ID, WorkspaceID: r.WorkspaceID, SourceCompute: r.SourceCompute, Node: r.Node,
		StoreID: r.StoreID, State: workspace.GenerationState(r.State), ClaimedBy: r.ClaimedBy,
		CreatedAt: r.CreatedAt, CompletedAt: r.CompletedAt, ClaimedAt: r.ClaimedAt, Detail: r.Detail,
		Evidence: workspace.GenerationEvidence{
			Workspace: r.WorkspaceID, Generation: r.ID, Source: r.SourceCompute,
			Fingerprint: r.Fingerprint, Record: r.RecordDigest, State: r.StateDigest,
			Memory: r.MemoryDigest, SystemSnap: r.SystemSnap, VolumeSnap: r.VolumeSnap,
		},
	}
}

func viewFrom(r ledgerdb.WorkspaceView) workspace.View {
	return workspace.View{
		ID: r.ID, WorkspaceID: r.WorkspaceID, ComputeID: r.ComputeID, Node: r.Node, StoreID: r.StoreID,
		Snap: r.Snap, ForWorkspace: r.ForWorkspace, State: workspace.ViewState(r.State),
		CreatedAt: r.CreatedAt, ReleasedAt: r.ReleasedAt,
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}

	return 0
}

// boundDetail keeps a detail written to the ledger short. Never a guest's words: callers
// pass billet's own.
func boundDetail(s string) string {
	const limit = 512
	if len(s) <= limit {
		return s
	}

	return s[:limit]
}

// carries says the workspace is carrying out req already: asked and in a state
// that leads where req does, or, for a destroy, being destroyed.
func carries(ws workspace.Workspace, req workspace.Request) bool {
	switch req {
	case workspace.RequestSuspend:
		return ws.Request == req && (ws.State == workspace.StateRunning || ws.State == workspace.StateSuspending)
	case workspace.RequestResume:
		return ws.Request == req && (ws.State == workspace.StateSuspended || ws.State == workspace.StateResuming)
	case workspace.RequestDestroy:
		return !ws.State.Terminal() && (ws.Request == req || ws.State == workspace.StateDestroying)
	default:
		return false
	}
}
