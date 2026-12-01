package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
)

// THE EDGE'S AND THE API'S READS OF AN APPLICATION SAY WHAT THEY ANSWER BY: a key
// the ledger does not hold is edge.ErrNoApplicationKey (a 401, never a 503), and
// the API reads an application only through a standing key of that very
// application.
func TestTheApplicationsStoreTranslatesTheLedgersAnswers(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	store := edgeApplications{a: a, now: time.Now}
	ctx := t.Context()

	newApp := func(name string) alloc.Application {
		app, err := a.CreateApplication(ctx, alloc.NewApplication{Name: name,
			Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
			Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
			Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
			By:       "operator test"})
		if err != nil {
			t.Fatal(err)
		}

		return app
	}
	mine, theirs := newApp("mine"), newApp("theirs")

	sum := sha256.Sum256([]byte("bak_key"))
	hash := hex.EncodeToString(sum[:])
	k, err := a.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: mine.ID, Hash: hash,
		Prefix: "bak_abcdefgh", Scopes: []string{"browser:sessions"}, By: "operator test"})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := store.ByHash(ctx, hash); err != nil || got.ID != k.ID || got.ApplicationName != "mine" {
		t.Errorf("ByHash = %+v, %v", got, err)
	}
	unknown := strings.Repeat("0", 64)
	if _, err := store.ByHash(ctx, unknown); !errors.Is(err, edge.ErrNoApplicationKey) {
		t.Errorf("an unknown key = %v; want edge.ErrNoApplicationKey", err)
	}
	if _, err := store.ByID(ctx, strings.Repeat("0", 32)); !errors.Is(err, edge.ErrNoApplicationKey) {
		t.Errorf("an unknown id = %v; want edge.ErrNoApplicationKey", err)
	}

	if v, err := store.Application(ctx, mine.ID, k.ID); err != nil || v.Name != "mine" || v.KeyPrefix != "bak_abcdefgh" {
		t.Errorf("the key's own application = %+v, %v", v, err)
	}
	if _, err := store.Application(ctx, theirs.ID, k.ID); !errors.Is(err, api.ErrNoApplication) {
		t.Errorf("another application through this key = %v; want api.ErrNoApplication", err)
	}

	if _, err := a.RevokeApplicationKey(ctx, k.ID, alloc.ApplicationKeyRevoked, "operator test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Application(ctx, mine.ID, k.ID); !errors.Is(err, api.ErrNoApplication) {
		t.Errorf("a revoked key's application = %v; want api.ErrNoApplication", err)
	}
	ended, err := store.EndedSince(ctx, time.Now().Add(-time.Minute), "", 10)
	if err != nil || len(ended) != 1 || ended[0].ID != k.ID {
		t.Errorf("EndedSince = %+v, %v", ended, err)
	}
}

// AN OWNER IS ONE OF THE ACCOUNTS THE DEPLOYMENT SERVES, refused before GitHub is
// asked anything otherwise.
func TestAnApplicationsOwnerIsAServedAccount(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{GitHub: &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2}}
	_, err := ResolveServedOwner(t.Context(), cfg, "globex")
	if err == nil || !strings.Contains(err.Error(), "not an account this deployment serves") ||
		!strings.Contains(err.Error(), "acme") {
		t.Errorf("an unserved owner = %v", err)
	}
}

// AN OWNER IS PROVED THROUGH ANY INSTALLATION THAT SERVES IT: the first target
// serving the login whose installation cannot be reached is passed over for the
// next, so the configuration's order never decides whether it registers.
func TestAnOwnerIsProvedThroughAnyInstallationServingIt(t *testing.T) {
	dir := t.TempDir()
	keyPath, otherKey := filepath.Join(dir, "app.pem"), filepath.Join(dir, "other.pem")
	for _, p := range []string{keyPath, otherKey} {
		if err := os.WriteFile(p, []byte(testPrivateKey(t)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(dir, "billet.yaml")
	body := `
server:
  listen: 127.0.0.1:7717
  state_dir: ` + filepath.Join(dir, "state") + `
  max_vcpu: 8
  max_memory: 32GiB
github:
  repository: acme/widgets
  app_id: 1
  installation_id: 2
  private_key_path: ` + keyPath + `
targets:
  - name: gadgets
    repository: acme/gadgets
    app_id: 5
    installation_id: 3
    private_key_path: ` + otherKey + `
tiers:
  - label: widgets-2vcpu
    target: default
    provider: docker
    vcpu: 2
    memory: 8GiB
    image: ubuntu:24.04
  - label: gadgets-2vcpu
    target: gadgets
    provider: docker
    vcpu: 2
    memory: 8GiB
    image: ubuntu:24.04
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		asked []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/app/installations/2/access_tokens":
			// THE FIRST TARGET'S INSTALLATION IS SUSPENDED.
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"This installation has been suspended"}`)
		case "/app/installations/3/access_tokens":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"ghs_ownertesttoken","expires_at":%q}`,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case "/users/acme":
			fmt.Fprint(w, `{"id":4242,"login":"acme","type":"Organization"}`)
		case "/installation/repositories":
			fmt.Fprint(w, `{"total_count":1,"repositories":[{"owner":{"id":4242}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	prev := GitHubAPIBase
	GitHubAPIBase = srv.URL
	t.Cleanup(func() { GitHubAPIBase = prev })

	account, err := ResolveServedOwner(t.Context(), cfg, "acme")
	if err != nil || account.ID != 4242 {
		t.Fatalf("the owner through its second installation = %+v, %v", account, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(asked, "/app/installations/2/access_tokens") {
		t.Errorf("the first target's installation was never asked: %v", asked)
	}
}
