// Package oidc is the control plane's trust in an OpenID Connect issuer it is
// configured with (ADR-036): verifying a token the issuer signed, and signing a
// person in through the issuer in a browser. It is generic: no provider is
// named, and nothing a provider adds beyond OpenID Connect Discovery and the
// authorization code flow with PKCE is read.
//
// THREE ANSWERS, NEVER TWO. A token is accepted, refused (ErrRefused: not this
// issuer's, expired, the wrong audience, a bad signature), or could not be
// checked (ErrUnavailable: the issuer's discovery document or keys could not be
// read). A request on a token that could not be checked is refused as surely as
// one on a token that was refused; it is only reported differently.
package oidc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v4"
	"golang.org/x/sync/singleflight"
)

// The two failures a token can meet.
var (
	// ErrRefused is a token this issuer does not vouch for.
	ErrRefused = errors.New("oidc: the token is not one this issuer vouches for")
	// ErrUnavailable is an issuer that could not be asked: its discovery document
	// or its keys could not be read. Could-not-tell, never yes.
	ErrUnavailable = errors.New("oidc: the issuer could not be asked")
)

// The bounds every exchange with an issuer is held to.
const (
	maxTokenBytes    = 16 << 10
	maxDocumentBytes = 1 << 20
	requestTimeout   = 10 * time.Second
	// discoveryLife is how long a discovery document is trusted before it is read
	// again, and keysLife the keys: a key the issuer has removed, a compromised
	// one included, stops being trusted within it. keyRefetchEvery is the least
	// time between two reads of the keys a token naming an unknown key may cause,
	// and failureBackoff how long a read that failed is not tried again, so a
	// token naming this issuer cannot make the edge ask it on every request.
	discoveryLife   = time.Hour
	keysLife        = time.Hour
	keyRefetchEvery = time.Minute
	failureBackoff  = 30 * time.Second
	// leeway is the clock skew an expiry and a not-before are given.
	leeway = time.Minute
)

// algorithms is every signature this package accepts: asymmetric only, so a
// public key can never be used as a shared secret, and never none.
var algorithms = []string{"RS256", "ES256", "EdDSA"}

// Secret is an issuer's client secret. It renders as [redacted] on every path
// but Reveal.
type Secret string

// Reveal is the secret itself, for the token request that sends it.
func (s Secret) Reveal() string { return string(s) }

// String, GoString, LogValue and MarshalText keep the secret out of every
// rendering.
func (s Secret) String() string { return "[redacted]" }

// GoString is %#v.
func (s Secret) GoString() string { return "[redacted]" }

