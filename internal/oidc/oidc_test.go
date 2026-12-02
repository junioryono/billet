package oidc

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"golang.org/x/sync/singleflight"
)

// fakeIssuer is an OpenID Connect issuer over TLS: a discovery document, a key
// set it can rotate, and a count of what it was asked.
type fakeIssuer struct {
	srv *httptest.Server

	mu       sync.Mutex
	keys     []map[string]string
	down     bool
	otherIss bool
	idToken  string
	asked    atomic.Int64
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()

	f := &fakeIssuer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		f.asked.Add(1)
		f.mu.Lock()
		down, other := f.down, f.otherIss
		f.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		iss := f.srv.URL
		if other {
			iss = "https://someone-else.example"
		}
		encodeTo(w, map[string]string{"issuer": iss, "jwks_uri": f.srv.URL + "/keys",
			"authorization_endpoint": f.srv.URL + "/authorize", "token_endpoint": f.srv.URL + "/token"})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.PostForm.Get("code") != "the-code" || r.PostForm.Get("client_secret") != "cs" ||
			r.PostForm.Get("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		encodeTo(w, map[string]string{"id_token": f.idToken, "token_type": "Bearer"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		f.asked.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		encodeTo(w, map[string]any{"keys": f.keys})
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeIssuer) setKeys(keys ...map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// AN EMPTY SET IS [], as an issuer publishes it: {"keys":null} is no set at
	// all, which the package reads as could-not-tell.
	if keys == nil {
		keys = []map[string]string{}
	}
	f.keys = keys
}

func (f *fakeIssuer) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// issuerFor is an Issuer of the fake that trusts its certificate.
func issuerFor(f *fakeIssuer, cfg Config) *Issuer {
	cfg.Issuer = f.srv.URL
	i := New(cfg)
	client := f.srv.Client()
	client.CheckRedirect = i.client.CheckRedirect
	i.client = client

	return i
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// encodeTo writes v as the fake issuer's answer; one it cannot encode is a 500,
// which no test expects.
func encodeTo(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func rsaKeyOf(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()

	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}

	return k
}

func ecKeyOf(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return k
}

func edKeyOf(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return pub, priv
}

func rsaJWK(kid string, k *rsa.PublicKey) map[string]string {
	return map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "n": b64(k.N.Bytes()),
		"e": b64(big.NewInt(int64(k.E)).Bytes())}
}

func ecJWK(kid string, k *ecdsa.PublicKey) map[string]string {
	raw, err := k.Bytes()
	if err != nil {
		panic("oidc_test: " + err.Error())
	}

	return map[string]string{"kty": "EC", "kid": kid, "crv": "P-256", "x": b64(raw[1:33]), "y": b64(raw[33:])}
}

func edJWK(kid string, k ed25519.PublicKey) map[string]string {
	return map[string]string{"kty": "OKP", "kid": kid, "crv": "Ed25519", "x": b64(k)}
}

// claimsAt are a token's claims for the fake's issuer, for subject octocat in
// the audience billet, expiring an hour after now.
func claimsAt(f *fakeIssuer, now time.Time) jwt.MapClaims {
	return jwt.MapClaims{"iss": f.srv.URL, "sub": "octocat", "aud": "billet", "name": "Mona",
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "groups": []string{"ci-readers", "other"}}
}

func sign(t *testing.T, method jwt.SigningMethod, kid string, claims jwt.MapClaims, key any) string {
	t.Helper()

	tok := jwt.NewWithClaims(method, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	raw, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	return raw
}

// A TOKEN THE ISSUER SIGNED IS ACCEPTED under each asymmetric algorithm, with
// its subject, name and expiry.
func TestATokenTheIssuerSignedIsAccepted(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	rsaKey := rsaKeyOf(t, 2048)
	ecKey := ecKeyOf(t)
	edPub, edPriv := edKeyOf(t)
	f.setKeys(rsaJWK("r1", &rsaKey.PublicKey), ecJWK("e1", &ecKey.PublicKey), edJWK("d1", edPub))

	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet", ClaimName: "groups", ClaimValue: "ci-readers"})

	for name, raw := range map[string]string{
		"RS256": sign(t, jwt.SigningMethodRS256, "r1", claimsAt(f, now), rsaKey),
		"ES256": sign(t, jwt.SigningMethodES256, "e1", claimsAt(f, now), ecKey),
		"EdDSA": sign(t, jwt.SigningMethodEdDSA, "d1", claimsAt(f, now), edPriv),
	} {
		c, err := i.Verify(t.Context(), raw, now)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.Subject != "octocat" || c.Name != "Mona" || !c.Expiry.Equal(time.Unix(now.Add(time.Hour).Unix(), 0)) {
			t.Errorf("%s: claims = %+v", name, c)
		}
	}
}

// A TOKEN WITH NO NAME IS SHOWN BY ITS EMAIL, as an identity-aware proxy's is:
// Cloudflare Access's application token names its person by email alone, its
// audience a list (developers.cloudflare.com, read 2026-12-01). A name or a
// preferred username comes first, and the email is kept as the issuer wrote it.
func TestATokenWithNoNameIsShownByItsEmail(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("r1", &key.PublicKey))

	now := time.Now()
	i := issuerFor(f, Config{Audience: "the-aud-tag"})

	accessShaped := func(edit func(jwt.MapClaims)) string {
		c := jwt.MapClaims{"iss": f.srv.URL, "aud": []string{"the-aud-tag"}, "email": "mona@example.com",
			"sub": "7335d417-61da-459d-899c-0a01c76a2f94", "type": "app", "exp": now.Add(time.Hour).Unix(),
			"iat": now.Unix(), "nbf": now.Unix()}
		edit(c)

		return sign(t, jwt.SigningMethodRS256, "r1", c, key)
	}

	for name, tc := range map[string]struct {
		edit      func(jwt.MapClaims)
		wantName  string
		wantEmail string
	}{
		"email alone":           {func(jwt.MapClaims) {}, "mona@example.com", "mona@example.com"},
		"a preferred username":  {func(c jwt.MapClaims) { c["preferred_username"] = "mona" }, "mona", "mona@example.com"},
		"a name":                {func(c jwt.MapClaims) { c["name"] = "Mona"; c["preferred_username"] = "mona" }, "Mona", "mona@example.com"},
		"no email":              {func(c jwt.MapClaims) { delete(c, "email") }, "", ""},
		"an email not a string": {func(c jwt.MapClaims) { c["email"] = 7 }, "", ""},
		"a name not a string":   {func(c jwt.MapClaims) { c["name"] = []string{"Mona"} }, "mona@example.com", "mona@example.com"},
	} {
		c, err := i.Verify(t.Context(), accessShaped(tc.edit), now)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.Subject != "7335d417-61da-459d-899c-0a01c76a2f94" || c.Name != tc.wantName || c.Email != tc.wantEmail {
			t.Errorf("%s: claims = %+v, want name %q and email %q", name, c, tc.wantName, tc.wantEmail)
		}
	}
}

// A SERVICE TOKEN NAMES NOBODY: Access writes "sub": "" and the token's client id
// in common_name for one (developers.cloudflare.com, read 2026-12-01), and a
// token without a subject is refused, never could-not-tell.
func TestATokenWithAnEmptySubjectIsRefused(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("r1", &key.PublicKey))

	now := time.Now()
	i := issuerFor(f, Config{Audience: "the-aud-tag"})

	raw := sign(t, jwt.SigningMethodRS256, "r1", jwt.MapClaims{"iss": f.srv.URL, "aud": []string{"the-aud-tag"},
		"sub": "", "common_name": "e367826f93b8d71185e03fe518aff3b4.access", "type": "app",
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix()}, key)

	if _, err := i.Verify(t.Context(), raw, now); !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("a service token's empty subject: %v, want ErrRefused alone", err)
	}

	// THE LONGEST SUBJECT AN ISSUER MAY MAKE is 255 characters, counted as SQL's
	// length counts them, so a subject of several-byte characters is judged as the
	// ledger's migration judges it: 255 accepted, 256 refused.
	for sub, want := range map[string]bool{
		strings.Repeat("s", 255): true, strings.Repeat("s", 256): false,
		strings.Repeat("é", 255): true, strings.Repeat("é", 256): false,
		"u-1\x00u-2": false,
	} {
		raw := sign(t, jwt.SigningMethodRS256, "r1", jwt.MapClaims{"iss": f.srv.URL, "aud": []string{"the-aud-tag"},
			"sub": sub, "exp": now.Add(time.Hour).Unix(), "iat": now.Unix()}, key)
		_, err := i.Verify(t.Context(), raw, now)
		if (err == nil) != want || (err != nil && !errors.Is(err, ErrRefused)) {
			t.Errorf("a subject of %d bytes: %v; want accepted %v", len(sub), err, want)
		}
	}
}

