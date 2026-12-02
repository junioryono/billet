package contextstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/contextstore"
)

const (
	deployment = "0123456789abcdef0123456789abcdef"
	contextID  = "cccccccccccccccccccccccccccccccc"
	versionID  = "dddddddddddddddddddddddddddddddd"
)

func key(t *testing.T) string {
	t.Helper()

	k, err := contextstore.Key(deployment, contextID, versionID)
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	return k
}

// spooled is body in a file of its own, with its digest, as the controller hands a
// sealed version to the store.
func spooled(t *testing.T, body []byte) (*os.File, string) {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "sealed")
	if err != nil {
		t.Fatalf("spool: %v", err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if _, err := f.Write(body); err != nil {
		t.Fatalf("spool: %v", err)
	}

	sum := sha256.Sum256(body)

	return f, hex.EncodeToString(sum[:])
}

func TestAKeyIsMadeOnlyOfIds(t *testing.T) {
	t.Parallel()

	if got := key(t); got != deployment+"/browser-contexts/"+contextID+"/"+versionID {
		t.Errorf("key = %q", got)
	}

	for _, bad := range [][3]string{
		{"../" + deployment[3:], contextID, versionID}, {deployment, "C" + contextID[1:], versionID},
		{deployment, contextID, versionID + "/x"}, {deployment, contextID, ""},
	} {
		if _, err := contextstore.Key(bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("a key was made of %q", bad)
		}
	}
}

func TestADirectoryKeepsAVersionOnceAndForgetsItOnDelete(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "contexts")

	d, err := contextstore.NewDirectory(root)
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	k := key(t)
	body := []byte("a sealed version")
	f, digest := spooled(t, body)

	if _, _, err := d.Get(t.Context(), k); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Fatalf("an object never written: %v, want ErrNoSuchObject", err)
	}

	if err := d.Put(t.Context(), k, f, int64(len(body)), digest); err != nil {
		t.Fatalf("put: %v", err)
	}

	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(k)))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the object is %v, %v; want a file only its owner reads", info, err)
	}

	// WRITTEN ONCE: a second put of the key is refused and the first bytes stay.
	other, otherDigest := spooled(t, []byte("another version"))
	if err := d.Put(t.Context(), k, other, int64(len("another version")), otherDigest); !errors.Is(err,
		contextstore.ErrObjectExists) {
		t.Errorf("a second put: %v, want ErrObjectExists", err)
	}

	r, size, err := d.Get(t.Context(), k)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	got, err := io.ReadAll(r)
	_ = r.Close()

	if err != nil || !bytes.Equal(got, body) || size != int64(len(body)) {
		t.Errorf("read back %q (%d bytes), %v; want %q", got, size, err, body)
	}

	if err := d.Delete(t.Context(), k); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, _, err := d.Get(t.Context(), k); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a deleted object: %v, want ErrNoSuchObject", err)
	}

	// A DELETE OF WHAT IS GONE IS PROOF IT IS GONE.
	if err := d.Delete(t.Context(), k); err != nil {
		t.Errorf("a second delete: %v", err)
	}
}

func TestADirectoryRefusesBytesThatAreNotTheDigestItWasGiven(t *testing.T) {
	t.Parallel()

	d, err := contextstore.NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	body := []byte("a sealed version")
	f, digest := spooled(t, body)

	for name, tc := range map[string]struct {
		size   int64
		digest string
	}{
		"another digest": {int64(len(body)), strings.Repeat("0", 64)},
		"a shorter size": {int64(len(body)) - 1, digest},
	} {
		if err := d.Put(t.Context(), key(t), f, tc.size, tc.digest); err == nil ||
			!strings.Contains(err.Error(), "is not the") {
			t.Errorf("%s: put = %v, want it refused as not the bytes named", name, err)
		}
	}

	if _, _, err := d.Get(t.Context(), key(t)); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a refused put left something behind: %v", err)
	}

	if err := d.Put(t.Context(), "../../etc/passwd", f, int64(len(body)), digest); err == nil ||
		!strings.Contains(err.Error(), "is not a key billet makes") {
		t.Errorf("a key billet does not make: %v, want it refused as that", err)
	}
}

