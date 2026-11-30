package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/scaleset"
)

// ONE APP, TWO REPOSITORIES, AND EACH TOKEN REACHES ONLY ITS OWN. Built the way
// the control plane builds its clients, from one config whose second repository
// names the first's App, and driven to the request the token exists for: the
// registration token each scale set is provisioned with. An organization target
// beside them keeps the vendored client's own token, which names nothing.
func TestEachTargetOfASharedAppMintsForItsOwnRepository(t *testing.T) {
	fake := fakeactions.New(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "runnergroups"):
			fakeactions.WriteJSON(t, w, fakeactions.ListJSON(map[string]any{
				"id": 1, "name": scaleset.DefaultRunnerGroup, "isDefaultGroup": true,
			}))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "runnerscalesets"):
			fakeactions.WriteJSON(t, w, fakeactions.ListJSON())
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "runnerscalesets"):
			fakeactions.WriteJSON(t, w, fakeactions.ScaleSetJSON(7, "billet-4vcpu", scaleset.DefaultRunnerGroup))
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	for name, value := range map[*string]string{&ScaleSetGitHubURL: fake.URL, &GitHubAPIBase: fake.URL} {
		prev := *name
		*name = value

		t.Cleanup(func() { *name = prev })
	}

	keyPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyPath, []byte(fake.PrivateKeyPEM()), 0o600); err != nil {
		t.Fatalf("write the App key: %v", err)
	}

	cfg := &config.Config{
		Server: &config.ServerConfig{},
		GitHub: &config.GitHubConfig{
			Repository: "someone/widgets", AppID: 12345, InstallationID: 67890, PrivateKeyPath: keyPath,
		},
		Targets: []config.GitHubConfig{
			{Name: "gadgets", Repository: "someone/gadgets", App: config.DefaultTargetName},
			{Name: "acme", Org: "acme", AppID: 555, ClientID: "Iv1.acme", InstallationID: 666, PrivateKeyPath: keyPath},
		},
		// THE SHARER RE-RUNS JOBS, so the installation holds `actions: write`, which
		// the holder's tokens must not carry.
		Tiers: []config.Tier{{Label: "rerun", Target: "gadgets", Retry: &config.TierRetry{Disrupted: 1}}},
	}

	targets, err := NewScaleSetClients(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewScaleSetClients: %v", err)
	}

	type ask struct {
		repositories []string
		permissions  map[string]string
		// issuer is who the App JWT that asked names: billet's own source signs
		// with app_id, the vendored client with client_id.
		issuer string
	}

	want := map[string]ask{
		config.DefaultTargetName: {[]string{"widgets"}, github.Permissions(github.ScopeRepository, github.ActionsRead),
			"12345"},
		"gadgets": {[]string{"gadgets"}, nil, "12345"},
		"acme":    {nil, nil, "Iv1.acme"},
	}

	// EVERY TARGET IS BUILT, the sharer among them, or the loop below asserts
	// nothing about the one this test is for.
	var built []string
	for _, target := range targets {
		built = append(built, target.Config.Name)
	}

	if !slices.Equal(built, []string{config.DefaultTargetName, "gadgets", "acme"}) {
		t.Fatalf("NewScaleSetClients built %v, want every target in config order", built)
	}

	for _, target := range targets {
		before := len(fake.Calls("/access_tokens"))

		if _, err := target.Client.EnsureScaleSet(t.Context(), "billet-4vcpu", "",
			[]string{"billet-4vcpu"}); err != nil {
			t.Fatalf("target %s: EnsureScaleSet: %v", target.Config.Name, err)
		}

		minted := fake.Calls("/access_tokens")[before:]
		if len(minted) != 1 {
			t.Fatalf("target %s minted %d tokens, want one", target.Config.Name, len(minted))
		}

		var scope struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}

		if body := minted[0].Body; body != "" {
			if err := json.Unmarshal([]byte(body), &scope); err != nil {
				t.Fatalf("target %s: the token request %q is not JSON: %v", target.Config.Name, body, err)
			}
		}

		wanted := want[target.Config.Name]

		if !slices.Equal(scope.Repositories, wanted.repositories) {
			t.Errorf("target %s's token was asked for repositories %v, want %v", target.Config.Name,
				scope.Repositories, wanted.repositories)
		}

		if !maps.Equal(scope.Permissions, wanted.permissions) {
			t.Errorf("target %s's token was asked for permissions %v, want %v", target.Config.Name,
				scope.Permissions, wanted.permissions)
		}

		if got := jwtIssuer(t, minted[0].Authorization); got != wanted.issuer {
			t.Errorf("target %s's token was asked for by %q, want %q", target.Config.Name, got, wanted.issuer)
		}

		// THE TOKEN MINTED IS THE ONE THE REGISTRATION CARRIES, so the narrowed
		// source is what the vendored client used and not a token beside it.
		registrations := fake.Calls(target.Config.Path() + "/actions/runners/registration-token")
		if len(registrations) == 0 {
			t.Fatalf("target %s never asked for a registration token at its own path", target.Config.Name)
		}

		if got := registrations[len(registrations)-1].Authorization; got != "Bearer installation-token" {
			t.Errorf("target %s registered with %q, want the installation token it minted", target.Config.Name, got)
		}
	}
}

