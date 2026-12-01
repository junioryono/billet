package alloc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// approver is the session the tests' grants were approved by.
const approver = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

// tokenFor is a grant for GitHub user 1001, created at now and approved by
// approver, whose tokens are "access-"+id and "refresh-"+id.
func tokenFor(id string, now time.Time) NewEdgeToken {
	return NewEdgeToken{ID: id, AccessHash: hashOf("access-" + id), AccessExpiresAt: now.Add(time.Hour),
		RefreshHash: hashOf("refresh-" + id), ClientID: "billet-cli", ClientName: "billet's command line",
		GrantType: "authorization_code", Resource: "https://billet.example.com/api/v1", Scope: "workspaces",
		Subject: "octocat", SubjectID: "1001", DisplayName: "Mona", CreatedAt: now, ExpiresAt: now.Add(30 * 24 * time.Hour),
		ApprovedBy: approver}
}

// signedInAt writes the approving session, signed in at now.
func signedInAt(t *testing.T, a *Allocator, now time.Time) {
	t.Helper()

	if err := a.CreateEdgeSession(t.Context(), sessionFor(approver, "octocat", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
}

// otherApprover is GitHub user 2002's session, which approves their grants.
const otherApprover = "ffffffffffffffffffffffffffffffff"

// otherSignedInAt writes GitHub user 2002's session, signed in at now, and makes
// n a grant of theirs it approved.
func otherSignedInAt(t *testing.T, a *Allocator, now time.Time, n *NewEdgeToken) {
	t.Helper()

	s := sessionFor(otherApprover, "hubot", now)
	s.SubjectID = "2002"
	if err := a.CreateEdgeSession(t.Context(), s); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
	n.Subject, n.SubjectID, n.ApprovedBy = "hubot", "2002", otherApprover
}

// A GRANT IS READ BY EITHER TOKEN'S HASH, AND A ROTATION IS FENCED ON THE REFRESH
// TOKEN PRESENTED: the replaced one reads as not current, a second rotation with it
// rotates nothing, and the replaced access token names nobody.
func TestAGrantRotatesOnceForEachRefreshToken(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	signedInAt(t, a, now)

	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionA, now), 100); err != nil {
		t.Fatalf("CreateEdgeToken: %v", err)
	}

	got, err := a.EdgeTokenByAccess(t.Context(), hashOf("access-"+sessionA))
	if err != nil || got.ID != sessionA || got.SubjectID != "1001" || !got.StandsAt(now) ||
		!got.AccessExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("EdgeTokenByAccess = %+v, %v", got, err)
	}

	if _, current, err := a.EdgeTokenByRefresh(t.Context(), hashOf("refresh-"+sessionA)); err != nil || !current {
		t.Fatalf("the refresh token reads current=%v, %v", current, err)
	}

	next := Rotation{AccessHash: hashOf("access-2"), AccessExpiresAt: now.Add(2 * time.Hour), RefreshHash: hashOf("refresh-2"), MaxRotations: 10}
	rotated, err := a.RotateEdgeToken(t.Context(), sessionA, hashOf("refresh-"+sessionA), next, now)
	if err != nil || !rotated {
		t.Fatalf("the first rotation: %v, %v", rotated, err)
	}

	again := Rotation{AccessHash: hashOf("access-3"), AccessExpiresAt: now.Add(2 * time.Hour), RefreshHash: hashOf("refresh-3"), MaxRotations: 10}
	if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, hashOf("refresh-"+sessionA), again, now); err != nil || rotated {
		t.Errorf("a second rotation with the spent refresh token: %v, %v", rotated, err)
	}

	if _, current, err := a.EdgeTokenByRefresh(t.Context(), hashOf("refresh-"+sessionA)); err != nil || current {
		t.Errorf("the replaced refresh token reads current=%v, %v; want found and not current", current, err)
	}
	if _, err := a.EdgeTokenByAccess(t.Context(), hashOf("access-"+sessionA)); !errors.Is(err, ErrEdgeTokenNotFound) {
		t.Errorf("the replaced access token: %v", err)
	}
	if got, err := a.EdgeTokenByAccess(t.Context(), hashOf("access-2")); err != nil || got.ID != sessionA {
		t.Errorf("the new access token: %+v, %v", got, err)
	}
}

