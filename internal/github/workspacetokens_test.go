package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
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
	// refusedProof, when set, is a proof bearer every read answers 401, as GitHub
	// does a token it no longer accepts; readBearers is every bearer a read of the
	// repository by id carried.
	refusedProof string
	// proofPad is appended to every proof token the fake answers, as a header carries
	// it trimmed: the token GitHub accepts is the one without it.
	proofPad string
	// brokenAfter, when positive, cuts a raw mint answer off after that many bytes
	// with a longer length promised, so the client's read of it breaks.
	brokenAfter int
	readBearers []string
	// revokedBearers is every bearer a revocation carried, exactly.
	revokedBearers []string
	// issued is every proof token the fake minted; proofJWTs every JWT a proof
	// token's mint carried.
	issued    map[string]bool
	proofJWTs []string
	// mintJWTs is every JWT a workspace mint carried.
	mintJWTs []string
	// mintedHeader is set on a raw mint answer; mintedEmpty answers mintedStatus
	// with no body at all.
	mintedHeader http.Header
	mintedEmpty  bool
	// revokeHook, when set, answers a revocation of bearer in place of revokeStatus.
	revokeHook func(r *http.Request, bearer string) int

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

// issuerOf is the `iss` claim of a JWT, unverified: who it says signed it.
func issuerOf(jwt string) string {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return ""
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}

	var claims struct {
		Iss string `json:"iss"`
	}

	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}

	return claims.Iss
}

