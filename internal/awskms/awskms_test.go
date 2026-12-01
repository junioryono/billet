package awskms

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awsjson"
	"github.com/junioryono/billet/internal/awssig"
)

const (
	theSecret = "SECRET-ACCESS-KEY-DO-NOT-LEAK"
	theToken  = "SESSION-TOKEN-DO-NOT-LEAK"
	theKey    = "arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"
)

// theDataKey is a data key's bytes no rendering may show.
var theDataKey = bytes.Repeat([]byte{0xd7}, DataKeyLen)

type storedCreds struct{ secret, token string }

func (c storedCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: c.secret, SessionToken: c.token}, nil
}

// fakeKMS records what it was asked and answers what the test told it to.
type fakeKMS struct {
	t *testing.T

	targets []string
	bodies  []map[string]any

	status int
	reply  string
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read the request body: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		f.t.Errorf("the request body is not JSON: %v", err)
	}

	f.targets = append(f.targets, r.Header.Get("X-Amz-Target"))
	f.bodies = append(f.bodies, decoded)

	status := f.status
	if status == 0 {
		status = http.StatusOK
	}

	w.WriteHeader(status)

	if _, err := io.WriteString(w, f.reply); err != nil {
		f.t.Errorf("write the reply: %v", err)
	}
}

func newFake(t *testing.T) (*fakeKMS, *Client) {
	t.Helper()

	f := &fakeKMS{t: t}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := New("us-west-2", storedCreds{secret: theSecret, token: theToken})
	c.endpoint = srv.URL + "/"

	return f, c
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

var binding = map[string]string{"billet": "sealed-dek/1", "owner": "repository:7777"}

// EACH CALL NAMES THE KEY AND BINDS THE CONTEXT, and answers what KMS answered.
func TestEachCallNamesTheKeyAndBindsTheContext(t *testing.T) {
	t.Parallel()

	f, c := newFake(t)
	blob := []byte("the-ciphertext")

	f.reply = fmt.Sprintf(`{"CiphertextBlob":%q,"Plaintext":%q,"KeyId":%q}`, b64(blob), b64(theDataKey), theKey)

	plaintext, got, err := c.GenerateDataKey(t.Context(), theKey, binding)
	if err != nil || !bytes.Equal(plaintext.Reveal(), theDataKey) || !bytes.Equal(got, blob) {
		t.Fatalf("GenerateDataKey = %d bytes, %q, %v", plaintext.Len(), got, err)
	}

	f.reply = fmt.Sprintf(`{"CiphertextBlob":%q,"KeyId":%q}`, b64(blob), theKey)

	if got, err := c.Encrypt(t.Context(), theKey, plaintext, binding); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("Encrypt = %q, %v", got, err)
	}

	f.reply = fmt.Sprintf(`{"Plaintext":%q,"KeyId":%q}`, b64(theDataKey), theKey)

	opened, err := c.Decrypt(t.Context(), theKey, blob, binding)
	if err != nil || !bytes.Equal(opened.Reveal(), theDataKey) {
		t.Fatalf("Decrypt = %d bytes, %v", opened.Len(), err)
	}

	wantTargets := []string{"TrentService.GenerateDataKey", "TrentService.Encrypt", "TrentService.Decrypt"}
	if strings.Join(f.targets, ",") != strings.Join(wantTargets, ",") {
		t.Errorf("targets %v, want %v", f.targets, wantTargets)
	}

	for i, body := range f.bodies {
		if body["KeyId"] != theKey {
			t.Errorf("%s named key %v, want %s", wantTargets[i], body["KeyId"], theKey)
		}

		ec, ok := body["EncryptionContext"].(map[string]any)
		if !ok || ec["owner"] != "repository:7777" || ec["billet"] != "sealed-dek/1" || len(ec) != len(binding) {
			t.Errorf("%s bound %v, want %v", wantTargets[i], ec, binding)
		}
	}

	if f.bodies[0]["KeySpec"] != "AES_256" {
		t.Errorf("GenerateDataKey asked for %v, want AES_256", f.bodies[0]["KeySpec"])
	}

	if f.bodies[1]["Plaintext"] != b64(theDataKey) || f.bodies[2]["CiphertextBlob"] != b64(blob) {
		t.Errorf("Encrypt sent %v and Decrypt %v", f.bodies[1]["Plaintext"], f.bodies[2]["CiphertextBlob"])
	}
}