// EVERY REPLACED REFRESH TOKEN IS KEPT WHILE ITS GRANT STANDS, HOWEVER MANY
// ROTATIONS AGO: forgetting another grant leaves them, and forgetting this one
// takes them with it.
func TestEveryReplacedRefreshTokenIsKeptWhileItsGrantStands(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	signedInAt(t, a, now)

	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionA, now), 100); err != nil {
		t.Fatal(err)
	}
	short := tokenFor(sessionB, now)
	short.ExpiresAt = now.Add(2 * time.Hour)
	if err := a.CreateEdgeToken(t.Context(), short, 100); err != nil {
		t.Fatal(err)
	}

	presented := hashOf("refresh-" + sessionA)
	for i, next := range []string{"refresh-2", "refresh-3"} {
		rot := Rotation{AccessHash: hashOf("access-" + next), AccessExpiresAt: now.Add(time.Hour),
			RefreshHash: hashOf(next), MaxRotations: 10}
		if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, presented, rot, now); err != nil || !rotated {
			t.Fatalf("rotation %d: %v, %v", i+1, rotated, err)
		}
		presented = hashOf(next)
	}

	oldest := hashOf("refresh-" + sessionA)
	if got, current, err := a.EdgeTokenByRefresh(t.Context(), oldest); err != nil || current || got.ID != sessionA {
		t.Fatalf("the refresh token two rotations back: %+v current=%v, %v", got, current, err)
	}

	// The other grant expired; forgetting it keeps this one's history.
	if n, err := a.ForgetEdgeTokensBefore(t.Context(), now.Add(3*time.Hour)); err != nil || n != 1 {
		t.Fatalf("forgetting the expired grant forgot %d, %v", n, err)
	}
	if got, current, err := a.EdgeTokenByRefresh(t.Context(), oldest); err != nil || current || got.ID != sessionA {
		t.Errorf("after another grant was forgotten, the oldest refresh token: %+v current=%v, %v", got, current, err)
	}

	if _, err := a.EndEdgeToken(t.Context(), sessionA, EdgeTokenRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if n, err := a.ForgetEdgeTokensBefore(t.Context(), now.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("forgetting the ended grant forgot %d, %v", n, err)
	}
	for _, h := range []string{oldest, hashOf("refresh-2")} {
		if _, _, err := a.EdgeTokenByRefresh(t.Context(), h); !errors.Is(err, ErrEdgeTokenNotFound) {
			t.Errorf("a retired refresh token of a forgotten grant: %v", err)
		}
	}
	if err := a.db.View(t.Context(), func(q querier) error {
		n, err := state.ReadQueries(q).CountRetiredEdgeTokensOf(t.Context(), sessionA)
		if err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("the forgotten grant left %d retired refresh tokens", n)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// ONE PERSON'S STANDING GRANTS AND ONE GRANT'S ROTATIONS ARE BOUNDED, each in the
// transaction that would write past the bound.
func TestGrantsAndRotationsAreBounded(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	signedInAt(t, a, now)

	for _, id := range []string{sessionA, sessionB} {
		if err := a.CreateEdgeToken(t.Context(), tokenFor(id, now), 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionC, now), 2); !errors.Is(err, ErrTooManyEdgeTokens) {
		t.Errorf("a third grant under a bound of two: %v", err)
	}
	if _, err := a.EdgeToken(t.Context(), sessionC); !errors.Is(err, ErrEdgeTokenNotFound) {
		t.Errorf("the refused grant was written: %v", err)
	}
	other := tokenFor(sessionC, now)
	otherSignedInAt(t, a, now, &other)
	if err := a.CreateEdgeToken(t.Context(), other, 2); err != nil {
		t.Errorf("another person's grant: %v", err)
	}

	presented := hashOf("refresh-" + sessionA)
	for i := range 2 {
		next := hashOf(string(rune('a' + i)))
		rot := Rotation{AccessHash: hashOf(string(rune('A' + i))), AccessExpiresAt: now.Add(time.Hour),
			RefreshHash: next, MaxRotations: 2}
		if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, presented, rot, now); err != nil || !rotated {
			t.Fatalf("rotation %d of 2: %v, %v", i+1, rotated, err)
		}
		presented = next
	}
	spent := Rotation{AccessHash: hashOf("Z"), AccessExpiresAt: now.Add(time.Hour), RefreshHash: hashOf("z"),
		MaxRotations: 2}
	if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, presented, spent, now); !errors.Is(err,
		ErrEdgeTokenRotationsSpent) || rotated {
		t.Errorf("a third rotation under a bound of two: %v, %v", rotated, err)
	}
	if _, current, err := a.EdgeTokenByRefresh(t.Context(), presented); err != nil || !current {
		t.Errorf("the refused rotation replaced the refresh token: current=%v, %v", current, err)
	}

	// A REPLAY AT THE BOUND IS A REPLAY: a refresh token another rotation spent
	// rotates nothing, and is not told the grant is spent.
	stale := hashOf("refresh-" + sessionA)
	if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, stale, spent, now); err != nil || rotated {
		t.Errorf("a replay at the bound: %v, %v; want not rotated and no error", rotated, err)
	}
}

