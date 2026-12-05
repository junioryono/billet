package appevent

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A webhook is signed as the Standard Webhooks specification describes it
// (https://www.standardwebhooks.com, read 2026-12-04): the receiver is sent the event's
// id, the time of the send in seconds, and an HMAC-SHA256 of the three joined, so it can
// verify the body came from billet, refuse one replayed long after, and deduplicate a
// delivery made twice. The receivers' own libraries verify it as written.

// The headers a delivery carries, as the specification names them.
const (
	HeaderID        = "webhook-id"
	HeaderTimestamp = "webhook-timestamp"
	HeaderSignature = "webhook-signature"
)

// secretPrefix marks a webhook's signing secret, as the specification's libraries write
// one, so a receiver's verifier takes it as billet prints it.
const secretPrefix = "whsec_"

// secretBytes is how much a secret holds: 256 bits, within the 24 to 64 bytes the
// specification asks of one.
const secretBytes = 32

// ErrBadSecret is a secret that is not one billet made: not `whsec_` and the base64 of
// 24 to 64 bytes. It quotes nothing of what it was given.
var ErrBadSecret = errors.New("appevent: not a webhook signing secret")

// Secret is a webhook's signing secret, which the control plane keeps sealed and its
// application keeps to verify what it is sent.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, and ITS BYTES ARE TWO
// PRIVATE POINTERS DEEP, as sealing.Value's are: fmt prints a value with its methods
// turned off for a verb that does not fit it, and its refusal follows one pointer, never
// a second. Text is the one way to the secret.
type Secret struct{ p **secretKey }

type secretKey struct{ b []byte }

// NewSecret draws a new secret.
func NewSecret() (Secret, error) {
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return Secret{}, fmt.Errorf("appevent: draw a secret: %w", err)
	}

	return secretOf(b), nil
}

// ParseSecret reads a secret as Text writes it.
func ParseSecret(text string) (Secret, error) {
	raw, ok := strings.CutPrefix(text, secretPrefix)
	if !ok {
		return Secret{}, ErrBadSecret
	}

	b, err := base64.StdEncoding.Strict().DecodeString(raw)
	if err != nil || len(b) < 24 || len(b) > 64 {
		return Secret{}, ErrBadSecret
	}

	return secretOf(b), nil
}

func secretOf(b []byte) Secret {
	p := &secretKey{b: slices.Clone(b)}

	return Secret{p: &p}
}

func (s Secret) key() []byte {
	if s.p == nil || *s.p == nil {
		return nil
	}

	return (*s.p).b
}

// Valid says the secret holds a key.
func (s Secret) Valid() bool { return len(s.key()) > 0 }

// Text is the secret as an application is given it, and as it is sealed: `whsec_` and the
// base64 of its bytes.
func (s Secret) Text() string { return secretPrefix + base64.StdEncoding.EncodeToString(s.key()) }

const redactedSecret = "[redacted webhook secret]"

// String covers %v and %s.
func (Secret) String() string { return redactedSecret }

// GoString covers %#v, which does not consult String.
func (Secret) GoString() string { return redactedSecret }

// Format covers every other verb.
func (Secret) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedSecret)
}

// MarshalJSON renders the redaction, never the secret.
func (Secret) MarshalJSON() ([]byte, error) { return json.Marshal(redactedSecret) }

// MarshalText renders the redaction, for encoders that prefer it.
func (Secret) MarshalText() ([]byte, error) { return []byte(redactedSecret), nil }

// LogValue is the slog-safe rendering.
func (Secret) LogValue() slog.Value { return slog.StringValue(redactedSecret) }

// Sign is the signature header's value for a body sent as event id at at: one `v1,`
// signature for each secret, space-separated, so a receiver holding either of two
// secrets verifies it while one replaces the other. A secret that holds no key is
// refused, never signed with.
func Sign(secrets []Secret, id string, at time.Time, body []byte) (string, error) {
	if len(secrets) == 0 {
		return "", fmt.Errorf("%w: nothing to sign with", ErrBadSecret)
	}

	content := make([]byte, 0, len(id)+24+len(body))
	content = append(content, id...)
	content = append(content, '.')
	content = strconv.AppendInt(content, at.Unix(), 10)
	content = append(content, '.')
	content = append(content, body...)

	parts := make([]string, 0, len(secrets))

	for _, s := range secrets {
		if !s.Valid() {
			return "", ErrBadSecret
		}

		mac := hmac.New(sha256.New, s.key())
		mac.Write(content)

		parts = append(parts, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}

	return strings.Join(parts, " "), nil
}

// Timestamp is the timestamp header's value for a send at at: its seconds since the epoch.
func Timestamp(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
