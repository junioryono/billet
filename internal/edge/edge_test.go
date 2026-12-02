package edge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

const origin = "https://billet.example.com"

// clock is a test's settable time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// memStore is a session store in memory, which can be made to fail.
type memStore struct {
	mu        sync.Mutex
	byHash    map[string]*Session
	byID      map[string]*Session
	now       func() time.Time
	readErr   error
	createErr error
	created   int
	// links is each linked subject's GitHub account, by issuer and subject, and
	// linkErr and linkReadErr make writing and reading one fail.
	links       map[[2]string]GitHubLink
	linkErr     error
	linkReadErr error
	// beforeWrite, when set, runs as a link or an unlink reaches the store, before
	// it judges anything: what lands between the edge's checks and the ledger's.
	beforeWrite func()
	// afterRead, when set, runs once as the next read of a session returns: what
	// lands between a request reading its row and building its grant.
	afterRead func()
	// onRead, when set, runs as every read of the session whose token hash it names
	// returns.
	onRead struct {
		hash string
		run  func()
	}
	// linkAppliedErr, when set, is answered by a link after it was applied, as a
	// commit whose answer was lost is.
	linkAppliedErr error
	// endErr, when set, is answered by every End, and endFails by an End of the
	// sessions it names.
	endErr   error
	endFails map[string]bool
	// beforeEnd, when set, runs once as the next End begins, outside the lock: what
	// lands while an end is being written.
	beforeEnd func()
	// unlinkAppliedErr, when set, is answered by an unlink after it was applied.
	unlinkAppliedErr error
	// duringCreate, when set, runs once as the next session write begins, with
	// the store's lock held: what passes while the ledger writes.
	duringCreate func()
	// unlinks and linksAsked count the unlinks and links asked of the store.
	unlinks, linksAsked int
	// endHook, when set, runs as an end begins, outside the lock: where a test
	// holds a ledger write open; createHook runs as a create returns, outside it.
	endHook    func()
	createHook func()
	readCount  int
}

// reads is how many times a session was read.
func (m *memStore) reads() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.readCount
}

func newMemStore(now func() time.Time) *memStore {
	return &memStore{byHash: map[string]*Session{}, byID: map[string]*Session{}, now: now,
		links: map[[2]string]GitHubLink{}}
}

// CreateLinked answers as the ledger does: the session written carrying its
// subject's link, read with it.
func (m *memStore) CreateLinked(_ context.Context, n NewSession) (GitHubLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.linkReadErr != nil {
		return GitHubLink{}, m.linkReadErr
	}
	link := m.links[[2]string{n.Issuer, n.Subject}]
	if err := m.createLocked(n); err != nil {
		return GitHubLink{}, err
	}
	m.byID[n.ID].Linked = link

	return link, nil
}

