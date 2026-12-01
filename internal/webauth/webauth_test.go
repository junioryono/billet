package webauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A SECRET NEVER RENDERS, by value or by pointer, through fmt, slog or JSON; only
// Reveal gives it up. Each row is one rendering path, so a method deleted or
// moved to a pointer receiver fails its row.
func TestASecretRendersAsRedactedOnEveryPath(t *testing.T) {
	t.Parallel()

	s, err := NewSecret()
	if err != nil {
		t.Fatalf("NewSecret: %v", err)
	}
	raw := s.Reveal()
	if len(raw) < 43 {
		t.Fatalf("a secret of %d characters is not 256 bits", len(raw))
	}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "secret", s)
	var textLogged bytes.Buffer
	slog.New(slog.NewTextHandler(&textLogged, nil)).Info("x", "secret", s)
	marshalled, err := json.Marshal(struct{ S Secret }{s})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	for name, out := range map[string]string{
		"%v":            fmt.Sprintf("%v", s), //nolint:gocritic // the fmt verbs are what is under test
		"%s":            fmt.Sprintf("%s", s), //nolint:gocritic // the fmt verbs are what is under test
		"%+v":           fmt.Sprintf("%+v", s),
		"%#v":           fmt.Sprintf("%#v", s),
		"%v pointer":    fmt.Sprintf("%v", &s), //nolint:gocritic // the fmt verbs are what is under test
		"in a struct":   fmt.Sprintf("%+v", struct{ S Secret }{s}),
		"slog json":     logged.String(),
		"slog text":     textLogged.String(),
		"encoding/json": string(marshalled),
	} {
		if strings.Contains(out, raw) || !strings.Contains(out, redacted) {
			t.Errorf("%s rendered %q", name, out)
		}
	}
}

// TWO SECRETS ARE NEVER ONE, and a hash is of the secret, not of its rendering.
func TestSecretsAreFreshAndHashedWhole(t *testing.T) {
	t.Parallel()

	a := secretFor(t)
	b := secretFor(t)
	if a == b {
		t.Fatal("two secrets drawn are equal")
	}
	if a.Hash() != HashOf(a.Reveal()) || a.Hash() == HashOf(redacted) || len(a.Hash()) != 64 {
		t.Errorf("hash %q is not the SHA-256 of the secret", a.Hash())
	}
	if !SameHash(a.Hash(), HashOf(a.Reveal())) || SameHash(a.Hash(), b.Hash()) || SameHash("", "") {
		t.Error("SameHash compares wrongly")
	}
	id, err := NewSessionID()
	if err != nil || len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Errorf("session id %q, %v", id, err)
	}
}

// A SCOPE SEES A REPOSITORY OF AN OWNER IT HOLDS WHOLE, OR THE REPOSITORY
// ITSELF, WITHOUT CASE; never an empty or malformed name.
func TestAScopeSeesOnlyWhatItNames(t *testing.T) {
	t.Parallel()

	s := NewScope([]string{"Acme"}, []string{"someone/Tool", "not-a-repo", "a/b/c"})
	for repo, want := range map[string]bool{
		"acme/api": true, "ACME/web": true, "someone/tool": true, "someone/other": false,
		"globex/api": false, "": false, "acme": false, "acme/": false, "/api": false, "acme/api/x": false,
	} {
		if got := s.Sees(repo); got != want {
			t.Errorf("Sees(%q) = %v; want %v", repo, got, want)
		}
	}
	if got := s.Repositories(); len(got) != 1 || got[0] != "someone/tool" {
		t.Errorf("repositories = %v; want the one well-formed name", got)
	}
	if !(Scope{}).Empty() || (Scope{}).Sees("acme/api") {
		t.Error("the zero scope sees something")
	}
}