// deny makes the permission answer a role without write, its push flag agreeing.
func (f *workspacesFake) deny(role string) {
	f.perm = map[string]any{"permission": role, "user": map[string]any{"id": fakeUserID,
		"permissions": map[string]any{"push": false}}}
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
			if got, err := json.Marshal(asked); err != nil || string(got) != `{"permissions":{"metadata":"read"}}` {
				f.t.Errorf("the proof's token asked for %s (%v), want metadata read alone", got, err)
			}

			n := f.proofMints.Add(1)

			f.mu.Lock()
			if f.issued == nil {
				f.issued = map[string]bool{}
			}
			f.issued[proofTok+strconv.Itoa(int(n))] = true
			f.proofJWTs = append(f.proofJWTs, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			f.mu.Unlock()

			f.answer(w, http.StatusCreated, map[string]any{"token": proofTok + strconv.Itoa(int(n)) + f.proofPad,
				"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions": map[string]any{"metadata": "read"}})

			return
		}

		f.workspaceMints.Add(1)

		// BY THE APP, for its installation: a JWT, never the proof's token.
		jwt, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.PathValue("id") != "42" || !isJWT(jwt) || issuerOf(jwt) != "7" {
			f.t.Errorf("a workspace mint for installation %s was not authenticated by the App's JWT",
				r.PathValue("id"))
		}

		f.mu.Lock()
		f.asked = asked
		f.mintJWTs = append(f.mintJWTs, jwt)
		f.mu.Unlock()

		if f.mintedEmpty {
			w.WriteHeader(f.mintedStatus)

			return
		}

		if f.mintedRaw != "" && f.brokenAfter > 0 {
			w.Header().Set("Content-Length", strconv.Itoa(len(f.mintedRaw)+100))
			w.WriteHeader(f.mintedStatus)

			if _, err := w.Write([]byte(f.mintedRaw[:f.brokenAfter])); err != nil {
				f.t.Errorf("write the fake's broken answer: %v", err)
			}

			return
		}

		if f.mintedRaw != "" {
			for name, values := range f.mintedHeader {
				w.Header()[name] = values
			}

			w.WriteHeader(f.mintedStatus)

			if _, err := w.Write([]byte(f.mintedRaw)); err != nil {
				f.t.Errorf("write the fake's raw answer: %v", err)
			}

			return
		}

		ids, ok := asked["repository_ids"].([]any)
		if !ok || len(ids) != 1 {
			f.t.Errorf("a workspace mint asked for repository ids %v", asked["repository_ids"])

			return
		}

		id, ok := ids[0].(float64)
		if !ok {
			f.t.Errorf("a repository id is not a number: %v", ids[0])

			return
		}

		f.answer(w, http.StatusCreated, f.minted(int64(id)))
	})

	// EXACTLY A TOKEN THIS FAKE ISSUED, never a prefix of one.
	authorised := func(r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()

		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

		return ok && f.issued[bearer]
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
	mux.HandleFunc("GET /repositories/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if !authorised(r) {
			f.t.Errorf("the repository was read with something other than the proof's token")
		}

		if r.PathValue("id") != strconv.Itoa(fakeRepoID) {
			f.answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		f.mu.Lock()
		f.readBearers = append(f.readBearers, bearer)
		f.mu.Unlock()

		if f.refusedProof != "" && bearer == f.refusedProof {
			f.answer(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})

			return
		}

		f.answer(w, f.repoStatus, f.repo)
	})
	mux.HandleFunc("GET /users/{login}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if !authorised(r) {
			f.t.Errorf("a user was read with something other than the proof's token")
		}

		if r.PathValue("login") != "ada" {
			f.answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		f.answer(w, f.userStatus, f.user)
	})
	mux.HandleFunc("GET /user/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.reads.Add(1)

		if !authorised(r) {
			f.t.Errorf("a user was read by id with something other than the proof's token")
		}

		if r.PathValue("id") != strconv.Itoa(fakeUserID) {
			f.answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		f.answer(w, f.userStatus, f.user)
	})
	mux.HandleFunc("GET /repositories/{id}/collaborators/{login}/permission",
		func(w http.ResponseWriter, r *http.Request) {
			f.reads.Add(1)

			if !authorised(r) {
				f.t.Errorf("the permission was read with something other than the proof's token")
			}

			// BY THE REPOSITORY'S ID, so the permission is the proof's repository's.
			if r.PathValue("id") != strconv.Itoa(fakeRepoID) || r.PathValue("login") != "ada" {
				f.t.Errorf("the permission was asked of %s for %q, not repository %d for the login read by id",
					r.PathValue("id"), r.PathValue("login"), fakeRepoID)
			}

			f.answer(w, f.permStatus, f.perm)
		})
	mux.HandleFunc("DELETE /installation/token", func(w http.ResponseWriter, r *http.Request) {
		f.revocations.Add(1)

		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			f.t.Errorf("a revocation carried no bearer")
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		f.mu.Lock()
		f.revokedBearers = append(f.revokedBearers, bearer)
		f.mu.Unlock()

		if !strings.HasPrefix(bearer, mintedTok) {
			f.t.Errorf("a revocation was not authenticated by the token it ends")
		}

		if f.revokeHook != nil {
			w.WriteHeader(f.revokeHook(r, bearer))

			return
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
		{"read access", func(f *workspacesFake) { f.deny("read") }, ErrNoWriteAccess},
		{"no access", func(f *workspacesFake) { f.deny("none") }, ErrNoWriteAccess},
		{"maintain spelled as itself", func(f *workspacesFake) { f.deny("maintain") }, ErrNoWriteAccess},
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
		// scope says the grant is other than the one asked (ErrScopeMismatch), the
		// installation's configuration rather than a passing fault.
		scope bool
	}{
		{"two repositories", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": fakeRepoID, "full_name": "acme/widgets"},
				map[string]any{"id": 99, "full_name": "acme/other"}}
		}, true},
		{"another repository", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": 99, "full_name": "acme/widgets"}}
		}, true},
		{"no repository named", func(a map[string]any) { delete(a, "repositories") }, false},
		{"every repository", func(a map[string]any) { a["repository_selection"] = "all" }, true},
		{"no selection said", func(a map[string]any) { delete(a, "repository_selection") }, false},
		{"a selection echoing the token", func(a map[string]any) { a["repository_selection"] = mintedTok }, true},
		{"administration", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write", "administration": "write"}
		}, true},
		{"a permission named as the token", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "write", "pull_requests": "write", mintedTok: mintedTok}
		}, true},
		{"read where write was asked", func(a map[string]any) {
			a["permissions"] = map[string]any{"contents": "read", "pull_requests": "write"}
		}, true},
		{"a field of the wrong type", func(a map[string]any) { a["permissions"] = "everything" }, false},
		// A GRANT STATED IS JUDGED BEFORE ANYTHING LEFT OUT (#1001): every repository with
		// no list says it, and a repository with no id says nothing.
		{"every repository, its list left out", func(a map[string]any) {
			a["repository_selection"] = "all"
			delete(a, "repositories")
		}, true},
		{"no repository id", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"full_name": "acme/widgets"}}
		}, false},
		// AND BEFORE WHAT ELSE IS WRONG WITH THE ANSWER: an expiry left out says nothing of
		// the grant, and an empty list states a grant of no repository, not an answer that
		// left its list out.
		{"every repository, its expiry left out", func(a map[string]any) {
			a["repository_selection"] = "all"
			delete(a, "expires_at")
		}, true},
		{"an empty list of repositories", func(a map[string]any) { a["repositories"] = []any{} }, true},
		{"a token no guest could hand git", func(a map[string]any) { a["token"] = mintedTok + " and more" }, false},
		{"no repository name", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": fakeRepoID}}
		}, false},
		{"the repository renamed since the proof", func(a map[string]any) {
			a["repositories"] = []any{map[string]any{"id": fakeRepoID, "full_name": "acme/gadgets"}}
		}, false},
		{"a day's life", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		}, false},
		{"already expired", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		}, false},
		{"just past the hour and its skew", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(66 * time.Minute).UTC().Format(time.RFC3339)
		}, false},
		{"already past its renewal", func(a map[string]any) {
			a["expires_at"] = time.Now().Add(RepositoryTokenRenewal - time.Minute).UTC().Format(time.RFC3339)
		}, false},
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

			// THE OWNER'S ACCESS WAS JUST PROVED: a refused answer is could-not-tell.
			if !Undecided(err) || errors.Is(err, ErrNoWriteAccess) {
				t.Errorf("a refused answer reads as a verdict: %v", err)
			}

			if got := errors.Is(err, ErrScopeMismatch); got != tc.scope {
				t.Errorf("the refusal is a scope mismatch: %t, want %t: %v", got, tc.scope, err)
			}

			if n := f.revocations.Load(); n != 1 {
				t.Errorf("the refused token was revoked %d times, want once", n)
			}
		})
	}
}