func TestADirectoryReadsNoLinkAtAKey(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "contexts")

	d, err := contextstore.NewDirectory(root)
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	k := key(t)
	path := filepath.Join(root, filepath.FromSlash(k))

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, []byte("not a version"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, path); err != nil {
		t.Fatal(err)
	}

	if _, _, err := d.Get(t.Context(), k); err == nil || errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a link at the key: %v, want a refusal that is not absence", err)
	}
}

// fakeS3 is a bucket that checks what billet's store must send: a signature, the
// payload's digest, and If-None-Match on a put.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	// answer, when set, answers every request in place of the bucket.
	answer func(w http.ResponseWriter, r *http.Request) bool
	seen   []string
	// puts are the headers each PUT carried.
	puts []http.Header
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.seen = append(f.seen, r.Method+" "+r.URL.Path)

	if r.Method == http.MethodPut {
		f.puts = append(f.puts, r.Header.Clone())
	}

	if f.answer != nil && f.answer(w, r) {
		return
	}

	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, "unsigned", http.StatusForbidden)

		return
	}

	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unread", http.StatusBadRequest)

			return
		}

		sum := sha256.Sum256(body)

		if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
			writeError(w, http.StatusBadRequest, "XAmzContentSHA256Mismatch")

			return
		}

		if r.Header.Get("If-None-Match") != "*" {
			http.Error(w, "a put without If-None-Match", http.StatusBadRequest)

			return
		}

		if _, ok := f.objects[r.URL.Path]; ok {
			writeError(w, http.StatusPreconditionFailed, "PreconditionFailed")

			return
		}

		f.objects[r.URL.Path] = body
	case http.MethodGet:
		body, ok := f.objects[r.URL.Path]
		if !ok {
			writeError(w, http.StatusNotFound, "NoSuchKey")

			return
		}

		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if _, err := w.Write(body); err != nil {
			return
		}
	case http.MethodDelete:
		delete(f.objects, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>m</Message></Error>", code)
}

func newS3(t *testing.T, f *fakeS3) *contextstore.S3 {
	t.Helper()

	server := httptest.NewServer(f)
	t.Cleanup(server.Close)

	creds := awscreds.SourceFunc(func(context.Context) (awssig.Credentials, error) {
		return awssig.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret-access-key"}, nil
	})

	s, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1",
		Endpoint: server.URL}, creds)
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	return s
}

func TestABucketKeepsAVersionOnceAndForgetsItOnDelete(t *testing.T) {
	t.Parallel()

	f := &fakeS3{objects: map[string][]byte{}}
	s := newS3(t, f)
	k := key(t)

	if _, _, err := s.Get(t.Context(), k); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Fatalf("an object never written: %v, want ErrNoSuchObject", err)
	}

	body := bytes.Repeat([]byte("sealed"), 1000)
	file, digest := spooled(t, body)

	if err := s.Put(t.Context(), k, file, int64(len(body)), digest); err != nil {
		t.Fatalf("put: %v", err)
	}

	if _, ok := f.objects["/billet-contexts/"+config.DefaultBrowserContextsPrefix+"/"+k]; !ok {
		t.Errorf("the object is not under the bucket's prefix: %v", f.seen)
	}

	if err := s.Put(t.Context(), k, file, int64(len(body)), digest); !errors.Is(err, contextstore.ErrObjectExists) {
		t.Errorf("a second put: %v, want ErrObjectExists", err)
	}

	r, size, err := s.Get(t.Context(), k)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	got, err := io.ReadAll(r)
	_ = r.Close()

	if err != nil || !bytes.Equal(got, body) || size != int64(len(body)) {
		t.Errorf("read back %d bytes (%d), %v", len(got), size, err)
	}

	if err := s.Delete(t.Context(), k); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, _, err := s.Get(t.Context(), k); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a deleted object: %v, want ErrNoSuchObject", err)
	}
}

// A BODY THAT IS NOT ITS DIGEST IS REFUSED BY THE BUCKET, since the signature names it.
func TestABucketPutIsSignedWithItsBodysDigest(t *testing.T) {
	t.Parallel()

	f := &fakeS3{objects: map[string][]byte{}}
	s := newS3(t, f)

	body := []byte("a sealed version")
	file, _ := spooled(t, body)

	if err := s.Put(t.Context(), key(t), file, int64(len(body)), strings.Repeat("a", 64)); err == nil ||
		!strings.Contains(err.Error(), "XAmzContentSHA256Mismatch") {
		t.Errorf("a put under another digest: %v, want the bucket's refusal", err)
	}
}

