package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// workspacesFake stands in for GitHub as a workspaces App's installation sees it.
// Each field is what one endpoint answers; the counters are what reached it.
type workspacesFake struct {
	t *testing.T

	repoStatus int
	repo       map[string]any
	// repoLocation, when set, is where a 3xx for the repository points: a path
	// this fake answers 200 for, so a client that followed it would be satisfied.
	repoLocation string
	userStatus   int
	user         map[string]any
	permStatus   int
	perm         map[string]any
	// minted is the answer to a workspace mint, given the asked repository id.
	minted       func(repoID int64) map[string]any
	revokeStatus int

	proofMints     atomic.Int32
	workspaceMints atomic.Int32
	revocations    atomic.Int32
	reads          atomic.Int32

	mu        sync.Mutex
	asked     map[string]any
	proofTok  string
	mintedTok string
}

const (
	fakeRepoID = 1428039985
	fakeOrgID  = 345660645
	fakeUserID = 19849174
)

func newWorkspacesFake(t *testing.T) *workspacesFake {
	t.Helper()

	return &workspacesFake{
		t:          t,
		repoStatus: http.StatusOK,
		repo: map[string]any{"id": fakeRepoID, "full_name": "acme/widgets", "archived": false,
			"owner": map[string]any{"id": fakeOrgID, "login": "acme"}},
		userStatus: http.StatusOK,
		user:       map[string]any{"id": fakeUserID, "login": "ada", "type": "User"},
		permStatus: http.StatusOK,
		perm: map[string]any{"permission": "write", "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": true}}},
		minted: func(repoID int64) map[string]any {
			return map[string]any{
				"token": "ghs_workspace", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions":          map[string]any{"contents": "write", "pull_requests": "write", "metadata": "read"},
				"repository_selection": "selected",
				"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
			}
		},
		revokeStatus: http.StatusNoContent,
		proofTok:     "ghs_proof",
		mintedTok:    "ghs_workspace",
	}
}

func (f *workspacesFake) answer(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(body); err != nil {
		f.t.Errorf("write the fake's answer: %v", err)
	}
}

func (f *workspacesFake) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var asked map[string]any
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			f.t.Errorf("a token request's body is not JSON: %v", err)
		}

		if _, workspace := asked["repository_ids"]; !workspace {
			f.proofMints.Add(1)
			f.answer(w, http.StatusCreated, map[string]any{"token": f.proofTok,
				"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions": map[string]any{"metadata": "read"}})

			return
		}

		f.workspaceMints.Add(1)
		f.mu.Lock()
		f.asked = asked
		f.mu.Unlock()

		ids, _ := asked["repository_ids"].([]any)
		id, _ := ids[0].(float64)
		f.answer(w, http.StatusCreated, f.minted(int64(id)))
	})

	authorised := func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer "+f.proofTok
	}

	mux.HandleFunc("GET /repos/{owner}/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if !authorised(r) {
			f.t.Errorf("the repository was read with something other than the proof's token")
		}

		if r.PathValue("name") == "renamed" {
			f.answer(w, http.StatusOK, f.repo)

			return
		}

		if f.repoLocation != "" {
			w.Header().Set("Location", f.repoLocation)
		}

		f.answer(w, f.repoStatus, f.repo)
	})
	mux.HandleFunc("GET /users/{login}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if r.PathValue("login") != "ada" {
			f.answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		f.answer(w, f.userStatus, f.user)
	})
	mux.HandleFunc("GET /user/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)
		f.answer(w, f.userStatus, f.user)
	})
	mux.HandleFunc("GET /repos/{owner}/{name}/collaborators/{login}/permission",
		func(w http.ResponseWriter, r *http.Request) {
			f.reads.Add(1)

			if r.PathValue("login") != "ada" {
				f.t.Errorf("the permission was asked for %q, not the login read by id", r.PathValue("login"))
			}

			f.answer(w, f.permStatus, f.perm)
		})
	mux.HandleFunc("DELETE /installation/token", func(w http.ResponseWriter, r *http.Request) {
		f.revocations.Add(1)

		if r.Header.Get("Authorization") != "Bearer "+f.mintedTok {
			f.t.Errorf("a revocation was not authenticated by the token it ends")
		}

		w.WriteHeader(f.revokeStatus)
	})

	return mux
}