// A 403 THAT CARRIES A TOKEN AND SAYS NOTHING ELSE IS STILL CLEANED UP (#1001): the
// token is revoked before the status is read, and the answer stays could-not-tell.
func TestAReasonless403CarryingATokenIsRevoked(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"token":"`+mintedTok+`"}`, http.StatusForbidden

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !Undecided(err) || errors.Is(err, ErrNoWriteAccess) {
		t.Errorf("a reasonless 403 carrying a token = %v, want could-not-tell", err)
	}

	if n := f.revocations.Load(); n != 1 {
		t.Errorf("the token a reasonless 403 carried was revoked %d times, want once", n)
	}

	if err != nil && strings.Contains(err.Error(), mintedTok) {
		t.Errorf("the refusal quotes the token: %v", err)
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

	w := f.tokens(t, OrganizationTarget("acme"))

	_, err := w.Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "could not be confirmed, so they may live out their hour") {
		t.Errorf("a refusal whose revocation failed: %v", err)
	}

	// AND IS HANDED BACK TO BE REVOKED AGAIN (#1001): a token refused for its grant may
	// reach more than was asked, so its caller asks again until GitHub confirms.
	left, ok := errors.AsType[*UnrevokedTokens](err)
	if !ok || len(left.Tokens) != 1 || left.Tokens[0].Bearer() != mintedTok ||
		!left.Tokens[0].ExpiresAt().After(time.Now().Add(time.Hour)) {
		t.Fatalf("the refusal handed back %v, want the one token, to its latest expiry", left)
	}

	if strings.Contains(err.Error(), mintedTok) || strings.Contains(fmt.Sprintf("%v %+v", left, left.Tokens), mintedTok) {
		t.Errorf("the token handed back renders itself: %v", err)
	}

	f.revokeStatus = http.StatusNoContent
	before := f.revocations.Load()

	if err := w.Revoke(t.Context(), left.Tokens[0]); err != nil || f.revocations.Load() != before+1 {
		t.Errorf("the token handed back was not revoked on a second ask: %v", err)
	}

	// CONFIRMED, NOTHING IS HANDED BACK.
	ok2 := newWorkspacesFake(t)
	ok2.minted = f.minted

	_, err = ok2.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if handed, ok := errors.AsType[*UnrevokedTokens](err); err == nil || ok {
		t.Errorf("a refusal whose revocation was confirmed handed back %v: %v", handed, err)
	}
}

// A LOGIN GITHUB KNEW A MOMENT AGO AND NOW DOES NOT, on the permission read after
// the user was read by id, is a rename or a repository leaving the installation
// between two reads: could-not-tell, never a verdict that the owner may not write.
func TestAPermissionReadThatLosesTheLoginIsUndecided(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.permStatus = http.StatusNotFound

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !Undecided(err) || errors.Is(err, ErrNoWriteAccess) {
		t.Errorf("Mint = %v, want could-not-tell", err)
	}

	if n := f.workspaceMints.Load(); n != 0 {
		t.Errorf("%d workspace tokens were asked for", n)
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

	f.deny("read")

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

	if said, left := w.revokeMinted(gone, http.StatusCreated, []string{tok.Bearer()}, true, tok.Repository); said != "GitHub confirmed it revoked" || len(left) != 0 {
		t.Errorf("a revocation on a cancelled context: %s", said)
	}

	if n := f.revocations.Load(); n != 1 {
		t.Errorf("the token was revoked %d times, want once", n)
	}
}

// A PROOF TOKEN GITHUB REFUSES IS MINTED AGAIN, and the read asked once more with
// the new one; one refused again is a refusal, after exactly two reads.
func TestARefusedProofTokenIsReplaced(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.refusedProof = proofTok + "1"

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets); err != nil {
		t.Fatalf("a proof whose first token GitHub refused: %v", err)
	}

	f.mu.Lock()
	read := append([]string(nil), f.readBearers...)
	f.mu.Unlock()

	if len(read) != 2 || read[0] != proofTok+"1" || read[1] != proofTok+"2" {
		t.Errorf("the reads carried %v, want the refused token and then its replacement", read)
	}

	// EVERY TOKEN REFUSED: two reads, and a refusal.
	persistent := newWorkspacesFake(t)
	persistent.repoStatus = http.StatusUnauthorized

	if _, err := persistent.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets); err == nil {
		t.Error("a proof every read of which GitHub refused succeeded")
	}

	if n := persistent.reads.Load(); n != 2 {
		t.Errorf("a read GitHub kept refusing was asked %d times, want twice", n)
	}
}

// A MINT'S ANSWER THAT BREAKS OFF IS REFUSED: a token in what arrived is revoked, and
// a 201 whose token never arrived is said to be beyond revoking.
func TestAMintAnswerThatBreaksOffIsRefused(t *testing.T) {
	t.Parallel()

	answer := `{"token":"` + mintedTok + `","expires_at":"2099-01-01T00:00:00Z","permissions":{}}`

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus, f.brokenAfter = answer, http.StatusCreated, len(answer)-10

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "GitHub confirmed it revoked") || f.revocations.Load() != 1 {
		t.Errorf("a mint broken off after its token: %v, %d revocations", err, f.revocations.Load())
	}

	// A PASSING FAULT, NOT THE INSTALLATION'S SCOPE: asked again at once.
	if errors.Is(err, ErrScopeMismatch) {
		t.Errorf("a mint broken off reads as a scope mismatch: %v", err)
	}

	before := newWorkspacesFake(t)
	before.mintedRaw, before.mintedStatus, before.brokenAfter = answer, http.StatusCreated, 5

	_, err = before.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "may live out its hour") || before.revocations.Load() != 0 {
		t.Errorf("a mint broken off before its token: %v, %d revocations", err, before.revocations.Load())
	}
}

// TWO TOKENS UNDER TWO SPELLINGS ARE NO ONE TOKEN: refused, and each revoked.
func TestAMintAnswerWithTwoTokensIsRefusedAndBothRevoked(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"token":"`+mintedTok+`","Token":"`+mintedTok+`-other"}`, http.StatusCreated

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || strings.Contains(err.Error(), mintedTok) {
		t.Fatalf("an answer with two tokens: %v", err)
	}

	f.mu.Lock()
	revoked := slices.Clone(f.revokedBearers)
	f.mu.Unlock()

	slices.Sort(revoked)

	if want := []string{mintedTok, mintedTok + "-other"}; !slices.Equal(revoked, want) {
		t.Errorf("revoked %d bearers, want each of the two exactly once", len(revoked))
	}
}