// AN ISSUER IS TRUSTED UNDER THE ROOTS IT IS GIVEN, AND ONLY THOSE: the client
// New builds itself, not one a test swapped in, reaches an issuer whose
// certificate the given pool holds, and the system's roots, which hold no test
// certificate, make the same issuer could-not-tell.
func TestAnIssuerIsTrustedUnderTheRootsItIsGiven(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("r1", &key.PublicKey))

	now := time.Now()
	raw := sign(t, jwt.SigningMethodRS256, "r1", claimsAt(f, now), key)

	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())

	trusted := New(Config{Issuer: f.srv.URL, Audience: "billet", RootCAs: pool})
	if c, err := trusted.Verify(t.Context(), raw, now); err != nil || c.Subject != "octocat" {
		t.Fatalf("under the roots it was given: %+v, %v", c, err)
	}

	system := New(Config{Issuer: f.srv.URL, Audience: "billet"})
	if _, err := system.Verify(t.Context(), raw, now); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("under the system's roots: %v, want ErrUnavailable", err)
	}
}

// EVERY TOKEN THIS ISSUER DOES NOT VOUCH FOR IS REFUSED, each for its own reason,
// and never read as could-not-tell.
func TestATokenTheIssuerDoesNotVouchForIsRefused(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	rsaKey := rsaKeyOf(t, 2048)
	small := rsaKeyOf(t, 1024)
	f.setKeys(rsaJWK("r1", &rsaKey.PublicKey), rsaJWK("small", &small.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet", ClaimName: "groups", ClaimValue: "ci-readers"})

	pubDER, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	other := rsaKeyOf(t, 2048)

	with := func(edit func(jwt.MapClaims)) jwt.MapClaims {
		c := claimsAt(f, now)
		edit(c)
		return c
	}

	for name, raw := range map[string]string{
		"another issuer": sign(t, jwt.SigningMethodRS256, "r1",
			with(func(c jwt.MapClaims) { c["iss"] = "https://idp.example.com" }), rsaKey),
		"another audience": sign(t, jwt.SigningMethodRS256, "r1",
			with(func(c jwt.MapClaims) { c["aud"] = []string{"someone-else"} }), rsaKey),
		"expired": sign(t, jwt.SigningMethodRS256, "r1",
			with(func(c jwt.MapClaims) { c["exp"] = now.Add(-2 * time.Minute).Unix() }), rsaKey),
		"no expiry": sign(t, jwt.SigningMethodRS256, "r1", with(func(c jwt.MapClaims) { delete(c, "exp") }), rsaKey),
		"not yet valid": sign(t, jwt.SigningMethodRS256, "r1",
			with(func(c jwt.MapClaims) { c["nbf"] = now.Add(10 * time.Minute).Unix() }), rsaKey),
		"no subject": sign(t, jwt.SigningMethodRS256, "r1", with(func(c jwt.MapClaims) { delete(c, "sub") }), rsaKey),
		"no required claim": sign(t, jwt.SigningMethodRS256, "r1",
			with(func(c jwt.MapClaims) { c["groups"] = []string{"other"} }), rsaKey),
		"signed by another key": sign(t, jwt.SigningMethodRS256, "r1", claimsAt(f, now), other),
		"alg none":              sign(t, jwt.SigningMethodNone, "r1", claimsAt(f, now), jwt.UnsafeAllowNoneSignatureType),
		"HS256 with the public key as its secret": sign(t, jwt.SigningMethodHS256, "r1", claimsAt(f, now),
			pubPEM),
		"a key too short":                sign(t, jwt.SigningMethodRS256, "small", claimsAt(f, now), small),
		"a key the issuer does not have": sign(t, jwt.SigningMethodRS256, "nobody", claimsAt(f, now), rsaKey),
		"too large":                      strings.Repeat("a", maxTokenBytes+1),
		"not a token":                    "x.y.z",
	} {
		if _, err := i.Verify(t.Context(), raw, now); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v; want ErrRefused", name, err)
		}
	}
}

// A ROTATED KEY IS FOUND BY READING THE KEYS AGAIN, at most once a minute, and an
// issuer that cannot be asked is could-not-tell, never a refusal or a yes.
func TestKeysAreReadAgainForARotationAndAnUnreachableIssuerIsUnknown(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	first := rsaKeyOf(t, 2048)
	second := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("k1", &first.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet"})

	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "k1", claimsAt(f, now), first), now); err != nil {
		t.Fatalf("the first key: %v", err)
	}

	f.setKeys(rsaJWK("k1", &first.PublicKey), rsaJWK("k2", &second.PublicKey))
	rotated := sign(t, jwt.SigningMethodRS256, "k2", claimsAt(f, now), second)
	if _, err := i.Verify(t.Context(), rotated, now.Add(10*time.Second)); !errors.Is(err, ErrRefused) {
		t.Errorf("a key read again within the minute: %v; want ErrRefused", err)
	}
	if _, err := i.Verify(t.Context(), rotated, now.Add(2*time.Minute)); err != nil {
		t.Errorf("a rotated key after the minute: %v", err)
	}

	fresh := issuerFor(f, Config{Audience: "billet"})
	f.setDown(true)
	if _, err := fresh.Verify(t.Context(), rotated, now); !errors.Is(err, ErrUnavailable) {
		t.Errorf("an unreachable issuer: %v; want ErrUnavailable", err)
	}

	f.setDown(false)
	f.mu.Lock()
	f.otherIss = true
	f.mu.Unlock()
	impostor := issuerFor(f, Config{Audience: "billet"})
	if _, err := impostor.Verify(t.Context(), rotated, now); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a discovery document naming another issuer: %v; want ErrUnavailable", err)
	}
}

