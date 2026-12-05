package sealing

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"unicode"
	"unicode/utf8"
)

// Domain is what a data key's owner belongs to. One domain for each feature that
// keeps a value at rest on someone's behalf, closed here so a new one is a decision
// rather than a string a caller makes up.
type Domain string

const (
	// DomainWorkspaceSecrets is a workspace secret's scope (#1008): an owner, a
	// repository or an organisation.
	DomainWorkspaceSecrets Domain = "workspace-secrets"
	// DomainBrowserContexts is one browser context (#1023).
	DomainBrowserContexts Domain = "browser-contexts"
	// DomainWorkspaceGenerations is a workspace's suspensions' memory and state (#514),
	// sealed on its node under the workspace's data key, the workspace its owner: one key
	// a workspace, shredded with it, so a destroyed workspace's generations never open.
	DomainWorkspaceGenerations Domain = "workspace-generations"
	// DomainApplicationWebhooks is an application's webhook (#1028): its address and its
	// signing secrets, owned by the application, shredded with the webhook or the
	// application.
	DomainApplicationWebhooks Domain = "application-webhooks"
)

// Valid reports whether d is a domain billet seals for.
func (d Domain) Valid() bool {
	return d == DomainWorkspaceSecrets || d == DomainBrowserContexts || d == DomainWorkspaceGenerations ||
		d == DomainApplicationWebhooks
}

// maxOwner bounds an owner's name within its domain.
const maxOwner = 512

// ErrBadPlace is a place that names no domain billet seals for, or an owner that is
// empty, too long, or carries a control character.
var ErrBadPlace = errors.New("sealing: not a place billet seals for")

// CheckPlace refuses a domain billet does not seal for and an owner that is empty,
// longer than 512 bytes, not UTF-8, or carries a control character.
func CheckPlace(domain Domain, owner string) error {
	switch {
	case !domain.Valid():
		return fmt.Errorf("%w: %q is no domain", ErrBadPlace, domain)
	case owner == "" || len(owner) > maxOwner || !utf8.ValidString(owner):
		return fmt.Errorf("%w: an owner is 1 to %d bytes of UTF-8", ErrBadPlace, maxOwner)
	case slices.ContainsFunc([]rune(owner), unicode.IsControl):
		return fmt.Errorf("%w: an owner carries no control character", ErrBadPlace)
	}

	return nil
}

// DataKeyPlace is what a wrapped data key belongs to: its own id, the
// key-encryption key it is wrapped under, its domain and its owner there. The sealer
// adds its deployment, and binds all of it to the wrapping.
type DataKeyPlace struct {
	Domain    Domain
	Owner     string
	DataKeyID string
	KeyID     string
}

// Field is one named thing a sealed value is bound to.
type Field struct {
	Name  string
	Value string
}

// ValuePlace is what a sealed value belongs to: its domain and owner, the data key
// it is sealed under, and the fields its caller binds (a row's id, its name, the
// version the value is), in order. The sealer adds its deployment and binds all of
// it to the seal, so a value sealed for one row does not open as another's.
type ValuePlace struct {
	Domain    Domain
	Owner     string
	DataKeyID string
	Fields    []Field
}

// Value is a plaintext billet seals.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, so a Value in any struct,
// slice, log attribute or error renders as "[redacted sealed value]". Reveal is the
// one way to its bytes. ITS BYTES ARE TWO PRIVATE POINTERS DEEP: fmt prints a value
// with its methods turned off for a verb that does not fit it (%p on a struct, %w on
// what is no error) and for an unexported field, and its refusal of the verb follows
// one pointer to a struct, slice, array or map, never a second, so it shows an
// address and never the bytes (Key says what was measured).
type Value struct{ p **valueBytes }

type valueBytes struct{ b []byte }

// NewValue holds a copy of b.
func NewValue(b []byte) Value {
	p := &valueBytes{b: slices.Clone(b)}

	return Value{p: &p}
}

func (v Value) bytes() []byte {
	if v.p == nil || *v.p == nil {
		return nil
	}

	return (*v.p).b
}

// Reveal is a copy of the value's bytes.
func (v Value) Reveal() []byte { return slices.Clone(v.bytes()) }

// Len is the value's length in bytes, which is not secret.
func (v Value) Len() int { return len(v.bytes()) }

const redactedValue = "[redacted sealed value]"

// String covers %v and %s.
func (Value) String() string { return redactedValue }

// GoString covers %#v, which does not consult String.
func (Value) GoString() string { return redactedValue }

// Format covers every other verb.
func (Value) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedValue)
}

// MarshalJSON renders the redaction, never the bytes.
func (Value) MarshalJSON() ([]byte, error) { return json.Marshal(redactedValue) }

// MarshalText renders the redaction, for encoders that prefer it.
func (Value) MarshalText() ([]byte, error) { return []byte(redactedValue), nil }

// LogValue is the slog-safe rendering.
func (Value) LogValue() slog.Value { return slog.StringValue(redactedValue) }