// A TOKEN WHOSE VALUE IS NO STRING DOES NOT HIDE THE ONE THAT IS: every value is
// consumed whole, so a nested token is never read as the answer's own.
func TestTokensOfReadsOnlyTheTopLevel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		want       []string
		complete   bool
	}{
		{"an object where a token was", `{"token":{"token":"nested"},"token":"real"}`, []string{"real"}, true},
		{"a list where a token was", `{"token":["nested"],"Token":"real"}`, []string{"real"}, true},
		{"one token twice", `{"token":"real","TOKEN":"real"}`, []string{"real"}, true},
		{"cut off after the first", `{"token":"real","token":"oth`, []string{"real"}, false},
		{"the request's JWT", `{"token":"the-jwt"}`, nil, true},
		{"a second document", `{"token":"real"}{"token":"other"}`, []string{"real", "other"}, true},
		{"a number past a float", `{"token":"real","n":1e400}1e400{"token":"other"}`, []string{"real", "other"},
			true},
		{"a list first", `[{"token":"nested"}]{"token":"real"}`, []string{"real"}, true},
		{"not JSON after the first", `{"token":"real"}<html>`, []string{"real"}, false},
	} {
		got, complete := tokensOf([]byte(tc.body), "the-jwt")
		if !slices.Equal(got, tc.want) || complete != tc.complete {
			t.Errorf("%s: %d tokens, read to the end %v; want %d, %v", tc.name, len(got), complete, len(tc.want),
				tc.complete)
		}
	}
}

// A FIELD NAMED TWICE IS TWO ANSWERS: whichever one the decoder kept, the grant is
// ambiguous, so the token is refused and revoked.
func TestAMintAnswerNamingAFieldTwiceIsRefused(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw = `{"token":"` + mintedTok + `","expires_at":"` +
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `",` +
		`"permissions":{"contents":"write","pull_requests":"write"},"repository_selection":"selected",` +
		`"repositories":[{"id":1,"full_name":"acme/a"},{"id":2,"full_name":"acme/b"}],` +
		`"Repositories":[{"id":` + strconv.Itoa(fakeRepoID) + `,"full_name":"acme/widgets"}]}`
	f.mintedStatus = http.StatusCreated

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "names one of its fields twice") {
		t.Fatalf("an answer naming its repositories twice: %v", err)
	}

	if n := f.revocations.Load(); n != 1 {
		t.Errorf("the token was revoked %d times, want once", n)
	}
}

