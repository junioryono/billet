package host

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
)

// withWorkspacesApp adds a workspaces App (id 777) to the fixture's github block,
// its key written unless missing is set.
func withWorkspacesApp(t *testing.T, cfgPath string, missing bool) string {
	t.Helper()

	return withWorkspacesAppMode(t, cfgPath, missing, 0o600)
}

// withWorkspacesAppMode is withWorkspacesApp with the key written at mode.
func withWorkspacesAppMode(t *testing.T, cfgPath string, missing bool, mode os.FileMode) string {
	t.Helper()

	keyPath := filepath.Join(filepath.Dir(cfgPath), "app-private-key-workspaces.pem")

	if !missing {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(keyPath, mode); err != nil {
			t.Fatal(err)
		}
	}

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "tiers:\n", "  workspaces_app:\n    app_id: 777\n"+
		"    installation_id: 888\n    private_key_path: "+keyPath+"\ntiers:\n", 1)
	if edited == string(body) {
		t.Fatal("the fixture has no tiers block to add the workspaces App before")
	}

	if err := os.WriteFile(cfgPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfgPath
}

// issuer is the App id a request's JWT was signed for.
func issuer(r *http.Request) string {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}

	var claims struct {
		Iss any `json:"iss"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}

	return fmt.Sprint(claims.Iss)
}

// eachApp answers the runner App exactly and the workspaces App with workspaces.
func eachApp(workspaces http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if issuer(r) == "777" {
			workspaces(w, r)

			return
		}

		exactInstallation(w, r)
	}
}

func TestTheCheckProvesEachTargetsWorkspacesApp(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")

	for _, tc := range []struct {
		name       string
		mode       os.FileMode
		missingKey bool
		workspaces http.HandlerFunc
		want       string
		fails      bool
	}{
		{name: "an exact installation is verified", want: "workspaces  verified: installation 888",
			workspaces: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"id": 888, "permissions": {"metadata": "read", "contents": "write",
					"pull_requests": "write"}}`)
			}},
		{name: "more than a workspace needs fails the check", want: "workspaces  FAILED", fails: true,
			workspaces: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"id": 888, "permissions": {"metadata": "read", "contents": "write",
					"pull_requests": "write", "administration": "write"}}`)
			}},
		{name: "an unreachable GitHub is said and decides nothing", want: "workspaces  UNVERIFIED",
			workspaces: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }},
		{name: "a key others can read fails the check", mode: 0o644, want: "workspaces  FAILED", fails: true,
			workspaces: func(w http.ResponseWriter, _ *http.Request) {
				t.Error("GitHub was asked about a workspaces App whose key is refused")
				w.WriteHeader(http.StatusInternalServerError)
			}},
		{name: "a missing key is said and stops no runner", missingKey: true, want: "workspaces  key missing at",
			workspaces: func(w http.ResponseWriter, _ *http.Request) {
				t.Error("GitHub was asked about a workspaces App whose key is missing")
				w.WriteHeader(http.StatusInternalServerError)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == 0 {
				mode = 0o600
			}

			cfgPath := withWorkspacesAppMode(t, checkConfigFixture(t), tc.missingKey, mode)
			pointGitHubAt(t, eachApp(tc.workspaces))

			var (
				report checkReport
				err    error
			)

			out := capture(t, func() {
				report, err = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
			})

			if (err != nil) != tc.fails {
				t.Fatalf("the check returned %v, want failure %v:\n%s", err, tc.fails, out)
			}

			if !strings.Contains(out, tc.want) {
				t.Errorf("the check does not say %q:\n%s", tc.want, out)
			}

			// THE RUNNER APP'S VERDICT IS ITS OWN, whatever the workspaces App's is.
			if report.github != githubVerified {
				t.Errorf("the runner App's verdict is %s, want verified:\n%s", report.github, out)
			}
		})
	}
}

// DURING MAINTENANCE NOTHING IS ASKED OF GITHUB about a workspaces App, as nothing is
// about the runner App.
func TestAMaintenanceCheckAsksNothingOfTheWorkspacesApp(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := withWorkspacesApp(t, checkConfigFixture(t), false)
	pointGitHubAt(t, eachApp(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("GitHub was asked about the workspaces App during maintenance")
		w.WriteHeader(http.StatusInternalServerError)
	}))

	var err error

	out := capture(t, func() {
		_, err = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
	})
	if err != nil {
		t.Fatalf("the check failed: %v\n%s", err, out)
	}

	if !strings.Contains(out, "workspaces  (verification skipped during maintenance)") {
		t.Errorf("the check does not say the workspaces App was skipped:\n%s", out)
	}
}

// A WORKSPACES APP'S FAILURE HIDES NO OTHER: with a runner group missing too, both
// reach the caller.
func TestAWorkspacesFailureHidesNoRunnerGroupFailure(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")

	cfgPath := withWorkspacesApp(t, checkConfigFixture(t), false)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"stub","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case strings.HasSuffix(r.URL.Path, "/actions/runner-groups"):
			_, _ = fmt.Fprint(w, `{"runner_groups":[]}`)
		case issuer(r) == "777":
			_, _ = fmt.Fprint(w, `{"id": 888, "permissions": {"metadata": "read", "contents": "write",
				"pull_requests": "write", "administration": "write"}}`)
		default:
			exactInstallation(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	prev := app.GitHubAPIBase
	app.GitHubAPIBase = srv.URL
	t.Cleanup(func() { app.GitHubAPIBase = prev })

	var err error

	out := capture(t, func() {
		_, err = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
	})

	if err == nil || !strings.Contains(err.Error(), "workspaces App") || !strings.Contains(err.Error(), "billet-trial") {
		t.Errorf("the check's error does not carry both failures: %v\n%s", err, out)
	}
}
