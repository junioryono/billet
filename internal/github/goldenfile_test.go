package github

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

const (
	theCommit = "0123456789abcdef0123456789abcdef01234567"
	aTag      = "fedcba9876543210fedcba9876543210fedcba98"
	another   = "1111111111111111111111111111111111111111"
)

// theDeclaration is longer than one line of GitHub's base64, which wraps at 60 columns.
const theDeclaration = "version: 1\ncompose:\n  project: widgets\n  files: [compose.yaml]\nservices: {}\n"

// treeOf names a fake directory's tree as git would, by a SHA-1 of something its own: a
// name, which nothing is secured by.
func treeOf(dir string) string {
	sum := sha1.Sum([]byte("tree:" + dir))

	return hex.EncodeToString(sum[:])
}

// goldenRepo is a repository a golden is built from, on the workspaces fake, read only by
// its id: its refs, its tags, its trees and the files at its commit, answered only to the
// build token the fake minted and only while GitHub would still honour it.
type goldenRepo struct {
	f *workspacesFake

	mu sync.Mutex
	// head is what HEAD resolves to; headAnswer, when set, is answered instead.
	head       string
	headAnswer string
	// refs maps a whole ref name to what it names; tags an annotated tag to its commit.
	refs map[string]gitObject
	tags map[string]string
	// files maps a path to its bytes at theCommit; links paths that are links.
	files map[string]string
	links map[string]bool
	// status, when set for a route (head, refs:<name>, tags, trees, contents), is answered
	// for it with raw as its body; link is the Link header of an answer of refs.
	status map[string]int
	raw    map[string]string
	link   string
	// echoJWT answers the contents read with the last JWT a mint carried; onContents, when
	// set, runs as the contents are read.
	echoJWT    bool
	onContents func()
	// noSize lists every file without its size; submodules are paths listed as submodules;
	// tagSHA, when set, is the sha every tag is answered as.
	noSize     bool
	submodules map[string]bool
	tagSHA     string
	// twice is a name every tree lists twice; executables are files listed executable;
	// tagKind, when set, is the kind every tag names ("-" for none).
	twice string
	// rootTree, when set, is answered for the commit's own tree alone.
	rootTree    string
	executables map[string]bool
	tagKind     string
	// truncated answers every tree truncated; treeSHA, when set, is the sha every tree is
	// answered as; nested answers every tag as a tag of a tag.
	truncated bool
	treeSHA   string
	nested    bool
	// routes is every route a read asked, in order; bearers every bearer a read carried.
	routes  []string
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

	g := &goldenRepo{f: f, head: theCommit,
		refs:  map[string]gitObject{"refs/heads/main": {SHA: theCommit, Type: "commit"}},
		tags:  map[string]string{},
		files: map[string]string{".billet/golden.yaml": theDeclaration},
		links: map[string]bool{}, submodules: map[string]bool{}, executables: map[string]bool{},
		status: map[string]int{}, raw: map[string]string{}}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())

	answer := func(w http.ResponseWriter, status int, body string) {
		w.WriteHeader(status)

		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write the fake's answer: %v", err)
		}
	}

	asJSON := func(w http.ResponseWriter, v any) {
		body, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
		}

		answer(w, http.StatusOK, string(body))
	}

	// read answers whether GitHub would honour the request's bearer, the build token and only
	// until it is revoked, and answers for it otherwise; and answers a route's set status.
	read := func(w http.ResponseWriter, r *http.Request, route string) bool {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		if r.PathValue("id") != fmt.Sprint(fakeRepoID) {
			t.Errorf("a read named repository %s, not the token's %d", r.PathValue("id"), fakeRepoID)
		}

		g.f.mu.Lock()
		revoked := slices.Contains(g.f.revokedBearers, bearer)
		g.f.mu.Unlock()

		g.mu.Lock()
		g.bearers = append(g.bearers, bearer)
		g.routes = append(g.routes, route)
		status, raw := g.status[route], g.raw[route]
		g.mu.Unlock()

		switch {
		case bearer != mintedTok+"_build" || revoked:
			answer(w, http.StatusUnauthorized, `{"message":"Bad credentials"}`)
		case status != 0:
			answer(w, status, raw)
		default:
			return true
		}

		return false
	}

	mux.HandleFunc("GET /repositories/{id}/commits/HEAD", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/vnd.github.sha" {
			t.Errorf("HEAD was resolved asking for %q, want the sha media type", r.Header.Get("Accept"))
		}

		if !read(w, r, "head") {
			return
		}

		g.mu.Lock()
		body := g.head
		if g.headAnswer != "" {
			body = g.headAnswer
		}
		g.mu.Unlock()

		answer(w, http.StatusOK, body)
	})

	mux.HandleFunc("GET /repositories/{id}/git/matching-refs/{name...}", func(w http.ResponseWriter, r *http.Request) {
		if !read(w, r, "refs:"+r.PathValue("name")) {
			return
		}

		g.mu.Lock()
		defer g.mu.Unlock()

		if g.link != "" {
			w.Header().Set("Link", g.link)
		}

		list := []map[string]any{}

		for ref, obj := range g.refs {
			if strings.HasPrefix(ref, "refs/"+r.PathValue("name")) {
				list = append(list, map[string]any{"ref": ref, "object": obj})
			}
		}

		sort.Slice(list, func(i, j int) bool { return fmt.Sprint(list[i]["ref"]) < fmt.Sprint(list[j]["ref"]) })
		asJSON(w, list)
	})

	mux.HandleFunc("GET /repositories/{id}/git/tags/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if !read(w, r, "tags") {
			return
		}

		g.mu.Lock()
		commit, ok := g.tags[r.PathValue("sha")]
		g.mu.Unlock()

		if !ok {
			answer(w, http.StatusNotFound, `{"message":"Not Found"}`)

			return
		}

		g.mu.Lock()
		kind := "commit"
		if g.nested {
			kind = "tag"
		}

		switch g.tagKind {
		case "":
		case "-":
			kind = ""
		default:
			kind = g.tagKind
		}
		g.mu.Unlock()

		g.mu.Lock()
		sha := r.PathValue("sha")
		if g.tagSHA != "" {
			sha = g.tagSHA
		}
		g.mu.Unlock()

		asJSON(w, map[string]any{"sha": sha, "object": gitObject{SHA: commit, Type: kind}})
	})

	mux.HandleFunc("GET /repositories/{id}/git/trees/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if !read(w, r, "trees") {
			return
		}

		g.mu.Lock()
		defer g.mu.Unlock()

		if g.rootTree != "" && r.PathValue("sha") == theCommit {
			answer(w, http.StatusOK, g.rootTree)

			return
		}

		dir, known := "", r.PathValue("sha") == theCommit

		for p := range g.files {
			for d := path.Dir(p); d != "."; d = path.Dir(d) {
				// AS A HOST MIGHT, a name in either case: only the reader's own rule refuses one.
				if strings.EqualFold(treeOf(d), r.PathValue("sha")) {
					dir, known = d, true
				}
			}
		}

		if !known {
			answer(w, http.StatusNotFound, `{"message":"Not Found"}`)

			return
		}

		entries := map[string]treeEntry{}

		for p := range g.files {
			rel := p
			if dir != "" {
				var ok bool
				if rel, ok = strings.CutPrefix(p, dir+"/"); !ok {
					continue
				}
			}

			name, _, sub := strings.Cut(rel, "/")
			full := strings.TrimPrefix(dir+"/"+name, "/")

			size := int64(len(g.fileOfLocked(p)))
			blob := blobName([]byte(g.fileOfLocked(p)))
			sized := &size

			if g.noSize {
				sized = nil
			}

			switch {
			case g.submodules[full]:
				entries[name] = treeEntry{Path: name, Mode: "160000", Type: "commit", SHA: another}
			case g.links[full]:
				entries[name] = treeEntry{Path: name, Mode: "120000", Type: "blob", SHA: treeOf(full), Size: &size}
			case sub:
				entries[name] = treeEntry{Path: name, Mode: "040000", Type: "tree", SHA: treeOf(full)}
			case g.executables[full]:
				entries[name] = treeEntry{Path: name, Mode: "100755", Type: "blob", SHA: blob, Size: sized}
			default:
				entries[name] = treeEntry{Path: name, Mode: "100644", Type: "blob", SHA: blob, Size: sized}
			}
		}

		list := []treeEntry{}
		for _, e := range entries {
			list = append(list, e)

			if e.Path == g.twice {
				list = append(list, e)
			}
		}

		sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
		sha := r.PathValue("sha")
		if g.treeSHA != "" {
			sha = g.treeSHA
		}

		asJSON(w, map[string]any{"sha": sha, "tree": list, "truncated": g.truncated})
	})

	mux.HandleFunc("GET /repositories/{id}/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if !read(w, r, "contents") {
			return
		}

		g.mu.Lock()
		echo, on := g.echoJWT, g.onContents
		g.mu.Unlock()

		if on != nil {
			on()
		}

		if echo {
			g.f.mu.Lock()
			jwt := g.f.mintJWTs[len(g.f.mintJWTs)-1]
			g.f.mu.Unlock()

			answer(w, http.StatusOK, wholeFile(`,"note":"`+jwt+`"`))

			return
		}

		if r.URL.Query().Get("ref") != theCommit {
			t.Errorf("a file was read at %q, not the commit its ref resolved to", r.URL.Query().Get("ref"))
		}

		g.mu.Lock()
		_, ok := g.files[r.PathValue("path")]
		g.mu.Unlock()

		body := g.fileOf(r.PathValue("path"))

		if !ok {
			answer(w, http.StatusNotFound, `{"message":"Not Found"}`)

			return
		}

		asJSON(w, map[string]any{"type": "file", "path": r.PathValue("path"), "sha": blobName([]byte(body)), "encoding": "base64",
			"content": wrapped(base64.StdEncoding.EncodeToString([]byte(body))), "size": len(body)})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return g, NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

