package edge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// memTokens is a token store in memory, which can be made to fail.
type memTokens struct {
	mu      sync.Mutex
	byID    map[string]*tokenRow
	readErr error
	created int
}

type tokenRow struct {
	Token
	access, refresh, previous string
}

func newMemTokens() *memTokens { return &memTokens{byID: map[string]*tokenRow{}} }

func (m *memTokens) Create(_ context.Context, n NewToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.created++
	m.byID[n.ID] = &tokenRow{Token: Token{ID: n.ID, AccessExpiresAt: n.AccessExpiresAt, ClientID: n.ClientID,
		ClientName: n.ClientName, RedirectOrigin: n.RedirectOrigin, GrantType: n.GrantType, Resource: n.Resource,
		Scope: n.Scope, Subject: n.Subject, SubjectID: n.SubjectID, DisplayName: n.DisplayName, CreatedAt: n.CreatedAt,
		ExpiresAt: n.ExpiresAt}, access: n.AccessHash, refresh: n.RefreshHash}

	return nil
}

func (m *memTokens) find(match func(*tokenRow) bool) (*tokenRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readErr != nil {
		return nil, m.readErr
	}
	for _, r := range m.byID {
		if match(r) {
			c := *r

			return &c, nil
		}
	}

	return nil, ErrNoToken
}

func (m *memTokens) ByAccess(_ context.Context, h string) (Token, error) {
	r, err := m.find(func(r *tokenRow) bool { return r.access == h })
	if err != nil {
		return Token{}, err
	}

	return r.Token, nil
}

func (m *memTokens) ByRefresh(_ context.Context, h string) (Token, bool, error) {
	r, err := m.find(func(r *tokenRow) bool { return r.refresh == h || r.previous == h })
	if err != nil {
		return Token{}, false, err
	}

	return r.Token, r.refresh == h, nil
}

func (m *memTokens) ByID(_ context.Context, id string) (Token, error) {
	r, err := m.find(func(r *tokenRow) bool { return r.ID == id })
	if err != nil {
		return Token{}, err
	}

	return r.Token, nil
}

func (m *memTokens) Rotate(_ context.Context, id, presented string, rot Rotation, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byID[id]
	if r == nil || r.refresh != presented || !r.EndedAt.IsZero() || !now.Before(r.ExpiresAt) {
		return false, nil
	}
	r.previous, r.refresh, r.access, r.AccessExpiresAt = r.refresh, rot.RefreshHash, rot.AccessHash, rot.AccessExpiresAt

	return true, nil
}

func (m *memTokens) End(_ context.Context, id, _, _ string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byID[id]
	if r == nil || !r.EndedAt.IsZero() {
		return false, nil
	}
	r.EndedAt = time.Now()

	return true, nil
}

func (m *memTokens) EndOfPerson(_ context.Context, subjectID, _, _ string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, r := range m.byID {
		if r.SubjectID == subjectID && r.EndedAt.IsZero() {
			r.EndedAt = time.Now()
			n++
		}
	}

	return n, nil
}

func (m *memTokens) EndedSince(_ context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []EndedSession
	for _, r := range m.byID {
		if !r.EndedAt.IsZero() && !r.EndedAt.Before(since) && (!r.EndedAt.Equal(since) || r.ID > afterID) {
			out = append(out, EndedSession{ID: r.ID, EndedAt: r.EndedAt})
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}

	return out, nil
}

func (m *memTokens) Forget(context.Context, time.Time) (int64, error) { return 0, nil }

func (m *memTokens) only() *tokenRow {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.byID {
		return r
	}

	return nil
}

// mcpWho stands in for the MCP handler: it answers who the request is for, and at
// ?wait waits until the request ends.
type mcpWho struct {
	entered, ended chan struct{}
}

func (h *mcpWho) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g, ok := webauth.GrantFrom(r.Context())
	if !ok {
		http.Error(w, "no grant", http.StatusInternalServerError)

		return
	}
	if r.URL.Query().Has("wait") {
		h.entered <- struct{}{}
		<-r.Context().Done()
		h.ended <- struct{}{}

		return
	}
	encodeAnswer(w, map[string]any{"subject": g.Principal.Subject, "subject_id": g.Principal.SubjectID,
		"token": g.Principal.TokenID, "resource": g.Resource, "scopes": g.Scopes})
}

