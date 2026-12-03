package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/workspace"
)

// knownPerson makes GitHub user id one this control plane has known, by a session of a
// GitHub sign-in.
func knownPerson(t *testing.T, a *Allocator, id int64, login string) {
	t.Helper()

	now := time.Now()
	s := sessionFor(fmt.Sprintf("%032x", id), login, now)
	s.SubjectID = strconv.FormatInt(id, 10)

	if err := a.CreateEdgeSession(t.Context(), s); err != nil {
		t.Fatalf("CreateEdgeSession for %s: %v", login, err)
	}
}

func shareOf(ws workspace.Workspace, id int64, login string, role workspace.Role) ShareRequest {
	return ShareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Owner: ws.Owner, Kind: workspace.GranteePerson,
		GranteeID: id, GranteeLogin: login, Role: role}
}

// A WORKSPACE IS SHARED ONLY BY ITS OWNER, NEVER WITH THEM, AND ONLY WITH SOMEBODY THIS
// CONTROL PLANE HAS KNOWN; every grant, change and revocation is recorded, and asking
// again for what stands records nothing.
func TestAWorkspaceIsSharedByItsOwnerWithSomebodyKnown(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "shared")
	ctx := t.Context()

	// NEVER SIGNED IN HERE: refused, and nothing written.
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer)); !errors.Is(err,
		ErrShareRefused) || !strings.Contains(err.Error(), "has not signed in") {
		t.Fatalf("a share with a person never known = %v, want ErrShareRefused saying they have not signed in", err)
	}

	knownPerson(t, a, 1002, "hubot")

	// ANOTHER PERSON ASKING is answered as a workspace that does not exist.
	other := shareOf(ws, 1002, "hubot", workspace.RoleViewer)
	other.OwnerID = 4242
	if _, err := a.ShareWorkspace(ctx, other); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("a share asked by another person = %v, want ErrWorkspaceNotFound", err)
	}

	// THE OWNER IS NEVER A GRANTEE, however they are known.
	knownPerson(t, a, ws.OwnerID, "octocat")
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, ws.OwnerID, "octocat", workspace.RoleViewer)); !errors.Is(err,
		ErrShareRefused) {
		t.Errorf("a share with the owner = %v, want ErrShareRefused", err)
	}

	s, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer))
	if err != nil {
		t.Fatalf("ShareWorkspace: %v", err)
	}
	if s.Role != workspace.RoleViewer || s.GranteeID != 1002 || s.GrantedByID != ws.OwnerID || s.GrantedBy != "octocat" {
		t.Errorf("the share recorded is %+v", s)
	}

	// THE SAME AGAIN records nothing; a new role is a change.
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer)); err != nil {
		t.Fatalf("the same share again: %v", err)
	}
	if s, err = a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleCollaborator)); err != nil ||
		s.Role != workspace.RoleCollaborator {
		t.Fatalf("a share's role changed = %+v, %v", s, err)
	}

	writers := ShareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Owner: ws.Owner, Kind: workspace.GranteeWriters,
		Role: workspace.RoleViewer}
	if _, err := a.ShareWorkspace(ctx, writers); err != nil {
		t.Fatalf("the writers share: %v", err)
	}

	shares, err := a.WorkspaceShares(ctx, ws.ID)
	if err != nil || len(shares) != 2 {
		t.Fatalf("WorkspaceShares = %+v, %v; want the person and the writers", shares, err)
	}

	// REVOKED BY THE LOGIN THE SHARE RECORDED, in any case, asking nothing of GitHub.
	gone, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteePerson, GranteeLogin: "HUBOT"})
	if err != nil || gone.GranteeID != 1002 {
		t.Fatalf("UnshareWorkspace = %+v, %v", gone, err)
	}

	if _, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteePerson, GranteeID: 1002}); !errors.Is(err, ErrShareNotFound) {
		t.Errorf("a share revoked twice = %v, want ErrShareNotFound", err)
	}

	events, err := a.WorkspaceShareEvents(ctx, ws.ID, 10)
	if err != nil {
		t.Fatal(err)
	}

	var kinds []string
	for i := len(events) - 1; i >= 0; i-- {
		kinds = append(kinds, string(events[i].Kind)+":"+string(events[i].GranteeKind)+":"+string(events[i].Role))
	}

	if want := "grant:person:viewer change:person:collaborator grant:writers:viewer revoke:person:collaborator"; strings.Join(kinds, " ") != want {
		t.Errorf("the share events are %q, want %q", strings.Join(kinds, " "), want)
	}
}