func (f *workspacesFake) tokens(t *testing.T, target Target) WorkspaceTokens {
	t.Helper()

	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)

	return NewWorkspaceTokensAt(srv.URL, target, 7, 42, testAppKey())
}

var adaOnWidgets = WorkspaceRequest{Repository: "acme/widgets", OrgID: fakeOrgID, UserID: fakeUserID}

func TestAWriterIsProvedAndGetsATokenForTheOneRepository(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	if tok.Bearer() != "ghs_workspace" || tok.RepositoryID != fakeRepoID || tok.Repository != "acme/widgets" {
		t.Errorf("the token is not the one minted for the repository: %s", tok)
	}

	if !tok.RenewBy().Equal(tok.ExpiresAt().Add(-RepositoryTokenRenewal)) {
		t.Errorf("RenewBy = %s, want %s before %s", tok.RenewBy(), RepositoryTokenRenewal, tok.ExpiresAt())
	}

	f.mu.Lock()
	asked := f.asked
	f.mu.Unlock()

	// ONE REPOSITORY, BY ITS ID, AND TWO PERMISSIONS: nothing else in the request.
	got, err := json.Marshal(asked)
	if err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf(`{"permissions":{"contents":"write","pull_requests":"write"},"repository_ids":[%d]}`, fakeRepoID)
	if string(got) != want {
		t.Errorf("the mint asked for %s, want %s", got, want)
	}
}

// NO MINT WITHOUT A PROOF: an owner GitHub does not say may write reaches nothing
// but the reads, and no workspace token is asked for.
func TestAMintRefusedItsProofAsksForNoToken(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(f *workspacesFake)
		want  error
	}{
		{"read access", func(f *workspacesFake) { f.perm["permission"] = "read" }, ErrNoWriteAccess},
		{"no access", func(f *workspacesFake) { f.perm["permission"] = "none" }, ErrNoWriteAccess},
		{"maintain spelled as itself", func(f *workspacesFake) { f.perm["permission"] = "maintain" }, ErrNoWriteAccess},
		{"no such login", func(f *workspacesFake) { f.permStatus = http.StatusNotFound }, ErrNoWriteAccess},
		{"no such user id", func(f *workspacesFake) { f.userStatus = http.StatusNotFound }, ErrNoWriteAccess},
		{"an organisation as the owner", func(f *workspacesFake) { f.user["type"] = "Organization" }, ErrNoWriteAccess},
		{"an archived repository", func(f *workspacesFake) { f.repo["archived"] = true }, ErrNoWriteAccess},
		{"a repository the installation does not reach", func(f *workspacesFake) { f.repoStatus = http.StatusNotFound },
			ErrNotCovered},
		{"a repository of another organisation", func(f *workspacesFake) {
			f.repo["owner"] = map[string]any{"id": fakeOrgID + 1}
		}, ErrOutsideTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			tc.setup(f)

			_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Mint = %v, want %v", err, tc.want)
			}

			if Undecided(err) {
				t.Errorf("a verdict reads as could-not-tell: %v", err)
			}

			if n := f.workspaceMints.Load(); n != 0 {
				t.Errorf("%d workspace tokens were asked for after the proof refused", n)
			}
		})
	}
}

