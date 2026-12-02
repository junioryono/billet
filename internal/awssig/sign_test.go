package awssig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCredentialsNeverRenderTheirSecrets(t *testing.T) {
	t.Parallel()

	credentials := Credentials{
		AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret-access-key", SessionToken: "session-token",
	}
	jsonValue, err := json.Marshal(credentials)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("credentials", "aws", credentials)
	outputs := []string{
		credentials.String(), fmt.Sprintf("%+v", credentials), fmt.Sprintf("%#v", credentials),
		string(jsonValue), log.String(),
	}
	for _, output := range outputs {
		if strings.Contains(output, credentials.SecretAccessKey) ||
			strings.Contains(output, credentials.SessionToken) {
			t.Fatalf("credential rendering exposed a secret: %s", output)
		}
		if !strings.Contains(output, "REDACTED") {
			t.Fatalf("credential rendering did not make redaction explicit: %s", output)
		}
	}
}

// S3 CHECKS AN UNSIGNED PAYLOAD ONLY AGAINST WHAT TLS CARRIED, so it never goes without.
func TestAnUnsignedPayloadIsOnlySentOverHTTPS(t *testing.T) {
	t.Parallel()
	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	plain, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://bucket.example/key", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignStream(plain, creds, "us-west-2", "s3", time.Unix(1, 0)); err == nil {
		t.Fatal("an unsigned payload was signed for plain http")
	}
	if got := plain.Header.Get("Authorization"); got != "" {
		t.Fatalf("the refused request was signed anyway: %q", got)
	}

	secure, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://bucket.example/key", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignStream(secure, creds, "us-west-2", "s3", time.Unix(1, 0)); err != nil {
		t.Fatalf("SignStream: %v", err)
	}
	if got := secure.Header.Get("X-Amz-Content-Sha256"); got != UnsignedPayload {
		t.Fatalf("x-amz-content-sha256 = %q", got)
	}
}

// A BODY HASHED BY ITS WRITER IS SIGNED AS SIGN SIGNS IT HELD: the same digest header and
// the same signature, so S3 checks it the same; and a digest that is not one is refused
// before anything is signed.
func TestAHashedPayloadIsSignedAsTheBodyItself(t *testing.T) {
	t.Parallel()

	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	body := []byte("a sealed context version")
	at := time.Unix(1_800_000_000, 0)

	request := func() *http.Request {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://127.0.0.1:9000/bucket/key",
			bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		r.ContentLength = int64(len(body))

		return r
	}

	held := request()
	held.Header.Set("X-Amz-Content-Sha256", SHA256Hex(body))

	if err := Sign(held, body, creds, "us-west-2", "s3", at); err != nil {
		t.Fatalf("Sign: %v", err)
	}

	hashed := request()
	if err := SignHashed(hashed, SHA256Hex(body), creds, "us-west-2", "s3", at); err != nil {
		t.Fatalf("SignHashed: %v", err)
	}

	if held.Header.Get("Authorization") != hashed.Header.Get("Authorization") ||
		hashed.Header.Get("X-Amz-Content-Sha256") != SHA256Hex(body) {
		t.Errorf("a hashed payload's signature %q is not the held body's %q", hashed.Header.Get("Authorization"),
			held.Header.Get("Authorization"))
	}

	for _, digest := range []string{"", UnsignedPayload, strings.ToUpper(SHA256Hex(body)), SHA256Hex(body)[1:]} {
		r := request()
		if err := SignHashed(r, digest, creds, "us-west-2", "s3", at); err == nil ||
			r.Header.Get("Authorization") != "" {
			t.Errorf("a digest of %q was signed", digest)
		}
	}
}

// SignCanonical IS PRESIGN'S HMAC CHAIN OVER A CANONICAL REQUEST GIVEN WHOLE: the
// signature a presigned URL carries is SignCanonical's over the canonical request Presign
// built, so the two share one chain and differ only in what they sign.
func TestSignCanonicalIsTheSignersOwnChain(t *testing.T) {
	t.Parallel()

	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.amazonaws.com/object",
		http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	signed, err := Presign(req, creds, "us-west-2", "s3", time.Hour, now)
	if err != nil {
		t.Fatalf("Presign: %v", err)
	}

	query, err := CanonicalQuery(req.URL)
	if err != nil {
		t.Fatal(err)
	}

	canonical := strings.Join([]string{http.MethodGet, "/object", query, "host:example.amazonaws.com\n", "host",
		"UNSIGNED-PAYLOAD"}, "\n")

	got, err := SignCanonical(creds, "us-west-2", "s3", now, canonical)
	if err != nil {
		t.Fatalf("SignCanonical: %v", err)
	}

	if want := signed[strings.LastIndex(signed, "=")+1:]; got != want {
		t.Errorf("SignCanonical = %s, Presign signed %s", got, want)
	}

	if want := "20261202/us-west-2/s3/aws4_request"; Scope("us-west-2", "s3", now) != want {
		t.Errorf("Scope = %s, want %s", Scope("us-west-2", "s3", now), want)
	}

	for name, c := range map[string]Credentials{"no key id": {SecretAccessKey: "s"}, "no secret": {AccessKeyID: "a"}} {
		if _, err := SignCanonical(c, "us-west-2", "s3", now, canonical); !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%s: SignCanonical = %v, want ErrNoCredentials", name, err)
		}
	}
}
