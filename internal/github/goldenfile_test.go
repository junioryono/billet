package github

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const theCommit = "0123456789abcdef0123456789abcdef01234567"

// goldenRepo is a repository a golden is built from, on the workspaces fake: its refs and
// the files at its commit, answered only to the build token the fake minted.
type goldenRepo struct {
	f *workspacesFake

	mu sync.Mutex
	// refs maps a ref to the whole commit it names; shaAnswer, when set, is answered
	// instead of the commit.
	refs      map[string]string
	shaAnswer string
	// files maps a path to its bytes at theCommit; contentsStatus, when set, is answered
	// instead, and contentsRaw as the body.
	files          map[string]string
	contentsStatus int
	contentsRaw    string
	// accepts is every Accept a read of a commit carried; bearers every bearer a read did.
	accepts []string
	bearers []string
}

func newGoldenRepo(t *testing.T) (*goldenRepo, WorkspaceTokens) {
	t.Helper()

	f := newWorkspacesFake(t)
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok + "_build", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"contents": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	g := &goldenRepo{f: f, refs: map[string]string{"HEAD": theCommit, "main": theCommit},
		files: map[string]string{".billet/golden.yaml": "version: 1\n"}}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())

	read := func(r *http.Request) bool {
		g.mu.Lock()
		defer g.mu.Unlock()

		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		g.bearers = append(g.bearers, bearer)

		return bearer == mintedTok+"_build"
	}

	mux.HandleFunc("GET /repos/{owner}/{name}/commits/{ref}", func(w http.ResponseWriter, r *http.Request) {
		if !read(r) {
			t.Errorf("a commit was read with something other than the build token")
		}

		g.mu.Lock()
		g.accepts = append(g.accepts, r.Header.Get("Accept"))
		commit, ok := g.refs[r.PathValue("ref")]
		answer := g.shaAnswer
		g.mu.Unlock()

		if !ok {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if answer == "" {
			answer = commit
		}

		if _, err := w.Write([]byte(answer)); err != nil {
			t.Errorf("write the fake's commit: %v", err)
		}
	})

	mux.HandleFunc("GET /repos/{owner}/{name}/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if !read(r) {
			t.Errorf("a file was read with something other than the build token")
		}

		if r.URL.Query().Get("ref") != theCommit {
			t.Errorf("a file was read at %q, not the commit its ref resolved to", r.URL.Query().Get("ref"))
		}

		g.mu.Lock()
		status, raw := g.contentsStatus, g.contentsRaw
		body, ok := g.files[r.PathValue("path")]
		g.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)

			if _, err := w.Write([]byte(raw)); err != nil {
				t.Errorf("write the fake's answer: %v", err)
			}

			return
		}

		if !ok {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		enc := base64.StdEncoding.EncodeToString([]byte(body))
		if err := json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "content": enc,
			"size": len(body)}); err != nil {
			t.Errorf("write the fake's file: %v", err)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return g, NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

// A BUILD TOKEN IS THE REPOSITORY'S CONTENTS, READ, AND NOTHING ELSE (#518): one repository by
// its id, held to exactly that grant.
func TestABuildTokenReadsOneRepositorysContents(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)

	tok, err := w.MintBuildToken(t.Context(), "acme/widgets")
	if err != nil {
		t.Fatalf("MintBuildToken: %v", err)
	}

	if tok.Bearer() != mintedTok+"_build" || tok.RepositoryID != fakeRepoID {
		t.Errorf("the build token is %s", tok)
	}

	g.f.mu.Lock()
	asked := g.f.asked
	g.f.mu.Unlock()

	got, err := json.Marshal(asked)
	if err != nil {
		t.Fatal(err)
	}

	if want := fmt.Sprintf(`{"permissions":{"contents":"read"},"repository_ids":[%d]}`, fakeRepoID); string(got) != want {
		t.Errorf("the mint asked for %s, want %s", got, want)
	}
}

// A BUILD TOKEN ANSWERED WITH MORE THAN CONTENTS READ IS REVOKED AND REFUSED.
func TestABuildTokenGrantingMoreIsRefused(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)
	g.f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok + "_wide", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"contents": "write", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	if _, err := w.MintBuildToken(t.Context(), "acme/widgets"); !errors.Is(err, ErrScopeMismatch) {
		t.Fatalf("a build token granting write = %v, want ErrScopeMismatch", err)
	}

	g.f.mu.Lock()
	revoked := g.f.revokedBearers
	g.f.mu.Unlock()

	if len(revoked) != 1 || revoked[0] != mintedTok+"_wide" {
		t.Errorf("the wider token was revoked as %v", revoked)
	}
}

// A GOLDEN'S FILE IS READ AT THE WHOLE COMMIT ITS REF NAMES, with a build token minted for the
// read and revoked after it; the default branch when no ref is given.
func TestAGoldensFileIsReadAtItsRefsCommit(t *testing.T) {
	t.Parallel()

	for _, ref := range []string{"", "main"} {
		g, w := newGoldenRepo(t)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", ref, ".billet/golden.yaml")
		if err != nil {
			t.Fatalf("ReadGoldenFile at %q: %v", ref, err)
		}

		if got.Commit != theCommit || !got.Found || string(got.Raw) != "version: 1\n" {
			t.Errorf("at %q read %+v", ref, got)
		}

		g.mu.Lock()
		accepts, bearers := g.accepts, g.bearers
		g.mu.Unlock()

		if len(accepts) != 1 || accepts[0] != "application/vnd.github.sha" {
			t.Errorf("the ref was resolved asking for %v, want the sha media type", accepts)
		}

		g.f.mu.Lock()
		revoked := g.f.revokedBearers
		g.f.mu.Unlock()

		if len(bearers) != 2 || len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
			t.Errorf("the reads carried %v and revoked %v, want the build token, revoked once", bearers, revoked)
		}
	}
}

// A COMMIT THAT HOLDS NO FILE IS ANSWERED FOUND FALSE; A REF THE REPOSITORY LACKS IS
// ErrRefNotFound; AND ANYTHING GITHUB DOES NOT ANSWER PLAINLY IS COULD-NOT-TELL, never a file
// that is not there.
func TestAGoldensFileIsAbsentOnlyWhenGitHubSaysSo(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)
	g.files = map[string]string{}

	got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
	if err != nil || got.Found || got.Commit != theCommit {
		t.Errorf("a commit with no file read %+v, %v", got, err)
	}

	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "no-such-branch", ".billet/golden.yaml"); !errors.Is(err, ErrRefNotFound) {
		t.Errorf("a missing ref read %v, want ErrRefNotFound", err)
	}

	for name, set := range map[string]func(*goldenRepo){
		"a commit that is not one": func(g *goldenRepo) { g.shaAnswer = "not-a-sha" },
		"a server error":           func(g *goldenRepo) { g.contentsStatus, g.contentsRaw = 502, `{"message":"bad gateway"}` },
		"a directory":              func(g *goldenRepo) { g.contentsStatus, g.contentsRaw = 200, `[{"type":"file"}]` },
		"a size that is not the content's": func(g *goldenRepo) {
			g.contentsStatus, g.contentsRaw = 200, `{"type":"file","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":99}`
		},
		"a file past its bound": func(g *goldenRepo) {
			g.contentsStatus, g.contentsRaw = 200, `{"type":"file","encoding":"base64","content":"","size":70000}`
		},
	} {
		g, w := newGoldenRepo(t)
		set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err == nil || errors.Is(err, ErrRefNotFound) || got.Found {
			t.Errorf("%s: read %+v, %v, want could-not-tell", name, got, err)
		}
	}
}