// A PERSON IS KNOWN BY A TOKEN THEY APPROVED OR A LINK OF THEIR GITHUB ACCOUNT, as well as
// by a session; an issuer's session that names the same digits is no GitHub person.
func TestAPersonIsKnownByASessionATokenOrALink(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "known")
	ctx := t.Context()

	exec := func(stmt string, args ...any) {
		t.Helper()

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, stmt, args...)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	issuer := sessionFor(strings.Repeat("e", 32), "someone", time.Now())
	issuer.Kind, issuer.Issuer, issuer.SubjectID = EdgeSessionOIDC, "https://issuer.example", "3001"
	if err := a.CreateEdgeSession(ctx, issuer); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 3001, "issued", workspace.RoleViewer)); !errors.Is(err,
		ErrShareRefused) {
		t.Errorf("a person known only as an issuer's subject = %v, want ErrShareRefused", err)
	}

	exec(`INSERT INTO edge_tokens (token_id, access_hash, access_expires_at, refresh_hash, client_id, grant_type,
		resource, scope, subject, subject_id, created_at, expires_at)
		VALUES ('t1', 'a1', 'x', 'r1', 'c', 'authorization_code', 'r', 's', 'tokened', '3002', 'x', 'x')`)
	exec(`INSERT INTO edge_github_links (issuer, subject, github_id, github_login, linked_at)
		VALUES ('https://issuer.example', 'linked', 3003, 'linked', 'x')`)

	for _, p := range []struct {
		id    int64
		login string
	}{{3002, "tokened"}, {3003, "linked"}} {
		if _, err := a.ShareWorkspace(ctx, shareOf(ws, p.id, p.login, workspace.RoleViewer)); err != nil {
			t.Errorf("a person known by %s: %v", p.login, err)
		}
	}
}

// A WORKSPACE IS SHARED AT MOST MaxShares WAYS, AND AN ENDED ONE WITH NOBODY; WHAT IS
// SHARED WITH A PERSON IS LISTED BY THEIR ID ALONE.
func TestSharesAreBoundedAndListedByTheGranteesID(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "bounded")
	other, _ := createWorkspace(t, a, g, "unshared")
	ctx := t.Context()

	for i := range int64(workspace.MaxShares) {
		id := 5000 + i
		knownPerson(t, a, id, "p"+strconv.FormatInt(id, 10))

		if _, err := a.ShareWorkspace(ctx, shareOf(ws, id, "p"+strconv.FormatInt(id, 10),
			workspace.RoleViewer)); err != nil {
			t.Fatalf("share %d: %v", i, err)
		}
	}

	knownPerson(t, a, 6000, "past")
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 6000, "past", workspace.RoleViewer)); !errors.Is(err,
		ErrShareRefused) {
		t.Errorf("a share past the bound = %v, want ErrShareRefused", err)
	}

	listed, err := a.WorkspacesSharedWith(ctx, 5000, false, 10)
	if err != nil || len(listed) != 1 || listed[0].ID != ws.ID {
		t.Fatalf("WorkspacesSharedWith(5000) = %+v, %v; want %s alone, never %s", listed, err, ws.ID, other.ID)
	}

	if listed, err := a.WorkspacesSharedWith(ctx, 6000, false, 10); err != nil || len(listed) != 0 {
		t.Errorf("WorkspacesSharedWith a person shared nothing = %+v, %v", listed, err)
	}

	open, err := a.OpenWorkspaceShares(ctx)
	if err != nil || len(open[ws.ID]) != workspace.MaxShares || len(open[other.ID]) != 0 {
		t.Errorf("OpenWorkspaceShares = %d for the shared, %d for the other, %v", len(open[ws.ID]),
			len(open[other.ID]), err)
	}
}

