package contextstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

	// EVERY SYNC FROM HERE HELD until the test ends, then released and every operation still
	// out joined, before the temporary directories are removed.
	stalled := make(chan struct{})

	t.Cleanup(func() {
		close(stalled)

		for deadline := time.Now().Add(30 * time.Second); len(d.slots) > 0; {
			if time.Now().After(deadline) {
				t.Error("the operations a stalled disk held never returned once it let go")

				return
			}

			time.Sleep(10 * time.Millisecond)
		}
	})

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

// A READ A STALLED DISK HOLDS AFTER THE OBJECT OPENED never holds its caller: the read
// answers its bound, and what the held read returns later reaches no one.
func TestAReadStalledAfterItsOpenAnswersItsBound(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	// A PIPE NOTHING WRITES: its read blocks as a stalled disk's does.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = w.Close(); _ = r.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	held := &heedingFile{d: d, ctx: ctx, f: r}
	answered := make(chan error, 1)

	go func() {
		_, err := held.Read(make([]byte, 16))
		answered <- err
	}()

	select {
	case err := <-answered:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a stalled read: %v, want its bound", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a stalled read held its caller past its bound")
	}
}

// A DELETE WAITS FOR A PUT OF ITS KEY STILL OUT, so it never proves absent an object that
// put links after it: held, it answers its bound, never gone; once the put is done, it
// removes what the put kept.
func TestADeleteWaitsForAPutOfItsKey(t *testing.T) {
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

	t.Cleanup(func() { _ = f.Close() })

	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(body)

	// THE PUT HELD IN ITS DIRECTORY'S SYNC, holding its key; every later sync answers at
	// once, so only the key's lock can keep a delete from proving the object gone.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	var syncs atomic.Int64

	d.inst.SyncDir = func(string) error {
		if syncs.Add(1) > 1 {
			return nil
		}

		entered <- struct{}{}

		<-release

		return nil
	}

	put := make(chan error, 1)

	go func() {
		put <- d.Put(context.WithoutCancel(t.Context()), testKey, f, int64(len(body)), hex.EncodeToString(sum[:]))
	}()

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the put never reached its sync")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if err := d.Delete(ctx, testKey); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a delete beside a put of its key still out: %v, want its bound, never gone", err)
	}

	// MANY DELETES WAITING ON THAT ONE KEY HOLD NO SLOT: only the put does, and another key
	// is reached.
	for range 2 * directorySlots {
		short, stop := context.WithTimeout(t.Context(), time.Millisecond)
		err := d.Delete(short, testKey)

		stop()

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a delete waiting on a stuck key: %v, want its bound", err)
		}
	}

	if held := len(d.slots); held != 1 {
		t.Errorf("deletes waiting on a stuck key hold %d slots, want the put's alone", held)
	}

	other := strings.Replace(testKey, "dddd", "eeee", 1)
	if _, _, err := d.Get(t.Context(), other); !errors.Is(err, ErrNoSuchObject) {
		t.Errorf("another key beside a stuck one: %v, want it reached", err)
	}

	close(release)

	if err := <-put; err != nil {
		t.Fatalf("put: %v", err)
	}

	// THE DELETE THAT GAVE UP REMOVED NOTHING once the key was free: once every operation
	// still out has returned, the object is there.
	for deadline := time.Now().Add(30 * time.Second); len(d.slots) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the delete that gave up never returned")
		}
	}

	if r, _, err := d.Get(t.Context(), testKey); err != nil {
		t.Fatalf("after a delete that gave up, the put's object reads %v", err)
	} else {
		_ = r.Close()
	}

	if err := d.Delete(t.Context(), testKey); err != nil {
		t.Fatalf("a delete once the put was done: %v", err)
	}

	if _, _, err := d.Get(t.Context(), testKey); !errors.Is(err, ErrNoSuchObject) {
		t.Errorf("after the delete the object reads %v, want ErrNoSuchObject", err)
	}
}

// A STORE WHOSE EVERY SLOT IS HELD STARTS NOTHING MORE: an operation waits for a slot no
// longer than its caller's bound, never another goroutine left in a stalled syscall, and
// one asked once a slot frees is carried out.
func TestAStoreWithEverySlotHeldWaitsOnlyItsBound(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	for range directorySlots {
		d.slots <- struct{}{}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, _, err := d.Get(ctx, testKey); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a read on a full store: %v, want its bound", err)
	}

	if err := d.Delete(ctx, testKey); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a delete on a full store: %v, want its bound", err)
	}

	// A SLOT FREED UNDER A READ ALREADY WAITING is taken by it, well within its bound.
	waiting, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()

	answered := make(chan error, 1)
	began := time.Now()

	go func() {
		_, _, err := d.Get(waiting, testKey)
		answered <- err
	}()

	time.Sleep(50 * time.Millisecond)
	<-d.slots

	if err := <-answered; !errors.Is(err, ErrNoSuchObject) || time.Since(began) > 10*time.Second {
		t.Errorf("a read waiting as a slot freed: %v after %s, want it carried out at once", err, time.Since(began))
	}
}