// THE ISSUER A TOKEN CLAIMS IS READ WITHOUT ASKING ANYONE, so the edge can refuse
// a token naming an issuer it does not trust before any request leaves.
func TestTheIssuerATokenClaimsIsReadWithoutAskingAnyone(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	raw := sign(t, jwt.SigningMethodRS256, "k1", claimsAt(f, time.Now()), key)

	if iss, ok := IssuerOf(raw); !ok || iss != f.srv.URL {
		t.Errorf("IssuerOf = %q, %v", iss, ok)
	}
	if f.asked.Load() != 0 {
		t.Errorf("reading a token's issuer asked the issuer %d times", f.asked.Load())
	}
	for _, bad := range []string{"", "a.b", "a.!!.c", "a." + b64([]byte(`{"sub":"x"}`)) + ".c",
		strings.Repeat("a", maxTokenBytes+1)} {
		if _, ok := IssuerOf(bad); ok {
			t.Errorf("IssuerOf(%.20q) claimed an issuer", bad)
		}
	}
}

// AN ISSUER'S SECRET NEVER RENDERS.
func TestAnIssuersSecretNeverRenders(t *testing.T) {
	t.Parallel()

	s := Secret("s3cr3t")
	out, err := json.Marshal(struct{ S Secret }{s})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"String": s.String(), "GoString": s.GoString(), "json": string(out)} {
		if strings.Contains(got, "s3cr3t") {
			t.Errorf("%s rendered %q", name, got)
		}
	}
}