// A GRANT ENDS ONCE, BY ITS ID OR ITS PERSON'S, AND AN ENDED OR EXPIRED GRANT
// ROTATES NOTHING; the watch pages through ends by time and id.
func TestAGrantEndsOnceAndThenRotatesNothing(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	signedInAt(t, a, now)

	for _, id := range []string{sessionA, sessionB} {
		if err := a.CreateEdgeToken(t.Context(), tokenFor(id, now), 100); err != nil {
			t.Fatal(err)
		}
	}
	other := tokenFor(sessionC, now)
	otherSignedInAt(t, a, now, &other)
	if err := a.CreateEdgeToken(t.Context(), other, 100); err != nil {
		t.Fatal(err)
	}

	if ended, err := a.EndEdgeToken(t.Context(), sessionA, EdgeTokenRevoked, "root"); err != nil || !ended {
		t.Fatalf("EndEdgeToken: %v, %v", ended, err)
	}
	if ended, err := a.EndEdgeToken(t.Context(), sessionA, EdgeTokenRefreshReused, "edge"); err != nil || ended {
		t.Errorf("a second end: %v, %v", ended, err)
	}
	got, err := a.EdgeToken(t.Context(), sessionA)
	if err != nil || got.StandsAt(now) || got.EndedReason != EdgeTokenRevoked {
		t.Errorf("the ended grant: %+v, %v", got, err)
	}

	next := Rotation{AccessHash: hashOf("x"), AccessExpiresAt: now.Add(time.Hour), RefreshHash: hashOf("y"), MaxRotations: 10}
	if rotated, err := a.RotateEdgeToken(t.Context(), sessionA, hashOf("refresh-"+sessionA), next, now); err != nil || rotated {
		t.Errorf("an ended grant rotated: %v, %v", rotated, err)
	}
	expired := Rotation{AccessHash: hashOf("p"), AccessExpiresAt: now.Add(time.Hour), RefreshHash: hashOf("q"), MaxRotations: 10}
	if rotated, err := a.RotateEdgeToken(t.Context(), sessionB, hashOf("refresh-"+sessionB), expired,
		now.Add(31*24*time.Hour)); err != nil || rotated {
		t.Errorf("an expired grant rotated: %v, %v", rotated, err)
	}

	// A GRANT MADE AFTER THE END'S CUTOFF rests on a later answer, and stands.
	const later = "dddddddddddddddddddddddddddddddd"
	if err := a.CreateEdgeToken(t.Context(), tokenFor(later, now.Add(time.Minute)), 100); err != nil {
		t.Fatal(err)
	}

	if n, err := a.EndEdgeTokensOfID(t.Context(), "1001", now, EdgeTokenAccessLost, "edge"); err != nil || n != 1 {
		t.Errorf("ending user 1001's grants made by now ended %d, %v; want the one still standing", n, err)
	}
	if got, err := a.EdgeToken(t.Context(), later); err != nil || !got.StandsAt(now.Add(time.Minute)) {
		t.Errorf("a grant made after the cutoff: %+v, %v", got, err)
	}
	if got, err := a.EdgeToken(t.Context(), sessionC); err != nil || !got.StandsAt(now) {
		t.Errorf("another person's grant: %+v, %v", got, err)
	}

	ended, err := a.EdgeTokensEndedSince(t.Context(), now.Add(-time.Minute), "", 1)
	if err != nil || len(ended) != 1 {
		t.Fatalf("the first page of ends: %v, %v", ended, err)
	}
	rest, err := a.EdgeTokensEndedSince(t.Context(), ended[0].EndedAt, ended[0].ID, 10)
	if err != nil || len(rest) != 1 || rest[0].ID == ended[0].ID {
		t.Errorf("the page after %s: %v, %v", ended[0].ID, rest, err)
	}

	if n, err := a.EndAllEdgeTokens(t.Context(), EdgeTokenRevoked, "root"); err != nil || n != 2 {
		t.Errorf("EndAllEdgeTokens ended %d, %v; want the two left: another person's and the one made after the cutoff", n, err)
	}
}