// fileOfLocked is fileOf for a caller holding g.mu.
func (g *goldenRepo) fileOfLocked(p string) string { return g.fileOf(p) }

// fileOf is path's bytes, with {JWT} the last JWT a mint carried.
func (g *goldenRepo) fileOf(p string) string {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()

	jwt := ""
	if n := len(g.f.mintJWTs); n > 0 {
		jwt = g.f.mintJWTs[n-1]
	}

	return strings.ReplaceAll(g.files[p], "{JWT}", jwt)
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

func (g *goldenRepo) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.routes)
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

// A GOLDEN'S FILE IS READ AT THE WHOLE COMMIT ITS REF NAMES, by the repository's id, with a
// build token minted for the read and revoked after it: the default branch when no ref is
// given, else the branch or the tag of exactly that name, a tag peeled to its commit.
func TestAGoldensFileIsReadAtItsRefsCommit(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		ref  string
		refs map[string]gitObject
	}{
		{"", nil},
		{"main", map[string]gitObject{"refs/heads/main": {theCommit, "commit"}, "refs/heads/main-x": {another, "commit"}}},
		{"feature/x", map[string]gitObject{"refs/heads/feature/x": {theCommit, "commit"}}},
		{"v1", map[string]gitObject{"refs/tags/v1": {theCommit, "commit"}, "refs/tags/v10": {another, "commit"}}},
		{"v2", map[string]gitObject{"refs/tags/v2": {aTag, "tag"}}},
		{"same", map[string]gitObject{"refs/heads/same": {theCommit, "commit"}, "refs/tags/same": {aTag, "tag"}}},
	} {
		g, w := newGoldenRepo(t)
		g.refs, g.tags = c.refs, map[string]string{aTag: theCommit}

		if c.ref != "" {
			g.head = another
		}

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", c.ref, ".billet/golden.yaml")
		if err != nil {
			t.Fatalf("ReadGoldenFile at %q: %v", c.ref, err)
		}

		if got.Commit != theCommit || !got.Found || string(got.Raw) != theDeclaration ||
			got.RepositoryID != fakeRepoID || got.Repository != "acme/widgets" {
			t.Errorf("at %q read %+v", c.ref, got)
		}

		if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
			t.Errorf("at %q revoked %v, want the build token once", c.ref, revoked)
		}

		g.mu.Lock()
		bearers := g.bearers
		g.mu.Unlock()

		for _, b := range bearers {
			if b != mintedTok+"_build" {
				t.Errorf("at %q a read carried %q", c.ref, b)
			}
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

		if g.f.workspaceMints.Load() != 0 || len(g.asked()) != 0 {
			t.Errorf("the ref %q minted %d tokens and read %v, want none", ref, g.f.workspaceMints.Load(), g.asked())
		}
	}

	for _, p := range []string{"", "/x", "x/", "a//b", "./x", "a/../b", ".."} {
		g, w := newGoldenRepo(t)

		if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", p); err == nil || g.f.workspaceMints.Load() != 0 {
			t.Errorf("the path %q read %v and minted %d, want a refusal before any mint", p, err, g.f.workspaceMints.Load())
		}
	}

	// A NAME THAT IS A BRANCH AND A TAG AT TWO COMMITS is refused, whichever was meant.
	g, w := newGoldenRepo(t)
	g.refs = map[string]gitObject{"refs/heads/v1": {another, "commit"}, "refs/tags/v1": {theCommit, "commit"}}

	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "v1", ".billet/golden.yaml"); !errors.Is(err, ErrRefRefused) ||
		!strings.Contains(err.Error(), "both a branch and a tag") {
		t.Errorf("a branch shadowing a tag read %v, want ErrRefRefused", err)
	}
}