// ONLY A FAILED PRECONDITION IS AN OBJECT ALREADY THERE: a 409 is a conflicting write
// that may have left the key absent, and is no answer that it was written.
func TestAConflictIsNotAnObjectAlreadyWritten(t *testing.T) {
	t.Parallel()

	f := &fakeS3{objects: map[string][]byte{}, answer: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}

		writeError(w, http.StatusConflict, "OperationAborted")

		return true
	}}
	s := newS3(t, f)

	body := []byte("a sealed version")
	file, digest := spooled(t, body)

	if err := s.Put(t.Context(), key(t), file, int64(len(body)), digest); err == nil ||
		errors.Is(err, contextstore.ErrObjectExists) {
		t.Errorf("a 409 put: %v, want a refusal that is not ErrObjectExists", err)
	}

	slashed, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1",
		Endpoint: "https://objects.example.internal/"}, plainSource{key: "k", secret: "s"})
	if err != nil {
		t.Fatal(err)
	}

	bare, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1",
		Endpoint: "https://objects.example.internal"}, plainSource{key: "k", secret: "s"})
	if err != nil {
		t.Fatal(err)
	}

	// ONE ENDPOINT WRITTEN TWO WAYS IS ONE STORE.
	if slashed.Identity() != bare.Identity() {
		t.Errorf("an endpoint with a trailing slash is %q and without one %q", slashed.Identity(), bare.Identity())
	}

	if s.Identity() == "" || !strings.Contains(s.Identity(), "billet-contexts") {
		t.Errorf("the bucket's identity is %q", s.Identity())
	}
}

// ONLY NoSuchKey IS ABSENCE: a bucket that does not exist, or a 404 naming nothing, is
// never a version that is gone.
func TestOnlyNoSuchKeyIsAnAbsentVersion(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		code   string
		want   string
	}{
		"no bucket":        {http.StatusNotFound, "NoSuchBucket", "does not exist"},
		"a bare 404":       {http.StatusNotFound, "", "returned"},
		"a denial":         {http.StatusForbidden, "AccessDenied", "AccessDenied"},
		"a server's fault": {http.StatusServiceUnavailable, "SlowDown", "SlowDown"},
	} {
		f := &fakeS3{objects: map[string][]byte{}, answer: func(w http.ResponseWriter, _ *http.Request) bool {
			if tc.code == "" {
				w.WriteHeader(tc.status)

				return true
			}

			writeError(w, tc.status, tc.code)

			return true
		}}
		s := newS3(t, f)

		_, _, err := s.Get(t.Context(), key(t))
		if err == nil || errors.Is(err, contextstore.ErrNoSuchObject) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: get = %v, want a refusal naming %q that is not absence", name, err, tc.want)
		}

		if err := s.Delete(t.Context(), key(t)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: a delete = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
}

// plainSource holds its credential in plain fields, as no source of billet's does, so a
// rendering of a store that held it unredacted would show it.
type plainSource struct{ key, secret string }

func (p plainSource) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{AccessKeyID: p.key, SecretAccessKey: p.secret}, nil
}

func TestABucketStoreNeverRendersItsCredential(t *testing.T) {
	t.Parallel()

	s, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1"},
		plainSource{key: "AKIDEXAMPLE", secret: "secret-access-key"})
	if err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("store", "s", *s)

	encoded, err := json.Marshal(*s)
	if err != nil {
		t.Fatal(err)
	}

	for _, out := range []string{fmt.Sprintf("%v", *s), fmt.Sprintf("%+v", *s), fmt.Sprintf("%#v", *s), fmt.Sprintf("%p", s),
		string(encoded), log.String()} {
		if strings.Contains(out, "secret-access-key") || strings.Contains(out, "AKIDEXAMPLE") {
			t.Errorf("a rendering shows the credential: %s", out)
		}
	}
}

func TestABucketStoreRefusesAConfigurationTheFileCouldNotName(t *testing.T) {
	t.Parallel()

	creds := awscreds.SourceFunc(func(context.Context) (awssig.Credentials, error) {
		return awssig.Credentials{}, nil
	})

	if _, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet.contexts", Region: "us-east-1"},
		creds); err == nil || !strings.Contains(err.Error(), "billet.contexts") {
		t.Errorf("a bucket with a dot: %v, want it refused by name", err)
	}

	var none *awscreds.SourceFunc
	if _, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1"},
		none); err == nil || !strings.Contains(err.Error(), "needs an AWS credential source") {
		t.Errorf("a typed nil credential source: %v, want it refused as none", err)
	}
}

