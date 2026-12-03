package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// hubotGrant is GitHub user 2002's session grant, which sees acme.
func hubotGrant(t *testing.T) *webauth.Grant {
	t.Helper()

	return webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "hubot",
		SubjectID: "2002"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
}

func hubotShare(role workspace.Role) []workspace.Share {
	return []workspace.Share{{WorkspaceID: previewWS, Kind: workspace.GranteePerson, GranteeID: 2002,
		GranteeLogin: "hubot", Role: role, GrantID: "g1"}}
}

// A COLLABORATOR ATTACHES, PROVED A WRITER BY GITHUB NOW AND THE OWNER PROVED TOO; THEIR
// TERMINAL IS SHARED, AND ITS BINDING NAMES THEM. A VIEWER IS REFUSED, ASKED NOTHING OF A
// TERMINAL'S PROOF (#1322).
func TestACollaboratorAttachesOnTheirOwnAndTheOwnersProof(t *testing.T) {
	t.Parallel()

	var proofs []string

	streams := &attachStreams{}
	a, bindings := anAttach(attachProver{}, streams)
	owned := countingProver{}
	a.prover = &owned
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: aRunningPreviewWorkspace(),
		shares: hubotShare(workspace.RoleCollaborator), writers: map[int64]bool{2002: true}, proofs: &proofs})

	att, refused := a.Open(t.Context(), hubotGrant(t), previewWS)
	if refused != nil {
		t.Fatalf("a collaborator's attach was refused: %+v", refused)
	}
	defer att.End()

	// THE OWNER IS PROVED BY THE WORKSPACE'S OWN IDS, never the collaborator's; the
	// collaborator fresh, and again, from that proof, as the open reads the workspace back,
	// each paid for by the collaborator.
	if !att.Shared || !slices.Equal(owned.owners, []int64{1001}) ||
		!slices.Equal(proofs, []string{"2002 write=true fresh=true payer=2002", "2002 write=true fresh=false payer=2002"}) {
		t.Errorf("the attach is shared %t, the owner proved as %v, the grantee asked %q", att.Shared, owned.owners,
			proofs)
	}

	// A RECHECK PROVES BOTH AGAIN, the collaborator fresh, paid for by nobody: an open
	// terminal is bounded by its places, and a budget spent by others never ends it.
	if refused := a.Recheck(t.Context(), hubotGrant(t), previewWS); refused != nil {
		t.Fatalf("a collaborator's recheck: %+v", refused)
	}

	if !slices.Equal(owned.owners, []int64{1001, 1001}) || len(proofs) != 3 || proofs[2] != "2002 write=true fresh=true payer=0" {
		t.Errorf("a recheck proved the owner as %v and asked %q", owned.owners, proofs)
	}

	bindings.mu.Lock()
	var bound []api.Access
	for b := range bindings.bound {
		bound = append(bound, b.access)
	}
	bindings.mu.Unlock()

	if len(bound) != 1 || bound[0].Person != 2002 || bound[0].Basis != "collaborator" || !bound[0].ProvedWriter {
		t.Errorf("the binding is %+v, want the collaborator's", bound)
	}

	// A VIEWER IS TOLD A TERMINAL IS NOT THEIRS, and nothing is opened.
	opened := len(streams.opens)
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: aRunningPreviewWorkspace(), shares: hubotShare(workspace.RoleViewer),
		writers: map[int64]bool{2002: true}})

	if _, refused := a.Open(t.Context(), hubotGrant(t), previewWS); refused == nil ||
		refused.Status != http.StatusForbidden {
		t.Errorf("a viewer's attach answered %+v, want 403", refused)
	}

	if len(streams.opens) != opened {
		t.Errorf("a viewer's refused attach opened a stream")
	}
}

// countingProver proves the owner, recording whose owner id each proof was asked by.
type countingProver struct{ owners []int64 }

func (p *countingProver) ProveOwner(_ context.Context, ws workspace.Workspace, _ string) error {
	p.owners = append(p.owners, ws.OwnerID)

	return nil
}