// Link answers as the ledger does: one GitHub account to one subject of an
// issuer, only from a standing session of that subject an issuer signed in, and
// the subject's other sessions not carrying it ended.
func (m *memStore) Link(_ context.Context, l NewLink) (int64, error) {
	if m.beforeWrite != nil {
		m.beforeWrite()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.linksAsked++
	if m.linkErr != nil {
		return 0, m.linkErr
	}
	if !l.NotAfter.IsZero() && !m.now().Before(l.NotAfter) {
		return 0, ErrLinkTooLate
	}
	// THE SESSION BEFORE THE HOLDER, as the ledger reads them: a session that no
	// longer stands learns nothing of who holds the account.
	s, ok := m.byID[l.SessionID]
	if !ok || s.Kind != webauth.KindOIDC || s.Issuer != l.Issuer || s.Subject != l.Subject || !s.standsAt(m.now()) {
		return 0, ErrNoSession
	}
	for k, v := range m.links {
		if k[0] == l.Issuer && k[1] != l.Subject && v.ID == l.GitHub.ID {
			if !l.NotAfter.IsZero() && !m.now().Before(l.NotAfter) {
				return 0, ErrLinkTooLate
			}

			return 0, ErrLinkedElsewhere
		}
	}
	// STILL VOUCHED FOR, by a clock read last, as the ledger's transaction ends.
	if last := m.now(); (!l.NotAfter.IsZero() && !last.Before(l.NotAfter)) || !s.standsAt(last) {
		if !s.standsAt(last) {
			return 0, ErrNoSession
		}

		return 0, ErrLinkTooLate
	}
	s.Linked = l.GitHub
	s.LinkVersion++
	m.links[[2]string{l.Issuer, l.Subject}] = l.GitHub

	now := m.now()
	var ended int64
	for _, o := range m.byID {
		if o.ID != s.ID && o.Issuer == l.Issuer && o.Subject == l.Subject && o.standsAt(now) &&
			o.Linked.ID != l.GitHub.ID {
			o.EndedAt = now
			ended++
		}
		if o.ID != s.ID && o.Issuer == l.Issuer && o.Subject == l.Subject && o.standsAt(now) &&
			o.Linked.ID == l.GitHub.ID && o.Linked.Login != l.GitHub.Login {
			o.Linked.Login = l.GitHub.Login
			o.LinkVersion++
		}
	}
	if m.linkAppliedErr != nil {
		return 0, m.linkAppliedErr
	}

	return ended, nil
}

// Unlink answers as the ledger does: the link gone and every session of the
// subject ended, or nothing done for a subject with none.
func (m *memStore) Unlink(_ context.Context, issuer, subject, sessionID string, notAfter time.Time,
	expect int64,
) (bool, int64, error) {
	if m.beforeWrite != nil {
		m.beforeWrite()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unlinks++
	if m.linkErr != nil {
		return false, 0, m.linkErr
	}
	if expect <= 0 {
		return false, 0, fmt.Errorf("an unlink names the account it removes, not %d", expect)
	}
	if !notAfter.IsZero() && !m.now().Before(notAfter) {
		return false, 0, ErrLinkTooLate
	}
	from, ok := m.byID[sessionID]
	if !ok || from.Kind != webauth.KindOIDC || from.Issuer != issuer || from.Subject != subject ||
		!from.standsAt(m.now()) {
		return false, 0, ErrNoSession
	}
	current, ok := m.links[[2]string{issuer, subject}]
	switch {
	case ok && current.ID != expect:
		if !notAfter.IsZero() && !m.now().Before(notAfter) {
			return false, 0, ErrLinkTooLate
		}

		return false, 0, ErrLinkChanged
	case !ok:
		// NOTHING TO REMOVE is answered only to a request still vouched for, judged
		// last as the ledger judges it.
		if !notAfter.IsZero() && !m.now().Before(notAfter) {
			return false, 0, ErrLinkTooLate
		}

		return false, 0, nil
	}
	if last := m.now(); !notAfter.IsZero() && !last.Before(notAfter) {
		return false, 0, ErrLinkTooLate
	} else if !from.standsAt(last) {
		return false, 0, ErrNoSession
	}
	delete(m.links, [2]string{issuer, subject})

	var ended int64
	for _, s := range m.byID {
		if s.Issuer == issuer && s.Subject == subject && s.standsAt(m.now()) {
			s.EndedAt = m.now()
			ended++
		}
	}

	if m.unlinkAppliedErr != nil {
		return false, 0, m.unlinkAppliedErr
	}

	return true, ended, nil
}

func (m *memStore) Create(ctx context.Context, n NewSession) error {
	m.mu.Lock()
	hook := m.createHook
	m.mu.Unlock()
	if err := m.create(ctx, n); err != nil {
		return err
	}
	if hook != nil {
		hook()
	}

	return nil
}

func (m *memStore) create(_ context.Context, n NewSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.createLocked(n)
}

// createLocked writes a session with m.mu held.
func (m *memStore) createLocked(n NewSession) error {
	if m.duringCreate != nil {
		during := m.duringCreate
		m.duringCreate = nil
		during()
	}
	if m.createErr != nil {
		return m.createErr
	}
	s := &Session{ID: n.ID, CSRFHash: n.CSRFHash, Kind: n.Kind, Issuer: n.Issuer, Subject: n.Subject,
		SubjectID: n.SubjectID, DisplayName: n.DisplayName, CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt,
		ByAssertion: n.ByAssertion}
	m.byHash[n.TokenHash], m.byID[n.ID] = s, s
	m.created++

	return nil
}

func (m *memStore) Read(_ context.Context, hash string) (Session, error) {
	m.mu.Lock()
	m.readCount++
	if m.readErr != nil {
		m.mu.Unlock()

		return Session{}, m.readErr
	}
	s, ok := m.byHash[hash]
	var row Session
	if ok {
		row = *s
	}
	after := m.afterRead
	m.afterRead = nil
	every := m.onRead
	m.mu.Unlock()

	if after != nil {
		after()
	}
	if every.run != nil && every.hash == hash {
		every.run()
	}
	if !ok {
		return Session{}, ErrNoSession
	}

	return row, nil
}

func (m *memStore) End(_ context.Context, id, _, _ string) (bool, error) {
	m.mu.Lock()
	before := m.beforeEnd
	m.beforeEnd = nil
	hook := m.endHook
	m.mu.Unlock()
	if before != nil {
		before()
	}
	if hook != nil {
		hook()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.endErr != nil {
		return false, m.endErr
	}
	if m.endFails[id] {
		return false, errors.New("the ledger is away for this session")
	}
	s, ok := m.byID[id]
	if !ok || !s.EndedAt.IsZero() {
		return false, nil
	}
	s.EndedAt = m.now()

	return true, nil
}

// EndedSince answers as the ledger's query does: after the cursor, oldest first
// by time and then id, at most limit.
func (m *memStore) EndedSince(_ context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []EndedSession
	for _, s := range m.byID {
		switch {
		case s.EndedAt.IsZero() || s.EndedAt.Before(since):
		case s.EndedAt.Equal(since) && s.ID <= afterID:
		default:
			out = append(out, EndedSession{ID: s.ID, EndedAt: s.EndedAt})
		}
	}
	slices.SortFunc(out, func(a, b EndedSession) int {
		if c := a.EndedAt.Compare(b.EndedAt); c != 0 {
			return c
		}

		return strings.Compare(a.ID, b.ID)
	})

	return out[:min(len(out), limit)], nil
}

// Standing answers as the ledger's query does: the ids standing at now after
// afterID, in id order, at most limit.
func (m *memStore) Standing(_ context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id, s := range m.byID {
		if s.EndedAt.IsZero() && s.ExpiresAt.After(now) && id > afterID {
			out = append(out, id)
		}
	}
	slices.Sort(out)

	return out[:min(len(out), limit)], nil
}

func (m *memStore) only() *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.byID {
		return s
	}

	return nil
}

// fakeGitHub is the sign-in App's user authorisation, scripted and counted.
type fakeGitHub struct {
	mu                       sync.Mutex
	repos                    []string
	exchangeErr, userErr     error
	visibleErr, refreshErr   error
	expiresIn                time.Duration
	calls                    int
	refreshed, visibleCalled int
	// panics makes VisibleRepositories panic, as a client parsing an answer it did
	// not expect could.
	panics        bool
	lastChallenge string
	// rotation counts the refreshes that rotated the tokens; gate, when set,
	// holds every listing until it is closed.
	rotation int
	gate     chan struct{}
	// listing, when set, is told each time a listing reaches the gate.
	listing chan struct{}
	// stall makes VisibleRepositories wait for its caller's context to end, and
	// answer what ended it.
	stall bool
}

func (f *fakeGitHub) AuthorizeURL(redirect, state, challenge string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastChallenge = challenge

	return "https://github.test/login/oauth/authorize?" + url.Values{"redirect_uri": {redirect},
		"state": {state}, "code_challenge": {challenge}}.Encode()
}

func (f *fakeGitHub) Exchange(_ context.Context, code, _, verifier string, now time.Time) (github.UserToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.exchangeErr != nil {
		return github.UserToken{}, f.exchangeErr
	}
	if code != "the-code" || webauth.Challenge(webauth.Secret(verifier)) != f.lastChallenge {
		return github.UserToken{}, github.ErrSignInRefused
	}
	t := github.UserToken{Access: github.UserCredential(f.currentAccess()),
		Refresh: github.UserCredential(f.currentRefresh())}
	if f.expiresIn > 0 {
		t.ExpiresAt = now.Add(f.expiresIn)
	}

	return t, nil
}

// Refresh rotates both tokens, as GitHub's refresh does: the refresh token it
// was given is spent, and a later refresh or read with the old access token is
// refused.
func (f *fakeGitHub) Refresh(_ context.Context, t github.UserToken, now time.Time) (github.UserToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.refreshed++
	if f.refreshErr != nil {
		return github.UserToken{}, f.refreshErr
	}
	if t.Refresh.Reveal() != f.currentRefresh() {
		return github.UserToken{}, github.ErrSignInAgain
	}
	f.rotation++

	return github.UserToken{Access: github.UserCredential(f.currentAccess()),
		Refresh: github.UserCredential(f.currentRefresh()), ExpiresAt: now.Add(time.Hour)}, nil
}

// currentAccess and currentRefresh are the tokens GitHub accepts now.
func (f *fakeGitHub) currentAccess() string  { return fmt.Sprintf("gho_access_%d", f.rotation) }
func (f *fakeGitHub) currentRefresh() string { return fmt.Sprintf("ghr_refresh_%d", f.rotation) }

func (f *fakeGitHub) User(context.Context, github.UserToken) (github.SignInUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.userErr != nil {
		return github.SignInUser{}, f.userErr
	}

	return github.SignInUser{Login: "OctoCat", ID: 1001, Name: "Mona"}, nil // the session keeps it lower-cased
}

// VisibleRepositories answers for the current access token alone, after the
// gate opens when one is set.
func (f *fakeGitHub) VisibleRepositories(ctx context.Context, t github.UserToken) ([]string, error) {
	f.mu.Lock()
	gate, listing, stall := f.gate, f.listing, f.stall
	f.mu.Unlock()
	if stall {
		if listing != nil {
			listing <- struct{}{}
		}
		<-ctx.Done()

		return nil, fmt.Errorf("%w: %w", github.ErrSignInAgain, ctx.Err())
	}
	if gate != nil {
		if listing != nil {
			listing <- struct{}{}
		}
		<-gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.visibleCalled++
	if f.panics {
		panic("a malformed answer")
	}
	switch {
	case f.visibleErr != nil:
		return nil, f.visibleErr
	case t.Access.Reveal() != f.currentAccess():
		return nil, github.ErrSignInAgain
	}

	return append([]string(nil), f.repos...), nil
}

func (f *fakeGitHub) set(edit func(*fakeGitHub)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f)
}

func (f *fakeGitHub) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// fakeIssuer is one OIDC issuer, scripted and counted.
type fakeIssuer struct {
	mu        sync.Mutex
	name      string
	audience  string
	verifyErr error
	claims    oidc.Claims
	verified  int
	nonce     string
	// during, when set, runs inside Verify: the time asking the issuer takes.
	during func()
}

func (f *fakeIssuer) Name() string     { return f.name }
func (f *fakeIssuer) CanSignIn() bool  { return true }
func (f *fakeIssuer) Audience() string { return f.audience }

func (f *fakeIssuer) Verify(context.Context, string, time.Time) (oidc.Claims, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verified++
	if f.during != nil {
		f.during()
	}
	if f.verifyErr != nil {
		return oidc.Claims{}, f.verifyErr
	}

	return f.claims, nil
}

func (f *fakeIssuer) AuthorizeURL(_ context.Context, redirect, state, nonce, _ string, _ time.Time) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonce = nonce

	return "https://idp.test/authorize?" + url.Values{"redirect_uri": {redirect}, "state": {state}}.Encode(), nil
}

func (f *fakeIssuer) Exchange(_ context.Context, code, _, _, nonce string, _ time.Time) (oidc.Claims, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if code != "the-code" || nonce != f.nonce {
		return oidc.Claims{}, oidc.ErrRefused
	}

	return f.claims, nil
}

// whoAPI answers who the request is for and what they see, and, at /api/v1/wait,
// waits until the request ends, saying so on ended.
type whoAPI struct {
	entered chan struct{}
	ended   chan struct{}
	// deadlines is the deadline each held-open request's context had as it
	// entered, zero for none, and whether it was already over.
	deadlines chan entry
}

// entry is what a held-open request's context said as it entered the API.
type entry struct {
	deadline time.Time
	over     bool
}

func newWhoAPI() *whoAPI {
	return &whoAPI{entered: make(chan struct{}, 4), ended: make(chan struct{}, 4), deadlines: make(chan entry, 4)}
}

func (a *whoAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g, ok := webauth.GrantFrom(r.Context())
	if !ok {
		http.Error(w, "no grant", http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/api/v1/wait" {
		deadline, _ := r.Context().Deadline()
		select {
		case a.deadlines <- entry{deadline: deadline, over: r.Context().Err() != nil}:
		default:
		}
		a.entered <- struct{}{}
		<-r.Context().Done()
		a.ended <- struct{}{}

		return
	}
	login, _ := g.Principal.GitHubLogin()
	id, _ := g.Principal.GitHubID()
	encodeAnswer(w, map[string]any{"subject": g.Principal.Subject, "kind": g.Principal.Kind,
		"repositories": g.Scope().Repositories(), "owners": g.Scope().Owners(), "github": login, "github_id": id,
		"application": g.Principal.ApplicationID, "key": g.Principal.KeyID, "scopes": g.Scopes})
}

type rig struct {
	t      *testing.T
	clock  *clock
	store  *memStore
	gh     *fakeGitHub
	issuer *fakeIssuer
	api    *whoAPI
	srv    *Server
	h      http.Handler
	// browsers are the browsers a test recorded by their session's id.
	browsers map[string]signedIn
	// proxy, when set, is an identity-aware proxy's issuer the edge also trusts,
	// "access", whose people may link GitHub and so whose cookie is never read;
	// elsewhere is a second, whose grant covers nothing served; plain a third,
	// whose people do not link, read from the header or the cookie.
	proxy, elsewhere, plain *tokenIssuer
}

func newRig(t *testing.T, now func() time.Time) *rig {
	t.Helper()

	r := &rig{t: t, browsers: map[string]signedIn{}, gh: &fakeGitHub{repos: []string{"acme/api", "globex/x"}},
		issuer: &fakeIssuer{name: "https://idp.example.com", audience: "billet-edge",
			claims: oidc.Claims{Subject: "u-1", Name: "Ursula"}},
		api: newWhoAPI()}
	if now == nil {
		r.clock = &clock{now: time.Now().UTC().Truncate(time.Second)}
		now = r.clock.Now
	}
	r.store = newMemStore(now)
	r.restart(t.Context(), now)

	return r
}

// restart is a new edge over the same store, as a controller restart is: it holds
// no grant the old one held.
func (r *rig) restart(ctx context.Context, now func() time.Time) {
	issuers := []Issuer{{Route: "corp", Verifier: r.issuer, Grant: webauth.NewScope(nil, []string{"acme/infra"})}}
	if r.proxy != nil {
		source := &AssertionSource{Header: proxyHeader, Cookie: proxyCookie}
		issuers = append(issuers,
			Issuer{Route: "access", Verifier: r.proxy, Grant: webauth.NewScope(nil, []string{"acme/infra"}),
				Assertion: source, LinkGitHub: true},
			Issuer{Route: "elsewhere", Verifier: r.elsewhere,
				Grant: webauth.NewScope(nil, []string{"globex/x"}), Assertion: source},
			Issuer{Route: "plain", Verifier: r.plain, Grant: webauth.NewScope(nil, []string{"acme/infra"}),
				Assertion: source})
	}

	srv, err := New(ctx, Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour, Recheck: 5 * time.Minute,
		Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh, Issuers: issuers,
		API: r.api, Schema: []byte(`{}`), Now: now, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	r.srv, r.h = srv, srv.Handler()
}

func (r *rig) do(method, target string, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.t.Context(), method, origin+target, http.NoBody)
	if edit != nil {
		edit(req)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)

	return rec
}

// cookiesOf is the cookies a response set, by name.
func cookiesOf(rec *httptest.ResponseRecorder) map[string]*http.Cookie {
	out := map[string]*http.Cookie{}
	for _, c := range rec.Result().Cookies() {
		out[c.Name] = c
	}

	return out
}

// signedIn is a browser that signed in with GitHub: its session cookie and CSRF
// token.
type signedIn struct{ session, csrf string }

func (b signedIn) send(req *http.Request) {
	req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: b.session})
}

