package e2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// publicApplicationAccess is the suite's write access for a public repository that declares
// an application: its declaration read anonymously at the commit GitHub names its branch's
// head, and its build tokens stand-ins, which a clone of a public repository never shows
// GitHub, each recorded as revoked.
type publicApplicationAccess struct {
	grantedWriteAccess

	repository, commit string
	declaration        []byte

	mu      sync.Mutex
	minted  int
	revoked int
}

func (a *publicApplicationAccess) ReadGoldenFile(_ context.Context, repository, _ string) (github.GoldenFile, error) {
	return github.GoldenFile{RepositoryID: 7777, Repository: repository, Commit: a.commit, Raw: a.declaration,
		Found: true}, nil
}

func (a *publicApplicationAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.minted++

	return github.NewRepositoryToken("ghs_e2e-public-build-"+time.Now().Format("150405.000000"), time.Now().Add(time.Hour),
		7777, repository), nil
}

func (a *publicApplicationAccess) Revoke(context.Context, github.RepositoryToken) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.revoked++

	return nil
}

// AN APPLICATION'S GOLDEN RESTORES TO A HEALTHY, SIGNED-IN PREVIEW (#518), on a real
// Firecracker host through the control plane: the golden is built from the repository's
// own declaration, its warm stack carried across the fork's barrier and its checkout
// services started from the workspace's checkout; the owner reaches the application's
// preview through the edge, and the application's fixture user signs in to it. It records
// how long each step took.
//
// It builds BILLET_TEST_APPLICATION_REPOSITORY (owner/name, a public repository declaring
// an application whose api answers /healthz, /login and / on its preview port, as
// billet-testbed/ws-reference-app does) at BILLET_TEST_APPLICATION_REF, a branch of it,
// and skips without them or wherever requireRealWorkspaceHost does. Its golden generation's
// agent and billet must be this branch's. Every image, volume, jail and snapshot it makes is
// named for it and removed.
func TestRealFirecrackerApplicationGoldenRestoresToASignedInPreview(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	repository, ref := os.Getenv("BILLET_TEST_APPLICATION_REPOSITORY"), os.Getenv("BILLET_TEST_APPLICATION_REF")
	if repository == "" || ref == "" {
		t.Skip("BILLET_TEST_APPLICATION_REPOSITORY and BILLET_TEST_APPLICATION_REF name a public repository declaring " +
			"an application, and a branch of it")
	}

	owner, _, _ := strings.Cut(repository, "/")
	head := lsRemote(t, repository, ref)
	declaration := rawFile(t, repository, head, goldenspec.Path)

	spec, err := goldenspec.Parse(declaration)
	if err != nil {
		t.Fatalf("the repository's declaration: %v", err)
	}

	if spec.Network == nil || len(spec.Network.PreviewPorts) == 0 {
		t.Fatal("the repository's declaration names no preview port")
	}

	previewPort := spec.Network.PreviewPorts[0]
	access := &publicApplicationAccess{repository: repository, commit: head, declaration: declaration}

	var (
		current provider.Provider
		// base is the provider unwrapped, which cleanup destroys through, past any hold.
		base     provider.Provider
		computes []string
		volumes  []string
		golden   workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, compute := range computes {
			if base != nil {
				if _, err := base.Destroy(ctx, provider.InstanceName(compute)); err != nil {
					t.Logf("cleanup: destroy a workspace's VMM: %v", err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		for _, volume := range volumes {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	// A FAILED BUILDER KEPT FOR ITS LOG, when BILLET_TEST_KEEP_FAILED_BUILDER asks: the
	// destroy of a builder whose golden the ledger says failed waits ten minutes, so its root
	// disk can be read where it is mapped; a golden that publishes is never held up.
	var (
		keepBuilder atomic.Value
		failed      atomic.Pointer[func() bool]
	)

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)
		base = current

		if fc, ok := current.(*firecracker.Provider); ok && os.Getenv("BILLET_TEST_KEEP_FAILED_BUILDER") != "" {
			current = keptBuilder{Provider: fc, t: t, keep: &keepBuilder, failed: &failed}
		}

		return current
	}

	// THE EDGE, as the owner's browser reaches it: a sign-in GitHub stand-in, the control
	// plane's and the previews' certificates, and one listener every name dials.
	gh := newSignInGitHub(t, repository)
	edgeCert, edgeKey, pool := edgeCertificate(t)
	previewCert, previewKey := wildcardCertificate(t, pool, "*."+previewsDomain)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-sign-in-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	addr := ln.Addr().String()
	_, port, _ := net.SplitHostPort(addr) //nolint:errcheck // a listener's own address splits
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(c *config.Config) {
			c.GitHub = &config.GitHubConfig{Org: owner, AppID: 12345, InstallationID: 67890}
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 4, MaxMemory: 4 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: spec.Build.Hosts()},
					PreviewPorts: spec.Network.PreviewPorts},
			}
			c.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:    &config.EdgeTLSConfig{CertFile: edgeCert, KeyFile: edgeKey},
				GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Previews: &config.EdgePreviewsConfig{Domain: previewsDomain,
					TLS: &config.EdgeTLSConfig{CertFile: previewCert, KeyFile: previewKey}}}
		}))
	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	// THE GOLDEN, BUILT FROM THE DECLARATION.
	began := time.Now()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: repository, Image: env.image, VCPU: 4, Memory: 4 * config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{Ref: ref})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g
	keepBuilder.Store(provider.InstanceName(g.BuilderCompute))

	// THE BUILDER DESTROYED AT CLEANUP whatever became of the build, its id read once here.
	computes = append(computes, g.BuilderCompute)

	goldenID := g.ID
	goldenFailed := func() bool {
		got, err := s.alloc.Golden(context.WithoutCancel(t.Context()), goldenID)

		return err == nil && got.State == workspace.GoldenFailed
	}
	failed.Store(&goldenFailed)

	if g.Application == "" || g.ApplicationCommit != head {
		t.Fatalf("the golden records the application %q at %q, want the declaration at %s", g.Application,
			g.ApplicationCommit, head)
	}

	waitUntilWithin(t, 40*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		if got.State == workspace.GoldenFailed {
			if os.Getenv("BILLET_TEST_KEEP_FAILED_BUILDER") != "" {
				t.Logf("KEEPING the failed builder %s for ten minutes", got.BuilderCompute)
				time.Sleep(10 * time.Minute)
			}

			t.Fatalf("the golden failed: %s", got.Detail)
		}

		return got.State == workspace.GoldenPublished
	})

	built := time.Since(began)
	t.Logf("MEASURED: the application's golden was built and published in %s", built.Round(time.Second))

	access.mu.Lock()
	minted, revoked := access.minted, access.revoked
	access.mu.Unlock()

	if minted == 0 || revoked < minted {
		t.Errorf("the build minted %d tokens and revoked %d, want every one minted revoked", minted, revoked)
	}

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	client := &http.Client{Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer

				return d.DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	b := &browser{t: t, origin: origin, client: client}

	status, session := b.signIn()
	if status != http.StatusSeeOther || session == nil {
		t.Fatalf("the owner's sign-in: %d, session %v", status, session)
	}

	// TWO WORKSPACES OF THE ONE GOLDEN, each to a healthy, signed-in preview, and what
	// identifies each one's stack, compared.
	var seen []map[string]string

	for _, name := range []string{"a0-first", "a0-second"} {
		requested := time.Now()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: owner, Repository: repository, Name: name, GoldenID: golden.ID,
			By: "octocat", Ref: ref,
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)

		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.ID+" to run", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
		})

		running := time.Since(requested)

		previewOrigin := "https://p" + strconv.Itoa(int(previewPort)) + "-" + ws.ID + "." + previewsDomain + ":" + port
		preview := previewSession(t, client, previewOrigin, session)

		// HEALTHY AS ITS OWN API SAYS, through the preview.
		waitUntilWithin(t, 10*time.Minute, "workspace "+ws.ID+"'s stack to be healthy", func() bool {
			return fetchQuiet(client, previewOrigin+"/healthz", preview) == http.StatusOK
		})

		healthy := time.Since(requested)

		// THE FIXTURE USER SIGNS IN, and sees what only a signed-in user sees.
		signedIn := signInToApplication(t, client, previewOrigin, preview)

		t.Logf("MEASURED: workspace %s (%s) ran %s and its stack answered healthy through its preview %s after "+
			"the create was asked; its fixture user signed in: %s", name, ws.ID, running.Round(time.Second),
			healthy.Round(time.Second), signedIn)

		if signedIn != "demo" {
			t.Errorf("workspace %s's application says it is signed in as %q, want demo", name, signedIn)
		}

		ids := stackIDs(t, client, previewOrigin, preview)
		t.Logf("MEASURED: workspace %s's stack says %v", name, ids)

		seen = append(seen, ids)
	}

	// WHAT THE TWO FORKS SHARE: each name the application says is the same in both, or not.
	for _, key := range []string{"postgres_system_identifier", "postgres_address", "valkey_run_id", "valkey_address",
		"api_hostname"} {
		t.Logf("MEASURED: %s is %s across the two forks (%q, %q)", key,
			map[bool]string{true: "the same", false: "different"}[seen[0][key] == seen[1][key]], seen[0][key],
			seen[1][key])
	}
}