// A BROWSER SIGN-IN'S ID TOKEN IS FOR THE CLIENT: accepted with the client as its
// audience and this sign-in's nonce, refused with the API's audience, another
// client as its party, or another nonce, so an ID token and a program's access
// token are never one another's.
func TestABrowserSignInsIDTokenIsForTheClient(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("k1", &key.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet-api", ClientID: "billet-web", Secret: "cs"})

	idToken := func(edit func(jwt.MapClaims)) string {
		c := claimsAt(f, now)
		c["aud"], c["nonce"] = "billet-web", "n-1"
		edit(c)

		return sign(t, jwt.SigningMethodRS256, "k1", c, key)
	}

	for name, tc := range map[string]struct {
		token, nonce string
		ok           bool
	}{
		"for the client":          {idToken(func(jwt.MapClaims) {}), "n-1", true},
		"its own party":           {idToken(func(c jwt.MapClaims) { c["azp"] = "billet-web" }), "n-1", true},
		"the API's audience":      {idToken(func(c jwt.MapClaims) { c["aud"] = "billet-api" }), "n-1", false},
		"another party":           {idToken(func(c jwt.MapClaims) { c["azp"] = "someone-else" }), "n-1", false},
		"another sign-in's":       {idToken(func(jwt.MapClaims) {}), "n-2", false},
		"a sign-in with no nonce": {idToken(func(c jwt.MapClaims) { delete(c, "nonce") }), "", false},
	} {
		f.mu.Lock()
		f.idToken = tc.token
		f.mu.Unlock()

		claims, err := i.Exchange(t.Context(), "the-code", "https://b.example/cb", "v", tc.nonce, now)
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrRefused)) {
			t.Errorf("%s: %+v, %v", name, claims, err)
		}
	}

	f.mu.Lock()
	f.idToken = idToken(func(jwt.MapClaims) {})
	f.mu.Unlock()
	if _, err := i.Verify(t.Context(), f.idToken, now); !errors.Is(err, ErrRefused) {
		t.Errorf("an ID token presented as a bearer token: %v; want refused", err)
	}

	u, err := i.AuthorizeURL(t.Context(), "https://b.example/cb", "st", "n-1", "ch", now)
	if err != nil || !strings.HasPrefix(u, f.srv.URL+"/authorize?") || !strings.Contains(u, "client_id=billet-web") ||
		!strings.Contains(u, "code_challenge_method=S256") || !strings.Contains(u, "nonce=n-1") {
		t.Errorf("authorize URL %q, %v", u, err)
	}
}