// COULD-NOT-TELL REFUSES TOO, and says it could not tell.
func TestAProofGitHubCouldNotAnswerRefusesAsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(f *workspacesFake)
	}{
		{"GitHub down", func(f *workspacesFake) { f.repoStatus = http.StatusBadGateway }},
		{"a login renamed and taken between two reads", func(f *workspacesFake) {
			f.perm["user"] = map[string]any{"id": fakeUserID + 1}
		}},
		{"a role and a push flag that disagree", func(f *workspacesFake) {
			f.perm["user"] = map[string]any{"id": fakeUserID, "permissions": map[string]any{"push": false}}
		}},
		{"an answer for another repository", func(f *workspacesFake) { f.repo["full_name"] = "acme/gadgets" }},
		{"an answer that is not a repository", func(f *workspacesFake) { delete(f.repo, "archived") }},
		{"a renamed repository's redirect", func(f *workspacesFake) { f.repoStatus = http.StatusMovedPermanently }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			tc.setup(f)

			_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if err == nil {
				t.Fatal("Mint succeeded without a proof")
			}

			if errors.Is(err, ErrNoWriteAccess) || errors.Is(err, ErrNotCovered) {
				t.Errorf("could-not-tell was reported as a verdict: %v", err)
			}

			if n := f.workspaceMints.Load(); n != 0 {
				t.Errorf("%d workspace tokens were asked for without a proof", n)
			}
		})
	}
}

func TestARenamedRepositorysRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.repoStatus = http.StatusMovedPermanently
	f.repoLocation = "/repos/acme/renamed"

	_, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "HTTP 301") {
		t.Fatalf("a 301 was not refused as itself: %v", err)
	}

	if n := f.reads.Load(); n != 1 {
		t.Errorf("%d reads reached GitHub; a redirect followed would be a second", n)
	}
}

// A REPOSITORY OUTSIDE THE TARGET IS REFUSED BEFORE GITHUB IS ASKED anything.
func TestARepositoryOutsideTheTargetIsRefusedWithoutAsking(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		target Target
		req    WorkspaceRequest
		want   error
	}{
		{"another owner", OrganizationTarget("acme"),
			WorkspaceRequest{Repository: "other/widgets", OrgID: 1, UserID: 2}, ErrOutsideTarget},
		{"another repository of a repository target", RepositoryTarget("acme", "widgets"),
			WorkspaceRequest{Repository: "acme/gadgets", OrgID: 1, UserID: 2}, ErrOutsideTarget},
		{"no ids", OrganizationTarget("acme"), WorkspaceRequest{Repository: "acme/widgets"}, nil},
		{"not owner/name", OrganizationTarget("acme"), WorkspaceRequest{Repository: "acme", OrgID: 1, UserID: 2}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)

			_, err := f.tokens(t, tc.target).Mint(t.Context(), tc.req)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Mint = %v, want a refusal %v", err, tc.want)
			}

			if n := f.reads.Load() + f.proofMints.Load() + f.workspaceMints.Load(); n != 0 {
				t.Errorf("%d requests reached GitHub for a request the target refuses", n)
			}
		})
	}

	// AND THE ONE REPOSITORY OF A REPOSITORY TARGET IS PROVED, case folded.
	f := newWorkspacesFake(t)
	if _, err := f.tokens(t, RepositoryTarget("ACME", "Widgets")).Mint(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("a repository target's own repository was refused: %v", err)
	}
}

// A TOKEN THAT REACHES MORE THAN WAS ASKED IS REVOKED AND REFUSED.
func TestAMintedTokenReachingMoreThanAskedIsRevokedAndRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		answer func(map[string]any)
	}{
		{"two repositories", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": fakeRepoID}, map[string]any{"id": 99}}
		}},
		{"another repository", func(a map[string]any) { a["repositories"] = []any{map[string]any{"id": 99}} }},
		{"no repository named", func(a map[string]any) { delete(a, "repositories") }},
		{"every repository", func(a map[string]any) { a["repository_selection"] = "all" }},
		{"administration", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write", "administration": "write"}
		}},
		{"read where write was asked", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "read", "pull_requests": "write"}
		}},
		{"a day's life", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		}},
		{"already expired", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			base := f.minted
			f.minted = func(id int64) map[string]any {
				a := base(id)
				tc.answer(a)

				return a
			}

			tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if err == nil || !strings.Contains(err.Error(), "asked GitHub to revoke it") {
				t.Fatalf("Mint = %s, %v; want a refusal that revoked the token", tok, err)
			}

			if strings.Contains(err.Error(), "ghs_workspace") {
				t.Errorf("the refusal quotes the token: %v", err)
			}

			if n := f.revocations.Load(); n != 1 {
				t.Errorf("the refused token was revoked %d times, want once", n)
			}
		})
	}
}