// A 201 THAT ARRIVED WHOLE AND CARRIES NO TOKEN IS SAID TO BE BEYOND REVOKING, never
// that nothing was issued.
func TestAWhole201WithNoTokenIsSaidToLive(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"expires_at":"2099-01-01T00:00:00Z"}`, http.StatusCreated

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "may live out its hour") {
		t.Errorf("a whole 201 with no token: %v", err)
	}
}

// A THROTTLE GITHUB ANSWERS 403 FOR is could-not-tell, though its message is not shown.
func TestAThrottledMintIsUndecided(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		throttled  bool
	}{
		{"throttled", `{"message":"API rate limit exceeded for installation"}`, true},
		{"refused", `{"message":"Resource not accessible by integration"}`, false},
	} {
		f := newWorkspacesFake(t)
		f.mintedRaw, f.mintedStatus = tc.body, http.StatusForbidden

		_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)

		api, ok := errors.AsType[*APIError](err)
		if !ok || api.RateLimited != tc.throttled || Undecided(err) != tc.throttled ||
			strings.Contains(err.Error(), "rate limit exceeded") || strings.Contains(err.Error(), "accessible") {
			t.Errorf("%s: a 403 mint: %v", tc.name, err)
		}
	}
}

// A SUCCESS OR A REDIRECT THAT IS NOT A MINT says nothing of the owner, just proved.
func TestAMintAnsweredWithAnotherSuccessIsUndecided(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusFound} {
		f := newWorkspacesFake(t)
		f.mintedRaw, f.mintedStatus = `{}`, status

		_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
		if err == nil || !Undecided(err) {
			t.Errorf("a mint answered %d: %v, want could-not-tell", status, err)
		}
	}
}

// A ROLE AND A PUSH FLAG THAT DISAGREE, either way, are no answer: neither a grant
// nor a verdict that ends a workspace's access.
func TestARoleAndPushFlagThatDisagreeAreUndecided(t *testing.T) {
	t.Parallel()

	for role, push := range map[string]bool{"read": true, "write": false} {
		f := newWorkspacesFake(t)
		f.perm = map[string]any{"permission": role, "user": map[string]any{"id": fakeUserID,
			"permissions": map[string]any{"push": push}}}

		_, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets)
		if err == nil || !Undecided(err) || errors.Is(err, ErrNoWriteAccess) {
			t.Errorf("role %s with push %v: %v, want could-not-tell", role, push, err)
		}
	}
}

// A PROOF'S ANSWER THAT NAMES A FIELD TWICE is no answer, whichever the decoder kept.
func TestAProofAnswerNamingAFieldTwiceIsUndecided(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/permission") {
			if _, err := w.Write([]byte(`{"permission":"read","permiſſion":"write","user":{"id":` +
				strconv.Itoa(fakeUserID) + `}}`)); err != nil {
				t.Errorf("write the permission answer: %v", err)
			}

			return
		}

		f.handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	_, err := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()).
		ProveWriteAccess(t.Context(), adaOnWidgets)
	if err == nil || !Undecided(err) {
		t.Errorf("a permission named twice: %v, want could-not-tell", err)
	}
}

// AMBIGUOUS IS ANY OBJECT, AT ANY DEPTH, NAMING A FIELD TWICE AS encoding/json
// WOULD MATCH IT, or anything but one document.
func TestRepeatsAKey(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]bool{
		`{"repositories":[{"id":1}],"token":"x"}`:                 false,
		`{"repositories":[],"Repositories":[]}`:                   true,
		`{"repositories":[],"repoſitories":[]}`:                   true,
		`{"repositories":[{"id":1,"id":2}]}`:                      true,
		`{"permissions":{"contents":"admin","contents":"write"}}`: true,
		`{"a":1}{"a":1}`:      true,
		`{"a":1`:              true,
		`[{"a":1},{"a":1}]`:   false,
		`{"a":{"b":1},"b":1}`: false,
		// AN ORGANISATION'S PROPERTY NAMES ARE DATA: two that differ in case are two.
		`{"id":1,"custom_properties":{"Team":"a","team":"b"}}`:   false,
		`{"custom_properties":{"team":"a","team":"b"}}`:          true,
		`{"owner":{"id":1,"ID":2}}`:                              true,
		`{"user":{"permissions":{"push":true,"PUSH":false}}}`:    true,
		`{"repositories":[{"id":1,"Id":2}]}`:                     true,
		`{"repositories":[{"custom_properties":{"A":1,"a":2}}]}`: false,
	} {
		if got := repeatsAKey([]byte(body)); got != want {
			t.Errorf("repeatsAKey(%s) = %v, want %v", body, got, want)
		}
	}
}

// AN APP JWT IS NEVER A REPOSITORY TOKEN: an answer handing back one the proof sent
// earlier is refused, and the JWT is neither handed out nor sent to be revoked.
func TestAMintAnswerEchoingAnEarlierJWTIsRefused(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	// SIGNED A MINUTE APART, so the mint's own JWT is not the proof's.
	w.now = func() time.Time { return time.Now().Add(-time.Minute) }

	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)

		f.mu.Lock()
		a["token"] = f.proofJWTs[0]
		f.mu.Unlock()

		return a
	}

	tok, err := w.Mint(t.Context(), adaOnWidgets)
	if err == nil || tok.Bearer() != "" {
		t.Fatalf("an answer whose token is the proof's JWT: %v", err)
	}

	f.mu.Lock()
	jwt := f.proofJWTs[0]
	f.mu.Unlock()

	if strings.Contains(err.Error(), jwt) || f.revocations.Load() != 0 {
		t.Errorf("the JWT was quoted or sent to be revoked: %d revocations", f.revocations.Load())
	}

	// AND ANYWHERE ELSE IN AN ANSWER whose token is real: refused, the token revoked.
	elsewhere := newWorkspacesFake(t)
	we := elsewhere.tokens(t, OrganizationTarget("acme"))
	we.now = w.now

	base2 := elsewhere.minted
	elsewhere.minted = func(id int64) map[string]any {
		a := base2(id)

		elsewhere.mu.Lock()
		a["note"] = elsewhere.proofJWTs[0]
		elsewhere.mu.Unlock()

		return a
	}

	if _, err := we.Mint(t.Context(), adaOnWidgets); err == nil || !strings.Contains(err.Error(), "App's credentials") ||
		elsewhere.revocations.Load() != 1 {
		t.Errorf("an answer carrying the proof's JWT beside a real token: %v, %d revocations", err,
			elsewhere.revocations.Load())
	}
}

// A TOKEN WITH A JWT'S FORM IS NEVER HANDED OUT, though no history remembers it: a
// JWT another process or an earlier key signed is still the App's credential.
func TestAMintAnswerWhoseTokenIsAnyJWTIsRefused(t *testing.T) {
	t.Parallel()

	foreign := "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiI3In0.c2lnbmF0dXJl"

	f := newWorkspacesFake(t)
	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["token"] = foreign

		return a
	}

	tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || tok.Bearer() != "" || strings.Contains(err.Error(), foreign) || f.revocations.Load() != 0 {
		t.Errorf("an answer whose token is a JWT: %v, %d revocations", err, f.revocations.Load())
	}

	if !isJWT(foreign) || isJWT(mintedTok) || isJWT("a.b.c") {
		t.Error("isJWT does not tell a JWT's form")
	}
}

// THE PROOF'S OWN TOKEN IS NEVER A WORKSPACE'S: installation-wide, it is neither
// handed out nor revoked as though it were the mint's, padded with whitespace included,
// which an Authorization header sends trimmed.
func TestAMintAnswerEchoingTheProofTokenIsRefused(t *testing.T) {
	t.Parallel()

	for name, echoed := range map[string]string{
		"as it was sent":        proofTok + "1",
		"padded with a space":   proofTok + "1 ",
		"padded with a tab":     "\t" + proofTok + "1",
		"padded with a newline": proofTok + "1\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWorkspacesFake(t)
			base := f.minted
			f.minted = func(id int64) map[string]any {
				a := base(id)
				a["token"] = echoed

				return a
			}

			tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
			if err == nil || tok.Bearer() != "" || strings.Contains(err.Error(), proofTok) {
				t.Fatalf("an answer whose token is the proof's: %v", err)
			}

			if left, ok := errors.AsType[*UnrevokedTokens](err); ok && len(left.Tokens) != 0 {
				t.Errorf("the proof's token was handed back to be revoked later")
			}

			f.mu.Lock()
			revoked := slices.Clone(f.revokedBearers)
			f.mu.Unlock()

			if len(revoked) != 0 {
				t.Errorf("the proof's token was sent to be revoked")
			}
		})
	}
}

// A PROOF TOKEN ANSWERED PADDED IS STILL THE PROOF'S AS GITHUB ACCEPTS IT: a header sends it
// trimmed, so a mint answer echoing it unpadded is neither handed out nor sent to be
// revoked.
func TestAMintAnswerEchoingAPaddedProofTokenIsRefused(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.proofPad = " "

	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["token"] = proofTok + "1"

		return a
	}

	tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || tok.Bearer() != "" || strings.Contains(err.Error(), proofTok) {
		t.Fatalf("an answer whose token is the padded proof's, unpadded: %s, %v", tok, err)
	}

	f.mu.Lock()
	revoked := slices.Clone(f.revokedBearers)
	f.mu.Unlock()

	if len(revoked) != 0 {
		t.Errorf("the proof's token was sent to be revoked")
	}
}

// A PROOF TOKEN THE CACHE HAS SINCE REPLACED IS STILL THE PROOF'S: one GitHub
// refused and the proof replaced, echoed as a workspace's token, is neither handed
// out nor sent to be revoked.
func TestAMintAnswerEchoingAReplacedProofTokenIsRefused(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.refusedProof = proofTok + "1"

	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["token"] = proofTok + "1"

		return a
	}

	tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || tok.Bearer() != "" || strings.Contains(err.Error(), proofTok) {
		t.Fatalf("an answer whose token is the replaced proof token: %v", err)
	}

	f.mu.Lock()
	revoked := slices.Clone(f.revokedBearers)
	f.mu.Unlock()

	if len(revoked) != 0 {
		t.Errorf("the replaced proof token was sent to be revoked")
	}
}

// A 403 THAT SAYS NOTHING IS NO VERDICT, and one whose headers say it is a throttle
// is a throttle, whatever its message.
func TestA403ThatSaysNothingIsUndecided(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		body      string
		header    http.Header
		throttled bool
	}{
		{"no body", "", nil, false},
		{"an empty object", "{}", nil, false},
		{"a wait asked for", `{"message":"Resource not accessible by integration"}`,
			http.Header{"Retry-After": {"60"}}, true},
		{"a budget spent", `{"message":"Resource not accessible by integration"}`,
			http.Header{"X-Ratelimit-Remaining": {"0"}}, true},
	} {
		f := newWorkspacesFake(t)
		f.mintedRaw, f.mintedStatus, f.mintedHeader = tc.body, http.StatusForbidden, tc.header
		f.mintedEmpty = tc.body == ""

		_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
		if err == nil || !Undecided(err) {
			t.Errorf("%s: a 403: %v, want could-not-tell", tc.name, err)
		}

		if api, ok := errors.AsType[*APIError](err); tc.throttled && (!ok || !api.RateLimited) {
			t.Errorf("%s: a throttle's 403 is not marked a throttle: %v", tc.name, err)
		}
	}
}

// A BODY THAT BROKE OFF AFTER A WHOLE DOCUMENT WAS NOT READ TO ITS END: the
// refusal says a token in the rest may be alive, though the one found was revoked.
func TestAnAnswerBrokenOffAfterAWholeDocumentSaysSo(t *testing.T) {
	t.Parallel()

	doc := `{"token":"` + mintedTok + `"}`

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus, f.brokenAfter = doc, http.StatusCreated, len(doc)

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "could not be read to its end") ||
		f.revocations.Load() != 1 {
		t.Errorf("an answer broken off after a whole document: %v, %d revocations", err, f.revocations.Load())
	}
}

// A REFUSAL THAT ECHOES A CREDENTIAL OR SAYS TWO THINGS decides nothing: no verdict
// and no throttle is read from it.
func TestARefusedMintThatEchoesOrContradictsItselfIsUndecided(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))

	if _, err := w.ProveWriteAccess(t.Context(), adaOnWidgets); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	jwt := f.proofJWTs[0]
	f.mu.Unlock()

	for name, body := range map[string]string{
		"the proof's JWT":   `{"message":"` + jwt + `"}`,
		"the proof's token": `{"message":"` + proofTok + `1"}`,
		// THE REFUSAL LAST, which a decoder keeping the last would read as a verdict.
		"two messages": `{"message":"API rate limit exceeded","message":"Resource not accessible by integration"}`,
	} {
		f.mintedRaw, f.mintedStatus = body, http.StatusForbidden

		_, err := w.Mint(t.Context(), adaOnWidgets)
		if err == nil || !Undecided(err) || strings.Contains(err.Error(), jwt) ||
			strings.Contains(err.Error(), "accessible") {
			t.Errorf("%s: a 403: %v", name, err)
		}
	}
}

// A REPOSITORY WHOSE ORGANISATION NAMES TWO PROPERTIES THAT DIFFER IN CASE is proved
// like any other: the names are data, never fields billet decodes.
func TestARepositoryWithCaseVariantPropertiesIsProved(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.repo["custom_properties"] = map[string]any{"Team": "core", "team": "edge"}

	if _, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets); err != nil {
		t.Errorf("a repository with properties Team and team: %v", err)
	}
}

// A TOKEN OF GITHUB'S NEWER FORM, ghs_<app>_ and a JWT-shaped tail, is a repository
// token, minted and handed out, never mistaken for the App's JWT.
func TestATokenOfTheNewerFormIsMinted(t *testing.T) {
	t.Parallel()

	newer := "ghs_7_eyJhbGciOiJSUzI1NiJ9.eyJ4IjoxfQ.c2ln"
	if isJWT(newer) {
		t.Fatal("isJWT takes an installation token of the newer form for a JWT")
	}

	f := newWorkspacesFake(t)
	base := f.minted
	f.minted = func(id int64) map[string]any {
		a := base(id)
		a["token"] = newer

		return a
	}

	tok, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err != nil || tok.Bearer() != newer {
		t.Errorf("a mint answered with a token of the newer form: %v", err)
	}
}

// A THROTTLE'S HEADERS COUNT ONLY ON A STATUS A THROTTLE ANSWERS: a 404 that spent
// the last of a budget is still a 404.
func TestThrottleHeadersCountOnlyOnAThrottlesStatus(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"message":"Not Found"}`, http.StatusNotFound
	f.mintedHeader = http.Header{"X-Ratelimit-Remaining": {"0"}}

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if api, ok := errors.AsType[*APIError](err); !ok || api.RateLimited || api.Status != http.StatusNotFound {
		t.Errorf("a 404 that spent a budget's last unit: %v", err)
	}
}