// A SCOPE WITHIN WHAT IS SERVED KEEPS ONLY WHAT IS SERVED: an owner only when
// served whole, a repository only when its owner is or it is itself.
func TestAScopeNeverReachesPastWhatIsServed(t *testing.T) {
	t.Parallel()

	served := NewScope([]string{"acme"}, []string{"someone/tool"})
	asked := NewScope([]string{"acme", "someone", "globex"},
		[]string{"acme/api", "someone/tool", "someone/other", "globex/api"})

	got := asked.Within(served)
	if o := got.Owners(); len(o) != 1 || o[0] != "acme" {
		t.Errorf("owners = %v; want acme alone", o)
	}
	if r := strings.Join(got.Repositories(), ","); r != "acme/api,someone/tool" {
		t.Errorf("repositories = %v", r)
	}
	if got.Sees("someone/other") || got.Sees("globex/api") {
		t.Error("a scope within what is served sees what is not served")
	}
}

// A GRANT ENDS WHAT IT AUTHORISED when it is ended, when it expires, when its
// parent ends, and when it is narrowed; widening it ends nothing.
func TestAGrantEndsWhatItAuthorised(t *testing.T) {
	t.Parallel()

	p := Principal{Kind: KindGitHub, Issuer: "github", Subject: "octocat", SessionID: "s1"}
	wide := NewScope(nil, []string{"acme/api", "acme/web"})
	narrow := NewScope(nil, []string{"acme/api"})

	for name, end := range map[string]func(*Grant){
		"ended":    func(g *Grant) { g.End() },
		"narrowed": func(g *Grant) { g.Rescope(narrow) },
	} {
		g := NewGrant(t.Context(), p, wide, time.Now().Add(time.Hour))
		req, cancel := g.Bind(t.Context())
		end(g)
		select {
		case <-req.Done():
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the request it authorised did not end", name)
		}
		cancel()
		if g.Holds() {
			t.Errorf("%s: the grant still holds", name)
		}
	}

	g := NewGrant(t.Context(), p, narrow, time.Now().Add(time.Hour))
	if !g.Rescope(wide) || !g.Holds() || !g.Scope().Sees("acme/web") {
		t.Error("widening a grant ended it or did not widen it")
	}
	g.End()

	expired := NewGrant(t.Context(), p, wide, time.Now().Add(-time.Second))
	if expired.Holds() {
		t.Error("a grant past its expiry holds")
	}

	parent, stop := contextWithCancel(t)
	child := NewGrant(parent, p, wide, time.Now().Add(time.Hour))
	stop()
	select {
	case <-child.Done():
	case <-time.After(5 * time.Second):
		t.Error("a grant outlived the edge it was made by")
	}
}

// A REQUEST CARRIES ITS GRANT, and one the edge did not authenticate carries
// none.
func TestARequestCarriesItsGrant(t *testing.T) {
	t.Parallel()

	if _, ok := GrantFrom(t.Context()); ok {
		t.Fatal("an unauthenticated context carries a grant")
	}
	g := NewGrant(t.Context(), Principal{Subject: "octocat"}, Scope{}, time.Now().Add(time.Hour))
	defer g.End()
	got, ok := GrantFrom(WithGrant(t.Context(), g))
	if !ok || got != g {
		t.Error("the grant put in a context did not come back")
	}
	if _, ok := GrantFrom(WithGrant(t.Context(), nil)); ok {
		t.Error("a nil grant reads as a grant")
	}
}

// THE COOKIES ARE HOST-ONLY, HTTPONLY, LAX AND SECURE ON AN HTTPS ORIGIN, and a
// request carrying two of one name presents none.
func TestTheSessionCookieIsWhatABrowserCannotLeak(t *testing.T) {
	t.Parallel()

	token := secretFor(t)
	now := time.Now()
	c := Cookies{Secure: true}.Session(token, now, now.Add(time.Hour))
	if c.Name != "__Host-billet-session" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode ||
		c.Path != "/" || c.Domain != "" || c.MaxAge != 3600 || c.Value != token.Reveal() {
		t.Errorf("https session cookie = %+v", c)
	}
	if c := (Cookies{}).Session(token, now, now.Add(time.Hour)); c.Name != "billet-session" || c.Secure {
		t.Errorf("loopback http session cookie = %+v", c)
	}

	read := func(cookies ...*http.Cookie) (Secret, bool) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		for _, k := range cookies {
			r.AddCookie(k)
		}

		return Cookies{Secure: true}.SessionToken(r)
	}
	if got, ok := read(c); !ok || got != token {
		t.Error("the session cookie did not read back")
	}
	if _, ok := read(c, &http.Cookie{Name: c.Name, Value: "planted"}); ok {
		t.Error("two session cookies were read as one")
	}
	if _, ok := read(&http.Cookie{Name: "billet-session", Value: token.Reveal()}); ok {
		t.Error("an https origin read the cookie without its __Host- prefix")
	}
}

