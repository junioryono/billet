// Package awskms is billet's client for the three AWS KMS operations a sealing key
// held in KMS needs (#1024): GenerateDataKey, Encrypt and Decrypt, with a symmetric
// key, under an encryption context that binds each data key to where it belongs.
//
// THREE OPERATIONS AND NO OTHER. A deployment's role may be granted exactly these on
// one key (IAMActions), so nothing here describes, lists, enables or schedules a key:
// what a key is, billet proves by using it (GenerateDataKey, then Decrypt of what it
// answered), never by asking about it.
//
// THE PLAINTEXT IS A KEY. GenerateDataKey and Decrypt answer a data key's bytes, and
// Encrypt is asked to seal one: the bytes are held two pointers deep in Plaintext,
// which redacts itself, and an error from a call whose request or answer carried them
// says only AWS's code, never a message composed from either.
//
// THE ENCRYPTION CONTEXT IS NOT SECRET. AWS logs it in the clear in CloudTrail (read
// 2026-12-01, docs.aws.amazon.com/kms/latest/developerguide/encrypt_context.html), so
// a caller binds only names that are not secret, never a value.
//
// IT IS NOT REACHABLE FROM THE LEDGER'S WRITERS (depguard's `ledgerwriters`): a KMS
// call inside a ledger transaction would hold the single writer slot across a network
// round trip, which is why a data key is wrapped before the transaction that records
// it begins (#1058).
package awskms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsjson"
	"github.com/junioryono/billet/internal/config"
)

const (
	service      = "kms"
	targetPrefix = "TrentService."

	// DataKeyLen is the length of every data key billet asks KMS for: AES-256.
	DataKeyLen = 32
)

// IAMActions is every KMS action billet calls, and so the whole of the grant a key
// held in KMS needs; the IAM billet renders for it (awspolicy's Sealing) is built from
// this list.
func IAMActions() []string { return []string{"kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey"} }

var (
	// ErrWrongCiphertext means KMS refused a ciphertext as not one the key sealed
	// under this encryption context (InvalidCiphertextException), or the key named as
	// not the one that sealed it (IncorrectKeyException): a proved no.
	ErrWrongCiphertext = errors.New("awskms: the ciphertext is not one this key sealed for this place")
	// ErrKeyUnusable means KMS refused because of the key itself: disabled, pending
	// deletion or otherwise in a state the operation does not allow, not found, or not
	// a key for encryption.
	ErrKeyUnusable = errors.New("awskms: the key cannot be used")
)

// Client calls KMS in one region.
//
//nolint:recvcheck // The redaction methods take a value receiver for the reason awsjson.Client's do; every other method needs the pointer.
type Client struct {
	api      *awsjson.Client
	endpoint string
	region   string
}

// New builds a client for one region.
//
// THE ENDPOINT IS DERIVED AND NOT CONFIGURABLE, for awsssm's reason: an override
// would be a way to send a deployment's data keys to a host of somebody's choosing.
//
// A REDIRECT IS REFUSED, never followed: a 307 replays the request's body, and
// Encrypt's carries a data key. KMS does not redirect, so one is not KMS answering.
func New(region string, creds awscreds.Source) *Client {
	api := awsjson.New("awskms", region, creds)
	api.HTTPClient().CheckRedirect = func(*http.Request, []*http.Request) error {
		// THE BARE SENTINEL: where it pointed is the answer's, and is never said.
		return awsjson.ErrRedirected
	}

	return &Client{api: api, endpoint: awsjson.EndpointFor(service, region), region: region}
}

