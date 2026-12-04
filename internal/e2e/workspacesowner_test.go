package e2e

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/ops/ws"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// ownerStack is a workspace stack whose controller serves the edge over HTTPS with
// its authorisation server and MCP on (#517), signing people in through a stand-in
// for the sign-in App that says they see acme/test.
type ownerStack struct {
	*stack
	gh       *signInGitHub
	origin   string
	certPath string
	pool     *x509.CertPool
	// host is the simulated backend's, where a guest's ports are served.
	host *simulated.Host
}

func newOwnerStack(t *testing.T, extra ...stackOpt) *ownerStack {
	t.Helper()

	gh := newSignInGitHub(t, "acme/test")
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
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().String()
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	host := simulated.NewHost()
	gate := &gatedProvider{}
	opts := append(workspaceStackOpts(host, gate), withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{GoldenImages: []string{workspaceImage},
				MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: workspaceAllow},
					PreviewPorts: workspacePorts}}
			c.GitHub = &config.GitHubConfig{Org: "acme", AppID: 12345, InstallationID: 67890}
			c.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:    &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Tokens: &config.EdgeTokensConfig{}}
		}))

	return &ownerStack{stack: newStack(t, append(opts, extra...)...), gh: gh, origin: origin, certPath: certPath,
		pool: pool, host: host}
}