// A BRANCH OR TAG THE REPOSITORY LACKS IS ErrRefNotFound ONLY ON GITHUB'S LIST OF ITS REFS
// HOLDING NONE OF THAT NAME, and a file is absent only on its commit's trees proving it.
func TestAGoldensFileIsAbsentOnlyWhenItsTreesSaySo(t *testing.T) {
	t.Parallel()

	for name, files := range map[string]map[string]string{
		"no .billet":            {"README.md": "x"},
		"no file in .billet":    {".billet/other.yaml": "x"},
		"an empty repository":   {},
		"a .billet elsewhere":   {"a/.billet/golden.yaml": "x"},
		"a file named the same": {"golden.yaml": "x"},
	} {
		g, w := newGoldenRepo(t)
		g.files = files

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err != nil || got.Found || got.Commit != theCommit || got.RepositoryID != fakeRepoID {
			t.Errorf("%s: read %+v, %v, want proved absent", name, got, err)
		}

		if asked := g.asked(); !slices.Contains(asked, "trees") {
			t.Errorf("%s: absence was answered without a tree read: %v", name, asked)
		}
	}

	// A CLONE HOLDS NOTHING UNDER A REGULAR FILE: .billet a file proves the path absent.
	g, w := newGoldenRepo(t)
	g.files = map[string]string{".billet": "x"}

	if got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml"); err != nil || got.Found {
		t.Errorf("a .billet that is a file read %+v, %v, want proved absent", got, err)
	}

	g, w = newGoldenRepo(t)
	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "no-such-branch", ".billet/golden.yaml"); !errors.Is(err, ErrRefNotFound) {
		t.Errorf("a missing ref read %v, want ErrRefNotFound", err)
	}

	if asked := g.asked(); !slices.Equal(asked, []string{"refs:heads/no-such-branch", "refs:tags/no-such-branch"}) {
		t.Errorf("a missing ref asked %v, want both lists of refs", asked)
	}

	if revoked := g.revoked(); len(revoked) != 1 {
		t.Errorf("a missing ref revoked %v, want the build token", revoked)
	}
}

