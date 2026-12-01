package e2e

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/ops/fleetops"
)

// AN APPLICATION'S KEY REACHES THE API OF THE CONTROL PLANE AS IT IS ASSEMBLED
// (#1025): an operator makes it with the command, the edge the controller serves
// over HTTPS takes it as the application and nobody else, a person's route refuses
// it, and once the operator revokes it the next request is refused.
func TestAnApplicationsKeyReachesTheAssembledEdgeUntilItIsRevoked(t *testing.T) {
	gh := newSignInGitHub(t, "acme/billet-test")
	certPath, keyPath, pool := edgeCertificate(t)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-sign-in-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			_ = err
		}
	})
	addr := ln.Addr().String()
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	s, _, _ := simulatedStack(t, overTheWire, withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(cfg *config.Config) {
			cfg.GitHub = &config.GitHubConfig{Org: "acme", AppID: 12345, InstallationID: 67890}
			cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:          &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				GitHub:       &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Applications: &config.EdgeApplicationsConfig{}}
		}))

	stop := s.run(t)
	defer stop()

	client := &http.Client{Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	call := func(path, key string) (int, []byte) {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}

		return resp.StatusCode, body
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		if code, _ := call("/healthz", ""); code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the controller never served its edge")
		}
		time.Sleep(50 * time.Millisecond)
	}

	app, err := s.alloc.CreateApplication(t.Context(), alloc.NewApplication{Name: "backend",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1000, ConcurrentSessions: 5, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 100_000, ConcurrentSessions: 1000, SessionsPerMinute: 600},
		By:       "operator e2e"})
	if err != nil {
		t.Fatal(err)
	}

	operator := operatorConfig(t, s.dir)
	run := func(stdin string, args ...string) string {
		t.Helper()

		var out bytes.Buffer
		env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(stdin), Getenv: os.Getenv}
		if err := fleetops.Applications(t.Context(), env, append(args, "--config", operator)); err != nil {
			t.Fatalf("billet applications %s: %v", strings.Join(args, " "), err)
		}

		return out.String()
	}
	key := strings.TrimSpace(run("", "keys", "create", app.ID, "--scopes", "browser:sessions"))

	code, body := call("/api/v1/application", key)
	var got struct {
		ID, Name string
		Key      struct {
			Prefix string
			Scopes []string
		}
	}
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || got.ID != app.ID || got.Name != "backend" ||
		strings.Join(got.Key.Scopes, " ") != "browser:sessions" {
		t.Fatalf("the key at its application's route: %d %s", code, body)
	}
	// THE ANSWER LISTS THE KEY BY ITS PREFIX, the key's own first characters, and
	// never carries the key.
	if !strings.HasPrefix(key, got.Key.Prefix) || len(got.Key.Prefix) != len("bak_")+8 ||
		strings.Contains(string(body), key) {
		t.Errorf("the answer shows the key as %q: %s", got.Key.Prefix, body)
	}
	if code, body := call("/api/v1/jobs", key); code != http.StatusForbidden ||
		!strings.Contains(string(body), "an application's key acts for its application") {
		t.Errorf("the key at a person's route: %d %s", code, body)
	}

	run(key+"\n", "keys", "revoke", "--stdin")
	if code, body := call("/api/v1/application", key); code != http.StatusUnauthorized {
		t.Errorf("a revoked key's next request: %d %s", code, body)
	}
	// THE EDGE REFUSES IT, NOT ONLY THE ROUTE: a key that got past the edge would be
	// answered 403 at a person's route, never 401.
	if code, body := call("/api/v1/jobs", key); code != http.StatusUnauthorized {
		t.Errorf("a revoked key at a person's route: %d %s", code, body)
	}
}
