package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A workspace's shares as the API's backend keeps and proves them (#1322): the rows are
// the ledger's, and a grantee is proved through the workspaces App the workspace
// controller's request side asks, whose proofs a short cache keeps.

// grantProofLife is how long GitHub's word that a person may read, or write, a
// repository answers again without asking: as long as a session's grant is trusted
// before it is rechecked (ADR-036's authorization_recheck default). Only a yes is kept;
// a refusal and could-not-tell are asked again every time.
const grantProofLife = 5 * time.Minute

// grantProofBound bounds one question of GitHub that several requests share.
const grantProofBound = 30 * time.Second

// grantProofsHeld bounds the proofs kept at once; past it, those whose every answer is
// older than grantProofLife are forgotten first, which answer nothing, and only then the
// rest.
const grantProofsHeld = 4096

// The proofs a person, and every person together, may cause GitHub to be asked in an
// hour (each three reads of the workspaces App's installation), counted against whoever
// asked for them: a person GitHub refuses, whose no is never kept, or an owner naming
// logins to share with, cannot spend the installation's hourly limit that every owner's
// tokens, creates and terminals share. A yes answered from what is kept costs nothing,
// and a terminal's open and rechecks, which the edge's 128 places bound, are counted
// against nobody's.
const (
	grantProofsPerPerson = 120
	grantProofsAll       = 600
)

// grantProofKey is one proof: who, of which repository by GitHub's ids and its name as
// the workspace recorded it, and whether it proved writing. A proof asks by all of them,
// so a repository whose id moved to another organisation, or whose name another took, is
// another proof.
type grantProofKey struct {
	person, repository, organisation int64
	name                             string
	write                            bool
}

// grantProof is what GitHub last said of one key: when it said yes, and when it said no.
type grantProof struct {
	yes, no time.Time
}

// grantProofs is the proofs GitHub gave lately, and what each person has spent; asking
// holds the questions in flight, so requests asking the same at once ask GitHub once.
type grantProofs struct {
	mu   sync.Mutex
	held map[grantProofKey]grantProof

	start time.Time
	spent map[int64]int
	all   int

	asking singleflight.Group
	// gone is when GitHub last said no person holds an id, which no yes asked before it
	// outlives, on any repository, kept or not yet.
	gone map[int64]time.Time
	// unreached is when GitHub last said nothing here reaches a repository, which no yes
	// asked before it outlives, for anyone, kept or not yet.
	unreached map[grantRepository]time.Time
}

// stands says no no was heard for k after asked: a yes asked then is still GitHub's word.
func (p *grantProofs) stands(k grantProofKey, asked time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return !p.supersededLocked(k, asked)
}

// grantRepository is a repository as a proof names it.
type grantRepository struct {
	repository, organisation int64
	name                     string
}

// supersededLocked says a no heard since asked answers k: GitHub's for k, its person's
// absence, or its repository reached by nothing. p.mu is held.
func (p *grantProofs) supersededLocked(k grantProofKey, asked time.Time) bool {
	repo := grantRepository{repository: k.repository, organisation: k.organisation, name: k.name}

	return !asked.After(p.held[k].no) || !asked.After(p.gone[k.person]) || !asked.After(p.unreached[repo])
}

// fresh says GitHub said yes for k less than grantProofLife before now, and has not said
// no since.
func (p *grantProofs) fresh(k grantProofKey, now time.Time) bool {
	_, ok := p.freshSince(k, now)

	return ok
}

// freshSince is fresh, with when the yes that answers was asked.
func (p *grantProofs) freshSince(k grantProofKey, now time.Time) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	at, ok := p.held[k]
	if !ok || at.yes.IsZero() || p.supersededLocked(k, at.yes) || !young(now, at.yes) {
		return time.Time{}, false
	}

	return at.yes, true
}

// keep records GitHub's answer for k, asked at asked, and answers whether it stands: a
// yes only when no no was heard after it was asked, so an older ask that answers late never
// restores, or answers its own caller with, what a newer refusal took away; a no takes away
// every yes asked before it, and a no to reading (noRead, which a write proof's refusal of
// a person with no role says too) takes away a yes to writing and to reading both.
func (p *grantProofs) keep(k grantProofKey, asked time.Time, yes, noRead bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.held == nil {
		p.held = make(map[grantProofKey]grantProof)
	}

	// FULL: what answers nothing goes first, a no too old to stand against any ask still
	// in flight among it, and then every yes; a no heard lately is never forgotten for
	// room, and the budget holds those to fewer than the table holds.
	if len(p.held) >= grantProofsHeld {
		for key, held := range p.held {
			if asked.Sub(held.yes) >= grantProofLife && asked.Sub(held.no) >= grantProofLife {
				delete(p.held, key)
			}
		}
	}

	if len(p.held) >= grantProofsHeld {
		for key, held := range p.held {
			if held.no.IsZero() {
				delete(p.held, key)
			}
		}
	}

	at := p.held[k]

	if yes {
		if p.supersededLocked(k, asked) {
			return false
		}

		// THE NEWEST YES STANDS: an older one answering late never moves it back, where a
		// no asked between the two would take away a yes it was not newer than.
		if asked.After(at.yes) {
			at.yes = asked
			p.held[k] = at
		}

		return true
	}

	keys := []grantProofKey{k}
	if noRead || !k.write {
		reading, writing := k, k
		reading.write, writing.write = false, true
		keys = []grantProofKey{reading, writing}
	}

	for _, key := range keys {
		if held := p.held[key]; asked.After(held.no) {
			held.no = asked
			p.held[key] = held
		}
	}

	return false
}