// AN ERROR PAGE THAT IS NOT JSON KEEPS ITS STATUS: a 502 is GitHub's 502, could-not
// -tell as a 5xx is, not an answer said to carry a credential.
func TestANonJSONErrorPageKeepsItsStatus(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = "<html>Bad Gateway</html>", http.StatusBadGateway

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)

	api, ok := errors.AsType[*APIError](err)
	if !ok || api.Status != http.StatusBadGateway || !Undecided(err) || strings.Contains(err.Error(), "credential") {
		t.Errorf("a 502 page: %v", err)
	}
}

// A REMEMBERED CREDENTIAL IS FORGOTTEN ONCE GITHUB COULD NO LONGER ACCEPT IT, and
// only then.
func TestARememberedCredentialIsForgottenAtItsEnd(t *testing.T) {
	t.Parallel()

	s := newAppKeyTokens(http.DefaultClient, time.Second, "", 7, 42, testAppKey(), TokenScope{})
	s.remember("ended", time.Now().Add(-time.Second))
	s.remember("alive", time.Now().Add(time.Hour))
	s.remember("later", time.Now().Add(time.Hour))

	if got := s.sent(); !slices.Equal(got, []string{"alive", "later"}) {
		t.Errorf("remembered %d credentials, want the two still valid", len(got))
	}
}