// A GRANT KEEPS ONLY HASHES AND ACTS ONLY FOR A GITHUB PERSON: anything else is
// refused before it is written.
func TestAGrantIsRefusedWhatItMayNotKeep(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	signedInAt(t, a, now)

	for name, edit := range map[string]func(*NewEdgeToken){
		"a raw token":         func(n *NewEdgeToken) { n.AccessHash = "bat_raw" },
		"one secret twice":    func(n *NewEdgeToken) { n.RefreshHash = n.AccessHash },
		"no GitHub id":        func(n *NewEdgeToken) { n.SubjectID = "" },
		"a login for an id":   func(n *NewEdgeToken) { n.SubjectID = "octocat" },
		"an id of zero":       func(n *NewEdgeToken) { n.SubjectID = "0" },
		"no resource":         func(n *NewEdgeToken) { n.Resource = "" },
		"expiring at birth":   func(n *NewEdgeToken) { n.ExpiresAt = n.CreatedAt },
		"a malformed grantid": func(n *NewEdgeToken) { n.ID = "G" },
	} {
		n := tokenFor(sessionA, now)
		edit(&n)
		if err := a.CreateEdgeToken(t.Context(), n, 100); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	if got, err := a.EdgeTokens(t.Context(), now, 10); err != nil || len(got) != 0 {
		t.Errorf("refused grants left %d rows, %v", len(got), err)
	}
}

// insertWorkspaceRow writes a workspace row as a ledger holds one, owner by login
// and id, for a read to find.
func insertWorkspaceRow(t *testing.T, a *Allocator, id, owner string, ownerID int64, st workspace.State) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspaces
			 (id, owner, organisation, repository, name, golden_id, volume, state, created_at, updated_at,
			  owner_id, organisation_id, repository_id)
			 VALUES ($1, $2, 'acme', 'acme/api', $3, 'g', 'v', $4, '2026-11-30T09:00:00Z', '2026-11-30T09:00:00Z', $5, 7, 9)`,
			id, owner, "ws-"+id[:4], string(st), ownerID)

		return err
	}); err != nil {
		t.Fatalf("insert workspace %s: %v", id, err)
	}
}

// A PERSON'S OWN WORKSPACES ARE READ BY GITHUB'S ID FOR THEM, never a login: a row
// of another's, and a row from before ids were recorded, are not theirs.
func TestAPersonsWorkspacesAreReadByTheirID(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	insertWorkspaceRow(t, a, "11111111111111111111111111111111", "octocat", 1001, workspace.StateRunning)
	insertWorkspaceRow(t, a, "22222222222222222222222222222222", "octocat", 0, workspace.StateRunning)
	insertWorkspaceRow(t, a, "33333333333333333333333333333333", "hubot", 2002, workspace.StateRunning)
	insertWorkspaceRow(t, a, "44444444444444444444444444444444", "octocat", 1001, workspace.StateDestroyed)

	open, err := a.WorkspacesOfOwner(t.Context(), 1001, false, 10)
	if err != nil || len(open) != 1 || open[0].ID != "11111111111111111111111111111111" {
		t.Errorf("user 1001's open workspaces: %v, %v", open, err)
	}
	all, err := a.WorkspacesOfOwner(t.Context(), 1001, true, 10)
	if err != nil || len(all) != 2 {
		t.Errorf("user 1001's workspaces, ended included: %v, %v", all, err)
	}

	// A ROW FROM BEFORE THE IDS IS NOBODY'S, asked either way: through the allocator,
	// and through the statement itself.
	if got, err := a.WorkspacesOfOwner(t.Context(), 0, true, 10); err != nil || len(got) != 0 {
		t.Errorf("owner id 0 lists %v, %v", got, err)
	}
	if err := a.db.View(t.Context(), func(q querier) error {
		rows, err := state.ReadQueries(q).ListWorkspacesOfOwner(t.Context(), ledgerdb.ListWorkspacesOfOwnerParams{
			OwnerID: 0, IncludeEnded: 1, MaxRows: 10})
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			t.Errorf("the statement lists owner id 0's rows: %d", len(rows))
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A GRANT IS WRITTEN ONLY WHILE THE SESSION THAT APPROVED IT STANDS, asked in the
// transaction that writes it: a session revoked, or past its end, mints nothing.
func TestAGrantNeedsItsApprovingSessionStanding(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionA, now), 100); !errors.Is(err, ErrEdgeTokenApprovalEnded) {
		t.Errorf("a grant whose session was never written: %v", err)
	}

	signedInAt(t, a, now)
	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionA, now), 100); err != nil {
		t.Fatalf("a grant of a standing session: %v", err)
	}

	// ANOTHER PERSON'S GRANT ON THIS SESSION is refused: a grant acts only for the
	// person who approved it.
	theirs := tokenFor(sessionB, now)
	theirs.Subject, theirs.SubjectID = "hubot", "2002"
	if err := a.CreateEdgeToken(t.Context(), theirs, 100); !errors.Is(err, ErrEdgeTokenApprovalEnded) {
		t.Errorf("another person's grant on this person's session: %v", err)
	}

	// THE LEDGER'S NOW, NOT THE GRANT'S: a session that expired while the write
	// waited approves nothing, whatever time the grant was stamped with.
	stamped := now
	now = now.Add(2 * time.Hour)
	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionB, stamped), 100); !errors.Is(err, ErrEdgeTokenApprovalEnded) {
		t.Errorf("a grant written after its session's end: %v", err)
	}
	now = stamped

	if _, err := a.EndEdgeSession(t.Context(), approver, EdgeRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEdgeToken(t.Context(), tokenFor(sessionC, now), 100); !errors.Is(err, ErrEdgeTokenApprovalEnded) {
		t.Errorf("a grant whose session was revoked: %v", err)
	}
	if _, err := a.EdgeToken(t.Context(), sessionC); !errors.Is(err, ErrEdgeTokenNotFound) {
		t.Errorf("the refused grant was written: %v", err)
	}
}
