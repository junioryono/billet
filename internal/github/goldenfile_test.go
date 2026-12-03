package github

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const theCommit = "0123456789abcdef0123456789abcdef01234567"

// theDeclaration is longer than one line of GitHub's base64, which wraps at 60 columns.
const theDeclaration = "version: 1\ncompose:\n  project: widgets\n  files: [compose.yaml]\nservices: {}\n"

// goldenRepo is a repository a golden is built from, on the workspaces fake: its refs and
// the files at its commit, answered only to the build token the fake minted and only while
// GitHub would still honour it.
type goldenRepo struct {
	f *workspacesFake

	mu sync.Mutex
	// refs maps a ref as GitHub is asked for it (HEAD, refs/heads/x, refs/tags/x) to the
	// whole commit it names; one it lacks is answered 422, as GitHub answers. shaAnswer,
	// when set, is answered instead of the commit; commitsStatus and commitsRaw instead of
	// either.
	refs          map[string]string
	shaAnswer     string
	commitsStatus int
	commitsRaw    string
	// files maps a path to its bytes at theCommit; contentsStatus, when set, is answered
	// instead, and contentsRaw as the body.
	files          map[string]string
	contentsStatus int
	contentsRaw    string
	// accepts is every Accept a read of a commit carried; asked every ref a read of a commit
	// named; bearers every bearer a read did.
	accepts []string
	asked   []string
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

	g := &goldenRepo{f: f, refs: map[string]string{"HEAD": theCommit, "refs/heads/main": theCommit},
		files: map[string]string{".billet/golden.yaml": theDeclaration}}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())

	// read answers whether GitHub would honour the request's bearer: the build token, and
	// only until it is revoked.
	read := func(r *http.Request) bool {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		g.mu.Lock()
		g.bearers = append(g.bearers, bearer)
		g.mu.Unlock()

		g.f.mu.Lock()
		revoked := slices.Contains(g.f.revokedBearers, bearer)
		g.f.mu.Unlock()

		return bearer == mintedTok+"_build" && !revoked
	}

	answer := func(w http.ResponseWriter, status int, body string) {
		w.WriteHeader(status)

		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write the fake's answer: %v", err)
		}
	}

	mux.HandleFunc("GET /repos/{owner}/{name}/commits/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		if !read(r) {
			answer(w, http.StatusUnauthorized, `{"message":"Bad credentials"}`)

			return
		}

		g.mu.Lock()
		g.accepts = append(g.accepts, r.Header.Get("Accept"))
		g.asked = append(g.asked, r.PathValue("ref"))
		commit, ok := g.refs[r.PathValue("ref")]
		sha, status, raw := g.shaAnswer, g.commitsStatus, g.commitsRaw
		g.mu.Unlock()

		switch {
		case status != 0:
			answer(w, status, raw)
		case !ok:
			answer(w, http.StatusUnprocessableEntity, `{"message":"No commit found for SHA"}`)
		case sha != "":
			answer(w, http.StatusOK, sha)
		default:
			answer(w, http.StatusOK, commit)
		}
	})

	mux.HandleFunc("GET /repos/{owner}/{name}/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if !read(r) {
			answer(w, http.StatusUnauthorized, `{"message":"Bad credentials"}`)

			return
		}

		if r.URL.Query().Get("ref") != theCommit {
			t.Errorf("a file was read at %q, not the commit its ref resolved to", r.URL.Query().Get("ref"))
		}

		g.mu.Lock()
		status, raw := g.contentsStatus, g.contentsRaw
		body, ok := g.files[r.PathValue("path")]
		g.mu.Unlock()

		switch {
		case status != 0:
			answer(w, status, raw)
		case !ok:
			answer(w, http.StatusNotFound, `{"message":"Not Found"}`)
		default:
			doc, err := json.Marshal(map[string]any{"type": "file", "path": r.PathValue("path"),
				"encoding": "base64", "content": wrapped(base64.StdEncoding.EncodeToString([]byte(body))),
				"size": len(body)})
			if err != nil {
				t.Fatal(err)
			}

			answer(w, http.StatusOK, string(doc))
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return g, NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

// wrapped is base64 as GitHub's contents API answers it: a line break every 60 columns.
func wrapped(enc string) string {
	var b strings.Builder

	for len(enc) > 60 {
		b.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}

	b.WriteString(enc + "\n")

	return b.String()
}

func (g *goldenRepo) revoked() []string {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()

	return slices.Clone(g.f.revokedBearers)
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

	if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_wide" {
		t.Errorf("the wider token was revoked as %v", revoked)
	}
}