// A REVOCATION GITHUB REFUSES QUOTES NOTHING OF ITS ANSWER, which could carry any
// credential, and still says whether it was a throttle.
func TestARefusedRevocationQuotesNothing(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		if _, err := w.Write([]byte(`{"message":"SECRET-LOOKING-TEXT"}`)); err != nil {
			t.Errorf("write the refusal: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	err := RevokeRepositoryToken(t.Context(), srv.URL, RepositoryToken{token: NewToken(mintedTok, time.Time{}, nil),
		Repository: "acme/widgets"})
	if err == nil || strings.Contains(err.Error(), "SECRET-LOOKING-TEXT") {
		t.Errorf("a refused revocation: %v", err)
	}

	if api, ok := errors.AsType[*APIError](err); !ok || api.Status != http.StatusForbidden || api.RateLimited {
		t.Errorf("a refused revocation's error is not GitHub's 403: %v", err)
	}
}

// A PROOF READ ANSWERED WITH A SUCCESS THAT IS NOT ITS ANSWER is could-not-tell.
func TestAProofReadAnsweredWithAnotherSuccessIsUndecided(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.repoStatus = http.StatusAccepted

	_, err := f.tokens(t, OrganizationTarget("acme")).ProveWriteAccess(t.Context(), adaOnWidgets)
	if err == nil || !Undecided(err) {
		t.Errorf("a repository read answered 202: %v, want could-not-tell", err)
	}
}