// stackIDs is what the application says identifies its stack, read through its preview.
func stackIDs(t *testing.T, client *http.Client, previewOrigin string, preview *http.Cookie) map[string]string {
	t.Helper()

	got := fetch(t, client, previewOrigin+"/ids", preview)

	var ids map[string]string
	if got.StatusCode != http.StatusOK || json.Unmarshal(got.Body, &ids) != nil {
		t.Fatalf("the application's ids answered %d: %q", got.StatusCode, got.Body)
	}

	// EVERY ONE SAID, so two that are missing are never read as the same.
	for _, key := range []string{"postgres_system_identifier", "postgres_address", "valkey_run_id", "valkey_address",
		"api_hostname"} {
		if ids[key] == "" {
			t.Fatalf("the application's ids say nothing of %s: %q", key, got.Body)
		}
	}

	return ids
}

// keptBuilder is the firecracker provider whose destroy of the golden's builder waits ten
// minutes, for its root disk to be read while it is still mapped.
type keptBuilder struct {
	*firecracker.Provider

	t      *testing.T
	keep   *atomic.Value
	failed *atomic.Pointer[func() bool]
}

func (k keptBuilder) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	failed := k.failed.Load()

	if name, ok := k.keep.Load().(string); ok && name == id && failed != nil && (*failed)() {
		k.t.Logf("KEEPING builder %s ten minutes before its destroy", id)

		select {
		case <-time.After(10 * time.Minute):
		case <-ctx.Done():
		}
	}

	return k.Provider.Destroy(ctx, id)
}