// A SHARE'S BINDING ENDS, WITH ITS CAUSE, WITHIN A PASS OF ITS SHARE NO LONGER GIVING WHAT
// IT WAS OPENED FOR: a viewer's preview at a revocation, a collaborator's terminal at a
// downgrade, while the preview the downgrade leaves stands; and a binding a writers share
// opened ends when the writers share goes, though a share naming the person remains (#1322).
func TestAShareBindingEndsWhenItsShareNoLongerGivesIt(t *testing.T) {
	t.Parallel()

	collaborator := hubotShare(workspace.RoleCollaborator)
	viewer := hubotShare(workspace.RoleViewer)
	writers := append(hubotShare(workspace.RoleViewer), workspace.Share{WorkspaceID: previewWS,
		Kind: workspace.GranteeWriters, Role: workspace.RoleCollaborator, GrantID: "w1"})
	regranted := hubotShare(workspace.RoleCollaborator)
	regranted[0].GrantID = "g2"

	named := func(t edge.PreviewTarget) edge.PreviewTarget {
		t.ShareVia, t.ShareVersion = string(workspace.GranteePerson), "g1"

		return t
	}

	for name, tc := range map[string]struct {
		before, after []workspace.Share
		target        edge.PreviewTarget
		ends          bool
	}{
		"a viewer's preview, revoked": {viewer, nil,
			named(edge.PreviewTarget{Person: 2002, Basis: "viewer"}), true},
		"a collaborator's terminal, downgraded": {collaborator, viewer,
			named(edge.PreviewTarget{Person: 2002, Basis: "collaborator", ProvedWriter: true, Attach: true}), true},
		"a collaborator's preview, downgraded": {collaborator, viewer,
			named(edge.PreviewTarget{Person: 2002, Basis: "collaborator", ProvedWriter: true}), false},
		"a collaborator's terminal, revoked and granted again between two looks": {collaborator, regranted,
			named(edge.PreviewTarget{Person: 2002, Basis: "collaborator", ProvedWriter: true, Attach: true}), true},
		"a terminal the writers share opened, the writers share revoked": {writers, viewer,
			edge.PreviewTarget{Person: 2002, Basis: "collaborator", ShareVia: string(workspace.GranteeWriters),
				ShareVersion: "w1", ProvedWriter: true, Attach: true}, true},
		"a preview, another person's share revoked": {append(viewer, workspace.Share{WorkspaceID: previewWS,
			Kind: workspace.GranteePerson, GranteeID: 3003, Role: workspace.RoleViewer, GrantID: "g3"}), viewer,
			named(edge.PreviewTarget{Person: 2002, Basis: "viewer"}), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
					shares: map[string][]workspace.Share{previewWS: tc.before}}
				p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

				ctx, stop := context.WithCancel(t.Context())
				defer stop()

				go p.Run(ctx)

				target := tc.target
				target.Workspace, target.Compute, target.Ports = previewWS, previewCompute, []uint16{3000}

				life, cancel := p.Bind(t.Context(), target)
				defer cancel()

				time.Sleep(3 * previewBindEvery)
				synctest.Wait()

				if err := life.Err(); err != nil {
					t.Fatalf("a binding its share still gives ended: %v", err)
				}

				ledger.set(func(l *previewLedgerFake) { l.shares = map[string][]workspace.Share{previewWS: tc.after} })

				time.Sleep(previewBindEvery + time.Second)
				synctest.Wait()

				switch {
				case tc.ends && !errors.Is(context.Cause(life), edge.ErrAccessRevoked):
					t.Errorf("the binding ended with %v, want ErrAccessRevoked", context.Cause(life))
				case !tc.ends && life.Err() != nil:
					t.Errorf("the binding ended: %v", context.Cause(life))
				}
			})
		})
	}
}

// A BINDING THAT NAMES NO BASIS HOLDS NOTHING: only a target saying it is the owner's is
// exempt from the shares, so one that forgot to say ends at the next pass.
func TestABindingNamingNoBasisEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
			shares: map[string][]workspace.Share{previewWS: hubotShare(workspace.RoleCollaborator)}}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		go p.Run(ctx)

		life, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute,
			Ports: []uint16{3000}, Person: 2002})
		defer cancel()

		time.Sleep(previewBindEvery + time.Second)
		synctest.Wait()

		if !errors.Is(context.Cause(life), edge.ErrAccessRevoked) {
			t.Errorf("a binding naming no basis ended with %v, want ErrAccessRevoked", context.Cause(life))
		}
	})
}

// THE NEWEST YES STANDS: an older yes answering after a newer one never moves the kept yes
// back, where a no asked between the two would then take it away.
func TestAnOlderYesNeverMovesANewerOneBack(t *testing.T) {
	t.Parallel()

	var p grantProofs

	key := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	p.keep(key, t0.Add(2*time.Second), true, false)
	p.keep(key, t0, true, false)
	p.keep(key, t0.Add(time.Second), false, false)

	if !p.fresh(key, t0.Add(3*time.Second)) {
		t.Error("a no asked before the newest yes took it away")
	}
}