// tokenRig is a rig whose edge mints tokens and serves MCP.
type tokenRig struct {
	*rig
	tokens *memTokens
	mcp    *mcpWho
}

func newTokenRig(t *testing.T, now func() time.Time) *tokenRig {
	t.Helper()

	r := &tokenRig{rig: newRig(t, now), tokens: newMemTokens(),
		mcp: &mcpWho{entered: make(chan struct{}, 4), ended: make(chan struct{}, 4)}}
	if now == nil {
		now = r.clock.Now
	}
	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		Issuers: []Issuer{{Route: "corp", Verifier: r.issuer, Grant: webauth.NewScope(nil, []string{"acme/infra"})}},
		API:     r.api, Schema: []byte(`{}`), Now: now, Log: slog.New(slog.DiscardHandler),
		Tokens: &TokenOptions{Store: r.tokens, RefreshLifetime: 720 * time.Hour, MCP: r.mcp}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.srv, r.h = srv, srv.Handler()

	return r
}

// form posts a form to the edge, with edit's headers.
func (r *rig) form(target string, v url.Values, edit func(*http.Request)) *httptestRecorder {
	return r.do(http.MethodPost, target, func(req *http.Request) {
		req.Body = readCloser(v.Encode())
		req.ContentLength = int64(len(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if edit != nil {
			edit(req)
		}
	})
}

// httptestRecorder is the recorder a request through the rig answers with.
type httptestRecorder = httptest.ResponseRecorder

// readCloser is a request body holding s.
func readCloser(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

// register registers a client with redirects, answering its id.
func (r *tokenRig) register(name string, redirects ...string) string {
	r.t.Helper()

	body, err := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects})
	if err != nil {
		r.t.Fatal(err)
	}
	rec := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) {
		req.Body = readCloser(string(body))
		req.Header.Set("Content-Type", "application/json")
	})
	if rec.Code != http.StatusCreated {
		r.t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		r.t.Fatal(err)
	}

	return out.ClientID
}

// authorization is one authorization request a test makes.
type authorization struct {
	client, redirect, state, resource string
	verifier                          webauth.Secret
}

func newAuthorization(t *testing.T, client, redirect, resource string) authorization {
	t.Helper()
	v, err := webauth.NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	return authorization{client: client, redirect: redirect, state: "st-" + string(v)[:8], resource: resource,
		verifier: v}
}