// LogValue is slog's.
func (s Secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// MarshalText is what encoding/json writes.
func (s Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Config is one issuer as the configuration names it.
type Config struct {
	Issuer   string
	Audience string
	// ClientID and Secret are for signing a person in through a browser; a
	// bearer token needs neither.
	ClientID string
	Secret   Secret
	// ClaimName and ClaimValue, when set, are a claim a token must carry: a
	// string equal to the value, or a list holding it.
	ClaimName  string
	ClaimValue string
	// RootCAs, when set, is the only authority the issuer's certificate is
	// trusted under. Nil is the system's roots, which is every deployment's; a
	// harness sets it to trust an issuer it stands up itself.
	RootCAs *x509.CertPool
}

// Claims is what a verified token says of its subject.
type Claims struct {
	Subject string
	// Name is how the subject is shown: the token's name, else its
	// preferred_username, else its email.
	Name string
	// Email is the token's email claim as the issuer wrote it, empty for none.
	// It names nobody to billet: the subject does.
	Email  string
	Expiry time.Time
	// Nonce is the token's nonce, which a browser sign-in compares with its own,
	// and AuthorizedParty its azp, the client an ID token was issued to.
	Nonce           string
	AuthorizedParty string
}

// Issuer is one configured issuer: its configuration, an HTTP client of its own
// that follows no redirect, and what it last read of the issuer.
//
// NO LOCK IS HELD ACROSS A REQUEST TO THE ISSUER: reads are shared through a
// singleflight group under a bound of their own, and mu guards only what they
// stored, so a slow issuer delays the reads that need it and no other.
type Issuer struct {
	cfg    Config
	client *http.Client
	group  singleflight.Group

	mu         sync.Mutex
	discovery  *discovery
	readAt     time.Time
	discFailed time.Time
	keys       map[string]crypto.PublicKey
	keysReadAt time.Time
	keysFailed time.Time
}

// discovery is what this package reads of an issuer's discovery document.
type discovery struct {
	Issuer        string `json:"issuer"`
	JWKSURI       string `json:"jwks_uri"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
}

// New is an issuer that has read nothing yet.
func New(cfg Config) *Issuer {
	return &Issuer{cfg: cfg, client: &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   requestTimeout,
			ResponseHeaderTimeout: requestTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          4,
			ForceAttemptHTTP2:     true,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.RootCAs},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Name is the issuer's identifier, as configured.
func (i *Issuer) Name() string { return i.cfg.Issuer }

// CanSignIn says the issuer was given a client to sign people in through.
func (i *Issuer) CanSignIn() bool { return i.cfg.ClientID != "" }

// Audience is the audience a bearer or an assertion of this issuer must hold
// for the edge to take it.
func (i *Issuer) Audience() string { return i.cfg.Audience }

// IssuerOf is the iss a token claims, read without verifying anything, so the
// edge can choose which configured issuer to ask. A token too large, or not
// three base64url parts whose middle names an issuer, claims nothing.
func IssuerOf(raw string) (string, bool) {
	if len(raw) > maxTokenBytes {
		return "", false
	}

	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", false
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}

	// THE iss MEMBER BY ITS EXACT NAME, as the verifier reads it: a struct would take a
	// later ISS for it, which names nothing the verifier would.
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil {
		return "", false
	}
	var issuer string
	if member, ok := claims["iss"]; !ok || json.Unmarshal(member, &issuer) != nil || issuer == "" {
		return "", false
	}

	return issuer, true
}

// Verify checks a token this issuer signed, at now: its signature under one of
// the issuer's keys by an asymmetric algorithm, its issuer exactly, its
// audience, its expiry and not-before with a minute's leeway, a subject, and the
// required claim. ErrRefused and ErrUnavailable are the two failures. The
// audience is the configured one, which a program's access token names.
func (i *Issuer) Verify(ctx context.Context, raw string, now time.Time) (Claims, error) {
	return i.verify(ctx, raw, now, i.cfg.Audience)
}

// verify is Verify for a token meant for audience: the configured audience for
// a bearer token, the client for a browser sign-in's ID token.
func (i *Issuer) verify(ctx context.Context, raw string, now time.Time, audience string) (Claims, error) {
	if len(raw) > maxTokenBytes {
		return Claims{}, fmt.Errorf("%w: the token is larger than %d bytes", ErrRefused, maxTokenBytes)
	}

	var unavailable error

	keyfunc := func(t *jwt.Token) (any, error) {
		kid := stringOf(t.Header["kid"])

		key, err := i.key(ctx, kid, now)
		if err != nil {
			unavailable = err

			return nil, err
		}

		if !keyFits(t.Method.Alg(), key) {
			return nil, fmt.Errorf("the key does not fit the algorithm %s", t.Method.Alg())
		}

		return key, nil
	}

	claims := jwt.MapClaims{}
	parser := jwt.NewParser(jwt.WithValidMethods(algorithms), jwt.WithoutClaimsValidation())
	if _, err := parser.ParseWithClaims(raw, claims, keyfunc); err != nil {
		if unavailable != nil && errors.Is(unavailable, ErrUnavailable) {
			return Claims{}, unavailable
		}

		return Claims{}, fmt.Errorf("%w: the signature does not verify", ErrRefused)
	}

	return i.judge(claims, now, audience)
}

// judge checks a verified token's claims, for audience.
// maxSubject is the longest subject a token may carry, in characters, as SQL's
// length counts them: OpenID Connect Core says a subject must not exceed 255
// ASCII characters, and the ledger indexes the sessions of a subject by it, which
// PostgreSQL bounds per index entry.
const maxSubject = 255

func (i *Issuer) judge(c jwt.MapClaims, now time.Time, audience string) (Claims, error) {
	iss := stringOf(c["iss"])
	sub := stringOf(c["sub"])

	switch {
	case iss != i.cfg.Issuer:
		return Claims{}, fmt.Errorf("%w: it was issued by another issuer", ErrRefused)
	case audience == "" || !audienceHolds(c["aud"], audience):
		return Claims{}, fmt.Errorf("%w: it is not for this audience", ErrRefused)
	case sub == "":
		return Claims{}, fmt.Errorf("%w: it names no subject", ErrRefused)
	case utf8.RuneCountInString(sub) > maxSubject:
		return Claims{}, fmt.Errorf("%w: its subject is longer than an issuer may make one", ErrRefused)
	case strings.ContainsRune(sub, 0):
		return Claims{}, fmt.Errorf("%w: its subject holds a NUL, which no ledger keeps and no command line carries",
			ErrRefused)
	}

	exp, ok := numericTime(c["exp"])
	if !ok {
		return Claims{}, fmt.Errorf("%w: it has no expiry", ErrRefused)
	}
	if !now.Before(exp.Add(leeway)) {
		return Claims{}, fmt.Errorf("%w: it expired", ErrRefused)
	}
	if nbf, ok := numericTime(c["nbf"]); ok && now.Add(leeway).Before(nbf) {
		return Claims{}, fmt.Errorf("%w: it is not valid yet", ErrRefused)
	}
	if _, present := c["nbf"]; present {
		if _, ok := numericTime(c["nbf"]); !ok {
			return Claims{}, fmt.Errorf("%w: its not-before is not a time", ErrRefused)
		}
	}

	if i.cfg.ClaimName != "" && !claimHolds(c[i.cfg.ClaimName], i.cfg.ClaimValue) {
		return Claims{}, fmt.Errorf("%w: it does not carry the required claim", ErrRefused)
	}

	email := stringOf(c["email"])
	name := stringOf(c["name"])
	if name == "" {
		name = stringOf(c["preferred_username"])
	}
	if name == "" {
		name = email
	}
	nonce := stringOf(c["nonce"])
	azp := stringOf(c["azp"])

	return Claims{Subject: sub, Name: name, Email: email, Expiry: exp, Nonce: nonce, AuthorizedParty: azp}, nil
}

// numericTime is a JSON number of seconds since the epoch.
func numericTime(v any) (time.Time, bool) {
	f, ok := v.(float64)
	if !ok || f <= 0 || f > 1<<40 {
		return time.Time{}, false
	}

	return time.Unix(int64(f), 0).UTC(), true
}

// audienceHolds says aud, a string or a list of strings, names want.
// AudienceOf says whether a JWT's aud holds want, read WITHOUT VERIFYING it, by the
// rule Verify judges an audience by: what a guest should not be handed is what the
// edge would take, whether or not its signature holds. The second answer, readable,
// is false for a value that is no JWT, or one whose aud is absent or neither a string
// nor a list, which the caller treats as could-not-tell.
func AudienceOf(raw, want string) (bool, bool) {
	if len(raw) > maxTokenBytes {
		return false, false
	}

	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return false, false
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false, false
	}

	// ONLY THE aud MEMBER IS DECODED: a private claim the decoder cannot hold (a number
	// past float64's range) says nothing of the audience.
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil {
		return false, false
	}
	member, ok := claims["aud"]
	if !ok {
		return false, false
	}
	var aud any
	if json.Unmarshal(member, &aud) != nil {
		return false, false
	}

	switch aud.(type) {
	case string, []any:
		return audienceHolds(aud, want), true
	}

	return false, false
}

func audienceHolds(aud any, want string) bool {
	switch a := aud.(type) {
	case string:
		return a == want
	case []any:
		for _, v := range a {
			if s, ok := v.(string); ok && s == want {
				return true
			}
		}
	}

	return false
}

// claimHolds says a claim is the string want, or a list holding it.
func claimHolds(v any, want string) bool {
	return audienceHolds(v, want)
}

// keyFits says a key is the kind the algorithm signs with, so a token cannot
// choose an algorithm that reads the key as something else.
func keyFits(alg string, key crypto.PublicKey) bool {
	switch k := key.(type) {
	case *rsa.PublicKey:
		return alg == "RS256" && k.N.BitLen() >= 2048
	case *ecdsa.PublicKey:
		return alg == "ES256" && k.Curve == elliptic.P256()
	case ed25519.PublicKey:
		return alg == "EdDSA"
	}

	return false
}

// key is the issuer's key named kid. The keys are read again once older than
// keysLife, so a key the issuer removed stops being trusted, and when a token
// names one they do not hold, at most once a minute, since the issuer may have
// rotated; a token naming no kid is accepted only from an issuer with one usable
// key and none that failed to parse, which it could mean. A key that failed to
// parse is could-not-tell, and is read again on the same schedule. A read that
// fails is not tried again within failureBackoff, and keys past their
// life that cannot be read again are not trusted: ErrUnavailable.
func (i *Issuer) key(ctx context.Context, kid string, now time.Time) (crypto.PublicKey, error) {
	i.mu.Lock()
	fresh := i.keys != nil && now.Sub(i.keysReadAt) < keysLife
	k, held := i.pick(kid)
	recent := i.keys != nil && now.Sub(i.keysReadAt) < keyRefetchEvery
	backingOff := !i.keysFailed.IsZero() && now.Sub(i.keysFailed) < failureBackoff
	i.mu.Unlock()

	// A KEY THAT DID NOT PARSE IS NOT HELD: it is read again on the same schedule
	// as a key not published at all, so an issuer that repairs it is trusted again
	// within a minute rather than within the keys' life.
	_, broken := k.(unreadableKey)

	switch {
	case fresh && held && !broken:
		return k, nil
	case fresh && recent && broken:
		return nil, fmt.Errorf("%w: the key the token names does not parse", ErrUnavailable)
	case fresh && recent:
		return nil, fmt.Errorf("%w: the token names a key the issuer does not have", ErrRefused)
	case backingOff:
		return nil, fmt.Errorf("%w: its keys could not be read a moment ago", ErrUnavailable)
	}

	if _, err := wait(ctx, i.group.DoChan("keys", recovered(func() (any, error) {
		return nil, i.readKeys(ctx, now)
	}))); err != nil {
		return nil, err
	}

	i.mu.Lock()
	defer i.mu.Unlock()

	if k, ok := i.pick(kid); ok {
		return usable(k)
	}

	return nil, fmt.Errorf("%w: the token names a key the issuer does not have", ErrRefused)
}

// usable is a held key, or could-not-tell for one the issuer published that did
// not parse.
func usable(k crypto.PublicKey) (crypto.PublicKey, error) {
	if _, broken := k.(unreadableKey); broken {
		return nil, fmt.Errorf("%w: the key the token names does not parse", ErrUnavailable)
	}

	return k, nil
}

// safely is f's answer, with a panic in it answered as could-not-tell, so the
// read's own failure path, which stamps the backoff, runs for a panic too.
func safely[T any](f func() (T, error)) (T, error) {
	var out T
	var err error
	func() {
		defer func() {
			if p := recover(); p != nil {
				var zero T
				out, err = zero, fmt.Errorf("%w: reading the issuer failed: %v", ErrUnavailable, p)
			}
		}()
		out, err = f()
	}()

	return out, err
}

// recovered is f with a panic in it answered as could-not-tell. singleflight
// raises a panic from a read with waiters on a goroutine of its own, which
// nothing recovers, so one malformed answer from an issuer would otherwise end
// the control plane.
func recovered(f func() (any, error)) func() (any, error) {
	return func() (any, error) { return safely(f) }
}

// wait is what a shared read answered, or the caller's own context ending: a
// caller waits on a read others share only as long as it would have waited on
// its own.
func wait(ctx context.Context, shared <-chan singleflight.Result) (any, error) {
	select {
	case got := <-shared:
		return got.Val, got.Err
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, context.Cause(ctx))
	}
}

// shared is a context for a read several callers wait on: not the first
// caller's alone, so its going away fails nobody else, and bounded.
func shared(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*requestTimeout)
}

// pick is the key kid names, or the one key when kid is empty.
func (i *Issuer) pick(kid string) (crypto.PublicKey, bool) {
	// A TOKEN NAMING NO KEY is the one usable key's when the set holds exactly one.
	// A set that also holds a key that did not parse could mean that one, so the
	// token is answered as naming it: could-not-tell, never refused.
	if kid == "" {
		var usable []crypto.PublicKey
		for _, k := range i.keys {
			if _, broken := k.(unreadableKey); broken {
				return unreadableKey{}, true
			}
			usable = append(usable, k)
		}
		if len(usable) != 1 {
			return nil, false
		}

		return usable[0], true
	}

	k, ok := i.keys[kid]

	return k, ok
}

// readKeys reads the issuer's keys through its discovery document, and keeps
// them, or when the read failed. Called through the group, never with i.mu held.
func (i *Issuer) readKeys(ctx context.Context, now time.Time) error {
	// JUDGED AGAIN BY THE ONE READ THAT RUNS: a caller that passed the check
	// before another's read finished must not start a second read the issuer just
	// failed, nor one just made.
	i.mu.Lock()
	switch {
	case !i.keysFailed.IsZero() && now.Sub(i.keysFailed) < failureBackoff:
		i.mu.Unlock()

		return fmt.Errorf("%w: its keys could not be read a moment ago", ErrUnavailable)
	case i.keys != nil && now.Sub(i.keysReadAt) < keyRefetchEvery:
		i.mu.Unlock()

		return nil
	}
	i.mu.Unlock()

	ctx, cancel := shared(ctx)
	defer cancel()

	started := time.Now()
	keys, err := safely(func() (map[string]crypto.PublicKey, error) { return i.fetchKeys(ctx, now) })

	i.mu.Lock()
	defer i.mu.Unlock()

	if err != nil {
		// STAMPED WHEN IT FAILED, not when it began: a read that ran out its bound
		// would otherwise have spent the backoff before it returned.
		i.keysFailed = now.Add(time.Since(started))

		return err
	}

	i.keys, i.keysReadAt, i.keysFailed = keys, now, time.Time{}

	return nil
}

// fetchKeys is the issuer's key set, read whole.
func (i *Issuer) fetchKeys(ctx context.Context, now time.Time) (map[string]crypto.PublicKey, error) {
	d, err := i.discover(ctx, now)
	if err != nil {
		return nil, err
	}

	body, err := i.fetch(ctx, d.JWKSURI)
	if err != nil {
		return nil, err
	}

	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil || set.Keys == nil {
		return nil, fmt.Errorf("%w: the issuer's keys are not a JSON Web Key Set", ErrUnavailable)
	}

	keys := map[string]crypto.PublicKey{}
	for _, raw := range set.Keys {
		kid, key, verdict := parseJWK(raw)
		// TWO KEYS UNDER ONE KID, whatever their order, are one a token naming it
		// cannot tell which of: neither is trusted, and the kid is could-not-tell.
		_, named := keys[kid]
		switch {
		case verdict == jwkMalformed && kid == "":
			// A KEY THAT CANNOT EVEN BE NAMED could be the one any token means.
			return nil, fmt.Errorf("%w: a key in the issuer's set does not parse", ErrUnavailable)
		case verdict == jwkIgnored:
		case named, verdict == jwkMalformed:
			keys[kid] = unreadableKey{}
		default:
			keys[kid] = key
		}
	}

	return keys, nil
}

// discover is the discovery document, read again past its life, through the
// group; a read that failed is not tried again within failureBackoff.
func (i *Issuer) discover(ctx context.Context, now time.Time) (*discovery, error) {
	i.mu.Lock()
	d, readAt, failed := i.discovery, i.readAt, i.discFailed
	i.mu.Unlock()

	switch {
	case d != nil && now.Sub(readAt) < discoveryLife:
		return d, nil
	case !failed.IsZero() && now.Sub(failed) < failureBackoff:
		return nil, fmt.Errorf("%w: its discovery document could not be read a moment ago", ErrUnavailable)
	}

	v, err := wait(ctx, i.group.DoChan("discovery", recovered(func() (any, error) {
		i.mu.Lock()
		switch {
		case i.discovery != nil && now.Sub(i.readAt) < discoveryLife:
			d := i.discovery
			i.mu.Unlock()

			return d, nil
		case !i.discFailed.IsZero() && now.Sub(i.discFailed) < failureBackoff:
			i.mu.Unlock()

			return nil, fmt.Errorf("%w: its discovery document could not be read a moment ago", ErrUnavailable)
		}
		i.mu.Unlock()

		ctx, cancel := shared(ctx)
		defer cancel()

		started := time.Now()
		read, err := safely(func() (*discovery, error) { return i.readDiscovery(ctx) })

		i.mu.Lock()
		defer i.mu.Unlock()

		if err != nil {
			i.discFailed = now.Add(time.Since(started))

			return nil, err
		}
		i.discovery, i.readAt, i.discFailed = read, now, time.Time{}

		return read, nil
	})))
	if err != nil {
		return nil, err
	}

	got, ok := v.(*discovery)
	if !ok || got == nil {
		return nil, fmt.Errorf("%w: its discovery document could not be read", ErrUnavailable)
	}

	return got, nil
}

// stringOf is v when it is a string, and "" when it is absent or anything else.
func stringOf(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}

	return s
}

// readDiscovery reads and checks the discovery document.
func (i *Issuer) readDiscovery(ctx context.Context) (*discovery, error) {
	body, err := i.fetch(ctx, strings.TrimSuffix(i.cfg.Issuer, "/")+"/.well-known/openid-configuration")
	if err != nil {
		return nil, err
	}

	var d discovery
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("%w: the issuer's discovery document is not JSON", ErrUnavailable)
	}

	// THE DOCUMENT MUST NAME THIS ISSUER, EXACTLY, AND HTTPS ENDPOINTS: a document
	// that names another is not this issuer's, whoever served it.
	switch {
	case d.Issuer != i.cfg.Issuer:
		return nil, fmt.Errorf("%w: the issuer's discovery document names another issuer", ErrUnavailable)
	case !isHTTPS(d.JWKSURI):
		return nil, fmt.Errorf("%w: the issuer's keys are not served over https", ErrUnavailable)
	}

	return &d, nil
}

// isHTTPS says a URL is absolute https with a host.
func isHTTPS(raw string) bool {
	u, err := url.Parse(raw)

	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}

// fetch reads one document from the issuer, bounded, refusing any status but
// 200. Every failure is ErrUnavailable, and nothing the issuer wrote is quoted.
func (i *Issuer) fetch(ctx context.Context, endpoint string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("%w: a request to it could not be built", ErrUnavailable)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "billet")

	resp, err := i.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: it did not answer", ErrUnavailable)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: it answered %d", ErrUnavailable, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil || len(body) > maxDocumentBytes {
		return nil, fmt.Errorf("%w: its answer broke off or was too large", ErrUnavailable)
	}

	return body, nil
}

// unreadableKey stands in a key set for a key of a kind this package verifies
// with whose material does not parse: a token naming it is could-not-tell, never
// refused, since the issuer may have meant a key it published wrongly.
type unreadableKey struct{}

// jwkVerdict is what parseJWK made of one key of a set.
type jwkVerdict int

const (
	jwkUsable jwkVerdict = iota
	// jwkIgnored is a key this package does not verify with: not for signing, or
	// of a type or curve it does not accept.
	jwkIgnored
	// jwkMalformed is a key of a kind it does verify with that does not parse.
	jwkMalformed
)

// parseJWK is one key of a set and what was made of it.
//
// EVERY MEMBER IS READ ONCE, FROM ONE DECODE, BY ITS EXACT NAME: a key whose
// members are read two ways (a map and a struct, which matches names without
// case and keeps a value a later null does not overwrite) can be an encryption
// key to one reading and a signing key to the other. A member written twice, in
// any case, is malformed, and so is a member this key's type reads that is not a
// string; a member its type does not read is not looked at.
func parseJWK(raw json.RawMessage) (string, crypto.PublicKey, jwkVerdict) {
	head, twice, ok := jwkMembers(raw)
	if !ok {
		return "", nil, jwkMalformed
	}

	str := func(name string) (string, bool) {
		v, present := head[name]
		if !present {
			return "", true
		}
		var out string
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, &out) != nil {
			return "", false
		}

		return out, true
	}

	// A KEY THIS PACKAGE NEVER VERIFIES WITH IS NOT ONE, written twice or not: one
	// whose single use is not for signing, or whose single kty is a type it does
	// not use, is ignored before its other members are judged, so it cannot make
	// a usable key sharing its kid could-not-tell.
	if !twice[foldName("use")] {
		if use, ok := str("use"); ok && use != "" && use != "sig" {
			return "", nil, jwkIgnored
		}
	}
	if !twice[foldName("kty")] {
		kty, ok := str("kty")
		if ok && kty != "" && kty != "RSA" && kty != "EC" && kty != "OKP" {
			return "", nil, jwkIgnored
		}
		// SO IS AN EC OR OKP KEY WHOSE ONE CURVE IS ONE THIS PACKAGE DOES NOT USE.
		if ok && !twice[foldName("crv")] && (kty == "EC" || kty == "OKP") {
			crv, crvOK := str("crv")
			supported := (kty == "EC" && crv == "P-256") || (kty == "OKP" && crv == "Ed25519")
			if crvOK && crv != "" && !supported {
				return "", nil, jwkIgnored
			}
		}
	}

	// A MEMBER WRITTEN TWICE is one named key that cannot be read, unless the name
	// is what was written twice, which leaves no key it could be told apart as.
	if len(twice) > 0 {
		if twice[foldName("kid")] {
			return "", nil, jwkMalformed
		}
		kid, _ := str("kid")

		return kid, nil, jwkMalformed
	}

	// ITS USE FIRST: a key not for signing is ignored whatever else it holds.
	use, useOK := str("use")
	if useOK && use != "" && use != "sig" {
		return "", nil, jwkIgnored
	}
	kid, kidOK := str("kid")
	if !kidOK {
		return "", nil, jwkMalformed
	}
	kty, ktyOK := str("kty")
	if !useOK || !ktyOK || kty == "" {
		// ONE WITHOUT WHAT SAYS WHICH KIND IT IS says nothing of whether it is one
		// this package verifies with.
		return kid, nil, jwkMalformed
	}

	b := func(s string) []byte {
		v, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil
		}

		return v
	}

	switch kty {
	case "RSA":
		n, nOK := str("n")
		e, eOK := str("e")
		nb, eb := b(n), b(e)
		if !nOK || !eOK || len(nb) == 0 || len(eb) == 0 || len(eb) > 4 {
			return kid, nil, jwkMalformed
		}
		exp := int(new(big.Int).SetBytes(eb).Int64())
		if exp < 3 {
			return kid, nil, jwkMalformed
		}

		return kid, &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: exp}, jwkUsable
	case "EC", "OKP":
		crv, crvOK := str("crv")
		switch {
		case !crvOK || crv == "":
			// AN EC OR OKP KEY WITH NO CURVE says nothing of whether it is one this
			// package verifies with.
			return kid, nil, jwkMalformed
		case kty == "EC" && crv == "P-256":
			x, xOK := str("x")
			y, yOK := str("y")
			xb, yb := b(x), b(y)
			if !xOK || !yOK || len(xb) != 32 || len(yb) != 32 {
				return kid, nil, jwkMalformed
			}
			key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, xb...), yb...))
			if err != nil {
				return kid, nil, jwkMalformed
			}

			return kid, key, jwkUsable
		case kty == "OKP" && crv == "Ed25519":
			x, xOK := str("x")
			xb := b(x)
			if !xOK || len(xb) != ed25519.PublicKeySize {
				return kid, nil, jwkMalformed
			}

			return kid, ed25519.PublicKey(xb), jwkUsable
		}
	}

	return "", nil, jwkIgnored
}

// jwkMembers is a key's members by their exact names, and the names written more
// than once, folded; false for anything but one JSON object.
func jwkMembers(raw json.RawMessage) (map[string]json.RawMessage, map[string]bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, false
	}

	out := map[string]json.RawMessage{}
	seen, twice := map[string]bool{}, map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		name, isName := t.(string)
		if err != nil || !isName {
			return nil, nil, false
		}
		folded := foldName(name)
		if seen[folded] {
			twice[folded] = true
		}
		seen[folded] = true

		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, nil, false
		}
		out[name] = v
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, false
	}

	return out, twice, true
}

// foldName is name with every rune replaced by the least rune of its Unicode
// simple case folding orbit, so two names encoding/json would take for one fold
// to one spelling. Not strings.ToLower, which leaves the long s alone (so "u\u017fe"
// and "use" were two names) and turns the dotted capital I into i (so "k\u0130d"
// and "kid" were one).
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}

		return least
	}, name)
}

// AuthorizeURL is where a browser is sent to sign in through the issuer, with a
// state, a nonce and a PKCE challenge the callback answers. ErrUnavailable is an
// issuer whose discovery document could not be read.
func (i *Issuer) AuthorizeURL(ctx context.Context, redirect, state, nonce, challenge string, now time.Time,
) (string, error) {
	d, err := i.discover(ctx, now)

	if err != nil {
		return "", err
	}
	if !isHTTPS(d.Authorization) {
		return "", fmt.Errorf("%w: the issuer's authorization endpoint is not https", ErrUnavailable)
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", i.cfg.ClientID)
	q.Set("redirect_uri", redirect)
	q.Set("scope", "openid profile")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")

	sep := "?"
	if strings.Contains(d.Authorization, "?") {
		sep = "&"
	}

	return d.Authorization + sep + q.Encode(), nil
}

// Exchange trades an authorisation code for the issuer's ID token and verifies
// it, its nonce included. A code the issuer refuses, and a token that does not
// verify, are ErrRefused; an issuer that cannot be asked is ErrUnavailable.
func (i *Issuer) Exchange(ctx context.Context, code, redirect, verifier, nonce string, now time.Time,
) (Claims, error) {
	started := time.Now()

	d, err := i.discover(ctx, now)
	if err != nil {
		return Claims{}, err
	}
	if !isHTTPS(d.Token) {
		return Claims{}, fmt.Errorf("%w: the issuer's token endpoint is not https", ErrUnavailable)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirect)
	form.Set("client_id", i.cfg.ClientID)
	form.Set("client_secret", i.cfg.Secret.Reveal())
	form.Set("code_verifier", verifier)

	raw, err := i.postToken(ctx, d.Token, form)
	if err != nil {
		return Claims{}, err
	}

	// AN ID TOKEN IS FOR THE CLIENT, not for the audience a program's access token
	// names: verified against the client id, and against azp when it names a party,
	// so the two kinds of token are never one another's.
	// THE CLOCK MOVED ON while discovery and the token request ran: the token is
	// judged, and a key read for it stamped, at the time it arrived.
	claims, err := i.verify(ctx, raw, now.Add(time.Since(started)), i.cfg.ClientID)
	if err != nil {
		return Claims{}, err
	}
	if claims.AuthorizedParty != "" && claims.AuthorizedParty != i.cfg.ClientID {
		return Claims{}, fmt.Errorf("%w: it was issued to another client", ErrRefused)
	}
	if nonce == "" || claims.Nonce != nonce {
		return Claims{}, fmt.Errorf("%w: its nonce is not this sign-in's", ErrRefused)
	}

	return claims, nil
}

// postToken posts a token request and answers its id_token.
func (i *Issuer) postToken(ctx context.Context, endpoint string, form url.Values) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("%w: a request to it could not be built", ErrUnavailable)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "billet")

	resp, err := i.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: it did not answer", ErrUnavailable)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	switch {
	case err != nil || len(body) > maxDocumentBytes:
		return "", fmt.Errorf("%w: its answer broke off or was too large", ErrUnavailable)
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized:
		return "", fmt.Errorf("%w: the issuer refused the authorisation code", ErrRefused)
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%w: it answered %d", ErrUnavailable, resp.StatusCode)
	}

	var got struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.IDToken == "" {
		return "", fmt.Errorf("%w: its answer carries no ID token", ErrUnavailable)
	}

	return got.IDToken, nil
}
