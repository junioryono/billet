package contextstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// Directory is a store in a directory on the control plane's own host: each object a
// file named for its key, installed durably and never replaced.
type Directory struct {
	root string
	inst durablefile.Installer
}

// NewDirectory is the store under root, which must be a clean absolute path. It is
// created, private to the service account, when absent.
func NewDirectory(root string) (*Directory, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, fmt.Errorf("contextstore: %q is not a clean absolute directory", root)
	}

	d := &Directory{root: root}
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

// Put installs body at key, once: the digest it was given is checked as it is copied,
// and a file already at key is ErrObjectExists, its directory synced first so the name a
// retry finds is one a crash keeps.
func (d *Directory) Put(ctx context.Context, key string, body *os.File, size int64, sha256hex string) error {
	return untilDone(ctx, func() error { return d.put(ctx, key, body, size, sha256hex) })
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

// Get opens key's file, which must be a regular file on an ordinary filesystem.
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

	// A DISK THAT STALLS HOLDS THIS GOROUTINE, NEVER ITS CALLER, whose bound may release a
	// session; a file it opens after its caller left is closed.
	done := make(chan opened, 1)

	go func() {
		f, size, err := d.open(path, key)
		done <- opened{f, size, err}
	}()

	select {
	case o := <-done:
		if o.err != nil {
			return nil, 0, o.err
		}

		return &heedingFile{heeding: heeding{ctx: ctx, r: o.f}, f: o.f}, o.size, nil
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

// untilDone answers op's error, or ctx's once ctx ends first. A DISK THAT STALLS HOLDS THE
// OPERATION'S GOROUTINE, NEVER ITS CALLER: a put it finishes later is an object a failed
// version's sweep removes, and a delete it finishes later was never answered gone.
func untilDone(ctx context.Context, op func() error) error {
	done := make(chan error, 1)

	go func() { done <- op() }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// heeding reads r until ctx ends, so a copy or a read-back held at a slow disk stops at
// its caller's bound between reads.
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

// heedingFile is an object read until its caller's context ends.
type heedingFile struct {
	heeding

	f *os.File
}

func (h *heedingFile) Close() error { return h.f.Close() }

// Delete removes key's file; one already gone is gone. The emptied directories above it
// are left, since a context's next version may be written there.
func (d *Directory) Delete(ctx context.Context, key string) error {
	return untilDone(ctx, func() error { return d.remove(key) })
}

// remove is Delete on the caller's goroutine.
func (d *Directory) remove(key string) error {
	path, err := d.path(key)
	if err != nil {
		return err
	}

	if err := d.checkTree(path); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	err = os.Remove(path)

	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		// THE REMOVAL IS MADE DURABLE, an earlier one's too, whose unlink a retry finds
		// done and whose sync may not be: until then a crash can bring the file back.
		if err := d.inst.SyncDirectory(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("contextstore: sync %s: %w", dir, err)
		}

		return nil
	default:
		return fmt.Errorf("contextstore: remove %s: %w", strings.TrimPrefix(path, d.root+"/"), err)
	}
}