// ONE INSTALLATION IS ONE GRANT: what verifies it asks the most any target its
// App serves needs, while each target's own tokens ask only their own.
func TestASharedAppsInstallationIsVerifiedForWhatEveryTargetNeeds(t *testing.T) {
	cfg := &config.Config{
		GitHub: &config.GitHubConfig{Repository: "someone/widgets", AppID: 1, InstallationID: 2},
		Targets: []config.GitHubConfig{
			{Name: "gadgets", Repository: "someone/gadgets", App: config.DefaultTargetName},
			{Name: "tools", Repository: "someone/tools", AppID: 3, InstallationID: 4},
		},
		Tiers: []config.Tier{
			{Label: "rerun", Target: "gadgets", Retry: &config.TierRetry{Disrupted: 1}},
		},
	}

	if got := ActionsAccessOf(cfg, config.DefaultTargetName); got != github.ActionsNone {
		t.Errorf("the holder's own tokens need %v, want none", got)
	}

	for name, want := range map[string]github.ActionsAccess{
		config.DefaultTargetName: github.ActionsWrite,
		"gadgets":                github.ActionsWrite,
		"tools":                  github.ActionsNone,
	} {
		if got := InstallationActionsAccessOf(cfg, name); got != want {
			t.Errorf("target %s's installation is verified for %v, want %v", name, got, want)
		}
	}
}

// ONE KEY FILE PER APP, however many targets it serves.
func TestEachAppsKeyFileIsListedOnce(t *testing.T) {
	cfg := &config.Config{
		Server: &config.ServerConfig{},
		GitHub: &config.GitHubConfig{Repository: "someone/widgets", AppID: 1, InstallationID: 2,
			PrivateKeyPath: "/etc/billet/app.pem"},
		Targets: []config.GitHubConfig{
			{Name: "gadgets", Repository: "someone/gadgets", App: config.DefaultTargetName},
		},
	}

	if got := KeyFilePaths(cfg); !slices.Equal(got, []string{"/etc/billet/app.pem"}) {
		t.Errorf("KeyFilePaths = %v, want the one key once", got)
	}
}

// A SHARED APP'S WIDEST GRANT DOES NOT REACH EVERY REPOSITORY: where its
// installation holds `actions: write` for one target's re-runs, a target that
// re-runs nothing mints with `actions: read`, and the one that does with what the
// installation holds. Without a write anywhere, nothing narrows the permissions.
func TestASharedAppsWriteGrantReachesOnlyTheTargetThatNeedsIt(t *testing.T) {
	cfg := &config.Config{
		GitHub: &config.GitHubConfig{Repository: "someone/widgets", AppID: 1, InstallationID: 2},
		Targets: []config.GitHubConfig{
			{Name: "gadgets", Repository: "someone/gadgets", App: config.DefaultTargetName},
			{Name: "tools", Repository: "someone/tools", AppID: 3, InstallationID: 4},
		},
		Tiers: []config.Tier{
			{Label: "rerun", Target: "gadgets", Retry: &config.TierRetry{Disrupted: 1}},
		},
	}

	for name, want := range map[string]map[string]string{
		config.DefaultTargetName: github.Permissions(github.ScopeRepository, github.ActionsRead),
		"gadgets":                nil,
		"tools":                  nil,
	} {
		target, _ := cfg.GitHubTarget(name)
		scope := KeyTokenScope(cfg, target)

		if !maps.Equal(scope.Permissions, want) {
			t.Errorf("target %s's tokens ask for %v, want %v", name, scope.Permissions, want)
		}

		if !slices.Equal(scope.Repositories, []string{target.RepositoryName()}) {
			t.Errorf("target %s's tokens reach %v, want its own repository", name, scope.Repositories)
		}
	}
}

// jwtIssuer is the `iss` of the App JWT a bearer header carries, read without
// verifying it: the fake proves billet's wiring, not GitHub's auth.
func jwtIssuer(t *testing.T, authorization string) string {
	t.Helper()

	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("the token request carried no JWT: %q", authorization)
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode the JWT's claims: %v", err)
	}

	var claims struct {
		Issuer any `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("parse the JWT's claims: %v", err)
	}

	return fmt.Sprint(claims.Issuer)
}
