package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	// repoLocation, when set, is where a 3xx for the repository by name points: a
	// path this fake answers 200 for, so a client that followed it would be satisfied.
	repoLocation string
	userStatus   int
	user         map[string]any
	permStatus   int
	perm         map[string]any
	// minted is the answer to a workspace mint, given the asked repository id;
	// mintedRaw, when set, is answered instead, as bytes, with mintedStatus.
	minted       func(repoID int64) map[string]any
	mintedRaw    string
	mintedStatus int
	revokeStatus int
	// unauthorisedOnce answers the first read of a repository by id 401, as GitHub
	// does a proof token it no longer accepts.
	unauthorisedOnce atomic.Bool

	proofMints     atomic.Int32
	workspaceMints atomic.Int32
	revocations    atomic.Int32
	reads          atomic.Int32

	mu    sync.Mutex
	asked map[string]any
}

const (
	fakeRepoID = 1428039985
	fakeOrgID  = 345660645
	fakeUserID = 19849174
	proofTok   = "ghs_proof"
	mintedTok  = "ghs_workspace"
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
				"token": mintedTok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions":          map[string]any{"contents": "write", "pull_requests": "write", "metadata": "read"},
				"repository_selection": "selected",
				"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
			}
		},
		revokeStatus: http.StatusNoContent,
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
			// THE PROOF'S TOKEN ASKS FOR METADATA ALONE, and for no repository.
			if got, _ := json.Marshal(asked); string(got) != `{"permissions":{"metadata":"read"}}` {
				f.t.Errorf("the proof's token asked for %s, want metadata read alone", got)
			}

			f.proofMints.Add(1)
			f.answer(w, http.StatusCreated, map[string]any{"token": proofTok,
				"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions": map[string]any{"metadata": "read"}})

			return
		}

		f.workspaceMints.Add(1)
		f.mu.Lock()
		f.asked = asked
		f.mu.Unlock()

		if f.mintedRaw != "" {
			w.WriteHeader(f.mintedStatus)
			_, _ = w.Write([]byte(f.mintedRaw))

			return
		}

		ids, _ := asked["repository_ids"].([]any)
		id, _ := ids[0].(float64)
		f.answer(w, http.StatusCreated, f.minted(int64(id)))
	})

	authorised := func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer "+proofTok }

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
	mux.HandleFunc("GET /repositories/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if !authorised(r) {
			f.t.Errorf("the repository was read with something other than the proof's token")
		}

		if r.PathValue("id") != strconv.Itoa(fakeRepoID) {
			f.answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		if f.unauthorisedOnce.CompareAndSwap(true, false) {
			f.answer(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})

			return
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
	mux.HandleFunc("GET /user/{id}", func(w http.ResponseWriter, _ *http.Request) {
		f.reads.Add(1)
		f.answer(w, f.userStatus, f.user)
	})
	mux.HandleFunc("GET /repositories/{id}/collaborators/{login}/permission",
		func(w http.ResponseWriter, r *http.Request) {
			f.reads.Add(1)

			// BY THE REPOSITORY'S ID, so the permission is the proof's repository's.
			if r.PathValue("id") != strconv.Itoa(fakeRepoID) || r.PathValue("login") != "ada" {
				f.t.Errorf("the permission was asked of %s for %q, not repository %d for the login read by id",
					r.PathValue("id"), r.PathValue("login"), fakeRepoID)
			}

			f.answer(w, f.permStatus, f.perm)
		})
	mux.HandleFunc("DELETE /installation/token", func(w http.ResponseWriter, r *http.Request) {
		f.revocations.Add(1)

		if r.Header.Get("Authorization") != "Bearer "+mintedTok {
			f.t.Errorf("a revocation was not authenticated by the token it ends")
		}

		w.WriteHeader(f.revokeStatus)
	})

	return mux
}

func (f *workspacesFake) server(t *testing.T) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)

	return srv
}

func (f *workspacesFake) tokens(t *testing.T, target Target) WorkspaceTokens {
	t.Helper()

	return NewWorkspaceTokensAt(f.server(t).URL, target, 7, 42, testAppKey())
}

var adaOnWidgets = WorkspaceRequest{Repository: "acme/widgets", RepositoryID: fakeRepoID, OrgID: fakeOrgID,
	UserID: fakeUserID}