// AN ANSWER FOR ANOTHER KEY, OR A KEY OF ANOTHER LENGTH, IS REFUSED.
func TestAnAnswerForAnotherKeyIsRefused(t *testing.T) {
	t.Parallel()

	other := strings.Replace(theKey, "1234abcd", "ffffffff", 1)

	for name, c := range map[string]struct {
		reply string
		call  func(*Client) error
	}{
		"GenerateDataKey for another key": {
			fmt.Sprintf(`{"CiphertextBlob":"YQ==","Plaintext":%q,"KeyId":%q}`, b64(theDataKey), other),
			func(c *Client) error { _, _, err := c.GenerateDataKey(t.Context(), theKey, binding); return err },
		},
		"GenerateDataKey of a short key": {
			fmt.Sprintf(`{"CiphertextBlob":"YQ==","Plaintext":%q,"KeyId":%q}`, b64(theDataKey[:16]), theKey),
			func(c *Client) error { _, _, err := c.GenerateDataKey(t.Context(), theKey, binding); return err },
		},
		"GenerateDataKey with no ciphertext": {
			fmt.Sprintf(`{"Plaintext":%q,"KeyId":%q}`, b64(theDataKey), theKey),
			func(c *Client) error { _, _, err := c.GenerateDataKey(t.Context(), theKey, binding); return err },
		},
		"Encrypt for another key": {
			fmt.Sprintf(`{"CiphertextBlob":"YQ==","KeyId":%q}`, other),
			func(c *Client) error {
				_, err := c.Encrypt(t.Context(), theKey, newPlaintext(theDataKey), binding)
				return err
			},
		},
		"Decrypt for another key": {
			fmt.Sprintf(`{"Plaintext":%q,"KeyId":%q}`, b64(theDataKey), other),
			func(c *Client) error { _, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding); return err },
		},
	} {
		f, client := newFake(t)
		f.reply = c.reply

		if err := c.call(client); err == nil {
			t.Errorf("%s: answered, want it refused", name)
		} else if strings.Contains(err.Error(), b64(theDataKey)) {
			t.Errorf("%s: the refusal quoted the data key: %v", name, err)
		}
	}
}

// KMS'S REFUSALS ARE THREE ANSWERS: a proved no for the ciphertext, the key's own
// refusal, and everything else, which says nothing of either and is never read as
// one; and none quotes what AWS wrote.
func TestKMSRefusalsAreThreeAnswers(t *testing.T) {
	t.Parallel()

	for code, want := range map[string]error{
		"InvalidCiphertextException": ErrWrongCiphertext,
		"IncorrectKeyException":      ErrWrongCiphertext,
		"DisabledException":          ErrKeyUnusable,
		"KMSInvalidStateException":   ErrKeyUnusable,
		"NotFoundException":          ErrKeyUnusable,
		"InvalidKeyUsageException":   ErrKeyUnusable,
		"AccessDeniedException":      nil,
		"ThrottlingException":        nil,
		"KMSInternalException":       nil,
	} {
		f, c := newFake(t)
		f.status = http.StatusBadRequest

		if strings.HasPrefix(code, "KMSInternal") || strings.HasPrefix(code, "Throttling") {
			f.status = http.StatusInternalServerError
		}

		f.reply = fmt.Sprintf(`{"__type":%q,"message":"ECHOED %s"}`, code, b64(theDataKey))

		_, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding)
		if err == nil {
			t.Fatalf("%s: Decrypt answered", code)
		}

		if got, ok := awsjson.CodeOf(err); !ok || got != code {
			t.Errorf("%s: the refusal carries code %q, %v", code, got, ok)
		}

		switch {
		case want != nil && !errors.Is(err, want):
			t.Errorf("%s: %v, want %v", code, err, want)
		case want == nil && (errors.Is(err, ErrWrongCiphertext) || errors.Is(err, ErrKeyUnusable)):
			t.Errorf("%s: %v, want neither a proved no nor the key's refusal", code, err)
		}

		if strings.Contains(err.Error(), "ECHOED") || strings.Contains(err.Error(), b64(theDataKey)) {
			t.Errorf("%s: the refusal quoted what AWS wrote: %v", code, err)
		}
	}
}

// A KEY IS NAMED BY ITS ARN, and its region is where the client calls.
func TestAKeyIsNamedByItsARN(t *testing.T) {
	t.Parallel()

	if region, err := RegionOf(theKey); err != nil || region != "us-west-2" {
		t.Errorf("RegionOf(%s) = %q, %v", theKey, region, err)
	}

	for _, bad := range []string{
		"", "alias/billet", "1234abcd-12ab-34cd-56ef-1234567890ab", "arn:aws:kms:us-west-2:000000000000:alias/billet",
		"arn:aws:s3:us-west-2:000000000000:key/x", "arn:aws:kms::000000000000:key/x", "arn:aws:kms:us-west-2:000000000000:key/",
	} {
		if _, err := RegionOf(bad); err == nil {
			t.Errorf("RegionOf(%q) answered", bad)
		}
	}
}