// AN OPERATOR REVOKES ANY WORKSPACE'S SHARE, NAMED BY THEIR NAME IN THE AUDIT, and a share
// of a workspace that ended is made with nobody.
func TestAnOperatorRevokesAShareAndAnEndedWorkspaceIsSharedWithNobody(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "operated")
	ctx := t.Context()

	knownPerson(t, a, 1002, "hubot")

	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer)); err != nil {
		t.Fatalf("ShareWorkspace: %v", err)
	}

	if _, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, Actor: "operator:alice",
		Kind: workspace.GranteePerson, GranteeLogin: "hubot"}); err != nil {
		t.Fatalf("an operator's revocation: %v", err)
	}

	events, err := a.WorkspaceShareEvents(ctx, ws.ID, 1)
	if err != nil || len(events) != 1 || events[0].Kind != ShareRevoked || events[0].Actor != "operator:alice" ||
		events[0].ActorID != 0 {
		t.Errorf("the revocation's event is %+v, %v", events, err)
	}

	// A SHARE STANDS WHILE ITS WORKSPACE IS OPEN, and is held open no longer once it ends.
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer)); err != nil {
		t.Fatalf("ShareWorkspace again: %v", err)
	}

	if open, err := a.OpenWorkspaceShares(ctx); err != nil || len(open[ws.ID]) != 1 {
		t.Fatalf("an open workspace's share is not held open: %v, %v", open[ws.ID], err)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatal(err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET state = 'destroyed' WHERE id = $1`, ws.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer)); !errors.Is(err,
		ErrShareRefused) {
		t.Errorf("a share of a destroyed workspace = %v, want ErrShareRefused", err)
	}

	if open, err := a.OpenWorkspaceShares(ctx); err != nil || len(open[ws.ID]) != 0 {
		t.Errorf("an ended workspace's shares are held open: %v, %v", open[ws.ID], err)
	}
}

// A LOGIN RENAMED AND TAKEN CAN NAME TWO PEOPLE: a share by a login the workspace is already
// shared under for another id is refused naming both, whether the one it names now is shared
// already or not, since the owner may mean either, and sharing again with the one recorded
// under their new login settles it. A ledger holding two shares under one login (as one
// written before that refusal may) revokes neither by that login, and names their ids; a
// revocation by GitHub's id revokes the one meant.
func TestARevocationByALoginTwoPeopleHeldRevokesNeither(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "renamed")
	ctx := t.Context()

	knownPerson(t, a, 1002, "bob")
	knownPerson(t, a, 1003, "alice")
	knownPerson(t, a, 1004, "alice")

	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1003, "alice", workspace.RoleCollaborator)); err != nil {
		t.Fatalf("share with 1003: %v", err)
	}

	// ALICE RENAMED, AND 1004 TOOK HER LOGIN: the owner naming "alice" means one of them.
	_, err := a.ShareWorkspace(ctx, shareOf(ws, 1004, "ALICE", workspace.RoleViewer))
	if !errors.Is(err, ErrShareRefused) || !strings.Contains(err.Error(), "GitHub user 1003") ||
		!strings.Contains(err.Error(), "GitHub user 1004") {
		t.Fatalf("a share by a login recorded for another id = %v, want ErrShareRefused naming both", err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 1 ||
		shares[0].Role != workspace.RoleCollaborator {
		t.Fatalf("a refused share changed the shares: %+v, %v", shares, err)
	}

	// BOB, SHARED ALREADY, NOW HOLDS ALICE'S OLD LOGIN: the owner asking a collaborator share
	// for "alice" may mean her, and Bob is not promoted on the guess.
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "bob", workspace.RoleViewer)); err != nil {
		t.Fatalf("share with 1002: %v", err)
	}

	_, err = a.ShareWorkspace(ctx, shareOf(ws, 1002, "alice", workspace.RoleCollaborator))
	if !errors.Is(err, ErrShareRefused) || !strings.Contains(err.Error(), "GitHub user 1003") {
		t.Fatalf("a re-share under a login recorded for another id = %v, want ErrShareRefused", err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 2 ||
		shares[0].GranteeID != 1002 && shares[1].GranteeID != 1002 {
		t.Fatalf("the shares after a refused re-share: %+v, %v", shares, err)
	} else {
		for _, s := range shares {
			if s.GranteeID == 1002 && (s.Role != workspace.RoleViewer || s.GranteeLogin != "bob") {
				t.Fatalf("a refused re-share changed Bob's share: %+v", s)
			}
		}
	}

	// ALICE SHARED AGAIN UNDER HER NEW LOGIN settles which "alice" is which.
	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1003, "alice2", workspace.RoleCollaborator)); err != nil {
		t.Fatalf("re-share with 1003 under her new login: %v", err)
	}

	if _, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "alice", workspace.RoleViewer)); err != nil {
		t.Fatalf("re-share with 1002 under his new login once it names nobody else: %v", err)
	}

	// A LEDGER HOLDING TWO SHARES UNDER ONE LOGIN, as one written before the refusal may.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_shares SET grantee_login = 'alice' WHERE grantee_id = 1003`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, err = a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteePerson, GranteeLogin: "alice"})
	if !errors.Is(err, ErrShareRefused) ||
		!strings.Contains(err.Error(), "1002") || !strings.Contains(err.Error(), "1003") {
		t.Fatalf("a revocation by a login two people hold = %v, want ErrShareRefused naming both ids", err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 2 {
		t.Fatalf("an ambiguous revocation revoked something: %+v, %v", shares, err)
	}

	gone, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteePerson, GranteeID: 1003})
	if err != nil || gone.GranteeID != 1003 {
		t.Fatalf("a revocation by GitHub's id = %+v, %v", gone, err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 1 || shares[0].GranteeID != 1002 {
		t.Errorf("the revocation by id left %+v, %v", shares, err)
	}

	// ONLY ITS OWNER REVOKES A SHARE: anyone else is answered as about no workspace, and
	// nothing is revoked; the writers share is revoked by its kind.
	if _, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: 4242, Actor: "mallory",
		Kind: workspace.GranteePerson, GranteeID: 1002}); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Errorf("a revocation by someone else = %v, want ErrWorkspaceNotFound", err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 1 {
		t.Errorf("a refused revocation revoked something: %+v, %v", shares, err)
	}

	writers := shareOf(ws, 0, "", workspace.RoleViewer)
	writers.Kind = workspace.GranteeWriters
	if _, err := a.ShareWorkspace(ctx, writers); err != nil {
		t.Fatalf("share with the writers: %v", err)
	}

	gone, err = a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteeWriters})
	if err != nil || gone.Kind != workspace.GranteeWriters {
		t.Fatalf("a revocation of the writers share = %+v, %v", gone, err)
	}

	if shares, err := a.WorkspaceShares(ctx, ws.ID); err != nil || len(shares) != 1 || shares[0].GranteeID != 1002 {
		t.Errorf("the writers share's revocation left %+v, %v", shares, err)
	}
}