// A KEY THE ISSUER REMOVED STOPS BEING TRUSTED once the keys are older than their
// life, and keys that cannot be read again then are could-not-tell, never trusted.
func TestARemovedKeyStopsBeingTrusted(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	old := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("k1", &old.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet"})

	raw := sign(t, jwt.SigningMethodRS256, "k1", claimsAt(f, now.Add(3*time.Hour)), old)
	if _, err := i.Verify(t.Context(), raw, now); err != nil {
		t.Fatalf("the key while it is the issuer's: %v", err)
	}

	f.setKeys()
	if _, err := i.Verify(t.Context(), raw, now.Add(keysLife+time.Minute)); !errors.Is(err, ErrRefused) {
		t.Errorf("a removed key past the keys' life: %v; want refused", err)
	}

	f.setKeys(rsaJWK("k1", &old.PublicKey))
	stale := issuerFor(f, Config{Audience: "billet"})
	if _, err := stale.Verify(t.Context(), raw, now); err != nil {
		t.Fatal(err)
	}
	f.setDown(true)
	if _, err := stale.Verify(t.Context(), raw, now.Add(keysLife+time.Minute)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("keys past their life that cannot be read again: %v; want could-not-tell", err)
	}
}

// AN ISSUER THAT DID NOT ANSWER IS NOT ASKED AGAIN AT ONCE, however many tokens
// name it: one read, then could-not-tell until the backoff passes.
func TestAnIssuerThatDidNotAnswerIsNotAskedAgainAtOnce(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setDown(true)
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet"})
	raw := sign(t, jwt.SigningMethodRS256, "k1", claimsAt(f, now), key)

	for range 20 {
		if _, err := i.Verify(t.Context(), raw, now.Add(time.Second)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("an unreachable issuer: %v", err)
		}
	}
	if n := f.asked.Load(); n != 1 {
		t.Errorf("twenty tokens asked an unreachable issuer %d times; want once", n)
	}

	f.setDown(false)
	f.setKeys(rsaJWK("k1", &key.PublicKey))
	if _, err := i.Verify(t.Context(), raw, now.Add(failureBackoff+2*time.Second)); err != nil {
		t.Errorf("after the backoff, a reachable issuer: %v", err)
	}
}

// A KEY THE ISSUER PUBLISHED THAT DOES NOT PARSE IS COULD-NOT-TELL for a token
// naming it, never a refusal; a key of a kind this package does not verify with
// is simply not one, and the rest of the set still verifies.
func TestAKeyThatDoesNotParseIsCouldNotTell(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	good := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("good", &good.PublicKey),
		map[string]string{"kty": "RSA", "kid": "broken", "n": "", "e": "AQAB"},
		map[string]string{"kty": "EC", "kid": "p384", "crv": "P-384", "x": "AA", "y": "AA"})
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet"})

	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "good", claimsAt(f, now), good), now); err != nil {
		t.Errorf("a token signed by the set's good key: %v", err)
	}
	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "broken", claimsAt(f, now), good),
		now); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a token naming the key that does not parse: %v; want could-not-tell", err)
	}
	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "p384", claimsAt(f, now), good),
		now); !errors.Is(err, ErrRefused) {
		t.Errorf("a token naming a key of a curve this package does not verify with: %v; want refused", err)
	}

	// A TOKEN NAMING NO KEY, BESIDE A KEY THAT DID NOT PARSE, could mean that one.
	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "", claimsAt(f, now), good),
		now); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a token naming no key beside one that does not parse: %v; want could-not-tell", err)
	}

	// AN EC KEY THAT DOES NOT SAY ITS CURVE says nothing of whether it is one this
	// package verifies with.
	f.setKeys(map[string]string{"kty": "EC", "kid": "nocurve", "x": "AA", "y": "AA"})
	nocurve := issuerFor(f, Config{Audience: "billet"})
	if _, err := nocurve.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "nocurve", claimsAt(f, now), good),
		now); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a token naming an EC key with no curve: %v; want could-not-tell", err)
	}

	// A KEY THE ISSUER REPAIRS IS TRUSTED AGAIN ONCE THE KEYS MAY BE READ AGAIN,
	// not only past their life.
	f.setKeys(rsaJWK("good", &good.PublicKey), rsaJWK("broken", &good.PublicKey))
	later := now.Add(keyRefetchEvery + time.Second)
	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "broken", claimsAt(f, later), good),
		later); err != nil {
		t.Errorf("the key once the issuer repaired it, a minute on: %v", err)
	}
}