func (r *rig) signIn() signedIn {
	r.t.Helper()

	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	if start.Code != http.StatusFound {
		r.t.Fatalf("start: %d %s", start.Code, start.Body)
	}
	state := mustQuery(r.t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]
	if signin == nil || !signin.HttpOnly || !signin.Secure {
		r.t.Fatalf("the sign-in cookie is %+v", signin)
	}

	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != origin+"/jobs" {
		r.t.Fatalf("callback: %d %s %s", cb.Code, cb.Header().Get("Location"), cb.Body)
	}
	c := cookiesOf(cb)
	s, csrf := c["__Host-billet-session"], c["__Host-billet-csrf"]
	if s == nil || !s.HttpOnly || !s.Secure || s.SameSite != http.SameSiteLaxMode || csrf == nil || csrf.HttpOnly {
		r.t.Fatalf("session cookies %+v and %+v", s, csrf)
	}

	return signedIn{session: s.Value, csrf: csrf.Value}
}

func mustQuery(t *testing.T, location string) url.Values {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse %q: %v", location, err)
	}

	return u.Query()
}

// codeOf is a refusal's code, and for a body that is not a refusal a code no
// test expects, naming what it was.
func codeOf(rec *httptest.ResponseRecorder) string {
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		return "not a refusal: " + rec.Body.String()
	}

	return e.Error.Code
}

