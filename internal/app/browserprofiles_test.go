package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/contextstore"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
)

// fakeNodeProfiles is a node's end of profile streams: it serves saved as a session's
// saved pack, and keeps what a load writes, answering as a node does once it is whole.
type fakeNodeProfiles struct {
	saved []byte
	// verdict, when set, is what every load is answered with, whatever it was sent.
	verdict string

	mu     sync.Mutex
	loaded []byte
	opens  []nodeapi.StreamOpen
}

func (f *fakeNodeProfiles) OpenNodeStream(_ context.Context, _ string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	f.mu.Lock()
	f.opens = append(f.opens, open)
	f.mu.Unlock()

	if open.Profile.Direction == nodeapi.ProfileSave {
		return &readOnly{Reader: bytes.NewReader(f.saved)}, nil
	}

	return &loadingEnd{f: f, want: *open.Profile}, nil
}

type readOnly struct{ io.Reader }

func (*readOnly) Write([]byte) (int, error) {
	return 0, errors.New("a saved pack's stream takes nothing")
}
func (*readOnly) Close() error { return nil }

// loadingEnd keeps what is written and answers once its writer ends.
type loadingEnd struct {
	f      *fakeNodeProfiles
	want   nodeapi.ProfileTransfer
	got    bytes.Buffer
	answer *strings.Reader
}

func (l *loadingEnd) Write(b []byte) (int, error) { return l.got.Write(b) }

func (l *loadingEnd) CloseWrite() error {
	sum := sha256.Sum256(l.got.Bytes())

	verdict := nodeapi.StreamNotPermitted

	switch {
	case l.f.verdict != "":
		verdict = l.f.verdict
	case int64(l.got.Len()) == l.want.Size && hex.EncodeToString(sum[:]) == l.want.Digest:
		verdict = nodeapi.ProfileLoaded

		l.f.mu.Lock()
		l.f.loaded = bytes.Clone(l.got.Bytes())
		l.f.mu.Unlock()
	}

	l.answer = strings.NewReader(verdict + "\n")

	return nil
}

func (l *loadingEnd) Read(b []byte) (int, error) {
	if l.answer == nil {
		return 0, io.EOF
	}

	return l.answer.Read(b)
}

func (l *loadingEnd) Close() error { return nil }

// contextFixture is a deployment's ledger with its first sealing key, a context of an
// application, and its profiles carried through a directory store.
type contextFixture struct {
	a        *alloc.Allocator
	db       *state.DB
	cfg      *config.Config
	profiles *browserProfiles
	node     *fakeNodeProfiles
	store    string
	context  browser.Context
}