// young says a yes asked at asked is within its life at now, by the older of the monotonic
// clock's age, which a wall clock stepped back cannot make young, and the wall clock's, which
// counts a host's sleep the monotonic clock does not; a clock reading before it is not.
func young(now, asked time.Time) bool {
	age, wall := now.Sub(asked), now.Round(0).Sub(asked.Round(0))

	return age >= 0 && max(age, wall) < grantProofLife
}

// ProofKept says GitHub's yes to person seeing ws, or writing it with write, is still kept
// and stands, asking GitHub nothing.
func (e *edgeWorkspaces) ProofKept(ws workspace.Workspace, person int64, write bool) bool {
	key := grantProofKey{person: person, repository: ws.RepositoryID, organisation: ws.OrganisationID,
		name: strings.ToLower(ws.Repository), write: write}

	return e.proofs.fresh(key, e.now())
}

// forget records that GitHub said at asked no person holds person's id, so no yes asked
// before it answers again, on any repository, kept already or answering later.
func (p *grantProofs) forget(person int64, asked time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.gone == nil {
		p.gone = make(map[int64]time.Time)
	}

	if asked.After(p.gone[person]) {
		p.gone[person] = asked
	}
}

// unreachable records that GitHub said at asked nothing here reaches k's repository, which
// is no one person's answer: no yes of anyone's about it asked before it answers again, kept
// already or answering later.
func (p *grantProofs) unreachable(k grantProofKey, asked time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.unreached == nil {
		p.unreached = make(map[grantRepository]time.Time)
	}

	repo := grantRepository{repository: k.repository, organisation: k.organisation, name: k.name}
	if asked.After(p.unreached[repo]) {
		p.unreached[repo] = asked
	}
}

// standsFresh says a yes for k asked at asked still answers at now: no no heard since, and
// younger than grantProofLife.
func (p *grantProofs) standsFresh(k grantProofKey, asked, now time.Time) bool {
	superseded, fresh := p.judge(k, asked, now)

	return !superseded && fresh
}

// judge is, in one look, whether a no was heard for k after asked (superseded), and whether
// a yes asked at asked is still within its life at now (fresh).
func (p *grantProofs) judge(k grantProofKey, asked, now time.Time) (bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.supersededLocked(k, asked), young(now, asked)
}

// spend counts one question of payer's against the hour's budget, and says whether it
// fits. The clock is read under the lock, and the hour only moves forward.
func (p *grantProofs) spend(payer int64, now func() time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if at := now(); p.spent == nil || at.Sub(p.start) >= time.Hour {
		p.start, p.spent, p.all = at, map[int64]int{}, 0
	}

	if p.spent[payer] >= grantProofsPerPerson || p.all >= grantProofsAll {
		return false
	}

	p.spent[payer]++
	p.all++

	return true
}

func (e *edgeWorkspaces) Shares(ctx context.Context, id string) ([]workspace.Share, error) {
	return e.a.WorkspaceShares(ctx, id)
}

func (e *edgeWorkspaces) SharedWith(ctx context.Context, person int64, ended bool, limit int,
) ([]workspace.Workspace, error) {
	return e.a.WorkspacesSharedWith(ctx, person, ended, limit)
}

// refuseNoGranteeProof is a control plane that cannot ask GitHub about a grantee: no
// target's workspaces App serves workspaces, or none reaches the repository.
var refuseNoGranteeProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
	Message: "this control plane cannot prove who may see a repository: no target has a workspaces App"}

