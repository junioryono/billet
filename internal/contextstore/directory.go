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

// path is where key's object is, after checking key is one billet makes.
func (d *Directory) path(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}

	return filepath.Join(d.root, filepath.FromSlash(key)), nil
}

// Put installs body at key, once: the digest it was given is checked as it is copied,
// and a file already at key is ErrObjectExists.
func (d *Directory) Put(_ context.Context, key string, body *os.File, size int64, sha256hex string) error {
	path, err := d.path(key)
	if err != nil {
		return err
	}

	if size <= 0 || size > MaxObject {
		return fmt.Errorf("contextstore: an object of %d bytes is outside 1 to %d", size, MaxObject)
	}

	dir := filepath.Dir(path)
	if err := d.inst.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("contextstore: create %s: %w", dir, err)
	}

	_, err = d.inst.InstallNew(dir, filepath.Base(path), 0o600, func(w io.Writer) error {
		h := sha256.New()

		n, err := io.Copy(io.MultiWriter(w, h), io.NewSectionReader(body, 0, size))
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
		return fmt.Errorf("%w: %s", ErrObjectExists, key)
	}

	return err
}

// Get opens key's file, which must be a regular file on an ordinary filesystem.
func (d *Directory) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	path, err := d.path(key)
	if err != nil {
		return nil, 0, err
	}

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, 0, fmt.Errorf("%w: %s", ErrNoSuchObject, key)
	case err != nil:
		return nil, 0, fmt.Errorf("contextstore: open %s: %w", key, err)
	case info.Size() > MaxObject:
		_ = f.Close()

		return nil, 0, fmt.Errorf("contextstore: %s is larger than %d bytes, which no version is", key, MaxObject)
	}

	return f, info.Size(), nil
}

// Delete removes key's file; one already gone is gone. The emptied directories above it
// are left, since a context's next version may be written there.
func (d *Directory) Delete(_ context.Context, key string) error {
	path, err := d.path(key)
	if err != nil {
		return err
	}

	err = os.Remove(path)

	switch {
	case err == nil:
		// THE REMOVAL ITSELF IS MADE DURABLE, so a crash cannot bring the file back.
		return d.inst.SyncDirectory(filepath.Dir(path))
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("contextstore: remove %s: %w", strings.TrimPrefix(path, d.root+"/"), err)
	}
}