// A QUESTION ANSWERED FROM WHAT IS KEPT SAYS WHEN THAT YES WAS ASKED, so each caller sharing
// it holds it to GitHub's newer word; a yes at no time is never taken as one.
func TestASharedAnswerFromTheKeptYesSaysWhenItWasAsked(t *testing.T) {
	t.Parallel()

	_, a, _ := controllerOver(t)
	access := &granteeAccess{}
	e := edgeOver(t, a, access)
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return t0.Add(time.Minute) }

	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}
	key := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	e.proofs.keep(key, t0, true, false)

	asked, err := e.shared(t.Context(), ws, key, 2002)
	if at, ok := asked.(time.Time); err != nil || !ok || !at.Equal(t0) || access.asked != 0 {
		t.Fatalf("a shared answer from the kept yes = %v, %v after %d asks, want the yes's own time", asked, err,
			access.asked)
	}

	// A NO HEARD AFTER IT: the time it carries no longer stands.
	e.proofs.keep(key, t0.Add(time.Second), false, false)

	if e.proofs.stands(key, t0) {
		t.Error("the kept yes's time stands after a newer no")
	}
}

// AN AMBIGUOUS WORKSPACES APP IS COULD-NOT-TELL TO AN OWNER'S TERMINAL TOO: which App to ask
// is the configuration's question, never an answer that no App covers the repository.
func TestAnOwnersTerminalOnAnAmbiguousAppCouldNotTell(t *testing.T) {
	t.Parallel()

	a, _ := anAttach(attachProver{err: fmt.Errorf("%w: %w: %w", workspacectl.ErrNotProved,
		ErrWorkspacesAppAmbiguous, ErrNoWorkspacesApp)}, &attachStreams{})

	if _, refused := a.Open(t.Context(), theOwner(t), previewWS); refused != refuseAttachUnproved {
		t.Errorf("an owner's terminal on an ambiguous App answered %+v, want could-not-tell", refused)
	}
}

// A REFUSAL THAT SAYS NOTHING CAN READ THE REPOSITORY TAKES AWAY READING TOO, and GitHub
// knowing no such person takes away everything kept of them, on every repository.
func TestARefusalOfCoverageOrOfThePersonTakesAwayTheirReading(t *testing.T) {
	t.Parallel()

	api0 := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}
	web := workspace.Workspace{ID: previewWS, Repository: "acme/web", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 8888}
	reading := func(ws workspace.Workspace) grantProofKey {
		return grantProofKey{person: 2002, repository: ws.RepositoryID, organisation: ws.OrganisationID,
			name: strings.ToLower(ws.Repository)}
	}

	for name, tc := range map[string]struct {
		refusal                   error
		apiGone, web, othersOnAPI bool
	}{
		"a repository no App reaches": {fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNotCovered),
			true, false, true},
		"a repository outside the target": {fmt.Errorf("%w: %w", workspacectl.ErrNotProved,
			github.ErrOutsideTarget), true, false, true},
		"no such person": {fmt.Errorf("%w: %w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess,
			github.ErrNoSuchPerson), true, true, false},
		"an archived repository": {fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess),
			false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, a, _ := controllerOver(t)
			access := &granteeAccess{}
			e := edgeOver(t, a, access)

			for _, ws := range []workspace.Workspace{api0, web} {
				if err := e.ProveGrantee(t.Context(), ws, 2002, false, api.Ask{Fresh: true}); err != nil {
					t.Fatalf("the read of %s: %v", ws.Repository, err)
				}
			}

			if err := e.ProveGrantee(t.Context(), api0, 3003, false, api.Ask{Fresh: true}); err != nil {
				t.Fatalf("another person's read of acme/api: %v", err)
			}

			access.err = tc.refusal
			if err := e.ProveGrantee(t.Context(), api0, 2002, true, api.Ask{Fresh: true}); !errors.Is(err,
				api.ErrNotProved) {
				t.Fatalf("the refused write: %v", err)
			}

			if kept := e.proofs.fresh(reading(api0), e.now()); kept == tc.apiGone {
				t.Errorf("the read of acme/api kept %t after the refusal, want %t", kept, !tc.apiGone)
			}

			if kept := e.proofs.fresh(reading(web), e.now()); kept == tc.web {
				t.Errorf("the read of acme/web kept %t after the refusal, want %t", kept, !tc.web)
			}

			// A REPOSITORY NOTHING REACHES is no one person's answer: everyone's read of it goes.
			other := reading(api0)
			other.person = 3003

			if kept := e.proofs.fresh(other, e.now()); kept == tc.othersOnAPI {
				t.Errorf("another person's read of acme/api kept %t after the refusal, want %t", kept,
					!tc.othersOnAPI)
			}
		})
	}
}

