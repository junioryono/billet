package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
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
