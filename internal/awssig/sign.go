// Package awssig signs AWS Signature Version 4 requests without an SDK dependency.
package awssig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	algorithm     = "AWS4-HMAC-SHA256"
	terminator    = "aws4_request"
	amzDateFormat = "20060102T150405Z"
	amzDayFormat  = "20060102"
)

// ErrNoCredentials means a request cannot be signed because a key pair is absent.
var ErrNoCredentials = errors.New("aws: no credentials")

// Credentials are the material SigV4 needs. Every rendering path redacts secrets.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// String renders only the diagnostic key identifier.
func (c Credentials) String() string { return c.redacted() }

// GoString covers %#v.
func (c Credentials) GoString() string { return c.redacted() }

// Format catches every fmt verb.
func (c Credentials) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, c.redacted()); err != nil {
		return
	}
}

// MarshalJSON prevents structural serializers from exposing the secret fields.
func (c Credentials) MarshalJSON() ([]byte, error) { return json.Marshal(c.redacted()) }

// LogValue is the slog-safe rendering.
func (c Credentials) LogValue() slog.Value { return slog.StringValue(c.redacted()) }

func (c Credentials) redacted() string {
	if c.AccessKeyID == "" {
		return "awssig.Credentials{none}"
	}

	return "awssig.Credentials{key=" + c.AccessKeyID + ", secret=REDACTED}"
}

// Sign adds SigV4 headers for one AWS service and region.
//
// Its output is exercised by the EC2 package's vector generated with AWS's own
// signer. Keeping services on this one implementation prevents a second reading
// of the signing specification from becoming a second security boundary.
func Sign(
	req *http.Request,
	body []byte,
	creds Credentials,
	region, service string,
	now time.Time,
) error {
	return sign(req, SHA256Hex(body), creds, region, service, now)
}

// UnsignedPayload is what x-amz-content-sha256 says for a body S3 is not asked to
// check against the signature.
const UnsignedPayload = "UNSIGNED-PAYLOAD"

// SignStream signs a request whose body is read as it is sent, so its digest
// cannot be known first: a body too large to hold, carried over TLS, which is what
// S3 allows UNSIGNED-PAYLOAD for. The caller sets req.ContentLength first, because
// the signature covers it.
func SignStream(
	req *http.Request,
	creds Credentials,
	region, service string,
	now time.Time,
) error {
	if req.URL == nil || req.URL.Scheme != "https" {
		return errors.New("aws: an unsigned payload is only sent over https")
	}
	req.Header.Set("X-Amz-Content-Sha256", UnsignedPayload)

	return sign(req, UnsignedPayload, creds, region, service, now)
}

// SignHashed signs a request whose body is read as it is sent and whose SHA-256 the
// caller already knows (a file it wrote and hashed), so the far side checks the body
// against the signature as Sign's would, without the body held in memory. The caller
// sets req.ContentLength first, because the signature covers it.
func SignHashed(
	req *http.Request,
	payloadSHA256 string,
	creds Credentials,
	region, service string,
	now time.Time,
) error {
	if len(payloadSHA256) != 64 || strings.Trim(payloadSHA256, "0123456789abcdef") != "" {
		return errors.New("aws: a payload's digest is 64 lowercase hexadecimal digits")
	}

	req.Header.Set("X-Amz-Content-Sha256", payloadSHA256)

	return sign(req, payloadSHA256, creds, region, service, now)
}

func sign(
	req *http.Request,
	payloadHash string,
	creds Credentials,
	region, service string,
	now time.Time,
) error {
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return ErrNoCredentials
	}
	if req.URL == nil {
		return errors.New("aws: cannot sign a request with no url")
	}
	if strings.TrimSpace(region) == "" || strings.TrimSpace(service) == "" {
		return errors.New("aws: signing needs a region and service")
	}

	now = now.UTC()
	amzDate := now.Format(amzDateFormat)
	day := now.Format(amzDayFormat)
	req.Header.Set("X-Amz-Date", amzDate)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	canonicalHeaders, signedHeaders := canonicalizeHeaders(req.Header, host, req.ContentLength)
	query, err := CanonicalQuery(req.URL)
	if err != nil {
		return err
	}
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		query,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := strings.Join([]string{day, region, service, terminator}, "/")
	stringToSign := strings.Join([]string{
		algorithm,
		amzDate,
		scope,
		SHA256Hex([]byte(canonicalRequest)),
	}, "\n")
	signature := hex.EncodeToString(hmacSHA256(
		signingKeyFor(creds.SecretAccessKey, day, region, service), stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm, creds.AccessKeyID, scope, signedHeaders, signature))

	return nil
}