// A MUTATION NEEDS THE PUBLIC ORIGIN AND ITS OWN SESSION'S CSRF TOKEN; every
// missing or wrong one is refused with its own reason.
func TestAMutationNeedsTheOriginAndTheSessionsCSRF(t *testing.T) {
	t.Parallel()

	const origin = "https://billet.example.com"
	csrf := secretFor(t)
	other := secretFor(t)

	for name, tc := range map[string]struct {
		origins, tokens []string
		want            error
	}{
		"both right":           {[]string{origin}, []string{csrf.Reveal()}, nil},
		"origin in other case": {[]string{"https://Billet.Example.com"}, []string{csrf.Reveal()}, nil},
		"no origin":            {nil, []string{csrf.Reveal()}, ErrNoOrigin},
		"a null origin":        {[]string{"null"}, []string{csrf.Reveal()}, ErrNoOrigin},
		"another origin":       {[]string{"https://evil.example"}, []string{csrf.Reveal()}, ErrWrongOrigin},
		"http, not https":      {[]string{"http://billet.example.com"}, []string{csrf.Reveal()}, ErrWrongOrigin},
		"two origins":          {[]string{origin, origin}, []string{csrf.Reveal()}, ErrWrongOrigin},
		"no token":             {[]string{origin}, nil, ErrNoCSRF},
		"another session's":    {[]string{origin}, []string{other.Reveal()}, ErrWrongCSRF},
		"the hash itself":      {[]string{origin}, []string{csrf.Hash()}, ErrWrongCSRF},
		"two tokens":           {[]string{origin}, []string{csrf.Reveal(), csrf.Reveal()}, ErrWrongCSRF},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/sign-out", http.NoBody)
		for _, o := range tc.origins {
			r.Header.Add("Origin", o)
		}
		for _, v := range tc.tokens {
			r.Header.Add(CSRFHeader, v) //nolint:canonicalheader // Add canonicalises the name, as a browser's request would arrive
		}
		if err := CheckMutation(r, origin, csrf.Hash()); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v; want %v", name, err, tc.want)
		}
	}
}

// THE PKCE CHALLENGE IS RFC 7636's S256 of the verifier: its test vector.
func TestThePKCEChallengeIsS256(t *testing.T) {
	t.Parallel()

	if got := Challenge(Secret("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")); got !=
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Errorf("challenge = %q", got)
	}
}

// AN ENDED GRANT STAYS ENDED: no scope, however wide, brings it back.
func TestAnEndedGrantIsNotRescopedBack(t *testing.T) {
	t.Parallel()

	g := NewGrant(t.Context(), Principal{Subject: "octocat"}, NewScope(nil, []string{"acme/api"}),
		time.Now().Add(time.Hour))
	g.End()
	if g.Rescope(NewScope([]string{"acme"}, nil)) || g.Holds() {
		t.Error("an ended grant was rescoped back into holding")
	}
}