// NO RENDERING SHOWS A DATA KEY OR A CREDENTIAL, a verb that does not fit and an
// unexported field included.
func TestNoRenderingShowsADataKeyOrACredential(t *testing.T) {
	t.Parallel()

	_, c := newFake(t)
	p := newPlaintext(theDataKey)

	hidden := struct {
		p Plaintext
		c Client
	}{p, *c}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "plaintext", p, "client", *c)

	marshalled, err := json.Marshal(struct {
		P Plaintext
		C Client
	}{p, *c})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	decimal := fmt.Sprintf("%v", theDataKey)

	rendered := map[string]string{
		"%v": fmt.Sprintf("[%v]", p), "%x": fmt.Sprintf("%x", p), "%#v": fmt.Sprintf("%#v", p),
		"%#v hidden": fmt.Sprintf("%#v", hidden),
		"client %+v": fmt.Sprintf("%+v", *c), "json": string(marshalled), "slog": logged.String(),
	}

	for _, bad := range []string{"%p", "%t", "%w"} {
		rendered[bad] = fmt.Sprintf(bad, p)
		rendered[bad+" hidden"] = fmt.Sprintf(bad, hidden)
		rendered[bad+" error"] = fmt.Errorf(bad, p).Error()
	}

	for name, out := range rendered {
		for _, form := range []string{b64(theDataKey), fmt.Sprintf("%x", theDataKey), decimal[1 : len(decimal)-1],
			"0xd7, 0xd7", theSecret, theToken} {
			if strings.Contains(out, form) {
				t.Errorf("%s rendered %q: %s", name, form, out)
			}
		}
	}
}

// A REDIRECT IS REFUSED, NEVER FOLLOWED: Encrypt's body carries a data key, and a 307
// would carry it to wherever the redirect pointed. Where it pointed is never said, nor
// a Location header that does not parse.
func TestARedirectIsRefusedNotFollowed(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(elsewhere.Close)

	const marker = "redirect-marker"

	for name, location := range map[string]string{
		"a redirect":            "http://" + marker + ".invalid/",
		"a redirect it reaches": elsewhere.URL + "/" + marker,
		"an unparsable address": "http://[" + marker,
	} {
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		t.Cleanup(redirecting.Close)

		c := New("us-west-2", storedCreds{secret: theSecret, token: theToken})
		c.endpoint = redirecting.URL + "/"

		_, err := c.Encrypt(t.Context(), theKey, newPlaintext(theDataKey), binding)
		if err == nil || strings.Contains(err.Error(), marker) {
			t.Errorf("%s: %v, want a refusal that does not say where it pointed", name, err)
		}

		if name != "an unparsable address" && !errors.Is(err, awsjson.ErrRedirected) {
			t.Errorf("%s: %v, want ErrRedirected", name, err)
		}
	}

	if n := hits.Load(); n != 0 {
		t.Errorf("the redirect was followed %d times", n)
	}
}

// AN ANSWER IS NEVER QUOTED: neither a key id KMS answered for another key, by any of
// the three operations, nor an error code it is not known to send, nor an answer that
// does not decode, reaches an error.
func TestAnAnswerIsNeverQuoted(t *testing.T) {
	t.Parallel()

	const marker = "answered-key-marker"

	blob := b64([]byte("the-ciphertext"))

	for op, c := range map[string]struct {
		reply string
		call  func(*Client) error
	}{
		"GenerateDataKey": {fmt.Sprintf(`{"CiphertextBlob":%q,"Plaintext":%q,"KeyId":%q}`, blob, b64(theDataKey), marker),
			func(c *Client) error { _, _, err := c.GenerateDataKey(t.Context(), theKey, binding); return err }},
		"Encrypt": {fmt.Sprintf(`{"CiphertextBlob":%q,"KeyId":%q}`, blob, marker),
			func(c *Client) error {
				_, err := c.Encrypt(t.Context(), theKey, newPlaintext(theDataKey), binding)
				return err
			}},
		"Decrypt": {fmt.Sprintf(`{"Plaintext":%q,"KeyId":%q}`, b64(theDataKey), marker),
			func(c *Client) error { _, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding); return err }},
	} {
		f, client := newFake(t)
		f.reply = c.reply

		if err := c.call(client); err == nil || strings.Contains(err.Error(), marker) ||
			!strings.Contains(err.Error(), "answered for another key") {
			t.Errorf("%s answered for another key: %v, want it refused without quoting it", op, err)
		}
	}

	f, c := newFake(t)
	f.status = http.StatusBadRequest
	f.reply = fmt.Sprintf(`{"__type":%q,"message":"x"}`, marker)

	if _, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding); err == nil ||
		strings.Contains(err.Error(), marker) {
		t.Errorf("an error code KMS is not known to send: %v, want it never quoted", err)
	}

	f, c = newFake(t)
	f.reply = `{"Plaintext":` + marker + `}`

	if _, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding); !errors.Is(err, awsjson.ErrUndecodable) ||
		strings.Contains(err.Error(), "'a'") || strings.Contains(err.Error(), marker) {
		t.Errorf("an answer that does not decode: %v, want ErrUndecodable and nothing of the answer", err)
	}
}