// A GRANT IS NAMED BY AN ID OF ITS OWN, made when it is granted, kept by a change of role
// and never by a revocation followed by a grant, whatever the clock says (#1322).
func TestAGrantKeepsItsIDThroughAChangeOfRoleAndNotARegrant(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := createWorkspace(t, a, g, "granted")
	ctx := t.Context()

	knownPerson(t, a, 1002, "hubot")

	first, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleViewer))
	if err != nil || first.GrantID == "" {
		t.Fatalf("a share = %+v, %v; want a grant id", first, err)
	}

	changed, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleCollaborator))
	if err != nil || changed.GrantID != first.GrantID || changed.Role != workspace.RoleCollaborator {
		t.Errorf("a change of role = %+v, %v; want grant %s kept", changed, err, first.GrantID)
	}

	if _, err := a.UnshareWorkspace(ctx, UnshareRequest{WorkspaceID: ws.ID, OwnerID: ws.OwnerID, Actor: "octocat",
		Kind: workspace.GranteePerson, GranteeID: 1002}); err != nil {
		t.Fatal(err)
	}

	again, err := a.ShareWorkspace(ctx, shareOf(ws, 1002, "hubot", workspace.RoleCollaborator))
	if err != nil || again.GrantID == "" || again.GrantID == first.GrantID {
		t.Errorf("a grant after a revocation = %+v, %v; want a new grant id, not %s", again, err, first.GrantID)
	}
}
