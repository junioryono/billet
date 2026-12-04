package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// The ids the fakes below prove: octocat, of acme, on acme/web.
var provedOctocat = alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}

// grantedAccess says every owner may write, under fixed ids, for the controller
// tests that are about something else.
type grantedAccess struct{}

func (grantedAccess) ResolveRepository(context.Context, string) (int64, error) { return 7777, nil }

// ReadGoldenFile finds no declaration: a golden of its image alone.
func (grantedAccess) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	return github.GoldenFile{RepositoryID: 7777, Repository: "acme/test", Commit: strings.Repeat("a", 40)}, nil
}

func (grantedAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return provedOctocat, nil
}

func (grantedAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error { return nil }

// grantedToken is the token grantedAccess mints: an hour, for the workspace's repository.
const grantedToken = "ghs_granted-token"

func (grantedAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	return github.NewRepositoryToken(grantedToken, time.Now().Add(time.Hour), ws.RepositoryID, ws.Repository), nil
}

func (grantedAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (grantedAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	return github.NewRepositoryToken("ghs_granted-build", time.Now().Add(time.Hour), 7777, repository), nil
}

// writeTestKey writes an App key the validating reader accepts.
func writeTestKey(t *testing.T) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "workspaces.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func workspacesConfig(keyPath string) *config.Config {
	cfg := &config.Config{
		Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
			Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		}},
		GitHub: &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2, PrivateKeyPath: "/etc/billet/app.pem"},
	}

	if keyPath != "" {
		cfg.GitHub.WorkspacesApp = &config.WorkspacesAppConfig{AppID: 777, InstallationID: 888, PrivateKeyPath: keyPath}
	}

	return cfg
}

func bareAllocator(t *testing.T) *alloc.Allocator {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return a
}

var steadyRequest = workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme", Repository: "acme/web",
	Name: "steady", GoldenID: "0123456789abcdef", By: "test"}

// A CONTROL PLANE WITH NO WORKSPACES APP CREATES NO WORKSPACE: the controller the
// assembly builds is given no proof, and refuses before the ledger is touched.
func TestAControlPlaneWithoutAWorkspacesAppCreatesNothing(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)

	ctl, err := newWorkspaceController(workspacesConfig(""), a, nil, ctlDeployment, nil)
	if err != nil {
		t.Fatalf("newWorkspaceController: %v", err)
	}

	if _, err := ctl.Create(t.Context(), steadyRequest); !errors.Is(err, workspacectl.ErrNoWriteProof) {
		t.Errorf("Create = %v, want ErrNoWriteProof", err)
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded %v, %v", open, err)
	}
}

// githubWorkspaces answers a workspaces App's reads: acme/web is repository 7777
// owned by organisation 9919, octocat is user 583231 holding permission.
type githubWorkspaces struct {
	requests    atomic.Int32
	proofMints  atomic.Int32
	buildMints  atomic.Int32
	revocations atomic.Int32
	permission  atomic.Value
	// read is every path the contents API was asked for.
	mu   sync.Mutex
	read []string
}

// githubDeclaration is acme/web's .billet/golden.yaml on the fake GitHub, at githubCommit.
const (
	githubDeclaration = "version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
		"services:\n  db: {class: warm, health: compose}\n"
	githubCommit     = "0123456789abcdef0123456789abcdef01234567"
	githubBilletTree = "1111111111111111111111111111111111111111"
)

// gitBlob is git's name for a blob of data.
func gitBlob(data string) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00%s", len(data), data)

	return hex.EncodeToString(h.Sum(nil))
}

