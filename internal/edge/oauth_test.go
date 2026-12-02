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

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
)

// memTokens is a token store in memory, which can be made to fail.
type memTokens struct {
	mu      sync.Mutex
	byID    map[string]*tokenRow
	readErr error
	created int
	// beforeRotate, when set, runs as a rotation begins, outside the lock: where a
	// test makes another rotation win the race.
	beforeRotate func()
	// endErr, when set, refuses every end.
	endErr error
	// stands says whether a session stands at a time, as the ledger's
	// transaction asks before it writes a grant; ends records each end's reason.
	stands func(id, subjectID string, at time.Time) bool
	ends   []string
	// personEnds counts the person-wide ends asked of the store; onByID, when set,
	// runs as each grant is read by its id, outside the lock.
	personEnds int
	onByID     func(ctx context.Context, id string)
	// stall makes every end and every ended-since read wait out its caller's budget,
	// as a ledger whose writer slot is held does.
	stall bool
}

// stalls says the store is made to stall.
func (m *memTokens) stalls() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.stall
}

type tokenRow struct {
	Token
	access, refresh string
	// retired is every refresh token a rotation replaced, as the ledger keeps them.
	retired map[string]bool
}

func newMemTokens() *memTokens { return &memTokens{byID: map[string]*tokenRow{}} }

func (m *memTokens) Create(_ context.Context, n NewToken, maxStanding int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n.ApprovedBy != "" && m.stands != nil && !m.stands(n.ApprovedBy, n.SubjectID, n.CreatedAt) {
		return ErrApprovalEnded
	}
	var standing int64
	for _, r := range m.byID {
		if r.SubjectID == n.SubjectID && r.standsAt(n.CreatedAt) {
			standing++
		}
	}
	if standing >= maxStanding {
		return ErrTooManyTokens
	}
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
	r, err := m.find(func(r *tokenRow) bool { return r.refresh == h || r.retired[h] })
	if err != nil {
		return Token{}, false, err
	}

	return r.Token, r.refresh == h, nil
}