// A MEMBER SIGNS IN AND SEES ONLY WHAT IS SERVED: the session is written only
// after GitHub answered who they are and what they may see, and its grant holds
// the served repositories GitHub listed and nothing else.
func TestAMemberSignsInAndSeesOnlyWhatIsServed(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	who := r.do(http.MethodGet, "/api/v1/anything", b.send)
	var got struct {
		Subject      string
		Kind         string
		Repositories []string
	}
	if err := json.Unmarshal(who.Body.Bytes(), &got); err != nil || who.Code != http.StatusOK {
		t.Fatalf("%d %v %s", who.Code, err, who.Body)
	}
	if got.Subject != "octocat" || got.Kind != "github" || strings.Join(got.Repositories, ",") != "acme/api" {
		t.Errorf("grant = %+v; want octocat seeing acme/api alone, never the unserved globex/x", got)
	}

	s := r.store.only()
	if s == nil || s.Subject != "octocat" || s.SubjectID != "1001" || s.Kind != webauth.KindGitHub ||
		!s.ExpiresAt.Equal(r.clock.Now().Add(12*time.Hour)) || s.CSRFHash != webauth.HashOf(b.csrf) {
		t.Errorf("the stored session is %+v", s)
	}
	if !strings.Contains(who.Header().Get("Strict-Transport-Security"), "max-age") ||
		who.Header().Get("Cache-Control") != "no-store" || who.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", who.Header())
	}
}

// A PERSON WHO SEES NOTHING SERVED IS REFUSED, AND NOTHING IS WRITTEN FOR THEM;
// and every read GitHub does not answer refuses as could-not-tell, also writing
// nothing.
func TestASignInThatProvesNothingWritesNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit   func(*fakeGitHub)
		status int
	}{
		"a stranger":                       {func(f *fakeGitHub) { f.repos = []string{"globex/x"} }, http.StatusForbidden},
		"nobody":                           {func(f *fakeGitHub) { f.repos = nil }, http.StatusForbidden},
		"a code GitHub refuses":            {func(f *fakeGitHub) { f.exchangeErr = github.ErrSignInRefused }, http.StatusForbidden},
		"an exchange GitHub never answers": {func(f *fakeGitHub) { f.exchangeErr = errors.New("eof") }, http.StatusServiceUnavailable},
		"a user GitHub never answers":      {func(f *fakeGitHub) { f.userErr = errors.New("eof") }, http.StatusServiceUnavailable},
		"repositories GitHub never lists":  {func(f *fakeGitHub) { f.visibleErr = errors.New("502") }, http.StatusServiceUnavailable},
		"too many repositories":            {func(f *fakeGitHub) { f.visibleErr = github.ErrTooManyRepositories }, http.StatusForbidden},
	} {
		r := newRig(t, nil)
		r.gh.set(tc.edit)

		start := r.do(http.MethodGet, "/auth/github/start", nil)
		state := mustQuery(t, start.Header().Get("Location")).Get("state")
		cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
			func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })

		if cb.Code != tc.status || cookiesOf(cb)["__Host-billet-session"] != nil || r.store.created != 0 {
			t.Errorf("%s: %d, session cookie %v, %d sessions written; want %d and nothing", name, cb.Code,
				cookiesOf(cb)["__Host-billet-session"], r.store.created, tc.status)
		}
		if strings.Contains(cb.Body.String(), "eof") || strings.Contains(cb.Body.String(), "502") {
			t.Errorf("%s: the refusal repeats what GitHub said: %s", name, cb.Body)
		}
	}
}

// A CALLBACK THIS PROCESS DID NOT BEGIN IS REFUSED BEFORE ANYTHING IS ASKED OF
// GITHUB: no sign-in cookie, a state that differs, a cookie another key sealed,
// or one past its life.
func TestACallbackNotBegunHereAsksNobody(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	start := r.do(http.MethodGet, "/auth/github/start", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	cookie := cookiesOf(start)["__Host-billet-signin"]
	forged := *cookie
	forged.Value = strings.Replace(cookie.Value, ".", ".x", 1)

	other := newRig(t, nil)
	otherStart := other.do(http.MethodGet, "/auth/github/start", nil)
	otherState := mustQuery(t, otherStart.Header().Get("Location")).Get("state")

	for name, tc := range map[string]struct {
		state  string
		cookie *http.Cookie
	}{
		"no cookie":                 {state, nil},
		"another state":             {"not-the-state", cookie},
		"a forged seal":             {state, &forged},
		"another process's sign-in": {otherState, cookiesOf(otherStart)["__Host-billet-signin"]},
	} {
		cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(tc.state),
			func(req *http.Request) {
				if tc.cookie != nil {
					req.AddCookie(tc.cookie)
				}
			})
		if cb.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, cb.Code)
		}
	}

	r.clock.advance(11 * time.Minute)
	late := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(cookie) })
	if late.Code != http.StatusBadRequest {
		t.Errorf("a sign-in past its life: %d", late.Code)
	}

	if n := r.gh.asked(); n != 0 {
		t.Errorf("callbacks this process did not begin asked GitHub %d times", n)
	}
}

// A SIGN-IN SENDS ITS PERSON BACK TO A PATH ON THIS ORIGIN AND NOWHERE ELSE.
func TestASignInReturnsOnlyToThisOrigin(t *testing.T) {
	t.Parallel()

	for ret, want := range map[string]string{"/jobs/x": "/jobs/x", "//evil.example": "/",
		"https://evil.example": "/", "/\\evil": "/", "": "/"} {
		if got := returnPath(ret); got != want {
			t.Errorf("returnPath(%q) = %q; want %q", ret, got, want)
		}
	}
}

// NO CREDENTIAL IS REFUSED, AND TWO ARE TOO, before anything is read.
func TestARequestNeedsExactlyOneCredential(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	if rec := r.do(http.MethodGet, "/api/v1/jobs", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credential: %d", rec.Code)
	}

	b := r.signIn()
	both := r.do(http.MethodGet, "/api/v1/jobs", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Authorization", "Bearer x.y.z")
	})
	if both.Code != http.StatusBadRequest || r.issuer.verified != 0 {
		t.Errorf("a cookie and a bearer: %d after %d verifications", both.Code, r.issuer.verified)
	}
}

// A SESSION ROW THAT CANNOT BE READ IS COULD-NOT-TELL, AND A SESSION THAT CANNOT
// BE WRITTEN SIGNS NOBODY IN.
func TestAStoreThatCannotAnswerRefusesAsUnknown(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	r.store.mu.Lock()
	r.store.readErr = errors.New("ledger busy")
	r.store.mu.Unlock()
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusServiceUnavailable ||
		cookiesOf(rec)["__Host-billet-session"] != nil {
		t.Errorf("an unreadable session: %d, cookies %v", rec.Code, cookiesOf(rec))
	}

	w := newRig(t, nil)
	w.store.createErr = errors.New("ledger busy")
	start := w.do(http.MethodGet, "/auth/github/start", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	cb := w.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })
	if cb.Code != http.StatusServiceUnavailable || cookiesOf(cb)["__Host-billet-session"] != nil {
		t.Errorf("an unwritable session: %d, cookies %v", cb.Code, cookiesOf(cb))
	}
}