func newContextFixture(t *testing.T, saved []byte) *contextFixture {
	t.Helper()

	a, cfg, db := secretsLedger(t)

	if _, err := state.AdoptDeploymentID(cfg.Server.IdentityDir, kmsDeployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	app, err := a.CreateApplication(t.Context(), alloc.NewApplication{Name: "backend",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 10, ConcurrentSessions: 5, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 100, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	c, err := a.CreateBrowserContext(t.Context(), alloc.BrowserContextRequest{ApplicationID: app.ID,
		ExternalID: "user-1", Chosen: `{"locale":"en-US"}`})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "contexts")

	store, err := contextstore.NewDirectory(dir)
	if err != nil {
		t.Fatalf("NewDirectory: %v", err)
	}

	cfg.Server.Browsers = &config.BrowsersConfig{Contexts: &config.BrowserContextsConfig{
		Store: config.BrowserContextStore{Directory: dir}}}
	node := &fakeNodeProfiles{saved: saved}

	p, err := newBrowserProfiles(cfg, a, node, kmsDeployment, store)
	if err != nil || p == nil {
		t.Fatalf("newBrowserProfiles: %v", err)
	}

	return &contextFixture{a: a, db: db, cfg: cfg, profiles: p, node: node, store: dir, context: c}
}

// version is a saving version of the fixture's context recording pack, under its data key.
func (f *contextFixture) version(t *testing.T, pack []byte) (browser.Version, browser.Session) {
	t.Helper()

	dataKey, err := f.profiles.DataKey(t.Context(), f.context.ID)
	if err != nil {
		t.Fatalf("DataKey: %v", err)
	}

	id := strings.Repeat("d", 32)

	key, err := f.profiles.ObjectKey(f.context.ID, id)
	if err != nil {
		t.Fatalf("ObjectKey: %v", err)
	}

	sum := sha256.Sum256(pack)

	return browser.Version{ID: id, ContextID: f.context.ID, State: browser.VersionSaving, ObjectKey: key,
			Store:     f.profiles.Store(),
			DataKeyID: dataKey, PlainSize: int64(len(pack)), PlainDigest: hex.EncodeToString(sum[:])},
		browser.Session{ID: strings.Repeat("5", 32), ComputeID: strings.Repeat("6", 32), ContextID: f.context.ID}
}

// A CONTEXT'S PACK IS SEALED AS IT ARRIVES, KEPT, VERIFIED AND RESTORED WHOLE: the object
// the store holds is ciphertext, opens only under the context's data key, and a pushed
// pack is the saved one byte for byte, written over a load the node verified.
func TestAContextsPackIsSealedKeptVerifiedAndRestored(t *testing.T) {
	t.Parallel()

	pack := bytes.Repeat([]byte("cookie=signed-in;"), 20000)
	f := newContextFixture(t, pack)
	v, s := f.version(t, pack)

	size, err := f.profiles.Pull(t.Context(), "node-a", s, v)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}

	object, err := os.ReadFile(filepath.Join(f.store, filepath.FromSlash(v.ObjectKey)))
	if err != nil {
		t.Fatalf("read the object: %v", err)
	}

	if int64(len(object)) != size || bytes.Contains(object, []byte("signed-in")) {
		t.Fatalf("the object is %d bytes (answered %d) and holds the profile in the clear: %v", len(object), size,
			bytes.Contains(object, []byte("signed-in")))
	}

	// ITS SPOOL IS EMPTY AGAIN: the staged ciphertext goes once it is put.
	left, err := os.ReadDir(filepath.Join(f.cfg.Server.IdentityDir, browserContextsSpool))
	if err != nil || len(left) != 0 {
		t.Errorf("the spool kept %d files (%v)", len(left), err)
	}

	v.State = browser.VersionReady

	got, err := f.profiles.Push(t.Context(), "node-b", s, v)
	if err != nil {
		t.Fatalf("Push: %v", err)
	}

	if got.Size != v.PlainSize || got.Digest != v.PlainDigest || !bytes.Equal(f.node.loaded, pack) {
		t.Errorf("the node was given %d bytes (answered %+v), want the %d saved", len(f.node.loaded), got, len(pack))
	}

	// A PULL ASKED AGAIN FINDS ITS OBJECT, which its read-back judges.
	if again, err := f.profiles.Pull(t.Context(), "node-a", s, v); err != nil || again != size {
		t.Errorf("a pull asked again answered %d, %v", again, err)
	}
}

// A PACK THAT IS NOT THE ONE ITS SAVE ANSWERED IS NEVER KEPT, and a version written under
// another data key is neither kept nor opened.
func TestAPackThatIsNotTheSavedOneIsNeverKept(t *testing.T) {
	t.Parallel()

	pack := []byte("the saved profile")
	f := newContextFixture(t, []byte("another profile"))
	v, s := f.version(t, pack)

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err == nil ||
		!strings.Contains(err.Error(), "is not the pack its save answered") {
		t.Fatalf("a pack that is not the saved one: %v, want it refused as that", err)
	}

	if _, _, err := (mustStore(t, f)).Get(t.Context(), v.ObjectKey); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a refused pack left an object: %v", err)
	}

	other := v
	other.DataKeyID = strings.Repeat("e", 32)
	f.node.saved = pack

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, other); err == nil ||
		!strings.Contains(err.Error(), "is not the one version") {
		t.Errorf("a version naming another data key: %v, want it refused as that", err)
	}

	// A VERSION KEPT IN ANOTHER STORE IS NEITHER KEPT NOR RESTORED THROUGH THIS ONE.
	elsewhere := v
	elsewhere.Store = "directory:/somewhere/else"

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, elsewhere); !errors.Is(err, ErrAnotherStore) {
		t.Errorf("a version of another store pulled: %v, want ErrAnotherStore", err)
	}

	elsewhere.State = browser.VersionReady

	if _, err := f.profiles.Push(t.Context(), "node-b", s, elsewhere); !errors.Is(err, ErrAnotherStore) {
		t.Errorf("a version of another store pushed: %v, want ErrAnotherStore", err)
	}

	// A VERSION OF ANOTHER CONTEXT IS NEVER RESTORED INTO A SESSION, whatever named it.
	another := v
	another.State, another.ContextID = browser.VersionReady, strings.Repeat("e", 32)

	if _, err := f.profiles.Push(t.Context(), "node-b", s, another); err == nil ||
		!strings.Contains(err.Error(), "not of session") {
		t.Errorf("a version of another context pushed: %v, want it refused", err)
	}

	// NOR IS A SESSION'S PROFILE KEPT AS ANOTHER CONTEXT'S VERSION.
	if _, err := f.profiles.Pull(t.Context(), "node-a", s, another); err == nil ||
		!strings.Contains(err.Error(), "not of session") {
		t.Errorf("a session's profile pulled into another context's version: %v, want it refused", err)
	}
}