// AN EMPTY FILE AT A KEY IS NO VERSION: the directory says so as ErrNotAVersion, a proof
// about that object, never absence and never a read that failed.
func TestAnEmptyFileAtAKeyIsNoVersion(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(d.root, filepath.FromSlash(testKey))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	r, _, err := d.Get(t.Context(), testKey)
	if r != nil {
		_ = r.Close()
	}

	if !errors.Is(err, ErrNotAVersion) {
		t.Errorf("an empty file at a key: %v, want ErrNotAVersion", err)
	}
}

// A DELETE ITS CALLER LEFT REMOVES NOTHING, before its walk as after it; and one whose
// directory is gone syncs the nearest directory above it that is there, refusing when none
// can be.
func TestADeleteIsMadeOnlyForACallerStillThereAndProvedDurable(t *testing.T) {
	t.Parallel()

	d, err := NewDirectory(filepath.Join(t.TempDir(), "contexts"))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(d.root, filepath.FromSlash(testKey))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}

	left, cancel := context.WithCancel(t.Context())
	cancel()

	if err := d.remove(left, testKey); !errors.Is(err, context.Canceled) {
		t.Errorf("a delete its caller left: %v, want its caller's end", err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a delete its caller left removed the object: %v", err)
	}

	// ITS DIRECTORY GONE, the nearest one there is synced.
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}

	var synced []string

	d.inst.SyncDir = func(dir string) error {
		synced = append(synced, dir)

		if _, err := os.Stat(dir); err != nil {
			return err
		}

		return nil
	}

	if err := d.remove(t.Context(), testKey); err != nil {
		t.Fatalf("a delete under a directory that is gone: %v", err)
	}

	// THE NEAREST ONE THERE, then every one above it up to the root.
	// IN ORDER: the object's directory, gone; the nearest one there; each one above it; the root.
	gone := filepath.Dir(path)
	want := []string{gone, filepath.Dir(gone), filepath.Dir(filepath.Dir(gone)), d.root}

	if !slices.Equal(synced, want) {
		t.Errorf("a delete under a directory that is gone synced %v, want %v", synced, want)
	}

	// A ROOT THAT CANNOT BE SYNCED is no proof either.
	d.inst.SyncDir = func(dir string) error {
		if dir == d.root {
			return errors.New("the disk is gone")
		}

		if _, err := os.Stat(dir); err != nil {
			return err
		}

		return nil
	}

	if err := d.remove(t.Context(), testKey); err == nil {
		t.Error("a delete whose root could not be synced was answered gone")
	}

	// NOTHING THERE TO SYNC is no proof.
	d.inst.SyncDir = func(string) error { return fs.ErrNotExist }

	if err := d.remove(t.Context(), testKey); err == nil {
		t.Error("a delete no directory could be synced for was answered gone")
	}
}

// A STORE ROOTED AT / proves a delete as any other does: under a directory that is not
// there, the root itself is synced, and the walk ends at it.
func TestADeleteInAStoreRootedAtSlashEnds(t *testing.T) {
	t.Parallel()

	d := &Directory{root: "/", slots: make(chan struct{}, directorySlots)}
	for i := range d.keys {
		d.keys[i] = make(chan struct{}, 1)
	}

	var synced []string

	d.inst.SyncDir = func(dir string) error {
		if slices.Contains(synced, "/") && dir == "/" {
			t.Fatal("/ was synced twice: the walk does not end at it")
		}

		synced = append(synced, dir)

		if dir == "/" {
			return nil
		}

		return fs.ErrNotExist
	}

	// THE WALK ALONE, on no real directory: nothing is removed from this host's /.
	object := string(filepath.Separator) + filepath.FromSlash(testKey)

	if err := d.syncNearest(filepath.Dir(object)); err != nil {
		t.Fatalf("a delete under / whose directories are not there: %v", err)
	}

	// THE OBJECT'S DIRECTORY, EACH ONE ABOVE IT, THEN /, ONCE.
	want := []string{filepath.Dir(object), filepath.Dir(filepath.Dir(object)),
		filepath.Dir(filepath.Dir(filepath.Dir(object))), "/"}
	if !slices.Equal(synced, want) {
		t.Errorf("a delete under / synced %v, want %v", synced, want)
	}
}