// ANYTHING GITHUB DOES NOT ANSWER PLAINLY IS COULD-NOT-TELL (Undecided), never an absent file
// or a missing ref, and the token is revoked whatever the answer.
func TestAGoldenReadThatCannotTellSaysSo(t *testing.T) {
	t.Parallel()

	contents := func(raw string) func(*goldenRepo) {
		return func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "version: 1\n"

			if strings.HasPrefix(raw, "{") && !strings.Contains(raw, `"sha"`) {
				raw = `{"sha":"` + blobName([]byte("version: 1\n")) + `",` + raw[1:]
			}

			g.status["contents"], g.raw["contents"] = http.StatusOK, raw
		}
	}
	trees := func(raw string) func(*goldenRepo) {
		return func(g *goldenRepo) { g.rootTree = raw }
	}
	route := func(r string, status int) func(*goldenRepo) {
		return func(g *goldenRepo) { g.status[r], g.raw[r] = status, `{"message":"no"}` }
	}
	refs := func(raw string) func(*goldenRepo) {
		return func(g *goldenRepo) { g.status["refs:heads/main"], g.raw["refs:heads/main"] = http.StatusOK, raw }
	}

	twice := `[{"ref":"refs/heads/main","object":{"sha":"` + theCommit + `","type":"commit"}},` +
		`{"ref":"refs/heads/main","object":{"sha":"` + another + `","type":"commit"}}]`

	// AN ANSWER REFUSED FOR ITSELF, not for something after it: what these cases asked, whole.
	askedOnly := map[string][]string{
		"HEAD with a newline":   {"head"},
		"HEAD of forty letters": {"head"},
		"a ref naming no sha":   {"refs:heads/main"},
	}

	for name, c := range map[string]struct {
		ref string
		set func(*goldenRepo)
	}{
		"HEAD that is no commit":        {"", func(g *goldenRepo) { g.headAnswer = "not-a-sha" }},
		"HEAD with a newline":           {"", func(g *goldenRepo) { g.headAnswer = theCommit + "\n" }},
		"HEAD of forty letters":         {"", func(g *goldenRepo) { g.headAnswer = strings.Repeat("g", 40) }},
		"a tree answered for another":   {"main", func(g *goldenRepo) { g.files = map[string]string{}; g.treeSHA = another }},
		"HEAD lost":                     {"", route("head", 404)},
		"refs lost":                     {"main", route("refs:heads/main", 404)},
		"refs refused":                  {"main", route("refs:heads/main", 422)},
		"refs failing":                  {"main", route("refs:heads/main", 502)},
		"tags lost":                     {"main", route("refs:tags/main", 404)},
		"refs in pages":                 {"main", func(g *goldenRepo) { g.link = `<https://x/?page=2>; rel="next"` }},
		"refs linking anything":         {"main", func(g *goldenRepo) { g.link = `<https://x/?page=2>; rel=next` }},
		"other bytes of its size":       {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMgo=","size":11}`)},
		"a tree entry holding a NUL":    {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".billet\u0000","mode":"040000","type":"tree","sha":"` + treeOf(".billet") + `"}],"truncated":false}`)},
		"a tree entry that climbs":      {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":"..","mode":"040000","type":"tree","sha":"` + treeOf(".billet") + `"}],"truncated":false}`)},
		"a tree entry that stays":       {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".","mode":"040000","type":"tree","sha":"` + treeOf(".billet") + `"}],"truncated":false}`)},
		"refs that are no list":         {"main", refs(`{}`)},
		"refs that are null":            {"main", refs(`null`)},
		"a ref twice":                   {"main", refs(twice)},
		"a ref naming nothing":          {"main", refs(`[{"ref":"refs/heads/main"}]`)},
		"a ref that is null":            {"main", refs(`[null]`)},
		"a ref that names nothing":      {"main", refs(`[{}]`)},
		"a ref not asked for":           {"main", refs(`[{"ref":"refs/heads/other","object":{"sha":"` + another + `","type":"commit"}}]`)},
		"a ref's name twice":            {"main", refs(`[{"ref":"refs/heads/x","Ref":"refs/heads/main","object":{"sha":"` + theCommit + `","type":"commit"}}]`)},
		"a tree entry that is none":     {"main", trees(`{"sha":"` + theCommit + `","tree":[{}],"truncated":false}`)},
		"a tree entry's path twice":     {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":"x","Path":".billet","mode":"040000","type":"tree","sha":"` + treeOf(".billet") + `"}],"truncated":false}`)},
		"a tree entry naming no object": {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".billet","mode":"040000","type":"tree","sha":"` + strings.ToUpper(treeOf(".billet")) + `"}],"truncated":false}`)},
		"a tree entry of no type":       {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".billet","mode":"100644","type":"weird","sha":"` + another + `"}],"truncated":false}`)},
		"a ref's object twice":          {"main", refs(`[{"ref":"refs/heads/main","object":{"sha":"` + theCommit + `","type":"commit","Type":"tree"}}]`)},
		"a tag naming no kind": {"v2", func(g *goldenRepo) {
			g.refs = map[string]gitObject{"refs/tags/v2": {aTag, "tag"}}
			g.tags[aTag] = theCommit
			g.tagKind = "-"
		}},
		"a file listed without its size":        {"main", func(g *goldenRepo) { g.noSize = true }},
		"a tree naming an entry twice":          {"main", func(g *goldenRepo) { g.twice = ".billet" }},
		"a tree not saying whether it is whole": {"main", trees(`{"sha":"` + theCommit + `","tree":[]}`)},
		"a tag answered for another": {"v2", func(g *goldenRepo) {
			g.refs = map[string]gitObject{"refs/tags/v2": {aTag, "tag"}}
			g.tags[aTag] = theCommit
			g.tagSHA = another
		}},
		"another blob than its tree's":   {"main", contents(`{"type":"file","path":".billet/golden.yaml","sha":"` + aTag + `","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"a tree entry of two parts":      {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".billet/golden.yaml","mode":"100644","type":"blob","sha":"` + another + `","size":1}],"truncated":false}`)},
		"a tree entry of no kind":        {"main", trees(`{"sha":"` + theCommit + `","tree":[{"path":".billet","mode":"040755","type":"tree","sha":"` + another + `"}],"truncated":false}`)},
		"a ref beside it naming nothing": {"main", refs(`[{"ref":"refs/heads/main","object":{"sha":"` + theCommit + `","type":"commit"}},{"ref":"refs/heads/main-old"}]`)},
		"a ref of no kind":               {"main", refs(`[{"ref":"refs/heads/main","object":{"sha":"` + theCommit + `"}}]`)},
		"a file of another size than its tree's": {"main", func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "version: 1\n"
			g.status["contents"], g.raw["contents"] = http.StatusOK,
				`{"type":"file","path":".billet/golden.yaml","sha":"`+blobName([]byte("version: 1\n"))+`","encoding":"base64","content":"eA==","size":1}`
		}},
		"a ref naming no sha":      {"main", func(g *goldenRepo) { g.refs["refs/heads/main"] = gitObject{"main", "commit"} }},
		"a tag lost":               {"v2", func(g *goldenRepo) { g.refs = map[string]gitObject{"refs/tags/v2": {aTag, "tag"}} }},
		"the contents lost":        {"main", route("contents", 404)},
		"the contents failing":     {"main", route("contents", 502)},
		"the trees lost":           {"main", func(g *goldenRepo) { g.files = map[string]string{}; route("trees", 404)(g) }},
		"a tree truncated":         {"main", func(g *goldenRepo) { g.files = map[string]string{}; g.truncated = true }},
		"a file its contents lost": {"main", func(g *goldenRepo) { g.status["contents"], g.raw["contents"] = 404, `{"message":"Not Found"}` }},
		"a directory":              {"main", contents(`[{"type":"file"}]`)},
		"a link":                   {"main", contents(`{"type":"symlink","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"another path's file":      {"main", contents(`{"type":"file","path":"elsewhere.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"an encoding not base64":   {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"none","content":"dmVyc2lvbjogMQo=","size":11}`)},
		"no size":                  {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":""}`)},
		"no content":               {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","size":11}`)},
		"a size not the content's": {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"eA==","size":11}`)},
		"a field named twice":      {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"dmVyc2lvbjogMQo=","content":"dmVyc2lvbjogMgo=","size":11}`)},
		"a size below zero":        {"main", contents(`{"type":"file","path":".billet/golden.yaml","encoding":"base64","content":"","size":-1}`)},
	} {
		g, w := newGoldenRepo(t)
		c.set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", c.ref, ".billet/golden.yaml")
		if err == nil || got.Found || errors.Is(err, ErrRefNotFound) || errors.Is(err, ErrRefRefused) || !Undecided(err) {
			t.Errorf("%s: read %+v, %v, want could-not-tell", name, got, err)
		}

		if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
			t.Errorf("%s: revoked %v, want the build token", name, revoked)
		}

		if want, ok := askedOnly[name]; ok && !slices.Equal(g.asked(), want) {
			t.Errorf("%s: asked %v, want %v: something after the answer refused it", name, g.asked(), want)
		}
	}
}