// A SESSION ENDED ANYWHERE IS REFUSED ON ITS NEXT REQUEST, and so is one past its
// expiry.
func TestAnEndedOrExpiredSessionIsRefusedOnItsNextRequest(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	if _, err := r.store.End(t.Context(), r.store.only().ID, EndRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if rec := r.do(http.MethodGet, "/api/v1/jobs", b.send); rec.Code != http.StatusUnauthorized ||
		cookiesOf(rec)["__Host-billet-session"].MaxAge >= 0 {
		t.Errorf("a revoked session: %d", rec.Code)
	}

	e := newRig(t, nil)
	eb := e.signIn()
	e.clock.advance(12 * time.Hour)
	if rec := e.do(http.MethodGet, "/api/v1/jobs", eb.send); rec.Code != http.StatusUnauthorized {
		t.Errorf("an expired session: %d", rec.Code)
	}
}

// A REVOCATION ENDS THE REQUESTS ITS SESSION AUTHORISED, through the watch, and
// an idle edge reads nothing.
func TestARevocationEndsWhatTheSessionAuthorised(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		reads := &countingStore{memStore: r.store}
		r.srv.opts.Store = reads
		go r.srv.Watch(ctx)

		time.Sleep(10 * watchEvery)
		synctest.Wait()
		if n := reads.endedSince(); n != 0 {
			t.Fatalf("an idle edge read the store %d times", n)
		}

		b := r.signIn()
		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", b.send).Code }()
		<-r.api.entered

		if _, err := r.store.End(t.Context(), r.store.only().ID, EndRevoked, "root"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()

		select {
		case <-r.api.ended:
		default:
			t.Fatal("the request the revoked session authorised is still running")
		}
		<-done
		if reads.endedSince() == 0 {
			t.Error("the watch never asked the store what ended")
		}
		stop()
	})
}

// A REVOCATION BEHIND A FULL PAGE OF ENDS STAMPED WITH ONE INSTANT STILL ENDS
// WHAT ITS SESSION AUTHORISED: the watch pages through the instant by id rather
// than reading its first page again.
func TestTheWatchPagesThroughSessionsEndedInOneInstant(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		b := r.signIn()
		live := r.store.only().ID
		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", b.send).Code }()
		<-r.api.entered

		// EVERY ROW BELOW SORTS BEFORE THE LIVE SESSION ('!' is below every hex
		// digit) and is stamped with the instant its revocation is, since the
		// bubble's clock moves only when it sleeps.
		at := time.Now()
		r.store.mu.Lock()
		for i := range watchBatch + 100 {
			id := fmt.Sprintf("!%04d", i)
			r.store.byID[id] = &Session{ID: id, EndedAt: at}
		}
		r.store.mu.Unlock()
		if ended, err := r.store.End(t.Context(), live, EndRevoked, "root"); err != nil || !ended {
			t.Fatalf("revoke: %v, %v", ended, err)
		}

		time.Sleep(3 * watchEvery)
		synctest.Wait()

		select {
		case <-r.api.ended:
		default:
			t.Fatal("the request a session revoked behind a full page authorised is still running")
		}
		<-done
		stop()
	})
}

// AN END THE WATCH'S OVERLAP NEVER SHOWS STILL ENDS WHAT ITS SESSION AUTHORISED:
// one stamped a minute in the past, as a commit that became visible late or a
// host whose clock runs behind would leave it, is found by the reconciliation.
func TestAnEndStampedBehindTheOverlapIsStillReconciled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		b := r.signIn()
		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", b.send).Code }()
		<-r.api.entered

		ended := r.store.only()
		r.store.mu.Lock()
		ended.EndedAt = time.Now().Add(-time.Minute)
		r.store.mu.Unlock()

		time.Sleep(2 * watchEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
			t.Fatal("the stale end reached the watch's look; this test proves nothing about reconciling")
		default:
		}

		time.Sleep(reconcileEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
		default:
			t.Fatal("the request a session ended behind the overlap authorised is still running")
		}
		<-done
		stop()
	})
}

// A RECONCILIATION LONGER THAN ONE LOOK READS GOES ON AT THE NEXT: more sessions
// stand between the two held, in id order, than one look reads, and the pass
// still reaches the higher, which ended behind the overlap, and ends its grant,
// while the lower, which stands, keeps its own.
func TestAReconciliationLongerThanALookGoesOn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		reads := &standingCounter{memStore: r.store}
		r.srv.opts.Store = reads
		go r.srv.Watch(ctx)

		r.signIn()
		r.signIn()
		var ids []string
		r.store.mu.Lock()
		for id := range r.store.byID {
			ids = append(ids, id)
		}
		r.store.mu.Unlock()
		if len(ids) != 2 {
			t.Fatalf("signed in %d sessions; want 2", len(ids))
		}
		slices.Sort(ids)
		low, high := ids[0], ids[1]

		// EVERY ONE OF THESE SORTS AFTER THE LOWER SESSION, of which it is a longer
		// spelling, and before the higher, so the pass reads them all first.
		far := time.Now().Add(time.Hour)
		r.store.mu.Lock()
		for i := range reconcilePages*watchBatch + watchBatch {
			id := fmt.Sprintf("%s!%06d", low, i)
			r.store.byID[id] = &Session{ID: id, ExpiresAt: far}
		}
		r.store.byID[high].EndedAt = time.Now().Add(-time.Minute)
		r.store.mu.Unlock()

		time.Sleep(reconcileEvery)
		synctest.Wait()
		if !r.srv.holds(high) {
			t.Fatal("the higher session's grant ended within one look; this test proves nothing about a pass going on")
		}
		if n := reads.standing(); n != reconcilePages {
			t.Fatalf("the first look read %d pages of what stands; want %d", n, reconcilePages)
		}

		time.Sleep(watchEvery)
		synctest.Wait()
		if r.srv.holds(high) {
			t.Error("the pass did not go on to the session ended behind the overlap")
		}
		if !r.srv.holds(low) {
			t.Error("the pass ended the grant of a session that stands")
		}
		stop()
	})
}

// A RECONCILIATION'S RANGE TAKES IN THE LOWEST SESSION HELD, and the highest:
// each, ended behind the overlap, has its grant ended, and the other, which
// stands, keeps its own.
func TestAReconciliationTakesInTheLowestAndHighestHeld(t *testing.T) {
	t.Parallel()

	for _, end := range []string{"lowest", "highest"} {
		synctest.Test(t, func(t *testing.T) {
			r := newRig(t, time.Now)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			go r.srv.Watch(ctx)

			r.signIn()
			r.signIn()
			var ids []string
			r.store.mu.Lock()
			for id := range r.store.byID {
				ids = append(ids, id)
			}
			r.store.mu.Unlock()
			slices.Sort(ids)
			ended, kept := ids[0], ids[1]
			if end == "highest" {
				ended, kept = kept, ended
			}

			// A FULL PAGE OF STANDING SESSIONS BETWEEN THE TWO, each a longer spelling
			// of the lower and so sorting after it and before the higher: the first
			// page ends short of the higher, so a pass that stopped at the wrong bound
			// would never reach it.
			far := time.Now().Add(time.Hour)
			r.store.mu.Lock()
			for i := range watchBatch {
				id := fmt.Sprintf("%s!%06d", ids[0], i)
				r.store.byID[id] = &Session{ID: id, ExpiresAt: far}
			}
			r.store.byID[ended].EndedAt = time.Now().Add(-time.Minute)
			r.store.mu.Unlock()

			time.Sleep(reconcileEvery)
			synctest.Wait()
			if r.srv.holds(ended) {
				t.Errorf("the %s session, ended behind the overlap, still holds its grant", end)
			}
			if !r.srv.holds(kept) {
				t.Errorf("ending the %s session ended the other, which stands", end)
			}
			stop()
		})
	}
}