func githubForWorkspaces(t *testing.T, permission string) *githubWorkspaces {
	t.Helper()

	g := &githubWorkspaces{}
	g.permission.Store(permission)

	answer := func(w http.ResponseWriter, status int, body any) {
		w.WriteHeader(status)

		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("answer: %v", err)
		}
	}

	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	user := map[string]any{"id": 583231, "login": "octocat", "type": "User"}
	repo := map[string]any{"id": 7777, "full_name": "acme/web", "archived": false, "owner": map[string]any{"id": 9919}}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/888/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var asked map[string]any
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			t.Errorf("a token request is not JSON: %v", err)
		}

		if _, ok := asked["repository_ids"]; !ok {
			g.proofMints.Add(1)
			answer(w, http.StatusCreated, map[string]any{"token": "ghs_proof", "expires_at": expires})

			return
		}

		// A GOLDEN'S BUILD TOKEN: its contents, read, and nothing else.
		if perms, ok := asked["permissions"].(map[string]any); ok && len(perms) == 1 && perms["contents"] == "read" {
			g.buildMints.Add(1)
			answer(w, http.StatusCreated, map[string]any{"token": "ghs_build", "expires_at": expires,
				"permissions":          map[string]any{"contents": "read", "metadata": "read"},
				"repository_selection": "selected", "repositories": []any{map[string]any{"id": 7777, "full_name": "acme/web"}}})

			return
		}

		answer(w, http.StatusCreated, map[string]any{"token": "ghs_minted", "expires_at": expires,
			"permissions":          map[string]any{"contents": "write", "pull_requests": "write", "metadata": "read"},
			"repository_selection": "selected", "repositories": []any{map[string]any{"id": 7777, "full_name": "acme/web"}}})
	})
	mux.HandleFunc("GET /repos/acme/web", func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, repo) })
	mux.HandleFunc("GET /repositories/7777", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, repo)
	})
	mux.HandleFunc("GET /users/octocat", func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, user) })
	mux.HandleFunc("GET /user/583231", func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, user) })
	mux.HandleFunc("GET /repositories/7777/collaborators/octocat/permission", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, map[string]any{"permission": g.permission.Load(), "user": map[string]any{"id": 583231}})
	})
	// THE DEFAULT BRANCH IS ANOTHER COMMIT, whose trees the fake lacks: a read that dropped
	// its ref would read there and fail.
	mux.HandleFunc("GET /repositories/7777/commits/HEAD", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(strings.Repeat("2", 40))); err != nil {
			t.Errorf("answer: %v", err)
		}
	})
	mux.HandleFunc("GET /repositories/7777/git/matching-refs/heads/golden", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, []any{map[string]any{"ref": "refs/heads/golden",
			"object": map[string]any{"sha": githubCommit, "type": "commit"}}})
	})
	mux.HandleFunc("GET /repositories/7777/git/matching-refs/tags/golden", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, []any{})
	})
	mux.HandleFunc("GET /repositories/7777/git/trees/"+githubCommit, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, map[string]any{"sha": githubCommit, "truncated": false, "tree": []any{
			map[string]any{"path": ".billet", "mode": "040000", "type": "tree", "sha": githubBilletTree}}})
	})
	mux.HandleFunc("GET /repositories/7777/git/trees/"+githubBilletTree, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, map[string]any{"sha": githubBilletTree, "truncated": false, "tree": []any{
			map[string]any{"path": "golden.yaml", "mode": "100644", "type": "blob", "sha": gitBlob(githubDeclaration),
				"size": len(githubDeclaration)}}})
	})
	mux.HandleFunc("GET /repositories/7777/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.read = append(g.read, r.PathValue("path"))
		g.mu.Unlock()

		if r.PathValue("path") != ".billet/golden.yaml" {
			answer(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		answer(w, http.StatusOK, map[string]any{"type": "file", "path": ".billet/golden.yaml",
			"sha": gitBlob(githubDeclaration), "encoding": "base64", "size": len(githubDeclaration),
			"content": base64.StdEncoding.EncodeToString([]byte(githubDeclaration))})
	})
	mux.HandleFunc("DELETE /installation/token", func(w http.ResponseWriter, _ *http.Request) {
		g.revocations.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	prev := GitHubAPIBase
	GitHubAPIBase = srv.URL
	t.Cleanup(func() { GitHubAPIBase = prev })

	return g
}

// THE CONTROLLER THE ASSEMBLY BUILDS ASKS GITHUB THROUGH THE TARGET'S WORKSPACES APP,
// and an owner GitHub says may only read is refused with nothing recorded.
func TestTheAssembledControllerProvesThroughTheWorkspacesApp(t *testing.T) {
	gh := githubForWorkspaces(t, "read")

	a := bareAllocator(t)

	ctl, err := newWorkspaceController(workspacesConfig(writeTestKey(t)), a, nil, ctlDeployment, nil)
	if err != nil {
		t.Fatalf("newWorkspaceController: %v", err)
	}

	_, err = ctl.Create(t.Context(), steadyRequest)
	if !errors.Is(err, github.ErrNoWriteAccess) || !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("Create = %v, want a refusal for no write access", err)
	}

	if gh.requests.Load() == 0 {
		t.Error("the refusal reached no GitHub, so it was not the proof's")
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded %v, %v", open, err)
	}
}

// THE REAL ACCESS RECORDS WHAT IT PROVED, AND PROVES A FORK AGAIN: a create through
// it records GitHub's three ids, a fork is admitted while the owner may write, and
// refused, with nothing recorded, once GitHub says they may only read.
func TestTheRealAccessCreatesAndForksByIDs(t *testing.T) {
	gh := githubForWorkspaces(t, "write")

	ctl, a, _ := controllerOver(t, workspacectl.WithWriteAccess(NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))))

	ws := runningWorkspace(t, ctl, a)

	if got := (alloc.ProvedOwner{User: ws.OwnerID, Organisation: ws.OrganisationID,
		Repository: ws.RepositoryID}); got != provedOctocat {
		t.Errorf("the workspace recorded %+v, want GitHub's %+v", got, provedOctocat)
	}

	fork, err := ctl.Fork(t.Context(), ws.ID, "feature", "", "test")
	if err != nil {
		t.Fatalf("a fork while the owner may write: %v", err)
	}

	if fork.RepositoryID != 7777 || fork.OwnerID != 583231 {
		t.Errorf("the fork recorded owner %d on repository %d", fork.OwnerID, fork.RepositoryID)
	}

	before, err := a.OpenWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	gh.permission.Store("read")

	if _, err := ctl.Fork(t.Context(), ws.ID, "refused", "", "test"); !errors.Is(err, github.ErrNoWriteAccess) {
		t.Errorf("a fork once the owner may only read: %v", err)
	}

	if after, err := a.OpenWorkspaces(t.Context()); err != nil || len(after) != len(before) {
		t.Errorf("a refused fork recorded a workspace: %d before, %d after, %v", len(before), len(after), err)
	}
}