// A DECLARATION PAST ITS BOUND, OR NO REGULAR FILE AT ITS OWN PATH, OR A REF NAMING NO COMMIT,
// IS AN ANSWER, not could-not-tell: asking again changes nothing. A file's trees say so before
// any of it is read, so a file too large for any answer to carry is refused for what it is.
func TestAGoldensFileThatIsNoneIsRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		ref  string
		want error
		set  func(*goldenRepo)
	}{
		"past its bound": {"main", ErrFileRefused, func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = strings.Repeat("a", 800<<10)
		}},
		"a link":           {"main", ErrFileRefused, func(g *goldenRepo) { g.links[".billet/golden.yaml"] = true }},
		"a directory":      {"main", ErrFileRefused, func(g *goldenRepo) { g.files = map[string]string{".billet/golden.yaml/x": "x"} }},
		"a submodule":      {"main", ErrFileRefused, func(g *goldenRepo) { g.submodules[".billet/golden.yaml"] = true }},
		"a .billet link":   {"main", ErrFileRefused, func(g *goldenRepo) { g.files = map[string]string{".billet/x": ""}; g.links[".billet"] = true }},
		"a .billet module": {"main", ErrFileRefused, func(g *goldenRepo) { g.files = map[string]string{".billet/x": ""}; g.submodules[".billet"] = true }},
		"a ref naming a blob": {"main", ErrRefRefused, func(g *goldenRepo) {
			g.refs["refs/heads/main"] = gitObject{theCommit, "blob"}
		}},
		"a ref naming a tree": {"main", ErrRefRefused, func(g *goldenRepo) {
			g.refs["refs/heads/main"] = gitObject{theCommit, "tree"}
		}},
		"a tag of a tag": {"v2", ErrRefRefused, func(g *goldenRepo) {
			g.refs = map[string]gitObject{"refs/tags/v2": {aTag, "tag"}}
			g.tags[aTag] = theCommit
			g.nested = true
		}},
	} {
		g, w := newGoldenRepo(t)
		c.set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", c.ref, ".billet/golden.yaml")
		if !errors.Is(err, c.want) || Undecided(err) || got.Found {
			t.Errorf("%s: read %+v, %v, want %v", name, got, err, c.want)
		}

		if asked := g.asked(); slices.Contains(asked, "contents") {
			t.Errorf("%s: its contents were read: %v", name, asked)
		}

		if revoked := g.revoked(); len(revoked) != 1 {
			t.Errorf("%s: revoked %v, want the build token", name, revoked)
		}
	}
}