func TestAWriterIsProvedAndGetsATokenForTheOneRepository(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	if tok.Bearer() != mintedTok || tok.RepositoryID != fakeRepoID || tok.Repository != "acme/widgets" {
		t.Errorf("the token is not the one minted for the repository: %s", tok)
	}

	// TWENTY MINUTES, independently of the constant that says so.
	if got := tok.ExpiresAt().Sub(tok.RenewBy()); got != 20*time.Minute {
		t.Errorf("a token is renewed %s before it expires, want 20m", got)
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
		{"a repository transferred to another organisation", func(f *workspacesFake) {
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
		{"a repository renamed since the workspace was made", func(f *workspacesFake) {
			f.repo["full_name"] = "acme/gadgets"
		}},
		{"an answer that is not a repository", func(f *workspacesFake) { delete(f.repo, "archived") }},
		{"an answer about a user with no type", func(f *workspacesFake) { delete(f.user, "type") }},
		{"a permission answer with no permission", func(f *workspacesFake) { delete(f.perm, "permission") }},
		{"a redirect", func(f *workspacesFake) { f.repoStatus = http.StatusMovedPermanently }},
		{"an answer by id about another repository", func(f *workspacesFake) { f.repo["id"] = fakeRepoID + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			tc.setup(f)

			_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if err == nil {
				t.Fatal("Mint succeeded without a proof")
			}

			if !Undecided(err) {
				t.Errorf("could-not-tell does not read as could-not-tell: %v", err)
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

// A RENAMED REPOSITORY'S REDIRECT IS NEVER FOLLOWED, when a name is resolved.
func TestARenamedRepositorysRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.repoStatus = http.StatusMovedPermanently
	f.repoLocation = "/repos/acme/renamed"

	_, err := f.tokens(t, OrganizationTarget("acme")).ResolveWorkspaceRequest(t.Context(), "acme/widgets", "ada")
	if err == nil || !Undecided(err) || !strings.Contains(err.Error(), "HTTP 301") {
		t.Fatalf("a 301 was not refused as could-not-tell: %v", err)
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
			WorkspaceRequest{Repository: "other/widgets", RepositoryID: 1, OrgID: 1, UserID: 2}, ErrOutsideTarget},
		{"another repository of a repository target", RepositoryTarget("acme", "widgets"),
			WorkspaceRequest{Repository: "acme/gadgets", RepositoryID: 1, OrgID: 1, UserID: 2}, ErrOutsideTarget},
		{"no ids", OrganizationTarget("acme"), WorkspaceRequest{Repository: "acme/widgets"}, nil},
		{"no repository id", OrganizationTarget("acme"),
			WorkspaceRequest{Repository: "acme/widgets", OrgID: 1, UserID: 2}, nil},
		{"not owner/name", OrganizationTarget("acme"),
			WorkspaceRequest{Repository: "acme", RepositoryID: 1, OrgID: 1, UserID: 2}, nil},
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

// A TOKEN WHOSE ANSWER IS ANYTHING BUT WHAT WAS ASKED IS REVOKED AND REFUSED, and the
// refusal quotes nothing of the answer.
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
		{"no selection said", func(a map[string]any) { delete(a, "repository_selection") }},
		{"a selection echoing the token", func(a map[string]any) { a["repository_selection"] = mintedTok }},
		{"administration", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write", "administration": "write"}
		}},
		{"a permission named as the token", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write", mintedTok: mintedTok}
		}},
		{"read where write was asked", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "read", "pull_requests": "write"}
		}},
		{"a field of the wrong type", func(a map[string]any) { a["permissions"] = "everything" }},
		{"the repository renamed since the proof", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": fakeRepoID, "full_name": "acme/gadgets"}}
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
			if err == nil || !strings.Contains(err.Error(), "GitHub confirmed it revoked") {
				t.Fatalf("Mint = %s, %v; want a refusal that revoked the token", tok, err)
			}

			if strings.Contains(err.Error(), mintedTok) {
				t.Errorf("the refusal quotes the token: %v", err)
			}

			if n := f.revocations.Load(); n != 1 {
				t.Errorf("the refused token was revoked %d times, want once", n)
			}
		})
	}
}

