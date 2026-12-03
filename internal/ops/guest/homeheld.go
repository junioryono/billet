package guest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// defaultHeldHome is where the receiver keeps the document it last mounted the owner's home
// from (#514): under /run, which is the guest's memory and never a disk, root's alone. An
// aborted suspend unmounted the home, and its VM runs on with the same compute and the same
// key, so the checkout service mounts it again from this, and no credential crosses the
// wire for it. A resume's guest is pushed its new compute's home, which replaces it.
//
// IT GIVES GUEST ROOT NOTHING IT DID NOT HAVE: root mounted the home with the same key, and
// can read it from the mount's own client.
const defaultHeldHome = "/run/billet/home"

const heldHomeDocument = "document"

// maxHeldHome bounds the document read back: a home's document is a few hundred bytes.
const maxHeldHome = 64 << 10

// heldHome is the directory the document is kept in, and the uid that must own it: root's,
// or a test's own.
type heldHome struct {
	dir string
	uid uint32
}

// hold keeps document, in a directory made 0700, replaced whole by a rename so a reader
// never sees half of one.
func (h heldHome) hold(document []byte) error {
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", h.dir, err)
	}

	if err := ownedDirectory(h.dir, h.uid); err != nil {
		return err
	}

	staged, err := os.CreateTemp(h.dir, ".document-*")
	if err != nil {
		return fmt.Errorf("stage the home's document: %w", err)
	}

	name := staged.Name()

	_, werr := staged.Write(document)
	cerr := staged.Close()

	if werr != nil || cerr != nil {
		_ = os.Remove(name)

		return fmt.Errorf("stage the home's document: %w", errors.Join(werr, cerr))
	}

	if err := os.Rename(name, filepath.Join(h.dir, heldHomeDocument)); err != nil {
		_ = os.Remove(name)

		return fmt.Errorf("keep the home's document: %w", err)
	}

	return nil
}

// document is the document kept, and false when none was ever kept.
func (h heldHome) document() ([]byte, bool, error) {
	if err := ownedDirectory(h.dir, h.uid); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}

	f, err := os.OpenFile(filepath.Join(h.dir, heldHomeDocument), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("open the home's document: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat the home's document: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxHeldHome {
		return nil, false, errors.New("the home's document is not a file of a document's size")
	}

	document := make([]byte, info.Size())
	if _, err := f.ReadAt(document, 0); err != nil {
		return nil, false, fmt.Errorf("read the home's document: %w", err)
	}

	return document, true, nil
}

// ownedDirectory refuses dir unless it is a directory, not a link, that uid owns and no one
// else may enter.
func ownedDirectory(dir string, uid uint32) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !info.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case !ok || st.Uid != uid:
		return fmt.Errorf("%s is not its owner's", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s may be entered by another than its owner", dir)
	}

	return nil
}