// A DECLARATION AT ITS BOUND, AND ONE MARKED EXECUTABLE, READ: a regular file is a regular
// file, and the bound is the file's own.
func TestAGoldensFileAtItsBoundReads(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*goldenRepo){
		"at its bound":  func(g *goldenRepo) { g.files[".billet/golden.yaml"] = strings.Repeat("a", goldenspec.MaxFile) },
		"an executable": func(g *goldenRepo) { g.executables[".billet/golden.yaml"] = true },
	} {
		g, w := newGoldenRepo(t)
		set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err != nil || !got.Found || string(got.Raw) != g.fileOf(".billet/golden.yaml") {
			t.Errorf("%s: read %d bytes, found %t, %v", name, len(got.Raw), got.Found, err)
		}
	}

	g, w := newGoldenRepo(t)
	g.files[".billet/golden.yaml"] = strings.Repeat("a", goldenspec.MaxFile+1)

	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml"); !errors.Is(err, ErrFileRefused) {
		t.Errorf("a byte past its bound read %v, want ErrFileRefused", err)
	}
}

// A WORKSPACES APP NOBODY CONFIGURED REFUSES, and mints and reads nothing.
func TestAGoldenReadWithNoAppRefuses(t *testing.T) {
	t.Parallel()

	var w WorkspaceTokens

	if _, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml"); !errors.Is(err, errNoWorkspacesApp) {
		t.Errorf("ReadGoldenFile on no App = %v", err)
	}

	if _, err := w.MintBuildToken(t.Context(), "acme/widgets"); !errors.Is(err, errNoWorkspacesApp) {
		t.Errorf("MintBuildToken on no App = %v", err)
	}
}