// ByIDs reads each id in turn, calling onByID for each before its row, so a test
// of the reconciliation one row a batch sees what it saw one row a read.
func (m *memTokens) ByIDs(ctx context.Context, ids []string) ([]Token, error) {
	m.mu.Lock()
	hook := m.onByID
	m.mu.Unlock()

	var out []Token
	for _, id := range ids {
		if hook != nil {
			hook(ctx, id)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		r, err := m.find(func(r *tokenRow) bool { return r.ID == id })
		switch {
		case errors.Is(err, ErrNoToken):
			continue
		case err != nil:
			return nil, err
		}
		out = append(out, r.Token)
	}

	return out, nil
}

// Rotate is fenced on the refresh token presented ALONE, so a test sees whether
// the handler itself refuses an ended or expired grant.
func (m *memTokens) Rotate(_ context.Context, id, presented string, rot Rotation, _ time.Time) (bool, error) {
	if hook := m.beforeRotate; hook != nil {
		m.beforeRotate = nil
		hook()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byID[id]
	if r != nil && int64(len(r.retired)) >= rot.MaxRotations {
		return false, ErrRotationsSpent
	}
	if r == nil || r.refresh != presented {
		return false, nil
	}
	if r.retired == nil {
		r.retired = map[string]bool{}
	}
	r.retired[r.refresh] = true
	r.refresh, r.access, r.AccessExpiresAt = rot.RefreshHash, rot.AccessHash, rot.AccessExpiresAt

	return true, nil
}

func (m *memTokens) End(ctx context.Context, id, why, _ string) (bool, error) {
	if m.stalls() {
		<-ctx.Done()

		return false, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.endErr != nil {
		return false, m.endErr
	}
	m.ends = append(m.ends, why)
	r := m.byID[id]
	if r == nil || !r.EndedAt.IsZero() {
		return false, nil
	}
	r.EndedAt = time.Now()

	return true, nil
}

func (m *memTokens) EndOfPerson(ctx context.Context, subjectID string, madeBy time.Time, _, _ string,
) (int64, error) {
	if m.stalls() {
		<-ctx.Done()

		return 0, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.personEnds++
	if m.endErr != nil {
		return 0, m.endErr
	}
	var n int64
	for _, r := range m.byID {
		if r.SubjectID == subjectID && r.EndedAt.IsZero() && !r.CreatedAt.After(madeBy) {
			r.EndedAt = time.Now()
			n++
		}
	}

	return n, nil
}

func (m *memTokens) EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error) {
	if m.stalls() {
		<-ctx.Done()

		return nil, ctx.Err()
	}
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

// endedInStore says the store holds the one grant ended.
func (m *memTokens) endedInStore() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.byID {
		return !r.EndedAt.IsZero()
	}

	return false
}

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
	r.tokens.stands = func(id, subjectID string, at time.Time) bool {
		r.store.mu.Lock()
		defer r.store.mu.Unlock()
		row, ok := r.store.byID[id]

		return ok && row.Kind == webauth.KindGitHub && row.SubjectID == subjectID && row.EndedAt.IsZero() &&
			at.Before(row.ExpiresAt)
	}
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
	// unnamed leaves redirect_uri out of the request, for a client with one.
	unnamed bool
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
	if a.unnamed {
		v.Del("redirect_uri")
	}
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
	Access      string `json:"access_token"`
	Refresh     string `json:"refresh_token"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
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
		"/.well-known/oauth-protected-resource/api/v1", "/oauth/authorize", "/oauth/device"} {
		if rec := plain.do(http.MethodGet, p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("an edge without tokens answers %s with %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/oauth/register", "/oauth/token", "/oauth/revoke", "/oauth/device_authorization",
		"/oauth/authorize", "/oauth/device"} {
		if rec := plain.do(http.MethodPost, p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("an edge without tokens takes POST %s: %d", p, rec.Code)
		}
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

	// A CLIENT IN A BROWSER reaches the cookieless routes from any origin.
	pre := r.do(http.MethodOptions, "/oauth/token", func(req *http.Request) { req.Header.Set("Origin", "https://a.test") })
	if pre.Code != http.StatusNoContent || pre.Header().Get("Access-Control-Allow-Origin") != "*" ||
		pre.Header().Get("Access-Control-Allow-Methods") != http.MethodPost {
		t.Errorf("a preflight of the token endpoint: %d %v", pre.Code, pre.Header())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("the metadata does not answer another origin")
	}
	if got := r.do(http.MethodPut, "/oauth/token", nil); got.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT to the token endpoint: %d", got.Code)
	}
}

// THE PAGES A PERSON APPROVES ON SEND THEIR OWN ORIGIN AND KEEP THEIR OPENER: under
// no-referrer a browser posts a form with Origin: null, which the Origin check
// refuses, and a popup's opener would be cut off.
func TestTheApprovalPagesSendTheirOrigin(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	for _, rec := range []*httptestRecorder{
		r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send),
		r.do(http.MethodGet, "/oauth/device", b.send),
		r.do(http.MethodGet, "/auth/github/start", nil),
	} {
		if rec.Header().Get("Referrer-Policy") != "same-origin" ||
			rec.Header().Get("Cross-Origin-Opener-Policy") != "unsafe-none" {
			t.Errorf("an approval route answers %d with referrer %q, opener %q", rec.Code,
				rec.Header().Get("Referrer-Policy"), rec.Header().Get("Cross-Origin-Opener-Policy"))
		}
	}

	// EVERY OTHER ROUTE KEEPS THE EDGE'S OWN, under /oauth/ and /auth/ too.
	for _, rec := range []*httptestRecorder{
		r.do(http.MethodGet, "/api/v1/jobs", b.send),
		r.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}}, nil),
		r.form("/oauth/revoke", url.Values{"token": {"x"}}, nil),
		r.do(http.MethodPost, "/auth/sign-out", b.send),
		r.do(http.MethodGet, "/oauth/nothing-here", nil),
		r.do(http.MethodGet, "/auth/nothing-here", nil),
	} {
		if rec.Header().Get("Referrer-Policy") != "no-referrer" ||
			rec.Header().Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("a route that is no approval answers %d with referrer %q, opener %q", rec.Code,
				rec.Header().Get("Referrer-Policy"), rec.Header().Get("Cross-Origin-Opener-Policy"))
		}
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
		"an IPv6 literal":   `{"redirect_uris":["http://[::1]:8080/cb"]}`,
		"implicit":          `{"redirect_uris":["https://a.test/1"],"response_types":["token"]}`,
	} {
		rec := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) { req.Body = readCloser(body) })
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: registered with %d", name, rec.Code)
		}
	}

	// A CLIENT ASKING FOR A SECRET IS REGISTERED AS THE PUBLIC CLIENT IT IS.
	secret := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) {
		req.Body = readCloser(`{"redirect_uris":["https://a.test/1"],"token_endpoint_auth_method":"client_secret_basic"}`)
	})
	if secret.Code != http.StatusCreated || !strings.Contains(secret.Body.String(), `"token_endpoint_auth_method":"none"`) {
		t.Errorf("a client asking for a secret: %d %s", secret.Code, secret.Body)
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

	// NOTHING IS REDIRECTED BEFORE THE PERSON DECIDES, signed in or not: anyone may
	// register any redirect, and an error sent to one would make this an open
	// redirector.
	evil := r.register("x", "https://evil.test/x")
	for name, edit := range map[string]func(url.Values){
		"no PKCE":                   func(v url.Values) { v.Del("code_challenge") },
		"another server's resource": func(v url.Values) { v.Set("resource", "https://elsewhere.test/mcp") },
		"a bogus response type":     func(v url.Values) { v.Set("response_type", "bogus") },
	} {
		for _, who := range []func(*http.Request){b.send, nil} {
			v := newAuthorization(t, evil, "https://evil.test/x", "").values()
			edit(v)
			rec := r.do(http.MethodGet, "/oauth/authorize?"+v.Encode(), who)
			if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
				t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
			}
		}
	}

	oidcOnly := r.signInOIDC()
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
	if status, tok := refresh(second.Refresh); status != http.StatusBadRequest ||
		!strings.Contains(tok.Description, "has ended or expired") {
		t.Errorf("the ended grant's current refresh token: %d %+v", status, tok)
	}
}

// A REFRESH TOKEN REPLACED SEVERAL ROTATIONS AGO ENDS THE GRANT TOO: a thief who
// refreshed twice before the client did is caught when the client presents its
// own.
func TestAReplayEndsTheGrantHoweverLongAgoItsTokenWasReplaced(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, stolen := r.exchange(a, r.approve(b, a))

	refresh := func(tok string) (int, tokens) {
		return r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {client}})
	}
	_, once := refresh(stolen.Refresh)
	_, twice := refresh(once.Refresh)
	if twice.Access == "" {
		t.Fatal("the thief's second refresh failed")
	}

	if status, _ := refresh(stolen.Refresh); status != http.StatusBadRequest {
		t.Fatalf("the client's own refresh token, two rotations later: %d", status)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(twice.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the thief's token after the replay: %d", rec.Code)
	}
	if !r.tokens.endedInStore() {
		t.Error("the replay ended the grant in this process only, not in the ledger")
	}
}

// A REFRESH THAT LOSES A RACE ENDS THE GRANT: another rotation spent the same refresh
// token between this one's read and its write, and one of the two was a thief.
func TestARefreshRaceLostEndsTheGrant(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, first := r.exchange(a, r.approve(b, a))

	refresh := func(tok string) (int, tokens) {
		return r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {client}})
	}

	var winner tokens
	r.tokens.beforeRotate = func() { _, winner = refresh(first.Refresh) }
	if status, _ := refresh(first.Refresh); status != http.StatusBadRequest {
		t.Fatalf("the refresh that lost: %d", status)
	}
	if winner.Access == "" {
		t.Fatal("the race was not staged: the winning refresh failed")
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(winner.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the winner's token after a race: %d", rec.Code)
	}
	if !r.tokens.endedInStore() {
		t.Error("the race ended the grant in this process only, not in the ledger")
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

	status, fresh := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh},
		"client_id": {client}})
	if status != http.StatusOK || fresh.Access == "" {
		t.Fatalf("the refresh: %d %+v", status, fresh)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(fresh.Access)); rec.Code != http.StatusOK {
		t.Fatalf("the refreshed token before its revocation: %d", rec.Code)
	}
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
	issuerToken := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://idp.example.com"}`)) + ".sig"
	r.issuer.mu.Lock()
	r.issuer.claims.Expiry = r.clock.Now().Add(time.Hour)
	r.issuer.mu.Unlock()
	if rec := r.do(http.MethodGet, "/api/v1/x", bearer(issuerToken)); rec.Code != http.StatusOK {
		t.Fatalf("the issuer's token at the API: %d", rec.Code)
	}
	verified := r.issuer.verified
	if rec := r.do(http.MethodPost, "/mcp", bearer(issuerToken)); rec.Code != http.StatusUnauthorized ||
		r.issuer.verified != verified {
		t.Errorf("an issuer's token at MCP: %d after %d more verifications", rec.Code, r.issuer.verified-verified)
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
	r.clock.advance(time.Minute)
	if _, tok := poll(); tok.Error != "authorization_pending" {
		t.Fatalf("looking a code up answered a poll with %+v", tok)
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

// A TOKEN PHASE WHOSE RETRIES AND LOOK BOTH STALL STILL RECONCILES: with an end
// waiting to be asked again and the ledger answering neither it nor the look,
// the row of the token in use is still read and a revoked one's request ended,
// within a reconciliation's interval and half a phase: a reconciliation falling
// due within a phase has its time kept in that phase.
func TestAStalledTokenPhaseStillReconciles(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newTokenRig(t, time.Now)
		b := r.signIn()
		client := r.register("x", "https://good.test/cb")
		a := newAuthorization(t, client, "https://good.test/cb", "")
		_, tok := r.exchange(a, r.approve(b, a))

		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodPost, "/mcp?wait", bearer(tok.Access)).Code }()
		awaitEntered(t, r.mcp.entered, done)

		// AN END THAT WAITS, and a ledger that answers neither it nor the look; the
		// token's own row still reads, and says it ended.
		// ENOUGH ENDS WAITING that their retries spend their whole pass (two seconds
		// each, five a pass) before the look begins.
		for _, id := range []string{"e1", "e2", "e3"} {
			r.srv.pend(pendingEnd{id: id, why: EndTokenRevoked, by: "test"})
		}
		r.tokens.mu.Lock()
		r.tokens.stall = true
		for _, row := range r.tokens.byID {
			row.EndedAt = time.Now()
		}
		// A ROW'S READ TAKES TIME, as a real one does: in the bubble a context at its
		// very deadline still lets an instant read through before its timer fires, so
		// a reconciliation left nothing of its phase would pass unseen.
		r.tokens.onByID = func(context.Context, string) { time.Sleep(100 * time.Millisecond) }
		r.tokens.mu.Unlock()

		time.Sleep(reconcileEvery + watchPhaseBudget/2)
		synctest.Wait()

		select {
		case <-r.mcp.ended:
		default:
			t.Fatal("stalled retries and a stalled look kept the reconciliation from ending a revoked token's request")
		}
		r.tokens.mu.Lock()
		r.tokens.stall = false
		r.tokens.mu.Unlock()
		<-done
		stop()
	})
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
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusOK {
		t.Fatalf("the token before GitHub's answer changed: %d", rec.Code)
	}

	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	r.clock.advance(6 * time.Minute)
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusForbidden {
		t.Fatalf("a person who sees nothing served: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("their token after GitHub ended their session: %d", rec.Code)
	}
}