// A MINT'S JWT IS REMEMBERED FOR AS LONG AS IT IS VALID, past any count: a proof read
// that echoes the first of many is refused.
func TestAnEarlierMintsJWTEchoedByAProofReadIsRefused(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	w := f.tokens(t, OrganizationTarget("acme"))
	// A MINUTE AHEAD, so no mint's JWT is the proof token's, signed now.
	start := time.Now().Add(time.Minute)

	for i := range 20 {
		// EACH SIGNED A SECOND APART, so each mint's JWT is its own.
		w.now = func() time.Time { return start.Add(time.Duration(i) * time.Second) }

		if _, err := w.Mint(t.Context(), adaOnWidgets); err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
	}

	f.mu.Lock()
	first, distinct := f.mintJWTs[0], len(slices.Compact(slices.Sorted(slices.Values(f.mintJWTs))))
	f.repo["note"] = first
	f.mu.Unlock()

	if distinct != 20 {
		t.Fatalf("%d distinct mint JWTs, want 20", distinct)
	}

	if _, err := w.ProveWriteAccess(t.Context(), adaOnWidgets); err == nil || !Undecided(err) {
		t.Errorf("a proof read echoing the first mint's JWT: %v, want could-not-tell", err)
	}
}

// REVOCATIONS THAT STALL DO NOT HOLD THE REST: four that never answer leave a fifth
// its share of the deadline, and the refusal counts the four.
func TestStalledRevocationsLeaveTheRestTheirShare(t *testing.T) {
	t.Parallel()

	last := mintedTok + "-4"

	var raw strings.Builder

	raw.WriteString("{")

	for i := range 5 {
		if i > 0 {
			raw.WriteString(",")
		}

		// FIVE SPELLINGS OF ONE KEY, each a token of its own.
		fmt.Fprintf(&raw, `%q:"%s-%d"`, []string{"token", "Token", "TOKEN", "tOKEN", "toKEN"}[i], mintedTok, i)
	}

	raw.WriteString("}")

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = raw.String(), http.StatusCreated
	f.revokeHook = func(r *http.Request, bearer string) int {
		if bearer == last {
			return http.StatusNoContent
		}

		<-r.Context().Done()

		return http.StatusInternalServerError
	}

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "4 of its 5 tokens") {
		t.Errorf("four stalled revocations and a fifth: %v", err)
	}

	f.mu.Lock()
	revoked := slices.Clone(f.revokedBearers)
	f.mu.Unlock()

	if !slices.Contains(revoked, last) {
		t.Errorf("the fifth revocation was never asked")
	}
}

// ONE REVOCATION THAT STALLS DOES NOT LEAVE THE OTHERS UNASKED: the first holds its
// answer until the second has arrived, which only revocations run at once allow.
func TestAStalledRevocationDoesNotStarveTheOthers(t *testing.T) {
	t.Parallel()

	// A BARRIER OF TWO: each revocation is answered only once both have arrived, so
	// revocations run one at a time fail whichever goes first.
	var arrived sync.WaitGroup

	arrived.Add(2)

	both := make(chan struct{})

	go func() {
		arrived.Wait()
		close(both)
	}()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"token":"`+mintedTok+`","Token":"`+mintedTok+`-other"}`, http.StatusCreated
	f.revokeHook = func(r *http.Request, _ string) int {
		arrived.Done()

		select {
		case <-both:
			return http.StatusNoContent
		case <-time.After(5 * time.Second):
			return http.StatusInternalServerError
		case <-r.Context().Done():
			return http.StatusInternalServerError
		}
	}

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || !strings.Contains(err.Error(), "GitHub confirmed it revoked") {
		t.Errorf("two tokens, the first's revocation held until the second's: %v", err)
	}
}

// A SECOND DOCUMENT AFTER THE FIRST is scanned too, and its token revoked.
func TestAMintAnswerOfTwoDocumentsRevokesBoth(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw = `{"token":"` + mintedTok + `"}{"token":"` + mintedTok + `-other"}`
	f.mintedStatus = http.StatusCreated

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil {
		t.Fatal("an answer of two documents was accepted")
	}

	f.mu.Lock()
	revoked := slices.Clone(f.revokedBearers)
	f.mu.Unlock()

	slices.Sort(revoked)

	if want := []string{mintedTok, mintedTok + "-other"}; !slices.Equal(revoked, want) {
		t.Errorf("revoked %d bearers, want each of the two documents' tokens", len(revoked))
	}
}

// A REFUSED MINT QUOTES NOTHING OF ITS ANSWER, and still says whether GitHub could
// answer.
func TestARefusedMintQuotesNothing(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.mintedRaw, f.mintedStatus = `{"message":"SECRET-LOOKING-TEXT"}`, http.StatusServiceUnavailable

	_, err := f.tokens(t, OrganizationTarget("acme")).Mint(t.Context(), adaOnWidgets)
	if err == nil || strings.Contains(err.Error(), "SECRET-LOOKING-TEXT") || !Undecided(err) {
		t.Errorf("a 503 to a mint: %v", err)
	}
}