// THE READ'S TOKEN IS REVOKED THOUGH ITS CALLER GAVE UP ON IT.
func TestAGoldenReadRevokesItsTokenWhenCancelled(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	g.onContents = cancel

	if _, err := w.ReadGoldenFile(ctx, "acme/widgets", "main", ".billet/golden.yaml"); err == nil {
		t.Fatal("a read whose caller gave up answered as though it had not")
	}

	if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
		t.Errorf("a cancelled read revoked %v, want the build token", revoked)
	}

	// AND ONE WHOSE ANSWER WAS TAKEN WHOLE BEFORE ITS CALLER GAVE UP, which a client may do
	// before it sees the cancellation: still no answer, and its token still revoked.
	g, w = newGoldenRepo(t)

	taken, cancelTaken := context.WithCancel(t.Context())
	defer cancelTaken()

	w.client = &http.Client{Transport: takeThenCancel{next: w.client.Transport, cancel: cancelTaken}}

	if got, err := w.ReadGoldenFile(taken, "acme/widgets", "main", ".billet/golden.yaml"); !errors.Is(err,
		context.Canceled) || got.Found {
		t.Errorf("a read whose caller gave up after its answer came: %+v, %v, want the caller's cancellation", got, err)
	}

	if revoked := g.revoked(); len(revoked) != 1 || revoked[0] != mintedTok+"_build" {
		t.Errorf("a read cancelled after its answer revoked %v, want the build token", revoked)
	}
}

