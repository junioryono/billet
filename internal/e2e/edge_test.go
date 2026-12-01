package e2e

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/fakeactions"
	"github.com/junioryono/billet/internal/ops/fleetops"
	"github.com/junioryono/billet/internal/provider"
)

// signInGitHub is the sign-in App's side of GitHub: the token exchange and the
// reads a person's token makes, answering for whichever repositories it is told
// the person sees.
type signInGitHub struct {
	srv   *httptest.Server
	mu    sync.Mutex
	repos []string
	// login and id are who signs in, octocat (1001) unless a test says otherwise.
	login string
	id    int64
	// callback is the sign-in App's registered callback, which an authorisation
	// must name exactly; codes are the codes authorisations issued and no exchange
	// has yet spent, each with the challenge and callback it was issued for.
	callback string
	codes    map[string]issued
	// tokens are the access tokens exchanges issued, each with the account its
	// code was authorised for: every read about the person resolves through one.
	tokens map[string]account
}

// account is a GitHub person as the stand-in names one.
type account struct {
	login string
	id    int64
}

// issued is what one code was issued for: a challenge, a callback, and the
// person who authorised it.
type issued struct {
	challenge, redirect string
	who                 account
}

// registers names the sign-in App's callback, as GitHub holds it.
func (g *signInGitHub) registers(callback string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.callback = callback
}

// oneOf is the query's one value for key, false for none or several.
func oneOf(q url.Values, key string) (string, bool) {
	v := q[key]

	return strings.Join(v, ""), len(v) == 1 && v[0] != ""
}

func newSignInGitHub(t *testing.T, repos ...string) *signInGitHub {
	t.Helper()

	g := &signInGitHub{repos: repos, login: "octocat", id: 1001}
	mux := http.NewServeMux()
	// THE AUTHORISATION A BROWSER IS SENT TO, at GitHub's own path: the sign-in
	// App's client, a state, an S256 challenge and the App's callback, or no code;
	// the code is then issued for that challenge and that callback.
	mux.HandleFunc("GET /login/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		client, okClient := oneOf(q, "client_id")
		state, okState := oneOf(q, "state")
		challenge, okChallenge := oneOf(q, "code_challenge")
		method, okMethod := oneOf(q, "code_challenge_method")
		redirect, okRedirect := oneOf(q, "redirect_uri")
		g.mu.Lock()
		callback := g.callback
		g.mu.Unlock()
		if !okClient || !okState || !okChallenge || !okMethod || !okRedirect || client != "Iv23liE2E" ||
			method != "S256" || redirect != callback {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		code := rand.Text()
		g.mu.Lock()
		if g.codes == nil {
			g.codes = make(map[string]issued)
		}
		g.codes[code] = issued{challenge: challenge, redirect: redirect, who: account{login: g.login, id: g.id}}
		g.mu.Unlock()

		back := url.Values{"code": {code}, "state": {state}}
		http.Redirect(w, r, redirect+"?"+back.Encode(), http.StatusFound)
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		// A CODE AN AUTHORISATION ISSUED, SPENT ONCE, for the challenge and callback
		// it was issued for.
		if err := r.ParseForm(); err != nil || r.PostForm.Get("client_secret") != "the-sign-in-secret" ||
			r.PostForm.Get("code_verifier") == "" {
			answerWith(w, []byte(`{"error":"bad_verification_code"}`))
			return
		}
		g.mu.Lock()
		grant, ok := g.codes[r.PostForm.Get("code")]
		delete(g.codes, r.PostForm.Get("code"))
		g.mu.Unlock()
		if !ok {
			answerWith(w, []byte(`{"error":"bad_verification_code"}`))
			return
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != grant.challenge ||
			r.PostForm.Get("redirect_uri") != grant.redirect {
			w.WriteHeader(http.StatusBadRequest)
			answerWith(w, []byte(`{"error":"invalid_grant"}`))
			return
		}
		// A TOKEN OF ITS OWN, for the person who authorised the code.
		token := "ghu_" + rand.Text()
		g.mu.Lock()
		if g.tokens == nil {
			g.tokens = make(map[string]account)
		}
		g.tokens[token] = grant.who
		g.mu.Unlock()
		answerWith(w, fmt.Appendf(nil, `{"access_token":%q,"expires_in":28800,"token_type":"bearer"}`, token))
	})
	// EVERY READ ABOUT THE PERSON RESOLVES THROUGH THE TOKEN AN EXCHANGE ISSUED, as
	// GitHub's do: an edge that lost it, or asked with another's, reads the wrong
	// person or nobody.
	whose := func(w http.ResponseWriter, r *http.Request) (account, bool) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		g.mu.Lock()
		who, known := g.tokens[token]
		g.mu.Unlock()
		if !ok || !known {
			w.WriteHeader(http.StatusUnauthorized)
			answerWith(w, []byte(`{"message":"Bad credentials"}`))

			return account{}, false
		}

		return who, true
	}
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		who, ok := whose(w, r)
		if !ok {
			return
		}
		answerWith(w, fmt.Appendf(nil, `{"login":%q,"id":%d,"name":"Mona"}`, who.login, who.id))
	})
	mux.HandleFunc("GET /user/installations", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := whose(w, r); ok {
			answerWith(w, []byte(`{"total_count":1,"installations":[{"id":9}]}`))
		}
	})
	mux.HandleFunc("GET /user/installations/9/repositories", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := whose(w, r); !ok {
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		var list []map[string]string
		for _, r := range g.repos {
			list = append(list, map[string]string{"full_name": r})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(list), "repositories": list}); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)

	return g
}

