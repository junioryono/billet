package app

import (
	"encoding/json"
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
			{Name: "acme", Org: "acme", AppID: 555, InstallationID: 666, PrivateKeyPath: keyPath},
		},
	}

	targets, err := NewScaleSetClients(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewScaleSetClients: %v", err)
	}

	want := map[string][]string{
		config.DefaultTargetName: {"widgets"},
		"gadgets":                {"gadgets"},
		"acme":                   nil,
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
			Repositories []string `json:"repositories"`
		}

		if body := minted[0].Body; body != "" {
			if err := json.Unmarshal([]byte(body), &scope); err != nil {
				t.Fatalf("target %s: the token request %q is not JSON: %v", target.Config.Name, body, err)
			}
		}

		if !slices.Equal(scope.Repositories, want[target.Config.Name]) {
			t.Errorf("target %s's token was asked for repositories %v, want %v", target.Config.Name,
				scope.Repositories, want[target.Config.Name])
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
		if got := AppActionsAccessOf(cfg, name); got != want {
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