// A SESSION COOKIE IS PRESENTED WHENEVER ONE OF ITS NAME IS SENT, well formed or
// not, and the origin check takes exactly the public origin.
func TestPresentedCookiesAndTheOrigin(t *testing.T) {
	t.Parallel()

	c := Cookies{Secure: true}
	for name, tc := range map[string]struct {
		values    []string
		presented bool
		token     bool
	}{
		"none":  {nil, false, false},
		"one":   {[]string{"t"}, true, true},
		"two":   {[]string{"t", "u"}, true, false},
		"empty": {[]string{""}, true, false},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		for _, v := range tc.values {
			r.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: v})
		}
		_, token := c.SessionToken(r)
		if c.SessionPresented(r) != tc.presented || token != tc.token {
			t.Errorf("%s: presented %v, token %v", name, c.SessionPresented(r), token)
		}
	}

	// A SESSION COOKIE HIDDEN WHERE GO'S PARSER DOES NOT LOOK IS STILL COUNTED:
	// past its limit on how many pairs it parses, and beside a pair it drops.
	filler := strings.Repeat("f=1; ", 3500)
	for name, header := range map[string]string{
		"past the parser's limit": filler + "__Host-billet-session=t; __Host-billet-session=u",
		"beside a malformed pair": "__Host-billet-session=t; __Host-billet-session=u\x7f",
		"alone and malformed":     `__Host-billet-session="unterminated`,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		r.Header.Set("Cookie", header)
		if _, token := c.SessionToken(r); !c.SessionPresented(r) || token {
			t.Errorf("%s: presented %v, token %v; want it presented and not taken", name,
				c.SessionPresented(r), token)
		}
	}

	// A NAME WITH A NO-BREAK SPACE BEFORE IT IS ANOTHER COOKIE, whatever a host
	// that set it meant by it.
	spoof := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	spoof.Header.Set("Cookie", " __Host-billet-session=attacker")
	if _, token := c.SessionToken(spoof); token || c.SessionPresented(spoof) {
		t.Errorf("a name behind a no-break space was read as the session cookie")
	}

	for origins, want := range map[string]bool{"https://b.example": true, "https://B.example": true,
		"https://evil.example": false, "null": false, "": false} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
		if origins != "" {
			r.Header.Set("Origin", origins)
		}
		if OriginIs(r, "https://b.example") != want {
			t.Errorf("OriginIs(%q) = %v", origins, !want)
		}
	}
}

// A PROXY'S ASSERTION IS ITS HEADER'S ONE VALUE, else the one cookie, never a
// mix: the header wins over any cookie, the cookie is read only when no header
// came, and two of either, or an empty one, is unreadable rather than resolved.
func TestAProxysAssertionIsOneHeaderElseOneCookie(t *testing.T) {
	t.Parallel()

	const header, cookie = "Cf-Access-Jwt-Assertion", "CF_Authorization"

	for name, tc := range map[string]struct {
		headers []string
		cookies string
		named   string
		want    string
		found   AssertionFound
	}{
		"nothing":                       {nil, "", cookie, "", AssertionNone},
		"the header":                    {[]string{"h.e.ader"}, "", cookie, "h.e.ader", AssertionOne},
		"the header, padded":            {[]string{" h.e.ader "}, "", cookie, "h.e.ader", AssertionOne},
		"the header twice":              {[]string{"h.1", "h.2"}, "", cookie, "", AssertionUnreadable},
		"the header empty":              {[]string{" "}, "", cookie, "", AssertionUnreadable},
		"the header twice, folded":      {[]string{"h.1, h.2"}, "", cookie, "", AssertionUnreadable},
		"the header beside a cookie":    {[]string{"h.e.ader"}, "CF_Authorization=c.oo.kie", cookie, "h.e.ader", AssertionOne},
		"the header twice, a cookie":    {[]string{"h.1", "h.2"}, "CF_Authorization=c.oo.kie", cookie, "", AssertionUnreadable},
		"the cookie":                    {nil, "CF_Authorization=c.oo.kie", cookie, "c.oo.kie", AssertionOne},
		"the cookie twice":              {nil, "CF_Authorization=c.1; CF_Authorization=c.2", cookie, "", AssertionUnreadable},
		"the cookie malformed":          {nil, `CF_Authorization="c.1`, cookie, "", AssertionUnreadable},
		"the cookie, none named":        {nil, "CF_Authorization=c.oo.kie", "", "", AssertionNone},
		"another cookie":                {nil, "cf_authorization=c.oo.kie", cookie, "", AssertionNone},
		"the header named in lowercase": {[]string{"h.e.ader"}, "", cookie, "h.e.ader", AssertionOne},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		for _, h := range tc.headers {
			r.Header.Add(header, h)
		}
		if tc.cookies != "" {
			r.Header.Set("Cookie", tc.cookies)
		}

		named := header
		if name == "the header named in lowercase" {
			named = strings.ToLower(header)
		}
		got, found := Assertion(r, named, tc.named)
		if got != tc.want || found != tc.found {
			t.Errorf("%s: Assertion = %q, %v; want %q, %v", name, got, found, tc.want, tc.found)
		}
	}
}