// ResolveGrantee names login by GitHub's id through the workspaces App serving ws's
// repository, the question counted against ws's owner, who asks it: a login GitHub knows
// nobody by is api.ErrNotProved, a repository no App reaches a refusal in billet's words,
// past the owner's budget api.ErrTooManyProofs, and anything else could-not-tell.
func (e *edgeWorkspaces) ResolveGrantee(ctx context.Context, ws workspace.Workspace, login string) (int64, error) {
	if !e.proofs.spend(ws.OwnerID, e.now) {
		return 0, api.ErrTooManyProofs
	}

	asked := e.now()
	id, err := e.req.ResolveGrantee(ctx, ws, login)

	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, ErrWorkspacesAppAmbiguous):
		return 0, err
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return 0, refuseNoGranteeProof
	case errors.Is(err, github.ErrNotCovered) || errors.Is(err, github.ErrOutsideTarget) ||
		errors.Is(err, ErrNoWorkspacesApp):
		// NO APP HERE SERVES THE REPOSITORY'S TARGET, which is everyone's answer, not the
		// owner's. A lookup by name answering it is not covered or outside the target may be
		// of another repository the name now names, so only the proofs by id decide that.
		if ws.RepositoryID > 0 && errors.Is(err, ErrNoWorkspacesApp) &&
			!errors.Is(err, ErrWorkspacesAppAmbiguous) {
			e.proofs.unreachable(grantProofKey{repository: ws.RepositoryID, organisation: ws.OrganisationID,
				name: strings.ToLower(ws.Repository)}, asked)
		}

		return 0, &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
			Message: "no workspaces App of this deployment reaches " + ws.Repository}
	case errors.Is(err, github.ErrNoWriteAccess):
		return 0, fmt.Errorf("%w: %w", api.ErrNotProved, err)
	}

	return 0, err
}