// A RECONCILIATION IS TIMED FROM WHEN IT ENDED, not from when its look began: a
// pass whose read took 40 s does not begin the next on the tick after it.
func TestAReconciliationIsTimedFromWhenItEnded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()

		slow := &standingCounter{memStore: r.store, firstTakes: 40 * time.Second}
		r.srv.opts.Store = slow
		go r.srv.Watch(ctx)
		r.signIn()

		// THE FIRST PASS BEGINS AT 30 S and its read returns at 70 s, so the next
		// is due at 100 s, never at the first tick after 70 s.
		time.Sleep(90 * time.Second)
		synctest.Wait()
		if n := slow.standing(); n != 1 {
			t.Fatalf("by 90 s the standing sessions were read %d times; want once, the next pass due at 100 s", n)
		}

		time.Sleep(12 * time.Second)
		synctest.Wait()
		if n := slow.standing(); n != 2 {
			t.Errorf("by 102 s the standing sessions were read %d times; want twice", n)
		}
		stop()
	})
}

// standingCounter counts the pages of standing sessions read.
type standingCounter struct {
	*memStore
	// firstTakes, when set, is how long the first read takes to answer.
	firstTakes time.Duration
	mu         sync.Mutex
	n          int
}

func (c *standingCounter) Standing(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	c.mu.Lock()
	c.n++
	first := c.n == 1
	c.mu.Unlock()

	if first && c.firstTakes > 0 {
		time.Sleep(c.firstTakes)
	}

	return c.memStore.Standing(ctx, now, afterID, limit)
}

func (c *standingCounter) standing() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.n
}

// holds says this process still keeps a grant for the session.
func (s *Server) holds(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.live[id]

	return ok
}

type countingStore struct {
	*memStore
	mu sync.Mutex
	n  int
}

func (c *countingStore) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]EndedSession, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()

	return c.memStore.EndedSince(ctx, since, afterID, limit)
}

func (c *countingStore) endedSince() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.n
}

// WHAT A PERSON MAY SEE IS READ AGAIN AFTER THE RECHECK: a narrower answer
// narrows the grant and ends what the wider one authorised; an answer GitHub
// does not give refuses the request and keeps the session; GitHub refusing the
// token, or the person seeing nothing served, ends the session.
func TestWhatAPersonMaySeeIsReadAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/api", "acme/web"} })
	b := r.signIn()

	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/web"} })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); !strings.Contains(rec.Body.String(), `"acme/api","acme/web"`) {
		t.Fatalf("within the recheck the grant changed: %s", rec.Body)
	}

	r.clock.advance(6 * time.Minute)
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); !strings.Contains(rec.Body.String(), `["acme/web"]`) {
		t.Errorf("after the recheck the grant is %s; want acme/web alone", rec.Body)
	}

	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = errors.New("502") })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusServiceUnavailable ||
		!r.store.only().EndedAt.IsZero() {
		t.Errorf("a recheck GitHub did not answer: %d, ended %v; want 503 and the session kept", rec.Code,
			r.store.only().EndedAt)
	}

	r.clock.advance(recheckBackoff)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = github.ErrSignInAgain })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized ||
		codeOf(rec) != "sign_in_again" || r.store.only().EndedAt.IsZero() {
		t.Errorf("a token GitHub refused: %d %s, ended %v", rec.Code, codeOf(rec), r.store.only().EndedAt)
	}

	n := newRig(t, nil)
	nb := n.signIn()
	n.clock.advance(6 * time.Minute)
	n.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
	if rec := n.do(http.MethodGet, "/api/v1/x", nb.send); rec.Code != http.StatusForbidden || n.store.only().EndedAt.IsZero() {
		t.Errorf("a person who sees nothing served any more: %d, ended %v", rec.Code, n.store.only().EndedAt)
	}
}

// A TOKEN NEAR ITS EXPIRY IS REFRESHED BEFORE THE RECHECK READS WITH IT, and a
// refresh GitHub refuses ends the session.
func TestAnExpiringTokenIsRefreshed(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.gh.set(func(f *fakeGitHub) { f.expiresIn = 8 * time.Minute })
	b := r.signIn()

	r.clock.advance(7*time.Minute + 30*time.Second)
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK || r.gh.refreshed != 1 {
		t.Errorf("%d after %d refreshes; want 200 after one", rec.Code, r.gh.refreshed)
	}

	r.clock.advance(70 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.refreshErr = github.ErrSignInAgain })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized || codeOf(rec) != "sign_in_again" ||
		r.store.only().EndedAt.IsZero() {
		t.Errorf("a refresh GitHub refused: %d %s, ended %v; want the session ended", rec.Code, codeOf(rec),
			r.store.only().EndedAt)
	}
}

// A REFRESHED TOKEN IS KEPT THOUGH THE READ AFTER IT FAILS: the refresh spent the
// old refresh token, and a short outage must not make the next recheck send it
// and end the session.
func TestARefreshedTokenOutlivesAReadThatFailed(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.gh.set(func(f *fakeGitHub) { f.expiresIn = 8 * time.Minute })
	b := r.signIn()

	r.clock.advance(7*time.Minute + 30*time.Second)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = errors.New("502") })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a recheck GitHub did not answer: %d", rec.Code)
	}

	r.clock.advance(time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = nil })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK || r.gh.refreshed != 1 ||
		!r.store.only().EndedAt.IsZero() {
		t.Errorf("the next recheck: %d after %d refreshes, ended %v; want 200 on the token kept, one refresh, "+
			"the session standing", rec.Code, r.gh.refreshed, r.store.only().EndedAt)
	}
}

// A RECHECK GITHUB DID NOT ANSWER IS NOT ASKED AGAIN AT ONCE: the next requests
// are refused as could-not-tell without spending the person's rate limit.
func TestAFailedRecheckBacksOff(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = errors.New("502") })

	_ = r.do(http.MethodGet, "/api/v1/x", b.send)
	asked := r.gh.visibleCalled
	for range 5 {
		if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("within the backoff: %d", rec.Code)
		}
	}
	if r.gh.visibleCalled != asked {
		t.Errorf("five requests within the backoff asked GitHub %d more times", r.gh.visibleCalled-asked)
	}

	r.clock.advance(recheckBackoff)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = nil })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK {
		t.Errorf("after the backoff: %d", rec.Code)
	}
}