// AN OBJECT AT A VERSION'S KEY IS JUDGED BEFORE THE NODE IS ASKED, AND NOTHING HERE
// REMOVES ONE: an object proved not the version's pack (another stream sealed for another
// version, here) fails the pull as browserctl.ErrNotThePack and is left where it is; one
// that is the pack is answered without the node.
func TestAnObjectAlreadyAtTheKeyIsJudgedFirst(t *testing.T) {
	t.Parallel()

	pack := bytes.Repeat([]byte("signed in;"), 3000)
	f := newContextFixture(t, pack)
	v, s := f.version(t, pack)

	// ANOTHER VERSION'S OBJECT, sealed under the same data key and put at v's key.
	stray := v
	stray.ID = strings.Repeat("9", 32)

	strayKey, err := f.profiles.ObjectKey(f.context.ID, stray.ID)
	if err != nil {
		t.Fatal(err)
	}

	stray.ObjectKey = strayKey

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, stray); err != nil {
		t.Fatalf("Pull the stray version: %v", err)
	}

	at := filepath.Join(f.store, filepath.FromSlash(v.ObjectKey))
	if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(f.store, filepath.FromSlash(strayKey)), at); err != nil {
		t.Fatal(err)
	}

	opens := len(f.node.opens)

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); !errors.Is(err, browserctl.ErrNotThePack) {
		t.Fatalf("Pull over another version's object: %v, want browserctl.ErrNotThePack", err)
	}

	if len(f.node.opens) != opens {
		t.Errorf("the node was asked %d times over an object proved not v's", len(f.node.opens)-opens)
	}

	if _, err := os.Stat(at); err != nil {
		t.Errorf("the object proved not v's was removed: %v", err)
	}
}

// flakyGets fails its first n reads with err, as a store that could not be read does, and
// reads through after.
type flakyGets struct {
	contextstore.Store
	err error
	n   atomic.Int64
}

func (f *flakyGets) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if f.n.Add(-1) >= 0 {
		return nil, 0, f.err
	}

	return f.Store.Get(ctx, key)
}

// paddedGets answers each object whole beside a size one byte larger than it is.
type paddedGets struct{ contextstore.Store }

