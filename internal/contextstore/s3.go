package contextstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awsjson"
	"github.com/junioryono/billet/internal/awss3"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
)

// The S3 actions the store performs, kept beside the code that performs them, which
// internal/awspolicy assembles into the control plane's policy.
//
// A DELETE IS GRANTED HERE, unlike the archive store's: a context's deletion and a
// superseded version's removal are this store's own housekeeping. What protects a
// deleted context is its shredded data key, which no grant here reaches.
const (
	IAMS3GetObject    = "s3:GetObject"
	IAMS3PutObject    = "s3:PutObject"
	IAMS3DeleteObject = "s3:DeleteObject"
)

// ObjectIAMActions are the per-object permissions the store needs, scoped by the
// policy to the deployment's prefix.
func ObjectIAMActions() []string { return []string{IAMS3GetObject, IAMS3PutObject, IAMS3DeleteObject} }

// KMSCryptoIAMActions are what a bucket encrypted under a customer-managed key needs,
// through S3 alone.
func KMSCryptoIAMActions() []string {
	return []string{"kms:DescribeKey", "kms:GenerateDataKey", "kms:Decrypt"}
}

// The bounds of one call. A put and a delete are bounded whole; a get's body is read as
// its caller streams it, within the caller's own deadline, and only its answer's start
// is bounded here.
const (
	putTimeout    = 10 * time.Minute
	deleteTimeout = time.Minute
	headerTimeout = time.Minute
)

// S3 is a store in an S3 bucket, or an S3-compatible store's.
//
// IT REDACTS ITSELF ON EVERY RENDERING PATH, on a value receiver, because it holds a
// credential source.
type S3 struct {
	cfg   config.ObjectStoreS3
	creds awscreds.Source
	http  *http.Client
	// base is the bucket's address with a trailing slash: virtual-host style against
	// AWS, path style against a configured endpoint.
	base string
	now  func() time.Time
}

// String renders the destination and never the credential.
func (s S3) String() string {
	return "contextstore.S3{bucket=" + s.cfg.Bucket + ", region=" + s.cfg.Region + ", prefix=" + s.cfg.Prefix + "}"
}

// GoString covers %#v.
func (s S3) GoString() string { return s.String() }

// Identity is the bucket, where it is reached and its prefix, which a version records it
// was kept in.
func (s S3) Identity() string {
	// THE ENDPOINT AS ITS REQUESTS NAME IT, so one written with a trailing slash is the same
	// store.
	where := s.cfg.Region
	if s.cfg.Endpoint != "" {
		where = strings.TrimSuffix(s.cfg.Endpoint, "/")
	}

	return "s3:" + where + "/" + s.cfg.Bucket + "/" + s.cfg.Prefix
}

// Format covers every other verb.
func (s S3) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, s.String()); err != nil {
		return
	}
}

// MarshalJSON keeps structural serializers away from the credential source.
func (s S3) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// LogValue is the slog rendering.
func (s S3) LogValue() slog.Value { return slog.StringValue(s.String()) }

// NewS3 is the store in cfg's bucket, its requests signed with creds. It checks its
// configuration again, as every exported store constructor does.
func NewS3(cfg config.ObjectStoreS3, creds awscreds.Source) (*S3, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = config.DefaultBrowserContextsPrefix
	}

	if err := errors.Join(config.CheckObjectStoreS3("contextstore", cfg)...); err != nil {
		return nil, err
	}

	if creds == nil || typedNil(creds) {
		return nil, errors.New("contextstore: a bucket needs an AWS credential source")
	}

	base := "https://" + cfg.Bucket + ".s3." + cfg.Region + "." + awsjson.DNSSuffixFor(cfg.Region) + "/"
	if cfg.Endpoint != "" {
		base = strings.TrimSuffix(cfg.Endpoint, "/") + "/" + cfg.Bucket + "/"
	}

	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("contextstore: the default transport is not an *http.Transport")
	}

	transport = transport.Clone()
	transport.ResponseHeaderTimeout = headerTimeout

	return &S3{
		cfg: cfg, creds: creds, base: base, now: time.Now,
		http: &http.Client{
			Transport: transport,
			// A REDIRECT IS NOT FOLLOWED: the signature covers the host, and S3's
			// wrong-region answer is a redirect, reported rather than chased.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// typedNil catches a typed nil, which satisfies the interface and panics on use.
func typedNil(v any) bool {
	value := reflect.ValueOf(v)

	switch value.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan,
		reflect.UnsafePointer:
		return value.IsNil()
	default:
		return false
	}
}

// object is key's name in the bucket, below the configured prefix.
func (s S3) object(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}

	return s.cfg.Prefix + "/" + key, nil
}

// Put writes body at key once (If-None-Match), signed with its digest so S3 checks
// the bytes it received against the signature.
func (s S3) Put(ctx context.Context, key string, body *os.File, size int64, sha256hex string) error {
	name, err := s.object(key)
	if err != nil {
		return err
	}

	if size <= 0 || size > MaxObject {
		return fmt.Errorf("contextstore: an object of %d bytes is outside 1 to %d", size, MaxObject)
	}

	ctx, cancel := context.WithTimeout(ctx, putTimeout)
	defer cancel()

	headers := http.Header{}
	headers.Set("If-None-Match", "*")

	if s.cfg.KMSKeyID != "" {
		headers.Set("X-Amz-Server-Side-Encryption", "aws:kms")
		headers.Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", s.cfg.KMSKeyID)
	} else {
		headers.Set("X-Amz-Server-Side-Encryption", "AES256")
	}

	response, err := s.request(ctx, http.MethodPut, name, io.NewSectionReader(body, 0, size), size, sha256hex,
		headers)
	if err != nil {
		return err
	}

	defer func() { _ = response.Body.Close() }()

	switch {
	// ONLY A FAILED PRECONDITION IS AN OBJECT THERE: a 409 is a conflicting write still in
	// flight, which can leave the key absent, and is asked again.
	case response.StatusCode == http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %s", ErrObjectExists, key)
	case response.StatusCode != http.StatusOK:
		return s.refusalError("PUT", key, awss3.ReadRefusal(response), response)
	}

	return nil
}

