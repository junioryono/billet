package alloc

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

var octocatOnTest = ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}

// A WORKSPACE IS RECORDED ONLY WITH ITS OWNER'S IDS, which proved the owner may write
// and which every later proof asks by (#512); a create without them charges nothing.
func TestAWorkspaceIsRecordedOnlyWithItsOwnersIDs(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	before := usedOf(t, a)

	full := CreateRequest{Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919,
		RepositoryID: 7777, Repository: "acme/test", GoldenID: g.ID, CreatedBy: "test"}

	for name, edit := range map[string]func(*CreateRequest){
		"no owner id":        func(r *CreateRequest) { r.OwnerID = 0 },
		"no organisation id": func(r *CreateRequest) { r.OrganisationID = 0 },
		"no repository id":   func(r *CreateRequest) { r.RepositoryID = 0 },
		// THE GOLDEN WAS BUILT FOR ANOTHER REPOSITORY OF THE SAME NAME: renamed, and
		// its name given to this one.
		"another repository of the name": func(r *CreateRequest) { r.RepositoryID = 7778 },
	} {
		req := full
		req.Name = "refused"
		edit(&req)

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
	if back := wsOf(t, a, ws.ID); (ProvedOwner{back.OwnerID, back.OrganisationID, back.RepositoryID}) != octocatOnTest {
		t.Errorf("the ledger kept owner %d, organisation %d and repository %d", back.OwnerID, back.OrganisationID,
			back.RepositoryID)
	}

	if goldenOf(t, a, g.ID).RepositoryID != 7777 {
		t.Errorf("the golden kept repository %d, want 7777", goldenOf(t, a, g.ID).RepositoryID)
	}
}

// AN OWNER'S CAP COUNTS THE OWNER, NOT THE SPELLING: two logins that name one user
// id (a case changed, or a rename) share it.
func TestTheOwnerCapCountsByID(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first := CreateRequest{Name: "first", Owner: "octocat", Organisation: "acme", OwnerID: 583231,
		OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test", GoldenID: g.ID, CreatedBy: "test",
		MaxPerOwner: 1}
	if _, _, err := a.CreateWorkspace(t.Context(), first); err != nil {
		t.Fatalf("the first workspace: %v", err)
	}

	second := first
	second.Name, second.Owner = "second", "OctoCat"

	if _, _, err := a.CreateWorkspace(t.Context(), second); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a second spelling of a capped owner: %v, want ErrWorkspaceRefused", err)
	}

	// ANOTHER USER IS ANOTHER COUNT, whatever its login, and so is the same user in
	// another organisation.
	other := first
	other.Name, other.OwnerID = "other", 583232

	if _, _, err := a.CreateWorkspace(t.Context(), other); err != nil {
		t.Errorf("another user's first workspace: %v", err)
	}

	elsewhere := first
	elsewhere.Name, elsewhere.OrganisationID = "elsewhere", 9920

	if _, _, err := a.CreateWorkspace(t.Context(), elsewhere); err != nil {
		t.Errorf("the same user's first workspace in another organisation: %v", err)
	}
}