// A GOLDEN'S FILE IS READ AT THE WHOLE COMMIT ITS REF NAMES, with a build token minted for the
// read and revoked after it: the default branch when no ref is given, else the branch of that
// name, else the tag.
func TestAGoldensFileIsReadAtItsRefsCommit(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		ref   string
		refs  map[string]string
		asked []string
	}{
		{"", map[string]string{"HEAD": theCommit}, []string{"HEAD"}},
		{"main", map[string]string{"refs/heads/main": theCommit}, []string{"refs/heads/main"}},
		{"feature/x", map[string]string{"refs/heads/feature/x": theCommit}, []string{"refs/heads/feature/x"}},
		{"v1", map[string]string{"refs/tags/v1": theCommit}, []string{"refs/heads/v1", "refs/tags/v1"}},
	} {
		g, w := newGoldenRepo(t)
		g.refs = c.refs

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", c.ref, ".billet/golden.yaml")
		if err != nil {
			t.Fatalf("ReadGoldenFile at %q: %v", c.ref, err)
		}

		if got.Commit != theCommit || !got.Found || string(got.Raw) != theDeclaration {
			t.Errorf("at %q read %+v", c.ref, got)
		}

		g.mu.Lock()
		accepts, asked, bearers := g.accepts, g.asked, g.bearers
		g.mu.Unlock()

		if !slices.Equal(asked, c.asked) {
			t.Errorf("at %q GitHub was asked for %v, want %v", c.ref, asked, c.asked)
		}

		for _, a := range accepts {
			if a != "application/vnd.github.sha" {
				t.Errorf("at %q the ref was resolved asking for %q, want the sha media type", c.ref, a)
			}
		}

		if revoked := g.revoked(); len(bearers) != len(c.asked)+1 || len(revoked) != 1 ||
			revoked[0] != mintedTok+"_build" {
			t.Errorf("at %q the reads carried %v and revoked %v, want the build token, revoked once", c.ref, bearers,
				revoked)
		}
	}
}

// A REF A GOLDEN IS NOT BUILT FROM IS REFUSED BEFORE ANY TOKEN IS MINTED: a commit, which
// GitHub serves from any fork in the network; a ref named whole, such as a pull request's
// head; anything git would not take; and a path that is not one file's.
func TestOnlyABranchOrATagIsRead(t *testing.T) {
	t.Parallel()

	for _, ref := range []string{theCommit, strings.ToUpper(theCommit), "refs/pull/1/head", "refs/heads/main",
		"main~1", "HEAD^", "-x", "a..b"} {
		g, w := newGoldenRepo(t)

		if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", ref, ".billet/golden.yaml"); !errors.Is(err, ErrRefRefused) {
			t.Errorf("the ref %q read %v, want ErrRefRefused", ref, err)
		}

		g.mu.Lock()
		bearers := g.bearers
		g.mu.Unlock()

		if g.f.workspaceMints.Load() != 0 || len(bearers) != 0 {
			t.Errorf("the ref %q minted %d tokens and made %d reads, want none", ref, g.f.workspaceMints.Load(), len(bearers))
		}
	}

	for _, path := range []string{"", "/x", "x/", "a//b", "./x", "a/../b", ".."} {
		g, w := newGoldenRepo(t)

		if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", path); err == nil || g.f.workspaceMints.Load() != 0 {
			t.Errorf("the path %q read %v and minted %d, want a refusal before any mint", path, err, g.f.workspaceMints.Load())
		}
	}
}

