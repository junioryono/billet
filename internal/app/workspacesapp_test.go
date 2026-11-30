package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// grantedAccess says every owner may write, under fixed ids, for the controller
// tests that are about something else.
type grantedAccess struct{}

func (grantedAccess) ProveNewOwner(context.Context, string, string, string) (int64, int64, error) {
	return 583231, 9919, nil
}

func (grantedAccess) ProveOwner(context.Context, string, int64, int64) error { return nil }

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
		Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{}},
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

// githubForWorkspaces answers a workspaces App's reads: acme/web owned by
// organisation 9919, octocat as user 583231 with permission.
func githubForWorkspaces(t *testing.T, permission string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32

	answer := func(w http.ResponseWriter, status int, body any) {
		w.WriteHeader(status)

		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("answer: %v", err)
		}
	}

	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	user := map[string]any{"id": 583231, "login": "octocat", "type": "User"}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/888/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var asked map[string]any
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
			t.Errorf("a token request is not JSON: %v", err)
		}

		if _, ok := asked["repository_ids"]; !ok {
			answer(w, http.StatusCreated, map[string]any{"token": "ghs_proof", "expires_at": expires})

			return
		}

		answer(w, http.StatusCreated, map[string]any{"token": "ghs_minted", "expires_at": expires,
			"permissions":          map[string]any{"contents": "write", "pull_requests": "write", "metadata": "read"},
			"repository_selection": "selected", "repositories": []any{map[string]any{"id": 4242}}})
	})
	mux.HandleFunc("GET /repos/acme/web", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, map[string]any{"id": 4242, "full_name": "acme/web", "archived": false,
			"owner": map[string]any{"id": 9919}})
	})
	mux.HandleFunc("GET /users/octocat", func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, user) })
	mux.HandleFunc("GET /user/583231", func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, user) })
	mux.HandleFunc("GET /repos/acme/web/collaborators/octocat/permission", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, map[string]any{"permission": permission, "user": map[string]any{"id": 583231}})
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	prev := GitHubAPIBase
	GitHubAPIBase = srv.URL
	t.Cleanup(func() { GitHubAPIBase = prev })

	return srv, &requests
}

// THE CONTROLLER THE ASSEMBLY BUILDS ASKS GITHUB THROUGH THE TARGET'S WORKSPACES APP,
// and an owner GitHub says may only read is refused with nothing recorded.
func TestTheAssembledControllerProvesThroughTheWorkspacesApp(t *testing.T) {
	_, requests := githubForWorkspaces(t, "read")

	a := bareAllocator(t)

	ctl, err := newWorkspaceController(workspacesConfig(writeTestKey(t)), a, nil, ctlDeployment, nil)
	if err != nil {
		t.Fatalf("newWorkspaceController: %v", err)
	}

	_, err = ctl.Create(t.Context(), steadyRequest)
	if !errors.Is(err, github.ErrNoWriteAccess) || !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("Create = %v, want a refusal for no write access", err)
	}

	if requests.Load() == 0 {
		t.Error("the refusal reached no GitHub, so it was not the proof's")
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded %v, %v", open, err)
	}
}

// A WORKSPACES KEY THAT IS ABSENT REFUSES THE CREATE, and reaches no GitHub: it is
// read per proof, so its absence refuses workspaces and nothing else.
func TestAnAbsentWorkspacesKeyRefusesOnlyTheCreate(t *testing.T) {
	_, requests := githubForWorkspaces(t, "write")

	a := bareAllocator(t)

	ctl, err := newWorkspaceController(workspacesConfig(filepath.Join(t.TempDir(), "gone.pem")), a, nil,
		ctlDeployment, nil)
	if err != nil {
		t.Fatalf("an absent workspaces key stopped the controller's assembly: %v", err)
	}

	if _, err := ctl.Create(t.Context(), steadyRequest); err == nil || !strings.Contains(err.Error(), "gone.pem") {
		t.Errorf("Create = %v, want a refusal naming the key", err)
	}

	if n := requests.Load(); n != 0 {
		t.Errorf("%d requests reached GitHub with no key to sign them", n)
	}
}

