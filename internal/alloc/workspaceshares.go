package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// A workspace's shares (#1322): who its owner lets reach it, and at what role. Every
// write records its audit event in its own transaction.
//
// WHO A SHARE NAMES IS PROVED ABOVE THIS FILE, through the repository's workspaces App,
// before the ledger is touched: a proof asks GitHub, and a write transaction holds the
// single writer slot. What this file holds is what is true whoever is writing: only the
// owner of an open workspace shares it, by GitHub's id; never with the owner; a person
// only once this control plane has known them; at most workspace.MaxShares a workspace.

var (
	// ErrShareRefused is a share the rules refuse, in words that name only what the
	// request did.
	ErrShareRefused = errors.New("alloc: the workspace's share refuses that")
	// ErrShareNotFound is a share that names nobody this workspace is shared with.
	ErrShareNotFound = errors.New("alloc: the workspace is not shared with that grantee")
)

// ShareEventKind is what a share's audit event records.
type ShareEventKind string

const (
	// ShareGranted is a share made.
	ShareGranted ShareEventKind = "grant"
	// ShareChanged is a share's role changed.
	ShareChanged ShareEventKind = "change"
	// ShareRevoked is a share revoked.
	ShareRevoked ShareEventKind = "revoke"
)

// ShareRequest is one share asked of a workspace by its owner.
type ShareRequest struct {
	WorkspaceID string
	// OwnerID is the person asking, by GitHub's id, who must be the workspace's owner;
	// Owner their login, recorded as who granted it.
	OwnerID int64
	Owner   string
	// Kind, GranteeID and GranteeLogin name the grantee: a person by GitHub's id and the
	// login it resolved from, or the writers, with neither.
	Kind         workspace.GranteeKind
	GranteeID    int64
	GranteeLogin string
	Role         workspace.Role
}

// UnshareRequest is one share revoked: by the workspace's owner, by GitHub's id, or by
// an operator (OwnerID 0), who is named instead. A person is named by GitHub's id or,
// when that is 0, by the login the share recorded.
type UnshareRequest struct {
	WorkspaceID  string
	OwnerID      int64
	Actor        string
	Kind         workspace.GranteeKind
	GranteeID    int64
	GranteeLogin string
}

// ShareEvent is one audit event of a workspace's shares.
type ShareEvent struct {
	ID           string
	At           string
	WorkspaceID  string
	Kind         ShareEventKind
	GranteeKind  workspace.GranteeKind
	GranteeID    int64
	GranteeLogin string
	Role         workspace.Role
	ActorID      int64
	Actor        string
}