func (a authorization) values() url.Values {
	v := url.Values{"response_type": {"code"}, "client_id": {a.client}, "redirect_uri": {a.redirect},
		"code_challenge": {webauth.Challenge(a.verifier)}, "code_challenge_method": {"S256"},
		"scope": {"workspaces"}, "state": {a.state}}
	if a.resource != "" {
		v.Set("resource", a.resource)
	}

	return v
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([a-z_]+)" value="([^"]*)">`)

// consentFields is the hidden fields a consent page carries, unescaped.
func consentFields(t *testing.T, page string) url.Values {
	t.Helper()
	out := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(page, -1) {
		out.Set(m[1], html.UnescapeString(m[2]))
	}
	if out.Get("form_token") == "" {
		t.Fatalf("the page carries no form token: %s", page)
	}

	return out
}

// approve walks an authorization through its consent page as browser b, and
// answers the code the client is sent.
func (r *tokenRig) approve(b signedIn, a authorization) string {
	r.t.Helper()

	page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send)
	if page.Code != http.StatusOK {
		r.t.Fatalf("authorize: %d %s", page.Code, page.Body)
	}
	fields := consentFields(r.t, page.Body.String())
	fields.Set("decision", "approve")
	rec := r.form("/oauth/authorize", fields, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusSeeOther {
		r.t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	q := mustQuery(r.t, rec.Header().Get("Location"))
	if q.Get("state") != a.state || q.Get("iss") != origin || q.Get("code") == "" {
		r.t.Fatalf("the redirect carries %v", q)
	}

	return q.Get("code")
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Error   string `json:"error"`
}

func (r *tokenRig) token(v url.Values) (int, tokens) {
	rec := r.form("/oauth/token", v, nil)
	var out tokens
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		r.t.Fatalf("the token endpoint answered %d %s", rec.Code, rec.Body)
	}

	return rec.Code, out
}

func (r *tokenRig) exchange(a authorization, code string) (int, tokens) {
	return r.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {a.client},
		"redirect_uri": {a.redirect}, "code_verifier": {a.verifier.Reveal()}})
}

func bearer(tok string) func(*http.Request) {
	return func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+tok) }
}

// THE AUTHORISATION SERVER IS SERVED ONLY WHERE ASKED FOR: an edge without tokens
// has none of its anonymous routes, and one with them describes itself on this
// origin.
func TestTheAuthorisationServerIsServedOnlyWhenAskedFor(t *testing.T) {
	t.Parallel()

	plain := newRig(t, nil)
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp",
		"/oauth/authorize", "/oauth/device"} {
		if rec := plain.do(http.MethodGet, p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("an edge without tokens answers %s with %d", p, rec.Code)
		}
	}
	if rec := plain.do(http.MethodPost, "/oauth/register", nil); rec.Code != http.StatusNotFound {
		t.Errorf("an edge without tokens takes registrations: %d", rec.Code)
	}
	if rec := plain.do(http.MethodPost, "/mcp", nil); rec.Code != http.StatusNotFound {
		t.Errorf("an edge without tokens serves MCP: %d", rec.Code)
	}
	if rec := plain.do(http.MethodGet, "/api/v1/jobs", nil); rec.Header().Get("WWW-Authenticate") != "" {
		t.Error("an edge without tokens names a token server in its challenge")
	}

	r := newTokenRig(t, nil)
	rec := r.do(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body)
	}
	if m["issuer"] != origin || m["token_endpoint"] != origin+"/oauth/token" ||
		fmt.Sprint(m["code_challenge_methods_supported"]) != "[S256]" {
		t.Errorf("the metadata is %v", m)
	}

	prm := r.do(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil)
	if !strings.Contains(prm.Body.String(), `"resource":"`+origin+`/mcp"`) {
		t.Errorf("the MCP resource's metadata is %s", prm.Body)
	}

	none := r.do(http.MethodPost, "/mcp", nil)
	if none.Code != http.StatusUnauthorized || !strings.Contains(none.Header().Get("WWW-Authenticate"),
		`resource_metadata="`+origin+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Errorf("an unauthenticated MCP request: %d, challenge %q", none.Code, none.Header().Get("WWW-Authenticate"))
	}
}

// A REGISTRATION WRITES NOTHING AND IS HELD TO ITS BOUNDS: the client's id is its
// registration, and a redirect a code must not go to is refused.
func TestARegistrationWritesNothingAndIsHeldToItsBounds(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	id := r.register("Claude", "https://claude.ai/api/mcp/auth_callback")
	if !strings.HasPrefix(id, registeredPrefix) || r.tokens.created != 0 || r.store.created != 0 {
		t.Fatalf("a registration gave %q and wrote %d tokens, %d sessions", id, r.tokens.created, r.store.created)
	}
	c, ok := r.srv.clientNamed(id)
	if !ok || c.Name != "Claude" || !c.redirectAllowed("https://claude.ai/api/mcp/auth_callback") ||
		c.redirectAllowed("https://claude.ai/elsewhere") {
		t.Errorf("the client read back is %+v, %v", c, ok)
	}

	for name, body := range map[string]string{
		"http off loopback": `{"redirect_uris":["http://example.com/cb"]}`,
		"a fragment":        `{"redirect_uris":["https://example.com/cb#x"]}`,
		"a user":            `{"redirect_uris":["https://u@example.com/cb"]}`,
		"no redirect":       `{"redirect_uris":[]}`,
		"five redirects":    `{"redirect_uris":["https://a.test/1","https://a.test/2","https://a.test/3","https://a.test/4","https://a.test/5"]}`,
		"a secret":          `{"redirect_uris":["https://a.test/1"],"token_endpoint_auth_method":"client_secret_basic"}`,
		"implicit":          `{"redirect_uris":["https://a.test/1"],"response_types":["token"]}`,
	} {
		rec := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) { req.Body = readCloser(body) })
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: registered with %d", name, rec.Code)
		}
	}

	// A FORGED ID IS HELD TO THE SAME BOUNDS: anyone may write one, and none names
	// a redirect a registration could not.
	forged := registeredPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"n":"x","r":["http://evil.test/cb"]}`))
	if _, ok := r.srv.clientNamed(forged); ok {
		t.Error("a client id naming an http redirect off loopback was read as a client")
	}
}

// AN APPROVAL IS THE SIGNED-IN PERSON'S, MADE ON THIS ORIGIN, AND BOUND TO ITS
// REQUEST: a person with no session is sent to sign in, the consent page's form
// token approves only the request and the session it was shown for, and the
// token minted acts for that person, on the resource approved and nothing else.
func TestAnApprovalIsBoundToItsPersonAndItsRequest(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	client := r.register("Claude", "https://claude.ai/cb")
	a := newAuthorization(t, client, "https://claude.ai/cb", "")

	anon := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), nil)
	if anon.Code != http.StatusFound || !strings.HasPrefix(anon.Header().Get("Location"), origin+"/auth/github/start?return=") {
		t.Fatalf("without a session: %d %s", anon.Code, anon.Header().Get("Location"))
	}

	b := r.signIn()
	page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "https://claude.ai") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "form-action 'self' https://claude.ai") {
		t.Fatalf("the consent page: %d %s %s", page.Code, page.Header().Get("Content-Security-Policy"), page.Body)
	}
	fields := consentFields(t, page.Body.String())
	fields.Set("decision", "approve")

	post := func(f url.Values, who signedIn, origin string) int {
		return r.form("/oauth/authorize", f, func(req *http.Request) {
			who.send(req)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
		}).Code
	}

	if code := post(fields, b, ""); code != http.StatusForbidden {
		t.Errorf("an approval with no Origin: %d", code)
	}
	if code := post(fields, b, "https://evil.test"); code != http.StatusForbidden {
		t.Errorf("an approval from another origin: %d", code)
	}
	other := r.signIn()
	if code := post(fields, other, origin); code != http.StatusForbidden {
		t.Errorf("an approval with another session's page: %d", code)
	}
	changed := url.Values{}
	for k, v := range fields {
		changed[k] = v
	}
	changed.Set("state", "another-state")
	if code := post(changed, b, origin); code != http.StatusForbidden {
		t.Errorf("an approval of another request with this page's token: %d", code)
	}
	if r.tokens.created != 0 {
		t.Fatalf("a refused approval minted %d tokens", r.tokens.created)
	}

	code := r.approve(b, a)
	status, tok := r.exchange(a, code)
	if status != http.StatusOK || !strings.HasPrefix(tok.Access, webauth.AccessTokenPrefix) ||
		!strings.HasPrefix(tok.Refresh, webauth.RefreshTokenPrefix) {
		t.Fatalf("the exchange: %d %+v", status, tok)
	}
	row := r.tokens.only()
	if row.SubjectID != "1001" || row.Subject != "octocat" || row.Resource != origin+"/mcp" ||
		row.access != webauth.HashOf(tok.Access) || row.refresh != webauth.HashOf(tok.Refresh) {
		t.Errorf("the grant kept is %+v", row)
	}

	who := r.do(http.MethodPost, "/mcp", bearer(tok.Access))
	if who.Code != http.StatusOK || !strings.Contains(who.Body.String(), `"token":"`+row.ID+`"`) ||
		!strings.Contains(who.Body.String(), `"subject_id":"1001"`) {
		t.Errorf("MCP with the token: %d %s", who.Code, who.Body)
	}
	if rec := r.do(http.MethodGet, "/api/v1/jobs", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the API with a token approved for MCP: %d", rec.Code)
	}

	deny := newAuthorization(t, client, "https://claude.ai/cb", "")
	dpage := consentFields(t, r.do(http.MethodGet, "/oauth/authorize?"+deny.values().Encode(), b.send).Body.String())
	dpage.Set("decision", "deny")
	drec := r.form("/oauth/authorize", dpage, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })
	if q := mustQuery(t, drec.Header().Get("Location")); q.Get("error") != "access_denied" || q.Get("code") != "" {
		t.Errorf("a denial sends %v", q)
	}
}

// A CLIENT OR REDIRECT THAT CANNOT BE TRUSTED IS NEVER REDIRECTED TO, and a request
// with anything else wrong is sent back to its client with the error.
func TestAnUntrustedRedirectIsNeverSentAnything(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")

	bad := newAuthorization(t, client, "https://evil.test/cb", "")
	if rec := r.do(http.MethodGet, "/oauth/authorize?"+bad.values().Encode(), b.send); rec.Code != http.StatusBadRequest ||
		rec.Header().Get("Location") != "" {
		t.Errorf("an unregistered redirect: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	noPKCE := newAuthorization(t, client, "https://good.test/cb", "")
	v := noPKCE.values()
	v.Del("code_challenge")
	rec := r.do(http.MethodGet, "/oauth/authorize?"+v.Encode(), b.send)
	if q := mustQuery(t, rec.Header().Get("Location")); rec.Code != http.StatusSeeOther ||
		q.Get("error") != "invalid_request" || q.Get("state") != noPKCE.state {
		t.Errorf("no PKCE: %d %v", rec.Code, q)
	}

	other := newAuthorization(t, client, "https://good.test/cb", "https://elsewhere.test/mcp")
	rec = r.do(http.MethodGet, "/oauth/authorize?"+other.values().Encode(), b.send)
	if q := mustQuery(t, rec.Header().Get("Location")); q.Get("error") != "invalid_target" {
		t.Errorf("another server's resource: %v", q)
	}

	oidcOnly := r.signInOIDC(time.Hour)
	ok := newAuthorization(t, client, "https://good.test/cb", "")
	if rec := r.do(http.MethodGet, "/oauth/authorize?"+ok.values().Encode(), oidcOnly.send); rec.Code != http.StatusForbidden {
		t.Errorf("an issuer's session approving a client: %d", rec.Code)
	}
}

// A CODE IS SPENT BY ITS FIRST EXCHANGE AND BOUND TO ITS VERIFIER, CLIENT AND
// REDIRECT: a wrong verifier spends it too, so it cannot be tried again.
func TestACodeIsSpentOnceAndBoundToWhatItWasIssuedFor(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", origin+"/api/v1")

	code := r.approve(b, a)
	wrong := a
	wrong.verifier = "another-verifier-that-is-long-enough-for-pkce-00"
	if status, tok := r.exchange(wrong, code); status != http.StatusBadRequest || tok.Error != "invalid_grant" {
		t.Errorf("a wrong verifier: %d %+v", status, tok)
	}
	if status, _ := r.exchange(a, code); status != http.StatusBadRequest {
		t.Errorf("the code after a failed exchange: %d", status)
	}

	code = r.approve(b, a)
	elsewhere := a
	elsewhere.redirect = "https://good.test/other"
	if status, _ := r.exchange(elsewhere, code); status != http.StatusBadRequest {
		t.Errorf("another redirect: %d", status)
	}

	code = r.approve(b, a)
	r.clock.advance(codeLife)
	if status, _ := r.exchange(a, code); status != http.StatusBadRequest {
		t.Errorf("an expired code: %d", status)
	}
	if r.tokens.created != 0 {
		t.Errorf("refused exchanges minted %d tokens", r.tokens.created)
	}

	code = r.approve(b, a)
	if status, tok := r.exchange(a, code); status != http.StatusOK || tok.Access == "" {
		t.Fatalf("a good exchange: %d %+v", status, tok)
	}
	if r.tokens.only().Resource != origin+"/api/v1" {
		t.Errorf("the resource approved was %s", r.tokens.only().Resource)
	}
}

// A REFRESH ROTATES BOTH TOKENS, AND A REPLACED REFRESH TOKEN PRESENTED AGAIN ENDS
// THE GRANT: a replay and a client racing itself look alike, and neither is
// guessed about.
func TestARefreshRotatesAndAReplayEndsTheGrant(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, first := r.exchange(a, r.approve(b, a))

	refresh := func(tok string) (int, tokens) {
		return r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {client}})
	}

	status, second := refresh(first.Refresh)
	if status != http.StatusOK || second.Access == first.Access || second.Refresh == first.Refresh {
		t.Fatalf("a refresh: %d %+v", status, second)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(first.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the replaced access token: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(second.Access)); rec.Code != http.StatusOK {
		t.Errorf("the new access token: %d", rec.Code)
	}

	if status, tok := refresh(first.Refresh); status != http.StatusBadRequest || tok.Error != "invalid_grant" {
		t.Errorf("a replayed refresh token: %d %+v", status, tok)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(second.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the grant a replay ended still serves: %d", rec.Code)
	}
	if status, _ := refresh(second.Refresh); status != http.StatusBadRequest {
		t.Errorf("the ended grant's current refresh token: %d", status)
	}
}

// A BILLET TOKEN IS READ AT EVERY REQUEST: one revoked is refused on its next
// request, one past its hour is refused, and a store that cannot answer is
// could-not-tell.
func TestABilletTokenIsReadAtEveryRequest(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.tokens.mu.Lock()
	r.tokens.readErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an unreadable token: %d", rec.Code)
	}
	r.tokens.mu.Lock()
	r.tokens.readErr = nil
	r.tokens.mu.Unlock()

	r.clock.advance(accessLifetime)
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("an expired access token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	_, fresh := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh},
		"client_id": {client}})
	if _, err := r.tokens.End(t.Context(), r.tokens.only().ID, EndTokenRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(fresh.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a revoked token: %d", rec.Code)
	}
}

// MCP TAKES ONLY A TOKEN THIS EDGE MINTED FOR IT: never a session cookie, never an
// issuer's token, and never a request a page on another origin made.
func TestMCPTakesOnlyATokenMintedForIt(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	if rec := r.do(http.MethodPost, "/mcp", b.send); rec.Code != http.StatusUnauthorized {
		t.Errorf("a session cookie at MCP: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer("x.y.z")); rec.Code != http.StatusUnauthorized ||
		r.issuer.verified != 0 {
		t.Errorf("an issuer's token at MCP: %d after %d verifications", rec.Code, r.issuer.verified)
	}

	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))
	if rec := r.do(http.MethodPost, "/mcp", func(req *http.Request) {
		bearer(tok.Access)(req)
		req.Header.Set("Origin", "https://evil.test")
	}); rec.Code != http.StatusForbidden {
		t.Errorf("an MCP request from another origin: %d", rec.Code)
	}
}

// THE DEVICE GRANT IS BILLET'S COMMAND LINE'S, AND A CODE IS APPROVED ONLY BY AN
// EXPLICIT CONFIRMATION THAT NAMES WHAT ASKED: a typed code shows the address and
// time it came from, guessing codes is stopped, and polling too fast slows down.
func TestTheDeviceGrantNeedsAnExplicitConfirmation(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	other := r.register("x", "https://good.test/cb")
	if rec := r.form("/oauth/device_authorization", url.Values{"client_id": {other}}, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a registered client began a device grant: %d", rec.Code)
	}

	rec := r.form("/oauth/device_authorization", url.Values{"client_id": {cliClientID}}, nil)
	var d struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.DeviceCode == "" || len(d.UserCode) != 9 {
		t.Fatalf("a device grant: %d %s", rec.Code, rec.Body)
	}

	poll := func() (int, tokens) {
		return r.token(url.Values{"grant_type": {grantDevice}, "device_code": {d.DeviceCode},
			"client_id": {cliClientID}})
	}
	if _, tok := poll(); tok.Error != "authorization_pending" {
		t.Errorf("an unanswered code polls %+v", tok)
	}
	if _, tok := poll(); tok.Error != "slow_down" {
		t.Errorf("a poll faster than the interval answers %+v", tok)
	}

	b := r.signIn()
	entry := r.do(http.MethodGet, "/oauth/device", b.send)
	lookup := consentFields(t, entry.Body.String())

	send := func(f url.Values) *httptestRecorder {
		return r.form("/oauth/device", f, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })
	}

	for range userCodeGuesses {
		wrong := url.Values{"step": {"lookup"}, "form_token": {lookup.Get("form_token")}, "user_code": {"BBBB-BBBB"}}
		if rec := send(wrong); rec.Code != http.StatusNotFound {
			t.Fatalf("an unknown code: %d", rec.Code)
		}
	}
	right := url.Values{"step": {"lookup"}, "form_token": {lookup.Get("form_token")}, "user_code": {d.UserCode}}
	if rec := send(right); rec.Code != http.StatusTooManyRequests {
		t.Errorf("a lookup after %d wrong codes: %d", userCodeGuesses, rec.Code)
	}
	r.clock.advance(userCodeWindow)

	confirm := send(right)
	if confirm.Code != http.StatusOK || !strings.Contains(confirm.Body.String(), d.UserCode) ||
		!strings.Contains(confirm.Body.String(), "192.0.2.1") {
		t.Fatalf("the confirmation: %d %s", confirm.Code, confirm.Body)
	}
	if r.tokens.created != 0 {
		t.Fatal("looking a code up approved it")
	}

	approval := consentFields(t, confirm.Body.String())
	approval.Set("decision", "approve")
	forged := url.Values{"user_code": {d.UserCode}, "form_token": {lookup.Get("form_token")}, "decision": {"approve"}}
	if rec := send(forged); rec.Code != http.StatusForbidden {
		t.Errorf("an approval with the lookup's token: %d", rec.Code)
	}
	if rec := send(approval); rec.Code != http.StatusOK {
		t.Fatalf("the approval: %d %s", rec.Code, rec.Body)
	}

	r.clock.advance(time.Minute)
	status, tok := poll()
	if status != http.StatusOK || tok.Access == "" || r.tokens.only().Resource != origin+"/api/v1" ||
		r.tokens.only().SubjectID != "1001" {
		t.Fatalf("the poll after approval: %d %+v", status, tok)
	}
	if _, tok := poll(); tok.Error != "expired_token" {
		t.Errorf("a device code exchanged twice: %+v", tok)
	}
}

// ONE ADDRESS HOLDS A FEW DEVICE CODES AT MOST, so it cannot take the table.
func TestOneAddressHoldsAFewDeviceCodes(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	for i := range maxDevicesPerAddress + 1 {
		rec := r.form("/oauth/device_authorization", url.Values{"client_id": {cliClientID}}, nil)
		want := http.StatusOK
		if i == maxDevicesPerAddress {
			want = http.StatusServiceUnavailable
		}
		if rec.Code != want {
			t.Fatalf("device grant %d: %d", i+1, rec.Code)
		}
	}
}

// A REVOCATION ENDS WHAT A TOKEN IS RUNNING, through the watch, as a session's
// does.
func TestARevocationEndsATokensRequestInFlight(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newTokenRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		b := r.signIn()
		client := r.register("x", "https://good.test/cb")
		a := newAuthorization(t, client, "https://good.test/cb", "")
		_, tok := r.exchange(a, r.approve(b, a))

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodPost, "/mcp?wait", bearer(tok.Access)).Code }()
		<-r.mcp.entered

		if _, err := r.tokens.End(t.Context(), r.tokens.only().ID, EndTokenRevoked, "root"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()

		select {
		case <-r.mcp.ended:
		default:
			t.Fatal("the request the revoked token authorised is still running")
		}
		<-done
		stop()
	})
}

// GITHUB ENDING A PERSON'S SESSION ENDS THEIR TOKENS: a person who can no longer
// sign in keeps no client acting for them.
func TestLosingGitHubEndsAPersonsTokens(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	r.clock.advance(6 * time.Minute)
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusForbidden {
		t.Fatalf("a person who sees nothing served: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("their token after GitHub ended their session: %d", rec.Code)
	}
}
