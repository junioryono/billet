package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/contextstore"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
)

// fakeNodeProfiles is a node's end of profile streams: it serves saved as a session's
// saved pack, and keeps what a load writes, answering as a node does once it is whole.
type fakeNodeProfiles struct {
	saved []byte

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
	if int64(l.got.Len()) == l.want.Size && hex.EncodeToString(sum[:]) == l.want.Digest {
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
	if left, _ := os.ReadDir(filepath.Join(f.cfg.Server.IdentityDir, browserContextsSpool)); len(left) != 0 {
		t.Errorf("the spool kept %d files", len(left))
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

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err == nil {
		t.Fatal("a pack that is not the saved one was kept")
	}

	if _, _, err := (mustStore(t, f)).Get(t.Context(), v.ObjectKey); !errors.Is(err, contextstore.ErrNoSuchObject) {
		t.Errorf("a refused pack left an object: %v", err)
	}

	v.DataKeyID = strings.Repeat("e", 32)
	f.node.saved = pack

	if _, err := f.profiles.Pull(t.Context(), "node-a", s, v); err == nil {
		t.Error("a version naming another data key was kept")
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

	v.State = browser.VersionReady

	if _, err := restored.Push(t.Context(), "node-b", s, v); !errors.Is(err, alloc.ErrNoDataKey) {
		t.Errorf("a push of a deleted context from a copy of its objects = %v, want ErrNoDataKey", err)
	}

	if len(f.node.loaded) != 0 {
		t.Errorf("the node was written %d bytes of a deleted context", len(f.node.loaded))
	}
}