// AN OWNER NAMING A LOGIN TOLD NO APP HERE SERVES THE REPOSITORY tells everyone's proofs of
// it; a lookup by name told only that the repository is not covered may be of another
// repository the name now names, and leaves them to the proofs by id.
func TestAGranteesLookupToldNothingReachesTheRepositoryTakesAwayEveryonesProofs(t *testing.T) {
	t.Parallel()

	_, a, _ := controllerOver(t)
	access := &granteeAccess{}
	e := edgeOver(t, a, access)
	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}

	if err := e.ProveGrantee(t.Context(), ws, 3003, false, api.Ask{Fresh: true}); err != nil {
		t.Fatalf("a read of acme/api: %v", err)
	}

	access.err = fmt.Errorf("%w: %w", workspacectl.ErrNotProved, ErrNoWorkspacesApp)
	if _, err := e.ResolveGrantee(t.Context(), ws, "hubot"); err == nil {
		t.Fatal("a lookup told nothing reaches the repository answered an id")
	}

	key := grantProofKey{person: 3003, repository: 7777, organisation: 9919, name: "acme/api"}
	if e.proofs.fresh(key, e.now()) {
		t.Error("another person's read of a repository nothing reaches was kept")
	}
}

// NOTHING REACHING A REPOSITORY OUTLIVES ANYONE'S YES ASKED BEFORE IT, kept already or
// answering later: a yes asked before GitHub said nothing here reaches it never stands.
func TestAnUnreachableRepositoryOutlivesAYesAnsweringLater(t *testing.T) {
	t.Parallel()

	var p grantProofs

	asker := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	other := asker
	other.person = 3003
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	p.unreachable(asker, t0.Add(time.Second))

	if p.keep(other, t0, true, false) || p.fresh(other, t0.Add(2*time.Second)) || p.stands(other, t0) {
		t.Error("another person's yes asked before the repository was unreachable stood")
	}

	if !p.keep(other, t0.Add(2*time.Second), true, false) || !p.fresh(other, t0.Add(3*time.Second)) {
		t.Error("a yes asked after the repository was unreachable did not stand")
	}
}

// NO SUCH PERSON OUTLIVES A YES ASKED BEFORE IT, kept already or answering later: a yes asked
// before GitHub said no person holds the id never stands, on any repository.
func TestNoSuchPersonOutlivesAYesAnsweringLater(t *testing.T) {
	t.Parallel()

	var p grantProofs

	web := grantProofKey{person: 2002, repository: 8888, organisation: 9919, name: "acme/web"}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	p.forget(2002, t0.Add(time.Second))

	if p.keep(web, t0, true, false) || p.fresh(web, t0.Add(2*time.Second)) || p.stands(web, t0) {
		t.Error("a yes asked before no such person stood")
	}

	if !p.keep(web, t0.Add(2*time.Second), true, false) || !p.fresh(web, t0.Add(3*time.Second)) {
		t.Error("a yes asked after no such person did not stand")
	}
}

// A BINDING NAMING A BASIS BILLET DOES NOT KNOW HOLDS NOTHING, whatever grant it names: the
// grant's role, not a name, says what it gives.
func TestABindingNamingAnUnknownBasisEndsWhateverGrantItNames(t *testing.T) {
	t.Parallel()

	for _, basis := range []string{"", "admin"} {
		synctest.Test(t, func(t *testing.T) {
			ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
				shares: map[string][]workspace.Share{previewWS: hubotShare(workspace.RoleCollaborator)}}
			p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

			ctx, stop := context.WithCancel(t.Context())
			defer stop()

			go p.Run(ctx)

			life, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute,
				Ports: []uint16{3000}, Person: 2002, Basis: basis, ShareVia: string(workspace.GranteePerson),
				ShareVersion: "g1"})
			defer cancel()

			time.Sleep(previewBindEvery + time.Second)
			synctest.Wait()

			if !errors.Is(context.Cause(life), edge.ErrAccessRevoked) {
				t.Errorf("a binding of basis %q on a standing grant ended with %v, want ErrAccessRevoked", basis,
					context.Cause(life))
			}
		})
	}
}

// A WAITER'S YES IS JUDGED IN ONE LOOK: a no heard since it was asked is GitHub's refusal,
// whether or not the yes also outlived its life, never could-not-tell.
func TestAWaitersYesIsJudgedInOneLook(t *testing.T) {
	t.Parallel()

	var p grantProofs

	key := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	p.keep(key, t0, true, false)
	p.keep(key, t0.Add(time.Second), false, false)

	if superseded, _ := p.judge(key, t0, t0.Add(grantProofLife+time.Minute)); !superseded {
		t.Error("a yes a newer no took away, past its life too, is not judged superseded")
	}

	if superseded, fresh := p.judge(key, t0.Add(2*time.Second), t0.Add(3*time.Second)); superseded || !fresh {
		t.Errorf("a yes asked after the no is judged superseded %t, fresh %t", superseded, fresh)
	}
}