func (s *paddedGets) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	r, size, err := s.Store.Get(ctx, key)

	return r, size + 1, err
}

// shortGets answers half of each object, ending cleanly, beside the object's whole size.
type shortGets struct{ contextstore.Store }

func (s *shortGets) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	r, size, err := s.Store.Get(ctx, key)
	if err != nil {
		return nil, 0, err
	}

	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(r, size/2), r}, size, nil
}

func mustVersionKey(t *testing.T, f *contextFixture, v browser.Version) alloc.DataKey {
	t.Helper()

	dk, err := f.profiles.versionKey(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}

	return dk
}

// A READ THAT COULD NOT TELL IS NEVER A PROOF: a read-back that fails, a data key that
// could not be unwrapped, and a store that refuses a read of a key it holds no object at
// (S3's 403 to a caller that may not list the bucket) each leave every object where it is;
// the last asks the node and keeps the version by its conditional put.
func TestAReadThatCouldNotTellRemovesNothing(t *testing.T) {
	t.Parallel()

	pack := bytes.Repeat([]byte("signed in;"), 3000)
	f := newContextFixture(t, pack)
	v, s := f.version(t, pack)

	// A FIRST READ REFUSED, as S3 refuses a missing key to a caller that may not list it.
	store := f.profiles.store
	refused := &flakyGets{Store: store, err: errors.New("contextstore: GET returned AccessDenied")}
	refused.n.Store(1)
	f.profiles.store = refused

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err != nil {
		t.Fatalf("Pull past a refused first read: %v", err)
	}

	if len(f.node.opens) != 1 {
		t.Fatalf("the node was asked %d times, want once", len(f.node.opens))
	}

	at := filepath.Join(f.store, filepath.FromSlash(v.ObjectKey))

	// THE VERSION KEPT, EVERY READ BACK FAILING: the pull fails and the object stays.
	cut := &flakyGets{Store: store, err: io.ErrUnexpectedEOF}
	cut.n.Store(2)
	f.profiles.store = cut

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err == nil || errors.Is(err, browserctl.ErrNotThePack) {
		t.Errorf("a pull whose reads failed: %v, want could-not-tell", err)
	}

	if _, err := os.Stat(at); err != nil {
		t.Fatalf("a read that failed removed the object: %v", err)
	}

	// A WHOLE, AUTHENTICATED OBJECT THAT OPENS TO ANOTHER PACK is proof only once every byte
	// its store said it holds was read: said one byte longer than it is, it proves nothing.
	other := v
	other.PlainDigest = strings.Repeat("0", 64)

	f.profiles.store = &paddedGets{Store: store}

	if _, err := f.profiles.verify(t.Context(), other, mustVersionKey(t, f, v)); err == nil ||
		errors.Is(err, browserctl.ErrNotThePack) {
		t.Errorf("another pack read from an object said longer than it is: %v, want could-not-tell", err)
	}

	f.profiles.store = store

	if _, err := f.profiles.verify(t.Context(), other, mustVersionKey(t, f, v)); !errors.Is(err,
		browserctl.ErrNotThePack) {
		t.Errorf("another pack read whole: %v, want browserctl.ErrNotThePack", err)
	}

	// AN OBJECT AT NO VERSION'S SIZE IS PROOF, unlike any read that failed.
	empty := &flakyGets{Store: store, err: fmt.Errorf("%w: an empty object", contextstore.ErrNotAVersion)}
	empty.n.Store(1)
	f.profiles.store = empty

	if _, err := f.profiles.verify(t.Context(), v, mustVersionKey(t, f, v)); !errors.Is(err, browserctl.ErrNotThePack) {
		t.Errorf("a read-back of an object at no version's size: %v, want browserctl.ErrNotThePack", err)
	}

	// AN ANSWER THAT ENDS CLEANLY SHORT OF THE SIZE ITS STORE GAVE proves nothing either.
	f.profiles.store = &shortGets{Store: store}

	if _, err := f.profiles.verify(t.Context(), v, mustVersionKey(t, f, v)); err == nil ||
		errors.Is(err, browserctl.ErrNotThePack) {
		t.Errorf("a read-back that ended short: %v, want could-not-tell", err)
	}

	f.profiles.store = store

	// A DATA KEY THAT COULD NOT BE UNWRAPPED says nothing of the object.
	dk, err := f.profiles.versionKey(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}

	// One character of the wrapping changed: it decodes, and does not authenticate.
	w := []byte(dk.Wrapped)
	if w[len(w)/2] == 'A' {
		w[len(w)/2] = 'B'
	} else {
		w[len(w)/2] = 'A'
	}

	dk.Wrapped = string(w)

	if _, err := f.profiles.verify(t.Context(), v, dk); err == nil || errors.Is(err, browserctl.ErrNotThePack) {
		t.Errorf("a read-back under a key that could not be unwrapped: %v, want could-not-tell", err)
	}
}

