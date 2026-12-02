package contextstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// directorySlots bounds the operations a directory store has out at once. A DISK THAT
// STALLS HOLDS AN OPERATION'S GOROUTINE, NEVER ITS CALLER, and each such goroutine holds an
// OS thread in its syscall: past this many, an operation waits for a slot no longer than
// its caller's bound, so an hours-long stall costs threads it can count and a burst on a
// healthy disk only waits.
const directorySlots = 32

// Directory is a store in a directory on the control plane's own host: each object a
// file named for its key, installed durably and never replaced.
type Directory struct {
	root string
	inst durablefile.Installer

	slots chan struct{}
	// keys serialises the put and the delete of one key, striped, each stripe a one-slot
	// channel: a delete waits for a put of its key still out, and so never proves absent an
	// object a put will link after it. A WAIT FOR A STRIPE HEEDS ITS CALLER AND HOLDS NO I/O
	// SLOT, so one stuck key never takes the store's slots from every other key.
	keys [64]chan struct{}
}

// NewDirectory is the store under root, which must be a clean absolute path. It is
// created, private to the service account, when absent.
func NewDirectory(root string) (*Directory, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("contextstore: %q is not a clean absolute directory", root)
	}

	d := &Directory{root: root, slots: make(chan struct{}, directorySlots)}
	for i := range d.keys {
		d.keys[i] = make(chan struct{}, 1)
	}
	if err := d.inst.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("contextstore: create %s: %w", root, err)
	}

	return d, nil
}

// String names the directory.
func (d *Directory) String() string { return "contextstore.Directory{" + d.root + "}" }

// Identity is the directory's own name, which a version records it was kept in.
func (d *Directory) Identity() string { return "directory:" + d.root }

// path is where key's object is, after checking key is one billet makes.
func (d *Directory) path(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}

	return filepath.Join(d.root, filepath.FromSlash(key)), nil
}

