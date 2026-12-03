// Package webauth is the words the control plane's edge authenticates and
// authorises a request in (ADR-035, ADR-036): who a request is for (Principal),
// what they may see (Scope) and for how long (Grant), and the browser-held
// secrets and their checks (Secret, the session cookie, Origin and CSRF).
//
// It reaches no network and no ledger: the edge reads a session through a store
// it is handed, and sign-in reads GitHub or an issuer through clients it is
// handed. Nothing in ee/ is imported; roles and audit extend these types there.
package webauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
)

// secretBytes is how much randomness a browser-held secret carries.
const secretBytes = 32

// Secret is a value a browser or a program holds and the control plane keeps
// only the SHA-256 of: a session token, a CSRF token, a sign-in state or a PKCE
// verifier. It renders as [redacted] on every path but Reveal.
type Secret string

// NewSecret draws a fresh secret, 256 bits, as base64url without padding.
func NewSecret() (Secret, error) {
	buf := make([]byte, secretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("webauth: draw a secret: %w", err)
	}

	return Secret(base64.RawURLEncoding.EncodeToString(buf)), nil
}

// Reveal is the secret itself, for the one place it is written: a cookie, a
// redirect, a response body that hands it to its holder.
func (s Secret) Reveal() string { return string(s) }

// Hash is the hex SHA-256 of the secret, what the ledger keeps.
func (s Secret) Hash() string { return HashOf(string(s)) }

// Empty says no secret was given.
func (s Secret) Empty() bool { return s == "" }

// String, GoString, LogValue and MarshalText keep the secret out of every
// rendering: a value receiver, so a Secret printed by value redacts too.
func (s Secret) String() string { return redacted }

// GoString is %#v.
func (s Secret) GoString() string { return redacted }

// LogValue is slog's.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// Format renders a Secret [redacted] under every verb: fmt's diagnostic for a verb
// that does not fit would otherwise print the string.
func (s Secret) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, redacted); err != nil {
		return
	}
}

// MarshalText is what encoding/json and every text encoder write.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

const redacted = "[redacted]"

// HashOf is the hex SHA-256 of a value a request presented.
func HashOf(v string) string {
	sum := sha256.Sum256([]byte(v))

	return hex.EncodeToString(sum[:])
}

// SameHash compares two hex hashes in constant time. An empty one matches
// nothing.
func SameHash(a, b string) bool {
	if a == "" || b == "" {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// NewSessionID draws a session's public id: 128 bits as 32 lower-case hex
// digits. It names a session to an operator and is no credential.
func NewSessionID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("webauth: draw a session id: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

// The prefixes a billet-minted token carries, so the edge tells its own tokens
// from an issuer's JWT without parsing either, and a token pasted somewhere it
// should not be says what it is (#517).
const (
	AccessTokenPrefix  = "bat_"
	RefreshTokenPrefix = "brt_"
	DeviceCodePrefix   = "bdc_"
	CodePrefix         = "bac_"
)

// ScopeWorkspaces is the one scope a billet-minted token is approved for: acting
// on its person's own workspaces.
const ScopeWorkspaces = "workspaces"

// ApplicationKeyPrefix is how an application's API key begins (#1025), so the edge
// tells it from every other credential without reading the ledger, and a key
// pasted where it should not be says what it is.
const ApplicationKeyPrefix = "bak_"

// LiveViewTokenPrefix is how a browser session's live view token begins (#1022): a
// credential an application hands its end user, which opens that one session's view
// and nothing else, and is never a bearer.
const LiveViewTokenPrefix = "blv_"

// The scopes an application's key may carry (#1025, ADR-044): what it may do with
// its own application's browser contexts (#1023) and sessions (#1022), the live
// view a session's end user is given (#1026) and the sites that may frame it
// (browser:embed, ADR-050), and the application's events (#1028). A key carries a
// subset, fixed when it is made.
const (
	ScopeBrowserEmbed    = "browser:embed"
	ScopeBrowserContexts = "browser:contexts"
	ScopeBrowserSessions = "browser:sessions"
	ScopeBrowserLiveView = "browser:live-view"
	ScopeEventsRead      = "events:read"
)

// ApplicationScopes is every scope an application's key may carry, sorted.
func ApplicationScopes() []string {
	return []string{ScopeBrowserContexts, ScopeBrowserEmbed, ScopeBrowserLiveView, ScopeBrowserSessions,
		ScopeEventsRead}
}

// maxScopesText bounds the text a key's scopes are read from.
const maxScopesText = 256

// ParseApplicationScopes reads a key's scopes, separated by spaces or commas: at
// least one, each one ApplicationScopes names, none twice. It answers them sorted,
// the one form the ledger keeps.
func ParseApplicationScopes(text string) ([]string, error) {
	if len(text) > maxScopesText {
		return nil, fmt.Errorf("webauth: a key's scopes are at most %d bytes", maxScopesText)
	}

	known := ApplicationScopes()
	seen := map[string]bool{}
	for _, s := range strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == ',' }) {
		switch {
		case !slices.Contains(known, s):
			return nil, fmt.Errorf("webauth: %s is not a scope a key may carry; the scopes are %s",
				strconv.Quote(s), strings.Join(known, ", "))
		case seen[s]:
			return nil, fmt.Errorf("webauth: scope %s is named twice", s)
		}
		seen[s] = true
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("webauth: a key carries at least one scope; the scopes are %s",
			strings.Join(known, ", "))
	}

	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	slices.Sort(out)

	return out, nil
}

// StoredApplicationScopes reads scopes as the ledger keeps them, each element one
// scope ApplicationScopes names exactly, none twice, at least one: never parsed
// again as text, so an element that is two scopes joined grants neither. It answers
// them sorted.
func StoredApplicationScopes(scopes []string) ([]string, bool) {
	known := ApplicationScopes()
	seen := map[string]bool{}
	for _, s := range scopes {
		if !slices.Contains(known, s) || seen[s] {
			return nil, false
		}
		seen[s] = true
	}
	if len(seen) == 0 {
		return nil, false
	}

	out := slices.Clone(scopes)
	slices.Sort(out)

	return out, true
}

// keyDisplayChars is how much of a key's random part its listed prefix shows: 48
// of its 256 bits, enough to tell one key from another and to match a leaked key
// to its row, and the other 208 still out of reach.
const keyDisplayChars = 8

// KeyDisplayPrefix is how a key is listed: its prefix and the first characters
// of its random part. Empty for anything that is not an application's key.
func KeyDisplayPrefix(key Secret) string {
	rest, ok := strings.CutPrefix(string(key), ApplicationKeyPrefix)
	if !ok || len(rest) < keyDisplayChars {
		return ""
	}

	return ApplicationKeyPrefix + rest[:keyDisplayChars]
}

// NewToken draws a fresh token with prefix, 256 bits after it.
func NewToken(prefix string) (Secret, error) {
	s, err := NewSecret()
	if err != nil {
		return "", err
	}

	return Secret(prefix + string(s)), nil
}

// Challenge is a PKCE verifier's S256 challenge.
func Challenge(verifier Secret) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}