// String covers %v and %s; the client holds a credential source in an unexported
// field, which a rendering would otherwise walk into.
func (c Client) String() string { return "awskms.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// MarshalJSON keeps a client out of anything that serializes it structurally.
func (c Client) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

// LogValue is the slog-safe rendering.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// RegionOf is the region a key's ARN names, which is the region its client calls.
// Only a key ARN is accepted, never an alias or a bare id: the ARN is what the ledger
// records and what the role's grant names.
func RegionOf(keyARN string) (string, error) {
	if !ValidKeyARN(keyARN) {
		return "", fmt.Errorf("awskms: %q is not a KMS key ARN (arn:<partition>:kms:<region>:<account>:key/<id>)",
			keyARN)
	}

	return strings.SplitN(keyARN, ":", 6)[3], nil
}

// ValidKeyARN reports whether keyARN is one KMS key's literal ARN
// (config.ValidKMSKeyARN, the one rule the ledger, this client and the IAM billet
// renders hold a key ARN to).
func ValidKeyARN(keyARN string) bool { return config.ValidKMSKeyARN(keyARN) }

// withoutAnswer reduces an error that is not an API refusal to fixed words where
// whatever answered could have written any of it: a redirect's target, a transport
// error quoting a header, an answer that did not decode. Cancellation and an elapsed
// deadline keep their sentinels; an error billet composed itself (no credential
// source, a signature it could not build) is kept whole.
func withoutAnswer(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("awskms: the request was cancelled: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("awskms: the request ran out of time: %w", context.DeadlineExceeded)
	case errors.Is(err, awsjson.ErrRedirected):
		return fmt.Errorf("awskms: the endpoint answered with a redirect, which is refused: %w",
			awsjson.ErrRedirected)
	case errors.Is(err, awsjson.ErrUndecodable):
		return fmt.Errorf("awskms: the answer could not be decoded: %w", awsjson.ErrUndecodable)
	case errors.Is(err, awsjson.ErrUnreadAnswer):
		return fmt.Errorf("awskms: the answer could not be read: %w", awsjson.ErrUnreadAnswer)
	case inTransport(err):
		return errors.New("awskms: the request failed before KMS answered")
	default:
		return err
	}
}

// credentialFailure is a failure to resolve credentials in fixed words, keeping only
// cancellation and an elapsed deadline: what the credential source said is its own, and
// nothing of it (a message, a code, a sentinel it wrapped) is read as KMS's.
func credentialFailure(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w", awsjson.ErrCredentials, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", awsjson.ErrCredentials, context.DeadlineExceeded)
	default:
		return fmt.Errorf("%w; check this host's AWS credentials (its environment or instance profile)",
			awsjson.ErrCredentials)
	}
}

// inTransport reports whether err is the HTTP client's: a request that failed before
// any answer, or an answer it could not follow.
func inTransport(err error) bool {
	u, ok := errors.AsType[*url.Error](err)

	return ok && u != nil
}

// knownCodes are the error codes KMS documents for these operations, and the common
// ones every AWS API answers; another code is said as unrecognized, never quoted,
// because whatever answered chose it.
var knownCodes = map[string]bool{
	"InvalidCiphertextException": true, "IncorrectKeyException": true, "DisabledException": true,
	"KMSInvalidStateException": true, "NotFoundException": true, "InvalidKeyUsageException": true,
	"KeyUnavailableException": true, "KMSInternalException": true, "DependencyTimeoutException": true,
	"InvalidGrantTokenException": true, "DryRunOperationException": true, "AccessDeniedException": true,
	"ThrottlingException": true, "ValidationException": true, "UnrecognizedClientException": true,
	"ExpiredTokenException": true, "IncompleteSignature": true, "InvalidSignatureException": true,
	"LimitExceededException": true, "RequestLimitExceeded": true, "ServiceUnavailableException": true,
	"InternalFailure": true,
}

// Plaintext is a data key's bytes as KMS answered them. It redacts itself on every
// rendering path, and its bytes are two pointers deep, so a rendering with its
// methods turned off shows an address (as sealing.Key's are, and for its reason).
type Plaintext struct{ p **[]byte }

// NewPlaintext holds a copy of b, a data key a caller asks KMS to seal.
func NewPlaintext(b []byte) Plaintext { return newPlaintext(b) }

func newPlaintext(b []byte) Plaintext {
	c := slices.Clone(b)
	p := &c

	return Plaintext{p: &p}
}

// Reveal is a copy of the bytes.
func (p Plaintext) Reveal() []byte {
	if p.p == nil || *p.p == nil {
		return nil
	}

	return slices.Clone(**p.p)
}

// Len is the number of bytes, which is not secret.
func (p Plaintext) Len() int {
	if p.p == nil || *p.p == nil {
		return 0
	}

	return len(**p.p)
}

const redactedPlaintext = "[redacted data key]"

// String covers %v and %s.
func (Plaintext) String() string { return redactedPlaintext }

// GoString covers %#v.
func (Plaintext) GoString() string { return redactedPlaintext }

// Format covers every other verb.
func (Plaintext) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedPlaintext)
}

// MarshalJSON renders the redaction.
func (Plaintext) MarshalJSON() ([]byte, error) { return json.Marshal(redactedPlaintext) }

// MarshalText renders the redaction.
func (Plaintext) MarshalText() ([]byte, error) { return []byte(redactedPlaintext), nil }

// LogValue is the slog-safe rendering.
func (Plaintext) LogValue() slog.Value { return slog.StringValue(redactedPlaintext) }