// rawFile is path at commit in a public repository, read anonymously through git, which
// reaches github.com from the sandbox as the guest's clone does.
func rawFile(t *testing.T, repository, commit, path string) []byte {
	t.Helper()

	dir := t.TempDir()

	for _, args := range [][]string{
		{"init", "--quiet", dir},
		{"-C", dir, "fetch", "--quiet", "--depth", "1", "https://github.com/" + repository + ".git", commit},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("read %s at %s: git %s: %v: %s", repository, commit, args[0], err, out)
		}
	}

	cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "show", commit+":"+path)

	body, err := cmd.Output()
	if err != nil || len(body) > goldenspec.MaxFile {
		t.Fatalf("read %s's %s at %s: %v", repository, path, commit, err)
	}

	return body
}

// previewSession is the owner's preview session on previewOrigin, handed off from the
// control plane's session by a single-use code.
func previewSession(t *testing.T, client *http.Client, previewOrigin string, session *http.Cookie) *http.Cookie {
	t.Helper()

	var preview *http.Cookie

	waitUntilWithin(t, 2*time.Minute, "a preview session on "+previewOrigin, func() bool {
		first := fetch(t, client, previewOrigin+"/")

		var handoff *http.Cookie

		for _, c := range first.cookies {
			if strings.HasPrefix(c.Name, "__Host-billet-preview-handoff-") {
				handoff = c
			}
		}

		if first.StatusCode != http.StatusSeeOther || handoff == nil {
			return false
		}

		authorized := fetch(t, client, first.Header.Get("Location"), session)
		if authorized.StatusCode != http.StatusSeeOther {
			return false
		}

		redeemed := fetch(t, client, authorized.Header.Get("Location"), handoff)
		preview = cookieNamed(redeemed, "__Host-billet-preview")

		return preview != nil
	})

	return preview
}

// fetchQuiet is a GET's status, zero for none.
func fetchQuiet(client *http.Client, target string, cookies ...*http.Cookie) int {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return 0
	}

	for _, c := range cookies {
		req.AddCookie(c)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0
	}

	_, _ = io.Copy(io.Discard, resp.Body) //nolint:errcheck // drained to reuse the connection; its status was read
	_ = resp.Body.Close()

	return resp.StatusCode
}

// signInToApplication signs the application's fixture user in through the preview and
// answers who its home page says is signed in.
func signInToApplication(t *testing.T, client *http.Client, previewOrigin string, preview *http.Cookie) string {
	t.Helper()

	form := url.Values{"username": {"demo"}, "password": {"demo-password-not-a-secret"}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, previewOrigin+"/login",
		strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(preview)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("sign in to the application: %v", err)
	}

	_, _ = io.Copy(io.Discard, resp.Body) //nolint:errcheck // drained to reuse the connection; its status was read
	_ = resp.Body.Close()

	var app *http.Cookie

	for _, c := range resp.Cookies() {
		if c.Name == "session" {
			app = c
		}
	}

	if resp.StatusCode != http.StatusSeeOther || app == nil {
		t.Fatalf("the application's sign-in answered %d, its session %v", resp.StatusCode, app)
	}

	home := fetch(t, client, previewOrigin+"/", preview, app)

	_, after, found := strings.Cut(string(home.Body), "Signed in as <b>")
	if home.StatusCode != http.StatusOK || !found {
		t.Fatalf("the application's home answered %d: %q", home.StatusCode, home.Body)
	}

	who, _, _ := strings.Cut(after, "</b>")

	return who
}