// A SESSION'S GRANT THAT ENDS WHILE A REQUEST IS AUTHENTICATED, as a recheck
// narrowing the scope ends it and installs another, is asked about once more and
// served under the new one; one that ends again is a retryable 503 that leaves
// the browser's cookies alone, since the session itself may well stand.
func TestAGrantEndedWhileARequestIsAuthenticatedIsAskedAboutAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	id := r.store.only().ID

	// replace does what a recheck that narrows does: ends the grant held and
	// installs another for the same session.
	replace := func() {
		r.srv.mu.Lock()
		l := r.srv.live[id]
		r.srv.mu.Unlock()
		l.mu.Lock()
		old := l.grant
		l.grant = webauth.NewGrant(r.srv.base, old.Principal, old.Scope(), old.ExpiresAt)
		l.mu.Unlock()
		old.End()
	}

	var times int
	r.srv.authenticatedHook = func() {
		if times == 0 {
			replace()
		}
		times++
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK || times != 2 {
		t.Errorf("a grant replaced once while authenticated: %d after %d authentications; want 200 after 2",
			rec.Code, times)
	}

	r.srv.authenticatedHook = replace
	rec := r.do(http.MethodGet, "/api/v1/x", b.send)
	if rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a grant replaced at each authentication: %d, cookies %v; want 503 and none set",
			rec.Code, rec.Result().Cookies())
	}
	r.srv.authenticatedHook = nil
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK {
		t.Errorf("the session afterwards: %d", rec.Code)
	}
}

// A RECHECK THAT PANICS IS COULD-NOT-TELL, NEVER THE END OF THE PROCESS, and is
// backed off from as one GitHub did not answer: the panic is raised inside a read
// other requests may share, where nothing but the read's own recover catches it.
func TestARecheckThatPanicsIsCouldNotTellAndBacksOff(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.panics = true })

	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a recheck that panicked: %d", rec.Code)
	}
	asked := r.gh.visibleCalled
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusServiceUnavailable ||
		r.gh.visibleCalled != asked {
		t.Errorf("the next request: %d, after asking GitHub %d more times", rec.Code, r.gh.visibleCalled-asked)
	}
	if !r.store.only().EndedAt.IsZero() {
		t.Error("a recheck that panicked ended the session")
	}
}

// A PERSON WHO NOW SEES MORE THAN ONE READ TAKES IS REFUSED AS AT SIGN-IN, and
// their session ends.
func TestTooManyRepositoriesOnARecheckEndsTheSession(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.visibleErr = github.ErrTooManyRepositories })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusForbidden || r.store.only().EndedAt.IsZero() {
		t.Errorf("too many repositories on a recheck: %d, ended %v", rec.Code, r.store.only().EndedAt)
	}
}

// A NARROWER SCOPE ENDS THE REQUESTS THE WIDER ONE AUTHORISED, and the session
// goes on under the narrower one.
func TestANarrowerScopeEndsWhatTheWiderOneAuthorised(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/api", "acme/web"} })
	b := r.signIn()

	done := make(chan int, 1)
	go func() { done <- r.do(http.MethodGet, "/api/v1/wait", b.send).Code }()
	<-r.api.entered

	r.clock.advance(6 * time.Minute)
	r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/web"} })
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `["acme/web"]`) {
		t.Fatalf("the recheck: %d %s", rec.Code, rec.Body)
	}

	select {
	case <-r.api.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the request the wider scope authorised is still running")
	}
	<-done
}

// A REVOCATION THE WATCH APPLIES WHILE A RECHECK READS GITHUB IS NOT UNDONE BY
// THE RECHECK: the request that started it is refused, and so is the next.
//
// The revocation reaches this process the way it does in production, through
// the watch reading the store while the recheck waits on GitHub.
func TestARevocationDuringARecheckIsNotUndone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, time.Now)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		r.gh.set(func(f *fakeGitHub) { f.repos = []string{"acme/api", "acme/web"} })
		b := r.signIn()

		gate, listing := make(chan struct{}), make(chan struct{}, 1)
		r.gh.set(func(f *fakeGitHub) { f.gate, f.listing, f.repos = gate, listing, []string{"acme/web"} })
		time.Sleep(6 * time.Minute)

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/x", b.send).Code }()
		<-listing

		id := r.store.only().ID
		if _, err := r.store.End(t.Context(), id, EndRevoked, "root"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * watchEvery)
		synctest.Wait()
		if r.srv.holds(id) {
			t.Fatal("the watch never dropped the revoked session's grant")
		}
		close(gate)
		synctest.Wait() // the shared read finishes, and applies whatever it would

		if code := <-done; code == http.StatusOK {
			t.Error("the request whose recheck raced the revocation was served")
		}
		if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized {
			t.Errorf("the next request: %d", rec.Code)
		}
		if r.srv.holds(id) {
			t.Error("the recheck put a grant back on the revoked session")
		}
		stop()
	})
}

// TWO SESSION COOKIES ARE NOBODY, AND BESIDE A BEARER TOKEN THEY ARE TWO
// CREDENTIALS.
func TestPlantedSessionCookiesAreRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	twice := func(req *http.Request) {
		b.send(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: "planted"})
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", twice); rec.Code != http.StatusUnauthorized {
		t.Errorf("two session cookies: %d", rec.Code)
	}
	withBearer := func(req *http.Request) {
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: ""})
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: "x"})
		req.Header.Set("Authorization", "Bearer x.y.z")
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", withBearer); rec.Code != http.StatusBadRequest || r.issuer.verified != 0 {
		t.Errorf("planted cookies beside a bearer: %d after %d verifications", rec.Code, r.issuer.verified)
	}
}

// A SIGN-OUT ANOTHER SITE POSTS CHANGES NOTHING, with a session or without one.
func TestASignOutFromAnotherSiteChangesNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		req.Header.Set("Origin", "https://evil.example")
	})
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a cross-site sign-out with no session: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
}

// A SIGN-OUT CARRYING TWO SESSION COOKIES ENDS NOTHING, AND SAYS SO: clearing
// them would tell the browser a session ended that still stands.
func TestASignOutWithTwoSessionCookiesSaysNothingEnded(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		b.send(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: "planted"})
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if rec.Code != http.StatusBadRequest || len(rec.Result().Cookies()) != 0 || !r.store.only().EndedAt.IsZero() {
		t.Errorf("two session cookies: %d, cookies %v, ended %v", rec.Code, rec.Result().Cookies(),
			r.store.only().EndedAt)
	}
}

// A MUTATION ON THE API IS HELD TO THE BROWSER RULE, whatever its route: a
// session cookie's request that is not a read needs this origin and the
// session's CSRF token.
func TestAnAPIMutationNeedsTheOriginAndCSRF(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	if rec := r.do(http.MethodPost, "/api/v1/x", b.send); rec.Code != http.StatusForbidden {
		t.Errorf("a POST with no Origin or CSRF: %d", rec.Code)
	}
	ok := r.do(http.MethodPost, "/api/v1/x", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if ok.Code != http.StatusOK {
		t.Errorf("a POST with both: %d", ok.Code)
	}
}

// A BEARER TOKEN WITHIN THE VERIFIER'S LEEWAY PAST ITS EXPIRY IS REFUSED AS
// EXPIRED, never granted a context that is already over.
func TestABearerTokenPastItsExpiryIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.issuer.mu.Lock()
	r.issuer.claims.Expiry = r.clock.Now().Add(-30 * time.Second)
	r.issuer.mu.Unlock()

	payload := mustJSON(t, map[string]string{"iss": "https://idp.example.com"})
	rec := r.do(http.MethodGet, "/api/v1/x", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer e30."+base64.RawURLEncoding.EncodeToString(payload)+".sig")
	})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("an expired bearer token: %d", rec.Code)
	}
}