// A VERSION IS KEPT ENCRYPTED AT REST BY THE BUCKET TOO, and written once: S3's own key by
// default, the configured customer-managed key when one is named, and every write
// conditional on the key holding nothing.
func TestABucketWritesEachVersionEncryptedAndOnce(t *testing.T) {
	t.Parallel()

	const kmsKey = "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"

	for name, want := range map[string]struct{ kmsKey, sse, keyHeader string }{
		"S3's own key":           {"", "AES256", ""},
		"a customer-managed key": {kmsKey, "aws:kms", kmsKey},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeS3{objects: map[string][]byte{}}
			server := httptest.NewServer(f)
			t.Cleanup(server.Close)

			s, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-east-1",
				Endpoint: server.URL, KMSKeyID: want.kmsKey}, plainSource{key: "AKIDEXAMPLE", secret: "secret"})
			if err != nil {
				t.Fatalf("new: %v", err)
			}

			body := []byte("a sealed version")
			file, digest := spooled(t, body)

			if err := s.Put(t.Context(), key(t), file, int64(len(body)), digest); err != nil {
				t.Fatalf("put: %v", err)
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			if len(f.puts) != 1 {
				t.Fatalf("the bucket saw %d puts, want one", len(f.puts))
			}

			h := f.puts[0]
			if got := h.Get("X-Amz-Server-Side-Encryption"); got != want.sse {
				t.Errorf("the put asked for encryption %q, want %q", got, want.sse)
			}

			if got := h.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"); got != want.keyHeader {
				t.Errorf("the put named key %q, want %q", got, want.keyHeader)
			}

			if got := h.Get("If-None-Match"); got != "*" {
				t.Errorf("the put was conditional on %q, want *", got)
			}

			if got := h.Get("X-Amz-Content-Sha256"); got != digest {
				t.Errorf("the put was signed over %q, want the body's digest %q", got, digest)
			}
		})
	}
}

// A DELETE IS PROVED ONLY BY S3'S OWN ANSWERS: 204, or NoSuchKey; an unexplained 200 and a
// bare 404 prove nothing gone.
func TestABucketDeleteIsProvedOnlyByItsOwnAnswers(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer func(w http.ResponseWriter)
		gone   bool
	}{
		"204":                {func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }, true},
		"NoSuchKey":          {func(w http.ResponseWriter) { writeError(w, http.StatusNotFound, "NoSuchKey") }, true},
		"an unexplained 200": {func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, false},
		"a bare 404":         {func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }, false},
	} {
		f := &fakeS3{objects: map[string][]byte{}, answer: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodDelete {
				return false
			}

			c.answer(w)

			return true
		}}

		err := newS3(t, f).Delete(t.Context(), key(t))
		if gone := err == nil; gone != c.gone {
			t.Errorf("%s: a delete answered %v, want gone %t", name, err, c.gone)
		}
	}
}

// AN OBJECT NO VERSION COULD BE IS SAID SO: one the bucket answers empty is ErrNotAVersion,
// a proof about that object, while one whose length cannot be read is a read that failed.
func TestABucketSaysAnObjectNoVersionCouldBe(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		length  string
		version bool
	}{
		"an empty object":   {"0", true},
		"no length to read": {"", false},
	} {
		f := &fakeS3{objects: map[string][]byte{}, answer: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				return false
			}

			if c.length == "" {
				w.Header()["Content-Length"] = nil
				w.Header().Set("Transfer-Encoding", "chunked")
			} else {
				w.Header().Set("Content-Length", c.length)
			}

			w.WriteHeader(http.StatusOK)

			return true
		}}

		r, _, err := newS3(t, f).Get(t.Context(), key(t))
		if r != nil {
			_ = r.Close()
		}

		if err == nil || errors.Is(err, contextstore.ErrNotAVersion) != c.version ||
			errors.Is(err, contextstore.ErrNoSuchObject) {
			t.Errorf("%s: get = %v, want ErrNotAVersion %t", name, err, c.version)
		}
	}
}