// A YES TAKEN BY A CALLER THAT WAITED STANDS ONLY WITHIN ITS LIFE, as well as before any newer
// no.
func TestAYesStandsForAWaiterOnlyWithinItsLife(t *testing.T) {
	t.Parallel()

	var p grantProofs

	key := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	p.keep(key, t0, true, false)

	if !p.standsFresh(key, t0, t0.Add(grantProofLife-time.Second)) {
		t.Error("a yes within its life does not stand")
	}

	if p.standsFresh(key, t0, t0.Add(grantProofLife)) {
		t.Error("a yes past its life stands")
	}
}

// AN OWNER'S BINDING READS NO SHARES, and a share's binding ends with every other when the
// shares cannot be read.
func TestSharesAreReadOnlyForAShareBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ledger := &previewLedgerFake{ws: aRunningPreviewWorkspace(), found: true,
			sharesErr: errors.New("the ledger did not answer")}
		p := newEdgePreviews(ledger, &previewStreamsFake{}, previewsConfigured(3000), discard())

		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		go p.Run(ctx)

		owner, cancel := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS, Compute: previewCompute,
			Ports: []uint16{3000}, Person: 1001, Basis: edge.BasisOwner})
		defer cancel()

		time.Sleep(3 * previewBindEvery)
		synctest.Wait()

		if err := owner.Err(); err != nil {
			t.Fatalf("an owner's binding ended over shares it never needed: %v", err)
		}

		shared, cancelShared := p.Bind(t.Context(), edge.PreviewTarget{Workspace: previewWS,
			Compute: previewCompute, Ports: []uint16{3000}, Person: 2002, Basis: "viewer"})
		defer cancelShared()

		time.Sleep(previewBindEvery + time.Second)
		synctest.Wait()

		// THE SHARE'S AS ITS AUTHORISATION THAT COULD NOT BE TOLD, the owner's as its compute.
		if !errors.Is(context.Cause(shared), edge.ErrAccessRevoked) || !errors.Is(context.Cause(owner),
			context.Canceled) || errors.Is(context.Cause(owner), edge.ErrAccessRevoked) {
			t.Errorf("shares that could not be read ended the share's binding with %v and the owner's with %v",
				context.Cause(shared), context.Cause(owner))
		}
	})
}