// A MINT THROUGH THE ACCESS IS THE GUEST'S TOKEN: GuestRepositoryToken is the one
// conversion, and its document carries what GitHub minted for the repository.
func TestAMintedTokenBecomesTheGuestsDocument(t *testing.T) {
	githubForWorkspaces(t, "admin")

	access := NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))

	tok, err := access.Mint(t.Context(), workspace.Workspace{Repository: "acme/web", OwnerID: 583231,
		OrganisationID: 9919})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	doc, err := GuestRepositoryToken(tok).Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	back, err := agentauth.ParseRepositoryToken(doc)
	if err != nil || back.Token.Reveal() != "ghs_minted" || back.Repository != "acme/web" ||
		!back.Expiration.Equal(tok.ExpiresAt()) {
		t.Errorf("the guest would read %s, %v", back, err)
	}

	// A WORKSPACE RECORDED WITHOUT ITS IDS IS MINTED NOTHING.
	if _, err := access.Mint(t.Context(), workspace.Workspace{Repository: "acme/web"}); err == nil {
		t.Error("a workspace with no recorded owner was minted a token")
	}
}

func TestTheWorkspacesTargetIsTheMostSpecificOne(t *testing.T) {
	t.Parallel()

	ws := &config.WorkspacesAppConfig{AppID: 7, InstallationID: 8, PrivateKeyPath: "/k"}
	cfg := &config.Config{
		GitHub: &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2, WorkspacesApp: ws},
		Targets: []config.GitHubConfig{
			{Name: "web", Repository: "acme/web", AppID: 3, InstallationID: 4, WorkspacesApp: ws},
			{Name: "bare", Repository: "acme/bare", AppID: 5, InstallationID: 6},
		},
	}

	for repository, want := range map[string]string{"acme/web": "web", "ACME/Web": "web", "acme/api": "default"} {
		got, err := WorkspacesTargetFor(cfg, repository)
		if err != nil || got.Name != want {
			t.Errorf("%s: target %q, %v; want %q", repository, got.Name, err, want)
		}
	}

	for _, repository := range []string{"acme/bare", "other/web", "acme"} {
		if _, err := WorkspacesTargetFor(cfg, repository); err == nil {
			t.Errorf("%s was given a workspaces App", repository)
		}
	}
}

// THE WORKSPACES KEY IS A FILE THE SERVICE READS, so the lifecycle commands hand it
// over and keep it standing as they do the App key.
func TestTheWorkspacesKeyIsAmongTheKeyFiles(t *testing.T) {
	t.Parallel()

	paths := KeyFilePaths(workspacesConfig("/etc/billet/app-private-key-workspaces.pem"))
	if !slices.Equal(paths, []string{"/etc/billet/app.pem", "/etc/billet/app-private-key-workspaces.pem"}) {
		t.Errorf("KeyFilePaths = %v", paths)
	}
}

// recordingAccess answers as told and records what it was asked to prove.
type recordingAccess struct {
	refuse error
	asked  []string
}

func (r *recordingAccess) ProveNewOwner(_ context.Context, owner, organisation, repository string,
) (int64, int64, error) {
	r.asked = append(r.asked, "new "+owner+" "+organisation+" "+repository)

	return 583231, 9919, r.refuse
}

func (r *recordingAccess) ProveOwner(_ context.Context, repository string, ownerID, organisationID int64) error {
	r.asked = append(r.asked, "owner "+repository+" "+strconv.FormatInt(ownerID, 10)+" "+
		strconv.FormatInt(organisationID, 10))

	return r.refuse
}

// A CREATE AND A FORK ARE EACH PROVED BEFORE ANYTHING IS RECORDED: the create by the
// logins it names, which the workspace then records as ids, and the fork by those
// ids; a refusal of either records nothing.
func TestACreateAndAForkAreProvedFirst(t *testing.T) {
	t.Parallel()

	access := &recordingAccess{}
	ctl, a, _ := controllerOver(t, workspacectl.WithWriteAccess(access))

	ws := runningWorkspace(t, ctl, a)

	if ws.OwnerID != 583231 || ws.OrganisationID != 9919 {
		t.Errorf("the workspace recorded owner %d of %d, want the proved 583231 of 9919", ws.OwnerID, ws.OrganisationID)
	}

	if _, err := ctl.Fork(t.Context(), ws.ID, "feature", "", "test"); err != nil {
		t.Fatalf("Fork: %v", err)
	}

	want := []string{"new octocat acme acme/web", "owner acme/web 583231 9919"}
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