// A NODE THAT DOES NOT KEEP THE PACK FAILS THE PUSH, by its closed code, and one that
// answers anything else is no verdict.
func TestAPushTheNodeRefusedFails(t *testing.T) {
	t.Parallel()

	pack := []byte("a signed-in profile")
	f := newContextFixture(t, pack)
	v, s := f.version(t, pack)

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err != nil {
		t.Fatalf("Pull: %v", err)
	}

	v.State = browser.VersionReady

	for verdict, want := range map[string]string{
		nodeapi.StreamNotPermitted: "did not keep version",
		"<script>a guest's words":  "with no verdict billet knows",
	} {
		f.node.verdict = verdict

		_, err := f.profiles.Push(t.Context(), "node-b", s, v)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "script") {
			t.Errorf("a push answered %q: %v, want a refusal naming %q and quoting nothing else", verdict, err, want)
		}
	}
}

func mustStore(t *testing.T, f *contextFixture) contextstore.Store {
	t.Helper()

	s, err := contextstore.NewDirectory(f.store)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

// A DELETED CONTEXT OPENS FROM NO COPY OF ITS OBJECTS: its data key is shredded with it, so
// its object, copied aside before the deletion, opens under nothing this ledger holds; no
// data key is made for it again; and a push of it fails before the node is written.
func TestADeletedContextOpensFromNoCopyOfItsObjects(t *testing.T) {
	t.Parallel()

	pack := []byte("a signed-in profile")
	f := newContextFixture(t, pack)
	v, s := f.version(t, pack)

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err != nil {
		t.Fatalf("Pull: %v", err)
	}

	backup := filepath.Join(t.TempDir(), "backup")
	if err := os.CopyFS(backup, os.DirFS(f.store)); err != nil {
		t.Fatalf("copy the store aside: %v", err)
	}

	if err := f.a.DeleteBrowserContext(t.Context(), f.context.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContext: %v", err)
	}

	if _, err := f.profiles.DataKey(t.Context(), f.context.ID); !errors.Is(err, alloc.ErrBrowserContextNotFound) {
		t.Errorf("a deleted context's data key was made again: %v", err)
	}

	backupStore, err := contextstore.NewDirectory(backup)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := newBrowserProfiles(f.cfg, f.a, f.node, kmsDeployment, backupStore)
	if err != nil {
		t.Fatal(err)
	}

	v.State, v.Store = browser.VersionReady, restored.Store()

	if _, err := restored.Push(t.Context(), "node-b", s, v); !errors.Is(err, alloc.ErrNoDataKey) {
		t.Errorf("a push of a deleted context from a copy of its objects = %v, want ErrNoDataKey", err)
	}

	if len(f.node.loaded) != 0 {
		t.Errorf("the node was written %d bytes of a deleted context", len(f.node.loaded))
	}
}