// ShareWorkspace records a share of an open workspace by its owner, or changes the role
// of the one that names the same grantee. The share standing after it is returned; one
// asked again at its own role records nothing.
func (a *Allocator) ShareWorkspace(ctx context.Context, req ShareRequest) (workspace.Share, error) {
	if err := checkGrantee(req.Kind, req.GranteeID, req.GranteeLogin); err != nil {
		return workspace.Share{}, err
	}

	if err := workspace.CheckRole(req.Role); err != nil {
		return workspace.Share{}, fmt.Errorf("%w: %w", ErrShareRefused, err)
	}

	var out workspace.Share

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		r, w := state.ReadQueries(tx), state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, r, req.WorkspaceID)
		if err != nil {
			return err
		}

		// ANOTHER'S WORKSPACE IS ONE THAT DOES NOT EXIST, as every route answers it, and so
		// is one whose owner was never recorded by GitHub's id.
		if ws.OwnerID <= 0 || req.OwnerID != ws.OwnerID {
			return fmt.Errorf("%w: %s", ErrWorkspaceNotFound, req.WorkspaceID)
		}

		if ws.State.Terminal() {
			return fmt.Errorf("%w: workspace %s is %s, and an ended workspace is shared with nobody", ErrShareRefused,
				ws.ID, ws.State)
		}

		if req.Kind == workspace.GranteePerson && req.GranteeID == ws.OwnerID {
			return fmt.Errorf("%w: a workspace is its owner's already, and is not shared with them", ErrShareRefused)
		}

		// A PERSON THIS CONTROL PLANE HAS NEVER KNOWN IS SHARED NOTHING: a share is for a
		// teammate who signs in here, not an address for anyone GitHub can name.
		if req.Kind == workspace.GranteePerson {
			known, err := r.GitHubPersonKnown(ctx, ledgerdb.GitHubPersonKnownParams{
				SubjectID: strconv.FormatInt(req.GranteeID, 10), GithubID: req.GranteeID})
			if err != nil {
				return fmt.Errorf("alloc: read whether GitHub user %d has signed in here: %w", req.GranteeID, err)
			}

			if !known {
				return fmt.Errorf("%w: %s has not signed in to this control plane; they sign in once, and the "+
					"workspace is shared with them then", ErrShareRefused, req.GranteeLogin)
			}
		}

		// A LOGIN THAT NOW NAMES ANOTHER PERSON: a share standing under it for another id is
		// someone GitHub once called that, and the owner meant them or this one, whether this
		// one is shared already or not; neither is guessed, and the owner names who by sharing
		// again with the one recorded under their login now, or revoking them by their id.
		if req.Kind == workspace.GranteePerson {
			shares, err := r.ListWorkspaceShares(ctx, ws.ID)
			if err != nil {
				return fmt.Errorf("alloc: read workspace %s's shares: %w", ws.ID, err)
			}

			for i := range shares {
				if shares[i].GranteeKind == string(workspace.GranteePerson) && shares[i].GranteeID != req.GranteeID &&
					strings.EqualFold(shares[i].GranteeLogin, req.GranteeLogin) {
					return fmt.Errorf("%w: workspace %s is shared with GitHub user %d, recorded as %s, and %s "+
						"is now GitHub user %d; share again with the one recorded under their login now, or "+
						"revoke that share by its GitHub id, first", ErrShareRefused, ws.ID,
						shares[i].GranteeID, shares[i].GranteeLogin, req.GranteeLogin, req.GranteeID)
				}
			}
		}

		key := ledgerdb.ReadWorkspaceShareParams{WorkspaceID: ws.ID, GranteeKind: string(req.Kind),
			GranteeID: req.GranteeID}

		existing, err := r.ReadWorkspaceShare(ctx, key)

		now := ts(a.now())

		switch {
		case errors.Is(err, sql.ErrNoRows):
			n, err := r.CountWorkspaceShares(ctx, ws.ID)
			if err != nil {
				return fmt.Errorf("alloc: count workspace %s's shares: %w", ws.ID, err)
			}

			if n >= workspace.MaxShares {
				return fmt.Errorf("%w: workspace %s is shared %d ways already, the most it may be; revoke one first",
					ErrShareRefused, ws.ID, n)
			}

			grant, err := newLeaseID()
			if err != nil {
				return err
			}

			if err := w.InsertWorkspaceShare(ctx, ledgerdb.InsertWorkspaceShareParams{WorkspaceID: ws.ID,
				GrantID: grant, GranteeKind: string(req.Kind), GranteeID: req.GranteeID, GranteeLogin: req.GranteeLogin,
				Role: string(req.Role), GrantedByID: req.OwnerID, GrantedBy: req.Owner, GrantedAt: now}); err != nil {
				return fmt.Errorf("alloc: record workspace %s's share: %w", ws.ID, err)
			}

			if err := a.recordShareEventTx(ctx, w, ShareEvent{WorkspaceID: ws.ID, Kind: ShareGranted,
				GranteeKind: req.Kind, GranteeID: req.GranteeID, GranteeLogin: req.GranteeLogin, Role: req.Role,
				ActorID: req.OwnerID, Actor: req.Owner}); err != nil {
				return err
			}
		case err != nil:
			return fmt.Errorf("alloc: read workspace %s's share: %w", ws.ID, err)
		case existing.Role == string(req.Role) && existing.GranteeLogin == req.GranteeLogin:
			// THE SAME SHARE ASKED AGAIN changes nothing, and records nothing.
		default:
			if _, err := w.SetWorkspaceShareRole(ctx, ledgerdb.SetWorkspaceShareRoleParams{Role: string(req.Role),
				GranteeLogin: req.GranteeLogin, UpdatedAt: now, WorkspaceID: ws.ID, GranteeKind: string(req.Kind),
				GranteeID: req.GranteeID}); err != nil {
				return fmt.Errorf("alloc: change workspace %s's share: %w", ws.ID, err)
			}

			if existing.Role != string(req.Role) {
				if err := a.recordShareEventTx(ctx, w, ShareEvent{WorkspaceID: ws.ID, Kind: ShareChanged,
					GranteeKind: req.Kind, GranteeID: req.GranteeID, GranteeLogin: req.GranteeLogin, Role: req.Role,
					ActorID: req.OwnerID, Actor: req.Owner}); err != nil {
					return err
				}
			}
		}

		row, err := r.ReadWorkspaceShare(ctx, key)
		if err != nil {
			return fmt.Errorf("alloc: read workspace %s's share back: %w", ws.ID, err)
		}

		out = shareFrom(row)

		return nil
	})

	return out, err
}