// withKey runs op holding key's stripe and an I/O slot, and answers its error or ctx's once
// ctx ends first. The stripe is taken first, on the caller's goroutine and within its bound,
// and both are let go only when op returns, whether or not its caller is still there.
func (d *Directory) withKey(ctx context.Context, key string, op func() error) error {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	stripe := d.keys[h.Sum32()%uint32(len(d.keys))]

	select {
	case stripe <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	done := make(chan error, 1)

	if err := d.start(ctx, func() {
		defer func() { <-stripe }()

		done <- op()
	}); err != nil {
		<-stripe

		return err
	}

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ErrNotADirectory is a directory between the root and an object that is a link or not
// a directory at all: nothing is read, written or removed through it.
var ErrNotADirectory = errors.New("contextstore: a directory of the store is not one")

// checkTree refuses a link, or anything but a directory, among the directories between
// the root and path; one not there yet is no refusal. The root and every directory under
// it are this service's own, so a link among them is not one billet made.
func (d *Directory) checkTree(path string) error {
	rel, err := filepath.Rel(d.root, filepath.Dir(path))
	if err != nil {
		return err
	}

	at := d.root

	for _, part := range append([]string{""}, strings.Split(rel, string(filepath.Separator))...) {
		if part != "" {
			at = filepath.Join(at, part)
		}

		info, err := os.Lstat(at)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return fmt.Errorf("contextstore: inspect %s: %w", at, err)
		case !info.IsDir():
			return fmt.Errorf("%w: %s", ErrNotADirectory, at)
		}
	}

	return nil
}

// start runs op on a goroutine of its own, holding a slot until op returns, whether or not
// its caller is still there; it waits for a slot until ctx ends.
func (d *Directory) start(ctx context.Context, op func()) error {
	select {
	case d.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	go func() {
		defer func() { <-d.slots }()

		op()
	}()

	return nil
}

// Put installs body at key, once: the digest it was given is checked as it is copied,
// and a file already at key is ErrObjectExists, its directory synced first so the name a
// retry finds is one a crash keeps. A put its caller left still holds its key, so the key's
// delete waits for it (withKey).
func (d *Directory) Put(ctx context.Context, key string, body *os.File, size int64, sha256hex string) error {
	return d.withKey(ctx, key, func() error { return d.put(ctx, key, body, size, sha256hex) })
}

// put is Put on the caller's goroutine.
func (d *Directory) put(ctx context.Context, key string, body *os.File, size int64, sha256hex string) error {
	path, err := d.path(key)
	if err != nil {
		return err
	}

	if size <= 0 || size > MaxObject {
		return fmt.Errorf("contextstore: an object of %d bytes is outside 1 to %d", size, MaxObject)
	}

	// A PUT PAST ITS CALLER'S BOUND IS NOT MADE: a save failed meanwhile sweeps this key.
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := d.checkTree(path); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := d.inst.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("contextstore: create %s: %w", dir, err)
	}

	if err := d.checkTree(path); err != nil {
		return err
	}

	_, err = d.inst.InstallNew(dir, filepath.Base(path), 0o600, func(w io.Writer) error {
		h := sha256.New()

		n, err := io.Copy(io.MultiWriter(w, h), &heeding{ctx: ctx, r: io.NewSectionReader(body, 0, size)})
		if err != nil {
			return fmt.Errorf("contextstore: copy %s: %w", key, err)
		}

		// WHAT WAS COPIED IS WHAT WAS NAMED, or it is never installed.
		if n != size || hex.EncodeToString(h.Sum(nil)) != sha256hex {
			return fmt.Errorf("contextstore: %s is not the %d bytes its digest names", key, size)
		}

		return nil
	})

	if errors.Is(err, fs.ErrExist) {
		// AN EARLIER PUT'S NAME IS MADE DURABLE before it is answered: its link may be
		// visible and its directory's sync never done.
		if err := d.inst.SyncDirectory(dir); err != nil {
			return fmt.Errorf("contextstore: sync %s: %w", dir, err)
		}

		return fmt.Errorf("%w: %s", ErrObjectExists, key)
	}

	return err
}

// Get opens key's file, which must be a regular file on an ordinary filesystem. The
// opening and every read run on a slot of their own, so a disk that stalls in either holds
// that goroutine and never the caller, which its bound may release; a file opened after
// its caller left is closed.
func (d *Directory) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	path, err := d.path(key)
	if err != nil {
		return nil, 0, err
	}

	type opened struct {
		f    *os.File
		size int64
		err  error
	}

	done := make(chan opened, 1)

	if err := d.start(ctx, func() {
		f, size, err := d.open(path, key)
		done <- opened{f, size, err}
	}); err != nil {
		return nil, 0, err
	}

	select {
	case o := <-done:
		if o.err != nil {
			return nil, 0, o.err
		}

		return &heedingFile{d: d, ctx: ctx, f: o.f}, o.size, nil
	case <-ctx.Done():
		go func() {
			if o := <-done; o.f != nil {
				_ = o.f.Close()
			}
		}()

		return nil, 0, ctx.Err()
	}
}

// open opens key's file at path and makes its name durable, as Get answers it.
func (d *Directory) open(path, key string) (*os.File, int64, error) {
	if err := d.checkTree(path); err != nil {
		return nil, 0, err
	}

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, 0, fmt.Errorf("%w: %s", ErrNoSuchObject, key)
	case err != nil:
		return nil, 0, fmt.Errorf("contextstore: open %s: %w", key, err)
	case info.Size() <= 0 || info.Size() > MaxObject:
		_ = f.Close()

		return nil, 0, fmt.Errorf("%w: %s is %d bytes", ErrNotAVersion, key, info.Size())
	}

	// ONLY A DURABLE NAME IS ANSWERED: an earlier put may have linked it and never synced its
	// directory, and a version made READY on a name a crash would undo is lost.
	dir := filepath.Dir(path)
	if err := d.inst.SyncDirectory(dir); err != nil {
		_ = f.Close()

		return nil, 0, fmt.Errorf("contextstore: sync %s before reading %s: %w", dir, key, err)
	}

	return f, info.Size(), nil
}