// A ROW FROM BEFORE THE IDS WERE RECORDED STILL COUNTS, by its logins: an owner at
// the cap is not given another workspace by an upgrade.
func TestTheOwnerCapCountsARowFromBeforeTheIDs(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	legacy := CreateRequest{Name: "legacy", Owner: "OctoCat", Organisation: "Acme", OwnerID: 583231,
		OrganisationID: 9919, RepositoryID: 7777, Repository: "acme/test", GoldenID: g.ID, CreatedBy: "test"}

	ws, _, err := a.CreateWorkspace(t.Context(), legacy)
	if err != nil {
		t.Fatalf("the legacy workspace: %v", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET owner_id = 0, organisation_id = 0, `+
			`repository_id = 0 WHERE id = $1`, ws.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	next := legacy
	next.Name, next.MaxPerOwner = "next", 1

	// EACH LOGIN SPELLED AS GITHUB WOULD ALSO TAKE IT, one at a time.
	for _, spelled := range []struct{ owner, organisation string }{
		{"OctoCat", "Acme"}, {"octocat", "Acme"}, {"OctoCat", "acme"},
	} {
		next.Owner, next.Organisation = spelled.owner, spelled.organisation

		if _, _, err := a.CreateWorkspace(t.Context(), next); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s in %s, at the cap by a row from before the ids: %v, want ErrWorkspaceRefused",
				spelled.owner, spelled.organisation, err)
		}
	}

	next.Owner, next.Organisation = legacy.Owner, legacy.Organisation

	// ANOTHER LOGIN'S LEGACY ROW IS NOT THIS OWNER'S.
	stranger := next
	stranger.Owner, stranger.OwnerID = "hubot", 583232

	if _, _, err := a.CreateWorkspace(t.Context(), stranger); err != nil {
		t.Errorf("another owner beside a legacy row: %v", err)
	}
}

// A GOLDEN IS BUILT ONLY FOR A REPOSITORY NAMED BY ITS ID.
func TestAGoldenIsBuiltOnlyForARepositoryNamedByID(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)

	if _, _, err := a.RequestGoldenBuild(t.Context(), GoldenBuildRequest{Scope: "acme/test", Image: wsImage, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"}); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a golden build with no repository id: %v, want ErrWorkspaceRefused", err)
	}
}

// A FORK BELONGS TO THE SOURCE'S OWNER, BY THE IDS THE CALLER PROVED: a proof that
// differs in any one of them, or a source whose ids were never recorded, forks
// nothing and charges nothing.
func TestAForkIsRecordedOnlyForTheSourcesProvedOwner(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	source, _ := runningWorkspace(t, a, g, "source")
	before := usedOf(t, a)

	for name, proved := range map[string]ProvedOwner{
		"another user":         {User: 1, Organisation: 9919, Repository: 7777},
		"another organisation": {User: 583231, Organisation: 1, Repository: 7777},
		"another repository":   {User: 583231, Organisation: 9919, Repository: 1},
	} {
		if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "stranger", "", "test", 0, proved); !errors.Is(err,
			ErrWorkspaceRefused) {
			t.Errorf("%s: ForkWorkspace = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if got := usedOf(t, a); got != before {
		t.Errorf("a refused fork charged the fleet: %+v, was %+v", got, before)
	}

	fork, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "owned", "", "test", 0, octocatOnTest)
	if err != nil {
		t.Fatalf("a fork proved for the source's owner: %v", err)
	}

	back := wsOf(t, a, fork.ID)
	if (ProvedOwner{back.OwnerID, back.OrganisationID, back.RepositoryID}) != octocatOnTest {
		t.Errorf("the fork kept owner %d, organisation %d and repository %d, want the source's", back.OwnerID,
			back.OrganisationID, back.RepositoryID)
	}

	// AND ITS NETWORK, which reaches what the source's does and no more; a source
	// recorded with none (a row from before migration 91) forks nothing.
	if src := wsOf(t, a, source.ID).Network; back.Network == "" || back.Network != src {
		t.Errorf("the fork recorded network %q, want the source's %q", back.Network, src)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET network = '' WHERE id = $1`, source.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "unlisted", "", "test", 0,
		octocatOnTest); !errors.Is(err, workspace.ErrNoNetwork) {
		t.Errorf("a fork of a source with no network: %v, want ErrNoNetwork", err)
	}

	// A SOURCE AN EARLIER BILLET RECORDED PAST A WORKSPACE'S BOUND (#1230): read, and never
	// forked, nothing charged, since a fork's list keeps room for its agents' hosts.
	legacy := workspace.Network{PreviewPorts: []uint16{}}
	for i := range config.MaxEgressEntries {
		legacy.Allow = append(legacy.Allow, fmt.Sprintf("h%d.example.com", i))
	}

	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET network = $1 WHERE id = $2`, string(raw),
			source.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	charged := usedOf(t, a)

	if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "longer", "", "test", 0,
		octocatOnTest); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "whose network an earlier billet recorded") {
		t.Errorf("a fork of a source recorded past a workspace's bound: %v, want ErrWorkspaceRefused", err)
	}

	if got := usedOf(t, a); got != charged {
		t.Errorf("a refused fork of a long list charged the fleet: %+v, was %+v", got, charged)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET network = $1 WHERE id = $2`, back.Network,
			source.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	// A ROW FROM BEFORE THE IDS WERE RECORDED, each id on its own, against a proof
	// that matches it, zero included.
	for _, column := range []string{"owner_id", "organisation_id", "repository_id"} {
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET owner_id = 583231, organisation_id = 9919, `+
				`repository_id = 7777 WHERE id = $1`, source.ID)
			if err != nil {
				return err
			}

			_, err = tx.ExecContext(t.Context(), `UPDATE workspaces SET `+column+` = 0 WHERE id = $1`, source.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		zeroed := wsOf(t, a, source.ID)
		matching := ProvedOwner{zeroed.OwnerID, zeroed.OrganisationID, zeroed.RepositoryID}

		// THE UNRECORDED SOURCE'S OWN REFUSAL, not a later one a zero id would also meet.
		if _, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "unrecorded", "", "test", 0, matching); !errors.Is(err,
			ErrWorkspaceRefused) || !strings.Contains(err.Error(), "never recorded by GitHub's ids") {
			t.Errorf("a fork of a source with no recorded %s: %v, want the unrecorded-source refusal", column, err)
		}
	}
}