// GenerateDataKey asks KMS for a new AES-256 data key under keyARN, bound to
// encryptionContext, and answers its plaintext and the ciphertext KMS will open again.
func (c *Client) GenerateDataKey(ctx context.Context, keyARN string, encryptionContext map[string]string) (
	Plaintext, []byte, error,
) {
	var out struct {
		CiphertextBlob []byte `json:"CiphertextBlob"`
		Plaintext      []byte `json:"Plaintext"`
		KeyID          string `json:"KeyId"`
	}

	in := map[string]any{"KeyId": keyARN, "KeySpec": "AES_256", "EncryptionContext": encryptionContext}

	if err := c.call(ctx, "GenerateDataKey", keyARN, in, &out); err != nil {
		return Plaintext{}, nil, err
	}

	plaintext := newPlaintext(out.Plaintext)
	clear(out.Plaintext)

	if plaintext.Len() != DataKeyLen || len(out.CiphertextBlob) == 0 {
		return Plaintext{}, nil, fmt.Errorf("awskms: GenerateDataKey answered a %d-byte key and a %d-byte "+
			"ciphertext, not a %d-byte key and its ciphertext", plaintext.Len(), len(out.CiphertextBlob), DataKeyLen)
	}

	if out.KeyID != keyARN {
		return Plaintext{}, nil, fmt.Errorf("awskms: GenerateDataKey answered for another key than %s", keyARN)
	}

	return plaintext, out.CiphertextBlob, nil
}

// Encrypt seals plaintext under keyARN, bound to encryptionContext.
func (c *Client) Encrypt(ctx context.Context, keyARN string, plaintext Plaintext,
	encryptionContext map[string]string,
) ([]byte, error) {
	var out struct {
		CiphertextBlob []byte `json:"CiphertextBlob"`
		KeyID          string `json:"KeyId"`
	}

	body := plaintext.Reveal()
	defer clear(body)

	in := map[string]any{"KeyId": keyARN, "Plaintext": body, "EncryptionContext": encryptionContext}

	if err := c.call(ctx, "Encrypt", keyARN, in, &out); err != nil {
		return nil, err
	}

	if len(out.CiphertextBlob) == 0 {
		return nil, errors.New("awskms: Encrypt answered no ciphertext")
	}

	if out.KeyID != keyARN {
		return nil, fmt.Errorf("awskms: Encrypt answered for another key than %s", keyARN)
	}

	return out.CiphertextBlob, nil
}

// Decrypt opens ciphertext sealed under keyARN for encryptionContext. keyARN is
// always named, so a ciphertext another key sealed is refused (IncorrectKeyException)
// rather than opened by whichever key it names.
func (c *Client) Decrypt(ctx context.Context, keyARN string, ciphertext []byte,
	encryptionContext map[string]string,
) (Plaintext, error) {
	var out struct {
		Plaintext []byte `json:"Plaintext"`
		KeyID     string `json:"KeyId"`
	}

	in := map[string]any{"KeyId": keyARN, "CiphertextBlob": ciphertext, "EncryptionContext": encryptionContext}

	if err := c.call(ctx, "Decrypt", keyARN, in, &out); err != nil {
		return Plaintext{}, err
	}

	plaintext := newPlaintext(out.Plaintext)
	clear(out.Plaintext)

	if out.KeyID != keyARN {
		return Plaintext{}, fmt.Errorf("awskms: Decrypt answered for another key than %s", keyARN)
	}

	return plaintext, nil
}

// call invokes one action and reduces its error to what is safe to say and what it
// means: a proved no (ErrWrongCiphertext), the key's own refusal (ErrKeyUnusable), or
// anything else, which says nothing about the ciphertext or the key and is never read
// as either (a denial, a throttle, a timeout, a 5xx).
func (c *Client) call(ctx context.Context, action, keyARN string, in, out any) error {
	err := c.api.Invoke(ctx, c.endpoint, service, targetPrefix+action, action, in, out, awsjson.Retryable)
	if err == nil {
		return nil
	}

	// NOTHING WAS SENT: the credential source failed, and nothing it said is a KMS
	// answer, a refusal code least of all.
	if errors.Is(err, awsjson.ErrCredentials) {
		return fmt.Errorf("awskms: %s under %s: %w", action, keyARN, credentialFailure(err))
	}

	cause := redactedCause(err)

	code, _ := awsjson.CodeOf(err)
	switch code {
	case "InvalidCiphertextException", "IncorrectKeyException":
		return fmt.Errorf("%w: %s under %s: %w", ErrWrongCiphertext, action, keyARN, cause)
	case "DisabledException", "KMSInvalidStateException", "NotFoundException", "InvalidKeyUsageException":
		return fmt.Errorf("%w: %s under %s: %w", ErrKeyUnusable, action, keyARN, cause)
	default:
		return fmt.Errorf("awskms: %s under %s: %w", action, keyARN, cause)
	}
}

// redactedCause reduces an error from a call whose request or answer carried a data
// key to the parts that cannot have come from either: AWS's code, when it is one KMS
// is known to send, and the status.
func redactedCause(err error) error {
	code, ok := awsjson.CodeOf(err)
	if !ok {
		return withoutAnswer(err)
	}

	status, _ := awsjson.StatusOf(err)

	if !knownCodes[code] {
		return &awsjson.APIError{Service: "awskms", Message: "an error code KMS is not known to send", Status: status}
	}

	return &awsjson.APIError{Service: "awskms", Code: code, Status: status}
}