// TWO KEYS UNDER ONE KID ARE ONE A TOKEN CANNOT TELL WHICH OF, in either order;
// a key this package never verifies with, written badly, is not one of them.
func TestKeysSharingAKidAreCouldNotTell(t *testing.T) {
	t.Parallel()

	good := rsaKeyOf(t, 2048)
	other := rsaKeyOf(t, 2048)
	now := time.Now()

	for name, keys := range map[string][]map[string]string{
		"good first": {rsaJWK("a", &good.PublicKey), rsaJWK("a", &other.PublicKey)},
		"good last":  {rsaJWK("a", &other.PublicKey), rsaJWK("a", &good.PublicKey)},
		"malformed first": {
			{"kty": "RSA", "kid": "a", "n": "", "e": "AQAB"}, rsaJWK("a", &good.PublicKey),
		},
	} {
		f := newFakeIssuer(t)
		f.setKeys(keys...)
		i := issuerFor(f, Config{Audience: "billet"})
		if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "a", claimsAt(f, now), good),
			now); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: a token naming a kid two keys share: %v; want could-not-tell", name, err)
		}
	}

	enc := rsaJWK("a", &other.PublicKey)
	enc["use"], enc["x5t"], enc["X5T"] = "enc", "1", "2"
	f := newFakeIssuer(t)
	f.setKeys(rsaJWK("a", &good.PublicKey), enc)
	i := issuerFor(f, Config{Audience: "billet"})
	if _, err := i.Verify(t.Context(), sign(t, jwt.SigningMethodRS256, "a", claimsAt(f, now), good), now); err != nil {
		t.Errorf("a token beside an encryption key under its kid with a member written twice: %v", err)
	}
}

// A PANIC IN A SHARED READ IS COULD-NOT-TELL FOR EVERY WAITER, never a panic on
// singleflight's own goroutine, which would end the process.
func TestAPanicInASharedReadIsCouldNotTell(t *testing.T) {
	t.Parallel()

	// THE READ IS HELD UNTIL BOTH WAITERS JOINED IT, so the two share one flight.
	var g singleflight.Group
	var runs atomic.Int32
	gate := make(chan struct{})
	read := recovered(func() (any, error) {
		runs.Add(1)
		<-gate
		panic("a malformed answer")
	})
	first, second := g.DoChan("k", read), g.DoChan("k", read)
	close(gate)

	results := []singleflight.Result{<-first, <-second}
	for _, got := range results {
		if !errors.Is(got.Err, ErrUnavailable) {
			t.Errorf("a waiter got %v; want could-not-tell", got.Err)
		}
	}
	if runs.Load() != 1 || !results[1].Shared {
		t.Errorf("the read ran %d times, shared %v; want once, shared", runs.Load(), results[1].Shared)
	}
}

// roundTripFunc is an http.RoundTripper of one function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// panicOn is a transport that panics for a request to a path ending in suffix,
// as a client parsing an answer it did not expect could, counts those requests,
// and sends every other request on through next.
func panicOn(next http.RoundTripper, suffix string, asked *atomic.Int32) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, suffix) {
			asked.Add(1)
			panic("a malformed answer")
		}

		return next.RoundTrip(r)
	})
}

