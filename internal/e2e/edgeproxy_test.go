package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/ops/fleetops"
)

// The header and cookie an identity-aware proxy puts its token in, and the
// audience its application's tokens name: Cloudflare Access's shape, as
// measured 2026-12-01.
const (
	proxyHeader   = "Cf-Access-Jwt-Assertion"
	proxyCookie   = "CF_Authorization"
	proxyAudience = "4714c1358e65fe4b408ad6d432a5f878f08194bdb4752441fd56faefa9b2b6f2"
)

// proxyIssuer is an identity-aware proxy's issuer over TLS: a discovery
// document naming itself and its keys, and one RSA key it signs with.
type proxyIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newProxyIssuer(t *testing.T) *proxyIssuer {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxyIssuer{key: key}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answerWith(w, mustMarshal(t, map[string]string{"issuer": p.srv.URL,
			"jwks_uri": p.srv.URL + "/cdn-cgi/access/certs"}))
	})
	mux.HandleFunc("/cdn-cgi/access/certs", func(w http.ResponseWriter, _ *http.Request) {
		answerWith(w, mustMarshal(t, map[string]any{"keys": []map[string]string{{"kid": "k1", "kty": "RSA",
			"alg": "RS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}}))
	})
	p.srv = httptest.NewTLSServer(mux)
	t.Cleanup(p.srv.Close)

	return p
}

// token is a token the proxy signed for subject, as Access writes one.
func (p *proxyIssuer) token(t *testing.T, subject string) string {
	t.Helper()

	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": p.srv.URL, "aud": []string{proxyAudience},
		"sub": subject, "email": subject + "@example.com", "type": "app", "iat": now.Unix(), "nbf": now.Unix(),
		"exp": now.Add(24 * time.Hour).Unix()})
	tok.Header["kid"] = "k1"
	raw, err := tok.SignedString(p.key)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// call is one request to the edge with the headers, cookies and form given.
func (b *browser) call(method, path string, headers map[string]string, form url.Values,
	cookies ...*http.Cookie,
) reply {
	b.t.Helper()

	var body io.Reader = http.NoBody
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(b.t.Context(), method, b.origin+path, body)
	if err != nil {
		b.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			b.t.Errorf("close %s %s: %v", method, path, err)
		}
	}()
	read, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatalf("read %s %s: %v", method, path, err)
	}

	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: read, cookies: resp.Cookies()}
}