// A GRANTEE'S PROOF IS KEPT ONLY AS A YES, FOR FIVE MINUTES, AND A FRESH ASK IGNORES IT;
// GITHUB'S NO IS A REFUSAL AND ITS SILENCE COULD-NOT-TELL, NEITHER KEPT.
func TestAGranteesProofIsKeptOnlyAsAYesAndBriefly(t *testing.T) {
	t.Parallel()

	access := &granteeAccess{}
	_, a, _ := controllerOver(t)

	e := edgeOver(t, a, access)
	e.now = func() time.Time { return access.now }
	access.now = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}
	ctx := t.Context()

	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); err != nil || access.asked != 1 {
		t.Fatalf("the first proof: %v after %d asks", err, access.asked)
	}

	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); err != nil || access.asked != 1 {
		t.Errorf("a proof a minute old was asked again: %v after %d asks", err, access.asked)
	}

	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Fresh: true}); err != nil || access.asked != 2 {
		t.Errorf("a fresh proof was not asked: %v after %d asks", err, access.asked)
	}

	// A WRITE IS ANOTHER PROOF than a read.
	if err := e.ProveGrantee(ctx, ws, 2002, true, api.Ask{Payer: 2002}); err != nil || access.asked != 3 {
		t.Errorf("a writer's proof answered from a reader's: %v after %d asks", err, access.asked)
	}

	access.now = access.now.Add(grantProofLife)
	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); err != nil || access.asked != 4 {
		t.Errorf("a proof five minutes old answered: %v after %d asks", err, access.asked)
	}

	access.err = github.ErrNoReadAccess
	if err := e.ProveGrantee(ctx, ws, 3003, false, api.Ask{Payer: 3003}); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("GitHub's no answered %v, want ErrNotProved", err)
	}

	if err := e.ProveGrantee(ctx, ws, 3003, false, api.Ask{Payer: 3003}); !errors.Is(err, api.ErrNotProved) || access.asked != 6 {
		t.Errorf("a no was kept: %v after %d asks", err, access.asked)
	}

	access.err = &github.APIError{Status: http.StatusBadGateway}
	if err := e.ProveGrantee(ctx, ws, 4004, false, api.Ask{Payer: 4004}); err == nil || errors.Is(err, api.ErrNotProved) {
		t.Errorf("GitHub's silence answered %v, want could-not-tell", err)
	}

	access.err = nil
	if err := e.ProveGrantee(ctx, ws, 4004, false, api.Ask{Payer: 4004}); err != nil || access.asked != 8 {
		t.Errorf("a could-not-tell was kept: %v after %d asks", err, access.asked)
	}

	// A FRESH NO TAKES AWAY THE YES KEPT BEFORE IT: 4004's yes is a second old.
	access.err = github.ErrNoReadAccess
	if err := e.ProveGrantee(ctx, ws, 4004, false, api.Ask{Fresh: true}); !errors.Is(err, api.ErrNotProved) {
		t.Fatalf("a fresh no answered %v", err)
	}

	access.err = nil
	access.now = access.now.Add(time.Second)

	if err := e.ProveGrantee(ctx, ws, 4004, false, api.Ask{Payer: 4004}); err != nil || access.asked != 10 {
		t.Errorf("a yes kept from before a fresh no answered without asking: %v after %d asks", err, access.asked)
	}

	// A REPOSITORY WHOSE ID IS ANOTHER ORGANISATION'S NOW, or whose name is another's, is
	// another proof. 5005's yes for organisation 9919 and acme/api answers again first, so
	// what follows can only be the key's doing.
	access.now = access.now.Add(time.Second)
	if err := e.ProveGrantee(ctx, ws, 5005, false, api.Ask{Payer: 5005}); err != nil {
		t.Fatal(err)
	}

	asked := access.asked
	if err := e.ProveGrantee(ctx, ws, 5005, false, api.Ask{Payer: 5005}); err != nil || access.asked != asked {
		t.Fatalf("5005's own yes did not answer again: %v after %d asks", err, access.asked-asked)
	}

	for name, moved := range map[string]workspace.Workspace{
		"another organisation": {ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9920,
			RepositoryID: 7777},
		"another name": {ID: previewWS, Repository: "other/api", OwnerID: 1001, OrganisationID: 9919,
			RepositoryID: 7777},
	} {
		asked := access.asked
		if err := e.ProveGrantee(ctx, moved, 5005, false, api.Ask{Payer: 5005}); err != nil ||
			access.asked != asked+1 {
			t.Errorf("%s: a proof of another repository answered from 5005's: %v after %d asks", name, err,
				access.asked-asked)
		}
	}

	// A NO TO READING TAKES AWAY A YES TO WRITING: 6006 proved a writer, then refused a
	// read, sees nothing through a write proof either.
	access.now = access.now.Add(time.Second)
	if err := e.ProveGrantee(ctx, ws, 6006, true, api.Ask{Payer: 6006}); err != nil {
		t.Fatal(err)
	}

	access.now = access.now.Add(time.Second)
	access.err = github.ErrNoReadAccess
	if err := e.ProveGrantee(ctx, ws, 6006, false, api.Ask{Fresh: true}); !errors.Is(err, api.ErrNotProved) {
		t.Fatalf("a fresh no to reading answered %v", err)
	}

	asked = access.asked
	if err := e.ProveGrantee(ctx, ws, 6006, true, api.Ask{Payer: 6006}); !errors.Is(err, api.ErrNotProved) ||
		access.asked != asked+1 {
		t.Errorf("a write proof from before a no to reading answered %v after %d asks", err, access.asked-asked)
	}
}

// A YES ASKED BEFORE A NO, ANSWERING AFTER IT, IS NEITHER KEPT NOR ITS CALLER'S: GitHub's
// newest word stands, however its answers arrive.
func TestALateYesNeverOutlivesANewerNo(t *testing.T) {
	t.Parallel()

	var p grantProofs

	k := grantProofKey{person: 2002, repository: 7777, organisation: 9919, name: "acme/api"}
	t0 := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	// THE NO, asked at t0+2s, is heard first; the yes, asked at t0+1s, after it.
	if p.keep(k, t0.Add(2*time.Second), false, false) {
		t.Fatal("a no answered as standing")
	}

	if p.keep(k, t0.Add(time.Second), true, false) {
		t.Error("a yes asked before a no it answered after was answered as standing")
	}

	if p.fresh(k, t0.Add(3*time.Second)) {
		t.Error("a yes asked before a no was kept")
	}

	// A YES ASKED AFTER IT stands.
	if !p.keep(k, t0.Add(4*time.Second), true, false) || !p.fresh(k, t0.Add(5*time.Second)) {
		t.Error("a yes asked after the no was not kept")
	}
}