// A TOKEN WITHOUT `metadata: read` IS EXACTLY WHAT WAS ASKED, and is accepted.
func TestAMintedTokenWithoutMetadataIsAccepted(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write"}

		return a
	}

	if _, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("exactly the asked permissions were refused: %v", err)
	}
}

func TestARevocationOfAnEndedTokenIsDone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status int
		ok     bool
	}{{http.StatusNoContent, true}, {http.StatusUnauthorized, true}, {http.StatusInternalServerError, false}} {
		f := newWorkspacesFake(t)
		f.revokeStatus = tc.status
		w := f.tokens(t, OrganizationTarget("acme"))

		tok, err := w.Mint(t.Context(), adaOnWidgets)
		if err != nil {
			t.Fatalf("Mint: %v", err)
		}

		err = w.Revoke(t.Context(), tok)
		if (err == nil) != tc.ok {
			t.Errorf("a revocation answered %d returned %v", tc.status, err)
		}

		if err != nil && strings.Contains(err.Error(), "ghs_workspace") {
			t.Errorf("the revocation's error quotes the token: %v", err)
		}
	}
}

func TestARepositoryTokenAndItsAppRenderNoCredential(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	key := string(testAppKey())

	for _, v := range []any{tok, w, &tok, struct{ T RepositoryToken }{tok}} {
		var logged strings.Builder

		slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "v", v)

		marshalled, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		for _, rendered := range []string{fmt.Sprintf("%v", v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v),
			fmt.Sprintf("%s", v), fmt.Sprintf("%d", v), fmt.Sprintf("%x", v), string(marshalled), logged.String()} {
			if strings.Contains(rendered, "ghs_workspace") || strings.Contains(rendered, "PRIVATE KEY") ||
				strings.Contains(rendered, key[40:80]) {
				t.Errorf("a rendering carries a credential: %s", rendered)
			}
		}
	}
}

// A NEW WORKSPACE'S OWNER IS NAMED BY GITHUB'S IDS, read once: the user's by their
// login, the organisation's as the repository's owner.
func TestANewOwnerIsResolvedToGitHubsIDs(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)

	req, err := f.tokens(t, OrganizationTarget("acme")).ResolveWorkspaceRequest(t.Context(), "acme/widgets", "ada")
	if err != nil {
		t.Fatalf("ResolveWorkspaceRequest: %v", err)
	}

	if req != adaOnWidgets {
		t.Errorf("resolved %+v, want %+v", req, adaOnWidgets)
	}

	for name, tc := range map[string]struct {
		login, repository string
		setup             func(*workspacesFake)
		want              error
	}{
		"an unknown login":           {"grace", "acme/widgets", func(*workspacesFake) {}, ErrNoWriteAccess},
		"an uncovered repository":    {"ada", "acme/widgets", func(f *workspacesFake) { f.repoStatus = http.StatusNotFound }, ErrNotCovered},
		"another owner's repository": {"ada", "other/widgets", func(*workspacesFake) {}, ErrOutsideTarget},
		"a login that answers as another": {"ada", "acme/widgets",
			func(f *workspacesFake) { f.user["login"] = "mallory" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			tc.setup(f)

			_, err := f.tokens(t, OrganizationTarget("acme")).ResolveWorkspaceRequest(t.Context(), tc.repository,
				tc.login)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("ResolveWorkspaceRequest = %v, want a refusal %v", err, tc.want)
			}
		})
	}
}