// THE REAL ACCESS READS A REPOSITORY'S DECLARATION THROUGH ITS TARGET'S WORKSPACES APP (#518):
// .billet/golden.yaml at the branch asked, with a build token of its own, revoked after the read.
func TestTheRealAccessReadsTheDeclaration(t *testing.T) {
	gh := githubForWorkspaces(t, "write")
	access := NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))

	file, err := access.ReadGoldenFile(t.Context(), "acme/web", "golden")
	if err != nil {
		t.Fatalf("ReadGoldenFile: %v", err)
	}

	if !file.Found || string(file.Raw) != githubDeclaration || file.Commit != githubCommit || file.RepositoryID != 7777 {
		t.Errorf("read %+v, want acme/web's declaration at its commit", file)
	}

	gh.mu.Lock()
	read := slices.Clone(gh.read)
	gh.mu.Unlock()

	if !slices.Equal(read, []string{".billet/golden.yaml"}) {
		t.Errorf("the contents read were %q, want the declaration's path", read)
	}

	if gh.buildMints.Load() != 1 || gh.revocations.Load() < 1 {
		t.Errorf("%d build tokens minted and %d revoked, want the read's own, revoked", gh.buildMints.Load(),
			gh.revocations.Load())
	}
}

// A WORKSPACES KEY THAT IS ABSENT REFUSES THE CREATE, and reaches no GitHub: it is
// read per proof, so its absence refuses workspaces and nothing else.
func TestAnAbsentWorkspacesKeyRefusesOnlyTheCreate(t *testing.T) {
	gh := githubForWorkspaces(t, "write")

	a := bareAllocator(t)

	ctl, err := newWorkspaceController(workspacesConfig(filepath.Join(t.TempDir(), "gone.pem")), a, nil,
		ctlDeployment, nil)
	if err != nil {
		t.Fatalf("an absent workspaces key stopped the controller's assembly: %v", err)
	}

	if _, err := ctl.Create(t.Context(), steadyRequest); err == nil || !strings.Contains(err.Error(), "gone.pem") {
		t.Errorf("Create = %v, want a refusal naming the key", err)
	}

	if n := gh.requests.Load(); n != 0 {
		t.Errorf("%d requests reached GitHub with no key to sign them", n)
	}
}