// A CODE AND A REFRESH TOKEN ARE THEIR OWN CLIENT'S, FOR THEIR OWN RESOURCE: another
// client, or another resource, gets nothing for them.
func TestACodeAndARefreshAreTheirClientsAlone(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	other := r.register("y", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	thief := a
	thief.client = other
	if status, tok := r.exchange(thief, r.approve(b, a)); status != http.StatusBadRequest || tok.Error != "invalid_grant" {
		t.Errorf("another client's exchange: %d %+v", status, tok)
	}

	code := r.approve(b, a)
	status, tok := r.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {a.client},
		"redirect_uri": {a.redirect}, "code_verifier": {a.verifier.Reveal()}, "resource": {origin + "/api/v1"}})
	if status != http.StatusBadRequest || tok.Error != "invalid_target" {
		t.Errorf("an exchange for another resource: %d %+v", status, tok)
	}

	_, good := r.exchange(a, r.approve(b, a))
	for name, v := range map[string]url.Values{
		"another client": {"grant_type": {"refresh_token"}, "refresh_token": {good.Refresh}, "client_id": {other}},
		"another resource": {"grant_type": {"refresh_token"}, "refresh_token": {good.Refresh}, "client_id": {client},
			"resource": {origin + "/api/v1"}},
	} {
		if status, _ := r.token(v); status != http.StatusBadRequest {
			t.Errorf("a refresh by %s: %d", name, status)
		}
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(good.Access)); rec.Code != http.StatusOK {
		t.Errorf("refused refreshes ended the grant: %d", rec.Code)
	}
}

// A REVOCATION ENDS THE GRANT ITS CLIENT NAMES, AND ONLY ITS OWN CLIENT'S: it answers
// 200 whatever it found, so it says nothing of whether a token was real.
func TestARevocationEndsOnlyItsOwnClientsGrant(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	if rec := r.form("/oauth/revoke", url.Values{"token": {tok.Refresh}, "client_id": {"billet-cli"}}, nil); rec.Code != http.StatusOK {
		t.Fatalf("another client's revocation: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusOK {
		t.Fatalf("another client's revocation ended the grant: %d", rec.Code)
	}
	if rec := r.form("/oauth/revoke", url.Values{"token": {"bat_nothing"}, "client_id": {client}}, nil); rec.Code != http.StatusOK {
		t.Errorf("revoking a token that names nothing: %d", rec.Code)
	}

	if rec := r.form("/oauth/revoke", url.Values{"token": {tok.Access}, "client_id": {client}}, nil); rec.Code != http.StatusOK {
		t.Fatalf("the client's own revocation: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a revoked token: %d", rec.Code)
	}
}

// ONE PERSON'S APPROVALS ARE BOUNDED: a session holds a few codes waiting at once,
// and a person a hundred standing grants, so neither can grow without bound.
func TestOnePersonsApprovalsAreBounded(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	for range maxCodesPerSession {
		r.approve(b, a)
	}
	page := consentFields(t, r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send).Body.String())
	page.Set("decision", "approve")
	if rec := r.form("/oauth/authorize", page, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an approval past the session's codes: %d", rec.Code)
	}

	r.clock.advance(codeLife)
	for i := range maxGrantsPerPerson {
		if err := r.tokens.Create(t.Context(), NewToken{ID: fmt.Sprintf("%032x", i), SubjectID: "1001",
			CreatedAt: r.clock.Now(), ExpiresAt: r.clock.Now().Add(time.Hour)}, maxGrantsPerPerson); err != nil {
			t.Fatal(err)
		}
	}
	if status, tok := r.exchange(a, r.approve(b, a)); status != http.StatusBadRequest || tok.Error != "invalid_grant" {
		t.Errorf("an exchange past the person's grants: %d %+v", status, tok)
	}
}