// A RESTARTED EDGE HOLDS NO GITHUB PERSON'S TOKEN, so their session asks them to
// sign in again rather than being trusted on its row; an issuer's session is
// rebuilt from the issuer's grant.
func TestARestartAsksAGitHubPersonToSignInAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	r.restart(t.Context(), r.clock.Now)

	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized || codeOf(rec) != "sign_in_again" {
		t.Errorf("a GitHub session after a restart: %d %s", rec.Code, codeOf(rec))
	}

	o := newRig(t, nil)
	ob := o.signInOIDC()
	o.restart(t.Context(), o.clock.Now)
	if rec := o.do(http.MethodGet, "/api/v1/x", ob.send); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"acme/infra"`) {
		t.Errorf("an issuer's session after a restart: %d %s", rec.Code, rec.Body)
	}
}

func (r *rig) signInOIDC() signedIn {
	r.t.Helper()

	r.issuer.mu.Lock()
	r.issuer.claims.Expiry = r.clock.Now().Add(time.Hour)
	r.issuer.mu.Unlock()

	start := r.do(http.MethodGet, "/auth/oidc/corp/start", nil)
	if start.Code != http.StatusFound {
		r.t.Fatalf("oidc start: %d %s", start.Code, start.Body)
	}
	state := mustQuery(r.t, start.Header().Get("Location")).Get("state")
	cb := r.do(http.MethodGet, "/auth/oidc/corp/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(cookiesOf(start)["__Host-billet-signin"]) })
	if cb.Code != http.StatusSeeOther {
		r.t.Fatalf("oidc callback: %d %s", cb.Code, cb.Body)
	}
	c := cookiesOf(cb)

	return signedIn{session: c["__Host-billet-session"].Value, csrf: c["__Host-billet-csrf"].Value}
}

// A SIGN-IN THROUGH AN ISSUER LASTS NO LONGER THAN ITS ID TOKEN, and sees the
// issuer's grant within what is served.
func TestAnIssuersSessionEndsWithItsToken(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signInOIDC()
	if s := r.store.only(); s.Kind != webauth.KindOIDC || s.Subject != "u-1" || s.Issuer != "https://idp.example.com" ||
		!s.ExpiresAt.Equal(r.clock.Now().Add(time.Hour)) {
		t.Errorf("session = %+v; want one ending with the token, in an hour", s)
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); !strings.Contains(rec.Body.String(), `"acme/infra"`) {
		t.Errorf("the issuer's grant: %s", rec.Body)
	}
}

// SIGNING OUT IS A MUTATION: it needs this origin and the session's own CSRF
// token, and ends the session for every request after.
func TestSigningOutNeedsTheOriginAndTheSessionsCSRF(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	other := newRig(t, nil).signIn()

	for name, edit := range map[string]func(*http.Request){
		"no origin": func(req *http.Request) { req.Header.Set(webauth.CSRFHeader, b.csrf) },
		"another origin": func(req *http.Request) {
			req.Header.Set("Origin", "https://evil.example")
			req.Header.Set(webauth.CSRFHeader, b.csrf)
		},
		"no csrf": func(req *http.Request) { req.Header.Set("Origin", origin) },
		"another session's": func(req *http.Request) {
			req.Header.Set("Origin", origin)
			req.Header.Set(webauth.CSRFHeader, other.csrf)
		},
	} {
		rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) { b.send(req); edit(req) })
		if rec.Code != http.StatusForbidden || !r.store.only().EndedAt.IsZero() {
			t.Errorf("%s: %d, ended %v", name, rec.Code, r.store.only().EndedAt)
		}
	}

	rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if rec.Code != http.StatusNoContent || r.store.only().EndedAt.IsZero() {
		t.Fatalf("signing out: %d", rec.Code)
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized {
		t.Errorf("after signing out: %d", rec.Code)
	}
	if rec := r.do(http.MethodGet, "/auth/sign-out", b.send); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("signing out by GET: %d", rec.Code)
	}
}

// A BEARER TOKEN THAT EXPIRES WHILE ITS ISSUER IS ASKED IS REFUSED AS EXPIRED,
// never granted a context already over.
func TestABearerTokenThatExpiresWhileItsIssuerIsAskedIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.issuer.claims.Expiry = r.clock.Now().Add(30 * time.Second)
	r.issuer.during = func() { r.clock.advance(time.Minute) }

	payload := mustJSON(t, map[string]string{"iss": "https://idp.example.com"})
	raw := "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
	rec := r.do(http.MethodGet, "/api/v1/x", func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+raw) })
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "expired") {
		t.Errorf("a token that expired while its issuer was asked: %d %s", rec.Code, rec.Body)
	}
}

// A BEARER TOKEN FROM A CONFIGURED ISSUER IS ACCEPTED WITH THE ISSUER'S GRANT;
// one naming any other issuer is refused before anyone is asked, one the issuer
// refuses is refused, and one the issuer could not be asked about is
// could-not-tell.
func TestABearerTokenIsJudgedByItsOwnIssuer(t *testing.T) {
	t.Parallel()

	token := func(iss string) string {
		payload := mustJSON(t, map[string]string{"iss": iss})

		return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
	}

	r := newRig(t, nil)
	r.issuer.claims.Expiry = r.clock.Now().Add(time.Hour)
	bearer := func(raw string) func(*http.Request) {
		return func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+raw) }
	}

	ok := r.do(http.MethodGet, "/api/v1/x", bearer(token("https://idp.example.com")))
	if ok.Code != http.StatusOK || !strings.Contains(ok.Body.String(), `"subject":"u-1"`) ||
		!strings.Contains(ok.Body.String(), `"acme/infra"`) {
		t.Errorf("a configured issuer's token: %d %s", ok.Code, ok.Body)
	}

	before := r.issuer.verified
	if rec := r.do(http.MethodGet, "/api/v1/x", bearer(token("https://other.example"))); rec.Code != http.StatusUnauthorized ||
		r.issuer.verified != before {
		t.Errorf("an unconfigured issuer's token: %d after %d verifications", rec.Code, r.issuer.verified-before)
	}
	if rec := r.do(http.MethodGet, "/api/v1/x", bearer("not-a-jwt")); rec.Code != http.StatusUnauthorized {
		t.Errorf("not a token: %d", rec.Code)
	}

	r.issuer.mu.Lock()
	r.issuer.verifyErr = oidc.ErrRefused
	r.issuer.mu.Unlock()
	if rec := r.do(http.MethodGet, "/api/v1/x", bearer(token("https://idp.example.com"))); rec.Code != http.StatusUnauthorized {
		t.Errorf("a refused token: %d", rec.Code)
	}

	r.issuer.mu.Lock()
	r.issuer.verifyErr = oidc.ErrUnavailable
	r.issuer.mu.Unlock()
	if rec := r.do(http.MethodGet, "/api/v1/x", bearer(token("https://idp.example.com"))); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an issuer that could not be asked: %d", rec.Code)
	}
}

// encodeAnswer writes v as a stand-in's answer; one it cannot encode is a 500,
// which no test expects.
func encodeAnswer(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// mustJSON is v encoded, the test failing if it cannot be.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}