// A PERSON AN IDENTITY-AWARE PROXY SIGNED IN, ON THE REAL ASSEMBLED STACK: the
// proxy's token, verified by billet's own issuer code against the issuer's keys,
// signs them in and holds their session; they link their GitHub account through
// the sign-in App and then count as that GitHub person; an operator's unlink
// ends their session. The proxy's token is never a bearer token, a configured
// issuer's is accepted as one and one from an issuer not configured is refused;
// and a proxy whose people do not link signs them in from its cookie too (#969).
func TestAPersonAProxySignedInIsHeldToItAndLinksGitHub(t *testing.T) {
	gh := newSignInGitHub(t, "acme/billet-test")
	proxy, plain, programs := newProxyIssuer(t), newProxyIssuer(t), newProxyIssuer(t)
	certPath, keyPath, pool := edgeCertificate(t)

	issuerRoots := x509.NewCertPool()
	for _, i := range []*proxyIssuer{proxy, plain, programs} {
		issuerRoots.AddCert(i.srv.Certificate())
	}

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
		// THE EDGE CLOSES IT FIRST when it stops serving; closing it again only says so.
		if err := ln.Close(); err != nil {
			_ = err
		}
	})
	addr := ln.Addr().String()
	origin := "https://" + addr

	s, _, _ := simulatedStack(t, overTheWire, withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withEdgeIssuerRoots(issuerRoots), withConfigure(func(cfg *config.Config) {
			cfg.GitHub = &config.GitHubConfig{Org: "acme", AppID: 12345, InstallationID: 67890}
			cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:    &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				OIDC: []config.EdgeOIDCIssuer{
					{Name: "access", Issuer: proxy.srv.URL, Audience: proxyAudience,
						Assertion:  &config.EdgeAssertion{Header: proxyHeader},
						LinkGitHub: true, Grant: config.EdgeGrant{Owners: []string{"acme"}}},
					{Name: "plain", Issuer: plain.srv.URL, Audience: proxyAudience,
						Assertion: &config.EdgeAssertion{Header: proxyHeader, Cookie: proxyCookie},
						Grant:     config.EdgeGrant{Owners: []string{"acme"}}},
					{Name: "programs", Issuer: programs.srv.URL, Audience: proxyAudience,
						Grant: config.EdgeGrant{Owners: []string{"acme"}}},
				}}
		}))

	stop := s.run(t)
	defer stop()

	if s.assembled.edge.Addr() == nil {
		t.Fatal("the controller serves no edge")
	}

	b := &browser{t: t, origin: origin, client: &http.Client{Timeout: 10 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}

	ursula := proxy.token(t, "u-1")
	through := map[string]string{proxyHeader: ursula}

	start := b.call(http.MethodGet, "/auth/oidc/access/start?return=/", through, nil)
	session := cookieNamed(start, "__Host-billet-session")
	if start.StatusCode != http.StatusSeeOther || session == nil {
		t.Fatalf("a sign-in through the proxy: %d %s", start.StatusCode, start.Body)
	}

	who := sessionOf(t, b.call(http.MethodGet, "/api/v1/session", through, nil, session))
	if who.Subject != "u-1" || who.Kind != "oidc" || who.Linked || strings.Join(who.Scope.Owners, ",") != "acme" {
		t.Fatalf("the proxy's person is %+v; want u-1, seeing acme, with no GitHub account", who)
	}

	if r := b.call(http.MethodGet, "/api/v1/session", nil, nil, session); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("the session without the proxy's token: %d %s", r.StatusCode, r.Body)
	}
	victor := map[string]string{proxyHeader: proxy.token(t, "u-2")}
	if r := b.call(http.MethodGet, "/api/v1/session", victor, nil, session); r.StatusCode != http.StatusUnauthorized ||
		cookieNamed(r, "__Host-billet-session") == nil {
		t.Errorf("the session with another person's token: %d %s; want it refused and cleared", r.StatusCode, r.Body)
	}

	// THE LINK: the page's form, GitHub's authorisation, and the callback back at
	// the session that began it.
	// THE PAGE AS A BROWSER SUBMITS IT: its own form's action and token, posted
	// with the Origin a browser writes under the page's referrer policy, which must
	// let it send one at all.
	page := b.call(http.MethodGet, "/auth/link/github?return=/jobs/after-link", through, nil, session)
	form := regexp.MustCompile(`<form method="post" action="([^"]+)">\s*<input type="hidden" name="form_token" ` +
		`value="([^"]+)">`).FindSubmatch(page.Body)
	if page.StatusCode != http.StatusOK || form == nil || page.Header.Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("the link page: %d, referrer policy %q, %s", page.StatusCode, page.Header.Get("Referrer-Policy"),
			page.Body)
	}
	action := strings.ReplaceAll(string(form[1]), "&amp;", "&")
	begin := b.call(http.MethodPost, action, map[string]string{proxyHeader: ursula, "Origin": origin},
		url.Values{"form_token": {string(form[2])}}, session)
	location, err := url.Parse(begin.Header.Get("Location"))
	if begin.StatusCode != http.StatusSeeOther || err != nil || !strings.HasPrefix(location.String(), gh.srv.URL) {
		t.Fatalf("the link's start: %d %s %s", begin.StatusCode, begin.Header.Get("Location"), begin.Body)
	}
	// THE BROWSER GOES WHERE THE START SENT IT, GitHub's authorisation, which
	// issues a code only for the sign-in App's client, a state, an S256 challenge
	// and the App's callback, and sends the browser back to that callback.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	authorize, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location.String(), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	authorised, err := noFollow.Do(authorize)
	if err != nil {
		t.Fatalf("GitHub's authorisation: %v", err)
	}
	_ = authorised.Body.Close()
	callback, err := url.Parse(authorised.Header.Get("Location"))
	if authorised.StatusCode != http.StatusFound || err != nil ||
		!strings.HasPrefix(callback.String(), origin+"/auth/github/callback?") {
		t.Fatalf("GitHub's authorisation answered %d to %q; want the sign-in App's callback", authorised.StatusCode,
			authorised.Header.Get("Location"))
	}
	back := b.call(http.MethodGet, callback.Path+"?"+callback.RawQuery, through, nil, session,
		cookieNamed(begin, "__Host-billet-signin"))
	if back.StatusCode != http.StatusSeeOther || back.Header.Get("Location") != origin+"/jobs/after-link" {
		t.Fatalf("the link's callback: %d to %q %s; want it sent back where the page was asked from",
			back.StatusCode, back.Header.Get("Location"), back.Body)
	}

	who = sessionOf(t, b.call(http.MethodGet, "/api/v1/session", through, nil, session))
	if !who.Linked || who.GitHubLogin != "octocat" || who.GitHubID != 1001 ||
		strings.Join(who.Scope.Owners, ",") != "acme" || len(who.Scope.Repositories) != 0 {
		t.Fatalf("after the link the person is %+v; want them counting as octocat (1001), still seeing the "+
			"issuer's grant alone", who)
	}

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	if err := fleetops.Sessions(t.Context(), env, []string{"links", "--config", operatorConfig(t, s.dir),
		"--json"}); err != nil {
		t.Fatalf("billet sessions links: %v", err)
	}
	if !strings.Contains(out.String(), `"github_login": "octocat"`) || !strings.Contains(out.String(), `"u-1"`) {
		t.Errorf("billet sessions links printed %s", out.String())
	}

	// A PROGRAM'S TOKEN: the proxy's is a browser's and never a bearer token; a
	// configured issuer's is accepted as one; and one from an issuer not configured
	// is refused before anybody is asked.
	if r := b.call(http.MethodGet, "/api/v1/session", map[string]string{"Authorization": "Bearer " + ursula},
		nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("the proxy's token as a bearer: %d %s", r.StatusCode, r.Body)
	}
	program := sessionOf(t, b.call(http.MethodGet, "/api/v1/session",
		map[string]string{"Authorization": "Bearer " + programs.token(t, "a-program")}, nil))
	if program.Subject != "a-program" || program.Kind != "oidc" {
		t.Errorf("the configured issuer's token as a bearer is %+v; want its subject", program)
	}
	stranger := newProxyIssuer(t)
	if r := b.call(http.MethodGet, "/api/v1/session",
		map[string]string{"Authorization": "Bearer " + stranger.token(t, "u-1")}, nil); r.StatusCode !=
		http.StatusUnauthorized {
		t.Errorf("a token from an issuer not configured: %d %s", r.StatusCode, r.Body)
	}

	out.Reset()
	if err := fleetops.Sessions(t.Context(), env, []string{"unlink", "--config", operatorConfig(t, s.dir),
		"--subject", "u-1", "--issuer", proxy.srv.URL}); err != nil {
		t.Fatalf("billet sessions unlink: %v", err)
	}
	if r := b.call(http.MethodGet, "/api/v1/session", through, nil, session); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("the session after an operator removed its link: %d %s", r.StatusCode, r.Body)
	}

	// A PROXY WHOSE PEOPLE DO NOT LINK reads its cookie when no header came.
	fromCookie := b.call(http.MethodGet, "/auth/oidc/plain/start", nil, nil,
		&http.Cookie{Name: proxyCookie, Value: plain.token(t, "u-3")})
	if fromCookie.StatusCode != http.StatusSeeOther || cookieNamed(fromCookie, "__Host-billet-session") == nil {
		t.Errorf("a sign-in from the cookie of a proxy whose people do not link: %d %s", fromCookie.StatusCode,
			fromCookie.Body)
	}
}

// sessionAnswer is what /api/v1/session says, as far as these tests read it.
type sessionAnswer struct {
	Subject     string `json:"subject"`
	Kind        string `json:"kind"`
	GitHubLogin string `json:"github_login"`
	GitHubID    int64  `json:"github_id"`
	Linked      bool   `json:"linked"`
	Scope       struct {
		Owners       []string `json:"owners"`
		Repositories []string `json:"repositories"`
	} `json:"scope"`
}

func sessionOf(t *testing.T, r reply) sessionAnswer {
	t.Helper()

	var s sessionAnswer
	if r.StatusCode != http.StatusOK || json.Unmarshal(r.Body, &s) != nil {
		t.Fatalf("/api/v1/session: %d %s", r.StatusCode, r.Body)
	}

	return s
}
