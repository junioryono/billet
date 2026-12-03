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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
)

// THE API'S WRITE OF AN APPLICATION'S EMBED ORIGINS SAYS WHAT IT ANSWERS BY (#1026): its
// own standing key's change is kept and read back; a key revoked, or an application
// removed, is no application (a 401, never a 503).
func TestTheApplicationsStoreSetsEmbedOriginsByAStandingKey(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	store := edgeApplications{a: a, now: time.Now}
	ctx := t.Context()

	app, err := a.CreateApplication(ctx, alloc.NewApplication{Name: "embedder",
		Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		By:       "operator test"})
	if err != nil {
		t.Fatal(err)
	}

	newKey := func(secret string) alloc.ApplicationKey {
		sum := sha256.Sum256([]byte(secret))
		k, err := a.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: app.ID,
			Hash: hex.EncodeToString(sum[:]), Prefix: "bak_" + secret[4:12], Scopes: []string{"browser:embed"},
			By: "operator test"})
		if err != nil {
			t.Fatal(err)
		}

		return k
	}

	k := newKey("bak_embedkey1")

	if got, err := store.SetEmbedOrigins(ctx, app.ID, k.ID, []string{"https://A.example"}, "application"); err != nil ||
		len(got) != 1 || got[0] != "https://a.example" {
		t.Fatalf("the key's own change = %q, %v", got, err)
	}

	if v, err := store.Application(ctx, app.ID, k.ID); err != nil || len(v.EmbedOrigins) != 1 ||
		v.EmbedOrigins[0] != "https://a.example" || v.EmbedOriginsUnreadable {
		t.Errorf("the application read back = %+v, %v", v, err)
	}

	if _, err := a.RevokeApplicationKey(ctx, k.ID, alloc.ApplicationKeyRevoked, "operator test"); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SetEmbedOrigins(ctx, app.ID, k.ID, []string{"https://b.example"}, "application"); !errors.Is(err,
		api.ErrNoApplication) {
		t.Errorf("a revoked key's change = %v; want api.ErrNoApplication", err)
	}

	// THE APPLICATION'S KEYS PAST THEIR BOUND (the first key's change counts among them):
	// the refusal reaches the API whole, for its 429.
	other := newKey("bak_embedkey2")

	for i := range application.EmbedOriginChangesPerMinute - 1 {
		if _, err := store.SetEmbedOrigins(ctx, app.ID, other.ID, []string{fmt.Sprintf("https://n%d.example", i)},
			"application"); err != nil {
			t.Fatalf("change %d: %v", i+1, err)
		}
	}

	var exceeded *application.Exceeded
	if _, err := store.SetEmbedOrigins(ctx, app.ID, other.ID, []string{"https://past.example"},
		"application"); !errors.As(err, &exceeded) || exceeded.Which != application.QuotaEmbedOriginChanges {
		t.Errorf("a change past the bound = %v; want the quota's refusal, whole", err)
	}

	// A REMOVED APPLICATION'S KEYS WENT WITH IT, so its change is no application's (the
	// adapter's ErrApplicationRemoved mapping is for a removal the key outlived).
	if _, err := a.RemoveApplication(ctx, app.ID, "operator test"); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SetEmbedOrigins(ctx, app.ID, other.ID, []string{"https://c.example"}, "application"); !errors.Is(err,
		api.ErrNoApplication) {
		t.Errorf("a removed application's change = %v; want api.ErrNoApplication", err)
	}
}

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
	if got, err := store.ByIDs(ctx, []string{strings.Repeat("0", 32), k.ID}); err != nil || len(got) != 1 ||
		got[0].ID != k.ID {
		t.Errorf("an unknown id beside a key = %+v, %v; want the key alone", got, err)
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

// AN OWNER IS PROVED THROUGH ANY INSTALLATION THAT SERVES IT, and the
// configuration's order never decides: a suspended installation is passed over
// whichever comes first, and an installation contradicting the login refuses
// whichever comes first.
func TestAnOwnerIsProvedThroughAnyInstallationServingIt(t *testing.T) {
	dir := t.TempDir()
	keys := map[int]string{2: filepath.Join(dir, "two.pem"), 3: filepath.Join(dir, "three.pem")}
	for _, p := range keys {
		if err := os.WriteFile(p, []byte(testPrivateKey(t)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configWith := func(first, second int) *config.Config {
		t.Helper()
		body := `
server:
  listen: 127.0.0.1:7717
  state_dir: ` + filepath.Join(dir, "state") + `
  max_vcpu: 8
  max_memory: 32GiB
github:
  repository: acme/widgets
  app_id: ` + strconv.Itoa(first*10) + `
  installation_id: ` + strconv.Itoa(first) + `
  private_key_path: ` + keys[first] + `
targets:
  - name: gadgets
    repository: acme/gadgets
    app_id: ` + strconv.Itoa(second*10) + `
    installation_id: ` + strconv.Itoa(second) + `
    private_key_path: ` + keys[second] + `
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
		path := filepath.Join(dir, "billet.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}

		return cfg
	}

	// serves is the account each installation's first repository belongs to; zero
	// is an installation suspended, and a negative one an installation GitHub
	// answers no account at the login for (renamed between the two reads).
	var (
		mu     sync.Mutex
		serves map[int]int64
		// named is the account GitHub answers at the login through an
		// installation, 4242 when it names none here.
		named map[int]int64
		asked []string
	)
	tokenInst := func(r *http.Request) int {
		auth := r.Header.Get("Authorization")
		inst, err := strconv.Atoi(auth[strings.LastIndex(auth, "ghs_inst")+len("ghs_inst"):])
		if err != nil {
			t.Errorf("%s read without an installation's token", r.URL.Path)
		}

		return inst
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.URL.Path)
		switch {
		case strings.HasPrefix(r.URL.Path, "/app/installations/"):
			inst, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"),
				"/access_tokens"))
			if err != nil {
				t.Errorf("a token asked at %s", r.URL.Path)
			}
			if serves[inst] == 0 {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"This installation has been suspended"}`)

				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"ghs_inst%d","expires_at":%q}`, inst,
				time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case r.URL.Path == "/users/acme":
			inst := tokenInst(r)
			if serves[inst] == -1 {
				w.WriteHeader(http.StatusNotFound)

				return
			}
			id := int64(4242)
			if n, ok := named[inst]; ok {
				id = n
			}
			fmt.Fprintf(w, `{"id":%d,"login":"acme","type":"Organization"}`, id)
		case r.URL.Path == "/installation/repositories":
			if serves[tokenInst(r)] == -2 {
				w.WriteHeader(http.StatusBadGateway)

				return
			}
			fmt.Fprintf(w, `{"total_count":1,"repositories":[{"owner":{"id":%d}}]}`, serves[tokenInst(r)])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	prev := GitHubAPIBase
	GitHubAPIBase = srv.URL
	t.Cleanup(func() { GitHubAPIBase = prev })

	twoNamed := errors.New("GitHub named accounts")
	for _, tc := range []struct {
		name          string
		serves, named map[int]int64
		contradiction error
	}{
		{"one installation suspended", map[int]int64{2: 0, 3: 4242}, nil, nil},
		{"one installation serving another account", map[int]int64{2: 9999, 3: 4242}, nil,
			github.ErrNotInstallationAccount},
		{"one installation finding no account at the login", map[int]int64{2: -1, 3: 4242}, nil,
			github.ErrNoAccount},
		// #1115: GitHub names 7373 at the login through one installation, which then
		// cannot read its repositories; the other proves 4242.
		{"one installation naming another account it cannot prove", map[int]int64{2: -2, 3: 4242},
			map[int]int64{2: 7373}, twoNamed},
	} {
		for _, order := range [][2]int{{2, 3}, {3, 2}} {
			mu.Lock()
			serves, named, asked = tc.serves, tc.named, nil
			mu.Unlock()

			account, err := ResolveServedOwner(t.Context(), configWith(order[0], order[1]), "acme")
			switch {
			case errors.Is(tc.contradiction, twoNamed) && (err == nil || !strings.Contains(err.Error(), twoNamed.Error())):
				t.Errorf("%s, %v first: %+v, %v; want two named accounts refused", tc.name, order[0], account, err)
			case tc.contradiction != nil && !errors.Is(tc.contradiction, twoNamed) && !errors.Is(err, tc.contradiction):
				t.Errorf("%s, %v first: %+v, %v; want the contradiction refused", tc.name, order[0], account, err)
			case tc.contradiction == nil && (err != nil || account.ID != 4242):
				t.Errorf("%s, %v first: %+v, %v; want account 4242", tc.name, order[0], account, err)
			}
			mu.Lock()
			if tc.contradiction == nil && (!slices.Contains(asked, "/app/installations/2/access_tokens") ||
				!slices.Contains(asked, "/app/installations/3/access_tokens")) {
				t.Errorf("%s, %v first: not every installation was asked: %v", tc.name, order[0], asked)
			}
			mu.Unlock()
		}
	}
}