// A PERSON MAY CAUSE ONLY SO MANY QUESTIONS OF GITHUB AN HOUR, AND EVERYONE TOGETHER ONLY
// SO MANY: past either, a proof is not asked and answers ErrTooManyProofs; a kept yes
// still answers, costing nothing; and the next hour begins afresh.
func TestAGranteesProofsAreBudgeted(t *testing.T) {
	t.Parallel()

	access := &granteeAccess{err: github.ErrNoReadAccess, now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	_, a, _ := controllerOver(t)

	e := edgeOver(t, a, access)
	e.now = func() time.Time { return access.now }

	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}
	ctx := t.Context()

	for i := range grantProofsPerPerson {
		if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); !errors.Is(err, api.ErrNotProved) {
			t.Fatalf("proof %d within the budget answered %v", i, err)
		}
	}

	asked := access.asked
	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); !errors.Is(err, api.ErrTooManyProofs) ||
		access.asked != asked {
		t.Errorf("a proof past a person's budget answered %v after %d asks", err, access.asked-asked)
	}

	// A FRESH ASK THAT NAMES NO PAYER is counted against nobody's: a terminal's, which the
	// edge's places bound.
	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Fresh: true}); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("an unbudgeted fresh ask past a person's budget answered %v", err)
	}

	// EVERYONE TOGETHER: past the deployment's budget, a person who asked nothing yet is
	// refused too.
	for i := range grantProofsAll - grantProofsPerPerson {
		person := int64(3000 + i)
		if err := e.ProveGrantee(ctx, ws, person, false, api.Ask{Payer: person}); !errors.Is(err, api.ErrNotProved) {
			t.Fatalf("proof %d within everyone's budget answered %v", i, err)
		}
	}

	if err := e.ProveGrantee(ctx, ws, 9999, false, api.Ask{Payer: 9999}); !errors.Is(err, api.ErrTooManyProofs) {
		t.Errorf("a proof past everyone's budget answered %v", err)
	}

	access.now = access.now.Add(time.Hour)
	if err := e.ProveGrantee(ctx, ws, 2002, false, api.Ask{Payer: 2002}); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("a proof in the next hour answered %v, want GitHub asked", err)
	}
}

// granteeAccess is a workspaces App that proves whom it is asked about with err, counting
// each ask, on its own clock.
type granteeAccess struct {
	grantedAccess

	err   error
	asked int
	now   time.Time
	// readOnly makes GitHub say the person reads the repository and does not write it.
	readOnly bool
}

func (g *granteeAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error {
	g.asked++

	return g.err
}

func (g *granteeAccess) ProveReader(context.Context, string, alloc.ProvedOwner) error {
	g.asked++

	return g.err
}

func (g *granteeAccess) ProveGranteeWriter(context.Context, string, alloc.ProvedOwner) error {
	g.asked++

	if g.readOnly {
		return fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess)
	}

	return g.err
}

// A READER IS NEVER PROVED A WRITER: a terminal and the writers share ask GitHub whether
// the person writes, and a person GitHub says only reads is refused them, as a read is
// answered.
func TestAReaderIsNeverProvedAWriter(t *testing.T) {
	t.Parallel()

	_, a, _ := controllerOver(t)
	e := edgeOver(t, a, &granteeAccess{readOnly: true})
	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}

	if err := e.ProveGrantee(t.Context(), ws, 2002, true, api.Ask{Fresh: true, Payer: 2002}); !errors.Is(err,
		api.ErrNotProved) {
		t.Errorf("a reader proved a writer answered %v, want ErrNotProved", err)
	}

	if err := e.ProveGrantee(t.Context(), ws, 2002, false, api.Ask{Fresh: true, Payer: 2002}); err != nil {
		t.Errorf("a reader proved a reader answered %v", err)
	}

	// NOR FROM WHAT IS KEPT: the reader's yes answers no write.
	if err := e.ProveGrantee(t.Context(), ws, 2002, true, api.Ask{Payer: 2002}); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("a reader's kept read proved them a writer: %v", err)
	}
}

func (g *granteeAccess) ResolveGrantee(context.Context, string, string) (int64, error) {
	return 2002, g.err
}

// A COLLABORATOR'S TERMINAL NEEDS THE OWNER'S PROOF TOO, and is told it is the owner GitHub
// refused: a terminal reaches what the owner's credentials reach.
func TestACollaboratorIsToldWhenTheOwnerLostWrite(t *testing.T) {
	t.Parallel()

	a, _ := anAttach(attachProver{err: fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess)},
		&attachStreams{})
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: aRunningPreviewWorkspace(),
		shares: hubotShare(workspace.RoleCollaborator), writers: map[int64]bool{2002: true}})

	_, refused := a.Open(t.Context(), hubotGrant(t), previewWS)
	if refused != refuseAttachOwnerNotProved {
		t.Errorf("a collaborator whose owner lost write answered %+v, want the owner's refusal", refused)
	}

	_, refused = a.Open(t.Context(), theOwner(t), previewWS)
	if refused != refuseAttachNotProved {
		t.Errorf("an owner who lost write answered %+v, want their own refusal", refused)
	}
}

// gatedAccess answers each proof only once its gate opens, with the answer the test set
// for that ask, counting each ask.
type gatedAccess struct {
	granteeAccess

	mu      sync.Mutex
	gates   []chan error
	started chan struct{}
}

