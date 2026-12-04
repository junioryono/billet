package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// branchFake is the workspaces fake with a repository's branches and pull requests.
func branchFake(t *testing.T, branchStatus int, pulls []map[string]any) (WorkspaceTokens, *[]string) {
	t.Helper()

	f := newWorkspacesFake(t)

	var asked []string

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	mux.HandleFunc("GET /repositories/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, "branch "+r.PathValue("branch"))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(branchStatus)

		if _, err := w.Write([]byte(`{"name":"` + r.PathValue("branch") + `"}`)); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /repositories/{id}/pulls", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, "pulls "+r.URL.Query().Get("head")+" "+r.URL.Query().Get("state"))

		w.Header().Set("Content-Type", "application/json")

		if err := json.NewEncoder(w).Encode(pulls); err != nil {
			t.Error(err)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()), &asked
}

func pull(number int, repoID int64, url string) map[string]any {
	return map[string]any{"number": number, "html_url": url, "head": map[string]any{"ref": "billet/fix",
		"repo": map[string]any{"id": repoID}}}
}

// A BRANCH'S STATE IS GITHUB'S WORD (#1321): pushed or not, and the newest pull request whose
// head is that branch of that very repository, by its id, its link the repository's own; a
// fork's pull request of the same branch name, or a link elsewhere, is no run's.
func TestABranchsStateIsGitHubsWord(t *testing.T) {
	t.Parallel()

	own := "https://github.com/acme/widgets/pull/"

	// A PULL REQUEST FROM A FORK SINCE DELETED, whose head GitHub names no repository of; one
	// of another branch; and one numbered nothing: none is the run's.
	deleted := pull(12, fakeRepoID, own+"12")
	deleted["head"] = map[string]any{"ref": "billet/fix", "repo": nil}

	other := pull(11, fakeRepoID, own+"11")
	other["head"] = map[string]any{"ref": "billet/other", "repo": map[string]any{"id": fakeRepoID}}

	w, asked := branchFake(t, http.StatusOK, []map[string]any{
		deleted,
		other,
		pull(0, fakeRepoID, own+"0"),
		pull(9, 99, own+"9"),
		pull(8, fakeRepoID, "https://evil.example/acme/widgets/pull/8"),
		pull(7, fakeRepoID, own+"7"),
		pull(6, fakeRepoID, own+"6"),
	})

	got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix")
	if err != nil {
		t.Fatalf("BranchState: %v", err)
	}

	if !got.Pushed || got.PRNumber != 7 || got.PRURL != own+"7" {
		t.Errorf("the branch's state is %+v, want pushed with pull request 7, the newest of its own", got)
	}

	if len(*asked) != 2 || (*asked)[0] != "branch billet/fix" || (*asked)[1] != "pulls acme:billet/fix all" {
		t.Errorf("GitHub was asked %q", *asked)
	}

	w, _ = branchFake(t, http.StatusNotFound, nil)
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err != nil || got.Pushed ||
		got.PRNumber != 0 {
		t.Errorf("a branch GitHub does not hold reads %+v (%v), want not pushed", got, err)
	}

	w, _ = branchFake(t, http.StatusBadGateway, nil)
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err == nil ||
		got != (BranchState{}) {
		t.Errorf("a branch GitHub did not answer reads %+v (%v), want could-not-tell", got, err)
	}

	// ANOTHER REPOSITORY'S ID IS NOT THIS ONE: the repository's own read refuses it before any
	// branch is asked.
	w, asked = branchFake(t, http.StatusOK, nil)
	if _, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID+1, "billet/fix"); err == nil ||
		len(*asked) != 0 {
		t.Errorf("a branch of an id that is not the repository's answered %v after asking %q", err, *asked)
	}
}