// A MINT THROUGH THE ACCESS IS THE GUEST'S TOKEN, its proof token is reused rather
// than minted again, and the token is revoked by itself once the key is gone.
func TestAMintedTokenBecomesTheGuestsDocumentAndIsRevokedWithoutTheKey(t *testing.T) {
	gh := githubForWorkspaces(t, "admin")

	keyPath := writeTestKey(t)
	access := NewWorkspaceAccess(workspacesConfig(keyPath))
	ws := workspace.Workspace{Repository: "acme/web", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777}

	tok, err := access.Mint(t.Context(), ws)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	if _, err := access.Mint(t.Context(), ws); err != nil {
		t.Fatalf("a second Mint: %v", err)
	}

	if n := gh.proofMints.Load(); n != 1 {
		t.Errorf("the proof's token was minted %d times for two mints, want once", n)
	}

	if tok.Bearer() != "ghs_minted" || tok.Repository != "acme/web" || tok.RepositoryID != 7777 {
		t.Errorf("the mint answered %s", tok)
	}

	// A WORKSPACE RECORDED WITHOUT ITS IDS IS MINTED NOTHING.
	if _, err := access.Mint(t.Context(), workspace.Workspace{Repository: "acme/web"}); err == nil {
		t.Error("a workspace with no recorded owner was minted a token")
	}

	// THE ACCESS KEEPS NO KEY a reflective rendering could reach.
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, rendered := range []string{fmt.Sprintf("%#v", access), fmt.Sprintf("%+v", access),
		fmt.Sprintf("%+v", access.apps)} {
		// AS TEXT OR AS THE NUMBERS A BYTE SLICE PRINTS AS by reflection: "-----BEGIN".
		if strings.Contains(rendered, "PRIVATE KEY") || strings.Contains(rendered, string(keyBytes[40:80])) ||
			strings.Contains(rendered, "45 45 45 45 45 66 69 71 73 78") {
			t.Error("a rendering of the access carries the key")
		}
	}

	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}

	// THE KEY IS READ ON EVERY CALL, so a warm App does not mint without one.
	asked := gh.requests.Load()

	if _, err := access.Mint(t.Context(), ws); err == nil || gh.requests.Load() != asked {
		t.Errorf("a mint after the key was removed: %v, %d requests", err, gh.requests.Load()-asked)
	}

	if err := access.Revoke(t.Context(), tok); err != nil || gh.revocations.Load() != 1 {
		t.Errorf("a token whose key is gone was not revoked: %v, %d revocations", err, gh.revocations.Load())
	}
}

func TestTheWorkspacesTargetIsTheOneMostSpecificTarget(t *testing.T) {
	t.Parallel()

	ws := &config.WorkspacesAppConfig{AppID: 7, InstallationID: 8, PrivateKeyPath: "/k"}
	cfg := &config.Config{
		GitHub: &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2, WorkspacesApp: ws},
		Targets: []config.GitHubConfig{
			{Name: "web", Repository: "acme/web", AppID: 3, InstallationID: 4, WorkspacesApp: ws},
			{Name: "bare", Repository: "acme/bare", AppID: 5, InstallationID: 6},
			{Name: "twin", Org: "beta", AppID: 9, InstallationID: 10, WorkspacesApp: ws},
			{Name: "twin2", Org: "beta", AppID: 11, InstallationID: 12, WorkspacesApp: ws},
		},
	}

	for repository, want := range map[string]string{"acme/web": "web", "ACME/Web": "web", "acme/api": "default"} {
		got, err := WorkspacesTargetFor(cfg, repository)
		if err != nil || got.Name != want {
			t.Errorf("%s: target %q, %v; want %q", repository, got.Name, err, want)
		}
	}

	// NONE, ONE WITHOUT AN APP, AND TWO ALIKE ARE EACH REFUSED.
	for _, repository := range []string{"acme/bare", "other/web", "acme", "beta/api"} {
		if got, err := WorkspacesTargetFor(cfg, repository); err == nil {
			t.Errorf("%s was given target %s's workspaces App", repository, got.Name)
		}
	}
}