// UnshareWorkspace revokes one share of a workspace, recording who did, and answers the
// share it revoked. It asks nothing of GitHub, so nothing GitHub says or fails to say
// keeps an owner from revoking a share.
func (a *Allocator) UnshareWorkspace(ctx context.Context, req UnshareRequest) (workspace.Share, error) {
	if req.Kind != workspace.GranteePerson && req.Kind != workspace.GranteeWriters {
		return workspace.Share{}, fmt.Errorf("%w: a share names a person or the writers", ErrShareRefused)
	}

	var out workspace.Share

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		r, w := state.ReadQueries(tx), state.WriteQueries(tx)

		ws, err := readWorkspaceTx(ctx, r, req.WorkspaceID)
		if err != nil {
			return err
		}

		if req.OwnerID != 0 && (ws.OwnerID <= 0 || req.OwnerID != ws.OwnerID) {
			return fmt.Errorf("%w: %s", ErrWorkspaceNotFound, req.WorkspaceID)
		}

		shares, err := r.ListWorkspaceShares(ctx, ws.ID)
		if err != nil {
			return fmt.Errorf("alloc: read workspace %s's shares: %w", ws.ID, err)
		}

		var matched []workspace.Share

		for i := range shares {
			if s := shareFrom(shares[i]); s.Kind == req.Kind && namesGrantee(s, req) {
				matched = append(matched, s)
			}
		}

		switch {
		case len(matched) == 0:
			return fmt.Errorf("%w: %s", ErrShareNotFound, describeGrantee(req))
		case len(matched) > 1:
			// A LOGIN RENAMED AND TAKEN can name two people a workspace is shared with:
			// neither is revoked on a guess, and the owner names one by GitHub's id.
			ids := make([]string, 0, len(matched))
			for i := range matched {
				ids = append(ids, strconv.FormatInt(matched[i].GranteeID, 10))
			}

			return fmt.Errorf("%w: %s names %d people this workspace is shared with (GitHub ids %s); name one "+
				"by its GitHub id", ErrShareRefused, req.GranteeLogin, len(matched), strings.Join(ids, ", "))
		}

		out = matched[0]

		if _, err := w.DeleteWorkspaceShare(ctx, ledgerdb.DeleteWorkspaceShareParams{WorkspaceID: ws.ID,
			GranteeKind: string(out.Kind), GranteeID: out.GranteeID}); err != nil {
			return fmt.Errorf("alloc: revoke workspace %s's share: %w", ws.ID, err)
		}

		actor := req.Actor
		actorID := req.OwnerID

		return a.recordShareEventTx(ctx, w, ShareEvent{WorkspaceID: ws.ID, Kind: ShareRevoked, GranteeKind: out.Kind,
			GranteeID: out.GranteeID, GranteeLogin: out.GranteeLogin, Role: out.Role, ActorID: actorID, Actor: actor})
	})

	return out, err
}

// namesGrantee says s is the share req names: the writers share, or a person by id, or
// by the login the share recorded when req names no id, compared as GitHub compares
// logins.
func namesGrantee(s workspace.Share, req UnshareRequest) bool {
	switch {
	case req.Kind == workspace.GranteeWriters:
		return true
	case req.GranteeID > 0:
		return s.GranteeID == req.GranteeID
	default:
		return req.GranteeLogin != "" && strings.EqualFold(s.GranteeLogin, req.GranteeLogin)
	}
}

// describeGrantee is the grantee an unshare named, in words.
func describeGrantee(req UnshareRequest) string {
	switch {
	case req.Kind == workspace.GranteeWriters:
		return "workspace " + req.WorkspaceID + " is not shared with its repository's writers"
	case req.GranteeID > 0:
		return fmt.Sprintf("workspace %s is not shared with GitHub user %d", req.WorkspaceID, req.GranteeID)
	default:
		return "workspace " + req.WorkspaceID + " is not shared with " + req.GranteeLogin
	}
}