// THE GITHUB PERSON A REQUEST COUNTS AS: a GitHub person themselves, an issuer's
// subject by the account it linked, and nobody otherwise, never a guess. An id
// is a positive decimal written plainly, and a GitHub person's row never lends
// its link.
func TestAPrincipalCountsAsOneGitHubPersonOrNone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		p       Principal
		id      int64
		idOK    bool
		login   string
		loginOK bool
	}{
		"a GitHub person": {Principal{Kind: KindGitHub, Subject: "octocat", SubjectID: "1001"}, 1001, true,
			"octocat", true},
		"a GitHub person from before ids were kept": {Principal{Kind: KindGitHub, Subject: "octocat"}, 0, false,
			"", false},
		"a GitHub person with a link on the side": {Principal{Kind: KindGitHub, Subject: "octocat",
			SubjectID: "1001", LinkedID: "2002", LinkedLogin: "hubot"}, 1001, true, "octocat", true},
		"a linked issuer's subject": {Principal{Kind: KindOIDC, Subject: "u-1", LinkedID: "1001",
			LinkedLogin: "octocat"}, 1001, true, "octocat", true},
		"an unlinked issuer's subject": {Principal{Kind: KindOIDC, Subject: "u-1", SubjectID: "1001"}, 0, false,
			"", false},
		"a padded id":         {Principal{Kind: KindOIDC, LinkedID: "01001", LinkedLogin: "octocat"}, 0, false, "", false},
		"a signed id":         {Principal{Kind: KindOIDC, LinkedID: "+1001", LinkedLogin: "octocat"}, 0, false, "", false},
		"a zero id":           {Principal{Kind: KindOIDC, LinkedID: "0", LinkedLogin: "octocat"}, 0, false, "", false},
		"a negative id":       {Principal{Kind: KindOIDC, LinkedID: "-7", LinkedLogin: "octocat"}, 0, false, "", false},
		"an id with no login": {Principal{Kind: KindOIDC, LinkedID: "1001"}, 1001, true, "", false},
		"nobody":              {Principal{}, 0, false, "", false},
	} {
		id, idOK := tc.p.GitHubID()
		login, loginOK := tc.p.GitHubLogin()
		if id != tc.id || idOK != tc.idOK || login != tc.login || loginOK != tc.loginOK {
			t.Errorf("%s: GitHubID = %d, %v; GitHubLogin = %q, %v; want %d, %v and %q, %v", name, id, idOK, login,
				loginOK, tc.id, tc.idOK, tc.login, tc.loginOK)
		}
	}
}

// secretFor is a new secret, the test failing if one cannot be drawn.
func secretFor(t *testing.T) Secret {
	t.Helper()

	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}

	return s
}

// A GITHUB ID IS A GITHUB PERSON'S, WRITTEN AS GITHUB WRITES IT: an issuer's
// subject that looks like a number is nobody's GitHub id, and neither is a padded
// or signed one.
func TestAGitHubIDIsAGitHubPersons(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		p    Principal
		want int64
	}{
		{Principal{Kind: KindGitHub, SubjectID: "1001"}, 1001},
		{Principal{Kind: KindOIDC, SubjectID: "1001"}, 0},
		{Principal{Kind: KindGitHub, SubjectID: ""}, 0},
		{Principal{Kind: KindGitHub, SubjectID: "01001"}, 0},
		{Principal{Kind: KindGitHub, SubjectID: "+1001"}, 0},
		{Principal{Kind: KindGitHub, SubjectID: "0"}, 0},
		{Principal{Kind: KindGitHub, SubjectID: "-5"}, 0},
	} {
		got, ok := tc.p.GitHubID()
		if got != tc.want || ok != (tc.want > 0) {
			t.Errorf("%+v: GitHubID = %d, %v; want %d", tc.p, got, ok, tc.want)
		}
	}
}