// syncNearest makes a removal under dir durable: dir, or, when dir is gone, the nearest
// directory above it that is there, and then every directory above that up to the root, so a
// directory put back by a crash, or one standing where another was, can bring back no entry
// for the object. No directory synced is no proof.
func (d *Directory) syncNearest(dir string) error {
	at := dir

	for {
		err := d.inst.SyncDirectory(at)

		switch {
		case err == nil:
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("contextstore: sync %s: %w", at, err)
		case at == d.root || filepath.Dir(at) == at:
			return fmt.Errorf("contextstore: no directory of %s could be synced: %w", dir, err)
		default:
			at = filepath.Dir(at)

			continue
		}

		break
	}

	// THE DIRECTORIES NAMING IT, up to the root: each holds the entry a crash would restore.
	for at != d.root && filepath.Dir(at) != at {
		at = filepath.Dir(at)

		if err := d.inst.SyncDirectory(at); err != nil {
			return fmt.Errorf("contextstore: sync %s: %w", at, err)
		}
	}

	return nil
}

// heeding reads r until ctx ends, so a copy held at a slow disk stops at its caller's bound
// between reads.
type heeding struct {
	ctx context.Context //nolint:containedctx // a reader has no other way to be told its bound
	r   io.Reader
}

func (h *heeding) Read(p []byte) (int, error) {
	if err := h.ctx.Err(); err != nil {
		return 0, err
	}

	return h.r.Read(p)
}

// heedingFile is an object read until its caller's context ends, each read on a slot of its
// own into a buffer of its own: a read a stalled disk holds is left to its goroutine, and
// what it reads later reaches no caller.
type heedingFile struct {
	d   *Directory
	ctx context.Context //nolint:containedctx // a reader has no other way to be told its bound
	f   *os.File
}

func (h *heedingFile) Read(p []byte) (int, error) {
	if err := h.ctx.Err(); err != nil {
		return 0, err
	}

	type read struct {
		n   int
		err error
	}

	buf := make([]byte, len(p))
	done := make(chan read, 1)

	if err := h.d.start(h.ctx, func() {
		n, err := h.f.Read(buf)
		done <- read{n, err}
	}); err != nil {
		return 0, err
	}

	select {
	case r := <-done:
		return copy(p, buf[:r.n]), r.err
	case <-h.ctx.Done():
		return 0, h.ctx.Err()
	}
}

// Close lets the file go off its caller: a read-only descriptor has nothing to flush, and a
// close a stalled disk holds would hold its caller.
func (h *heedingFile) Close() error {
	// ALWAYS OFF ITS CALLER: on darwin a descriptor opened non-blocking waits in its close for a
	// read still out on it, which a stalled disk holds. One goroutine a reader, as many as the
	// reads that ever answered, never more.
	go func() { _ = h.f.Close() }()

	return nil
}

// Delete removes key's file; one already gone is gone. The emptied directories above it
// are left, since a context's next version may be written there. It waits for a put of its
// key still out (withKey), so a removal it answers is never undone by that put's link.
func (d *Directory) Delete(ctx context.Context, key string) error {
	return d.withKey(ctx, key, func() error {
		return d.remove(ctx, key)
	})
}

// remove is Delete on the caller's goroutine. A DELETE ITS CALLER LEFT IS NOT MADE: it was
// answered could-not-tell, and a later sweep asks again; one whose unlink began finishes its
// directory's sync.
func (d *Directory) remove(ctx context.Context, key string) error {
	path, err := d.path(key)
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := d.checkTree(path); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	err = os.Remove(path)

	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		// THE REMOVAL IS MADE DURABLE, an earlier one's too, whose unlink a retry finds
		// done and whose sync may not be: until then a crash can bring the file back.
		return d.syncNearest(dir)
	default:
		return fmt.Errorf("contextstore: remove %s: %w", strings.TrimPrefix(path, d.root+"/"), err)
	}
}