// checkGrantee refuses a grantee the table could not hold: a person with no id or no
// login, or the writers with either.
func checkGrantee(kind workspace.GranteeKind, id int64, login string) error {
	switch kind {
	case workspace.GranteePerson:
		if id <= 0 || login == "" {
			return fmt.Errorf("%w: a person is shared with by GitHub's id and their login", ErrShareRefused)
		}
	case workspace.GranteeWriters:
		if id != 0 || login != "" {
			return fmt.Errorf("%w: the writers share names nobody", ErrShareRefused)
		}
	default:
		return fmt.Errorf("%w: a share names a person or the writers", ErrShareRefused)
	}

	return nil
}

// WorkspaceShares is one workspace's shares.
func (a *Allocator) WorkspaceShares(ctx context.Context, id string) ([]workspace.Share, error) {
	var out []workspace.Share

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceShares(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read workspace %s's shares: %w", id, err)
		}

		out = make([]workspace.Share, 0, len(rows))
		for i := range rows {
			out = append(out, shareFrom(rows[i]))
		}

		return nil
	})

	return out, err
}

// OpenWorkspaceShares is every open workspace's shares, by workspace: what the edge holds
// what a share opened to.
func (a *Allocator) OpenWorkspaceShares(ctx context.Context) (map[string][]workspace.Share, error) {
	out := map[string][]workspace.Share{}

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListSharesOfOpenWorkspaces(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the open workspaces' shares: %w", err)
		}

		for i := range rows {
			s := shareFrom(rows[i])
			out[s.WorkspaceID] = append(out[s.WorkspaceID], s)
		}

		return nil
	})

	return out, err
}

// WorkspacesSharedWith is the workspaces shared with one person by GitHub's id for them,
// newest first: the open ones, and the ended ones when asked, at most limit. An id that
// is not positive is nobody's, and lists nothing.
func (a *Allocator) WorkspacesSharedWith(ctx context.Context, person int64, includeEnded bool, limit int,
) ([]workspace.Workspace, error) {
	if person <= 0 {
		return nil, nil
	}

	var out []workspace.Workspace

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListWorkspacesSharedWith(ctx, ledgerdb.ListWorkspacesSharedWithParams{
			GranteeID: person, IncludeEnded: boolInt(includeEnded), MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the workspaces shared with GitHub user %d: %w", person, err)
		}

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

// WorkspaceShareEvents is one workspace's share audit events, newest first, at most
// limit.
func (a *Allocator) WorkspaceShareEvents(ctx context.Context, id string, limit int) ([]ShareEvent, error) {
	var out []ShareEvent

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceShareEvents(ctx, ledgerdb.ListWorkspaceShareEventsParams{
			WorkspaceID: id, MaxRows: int64(max(limit, 1)),
		})
		if err != nil {
			return fmt.Errorf("alloc: read workspace %s's share events: %w", id, err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, ShareEvent{ID: r.ID, At: r.At, WorkspaceID: r.WorkspaceID, Kind: ShareEventKind(r.Kind),
				GranteeKind: workspace.GranteeKind(r.GranteeKind), GranteeID: r.GranteeID, GranteeLogin: r.GranteeLogin,
				Role: workspace.Role(r.Role), ActorID: r.ActorID, Actor: r.Actor})
		}

		return nil
	})

	return out, err
}

func (a *Allocator) recordShareEventTx(ctx context.Context, q state.WriteOps, e ShareEvent) error {
	id, err := newLeaseID()
	if err != nil {
		return err
	}

	if err := q.InsertWorkspaceShareEvent(ctx, ledgerdb.InsertWorkspaceShareEventParams{
		ID: id, At: ts(a.now()), WorkspaceID: e.WorkspaceID, Kind: string(e.Kind), GranteeKind: string(e.GranteeKind),
		GranteeID: e.GranteeID, GranteeLogin: e.GranteeLogin, Role: string(e.Role), ActorID: e.ActorID, Actor: e.Actor,
	}); err != nil {
		return fmt.Errorf("alloc: record the share's %s audit event: %w", e.Kind, err)
	}

	return nil
}

func shareFrom(r ledgerdb.WorkspaceShare) workspace.Share {
	return workspace.Share{WorkspaceID: r.WorkspaceID, GrantID: r.GrantID, Kind: workspace.GranteeKind(r.GranteeKind),
		GranteeID: r.GranteeID, GranteeLogin: r.GranteeLogin, Role: workspace.Role(r.Role), GrantedByID: r.GrantedByID,
		GrantedBy: r.GrantedBy, GrantedAt: r.GrantedAt, UpdatedAt: r.UpdatedAt}
}