// THE WORKSPACES KEY IS A FILE THE SERVICE READS, so the lifecycle commands hand it
// over and keep it standing as they do the App key.
func TestTheWorkspacesKeyIsAmongTheKeyFiles(t *testing.T) {
	t.Parallel()

	cfg := workspacesConfig("/etc/billet/workspaces-app-private-key.pem")

	if paths := KeyFilePaths(cfg); !slices.Equal(paths, []string{"/etc/billet/app.pem",
		"/etc/billet/workspaces-app-private-key.pem"}) {
		t.Errorf("KeyFilePaths = %v", paths)
	}

	if paths := WorkspacesKeyFilePaths(cfg); !slices.Equal(paths, []string{"/etc/billet/workspaces-app-private-key.pem"}) {
		t.Errorf("WorkspacesKeyFilePaths = %v", paths)
	}
}

// recordingAccess answers as told and records what it was asked to prove; enter,
// when set, is told of a proof and holds it until release is closed.
type recordingAccess struct {
	mu      sync.Mutex
	refuse  error
	asked   []string
	enter   chan struct{}
	release chan struct{}
}

func (r *recordingAccess) record(s string) error {
	r.mu.Lock()
	r.asked = append(r.asked, s)
	refuse := r.refuse
	r.mu.Unlock()

	if r.enter != nil {
		r.enter <- struct{}{}
		<-r.release
	}

	return refuse
}

func (r *recordingAccess) ResolveRepository(_ context.Context, repository string) (int64, error) {
	return 7777, r.record("resolve " + repository)
}

func (r *recordingAccess) ReadGoldenFile(ctx context.Context, repository, ref string) (github.GoldenFile, error) {
	if err := r.record("golden " + repository + " " + ref); err != nil {
		return github.GoldenFile{}, err
	}

	return grantedAccess{}.ReadGoldenFile(ctx, repository, ref)
}

func (r *recordingAccess) ProveNewOwner(_ context.Context, owner, organisation, repository string,
) (alloc.ProvedOwner, error) {
	return provedOctocat, r.record("new " + owner + " " + organisation + " " + repository)
}

func (r *recordingAccess) ProveOwner(_ context.Context, repository string, owner alloc.ProvedOwner) error {
	return r.record("owner " + repository + " " + strconv.FormatInt(owner.User, 10) + " " +
		strconv.FormatInt(owner.Organisation, 10) + " " + strconv.FormatInt(owner.Repository, 10))
}

// Mint grants as grantedAccess does, recording nothing: these tests are about the
// proofs before anything is recorded.
func (r *recordingAccess) Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	return grantedAccess{}.Mint(ctx, ws)
}