func (g *gatedAccess) ask(ctx context.Context) error {
	gate := make(chan error, 1)

	g.mu.Lock()
	g.asked++
	g.gates = append(g.gates, gate)
	g.mu.Unlock()

	g.started <- struct{}{}

	// AS GITHUB'S CLIENT DOES, a question whose context ends is abandoned.
	select {
	case err := <-gate:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gatedAccess) ProveReader(ctx context.Context, _ string, _ alloc.ProvedOwner) error {
	return g.ask(ctx)
}

func (g *gatedAccess) answer(i int, err error) {
	g.mu.Lock()
	gate := g.gates[i]
	g.mu.Unlock()

	gate <- err
}

// A YES ASKED BEFORE A NO, ANSWERING AFTER IT, ANSWERS NOBODY: not the caller that asked
// it, and it is not kept; and a caller giving up while its question is asked ends nothing
// of the question, whose answer is kept for the next.
func TestAProofsCallersHearGitHubsNewestWord(t *testing.T) {
	t.Parallel()

	access := &gatedAccess{started: make(chan struct{}, 4)}
	access.now = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	_, a, _ := controllerOver(t)

	e := edgeOver(t, a, access)

	var clock sync.Mutex
	e.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()

		access.now = access.now.Add(time.Millisecond)

		return access.now
	}

	ws := workspace.Workspace{ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 7777}

	// A READ'S QUESTION IS ASKED, and before GitHub answers it, a fresh question is asked
	// and refused.
	read := make(chan error, 1)
	go func() { read <- e.ProveGrantee(t.Context(), ws, 2002, false, api.Ask{Payer: 2002}) }()
	<-access.started

	fresh := make(chan error, 1)
	go func() { fresh <- e.ProveGrantee(t.Context(), ws, 2002, false, api.Ask{Fresh: true}) }()
	<-access.started

	access.answer(1, github.ErrNoReadAccess)

	if err := <-fresh; !errors.Is(err, api.ErrNotProved) {
		t.Fatalf("the fresh no answered %v", err)
	}

	// THE READ'S YES ANSWERS AFTER THE NO: its caller is not told yes.
	access.answer(0, nil)

	if err := <-read; !errors.Is(err, api.ErrNotProved) {
		t.Errorf("a yes asked before a newer no answered its caller %v", err)
	}

	// AND IT WAS NOT KEPT: the next read asks again.
	next := make(chan error, 1)
	go func() { next <- e.ProveGrantee(t.Context(), ws, 2002, false, api.Ask{Payer: 2002}) }()
	<-access.started

	access.answer(2, nil)

	if err := <-next; err != nil {
		t.Fatalf("the read after a late yes answered %v", err)
	}

	// A CALLER GIVING UP while its question is asked: the question goes on, its yes is kept,
	// and the next read is answered from it without asking.
	short, giveUp := context.WithCancel(t.Context())
	other := workspace.Workspace{ID: previewWS, Repository: "acme/web", OwnerID: 1001, OrganisationID: 9919,
		RepositoryID: 8888}

	gaveUp := make(chan error, 1)
	go func() { gaveUp <- e.ProveGrantee(short, other, 2002, false, api.Ask{Payer: 2002}) }()
	<-access.started

	giveUp()

	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller that gave up answered %v", err)
	}

	access.answer(3, nil)

	deadline := time.Now().Add(10 * time.Second)
	for !access.kept(e, other, &clock) && time.Now().Before(deadline) {
		runtime.Gosched()
	}

	asked := access.count()
	bounded, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()

	if err := e.ProveGrantee(bounded, other, 2002, false, api.Ask{Payer: 2002}); err != nil ||
		access.count() != asked {
		t.Errorf("a read after a question its first caller gave up on answered %v after %d more asks", err,
			access.count()-asked)
	}
}

// kept says e holds a yes for person 2002 reading ws, at the clock's time without moving it.
func (g *gatedAccess) kept(e *edgeWorkspaces, ws workspace.Workspace, clock *sync.Mutex) bool {
	key := grantProofKey{person: 2002, repository: ws.RepositoryID, organisation: ws.OrganisationID,
		name: strings.ToLower(ws.Repository)}

	clock.Lock()
	now := g.now
	clock.Unlock()

	return e.proofs.fresh(key, now)
}

// count is how many questions were asked.
func (g *gatedAccess) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.asked
}

// THE EDGE SPELLS THE OWNER'S BASIS ON ITS OWN, since its layer may not import workspace's
// words, and the app hands it workspace's: a difference would refuse an owner the broker
// and recheck them as a grantee.
func TestTheEdgeAndTheWorkspaceSpellTheOwnersBasisAlike(t *testing.T) {
	t.Parallel()

	if edge.BasisOwner != workspace.BasisOwner {
		t.Fatalf("the edge's owner basis is %q, the workspace's %q", edge.BasisOwner, workspace.BasisOwner)
	}
}
