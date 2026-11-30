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
)

// fakeIssuer is an OpenID Connect issuer over TLS: a discovery document, a key
// set it can rotate, and a count of what it was asked.
type fakeIssuer struct {
	srv *httptest.Server

	mu       sync.Mutex
	keys     []map[string]string
	down     bool
	otherIss bool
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
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss, "jwks_uri": f.srv.URL + "/keys",
			"authorization_endpoint": f.srv.URL + "/authorize", "token_endpoint": f.srv.URL + "/token"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		f.asked.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": f.keys})
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeIssuer) setKeys(keys ...map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func rsaJWK(kid string, k *rsa.PublicKey) map[string]string {
	return map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "n": b64(k.N.Bytes()),
		"e": b64(big.NewInt(int64(k.E)).Bytes())}
}

func ecJWK(kid string, k *ecdsa.PublicKey) map[string]string {
	raw, _ := k.Bytes()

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
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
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

// EVERY TOKEN THIS ISSUER DOES NOT VOUCH FOR IS REFUSED, each for its own reason,
// and never read as could-not-tell.
func TestATokenTheIssuerDoesNotVouchForIsRefused(t *testing.T) {
	t.Parallel()

	f := newFakeIssuer(t)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	f.setKeys(rsaJWK("r1", &rsaKey.PublicKey), rsaJWK("small", &small.PublicKey))
	now := time.Now()
	i := issuerFor(f, Config{Audience: "billet", ClaimName: "groups", ClaimValue: "ci-readers"})

	pubDER, _ := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	other, _ := rsa.GenerateKey(rand.Reader, 2048)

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
	first, _ := rsa.GenerateKey(rand.Reader, 2048)
	second, _ := rsa.GenerateKey(rand.Reader, 2048)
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
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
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
	out, _ := json.Marshal(struct{ S Secret }{s})
	for name, got := range map[string]string{"String": s.String(), "GoString": s.GoString(), "json": string(out)} {
		if strings.Contains(got, "s3cr3t") {
			t.Errorf("%s rendered %q", name, got)
		}
	}
}
