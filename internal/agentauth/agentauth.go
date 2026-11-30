// Package agentauth is the words a workspace's guest and its node share for the
// agent's own authentication (ADR-017, #513): the owner a credential home belongs
// to, the home a guest mounts, and the model credential a key helper prints; and for
// the repository token billet mints the workspace (#512), which its git credential
// helper prints.
//
// THE AGENT'S CREDENTIALS ARE ITS USER'S, AND BILLET NEVER HANDLES A SIGN-IN. A
// subscription user signs in through the agent's own flow, into a home only their
// workspaces mount, and nothing here reads what the agent wrote there. An API key or
// a Bedrock credential reaches the guest through MMDS, which is the one place either
// is rendered: Document is the only method that writes a secret, and every other
// rendering of every type here redacts it.
//
// A LEAF: the standard library and awssig. The server, the provider, the node and
// the guest's commands import it, so it holds no HTTP client and no mount; the
// guest's half is internal/agentguest.
package agentauth

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
)

// The keys a workspace guest reads its authentication at, under the MMDS
// document's latest/meta-data/billet, where the runner's own keys are.
const (
	MetadataHome            = "home"
	MetadataModelCredential = "model-credential"
)

// maxDocument bounds a document a guest reads back. Both are a few hundred bytes;
// the bound is here because what MMDS returns is the guest's view of a service the
// guest can reach, read by a command running as root.
const maxDocument = 16 << 10

// Owner is who a credential home and a model credential belong to: a GitHub user
// in a GitHub organisation, by their numeric ids.
//
// IDS, NOT LOGINS. A login can be renamed and then taken by someone else, and a
// home named after the old login would follow the name to its new holder. The ids
// never change and are never reused.
type Owner struct {
	Org  int64
	User int64
}

// ErrNoOwner is what an owner with an id that is not positive is refused with.
var ErrNoOwner = errors.New("agentauth: an owner is a GitHub organisation and user, each by a positive id")

// Validate refuses an owner whose ids are not GitHub's.
func (o Owner) Validate() error {
	if o.Org <= 0 || o.User <= 0 {
		return ErrNoOwner
	}

	return nil
}

// String names the owner by its ids, which are not secret.
func (o Owner) String() string {
	return "org " + strconv.FormatInt(o.Org, 10) + " user " + strconv.FormatInt(o.User, 10)
}

// Secret is a credential's text: a home's cephx key or a model API key.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, so a Secret in any
// struct, slice, log attribute or error is "REDACTED". Reveal is the one way to the
// text, and its callers are the document writers and the guest's mount and helper.
type Secret string

const redacted = "REDACTED"

// Reveal is the secret's text.
func (s Secret) Reveal() string { return string(s) }

// String covers %v and %s.
func (s Secret) String() string { return s.redacted() }

// GoString covers %#v.
func (s Secret) GoString() string { return s.redacted() }

// Format catches every other verb.
func (s Secret) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, s.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing it.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(strconv.Quote(s.redacted())), nil }

// LogValue is the slog-safe rendering.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.redacted()) }

// MarshalText covers encoders that prefer text, and a Secret used as a map key.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.redacted()), nil }

func (s Secret) redacted() string {
	if s == "" {
		return "none"
	}

	return redacted
}