// A PANIC READING THE ISSUER'S KEYS IS COULD-NOT-TELL AND IS BACKED OFF FROM:
// the discovery document reads, the keys' read panics, and the next token does
// not ask for them again within the backoff.
func TestAPanicReadingTheIssuersKeysIsCouldNotTellAndBacksOff(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("k1", &key.PublicKey))
	i := issuerFor(f, Config{Audience: "billet"})

	var asked atomic.Int32
	i.client.Transport = panicOn(i.client.Transport, "/keys", &asked)

	now := time.Now()
	raw := sign(t, jwt.SigningMethodRS256, "k1", claimsAt(f, now), key)
	if _, err := i.Verify(t.Context(), raw, now); !errors.Is(err, ErrUnavailable) || asked.Load() != 1 {
		t.Fatalf("a token while reading the keys panics: %v after %d reads of them; want could-not-tell after 1",
			err, asked.Load())
	}
	if _, err := i.Verify(t.Context(), raw, now.Add(time.Second)); !errors.Is(err, ErrUnavailable) ||
		asked.Load() != 1 {
		t.Errorf("the next token: %v, after %d reads of the keys; want could-not-tell and still 1", err, asked.Load())
	}
}

// A PANIC READING THE ISSUER'S DISCOVERY DOCUMENT IS COULD-NOT-TELL AND IS BACKED
// OFF FROM: a browser sign-in begun twice asks for it once.
func TestAPanicReadingTheIssuersDiscoveryIsCouldNotTellAndBacksOff(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	i := issuerFor(f, Config{Audience: "billet", ClientID: "c", Secret: "cs"})

	var asked atomic.Int32
	i.client.Transport = panicOn(i.client.Transport, "/openid-configuration", &asked)

	now := time.Now()
	for n, at := range []time.Time{now, now.Add(time.Second)} {
		if _, err := i.AuthorizeURL(t.Context(), "https://b.example/cb", "s", "n", "c", at); !errors.Is(err, ErrUnavailable) {
			t.Errorf("sign-in %d while reading discovery panics: %v; want could-not-tell", n+1, err)
		}
	}
	if asked.Load() != 1 {
		t.Errorf("two sign-ins within the backoff read the discovery document %d times; want 1", asked.Load())
	}
}

// EACH KEY OF A SET IS ONE OF THREE THINGS: one this package verifies with, one
// of a kind it does not use, or one that does not parse, named when its name can
// be read. Nothing that does not parse is mistaken for a kind not used.
func TestEachKeyOfASetIsUsableIgnoredOrMalformed(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]struct {
		kid     string
		verdict jwkVerdict
	}{
		`null`:                            {"", jwkMalformed},
		`[]`:                              {"", jwkMalformed},
		`{"kid":7,"kty":"RSA"}`:           {"", jwkMalformed},
		`{"kid":"a"}`:                     {"a", jwkMalformed},
		`{"kid":"a","kty":"EC","x":"AA"}`: {"a", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"","e":"AQAB"}`: {"a", jwkMalformed},
		`{"kid":"a","kty":"RSA","use":7}`:           {"a", jwkMalformed},
		`{"kid":"a","use":"enc","kty":"RSA","n":7}`: {"", jwkIgnored},
		`{"kid":"a","kty":"oct","k":"AA"}`:          {"", jwkIgnored},
		`{"kid":"a","kty":"EC","crv":"P-384"}`:      {"", jwkIgnored},
		`{"kid":"a","kty":"OKP","crv":"X25519"}`:    {"", jwkIgnored},
		// ONE READING, NOT TWO: a member named twice, in any case, or a string
		// member that is null, is malformed, never a signing key to one reading.
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","use":"enc","use":null}`:  {"a", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","Use":"enc","use":"sig"}`: {"a", jwkMalformed},
		`{"kid":"a","KID":"b","kty":"RSA","n":"AQAB","e":"AQAB"}`:               {"", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","use":null}`:              {"a", jwkMalformed},
		`{"kid":7,"use":"enc"}`: {"", jwkIgnored},
		// UNICODE CASE FOLDING, NOT strings.ToLower: the long s folds to s, which
		// ToLower leaves alone; the dotted capital I folds to nothing else, which
		// ToLower turns into i; and an escaped name is the name it decodes to.
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","use":"sig","uſe":"enc"}`: {"a", jwkMalformed},
		`{"kid":"a","kİd":"b","kty":"RSA","n":"AQAB","e":"AQAB"}`:               {"a", jwkUsable},
		// A KEY THIS PACKAGE NEVER VERIFIES WITH IS IGNORED BEFORE A DUPLICATE IS
		// JUDGED, so it cannot make a usable key sharing its kid could-not-tell.
		`{"kid":"a","use":"enc","kty":"RSA","x5t":"1","X5T":"2"}`:                    {"", jwkIgnored},
		`{"kid":7,"use":"enc","p":1,"P":2}`:                                          {"", jwkIgnored},
		`{"kid":"a","kty":"oct","k":"AA","K":"BB"}`:                                  {"", jwkIgnored},
		`{"kid":"a","kty":"EC","crv":"P-384","x5t":"1","X5T":"2"}`:                   {"", jwkIgnored},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","kty":"oct"}`:                  {"a", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","use":"sig","\u0075se":"enc"}`: {"a", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","crv":null,"x":7}`:             {"a", jwkUsable},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB"} {}`:                           {"", jwkMalformed},
		`{"kid":"a","kty":"RSA","n":"AQAB","e":"AQAB","use":"sig"}`:                  {"a", jwkUsable},
	} {
		kid, _, verdict := parseJWK(json.RawMessage(raw))
		if kid != want.kid || verdict != want.verdict {
			t.Errorf("%s: kid %q, verdict %d; want %q, %d", raw, kid, verdict, want.kid, want.verdict)
		}
	}
}