// A COMMIT THAT HOLDS NO FILE IS ANSWERED FOUND FALSE; A BRANCH OR TAG THE REPOSITORY LACKS
// (422, measured) IS ErrRefNotFound; AND ANYTHING GITHUB DOES NOT ANSWER PLAINLY IS
// COULD-NOT-TELL, never a file that is not there. The token is revoked whatever the answer.
func TestAGoldensFileIsAbsentOnlyWhenGitHubSaysSo(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)
	g.files = map[string]string{}

	got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
	if err != nil || got.Found || got.Commit != theCommit {
		t.Errorf("a commit with no file read %+v, %v", got, err)
	}

	g, w = newGoldenRepo(t)
	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "no-such-branch", ".billet/golden.yaml"); !errors.Is(err, ErrRefNotFound) {
		t.Errorf("a missing ref read %v, want ErrRefNotFound", err)
	}

	if revoked := g.revoked(); len(revoked) != 1 {
		t.Errorf("a missing ref revoked %v, want the build token", revoked)
	}

	malformed := func(content string) func(*goldenRepo) {
		return func(g *goldenRepo) { g.contentsStatus, g.contentsRaw = http.StatusOK, content }
	}

	big := strings.Repeat("a", maxGoldenFile+1)

	for name, c := range map[string]struct {
		set    func(*goldenRepo)
		status int // the status error expected, or 0 for errNoAnswer
	}{
		"a commit that is not one":         {set: func(g *goldenRepo) { g.shaAnswer = "not-a-sha" }},
		"a commit with a newline":          {set: func(g *goldenRepo) { g.shaAnswer = theCommit + "\n" }},
		"a repository the token lost":      {set: func(g *goldenRepo) { g.commitsStatus, g.commitsRaw = 404, `{"message":"Not Found"}` }, status: 404},
		"a server error resolving":         {set: func(g *goldenRepo) { g.commitsStatus, g.commitsRaw = 502, `{"message":"bad gateway"}` }, status: 502},
		"a server error reading":           {set: func(g *goldenRepo) { g.contentsStatus, g.contentsRaw = 502, `{"message":"bad gateway"}` }, status: 502},
		"a directory":                      {set: malformed(`[{"type":"file"}]`)},
		"a link":                           {set: malformed(`{"type":"symlink","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"another path's file":              {set: malformed(`{"type":"file","path":"elsewhere.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"an encoding that is not base64":   {set: malformed(`{"type":"file","path":".billet/golden.yaml","encoding":"none","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"a size that is not the content's": {set: malformed(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":99}`)},
		"a file past its bound": {set: malformed(fmt.Sprintf(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":%q,"size":%d}`,
			base64.StdEncoding.EncodeToString([]byte(big)), len(big)))},
		"a field named twice": {set: malformed(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","content":"dmVyc2lvbjogMgo=","size":11}`)},
	} {
		g, w := newGoldenRepo(t)
		c.set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err == nil || errors.Is(err, ErrRefNotFound) || got.Found {
			t.Errorf("%s: read %+v, %v, want could-not-tell", name, got, err)

			continue
		}

		var apiErr *APIError
		if c.status == 0 && !errors.Is(err, errNoAnswer) {
			t.Errorf("%s: read %v, want errNoAnswer", name, err)
		} else if c.status != 0 && (!errors.As(err, &apiErr) || apiErr.Status != c.status) {
			t.Errorf("%s: read %v, want GitHub's %d", name, err, c.status)
		}

		if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
			t.Errorf("%s: revoked %v, want the build token", name, revoked)
		}
	}
}

// AN ANSWER THAT CARRIES THE BUILD TOKEN IS NOT READ, AND NOTHING IT SAID REACHES AN ERROR.
func TestAGoldenReadNeverQuotesItsToken(t *testing.T) {
	t.Parallel()

	tok := mintedTok + "_build"

	for name, set := range map[string]func(*goldenRepo){
		"a refusal resolving": func(g *goldenRepo) {
			g.commitsStatus, g.commitsRaw = 403, `{"message":"you sent `+tok+`"}`
		},
		"a refusal reading": func(g *goldenRepo) {
			g.contentsStatus, g.contentsRaw = 403, `{"message":"you sent `+tok+`"}`
		},
		"a file that echoes it": func(g *goldenRepo) {
			g.contentsStatus, g.contentsRaw = 200, `{"type":"file","path":".billet/golden.yaml","encoding":"base64",`+
				`"content":"dmVyc2lvbjogMQo=","size":11,"note":"`+tok+`"}`
		},
	} {
		g, w := newGoldenRepo(t)
		set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err == nil || got.Found {
			t.Errorf("%s: read %+v, %v, want a refusal", name, got, err)

			continue
		}

		if strings.Contains(err.Error(), tok) {
			t.Errorf("%s: the error quotes the build token: %v", name, err)
		}

		if !errors.Is(err, errNoAnswer) {
			t.Errorf("%s: read %v, want errNoAnswer", name, err)
		}
	}
}