// takeThenCancel reads a contents answer whole, then cancels its caller, then hands the
// answer on: a client that took GitHub's answer before it saw the cancellation.
type takeThenCancel struct {
	next   http.RoundTripper
	cancel context.CancelFunc
}

func (c takeThenCancel) RoundTrip(r *http.Request) (*http.Response, error) {
	next := c.next
	if next == nil {
		next = http.DefaultTransport
	}

	resp, err := next.RoundTrip(r)
	if err != nil || !strings.Contains(r.URL.Path, "/contents/") {
		return resp, err
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil {
		return nil, err
	}

	c.cancel()

	resp.Body = io.NopCloser(bytes.NewReader(body))

	return resp, nil
}

// wholeFile is the contents API's answer for an 11-byte declaration, whole, with extra
// fields.
func wholeFile(extra string) string {
	return `{"type":"file","path":".billet/golden.yaml","sha":"` + blobName([]byte("version: 1\n")) + `","encoding":"base64",` +
		`"content":"dmVyc2lvbjogMQo=","size":11` + extra + `}`
}

// THE ECHO FIXTURES ARE WHOLE BUT FOR THEIR ECHO: without it, the same answer reads.
func TestAWholeFileWithoutAnEchoReads(t *testing.T) {
	t.Parallel()

	g, w := newGoldenRepo(t)
	g.files[".billet/golden.yaml"] = "version: 1\n"
	g.status["contents"], g.raw["contents"] = http.StatusOK, wholeFile(`,"note":"nothing"`)

	got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
	if err != nil || !got.Found || string(got.Raw) != "version: 1\n" {
		t.Errorf("a whole answer read %+v, %v", got, err)
	}
}

// AN ANSWER THAT CARRIES THE BUILD TOKEN IS NOT READ, AND NOTHING GITHUB SAID REACHES AN
// ERROR: a refusal's words may carry it in an encoding no scan finds.
func TestAGoldenReadNeverQuotesItsToken(t *testing.T) {
	t.Parallel()

	tok := mintedTok + "_build"
	hidden := base64.StdEncoding.EncodeToString([]byte(tok))

	for name, set := range map[string]func(*goldenRepo){
		"a refusal resolving": func(g *goldenRepo) {
			g.status["refs:heads/main"], g.raw["refs:heads/main"] = 403, `{"message":"you sent `+tok+`"}`
		},
		"a refusal reading, encoded": func(g *goldenRepo) {
			g.status["contents"], g.raw["contents"] = 403, `{"message":"you sent `+hidden+`"}`
		},
		"a file that echoes it": func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "version: 1\n"
			g.status["contents"], g.raw["contents"] = 200, wholeFile(`,"note":"`+tok+`"`)
		},
		"a file that holds it": func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "token: " + tok + "\n"
		},
		"an App credential echoed": func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "version: 1\n"
			g.echoJWT = true
		},
		"a file that holds the App's JWT": func(g *goldenRepo) {
			g.files[".billet/golden.yaml"] = "jwt: {JWT}\n"
		},
	} {
		g, w := newGoldenRepo(t)
		set(g)

		got, err := w.ReadGoldenFile(t.Context(), "acme/widgets", "main", ".billet/golden.yaml")
		if err == nil || got.Found || !errors.Is(err, errNoAnswer) {
			t.Errorf("%s: read %+v, %v, want could-not-tell", name, got, err)

			continue
		}

		if msg := err.Error(); strings.Contains(msg, tok) || strings.Contains(msg, hidden) || strings.Contains(msg, "you sent") {
			t.Errorf("%s: the error quotes GitHub's answer: %v", name, err)
		}

		g.f.mu.Lock()
		jwts := slices.Clone(g.f.mintJWTs)
		g.f.mu.Unlock()

		for _, jwt := range jwts {
			if strings.Contains(err.Error(), jwt) {
				t.Errorf("%s: the error quotes the App's JWT", name)
			}
		}
	}
}
