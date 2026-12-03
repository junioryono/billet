package agentauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"time"
)

// RepositoryToken is the token a workspace's git and its agent push and open a pull
// request with: an installation token of the target's workspaces App, for one
// repository, an hour at most (ADR-017, #512).
//
// BILLET MINTS IT, NOT THE USER, and only after GitHub says the workspace's owner
// may write to the repository; the node hands it to the guest's secrets' receiver, and
// again before it expires, never to the guest's metadata (#1191, ADR-043), and the
// guest's credential helper reads it fresh on every call.
type RepositoryToken struct {
	// Repository is the canonical owner/name the token reaches, the only
	// repository the helper answers for.
	Repository string
	Token      Secret
	Expiration time.Time
}

const maxRepositoryToken = 4096

var (
	// repositoryRe is owner/name as GitHub spells them: an account login and a
	// repository name, neither of which carries a slash, a space or a control.
	repositoryRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	// tokenRe is a token a helper can print on one line: printable ASCII, no space.
	tokenRe = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

// Validate refuses a token a helper could not hand git as written.
func (t RepositoryToken) Validate() error {
	switch tok := t.Token.Reveal(); {
	case !repositoryRe.MatchString(t.Repository):
		return errors.New("agentauth: a repository token names its repository as owner/name")
	case len(tok) > maxRepositoryToken || !tokenRe.MatchString(tok):
		return errors.New("agentauth: a repository token is printable ASCII on one line, at most 4096 bytes")
	case t.Expiration.IsZero():
		return errors.New("agentauth: a repository token says when it expires")
	}

	return nil
}

// repositoryTokenDocument is the token as the guest's receiver holds it, the one shape
// with the secret in it.
type repositoryTokenDocument struct {
	Repository string `json:"repository"`
	Token      string `json:"token"`
	Expiration string `json:"expiration"`
}

// Document is the token as the guest's secrets' receiver holds it, secret included: the
// only rendering that writes it, refusing one that is not valid.
func (t RepositoryToken) Document() (string, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}

	// NOTHING ESCAPED FOR HTML: encoding/json writes `<`, `>` and `&` as six bytes each, so a
	// token of 4096 of them would encode past maxDocument, which its own parse holds it to;
	// unescaped, a token of `"` or `\` at most doubles.
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(repositoryTokenDocument{
		Repository: t.Repository, Token: t.Token.Reveal(), Expiration: t.Expiration.UTC().Format(time.RFC3339),
	}); err != nil {
		return "", fmt.Errorf("agentauth: encode a repository token: %w", err)
	}

	out := bytes.TrimSuffix(b.Bytes(), []byte("\n"))

	return string(out), nil
}

// ParseRepositoryToken reads a token's document back, refusing anything Document
// would not have written. Its errors never quote the document.
func ParseRepositoryToken(s string) (RepositoryToken, error) {
	var doc repositoryTokenDocument
	if err := decodeStrict(s, &doc); err != nil {
		return RepositoryToken{}, fmt.Errorf("agentauth: a repository token's document: %w", err)
	}

	exp, err := time.Parse(time.RFC3339, doc.Expiration)
	if err != nil {
		return RepositoryToken{}, errors.New("agentauth: a repository token's expiry is not a time")
	}

	t := RepositoryToken{Repository: doc.Repository, Token: Secret(doc.Token), Expiration: exp}
	if err := t.Validate(); err != nil {
		return RepositoryToken{}, err
	}

	return t, nil
}

func (t RepositoryToken) redacted() string {
	return "agentauth.RepositoryToken{repository=" + strconv.Quote(t.Repository) + ", token=" + t.Token.String() +
		", expires=" + t.Expiration.UTC().Format(time.RFC3339) + "}"
}

// String covers %v and %s.
func (t RepositoryToken) String() string { return t.redacted() }

// GoString covers %#v.
func (t RepositoryToken) GoString() string { return t.redacted() }

// Format catches every other verb.
func (t RepositoryToken) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, t.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the secret.
func (t RepositoryToken) MarshalJSON() ([]byte, error) { return json.Marshal(t.redacted()) }

// LogValue is the slog-safe rendering.
func (t RepositoryToken) LogValue() slog.Value { return slog.StringValue(t.redacted()) }