// ProveGrantee proves person able to read ws's repository, or to write it when write,
// through the workspace controller's request side, a recent yes answering unless ask is
// fresh, the question counted against ask's payer. GitHub's refusal, and a repository
// nothing here can ask about, are api.ErrNotProved: what cannot be proved gives nobody
// access. Requests asking the same, not fresh, at once ask GitHub once and share its
// answer.
func (e *edgeWorkspaces) ProveGrantee(ctx context.Context, ws workspace.Workspace, person int64, write bool,
	ask api.Ask,
) error {
	key := grantProofKey{person: person, repository: ws.RepositoryID, organisation: ws.OrganisationID,
		name: strings.ToLower(ws.Repository), write: write}

	if ask.Fresh {
		// A FRESH QUESTION IS BOUNDED as a shared one is: one GitHub answers late is never
		// kept against a refusal heard meanwhile and forgotten.
		asking, cancel := context.WithTimeout(ctx, grantProofBound)
		defer cancel()

		_, err := e.prove(asking, ws, key, ask.Payer)

		return err
	}

	if ws.RepositoryID > 0 && e.proofs.fresh(key, e.now()) {
		return nil
	}

	flight := fmt.Sprintf("%d/%d/%d/%s/%t/%d", key.person, key.repository, key.organisation, key.name, key.write,
		ask.Payer)

	// THE QUESTION IS NO ONE CALLER'S: it runs on a bound of its own, so the first caller
	// giving up never answers the others with its cancellation, and each caller waits only
	// as long as its own context. A panic in it is could-not-tell to everyone waiting, never
	// a crash of the process, which a goroutine of singleflight's would otherwise be.
	result := e.proofs.asking.DoChan(flight, func() (any, error) {
		return e.shared(ctx, ws, key, ask.Payer)
	})

	select {
	case r := <-result:
		if r.Err != nil {
			return r.Err
		}

		// A YES SHARED WITH THIS CALLER STANDS ONLY WHILE NO NEWER NO WAS HEARD: one may have
		// been between GitHub's answer, or the kept yes that answered, and this caller's
		// reading it. A yes that says no time is could-not-tell.
		asked, ok := r.Val.(time.Time)

		if !ok || asked.IsZero() {
			return fmt.Errorf("a grantee's proof for GitHub user %d answered yes at no time", person)
		}

		// ONE LOOK decides: a no heard since is GitHub's refusal, never could-not-tell.
		switch superseded, fresh := e.proofs.judge(key, asked, e.now()); {
		case superseded:
			return fmt.Errorf("%w: GitHub refused GitHub user %d after it was asked", api.ErrNotProved, person)
		case !fresh:
			// OUTLIVED WHILE THIS CALLER WAITED: could-not-tell rather than taken past its life,
			// and the next request asks again.
			return fmt.Errorf("a grantee's proof for GitHub user %d outlived its life while it was shared", person)
		}

		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shared is the question several callers share: answered from what is kept if it was
// answered while this caller waited to ask, so nothing is asked or paid for twice; else
// asked on a bound of its own. A panic in it is could-not-tell to everyone waiting.
func (e *edgeWorkspaces) shared(ctx context.Context, ws workspace.Workspace, key grantProofKey, payer int64,
) (any, error) {
	var (
		asked time.Time
		err   error
	)

	func() {
		defer func() {
			if r := recover(); r != nil {
				asked, err = time.Time{}, fmt.Errorf("a grantee's proof panicked: %v", r)
			}
		}()

		if at, ok := e.proofs.freshSince(key, e.now()); ok {
			asked = at

			return
		}

		asking, cancel := context.WithTimeout(context.WithoutCancel(ctx), grantProofBound)
		defer cancel()

		asked, err = e.prove(asking, ws, key, payer)
	}()

	return asked, err
}

// prove asks GitHub about key, counted against payer (nobody for 0), keeps its yes or its
// no, and answers when it asked.
func (e *edgeWorkspaces) prove(ctx context.Context, ws workspace.Workspace, key grantProofKey, payer int64,
) (time.Time, error) {
	if payer != 0 && !e.proofs.spend(payer, e.now) {
		return time.Time{}, api.ErrTooManyProofs
	}

	asked := e.now()

	person, write := key.person, key.write
	err := e.req.ProveGrantee(ctx, ws, person, write)

	switch {
	case err == nil && e.proofs.keep(key, asked, true, false):
		return asked, nil
	case err == nil:
		// A NEWER NO WAS HEARD WHILE THIS WAS ASKED: GitHub's latest word stands.
		return asked, fmt.Errorf("%w: GitHub refused GitHub user %d after it was asked", api.ErrNotProved, person)
	case grantRefused(err):
		// A REFUSAL THAT SAYS NOTHING CAN READ the repository (no role, no App reaching it, a
		// repository outside the target) takes away reading too; GitHub knowing no such
		// person takes away everything kept of them, on every repository.
		e.proofs.keep(key, asked, false, errors.Is(err, github.ErrNoReadAccess) ||
			errors.Is(err, github.ErrNotCovered) || errors.Is(err, github.ErrOutsideTarget) ||
			errors.Is(err, ErrNoWorkspacesApp))

		if errors.Is(err, github.ErrNoSuchPerson) {
			e.proofs.forget(key.person, asked)
		}

		if errors.Is(err, github.ErrNotCovered) || errors.Is(err, github.ErrOutsideTarget) ||
			errors.Is(err, ErrNoWorkspacesApp) {
			e.proofs.unreachable(key, asked)
		}

		return asked, fmt.Errorf("%w: %w", api.ErrNotProved, err)
	}

	return asked, err
}

// grantRefused says a grantee's proof failed for a reason that is an answer: GitHub's
// refusal, a repository no workspaces App here reaches, no App at all, or a workspace
// whose ids were never recorded. Anything else is could-not-tell.
func grantRefused(err error) bool {
	switch {
	// WHICH APP TO ASK IS THE CONFIGURATION'S AMBIGUITY, which says nothing of the person.
	case github.Undecided(err), errors.Is(err, ErrWorkspacesAppAmbiguous):
		return false
	case errors.Is(err, github.ErrNoWriteAccess), errors.Is(err, github.ErrNoReadAccess),
		errors.Is(err, github.ErrNotCovered), errors.Is(err, github.ErrOutsideTarget),
		errors.Is(err, ErrNoWorkspacesApp), errors.Is(err, workspacectl.ErrNoWriteProof):
		return true
	}

	return errors.Is(err, alloc.ErrWorkspaceRefused) && !errors.Is(err, workspacectl.ErrNotProved)
}

func (e *edgeWorkspaces) Share(ctx context.Context, call api.ShareCall) (workspace.Share, error) {
	s, err := e.a.ShareWorkspace(ctx, alloc.ShareRequest{WorkspaceID: call.Workspace.ID, OwnerID: call.Owner.ID,
		Owner: call.Owner.Login, Kind: call.Kind, GranteeID: call.GranteeID, GranteeLogin: call.GranteeLogin,
		Role: call.Role})

	return s, shareError(err)
}

func (e *edgeWorkspaces) Unshare(ctx context.Context, id string, owner api.WorkspaceOwner, kind workspace.GranteeKind,
	login string, githubID int64,
) (workspace.Share, error) {
	s, err := e.a.UnshareWorkspace(ctx, alloc.UnshareRequest{WorkspaceID: id, OwnerID: owner.ID, Actor: owner.Login,
		Kind: kind, GranteeLogin: login, GranteeID: githubID})

	return s, shareError(err)
}

// shareError is a share's ledger error as the person is told it.
func shareError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, alloc.ErrWorkspaceNotFound):
		return api.ErrNoWorkspace
	case errors.Is(err, alloc.ErrShareNotFound):
		return api.ErrNoShare
	case errors.Is(err, alloc.ErrShareRefused):
		words := strings.TrimPrefix(err.Error(), alloc.ErrShareRefused.Error()+": ")

		return &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
			Message: strings.TrimPrefix(words, "workspace: ")}
	}

	return err
}