func (o *ownerStack) browser(t *testing.T) *browser {
	t.Helper()

	return &browser{t: t, origin: o.origin, client: &http.Client{Timeout: 10 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: o.pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// post is a form a browser posts from the edge's own page.
func (b *browser) post(path string, form url.Values, cookies ...*http.Cookie) reply {
	b.t.Helper()

	req, err := http.NewRequestWithContext(b.t.Context(), http.MethodPost, b.origin+path,
		strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.origin)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatalf("read POST %s: %v", path, err)
	}

	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: body, cookies: resp.Cookies()}
}

var consentInput = regexp.MustCompile(`<input type="hidden" name="([a-z_]+)" value="([^"]*)">`)

// approve opens an authorization request as the signed-in person, approves it on
// its consent page, and answers where the edge sends the browser.
func (b *browser) approve(authorize string, session *http.Cookie) string {
	b.t.Helper()

	u, err := url.Parse(authorize)
	if err != nil {
		b.t.Fatal(err)
	}
	page := b.get(u.RequestURI(), session)
	if page.StatusCode != http.StatusOK {
		b.t.Fatalf("the consent page: %d %s", page.StatusCode, page.Body)
	}

	form := url.Values{"decision": {"approve"}}
	for _, m := range consentInput.FindAllStringSubmatch(string(page.Body), -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}

	done := b.post("/oauth/authorize", form, session)
	if done.StatusCode != http.StatusSeeOther {
		b.t.Fatalf("the approval: %d %s", done.StatusCode, done.Body)
	}

	return done.Header.Get("Location")
}

// lockedBuffer is what a command writes while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

var printedStart = regexp.MustCompile(`http://127\.0\.0\.1:\d+/start\?key=\S+`)

// openStart opens a login's one-shot address as a browser would, once, and
// answers the authorization request it sends the browser on to.
func openStart(t *testing.T, start string) string {
	t.Helper()

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := noFollow.Get(start) //nolint:noctx // a test's browser
	if err != nil {
		t.Fatalf("open the login's address: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the login's address answered %d", resp.StatusCode)
	}

	return resp.Header.Get("Location")
}

// wsEnv is the person's terminal: a configuration directory of its own.
func wsEnv(t *testing.T, out io.Writer) cli.Env {
	t.Helper()

	dir := t.TempDir()

	return cli.Env{Stdout: out, Stderr: out, Stdin: strings.NewReader(""), Getenv: func(k string) string {
		if k == "BILLET_WS_CONFIG_DIR" {
			return dir
		}

		return ""
	}}
}

// wsRun runs `billet ws` and answers what it printed.
func wsRun(t *testing.T, env cli.Env, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer
	env.Stdout, env.Stderr = &out, &out
	err := ws.Run(t.Context(), env, args)

	return out.String(), err
}

// A WORKSPACE IS CREATED, LISTED AND REMOVED FROM THE CLI AND FROM AN MCP CLIENT
// (#517's done-when), through the edge of the real assembled control plane over
// HTTPS, on the simulated backend: the person signs `billet ws` in through the
// edge's authorisation server in a browser, then creates, lists and removes a
// workspace that runs and is released; an MCP client registers itself, is
// approved by the person, and does the same with its own token; another person
// sees none of it; and a revoked token is refused on its next call.
func TestAWorkspaceIsCreatedListedAndRemovedFromTheCLIAndMCP(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)
	before := usedVCPU(t, o.stack)

	b, session, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "from-the-cli", "--wait",
		"--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}
	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || created.State != string(workspace.StateRunning) {
		t.Fatalf("ws new printed %s", printed)
	}
	if got := usedVCPU(t, o.stack); got != before+workspaceVCPU {
		t.Errorf("the CLI's workspace charges %d vCPU, want %d", got-before, workspaceVCPU)
	}
	row := workspaceIn(t, o.stack, created.ID)
	if row.OwnerID != 1001 || row.CreatedBy != "octocat" {
		t.Errorf("the workspace was recorded for %d by %q", row.OwnerID, row.CreatedBy)
	}

	if listed, err := wsRun(t, env, "ls"); err != nil || !strings.Contains(listed, created.ID) ||
		!strings.Contains(listed, "from-the-cli") {
		t.Errorf("ws ls: %v\n%s", err, listed)
	}

	// AN MCP CLIENT REGISTERS ITSELF AND IS APPROVED BY THE PERSON.
	tok := o.mcpToken(t, b, session)
	mcp := o.mcpSession(t, tok)

	var other api.WorkspaceResponse
	structuredInto(t, callTool(t, mcp, "create_workspace", map[string]any{"repository": "acme/test",
		"name": "from-mcp"}), &other)
	awaitWorkspace(t, o.stack, other.ID, workspace.StateRunning)

	var list api.WorkspaceList
	structuredInto(t, callTool(t, mcp, "list_workspaces", nil), &list)
	if len(list.Workspaces) != 2 {
		t.Errorf("MCP lists %d workspaces, want the CLI's and its own", len(list.Workspaces))
	}

	// ANOTHER PERSON SEES NONE OF IT, through the CLI or MCP.
	o.gh.as("hubot", 2002)
	status, theirs := b.signIn()
	if status != http.StatusSeeOther || theirs == nil {
		t.Fatalf("hubot's sign-in: %d", status)
	}
	hubot := o.mcpSession(t, o.mcpToken(t, b, theirs))
	var theirList api.WorkspaceList
	structuredInto(t, callTool(t, hubot, "list_workspaces", nil), &theirList)
	if len(theirList.Workspaces) != 0 {
		t.Errorf("another person lists %d workspaces, octocat's among them", len(theirList.Workspaces))
	}
	if res := callTool(t, hubot, "get_workspace", map[string]any{"id": created.ID}); !res.IsError ||
		!strings.Contains(toolText(res), "no such workspace") {
		t.Errorf("another person opened octocat's workspace: %+v", res)
	}
	if res := callTool(t, hubot, "remove_workspace", map[string]any{"id": other.ID}); !res.IsError ||
		!strings.Contains(toolText(res), "no such workspace") {
		t.Errorf("another person removed octocat's workspace: %+v", res)
	}

	// NOT REMOVED WHILE ITS CHECKOUT CANNOT BE READ: neither guest serves its checkout
	// (#1039), so a removal without discard is could-not-tell, and refused, from the CLI
	// and from MCP alike.
	if printed, err := wsRun(t, env, "rm", created.ID); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("ws rm without --discard: %v\n%s", err, printed)
	}
	if res := callTool(t, mcp, "remove_workspace", map[string]any{"id": other.ID}); !res.IsError ||
		!strings.Contains(toolText(res), "could not be read") {
		t.Fatalf("MCP remove without discard: %+v", res)
	}

	// REMOVED FROM THE CLI AND FROM MCP WITH DISCARD, AND THE CAPACITY BACK ON PROOF.
	if printed, err := wsRun(t, env, "rm", created.ID, "--discard", "--wait", "--timeout", "2m"); err != nil ||
		!strings.Contains(printed, "destroyed") {
		t.Fatalf("ws rm --discard: %v\n%s", err, printed)
	}
	if res := callTool(t, mcp, "remove_workspace", map[string]any{"id": other.ID, "discard": true}); res.IsError {
		t.Fatalf("MCP remove with discard: %+v", res)
	}
	awaitWorkspace(t, o.stack, other.ID, workspace.StateDestroyed)
	waitUntil(t, "the capacity to come back", func() bool { return usedVCPU(t, o.stack) == before })

	// A REVOKED TOKEN IS REFUSED ON ITS NEXT CALL.
	grants, err := o.alloc.EdgeTokens(t.Context(), time.Now(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := range grants {
		if grants[i].Resource == o.origin+"/mcp" && grants[i].SubjectID == "1001" {
			if _, err := o.alloc.EndEdgeToken(t.Context(), grants[i].ID, "revoked", "operator"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := mcp.CallTool(t.Context(), &sdk.CallToolParams{Name: "list_workspaces"}); err == nil ||
		!strings.Contains(err.Error(), "401") && !strings.Contains(strings.ToLower(err.Error()), "unauthorized") {
		t.Errorf("a revoked token's call answered %v; want the edge's 401", err)
	}

	// LOGOUT ENDS THE COMMAND LINE'S GRANT AT THE REAL EDGE, which the command takes
	// as ended: the edge's own answer to a revocation is one it reads as that.
	printed, err = wsRun(t, env, "logout")
	if err != nil || strings.Contains(printed, "could not be told") || strings.Contains(printed, "not known") {
		t.Fatalf("ws logout: %v\n%s", err, printed)
	}
	standing, err := o.alloc.EdgeTokens(t.Context(), time.Now(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := range standing {
		if standing[i].Resource == o.origin+"/api/v1" && standing[i].SubjectID == "1001" {
			t.Errorf("the command line's grant %s still stands after logout", standing[i].ID)
		}
	}
	if _, err := wsRun(t, env, "ls"); err == nil {
		t.Error("ws ls answered after logout")
	}
}

// signedInCLI signs octocat in at the edge in a browser, and `billet ws login` through
// that browser: the command prints the address, the person approves it, and the edge
// sends the code to the command's loopback. It answers the browser, its session and the
// command's environment.
func (o *ownerStack) signedInCLI(t *testing.T) (*browser, *http.Cookie, cli.Env) {
	t.Helper()

	b := o.browser(t)
	status, session := b.signIn()
	if status != http.StatusSeeOther || session == nil {
		t.Fatalf("octocat's sign-in: %d", status)
	}

	out := &lockedBuffer{}
	env := wsEnv(t, out)
	loginDone := make(chan error, 1)
	go func() {
		loginDone <- ws.Run(t.Context(), env, []string{"login", "--server", o.origin, "--ca-file", o.certPath,
			"--no-browser"})
	}()

	var start string
	waitUntil(t, "login to print the address", func() bool {
		start = printedStart.FindString(out.String())

		return start != ""
	})
	back := b.approve(openStart(t, start), session)
	resp, err := http.Get(back) //nolint:noctx // the person's browser following the edge's redirect
	if err != nil {
		t.Fatalf("the browser returning to the command: %v", err)
	}
	_ = resp.Body.Close()
	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatalf("login: %v\n%s", err, out)
		}
	case <-time.After(time.Minute):
		t.Fatalf("login did not end after its approval:\n%s", out)
	}

	return b, session, env
}

// mcpToken registers an MCP client, has the signed-in person approve it, and
// exchanges the code for its token.
func (o *ownerStack) mcpToken(t *testing.T, b *browser, session *http.Cookie) string {
	t.Helper()

	reg, err := json.Marshal(map[string]any{"client_name": "an assistant", "redirect_uris": []string{"https://client.test/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := b.client.Post(o.origin+"/oauth/register", "application/json", bytes.NewReader(reg)) //nolint:noctx // a test's client
	if err != nil {
		t.Fatal(err)
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&client); err != nil || client.ClientID == "" {
		t.Fatalf("registration: %d %v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	verifier, err := webauth.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {"https://client.test/cb"},
		"code_challenge": {webauth.Challenge(verifier)}, "code_challenge_method": {"S256"}, "state": {"s1"},
		"resource": {o.origin + "/mcp"}, "scope": {"workspaces"}}
	back, err := url.Parse(b.approve(o.origin+"/oauth/authorize?"+q.Encode(), session))
	if err != nil || back.Query().Get("code") == "" {
		t.Fatalf("the approval sent %v, %v", back, err)
	}

	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")},
		"client_id": {client.ClientID}, "redirect_uri": {"https://client.test/cb"}, "code_verifier": {verifier.Reveal()}}
	tr, err := b.client.PostForm(o.origin+"/oauth/token", form) //nolint:noctx // a test's client
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Body.Close()
	var tok struct {
		Access string `json:"access_token"`
	}
	if err := json.NewDecoder(tr.Body).Decode(&tok); err != nil || tok.Access == "" {
		t.Fatalf("the exchange: %d %v", tr.StatusCode, err)
	}

	return tok.Access
}

// bearerTransport puts a token on every request an MCP client makes.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	return b.base.RoundTrip(r)
}

func (o *ownerStack) mcpSession(t *testing.T, token string) *sdk.ClientSession {
	t.Helper()

	c := sdk.NewClient(&sdk.Implementation{Name: "e2e", Version: "1"}, nil)
	cs, err := c.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: o.origin + "/mcp", MaxRetries: -1,
		DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: bearerTransport{token: token,
			base: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: o.pool, MinVersion: tls.VersionTLS12}}}}}, nil)
	if err != nil {
		t.Fatalf("connect to MCP: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	return cs
}

func callTool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()

	res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	return res
}

func structuredInto(t *testing.T, res *sdk.CallToolResult, into any) {
	t.Helper()

	if res.IsError {
		t.Fatalf("the tool refused: %+v", res.Content)
	}
	body, err := json.Marshal(res.StructuredContent)
	if err != nil || json.Unmarshal(body, into) != nil {
		t.Fatalf("the structured content is %v", res.StructuredContent)
	}
}

// toolText is a tool result's text.
func toolText(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}

	return b.String()
}
