package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
		GranteeLogin: "hubot", Role: role, GrantedAt: "g1"}}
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
	// collaborator fresh, and again, from that proof, as the open reads the workspace back.
	if !att.Shared || !slices.Equal(owned.owners, []int64{1001}) ||
		!slices.Equal(proofs, []string{"2002 write=true fresh=true", "2002 write=true fresh=false"}) {
		t.Errorf("the attach is shared %t, the owner proved as %v, the grantee asked %q", att.Shared, owned.owners,
			proofs)
	}

	// A RECHECK PROVES BOTH AGAIN, the collaborator fresh.
	if refused := a.Recheck(t.Context(), hubotGrant(t), previewWS); refused != nil {
		t.Fatalf("a collaborator's recheck: %+v", refused)
	}

	if !slices.Equal(owned.owners, []int64{1001, 1001}) || len(proofs) != 3 || proofs[2] != "2002 write=true fresh=true" {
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
		Kind: workspace.GranteeWriters, Role: workspace.RoleCollaborator, GrantedAt: "w1"})
	regranted := hubotShare(workspace.RoleCollaborator)
	regranted[0].GrantedAt = "g2"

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
			Kind: workspace.GranteePerson, GranteeID: 3003, Role: workspace.RoleViewer, GrantedAt: "g3"}), viewer,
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

		if shared.Err() == nil || owner.Err() == nil {
			t.Errorf("shares that could not be read left bindings standing: shared %v, owner %v", shared.Err(),
				owner.Err())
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

	if err := e.ProveGrantee(ctx, ws, 2002, false, false); err != nil || access.asked != 1 {
		t.Fatalf("the first proof: %v after %d asks", err, access.asked)
	}

	if err := e.ProveGrantee(ctx, ws, 2002, false, false); err != nil || access.asked != 1 {
		t.Errorf("a proof a minute old was asked again: %v after %d asks", err, access.asked)
	}

	if err := e.ProveGrantee(ctx, ws, 2002, false, true); err != nil || access.asked != 2 {
		t.Errorf("a fresh proof was not asked: %v after %d asks", err, access.asked)
	}

	// A WRITE IS ANOTHER PROOF than a read.
	if err := e.ProveGrantee(ctx, ws, 2002, true, false); err != nil || access.asked != 3 {
		t.Errorf("a writer's proof answered from a reader's: %v after %d asks", err, access.asked)
	}

	access.now = access.now.Add(grantProofLife)
	if err := e.ProveGrantee(ctx, ws, 2002, false, false); err != nil || access.asked != 4 {
		t.Errorf("a proof five minutes old answered: %v after %d asks", err, access.asked)
	}

	access.err = github.ErrNoReadAccess
	if err := e.ProveGrantee(ctx, ws, 3003, false, false); !errors.Is(err, api.ErrNotProved) {
		t.Errorf("GitHub's no answered %v, want ErrNotProved", err)
	}

	if err := e.ProveGrantee(ctx, ws, 3003, false, false); !errors.Is(err, api.ErrNotProved) || access.asked != 6 {
		t.Errorf("a no was kept: %v after %d asks", err, access.asked)
	}

	access.err = &github.APIError{Status: http.StatusBadGateway}
	if err := e.ProveGrantee(ctx, ws, 4004, false, false); err == nil || errors.Is(err, api.ErrNotProved) {
		t.Errorf("GitHub's silence answered %v, want could-not-tell", err)
	}

	access.err = nil
	if err := e.ProveGrantee(ctx, ws, 4004, false, false); err != nil || access.asked != 8 {
		t.Errorf("a could-not-tell was kept: %v after %d asks", err, access.asked)
	}

	// A FRESH NO TAKES AWAY THE YES KEPT BEFORE IT: 4004's yes is a second old.
	access.err = github.ErrNoReadAccess
	if err := e.ProveGrantee(ctx, ws, 4004, false, true); !errors.Is(err, api.ErrNotProved) {
		t.Fatalf("a fresh no answered %v", err)
	}

	access.err = nil
	if err := e.ProveGrantee(ctx, ws, 4004, false, false); err != nil || access.asked != 10 {
		t.Errorf("a yes kept from before a fresh no answered without asking: %v after %d asks", err, access.asked)
	}

	// A REPOSITORY WHOSE ID IS ANOTHER ORGANISATION'S NOW, or whose name is another's, is
	// another proof: 4004's yes was for organisation 9919 and acme/api.
	for name, moved := range map[string]workspace.Workspace{
		"another organisation": {ID: previewWS, Repository: "acme/api", OwnerID: 1001, OrganisationID: 9920,
			RepositoryID: 7777},
		"another name": {ID: previewWS, Repository: "other/api", OwnerID: 1001, OrganisationID: 9919,
			RepositoryID: 7777},
	} {
		asked := access.asked
		if err := e.ProveGrantee(ctx, moved, 4004, false, false); err != nil || access.asked != asked+1 {
			t.Errorf("%s: a proof of another repository answered from 4004's: %v after %d asks", name, err,
				access.asked-asked)
		}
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

	for range grantProofsPerPerson {
		if err := e.ProveGrantee(ctx, ws, 2002, false, false); !errors.Is(err, api.ErrNotProved) {
			t.Fatalf("a proof within the budget answered %v", err)
		}
	}

	asked := access.asked
	if err := e.ProveGrantee(ctx, ws, 2002, false, false); !errors.Is(err, api.ErrTooManyProofs) ||
		access.asked != asked {
		t.Errorf("a proof past a person's budget answered %v after %d asks", err, access.asked-asked)
	}

	// EVERYONE TOGETHER: past the deployment's budget, a person who asked nothing yet is
	// refused too.
	for person := int64(3000); access.asked < grantProofsAll; person++ {
		_ = e.ProveGrantee(ctx, ws, person, false, false) //nolint:errcheck // spending the budget is the point
	}

	if err := e.ProveGrantee(ctx, ws, 9999, false, false); !errors.Is(err, api.ErrTooManyProofs) {
		t.Errorf("a proof past everyone's budget answered %v", err)
	}

	access.now = access.now.Add(time.Hour)
	if err := e.ProveGrantee(ctx, ws, 2002, false, false); !errors.Is(err, api.ErrNotProved) {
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

	return g.err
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