// A KEY ARN WHOSE REGION COULD CARRY A REQUEST ELSEWHERE IS REFUSED.
func TestAKeyARNThatCouldRedirectARequestIsRefused(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"arn:aws:kms:x@attacker.example/?:000000000000:key/1234abcd",
		"arn:aws:kms:us-west-2:000000000000:key/${aws:username}",
		"arn:aws:kms:us-west-2:0000:key/1234abcd",
		"arn:aws:kms:uswest2:000000000000:key/1234abcd",
	} {
		if _, err := RegionOf(bad); err == nil {
			t.Errorf("RegionOf(%q) answered", bad)
		}
	}
}

// AN ANSWER WHOSE BODY CANNOT BE READ IS NEVER QUOTED: a malformed trailer's line is
// what the HTTP client's own error would carry.
func TestAnAnswerThatCannotBeReadIsNeverQuoted(t *testing.T) {
	t.Parallel()

	const marker = "trailer-marker"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)

			return
		}

		defer func() { _ = conn.Close() }()

		if _, err := buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n" +
			"2\r\n{}\r\n0\r\n" + marker + "\r\n\r\n"); err != nil {
			t.Errorf("write: %v", err)
		}

		if err := buf.Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c := New("us-west-2", storedCreds{secret: theSecret, token: theToken})
	c.endpoint = srv.URL + "/"
	c.api.Sleep = func(context.Context, time.Duration) error { return nil }

	_, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding)
	if !errors.Is(err, awsjson.ErrUnreadAnswer) || strings.Contains(err.Error(), marker) {
		t.Errorf("an answer whose body cannot be read: %v, want ErrUnreadAnswer and nothing of it", err)
	}
}

// failingCreds is a credential source that fails with what reads as a KMS refusal.
type failingCreds struct{ err error }

func (f failingCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{}, f.err
}

// NOTHING A CREDENTIAL SOURCE SAYS IS A KMS ANSWER: a failure to resolve credentials
// sent nothing, so it is never read as KMS refusing the key.
func TestACredentialFailureIsNeverAKMSRefusal(t *testing.T) {
	t.Parallel()

	_, c := newFake(t)
	const marker = "credential-source-marker"

	c.api.SetCredentials(failingCreds{err: fmt.Errorf("%w: %w", ErrKeyUnusable, &awsjson.APIError{Service: "sts",
		Code: "KMSInvalidStateException", Message: marker, Status: http.StatusBadRequest})})

	_, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding)
	if !errors.Is(err, awsjson.ErrCredentials) || errors.Is(err, ErrKeyUnusable) || errors.Is(err, ErrWrongCiphertext) {
		t.Errorf("a credential source that failed: %v, want ErrCredentials and never a KMS refusal", err)
	}

	if code, ok := awsjson.CodeOf(err); ok || strings.Contains(err.Error(), marker) {
		t.Errorf("a credential source's code %q or message came through: %v", code, err)
	}
}

// A CANCELLED CALL IS SAID CANCELLED, never a transport failure: the sentinel is the
// one thing an answer's reduction keeps.
func TestACancelledCallStaysCancelled(t *testing.T) {
	t.Parallel()

	// CANCELLED WHILE THE REQUEST IS IN FLIGHT, which net/http answers with a
	// transport error the reduction must not take the sentinel from.
	var once sync.Once

	started, release := make(chan struct{}), make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })

		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	// RUN BEFORE THE SERVER CLOSES, which waits for its handlers.
	t.Cleanup(func() { close(release) })

	c := New("us-west-2", storedCreds{secret: theSecret, token: theToken})
	c.endpoint = srv.URL + "/"

	ctx, cancel := context.WithCancel(t.Context())

	go func() {
		<-started
		cancel()
	}()

	if _, err := c.Decrypt(ctx, theKey, []byte("x"), binding); !errors.Is(err, context.Canceled) {
		t.Errorf("a Decrypt cancelled in flight: %v, want context.Canceled", err)
	}

	_, c = newFake(t)
	c.api.SetCredentials(failingCreds{err: context.Canceled})

	if _, err := c.Decrypt(t.Context(), theKey, []byte("x"), binding); !errors.Is(err, context.Canceled) ||
		!errors.Is(err, awsjson.ErrCredentials) {
		t.Errorf("a credential lookup cancelled: %v, want context.Canceled and ErrCredentials", err)
	}
}