// as makes the next sign-in another person's.
func (g *signInGitHub) as(login string, id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.login, g.id = login, id
}

func (g *signInGitHub) sees(repos ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.repos = repos
}

// edgeCertificate writes a self-signed certificate for 127.0.0.1 and its key,
// owner-only, and answers their paths and a pool that trusts it.
func edgeCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "billet edge"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create the certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal the key: %v", err)
	}

	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "edge.crt"), filepath.Join(dir, "edge.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)

	return certPath, keyPath, pool
}

// answerWith writes the stand-in's body; a write that fails is a client that has
// gone, which the test then reports itself.
func answerWith(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		_ = err
	}
}

// browser is an HTTPS client of the edge that follows no redirect, as the test
// walks a sign-in step by step.
type browser struct {
	t      *testing.T
	client *http.Client
	origin string
}

// reply is one answer the edge gave, read whole and closed.
type reply struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	cookies    []*http.Cookie
}

func (b *browser) get(path string, cookies ...*http.Cookie) reply {
	b.t.Helper()

	req, err := http.NewRequestWithContext(b.t.Context(), http.MethodGet, b.origin+path, http.NoBody)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("GET %s: %v", path, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			b.t.Errorf("close GET %s: %v", path, err)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatalf("read GET %s: %v", path, err)
	}

	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: body, cookies: resp.Cookies()}
}

func cookieNamed(r reply, name string) *http.Cookie {
	for _, c := range r.cookies {
		if c.Name == name {
			return c
		}
	}

	return nil
}

// signIn walks a GitHub sign-in through the edge, answering the callback's
// status and, when it signed in, the session cookie.
func (b *browser) signIn() (int, *http.Cookie) {
	b.t.Helper()

	start := b.get("/auth/github/start")
	if start.StatusCode != http.StatusFound {
		b.t.Fatalf("start: %d", start.StatusCode)
	}
	callback := authorise(b.t, start.Header.Get("Location"))
	cb := b.get(callback.Path+"?"+callback.RawQuery, cookieNamed(start, "__Host-billet-signin"))

	return cb.StatusCode, cookieNamed(cb, "__Host-billet-session")
}