// A GITHUB LOGIN IS A GITHUB SIGN-IN'S SUBJECT, never an issuer's own name for
// someone, and only beside a GitHub id.
func TestAGitHubLoginIsAGitHubSignInsSubject(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		p    Principal
		want string
	}{
		{Principal{Kind: KindGitHub, Subject: "octocat", SubjectID: "1001"}, "octocat"},
		{Principal{Kind: KindOIDC, Subject: "octocat", SubjectID: "1001"}, ""},
		{Principal{Kind: KindGitHub, Subject: "octocat"}, ""},
		{Principal{Kind: KindGitHub, SubjectID: "1001"}, ""},
	} {
		got, ok := tc.p.GitHubLogin()
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%+v: GitHubLogin = %q, %v; want %q", tc.p, got, ok, tc.want)
		}
	}
}

// A TOKEN'S GRANT PERMITS ONLY WHAT IT WAS APPROVED FOR, and a session's is its
// person's whole.
func TestATokenPermitsOnlyItsScopes(t *testing.T) {
	t.Parallel()

	session := NewGrant(t.Context(), Principal{Kind: KindGitHub, SessionID: "s"}, Scope{}, time.Now().Add(time.Hour))
	defer session.End()
	if session.IsToken() || !session.Permits(ScopeWorkspaces) {
		t.Error("a session's grant is not its person's")
	}

	scopes := []string{ScopeWorkspaces}
	tok := NewTokenGrant(t.Context(), Principal{Kind: KindGitHub, TokenID: "t"}, "https://b.test/mcp", scopes,
		time.Now().Add(time.Hour))
	defer tok.End()
	scopes[0] = "jobs"
	if !tok.IsToken() || !tok.Permits(ScopeWorkspaces) || tok.Permits("jobs") || tok.Resource != "https://b.test/mcp" {
		t.Errorf("a token's grant permits %v at %s", tok.Scopes, tok.Resource)
	}

	none := NewTokenGrant(t.Context(), Principal{Kind: KindGitHub, TokenID: "t"}, "r", nil, time.Now().Add(time.Hour))
	defer none.End()
	if none.Permits(ScopeWorkspaces) {
		t.Error("a token approved for nothing permits workspaces")
	}

	if tok, err := NewToken(AccessTokenPrefix); err != nil || !strings.HasPrefix(tok.Reveal(), AccessTokenPrefix) ||
		tok.String() != "[redacted]" || fmt.Sprintf("%#v", tok) != "[redacted]" {
		t.Errorf("NewToken renders %v, %v", tok, err)
	}
}

