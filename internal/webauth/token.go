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