// authorise takes a browser to the GitHub authorisation the edge sent it to,
// which checks what it is asked and sends the browser back, and answers where:
// the sign-in App's callback, with the code issued and the state.
func authorise(t *testing.T, location string) *url.URL {
	t.Helper()

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatalf("GitHub's authorisation: %v", err)
	}
	_ = resp.Body.Close()
	back, err := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || err != nil || back.Path != "/auth/github/callback" {
		t.Fatalf("GitHub's authorisation answered %d to %q; want the sign-in App's callback", resp.StatusCode,
			resp.Header.Get("Location"))
	}

	return back
}

// readAll is a reply's body.
func readAll(t *testing.T, r reply) []byte {
	t.Helper()

	return r.Body
}

// A MEMBER SIGNED IN AT THE EDGE LISTS THE JOB THE STACK RAN AND OPENS IT, OVER
// HTTPS, from the same ledger the real control plane wrote (#968, #969); the same
// request with no session, and a person outside the served organisation, are
// refused, and a session an operator revokes from the controller's host is
// refused on its next request.
func TestAMemberSignedInAtTheEdgeListsAndOpensAJobTheStackRan(t *testing.T) {
	gh := newSignInGitHub(t, "acme/billet-test", "globex/unserved")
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
	// THE EDGE SERVES ON THIS LISTENER, held from here on, so its port is never
	// another process's between being chosen and being served.
	t.Cleanup(func() {
		// THE EDGE CLOSES IT FIRST when it stops serving; closing it again only says so.
		if err := ln.Close(); err != nil {
			_ = err
		}
	})
	addr := ln.Addr().String()
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	s, _, _ := simulatedStack(t, overTheWire, withEdgeGitHub(gh.srv.URL), withEdgeListener(ln), withConfigure(func(cfg *config.Config) {
		cfg.GitHub = &config.GitHubConfig{Org: "acme", AppID: 12345, InstallationID: 67890}
		cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin, AllowRemote: false,
			TLS:    &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
			GitHub: &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret}}
	}))

	s.plane.queue(fakeactions.StatisticsJSON(1, 0), fakeactions.JobJSON("JobAvailable", 5001, "push", simulatedTier))

	stop := s.run(t)
	defer stop()

	deadline := time.Now().Add(30 * time.Second)
	for len(s.plane.acquiredIDs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("billet never bid for the available job")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.plane.queue(fakeactions.StatisticsJSON(0, 1), fakeactions.JobJSON("JobAssigned", 5001, "push", simulatedTier))

	names := s.awaitOneRunning(t)
	leaseID, ours := provider.LeaseOf(names[0])
	if !ours {
		t.Fatalf("instance %q does not carry a lease", names[0])
	}

	// GITHUB STARTS THE JOB ON THE RUNNER IT WAS GIVEN (the fake mints id 99),
	// and that message is what names the job's repository, as it did on a real
	// control plane against real GitHub (2026-11-29).
	started := fakeactions.JobFields{RunnerID: 99, RunnerName: names[0]}
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		started.Apply(fakeactions.JobJSON("JobStarted", 5001, "push", simulatedTier)))

	deadline = time.Now().Add(30 * time.Second)
	for {
		rec, err := s.alloc.Job(t.Context(), leaseID)
		if err == nil && rec.Repo == "acme/billet-test" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job's repository was never recorded: %+v, %v", rec, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if s.assembled.edge.Addr() == nil {
		t.Fatal("the controller serves no edge")
	}

	b := &browser{t: t, origin: origin, client: &http.Client{Timeout: 10 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}

	if resp := b.get("/api/v1/jobs"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the list with no session: %d", resp.StatusCode)
	}

	status, session := b.signIn()
	if status != http.StatusSeeOther || session == nil {
		t.Fatalf("a member's sign-in: %d, session %v", status, session)
	}

	list := b.get("/api/v1/jobs", session)
	body := readAll(t, list)
	if list.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"lease":"`+leaseID+`"`)) {
		t.Fatalf("the member's list: %d %s", list.StatusCode, body)
	}

	one := b.get("/api/v1/jobs/"+leaseID, session)
	record := readAll(t, one)
	var got map[string]any
	if one.StatusCode != http.StatusOK || json.Unmarshal(record, &got) != nil || got["repository"] != "acme/billet-test" {
		t.Fatalf("the member's job: %d %s", one.StatusCode, record)
	}
	if _, ok := got["request_id"]; ok {
		t.Errorf("the job's record answers its runner request to a repository reader: %s", record)
	}

	// A MEMBER WHO SEES ANOTHER OF THE ORGANISATION'S REPOSITORIES is shown
	// nothing of this job: it is not in their list, and opening it answers exactly
	// as a lease that does not exist.
	gh.sees("acme/other")
	status, elsewhere := b.signIn()
	if status != http.StatusSeeOther || elsewhere == nil {
		t.Fatalf("a member of another repository's sign-in: %d, session %v", status, elsewhere)
	}
	if body := readAll(t, b.get("/api/v1/jobs", elsewhere)); bytes.Contains(body, []byte(leaseID)) {
		t.Errorf("another repository's member lists the job: %s", body)
	}
	theirs := b.get("/api/v1/jobs/"+leaseID, elsewhere)
	theirsBody := readAll(t, theirs)
	unknown := b.get("/api/v1/jobs/00000000000000000000000000000000", elsewhere)
	unknownBody := readAll(t, unknown)
	if theirs.StatusCode != http.StatusNotFound || unknown.StatusCode != http.StatusNotFound ||
		!bytes.Equal(theirsBody, unknownBody) {
		t.Errorf("another repository's job answers %d %s, an unknown lease %d %s", theirs.StatusCode, theirsBody,
			unknown.StatusCode, unknownBody)
	}

	// A PART OF THE JOB THE LEDGER CANNOT READ REFUSES ITS READER, as the
	// assembled API reads strictly, and still says nothing to a reader of another
	// repository: the job is admitted on its own row before the part is read.
	if err := s.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO job_egress (lease_id, node, recorded_at, listed, report)
			VALUES ($1, 'node', '2026-11-29T00:00:00Z', 0, 'nope')
			ON CONFLICT (lease_id) DO UPDATE SET report = 'nope'`, leaseID)

		return err
	}); err != nil {
		t.Fatalf("break the job's egress row: %v", err)
	}
	// THE JOB'S OWN READ REFUSED, not a recheck of the session GitHub did not
	// answer, which is a 503 too.
	broken := b.get("/api/v1/jobs/"+leaseID, session)
	if brokenBody := readAll(t, broken); broken.StatusCode != http.StatusServiceUnavailable ||
		!bytes.Contains(brokenBody, []byte("the job could not be read")) {
		t.Errorf("the member's job with a part the ledger cannot read: %d %s", broken.StatusCode, brokenBody)
	}
	hidden := b.get("/api/v1/jobs/"+leaseID, elsewhere)
	if hiddenBody := readAll(t, hidden); hidden.StatusCode != http.StatusNotFound ||
		!bytes.Equal(hiddenBody, unknownBody) {
		t.Errorf("another repository's broken job answers %d %s, an unknown lease %s", hidden.StatusCode,
			hiddenBody, unknownBody)
	}

	gh.sees("globex/unserved")
	if status, session := b.signIn(); status != http.StatusForbidden || session != nil {
		t.Errorf("a person outside the served organisation: %d, session %v", status, session)
	}

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	if err := fleetops.Sessions(t.Context(), env, []string{"revoke", "--config", operatorConfig(t, s.dir),
		"--all"}); err != nil {
		t.Fatalf("billet sessions revoke --all: %v", err)
	}
	if !strings.Contains(out.String(), "Revoked 2 sessions") {
		t.Errorf("revoke said %q", out.String())
	}
	if resp := b.get("/api/v1/jobs", session); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a revoked session's next request: %d", resp.StatusCode)
	}
}