func (r *recordingAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (r *recordingAccess) MintBuildToken(ctx context.Context, repository string) (github.RepositoryToken, error) {
	return grantedAccess{}.MintBuildToken(ctx, repository)
}

// A CREATE AND A FORK ARE EACH PROVED BEFORE ANYTHING IS RECORDED: the create by the
// logins it names, which the workspace then records as ids, and the fork by those
// ids; a refusal of either records nothing.
func TestACreateAndAForkAreProvedFirst(t *testing.T) {
	t.Parallel()

	access := &recordingAccess{}
	ctl, a, _ := controllerOver(t, workspacectl.WithWriteAccess(access))

	ws := runningWorkspace(t, ctl, a)

	if got := (alloc.ProvedOwner{User: ws.OwnerID, Organisation: ws.OrganisationID,
		Repository: ws.RepositoryID}); got != provedOctocat {
		t.Errorf("the workspace recorded %+v, want the proved %+v", got, provedOctocat)
	}

	if _, err := ctl.Fork(t.Context(), ws.ID, "feature", "", "test"); err != nil {
		t.Fatalf("Fork: %v", err)
	}

	want := []string{"new octocat acme acme/web", "owner acme/web 583231 9919 7777"}
	if !slices.Equal(access.asked, want) {
		t.Errorf("proved %q, want %q", access.asked, want)
	}

	before, err := a.OpenWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	access.refuse = github.ErrNoWriteAccess

	if _, err := ctl.Fork(t.Context(), ws.ID, "refused", "", "test"); !errors.Is(err, github.ErrNoWriteAccess) {
		t.Errorf("a fork the proof refused: %v", err)
	}

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "refused", GoldenID: ws.GoldenID, By: "test"}); !errors.Is(err,
		github.ErrNoWriteAccess) {
		t.Errorf("a create the proof refused: %v", err)
	}

	if after, err := a.OpenWorkspaces(t.Context()); err != nil || len(after) != len(before) {
		t.Errorf("a refused create or fork recorded a workspace: %d before, %d after, %v", len(before), len(after), err)
	}
}

// A PROOF HOLDS NO WRITER SLOT: while one waits on GitHub, another write to the
// ledger goes through, which it could not if the proof ran inside the create's
// transaction.
func TestAProofHoldsNoWriterSlot(t *testing.T) {
	t.Parallel()

	access := &recordingAccess{enter: make(chan struct{}), release: make(chan struct{})}
	ctl, a, _ := controllerOver(t, workspacectl.WithWriteAccess(access))

	done := make(chan error, 1)

	go func() {
		_, err := ctl.Create(context.WithoutCancel(t.Context()), steadyRequest)
		done <- err
	}()

	<-access.enter

	wrote := make(chan error, 1)

	go func() {
		_, err := a.RegisterNode(context.WithoutCancel(t.Context()), alloc.NodeRegistration{
			Name: "beside", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 4 * config.GiB,
			WireMin: nodeapi.MinVersion, WireMax: nodeapi.VersionStartOnStore, WireVersion: nodeapi.VersionStartOnStore,
		})
		wrote <- err
	}()

	select {
	case err := <-wrote:
		if err != nil {
			t.Errorf("the write beside the proof: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a ledger write waited on a proof, so the proof holds the writer slot")
	}

	close(access.release)
	<-done
}

// THE REAL ACCESS GIVES A STARTING WORKSPACE ITS TOKEN, AND TAKES IT BACK FROM AN OWNER
// GITHUB SAYS MAY ONLY READ (#1001): the launch carries what the workspaces App minted,
// and a renewal that GitHub's proof refuses revokes the token in the guest, through
// GitHub, and records why the workspace runs on without one.
func TestTheRealAccessGivesAndTakesBackTheToken(t *testing.T) {
	gh := githubForWorkspaces(t, "write")

	clock := &tokenClock{t: time.Now()}
	ctl, a, wire := controllerOver(t, workspacectl.WithWriteAccess(NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))),
		workspacectl.WithClock(clock.now))

	ws := runningWorkspace(t, ctl, a)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); !slices.Equal(got, []string{"ghs_minted"}) {
		t.Fatalf("the launch carried %q, want the token the workspaces App minted", got)
	}

	gh.permission.Store("read")
	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Minute)
	passes(t, ctl, 1)

	if n := gh.revocations.Load(); n != 1 {
		t.Errorf("GitHub was asked to revoke %d tokens, want the one in the guest", n)
	}

	if why := tokenRefusalOf(t, a, ws.ID); why != workspace.TokenNoWriteAccess {
		t.Errorf("the workspace says %q, want that its owner may not write", why)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Errorf("an owner who may only read was delivered %d tokens", n)
	}
}
