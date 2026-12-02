package contextstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testKey = "0123456789abcdef0123456789abcdef/browser-contexts/cccccccccccccccccccccccccccccccc/" +
	"dddddddddddddddddddddddddddddddd"

// A RETRIED PUT AND A RETRIED DELETE EACH MAKE THEIR DIRECTORY DURABLE before they answer:
// an earlier attempt's link or unlink may be visible with its directory never synced, and
// a crash would undo it after the ledger believed it.
func TestARetriedPutOrDeleteSyncsItsDirectory(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	var synced []string
	d.inst.SyncDir = func(dir string) error {
		synced = append(synced, dir)

		return nil
	}

	body := []byte("sealed")
	f, err := os.CreateTemp(t.TempDir(), "s")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	dir := filepath.Dir(filepath.Join(d.root, filepath.FromSlash(testKey)))

	if err := d.Put(t.Context(), testKey, f, int64(len(body)), digest); err != nil {
		t.Fatalf("put: %v", err)
	}

	synced = nil

	if err := d.Put(t.Context(), testKey, f, int64(len(body)), digest); !errors.Is(err, ErrObjectExists) {
		t.Fatalf("a retried put: %v, want ErrObjectExists", err)
	}

	if !slices.Contains(synced, dir) {
		t.Errorf("a retried put answered without syncing %s (synced %v)", dir, synced)
	}

	if err := d.Delete(t.Context(), testKey); err != nil {
		t.Fatalf("delete: %v", err)
	}

	synced = nil

	if err := d.Delete(t.Context(), testKey); err != nil {
		t.Fatalf("a retried delete: %v", err)
	}

	if !slices.Contains(synced, dir) {
		t.Errorf("a retried delete answered without syncing %s (synced %v)", dir, synced)
	}

	// A FAILED SYNC IS NO PROOF.
	d.inst.SyncDir = func(string) error { return errors.New("the disk is gone") }

	if err := d.Delete(t.Context(), testKey); err == nil {
		t.Error("a delete whose directory could not be synced was answered gone")
	}
}

// A LINK AMONG THE STORE'S DIRECTORIES IS NEVER FOLLOWED: a put, a read and a delete
// through a context's directory replaced by a link are each refused, and nothing is
// written where the link leads.
func TestALinkedDirectoryIsNeverFollowed(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "contexts")

	d, err := NewDirectory(root)
	if err != nil {
		t.Fatal(err)
	}

	elsewhere := t.TempDir()
	parts := strings.Split(testKey, "/")
	parent := filepath.Join(root, parts[0], parts[1])

	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, filepath.Join(parent, parts[2])); err != nil {
		t.Fatal(err)
	}

	f, err := os.CreateTemp(t.TempDir(), "s")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if _, err := f.WriteString("x"); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte("x"))

	if err := d.Put(t.Context(), testKey, f, 1, hex.EncodeToString(sum[:])); !errors.Is(err, ErrNotADirectory) {
		t.Errorf("a put through a linked directory: %v, want ErrNotADirectory", err)
	}

	if _, _, err := d.Get(t.Context(), testKey); !errors.Is(err, ErrNotADirectory) {
		t.Errorf("a read through a linked directory: %v, want ErrNotADirectory", err)
	}

	if err := d.Delete(t.Context(), testKey); !errors.Is(err, ErrNotADirectory) {
		t.Errorf("a delete through a linked directory: %v, want ErrNotADirectory", err)
	}

	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Errorf("something was written where the link leads: %v (%v)", entries, err)
	}
}

// A READ ANSWERS ONLY A DURABLE NAME: an object whose directory cannot be synced is not
// answered, since a version made READY on a name a crash would undo is lost; and a read
// past its caller's bound stops between reads.
func TestAReadAnswersOnlyADurableName(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	body := []byte("sealed")
	f, err := os.CreateTemp(t.TempDir(), "s")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(body)

	if err := d.Put(t.Context(), testKey, f, int64(len(body)), hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("put: %v", err)
	}

	sync := d.inst.SyncDir
	d.inst.SyncDir = func(string) error { return errors.New("the disk is gone") }

	if r, _, err := d.Get(t.Context(), testKey); err == nil || errors.Is(err, ErrNoSuchObject) {
		if r != nil {
			_ = r.Close()
		}

		t.Errorf("a read whose directory could not be synced: %v, want it refused", err)
	}

	d.inst.SyncDir = sync

	ctx, cancel := context.WithCancel(t.Context())

	r, _, err := d.Get(ctx, testKey)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	defer func() { _ = r.Close() }()

	cancel()

	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Errorf("a read past its caller's bound: %v, want context.Canceled", err)
	}
}

// A DISK THAT STALLS NEVER HOLDS ITS CALLER PAST ITS BOUND: a read, a put and a delete whose
// directory sync never returns each answer their context's end.
func TestAStalledDiskNeverHoldsItsCaller(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	body := []byte("sealed")
	f, err := os.CreateTemp(t.TempDir(), "s")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])

	if err := d.Put(t.Context(), testKey, f, int64(len(body)), digest); err != nil {
		t.Fatalf("put: %v", err)
	}

	// EVERY SYNC FROM HERE HELD until the test ends, released before its cleanups.
	stalled := make(chan struct{})
	defer close(stalled)

	d.inst.SyncDir = func(string) error {
		<-stalled

		return nil
	}

	for _, c := range []struct {
		name string
		op   func(context.Context) error
	}{
		{"a read", func(ctx context.Context) error {
			r, _, err := d.Get(ctx, testKey)
			if r != nil {
				_ = r.Close()
			}

			return err
		}},
		{"a put", func(ctx context.Context) error { return d.Put(ctx, testKey, f, int64(len(body)), digest) }},
		{"a delete", func(ctx context.Context) error { return d.Delete(ctx, testKey) }},
	} {
		name, op := c.name, c.op

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		answered := make(chan error, 1)

		go func() { answered <- op(ctx) }()

		select {
		case err := <-answered:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s on a stalled disk: %v, want its bound", name, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s on a stalled disk held its caller past its bound", name)
		}

		cancel()
	}
}