// A REFUSED TOKEN WHOSE REVOCATION GITHUB DID NOT CONFIRM IS SAID TO BE ALIVE.
func TestARefusedTokenWhoseRevocationFailedIsSaidToLive(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.revokeStatus = http.StatusInternalServerError
	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["repository_selection"] = "all"

		return a
	}

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "may live out its hour") {
		t.Errorf("a refusal whose revocation failed: %v", err)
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

// EVERY MINT PROVES AGAIN: an owner whose write access is withdrawn between two mints
// on one App is refused the second, and no second token is asked for.
func TestEveryMintProvesAgain(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	if _, err := w.Mint(t.Context(), adaOnWidgets); err != nil {
		t.Fatalf("the first mint: %v", err)
	}

	f.perm["permission"] = "read"

	if tok, err := w.Mint(t.Context(), adaOnWidgets); !errors.Is(err, ErrNoWriteAccess) || tok.Bearer() != "" {
		t.Errorf("a mint after write access was withdrawn: %s, %v", tok, err)
	}

	if n := f.workspaceMints.Load(); n != 1 {
		t.Errorf("%d workspace tokens were asked for, want the first alone", n)
	}
}

func TestARevocationOfAnEndedTokenIsDone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status int
		ok     bool
	}{{http.StatusNoContent, true}, {http.StatusUnauthorized, true}, {http.StatusInternalServerError, false}} {
		f := newWorkspacesFake(t)
		srv := f.server(t)
		w := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())

		tok, err := w.Mint(t.Context(), adaOnWidgets)
		if err != nil {
			t.Fatalf("Mint: %v", err)
		}

		f.revokeStatus = tc.status

		// WITH NO APP KEY: the token authenticates its own revocation.
		err = RevokeRepositoryToken(t.Context(), srv.URL, tok)
		if (err == nil) != tc.ok {
			t.Errorf("a revocation answered %d returned %v", tc.status, err)
		}

		if err != nil && strings.Contains(err.Error(), mintedTok) {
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
			if strings.Contains(rendered, mintedTok) || strings.Contains(rendered, "PRIVATE KEY") ||
				strings.Contains(rendered, key[40:80]) {
				t.Errorf("a rendering carries a credential: %s", rendered)
			}
		}
	}
}

// A NEW WORKSPACE'S OWNER AND REPOSITORY ARE NAMED BY GITHUB'S IDS, read once: the
// repository's and its owner's by its name, the user's by their login.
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
		"an unknown login": {"grace", "acme/widgets", func(*workspacesFake) {}, ErrNoWriteAccess},
		"an uncovered repository": {"ada", "acme/widgets",
			func(f *workspacesFake) { f.repoStatus = http.StatusNotFound }, ErrNotCovered},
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

// A TOKEN IN AN ANSWER BILLET CANNOT READ WHOLE IS STILL REVOKED: a body cut short
// after it, and an error status that carries one, which is not quoted.
func TestATokenInAnUnreadableAnswerIsRevoked(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		raw    string
	}{
		"a body cut short": {http.StatusCreated, `{"token":"` + mintedTok + `","expires_at":"2099-01-01T00:00:00Z",` +
			`"permissions":{"contents"`},
		"an error status with a token in it": {http.StatusUnprocessableEntity, `{"token":"` + mintedTok +
			`","message":"` + mintedTok + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			f.mintedRaw, f.mintedStatus = tc.raw, tc.status

			_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if err == nil || !strings.Contains(err.Error(), "GitHub confirmed it revoked") {
				t.Fatalf("Mint = %v, want a refusal that revoked the token", err)
			}

			if strings.Contains(err.Error(), mintedTok) {
				t.Errorf("the refusal quotes the token: %v", err)
			}

			if n := f.revocations.Load(); n != 1 {
				t.Errorf("the token was revoked %d times, want once", n)
			}
		})
	}
}

// A REFUSED TOKEN IS REVOKED THOUGH ITS CALLER HAS GIVEN UP.
func TestARefusedTokenIsRevokedOnAContextOfItsOwn(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()

	if said := w.revokeRefused(gone, tok); said != "GitHub confirmed it revoked" {
		t.Errorf("a revocation on a cancelled context: %s", said)
	}

	if n := f.revocations.Load(); n != 1 {
		t.Errorf("the token was revoked %d times, want once", n)
	}
}

// A PROOF TOKEN GITHUB REFUSES IS MINTED AGAIN, and the read asked once more.
func TestARefusedProofTokenIsReplaced(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.unauthorisedOnce.Store(true)

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets); err != nil {
		t.Fatalf("a proof whose first token GitHub refused: %v", err)
	}

	if n := f.proofMints.Load(); n != 2 {
		t.Errorf("the proof token was minted %d times, want twice", n)
	}
}