// Presign puts the whole signature in the query string, so a URL alone is the
// credential.
//
// A DIFFERENT SIGNATURE FROM Sign, NOT A REARRANGEMENT OF ONE. The six X-Amz-*
// parameters are part of the canonical request rather than headers, the payload
// hash is the literal UNSIGNED-PAYLOAD rather than a digest, and only Host is
// signed -- a presigned URL is fetched by something billet does not control and
// cannot make send a particular header.
//
// EXPIRY IS THE ONLY THING BOUNDING IT. Anyone holding the URL can fetch the
// object until it lapses, so callers pass the shortest window that covers the
// fetch and stage nothing behind one that a longer secret would protect.
func Presign(
	req *http.Request,
	creds Credentials,
	region, service string,
	expires time.Duration,
	now time.Time,
) (string, error) {
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return "", ErrNoCredentials
	}

	if req == nil || req.URL == nil {
		return "", errors.New("aws: cannot presign a request with no url")
	}

	if strings.TrimSpace(region) == "" || strings.TrimSpace(service) == "" {
		return "", errors.New("aws: presigning needs a region and service")
	}

	if expires <= 0 || expires > 7*24*time.Hour {
		return "", fmt.Errorf("aws: %s is not a presign lifetime; it must be positive and "+
			"no more than the seven days SigV4 allows", expires)
	}

	now = now.UTC()
	day := now.Format(amzDayFormat)
	scope := strings.Join([]string{day, region, service, terminator}, "/")

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	q := req.URL.Query()
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", creds.AccessKeyID+"/"+scope)
	q.Set("X-Amz-Date", now.Format(amzDateFormat))
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")

	// THE TOKEN IS SIGNED, NOT APPENDED AFTERWARDS. A session credential whose
	// token is added after signing produces a URL AWS rejects, and the rejection
	// names the signature rather than the token.
	if creds.SessionToken != "" {
		q.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	req.URL.RawQuery = q.Encode()

	query, err := CanonicalQuery(req.URL)
	if err != nil {
		return "", err
	}

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		query,
		"host:" + host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")

	stringToSign := strings.Join([]string{
		algorithm,
		now.Format(amzDateFormat),
		scope,
		SHA256Hex([]byte(canonicalRequest)),
	}, "\n")

	signature := hex.EncodeToString(hmacSHA256(
		signingKeyFor(creds.SecretAccessKey, day, region, service), stringToSign))

	return req.URL.String() + "&X-Amz-Signature=" + signature, nil
}

// Scope is the credential scope SigV4 signs under at now: day, region, service and the
// terminator, joined by "/".
func Scope(region, service string, now time.Time) string {
	return strings.Join([]string{now.UTC().Format(amzDayFormat), region, service, terminator}, "/")
}

// SignCanonical is the hex signature of a canonical request its caller built: the string
// to sign over it at now, under creds' secret and the scope for region and service. For a
// protocol whose canonical request is not an HTTP request's (EFS's IAM mount), so its
// signature is still this package's one HMAC chain.
func SignCanonical(creds Credentials, region, service string, now time.Time, canonicalRequest string) (string,
	error,
) {
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return "", ErrNoCredentials
	}

	if strings.TrimSpace(region) == "" || strings.TrimSpace(service) == "" {
		return "", errors.New("aws: signing needs a region and service")
	}

	now = now.UTC()

	stringToSign := strings.Join([]string{
		algorithm,
		now.Format(amzDateFormat),
		Scope(region, service, now),
		SHA256Hex([]byte(canonicalRequest)),
	}, "\n")

	return hex.EncodeToString(hmacSHA256(
		signingKeyFor(creds.SecretAccessKey, now.Format(amzDayFormat), region, service), stringToSign)), nil
}

func signingKeyFor(secret, day, region, service string) []byte {
	key := hmacSHA256([]byte("AWS4"+secret), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)

	return hmacSHA256(key, terminator)
}

var unsignedHeaders = map[string]struct{}{
	"authorization":     {},
	"user-agent":        {},
	"x-amzn-trace-id":   {},
	"expect":            {},
	"transfer-encoding": {},
}

func canonicalizeHeaders(h http.Header, host string, contentLength int64) (string, string) {
	values := map[string]string{"host": host}
	if contentLength > 0 {
		values["content-length"] = strconv.FormatInt(contentLength, 10)
	}
	for name, vs := range h {
		lower := strings.ToLower(name)
		if _, skip := unsignedHeaders[lower]; skip {
			continue
		}
		if lower == "host" || lower == "content-length" {
			continue
		}
		trimmed := make([]string, 0, len(vs))
		for _, value := range vs {
			trimmed = append(trimmed, collapseSpace(value))
		}
		values[lower] = strings.Join(trimmed, ",")
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(values[name])
		b.WriteByte('\n')
	}

	return b.String(), strings.Join(names, ";")
}

func canonicalURI(u *url.URL) string {
	if u.EscapedPath() == "" {
		return "/"
	}

	return u.EscapedPath()
}

// CanonicalQuery renders a query exactly as AWS's signer does.
func CanonicalQuery(u *url.URL) (string, error) {
	if u.RawQuery == "" {
		return "", nil
	}

	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", fmt.Errorf("aws: refusing to sign a query that cannot be read faithfully: %w", err)
	}
	for _, vs := range values {
		slices.Sort(vs)
	}

	return strings.ReplaceAll(values.Encode(), "+", "%20"), nil
}

func collapseSpace(value string) string { return strings.Join(strings.Fields(value), " ") }

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))

	return mac.Sum(nil)
}

// SHA256Hex returns the lowercase payload digest SigV4 uses.
func SHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)

	return hex.EncodeToString(sum[:])
}