// AN APPLICATION'S KEY PERMITS ITS SCOPES AND NOTHING ELSE, a workspace's
// included, and counts as no GitHub person; its grant without an expiry holds
// until it is ended, and one with an expiry ends then.
func TestAnApplicationsKeyPermitsOnlyItsScopes(t *testing.T) {
	t.Parallel()

	p := Principal{Kind: KindApplication, Issuer: IssuerApplication, Subject: "backend", ApplicationID: "a",
		KeyID: "k"}
	scopes := []string{ScopeBrowserSessions}
	g := NewApplicationGrant(t.Context(), p, scopes, time.Time{})
	scopes[0] = ScopeEventsRead

	switch {
	case !g.IsApplication() || g.IsToken():
		t.Error("an application's grant is not told apart from a token's")
	case !g.Permits(ScopeBrowserSessions):
		t.Error("an application's key does not permit the scope it carries")
	case g.Permits(ScopeEventsRead), g.Permits(ScopeWorkspaces), g.Permits(ScopeBrowserContexts):
		t.Errorf("an application's key carrying %v permits another scope", g.Scopes)
	case !g.Holds():
		t.Error("a key with no expiry made a grant that does not hold")
	}
	if _, ok := g.Principal.GitHubID(); ok {
		t.Error("an application counts as a GitHub person")
	}
	g.End()
	if g.Holds() {
		t.Error("an ended application grant holds")
	}

	expired := NewApplicationGrant(t.Context(), p, []string{ScopeBrowserSessions}, time.Now().Add(-time.Second))
	defer expired.End()
	if expired.Holds() {
		t.Error("a grant past its key's expiry holds")
	}

	none := NewApplicationGrant(t.Context(), p, nil, time.Time{})
	defer none.End()
	for _, s := range append(ApplicationScopes(), ScopeWorkspaces, "") {
		if none.Permits(s) {
			t.Errorf("a key carrying no scope permits %q", s)
		}
	}
}

// A KEY'S SCOPES ARE THE CLOSED SET, each once, at least one, kept sorted.
func TestAKeysScopesAreReadStrictly(t *testing.T) {
	t.Parallel()

	got, err := ParseApplicationScopes("events:read, browser:sessions")
	if err != nil || strings.Join(got, " ") != "browser:sessions events:read" {
		t.Errorf("two scopes read as %v, %v", got, err)
	}

	for _, bad := range []string{"", " , ", "browser:session", "workspaces", "browser:sessions browser:sessions",
		"BROWSER:SESSIONS"} {
		if got, err := ParseApplicationScopes(bad); err == nil {
			t.Errorf("scopes %q were read as %v", bad, got)
		}
	}

	// TOO LONG, whatever it holds: scopes that would otherwise read are refused for
	// their length alone.
	long := strings.Repeat(",", 300) + ScopeBrowserSessions
	if got, err := ParseApplicationScopes(long); err == nil || !strings.Contains(err.Error(), "at most 256 bytes") {
		t.Errorf("%d bytes of scopes read as %v, %v", len(long), got, err)
	}
}

// A KEY'S STORED SCOPES ARE READ AS THEY ARE KEPT, each element one scope exactly:
// two joined in one element grant neither.
func TestStoredScopesAreReadElementByElement(t *testing.T) {
	t.Parallel()

	if got, ok := StoredApplicationScopes([]string{ScopeEventsRead, ScopeBrowserSessions}); !ok ||
		strings.Join(got, " ") != "browser:sessions events:read" {
		t.Errorf("two stored scopes read as %v, %v", got, ok)
	}
	for _, bad := range [][]string{nil, {}, {"browser:contexts,events:read"}, {"browser:contexts events:read"},
		{ScopeEventsRead, ScopeEventsRead}, {"workspaces"}, {""}} {
		if got, ok := StoredApplicationScopes(bad); ok {
			t.Errorf("stored %q read as %v", bad, got)
		}
	}
}

// A KEY IS LISTED BY ITS PREFIX AND ITS FIRST CHARACTERS, never more, and a
// secret that is no key is listed as nothing.
func TestAKeyIsListedByItsPrefix(t *testing.T) {
	t.Parallel()

	key, err := NewToken(ApplicationKeyPrefix)
	if err != nil {
		t.Fatal(err)
	}
	shown := KeyDisplayPrefix(key)
	if len(shown) != len(ApplicationKeyPrefix)+keyDisplayChars || !strings.HasPrefix(key.Reveal(), shown) {
		t.Errorf("key listed as %q", shown)
	}
	if KeyDisplayPrefix(Secret("bat_abcdefghijk")) != "" || KeyDisplayPrefix(Secret("bak_abc")) != "" {
		t.Error("a secret that is no application key is listed as one")
	}
}

// contextWithCancel is a context of the test's own that the test ends early.
func contextWithCancel(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()

	return context.WithCancel(t.Context())
}