// Get opens key's object, its body read as the caller reads it.
func (s S3) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	name, err := s.object(key)
	if err != nil {
		return nil, 0, err
	}

	response, err := s.request(ctx, http.MethodGet, name, nil, 0, awssig.SHA256Hex(nil), nil)
	if err != nil {
		return nil, 0, err
	}

	if response.StatusCode != http.StatusOK {
		defer func() { _ = response.Body.Close() }()

		// ONLY NoSuchKey IS ABSENCE: a 404 for a bucket that is not there is the
		// configuration's fault, never a version that is gone.
		refusal := awss3.ReadRefusal(response)
		if refusal.Absent() {
			return nil, 0, fmt.Errorf("%w: %s", ErrNoSuchObject, key)
		}

		return nil, 0, s.refusalError("GET", key, refusal, response)
	}

	size, err := strconv.ParseInt(response.Header.Get("Content-Length"), 10, 64)

	switch {
	case err != nil:
		_ = response.Body.Close()

		return nil, 0, fmt.Errorf("contextstore: %s answered no length billet can read", key)
	case size <= 0 || size > MaxObject:
		_ = response.Body.Close()

		return nil, 0, fmt.Errorf("%w: %s is %d bytes", ErrNotAVersion, key, size)
	}

	return &bounded{r: io.LimitReader(response.Body, size), c: response.Body}, size, nil
}

// bounded reads no more than its object's length.
type bounded struct {
	r io.Reader
	c io.Closer
}

func (b *bounded) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *bounded) Close() error               { return b.c.Close() }

// Delete removes key's object. S3 answers a delete of an absent key as it answers one
// it removed, so either is proof the key holds nothing now; on a versioned bucket the
// older versions stay, which the shredded data key leaves unopenable.
func (s S3) Delete(ctx context.Context, key string) error {
	name, err := s.object(key)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	response, err := s.request(ctx, http.MethodDelete, name, nil, 0, awssig.SHA256Hex(nil), nil)
	if err != nil {
		return err
	}

	defer func() { _ = response.Body.Close() }()

	// ONLY S3'S OWN ANSWERS ARE PROOF: 204, which it gives a key it removed and one that held
	// nothing alike, or NoSuchKey. Anything else, an unexplained 200 included, is not. Read from
	// DeleteObject's API reference on 2026-12-01 ("If the action is successful, the service
	// sends back an HTTP 204 response"), not measured against a real bucket; an S3-compatible
	// endpoint answering 200 is refused until one is measured.
	if response.StatusCode == http.StatusNoContent {
		return nil
	}

	refusal := awss3.ReadRefusal(response)
	if refusal.Absent() {
		return nil
	}

	return s.refusalError("DELETE", key, refusal, response)
}

// refusalError names the cause when the answer carries one: the bucket's real region,
// or a bucket that does not exist, before anything else.
func (s S3) refusalError(op, key string, refusal *awss3.Refusal, response *http.Response) error {
	if hint := awss3.RegionHint(response); hint != "" && hint != s.cfg.Region {
		return fmt.Errorf("contextstore: %s %s returned %w; the bucket's region is %q and the store says %s", op,
			key, refusal, hint, s.cfg.Region)
	}

	if refusal.Code == awss3.CodeNoSuchBucket {
		return fmt.Errorf("contextstore: %s %s returned %w: bucket %q does not exist, which is the "+
			"configuration naming a bucket that is not there, not a version that is missing", op, key, refusal,
			s.cfg.Bucket)
	}

	return fmt.Errorf("contextstore: %s %s returned %w", op, key, refusal)
}

// request signs and sends one call. The endpoint was refused a userinfo section, a
// query and a fragment by the configuration's check, so the transport's error, which
// names the URL, carries no credential.
func (s S3) request(ctx context.Context, method, name string, body io.Reader, size int64, digest string,
	headers http.Header,
) (*http.Response, error) {
	base, err := url.Parse(s.base)
	if err != nil {
		return nil, errors.New("contextstore: the store does not resolve to a url billet can dial")
	}

	base.Path = strings.TrimSuffix(base.Path, "/") + "/" + name

	if body == nil {
		body = http.NoBody
	}

	req, err := http.NewRequestWithContext(ctx, method, base.String(), body)
	if err != nil {
		return nil, fmt.Errorf("contextstore: build the %s request: %w", method, err)
	}

	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}

	req.ContentLength = size

	credentials, err := s.creds.Credentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("contextstore: resolve AWS credentials: %w", err)
	}

	if err := awssig.SignHashed(req, digest, credentials, s.cfg.Region, "s3", s.now()); err != nil {
		return nil, err
	}

	response, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contextstore: call the store: %w", err)
	}

	return response, nil
}
