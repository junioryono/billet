package alloc

import (
	"database/sql"
	"errors"
	"testing"
)

// A WORKSPACE IS RECORDED ONLY WITH ITS OWNER'S IDS, which proved the owner may write
// and which every later proof asks by (#512); a create without them charges nothing.
func TestAWorkspaceIsRecordedOnlyWithItsOwnersIDs(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	before := usedOf(t, a)

	for name, req := range map[string]CreateRequest{
		"no owner id": {Owner: "octocat", Organisation: "acme", OrganisationID: 9919, Repository: "acme/test",
			Name: "no-owner", GoldenID: g.ID, CreatedBy: "test"},
		"no organisation id": {Owner: "octocat", Organisation: "acme", OwnerID: 583231, Repository: "acme/test",
			Name: "no-org", GoldenID: g.ID, CreatedBy: "test"},
	} {
		if _, _, err := a.CreateWorkspace(t.Context(), req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s: CreateWorkspace = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if got := usedOf(t, a); got != before {
		t.Errorf("a refused create charged the fleet: %+v, was %+v", got, before)
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded a workspace: %v, %v", open, err)
	}

	ws, _ := createWorkspace(t, a, g, "proved")
	if back := wsOf(t, a, ws.ID); back.OwnerID != 583231 || back.OrganisationID != 9919 {
		t.Errorf("the ledger kept owner %d and organisation %d, want 583231 and 9919", back.OwnerID, back.OrganisationID)
	}
}

// A FORK BELONGS TO THE SOURCE'S OWNER, BY THE IDS THE CALLER PROVED: another
// owner's proof, or a source whose ids were never recorded, forks nothing.
func TestAForkIsRecordedOnlyForTheSourcesProvedOwner(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	source, _ := runningWorkspace(t, a, g, "source")

	if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "stranger", "", "test", 0, 1, 9919); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("a fork proved for another user: %v, want ErrWorkspaceRefused", err)
	}

	fork, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "owned", "", "test", 0, 583231, 9919)
	if err != nil {
		t.Fatalf("a fork proved for the source's owner: %v", err)
	}

	if back := wsOf(t, a, fork.ID); back.OwnerID != 583231 || back.OrganisationID != 9919 {
		t.Errorf("the fork kept owner %d and organisation %d, want the source's", back.OwnerID, back.OrganisationID)
	}

	// A ROW FROM BEFORE THE IDS WERE RECORDED.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET owner_id = 0 WHERE id = $1`, source.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "unrecorded", "", "test", 0, 0, 9919); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("a fork of a source with no recorded owner: %v, want ErrWorkspaceRefused", err)
	}
}