// AN AUDIENCE IS READ AS VERIFY JUDGES ONE, WITHOUT VERIFYING: a string or a list
// holding the audience holds it, one naming another does not, and a value with no
// audience, one of another shape, or no JWT at all cannot be read.
func TestAnAudienceIsReadAsVerifyJudgesOne(t *testing.T) {
	t.Parallel()

	unsigned := func(payload string) string {
		enc := base64.RawURLEncoding

		return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString([]byte(payload)) + ".sig"
	}
	for _, c := range []struct {
		raw             string
		holds, readable bool
	}{
		{unsigned(`{"aud":"edge"}`), true, true},
		{unsigned(`{"aud":["app","edge"]}`), true, true},
		{unsigned(`{"aud":"app"}`), false, true},
		{unsigned(`{"aud":["app",7]}`), false, true},
		{unsigned(`{"iss":"x"}`), false, false},
		{unsigned(`{"aud":7}`), false, false},
		{unsigned(`{"aud":"edge","big":1e999}`), true, true},
		{"not.a-jwt", false, false},
		{"bat_" + strings.Repeat("A", 43), false, false},
	} {
		if holds, readable := AudienceOf(c.raw, "edge"); holds != c.holds || readable != c.readable {
			t.Errorf("AudienceOf(%.40q) = %t, %t; want %t, %t", c.raw, holds, readable, c.holds, c.readable)
		}
	}
}

// AN ISSUER'S AUDIENCE IS THE ONE VERIFY HOLDS A TOKEN TO, never its client id: a
// token AudienceOf reads as holding Audience() is one Verify takes, and one for the
// browser client's id is refused by both, so the edge drops from a preview exactly the
// bearers it would accept (ADR-045).
func TestAnIssuersAudienceIsTheOneVerifyHolds(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	key := rsaKeyOf(t, 2048)
	f.setKeys(rsaJWK("r1", &key.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet", ClientID: "billet-browser"})

	if i.Audience() != "billet" {
		t.Fatalf("Audience() = %q, want the configured audience", i.Audience())
	}

	for aud, accepted := range map[string]bool{"billet": true, "billet-browser": false} {
		claims := claimsAt(f, now)
		claims["aud"] = aud
		raw := sign(t, jwt.SigningMethodRS256, "r1", claims, key)

		_, err := i.Verify(t.Context(), raw, now)
		holds, readable := AudienceOf(raw, i.Audience())
		if (err == nil) != accepted || holds != accepted || !readable {
			t.Errorf("a token for %q: Verify %v, AudienceOf %t (readable %t); want both to say %t", aud, err,
				holds, readable, accepted)
		}
	}
}

// A TOKEN'S ISSUER IS ITS iss MEMBER BY THAT EXACT NAME, as the verifier reads it, in
// either order beside an ISS: a struct would take the later of the two.
func TestATokensIssuerIsItsExactIssMember(t *testing.T) {
	t.Parallel()

	unsigned := func(payload string) string {
		enc := base64.RawURLEncoding

		return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString([]byte(payload)) + ".sig"
	}
	for payload, want := range map[string]string{
		`{"iss":"https://a.example","ISS":"https://b.example"}`: "https://a.example",
		`{"ISS":"https://b.example","iss":"https://a.example"}`: "https://a.example",
		`{"ISS":"https://b.example"}`:                           "",
		`{"iss":7}`:                                             "",
	} {
		got, ok := IssuerOf(unsigned(payload))
		if got != want || ok != (want != "") {
			t.Errorf("IssuerOf(%s) = %q, %t; want %q", payload, got, ok, want)
		}
	}
}
