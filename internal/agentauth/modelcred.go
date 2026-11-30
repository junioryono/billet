package agentauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/awssig"
)

// CredentialKind is which of the two model credentials a guest is given.
type CredentialKind string

const (
	// KindAPIKey is the user's own API key, printed by the agent's key helper.
	KindAPIKey CredentialKind = "api-key"
	// KindBedrock is a short-lived AWS credential for Bedrock, minted by assuming
	// a role the user named.
	KindBedrock CredentialKind = "bedrock"
)

// ModelCredential is the credential the agent's key helper prints, for a user who
// brings no subscription login.
type ModelCredential struct {
	Kind CredentialKind
	// APIKey is the key, for KindAPIKey.
	APIKey Secret
	// Bedrock is the credential, for KindBedrock.
	Bedrock BedrockCredential
}

// BedrockCredential is a role's short-lived credential, and when it stops working.
type BedrockCredential struct {
	Credentials awssig.Credentials
	Region      string
	Expiration  time.Time
}

const maxAPIKey = 4096

var (
	// apiKeyRe is a key the helper can print on one line and a header can carry:
	// printable ASCII with no whitespace.
	apiKeyRe = regexp.MustCompile(`^[\x21-\x7e]+$`)
	// accessKeyRe is an AWS access key id's shape.
	accessKeyRe = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	// regionRe is an AWS region's shape, the one internal/config holds a region to.
	regionRe = regexp.MustCompile(`^[a-z]{2,}(-[a-z]+)+-\d+$`)
)

// Validate refuses a credential a helper could not print as written.
func (c ModelCredential) Validate() error {
	switch c.Kind {
	case KindAPIKey:
		if k := c.APIKey.Reveal(); len(k) > maxAPIKey || !apiKeyRe.MatchString(k) {
			return errors.New("agentauth: an API key is printable ASCII on one line, at most 4096 bytes")
		}
	case KindBedrock:
		b := c.Bedrock
		switch {
		case !accessKeyRe.MatchString(b.Credentials.AccessKeyID):
			return errors.New("agentauth: a Bedrock credential's access key id is not one")
		case b.Credentials.SecretAccessKey == "" || b.Credentials.SessionToken == "":
			// AN ASSUMED ROLE ALWAYS CARRIES A SESSION TOKEN, so a credential without
			// one is a long-lived key, which billet never hands a guest.
			return errors.New("agentauth: a Bedrock credential needs its secret and its session token")
		case !regionRe.MatchString(b.Region):
			return errors.New("agentauth: a Bedrock credential's region is not an AWS region")
		case b.Expiration.IsZero():
			return errors.New("agentauth: a Bedrock credential says when it expires")
		}
	default:
		return fmt.Errorf("agentauth: a model credential is %q or %q", KindAPIKey, KindBedrock)
	}

	return nil
}

// credentialDocument is a credential as MMDS carries it, the one shape with the
// secret in it.
type credentialDocument struct {
	Kind            CredentialKind `json:"kind"`
	APIKey          string         `json:"api_key,omitempty"`
	AccessKeyID     string         `json:"access_key_id,omitempty"`
	SecretAccessKey string         `json:"secret_access_key,omitempty"`
	SessionToken    string         `json:"session_token,omitempty"`
	Region          string         `json:"region,omitempty"`
	Expiration      string         `json:"expiration,omitempty"`
}

// Document is the credential as the guest's metadata carries it, secret included:
// the only rendering that writes it, refusing one that is not valid.
func (c ModelCredential) Document() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}

	doc := credentialDocument{Kind: c.Kind}

	if c.Kind == KindAPIKey {
		doc.APIKey = c.APIKey.Reveal()
	} else {
		b := c.Bedrock
		doc.AccessKeyID = b.Credentials.AccessKeyID
		doc.SecretAccessKey = b.Credentials.SecretAccessKey
		doc.SessionToken = b.Credentials.SessionToken
		doc.Region = b.Region
		doc.Expiration = b.Expiration.UTC().Format(time.RFC3339)
	}

	out, err := json.Marshal(doc) //nolint:gosec // G117: Document is the one rendering that carries the secret, for the guest's metadata.
	if err != nil {
		return "", fmt.Errorf("agentauth: encode a model credential: %w", err)
	}

	return string(out), nil
}

// ParseModelCredential reads a credential's document back, refusing anything
// Document would not have written. Its errors never quote the document.
func ParseModelCredential(s string) (ModelCredential, error) {
	var doc credentialDocument
	if err := decodeStrict(s, &doc); err != nil {
		return ModelCredential{}, fmt.Errorf("agentauth: a model credential's document: %w", err)
	}

	c := ModelCredential{Kind: doc.Kind}

	switch doc.Kind {
	case KindAPIKey:
		if doc.AccessKeyID != "" || doc.SecretAccessKey != "" || doc.SessionToken != "" ||
			doc.Region != "" || doc.Expiration != "" {
			return ModelCredential{}, errors.New("agentauth: an API key's document carries AWS fields")
		}

		c.APIKey = Secret(doc.APIKey)
	case KindBedrock:
		if doc.APIKey != "" {
			return ModelCredential{}, errors.New("agentauth: a Bedrock document carries an API key")
		}

		exp, err := time.Parse(time.RFC3339, doc.Expiration)
		if err != nil {
			return ModelCredential{}, errors.New("agentauth: a Bedrock credential's expiry is not a time")
		}

		c.Bedrock = BedrockCredential{
			Credentials: awssig.Credentials{AccessKeyID: doc.AccessKeyID, SecretAccessKey: doc.SecretAccessKey,
				SessionToken: doc.SessionToken},
			Region:     doc.Region,
			Expiration: exp,
		}
	}

	if err := c.Validate(); err != nil {
		return ModelCredential{}, err
	}

	return c, nil
}

func (b BedrockCredential) redacted() string {
	return "agentauth.BedrockCredential{" + b.Credentials.String() + ", region=" + strconv.Quote(b.Region) +
		", expires=" + b.Expiration.UTC().Format(time.RFC3339) + "}"
}

// String covers %v and %s.
func (b BedrockCredential) String() string { return b.redacted() }

// GoString covers %#v.
func (b BedrockCredential) GoString() string { return b.redacted() }

// Format catches every other verb.
func (b BedrockCredential) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, b.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the secret.
func (b BedrockCredential) MarshalJSON() ([]byte, error) { return json.Marshal(b.redacted()) }

// LogValue is the slog-safe rendering.
func (b BedrockCredential) LogValue() slog.Value { return slog.StringValue(b.redacted()) }

func (c ModelCredential) redacted() string {
	switch c.Kind {
	case KindAPIKey:
		return "agentauth.ModelCredential{api-key=" + c.APIKey.String() + "}"
	case KindBedrock:
		return "agentauth.ModelCredential{bedrock " + c.Bedrock.redacted() + "}"
	default:
		return "agentauth.ModelCredential{none}"
	}
}

// String covers %v and %s.
func (c ModelCredential) String() string { return c.redacted() }

// GoString covers %#v.
func (c ModelCredential) GoString() string { return c.redacted() }

// Format catches every other verb.
func (c ModelCredential) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, c.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the secret.
func (c ModelCredential) MarshalJSON() ([]byte, error) { return json.Marshal(c.redacted()) }

// LogValue is the slog-safe rendering.
func (c ModelCredential) LogValue() slog.Value { return slog.StringValue(c.redacted()) }