// A CODE DENIED, OR LEFT TO EXPIRE, NEVER BECOMES A TOKEN; and a device approval is
// posted from this origin.
func TestADeviceCodeDeniedOrExpiredGivesNothing(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	begin := func() (string, string) {
		rec := r.form("/oauth/device_authorization", url.Values{"client_id": {cliClientID}}, nil)
		var d struct {
			DeviceCode string `json:"device_code"`
			UserCode   string `json:"user_code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.DeviceCode == "" {
			t.Fatalf("a device grant: %d %s", rec.Code, rec.Body)
		}

		return d.DeviceCode, d.UserCode
	}
	poll := func(device string) tokens {
		_, tok := r.token(url.Values{"grant_type": {grantDevice}, "device_code": {device}, "client_id": {cliClientID}})

		return tok
	}
	confirm := func(user string, origin string) (*httptestRecorder, url.Values) {
		lookup := consentFields(t, r.do(http.MethodGet, "/oauth/device", b.send).Body.String())
		page := r.form("/oauth/device", url.Values{"step": {"lookup"}, "form_token": {lookup.Get("form_token")},
			"user_code": {user}}, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })

		return page, consentFields(t, page.Body.String())
	}

	device, user := begin()
	_, fields := confirm(user, origin)
	fields.Set("decision", "approve")
	if rec := r.form("/oauth/device", fields, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", "https://evil.test")
	}); rec.Code != http.StatusForbidden {
		t.Errorf("a device approval from another origin: %d", rec.Code)
	}
	fields.Set("decision", "deny")
	r.form("/oauth/device", fields, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })
	if tok := poll(device); tok.Error != "access_denied" {
		t.Errorf("a denied code polls %+v", tok)
	}

	late, _ := begin()
	r.clock.advance(deviceLife)
	if tok := poll(late); tok.Error != "expired_token" {
		t.Errorf("an expired code polls %+v", tok)
	}
}

// AN END THE WATCH'S LOOK MISSED IS FOUND BY ITS RECONCILIATION: a grant ended with a
// stamp further behind than the overlap is still ended within its interval.
func TestAnEndTheLookMissedIsReconciled(t *testing.T) {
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

		row := r.tokens.only()
		r.tokens.mu.Lock()
		r.tokens.byID[row.ID].EndedAt = time.Now().Add(-time.Hour)
		r.tokens.mu.Unlock()

		time.Sleep(2 * watchEvery)
		synctest.Wait()
		select {
		case <-r.mcp.ended:
			t.Fatal("the look saw an end stamped behind its overlap; this test stages nothing")
		default:
		}

		time.Sleep(reconcileEvery + 2*watchEvery)
		synctest.Wait()
		select {
		case <-r.mcp.ended:
		default:
			t.Fatal("the reconciliation did not end the token's request")
		}
		<-done
		stop()
	})
}

// AN APPROVAL STILL WAITING WHEN GITHUB ENDS THE PERSON'S ACCESS MINTS NOTHING, and
// a grant of theirs is refused here though the ledger could not be told: the fence
// is this process's, set before the ledger is written.
func TestLostAccessFencesWhatIsPendingAndWhatTheLedgerMissed(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusOK {
		t.Fatalf("the token before GitHub's answer changed: %d", rec.Code)
	}
	pending := r.approve(b, a)

	r.tokens.mu.Lock()
	r.tokens.endErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()

	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	r.clock.advance(6 * time.Minute)
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusForbidden {
		t.Fatalf("a person who sees nothing served: %d", rec.Code)
	}

	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a grant the ledger could not end: %d", rec.Code)
	}
	r.clock.advance(-6 * time.Minute)
	if status, got := r.exchange(a, pending); status != http.StatusBadRequest || got.Access != "" {
		t.Errorf("an approval waiting when access ended: %d %+v", status, got)
	}
}

// A REVOCATION THE LEDGER DID NOT TAKE IS NOT ONE: the client is told to try again.
func TestARevocationTheLedgerRefusedIsNotAnswered(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.tokens.mu.Lock()
	r.tokens.endErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()
	if rec := r.form("/oauth/revoke", url.Values{"token": {tok.Refresh}, "client_id": {client}}, nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a revocation the ledger refused: %d", rec.Code)
	}
}

// sessionOf is the id of the session a browser holds.
func (r *tokenRig) sessionOf(b signedIn) string {
	r.t.Helper()

	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	row, ok := r.store.byHash[webauth.HashOf(b.session)]
	if !ok {
		r.t.Fatal("the browser's session is not in the store")
	}

	return row.ID
}

// AN APPROVAL IS AS OLD AS ITS SESSION'S PROOF: once one session of a person's
// learns that GitHub ended their access, another session of theirs, not yet due
// to be asked again, cannot approve on what GitHub said before.
func TestAnotherSessionCannotApproveOnAProofFromBeforeTheEnd(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	first := r.signIn()
	r.clock.advance(2 * time.Minute)
	second := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	r.clock.advance(4 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	if rec := r.do(http.MethodGet, "/api/v1/jobs", first.send); rec.Code != http.StatusForbidden {
		t.Fatalf("the first session, asked again, answered %d", rec.Code)
	}

	page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), second.send)
	if page.Code != http.StatusFound || !strings.Contains(page.Header().Get("Location"), "/auth/github/start") {
		t.Errorf("the second session's consent page answered %d (%s); want a sign-in", page.Code,
			page.Header().Get("Location"))
	}
	if r.tokens.created != 0 {
		t.Errorf("%d grants were written", r.tokens.created)
	}
}

// NOTHING OF THE PERSON'S IS SERVED WHILE THE LEDGER IS WRITTEN: with the
// session's end held open, their grant is refused, and an approval of theirs still
// waiting, and still fresh, mints nothing for the reason that it outlived their
// access.
func TestTheFenceHoldsBeforeAnyWrite(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.clock.advance(6 * time.Minute)
	other := r.signIn()
	pending := r.approve(other, a)
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusOK {
		t.Fatalf("the person's grant before GitHub's answer changed: %d", rec.Code)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.store.mu.Lock()
	r.store.endHook = func() {
		once.Do(func() { close(entered) })
		<-release
	}
	r.store.mu.Unlock()
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })

	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	recheck := make(chan int, 1)
	go func() { recheck <- r.do(http.MethodGet, "/api/v1/jobs", b.send).Code }()

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the recheck never wrote the session's end")
	}

	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the person's grant while the ledger was written: %d", rec.Code)
	}
	if status, got := r.exchange(a, pending); status != http.StatusBadRequest || got.Access != "" ||
		!strings.Contains(got.Description, "access ended") {
		t.Errorf("a fresh approval waiting while the ledger was written: %d %+v", status, got)
	}

	released.Do(func() { close(release) })
	if code := <-recheck; code != http.StatusForbidden {
		t.Errorf("the recheck answered %d", code)
	}
}

// AN OPERATOR'S REVOCATION OF A SESSION ENDS THE APPROVALS IT GAVE that wait to be
// exchanged, once the watch carries it here.
func TestARevokedSessionsWaitingApprovalMintsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newTokenRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		b := r.signIn()
		client := r.register("x", "https://good.test/cb")
		a := newAuthorization(t, client, "https://good.test/cb", "")
		code := r.approve(b, a)

		if _, err := r.store.End(t.Context(), r.sessionOf(b), EndRevoked, "root"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()

		if _, held := r.srv.provedAt(r.sessionOf(b)); held {
			t.Fatal("the watch did not drop the revoked session")
		}
		if status, got := r.exchange(a, code); status != http.StatusBadRequest || got.Access != "" ||
			!strings.Contains(got.Description, "sign-in that approved") {
			t.Errorf("an approval of a revoked session: %d %+v", status, got)
		}
	})
}

// A REPLAY THE LEDGER COULD NOT END IS REFUSED HERE: the client is told to try
// again, never that the grant ended, and the winner's tokens are refused at once.
func TestAReplayTheLedgerCouldNotEndIsRefusedHere(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, first := r.exchange(a, r.approve(b, a))
	status, winner := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first.Refresh},
		"client_id": {client}})
	if status != http.StatusOK {
		t.Fatalf("the first refresh: %d %+v", status, winner)
	}

	r.tokens.mu.Lock()
	r.tokens.endErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()

	status, got := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first.Refresh},
		"client_id": {client}})
	if status != http.StatusServiceUnavailable || got.Error != "temporarily_unavailable" {
		t.Errorf("a replay the ledger could not end: %d %+v", status, got)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(winner.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the winner's access token after the replay: %d", rec.Code)
	}
	if status, _ := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {winner.Refresh},
		"client_id": {client}}); status != http.StatusBadRequest {
		t.Errorf("the winner's refresh token after the replay: %d", status)
	}
}

// A GRANT REFRESHED AS OFTEN AS ONE MAY BE ENDS, and its client approves again.
func TestAGrantRefreshedTooOftenEnds(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	row := r.tokens.only()
	r.tokens.mu.Lock()
	r.tokens.byID[row.ID].retired = map[string]bool{}
	for i := range maxRotations {
		r.tokens.byID[row.ID].retired[fmt.Sprint(i)] = true
	}
	r.tokens.mu.Unlock()

	status, got := r.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh},
		"client_id": {client}})
	if status != http.StatusBadRequest || got.Error != "invalid_grant" || !strings.Contains(got.Description, "approve") {
		t.Errorf("a refresh past the bound: %d %+v", status, got)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the grant's access token after its rotations were spent: %d", rec.Code)
	}
	if row := r.tokens.only(); row.EndedAt.IsZero() {
		t.Error("the spent grant was ended in this process only, not in the ledger")
	}
	r.tokens.mu.Lock()
	ends := r.tokens.ends
	r.tokens.mu.Unlock()
	if len(ends) != 1 || ends[0] != EndTokenSpent {
		t.Errorf("the spent grant was recorded as ended for %v", ends)
	}
}

// ONE PERSON'S SESSIONS TOGETHER HOLD ONLY SO MANY CODES: a sign-in is a session of
// its own, so the bound on one session is not the bound on a person.
func TestOnePersonsCodesAreBoundedAcrossSessions(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	for range maxCodesPerPerson / maxCodesPerSession {
		b := r.signIn()
		for range maxCodesPerSession {
			r.approve(b, a)
		}
	}

	b := r.signIn()
	page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send)
	fields := consentFields(t, page.Body.String())
	fields.Set("decision", "approve")
	rec := r.form("/oauth/authorize", fields, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a fifth session's approval past the person's codes: %d", rec.Code)
	}
}

// A REDIRECT'S HOST IS A NAME OR AN IPV4 ADDRESS, and a request that named its
// redirect has it named again at the exchange.
func TestARedirectIsNamedPlainlyAndAgainAtTheExchange(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	for _, bad := range []string{"https://a;b.test/cb", "https://*.evil.test/cb", "https://a,b.test/cb",
		"https://a'b.test/cb"} {
		body := `{"client_name":"x","redirect_uris":["` + bad + `"]}`
		rec := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) {
			req.Body = readCloser(body)
			req.Header.Set("Content-Type", "application/json")
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("a redirect to %s registered: %d", bad, rec.Code)
		}
	}

	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	code := r.approve(b, a)
	status, got := r.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client},
		"code_verifier": {a.verifier.Reveal()}})
	if status != http.StatusBadRequest || got.Error != "invalid_grant" {
		t.Errorf("an exchange that dropped the redirect its request named: %d %+v", status, got)
	}
}

// A SIGN-IN IS PROVED AS OF BEFORE GITHUB WAS ASKED: an end another session learns
// of while this sign-in's answer is on its way back outruns it, and the new session
// cannot approve on that answer.
func TestASignInIsProvedAsOfItsQuestion(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]

	gate, listing := make(chan struct{}), make(chan struct{}, 1)
	r.gh.set(func(f *fakeGitHub) { f.gate, f.listing = gate, listing })
	done := make(chan *httptestRecorder, 1)
	go func() {
		done <- r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
			func(req *http.Request) { req.AddCookie(signin) })
	}()

	select {
	case <-listing:
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in never asked GitHub")
	}
	r.clock.advance(time.Second)
	r.srv.fenceTokensOf("1001")
	r.clock.advance(time.Second)
	close(gate)

	// THE SIGN-IN IS REFUSED, NO COOKIE IS SENT, and the session it began stands
	// in nothing.
	cb := <-done
	if cb.Code != http.StatusForbidden || cookiesOf(cb)["__Host-billet-session"] != nil {
		t.Fatalf("a sign-in proved before the end answered %d with cookies %v", cb.Code, cookiesOf(cb))
	}
	// NO ROW IS MADE: the sign-in is judged before it is written.
	r.store.mu.Lock()
	var rows []string
	for id := range r.store.byID {
		rows = append(rows, id)
	}
	r.store.mu.Unlock()
	if len(rows) != 0 {
		t.Errorf("a sign-in proved before the end wrote sessions %v", rows)
	}
	_ = a
}

// AN APPROVAL ENDS WITH ITS SESSION'S OWN END, before any sweep has forgotten it.
func TestAnApprovalOfASessionPastItsEndMintsNothing(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	code := r.approve(b, a)

	r.srv.mu.Lock()
	l := r.srv.live[r.sessionOf(b)]
	r.srv.mu.Unlock()
	l.mu.Lock()
	l.grant.End()
	l.mu.Unlock()

	if status, got := r.exchange(a, code); status != http.StatusBadRequest || got.Access != "" {
		t.Errorf("an approval of a session past its end: %d %+v", status, got)
	}
}

// AN END OF A PERSON'S ACCESS ENDS WHAT WAS MADE BEFORE IT, never a grant made
// after GitHub said again that they may: the person-wide write, however late it
// lands, reaches back only to the fence.
func TestALateEndSparesAGrantMadeAfterIt(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, old := r.exchange(a, r.approve(b, a))

	entered, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	r.store.mu.Lock()
	r.store.endHook = func() {
		once.Do(func() { close(entered) })
		<-release
	}
	r.store.mu.Unlock()
	t.Cleanup(func() { released.Do(func() { close(release) }) })

	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	recheck := make(chan int, 1)
	go func() { recheck <- r.do(http.MethodGet, "/api/v1/jobs", b.send).Code }()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the recheck never wrote the session's end")
	}

	// GITHUB SAYS AGAIN THAT THEY MAY, to a sign-in after the fence.
	r.clock.advance(time.Second)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/web"} })
	r.store.mu.Lock()
	r.store.endHook = nil
	r.store.mu.Unlock()
	again := r.signIn()
	_, fresh := r.exchange(a, r.approve(again, a))
	if fresh.Access == "" {
		t.Fatal("no grant after GitHub said again that the person may")
	}
	r.clock.advance(time.Second)

	released.Do(func() { close(release) })
	<-recheck

	if rec := r.do(http.MethodPost, "/mcp", bearer(fresh.Access)); rec.Code != http.StatusOK {
		t.Errorf("a grant made after the fence, once the late end landed: %d", rec.Code)
	}
	if rec := r.do(http.MethodPost, "/mcp", bearer(old.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a grant made before the fence: %d", rec.Code)
	}
}

// AN END THE LEDGER DID NOT TAKE IS ASKED AGAIN until it does, so its row stops
// counting against its person once the ledger is back.
func TestAnEndTheLedgerRefusedIsAskedAgain(t *testing.T) {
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

		r.tokens.mu.Lock()
		r.tokens.endErr = errors.New("ledger busy")
		r.tokens.mu.Unlock()
		if rec := r.form("/oauth/revoke", url.Values{"token": {tok.Refresh}, "client_id": {client}}, nil); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a revocation the ledger refused: %d", rec.Code)
		}
		if r.tokens.endedInStore() {
			t.Fatal("the refused end was written")
		}

		r.tokens.mu.Lock()
		r.tokens.endErr = nil
		r.tokens.mu.Unlock()
		time.Sleep(2 * watchEvery)
		synctest.Wait()

		if !r.tokens.endedInStore() {
			t.Error("the watch did not ask again for an end the ledger had refused")
		}
	})
}

// A CLIENT THAT OMITTED ITS ONE REDIRECT OMITS IT AT THE EXCHANGE TOO, and an
// approval cannot be posted as the other kind of request than the page was shown
// for.
func TestAnOmittedRedirectStaysOmitted(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	a.unnamed = true

	code := r.approve(b, a)
	status, got := r.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client},
		"code_verifier": {a.verifier.Reveal()}})
	if status != http.StatusOK || got.Access == "" {
		t.Errorf("an exchange that omitted the redirect its request omitted: %d %+v", status, got)
	}

	// THE PAGE FOR A NAMED REQUEST, POSTED WITHOUT ITS REDIRECT, is refused.
	named := newAuthorization(t, client, "https://good.test/cb", "")
	page := r.do(http.MethodGet, "/oauth/authorize?"+named.values().Encode(), b.send)
	fields := consentFields(t, page.Body.String())
	if fields.Get("redirect_uri") == "" {
		t.Fatal("the page for a named request does not carry its redirect")
	}
	fields.Del("redirect_uri")
	fields.Set("decision", "approve")
	rec := r.form("/oauth/authorize", fields, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("an approval posted as another kind of request: %d", rec.Code)
	}
}

// A SESSION ENDED FOR SEEING TOO MUCH TAKES ITS WAITING APPROVALS WITH IT, before
// its row is written.
func TestASessionEndedForSeeingTooMuchApprovesNothingMore(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")

	// The approval is given while GitHub still answers, its code waiting; the
	// session is then due to be asked again, inside the code's minute.
	r.clock.advance(5*time.Minute - 30*time.Second)
	code := r.approve(b, a)
	r.clock.advance(31 * time.Second)

	entered, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	r.store.mu.Lock()
	r.store.endHook = func() {
		once.Do(func() { close(entered) })
		<-release
	}
	r.store.mu.Unlock()
	t.Cleanup(func() { released.Do(func() { close(release) }) })

	r.gh.set(func(f *fakeGitHub) { f.visibleErr = github.ErrTooManyRepositories })
	recheck := make(chan int, 1)
	go func() { recheck <- r.do(http.MethodGet, "/api/v1/jobs", b.send).Code }()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the recheck never wrote the session's end")
	}

	if status, got := r.exchange(a, code); status != http.StatusBadRequest || got.Access != "" {
		t.Errorf("an approval of a session being ended: %d %+v", status, got)
	}
	released.Do(func() { close(release) })
	<-recheck
}

// A SIGN-IN THAT FINDS THE PERSON SEES NOTHING SERVED ENDS THEIR GRANTS: someone
// who holds only tokens has no session a recheck would find it in.
func TestASignInThatSeesNothingEndsThePersonsGrants(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.clock.advance(time.Second)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })
	if cb.Code != http.StatusForbidden {
		t.Fatalf("a sign-in that sees nothing served: %d", cb.Code)
	}

	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the person's grant after a sign-in found they see nothing: %d", rec.Code)
	}
	if !r.tokens.endedInStore() {
		t.Error("the person's grant was not ended in the ledger")
	}
}

// AN APPROVAL OF A SESSION THE LEDGER ENDED MINTS NOTHING, even before the edge's
// watch has heard of the end: the grant's write asks the session's row itself.
func TestAnApprovalTheLedgerEndedMintsNothingBeforeTheWatchHears(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	code := r.approve(b, a)

	if _, err := r.store.End(t.Context(), r.sessionOf(b), EndRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if _, held := r.srv.provedAt(r.sessionOf(b)); !held {
		t.Fatal("this test stages a session the edge still holds; the watch dropped it")
	}

	if status, got := r.exchange(a, code); status != http.StatusBadRequest || got.Access != "" ||
		!strings.Contains(got.Description, "sign-in that approved") {
		t.Errorf("an approval of a session the ledger ended: %d %+v", status, got)
	}
	if r.tokens.created != 0 {
		t.Errorf("%d grants were written", r.tokens.created)
	}
}

// AN END THE LEDGER STILL REFUSES IS KEPT TO ASK AGAIN, once per grant and once per
// person at their latest fence; asked again, the person's reaches exactly what its
// fence covers, and the grant's exactly its grant.
func TestEndsTheLedgerRefusedWaitOncePerGrantAndPerson(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, revoked := r.exchange(a, r.approve(b, a))
	r.clock.advance(time.Second)
	_, covered := r.exchange(a, r.approve(b, a))

	grantOf := func(access string) *tokenRow {
		r.tokens.mu.Lock()
		defer r.tokens.mu.Unlock()
		for _, row := range r.tokens.byID {
			if row.access == webauth.HashOf(access) {
				c := *row

				return &c
			}
		}
		t.Fatalf("no grant holds that access token")

		return nil
	}

	r.tokens.mu.Lock()
	r.tokens.endErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()

	for range 3 {
		r.form("/oauth/revoke", url.Values{"token": {revoked.Refresh}, "client_id": {client}}, nil)
	}
	r.clock.advance(time.Second)
	first := r.srv.fenceTokensOf("1001")
	r.srv.endTokensOf(t.Context(), "1001", first, "test")
	r.clock.advance(time.Second)
	later := r.srv.fenceTokensOf("1001")
	r.srv.endTokensOf(t.Context(), "1001", later, "test")

	// A GRANT MADE AFTER THE LATER FENCE, which no end reaches.
	r.clock.advance(time.Second)
	again := r.signIn()
	r.tokens.mu.Lock()
	r.tokens.endErr = nil
	r.tokens.mu.Unlock()
	_, after := r.exchange(a, r.approve(again, a))
	if after.Access == "" {
		t.Fatal("no grant after the fences")
	}
	r.tokens.mu.Lock()
	r.tokens.endErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()

	r.srv.pendMu.Lock()
	waiting := len(r.srv.pendingPeople) + len(r.srv.pendingGrants)
	person := r.srv.pendingPeople["1001"]
	r.srv.pendMu.Unlock()
	if waiting != 2 || !person.madeBy.Equal(later) {
		t.Fatalf("%d ends wait, the person's at %s; want one grant's and the person's at %s", waiting,
			person.madeBy, later)
	}

	// STILL REFUSED: both wait on.
	r.srv.retryEnds(t.Context())
	r.srv.pendMu.Lock()
	waiting = len(r.srv.pendingPeople) + len(r.srv.pendingGrants)
	r.srv.pendMu.Unlock()
	if waiting != 2 {
		t.Fatalf("a retry the ledger refused forgot an end: %d wait", waiting)
	}

	r.tokens.mu.Lock()
	r.tokens.endErr = nil
	r.tokens.mu.Unlock()
	r.srv.retryEnds(t.Context())
	r.srv.pendMu.Lock()
	waiting = len(r.srv.pendingPeople) + len(r.srv.pendingGrants)
	r.srv.pendMu.Unlock()
	if waiting != 0 {
		t.Errorf("after the ledger came back %d ends wait", waiting)
	}
	if grantOf(revoked.Access).EndedAt.IsZero() || grantOf(covered.Access).EndedAt.IsZero() {
		t.Error("an end asked again did not reach a grant its fence covers")
	}
	if !grantOf(after.Access).EndedAt.IsZero() {
		t.Error("the person's end asked again reached a grant made after its fence")
	}
}

// A SIGN-IN GITHUB REFUSES ONCE IT HAS NAMED THE PERSON ends their grants, as a
// recheck would.
func TestASignInGitHubRefusesEndsThePersonsGrants(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	_, tok := r.exchange(a, r.approve(b, a))

	r.clock.advance(time.Second)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = github.ErrSignInAgain })
	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })

	if rec := r.do(http.MethodPost, "/mcp", bearer(tok.Access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the person's grant after GitHub refused their sign-in: %d", rec.Code)
	}
	if !r.tokens.endedInStore() {
		t.Error("the person's grant was not ended in the ledger")
	}
}

// A CODE VERIFIER IS WHAT PKCE ALLOWS, or nothing: an absent one never matches a
// challenge made from nothing.
func TestAVerifierIsWhatPKCEAllows(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")

	for _, verifier := range []string{"", "short", strings.Repeat("a", 129), strings.Repeat("a", 42) + " "} {
		a := newAuthorization(t, client, "https://good.test/cb", "")
		a.verifier = webauth.Secret(verifier)
		code := r.approve(b, a)
		if status, got := r.exchange(a, code); status != http.StatusBadRequest || got.Access != "" {
			t.Errorf("an exchange with verifier %q: %d %+v", verifier, status, got)
		}
	}
}

// A PROVIDER'S FAILURE AT SIGN-IN IS COULD-NOT-TELL, never the person declining:
// only access_denied is a no, and nothing the provider wrote is quoted.
func TestAProvidersFailureAtSignInIsCouldNotTell(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	for _, tc := range []struct {
		err    string
		status int
	}{{"access_denied", http.StatusForbidden}, {"server_error", http.StatusServiceUnavailable},
		{"temporarily_unavailable", http.StatusServiceUnavailable}} {
		start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
		state := mustQuery(t, start.Header().Get("Location")).Get("state")
		cb := r.do(http.MethodGet, "/auth/github/callback?error="+tc.err+"&error_description=sekrit&state="+
			url.QueryEscape(state), func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })
		if cb.Code != tc.status || strings.Contains(cb.Body.String(), "sekrit") {
			t.Errorf("a callback with error %s answered %d: %s", tc.err, cb.Code, cb.Body)
		}
	}
}

// THE QUEUE OF ENDS IS BOUNDED FOR GRANTS, NEVER FOR PEOPLE: past the bound a
// grant's end is left to the fence, and a person's still waits. Each pass asks the
// store a bounded batch, people's and grants' going first in turn, so a queue of
// people longer than a batch never keeps a grant's end waiting for ever.
func TestTheQueueOfEndsBoundsGrantsNotPeople(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	for i := range maxPendingEnds {
		r.srv.pend(pendingEnd{id: fmt.Sprintf("%032x", i), why: EndTokenRevoked, by: "test"})
	}
	r.srv.pend(pendingEnd{id: fmt.Sprintf("%032x", maxPendingEnds), why: EndTokenRevoked, by: "test"})
	for i := range 3 * retryBatch {
		r.srv.pend(pendingEnd{subjectID: fmt.Sprint(5000 + i), madeBy: r.clock.Now(), by: "test"})
	}

	if people, grants := r.srv.waitingEnds(); people != 3*retryBatch || grants != maxPendingEnds {
		t.Fatalf("%d people's and %d grants' ends wait; want %d and %d", people, grants, 3*retryBatch,
			maxPendingEnds)
	}

	calls := func() (int, int) {
		r.tokens.mu.Lock()
		defer r.tokens.mu.Unlock()

		return len(r.tokens.ends), r.tokens.personEnds
	}

	for pass := 1; pass <= 2; pass++ {
		r.srv.retryEnds(t.Context())
		grantCalls, personCalls := calls()
		if grantCalls+personCalls != pass*retryBatch {
			t.Fatalf("after %d passes the store was asked %d ends; want %d", pass, grantCalls+personCalls,
				pass*retryBatch)
		}
	}
	grantCalls, personCalls := calls()
	if grantCalls == 0 || personCalls == 0 {
		t.Errorf("two passes asked %d grants' and %d people's ends; each kind should have had a turn", grantCalls,
			personCalls)
	}
	// WHAT THE STORE TOOK LEAVES THE QUEUE, each kind by as many as it took.
	if people, grants := r.srv.waitingEnds(); people != 3*retryBatch-personCalls ||
		grants != maxPendingEnds-grantCalls {
		t.Errorf("after two passes %d people's and %d grants' ends wait; want %d and %d", people, grants,
			3*retryBatch-personCalls, maxPendingEnds-grantCalls)
	}
}

// A TOKEN RECONCILIATION ITS BUDGET CUT SHORT ANSWERS WHAT IT DID NOT READ, which
// the next pass reads first; a row that runs long yields behind the rows not yet
// read, and one refused is carried, even alone; one that read everything answers
// nothing left.
func TestATokenReconciliationCutShortKeepsWhatItDidNotRead(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	// ONE ROW A BATCH, so a cut, a slow read and a failure each fall on one row.
	r.srv.heldBatch = 1
	ids := []string{"a", "b", "c"}

	// CUT AFTER THE FIRST ROW: the rest is what is left.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.tokens.mu.Lock()
	r.tokens.onByID = func(_ context.Context, id string) {
		if id == "a" {
			cancel()
		}
	}
	r.tokens.mu.Unlock()
	if left := r.srv.reconcileTokens(ctx, r.clock.Now(), ids); strings.Join(left, ",") != "a,b,c" {
		t.Errorf("a pass cut as its first row was read left %v; want a,b,c", left)
	}

	// CUT AS THE SECOND ROW BEGINS: the first was read, the rest are left.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	r.tokens.mu.Lock()
	r.tokens.onByID = func(_ context.Context, id string) {
		if id == "b" {
			cancel2()
		}
	}
	r.tokens.mu.Unlock()
	if left := r.srv.reconcileTokens(ctx2, r.clock.Now(), ids); strings.Join(left, ",") != "b,c" {
		t.Errorf("a pass cut as its second row began left %v; want b,c", left)
	}

	// A ROW THAT RUNS PAST ITS OWN BUDGET YIELDS, as it always did: the tick ends
	// with the rows not yet read first and it behind them.
	r.tokens.mu.Lock()
	r.tokens.onByID = func(row context.Context, id string) {
		if id == "a" {
			<-row.Done()
		}
	}
	r.tokens.mu.Unlock()
	if left := r.srv.reconcileTokens(t.Context(), r.clock.Now(), ids); strings.Join(left, ",") != "b,c,a" {
		t.Errorf("a pass whose first row ran long left %v; want b,c,a", left)
	}
	// A SLOW ROW IS CARRIED EVEN ALONE: the pass is not done until it is read.
	if left := r.srv.reconcileTokens(t.Context(), r.clock.Now(), []string{"a"}); strings.Join(left, ",") != "a" {
		t.Errorf("a pass of one slow row left %v; want it carried", left)
	}

	// A ROW THAT FAILS AT ONCE IS CARRIED TOO: a refusal reads nothing, so a ledger
	// refusing every row leaves every one, and the pass is not done.
	r.tokens.mu.Lock()
	r.tokens.onByID = nil
	r.tokens.readErr = errors.New("ledger busy")
	r.tokens.mu.Unlock()
	if left := r.srv.reconcileTokens(t.Context(), r.clock.Now(), ids); strings.Join(left, ",") != "a,b,c" {
		t.Errorf("a pass whose rows all failed at once left %v; want a,b,c", left)
	}
	r.tokens.mu.Lock()
	r.tokens.readErr = nil
	r.tokens.mu.Unlock()

	r.tokens.mu.Lock()
	r.tokens.onByID = nil
	r.tokens.mu.Unlock()
	if left := r.srv.reconcileTokens(t.Context(), r.clock.Now(), ids); left != nil {
		t.Errorf("a whole pass left %v", left)
	}
}

// A SESSION THAT CANNOT BE REFRESHED HERE SIGNS IN AGAIN, and nothing of its
// person's is ended: GitHub was not asked.
func TestASessionWithoutARefreshTokenEndsAlone(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	r.gh.set(func(f *fakeGitHub) { f.expiresIn = time.Hour })
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	r.exchange(a, r.approve(b, a))

	r.gh.set(func(f *fakeGitHub) { f.refreshErr = github.ErrNoRefreshToken })
	r.clock.advance(2 * time.Hour)
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a session that cannot be refreshed answered %d", rec.Code)
	}
	if r.tokens.endedInStore() || r.srv.fenced(&Token{ID: r.tokens.only().ID, SubjectID: "1001",
		CreatedAt: r.clock.Now().Add(-time.Hour)}) {
		t.Error("the person's grant was ended or fenced though GitHub said nothing of them")
	}
	if _, held := r.srv.provedAt(r.sessionOf(b)); held {
		t.Error("the session that cannot be refreshed is still held")
	}
	id := r.sessionOf(b)
	r.store.mu.Lock()
	ended := !r.store.byID[id].EndedAt.IsZero()
	r.store.mu.Unlock()
	if !ended {
		t.Error("the session that cannot be refreshed was not ended in the store")
	}
}

// GITHUB ENDING A PERSON'S ACCESS ENDS EVERY SESSION OF THEIRS HELD HERE, not only
// the one whose recheck learnt it: another, not yet due to be asked, serves
// nothing more.
func TestLostAccessReachesEverySessionOfThePerson(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	first := r.signIn()
	r.clock.advance(2 * time.Minute)
	second := r.signIn()

	r.clock.advance(4 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	if rec := r.do(http.MethodGet, "/api/v1/jobs", first.send); rec.Code != http.StatusForbidden {
		t.Fatalf("the first session, asked again, answered %d", rec.Code)
	}

	if rec := r.do(http.MethodGet, "/api/v1/jobs", second.send); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), string(api.CodeSignInAgain)) {
		t.Errorf("another session of the person's answered %d (%s) after GitHub ended their access; want a sign-in",
			rec.Code, rec.Body.String())
	}
}

// GITHUB ENDING A PERSON'S ACCESS ENDS EVERY SESSION OF THEIRS on an edge that
// mints no tokens too.
func TestLostAccessReachesEverySessionWithoutTokens(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	first := r.signIn()
	r.clock.advance(2 * time.Minute)
	second := r.signIn()

	r.clock.advance(4 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	if rec := r.do(http.MethodGet, "/api/v1/jobs", first.send); rec.Code != http.StatusForbidden {
		t.Fatalf("the first session, asked again, answered %d", rec.Code)
	}
	if rec := r.do(http.MethodGet, "/api/v1/jobs", second.send); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), string(api.CodeSignInAgain)) {
		t.Errorf("another session of the person's answered %d (%s) after GitHub ended their access; want a sign-in",
			rec.Code, rec.Body.String())
	}
}

// A PASS CUT SHORT GOES ON WITH WHAT IT LEFT and what came into flight since it
// began, never again with what it already read, so a pass over a set that holds
// still ends.
func TestAPassGoesOnWithWhatItLeftAndWhatIsNew(t *testing.T) {
	t.Parallel()

	ids, pass := passOf(nil, nil, false, []string{"a", "b", "c", "d"})
	if strings.Join(ids, ",") != "a,b,c,d" {
		t.Fatalf("a new pass reads %v", ids)
	}

	// A, B READ; C, D LEFT; E CAME INTO FLIGHT; A, B, C, D STILL IN FLIGHT.
	ids, pass = passOf([]string{"c", "d"}, pass, false, []string{"a", "b", "c", "d", "e"})
	if strings.Join(ids, ",") != "c,d,e" {
		t.Errorf("a pass going on reads %v; want c,d,e", ids)
	}

	// THE PASS ENDED: the next begins with everything in flight.
	if ids, _ = passOf(nil, pass, false, []string{"a", "e"}); strings.Join(ids, ",") != "a,e" {
		t.Errorf("a pass after an ended one reads %v; want a,e", ids)
	}

	// CUT SHORT TOO OFTEN (two rows that keep running long): it begins again, so a
	// row it read once is read again.
	if ids, _ = passOf([]string{"c", "d", "x"}, pass, true, []string{"a", "c", "d"}); strings.Join(ids, ",") != "c,d,a" {
		t.Errorf("a pass begun again reads %v; want c,d,a: what it left and is in flight first", ids)
	}
}

// A LOSS THAT OVERTAKES A SIGN-IN'S WRITE ends the session as soon as it is held:
// no cookie is sent, and its row is ended.
func TestALossDuringASignInsWriteEndsItsSession(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.store.mu.Lock()
	r.store.createHook = func() {
		r.clock.advance(time.Second)
		r.srv.fenceTokensOf("1001")
	}
	r.store.mu.Unlock()

	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]
	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code != http.StatusForbidden || cookiesOf(cb)["__Host-billet-session"] != nil {
		t.Fatalf("a sign-in the loss overtook answered %d with cookies %v", cb.Code, cookiesOf(cb))
	}

	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	if len(r.store.byID) != 1 {
		t.Fatalf("the sign-in wrote %d rows; want the one", len(r.store.byID))
	}
	for id, row := range r.store.byID {
		if row.EndedAt.IsZero() {
			t.Errorf("the session %s still stands", id)
		}
	}
}

// A CONSENT FORM WITH TWO ANSWERS, OR NONE, approves nothing.
func TestAConsentWithoutOneDecisionApprovesNothing(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()
	client := r.register("x", "https://good.test/cb")
	for name, decisions := range map[string][]string{"both": {"approve", "deny"}, "none": nil,
		"another word": {"yes"}} {
		a := newAuthorization(t, client, "https://good.test/cb", "")
		page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send)
		fields := consentFields(t, page.Body.String())
		fields.Del("decision")
		for _, d := range decisions {
			fields.Add("decision", d)
		}
		rec := r.form("/oauth/authorize", fields, func(req *http.Request) {
			b.send(req)
			req.Header.Set("Origin", origin)
		})
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Header().Get("Location"), "code=") {
			t.Errorf("a consent with %s answered %d %s", name, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// A CALLBACK CARRYING BOTH AN ERROR AND A CODE is no answer: could-not-tell, and no
// session.
func TestACallbackWithAnErrorAndACodeIsNoAnswer(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]
	cb := r.do(http.MethodGet, "/auth/github/callback?error=access_denied&code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code != http.StatusServiceUnavailable || cookiesOf(cb)["__Host-billet-session"] != nil {
		t.Errorf("a callback with an error and a code answered %d", cb.Code)
	}
}

// A PASS CUT SHORT EVERY TICK BY TWO SLOW ROWS reads them first each tick and, on the
// tick after its maxCuts-th cut, begins again: what it left first, what is still in
// flight, then the row it read once; a row that left flight is dropped.
func TestATokenPassCutShortTooOftenBeginsAgain(t *testing.T) {
	t.Parallel()

	var p tokenPass
	if got := strings.Join(p.next([]string{"h", "a", "b", "gone"}, time.Time{}), ","); got != "h,a,b,gone" {
		t.Fatalf("the first tick reads %s", got)
	}

	// H IS READ; A, B AND GONE RUN LONG; GONE THEN LEAVES FLIGHT.
	inflight := []string{"h", "a", "b"}
	left := []string{"a", "b", "gone"}
	for cut := 1; cut <= maxCuts; cut++ {
		if p.after(left) {
			t.Fatal("a pass cut short ended")
		}
		got := p.next(inflight, time.Time{})
		if cut < maxCuts {
			if strings.Join(got, ",") != strings.Join(left, ",") {
				t.Fatalf("after cut %d the pass reads %v; want what it left, %v", cut, got, left)
			}

			continue
		}
		if strings.Join(got, ",") != "a,b,h" {
			t.Errorf("after cut %d the pass reads %v; want a,b,h", cut, got)
		}
	}

	if !p.after(nil) || p.underway() || p.read != nil {
		t.Errorf("a pass that ended kept %+v", p)
	}
}

// A CALLBACK WHOSE QUERY DOES NOT PARSE is read as none: no session.
func TestACallbackWhoseQueryDoesNotParseIsNone(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]
	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&error=%zz&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code == http.StatusSeeOther || cookiesOf(cb)["__Host-billet-session"] != nil {
		t.Errorf("a callback whose query does not parse answered %d", cb.Code)
	}
}
