package guestbrowser

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A PROFILE IS PACKED BY ALLOWLIST. What is saved is named here, by the path Chrome
// keeps it at under the user data directory (Chrome 158 on Linux, measured 2026-12-01),
// and nothing else is: not Login Data, not Web Data (autofill addresses and cards), not
// history, not a cache, and not anything a later Chrome adds that is not listed.
//
// ScriptCache is a service worker's registered scripts, which its registration needs:
// restored without it, an offline registration was dropped, and with it the worker ran
// and controlled its page (measured). CacheStorage, the worker's own response cache, is
// never saved.
var (
	packFiles = []string{
		"Default/Cookies",
		"Default/Network Persistent State",
		"Default/Preferences",
		"Default/TransportSecurity",
	}
	packTrees = []string{
		"Default/IndexedDB",
		"Default/Local Storage/leveldb",
		"Default/Service Worker/Database",
		"Default/Service Worker/ScriptCache",
		"Default/Session Storage",
	}
	// treeSkipped are names inside a tree that are a database's lock and diagnostic
	// log, never its data; Chrome makes them again.
	treeSkipped = []string{"LOCK", "LOG", "LOG.old"}
)

// The bounds of a pack. MaxPack is the compressed stream either half accepts;
// maxProfile is what one may unpack to, so a small pack cannot fill a guest.
const (
	MaxPack        = 256 << 20
	maxProfile     = 1 << 30
	maxPackEntries = 100_000
	maxPackName    = 1024
)

// packAllowed reports whether name, a cleaned slash path under the profile, is saved:
// a listed file, or anything in a listed tree but its lock and log.
func packAllowed(name string) bool {
	if slices.Contains(packFiles, name) {
		return true
	}

	for _, tree := range packTrees {
		if name == tree {
			return true
		}

		if rest, ok := strings.CutPrefix(name, tree+"/"); ok && rest != "" {
			return !slices.Contains(treeSkipped, path.Base(name))
		}
	}

	return false
}

// packAncestor reports whether name is a directory on the way to something saved.
func packAncestor(name string) bool {
	for _, p := range slices.Concat(packFiles, packTrees) {
		if strings.HasPrefix(p, name+"/") {
			return true
		}
	}

	return false
}

// Pack writes the saved part of the profile under root to w as a gzip tar: directories
// and regular files only, each named by its slash path, the files read without
// following a link. A link or anything else that is not a file inside a saved tree
// refuses the pack, since what it stands for would be missing from it.
func Pack(root *os.Root, w io.Writer) error {
	zw := gzip.NewWriter(w)
	tw := tar.NewWriter(zw)

	var total int64

	entries := 0

	walk := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if name == "." {
			return nil
		}

		saved, ancestor := packAllowed(name), packAncestor(name)
		if !saved && !ancestor {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		entries++
		if entries > maxPackEntries || len(name) > maxPackName {
			return ErrPackTooLarge
		}

		switch {
		case d.IsDir():
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o700,
				ModTime: modTime(d), Format: tar.FormatPAX})
		case !saved:
			return nil
		case !d.Type().IsRegular():
			return ErrPackInvalid
		}

		n, err := packFile(root, tw, name, maxProfile-total)
		total += n

		return err
	})

	if walk != nil {
		return walk
	}

	if err := tw.Close(); err != nil {
		return err
	}

	return zw.Close()
}

// packFile writes one regular file, opened without following a link and proved regular
// on the descriptor, of at most budget bytes.
func packFile(root *os.Root, tw *tar.Writer, name string, budget int64) (int64, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	if !info.Mode().IsRegular() {
		return 0, ErrPackInvalid
	}

	if info.Size() > budget {
		return 0, ErrPackTooLarge
	}

	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o600, Size: info.Size(),
		ModTime: info.ModTime(), Format: tar.FormatPAX}); err != nil {
		return 0, err
	}

	// A FILE THAT GREW SINCE ITS STAT is written to the size the header promised; one
	// that shrank fails the copy, and so the pack.
	n, err := io.CopyN(tw, f, info.Size())

	return n, err
}

func modTime(d fs.DirEntry) time.Time {
	if info, err := d.Info(); err == nil {
		return info.ModTime()
	}

	return time.Time{}
}

// countingReader counts what has been read through it, to bound a compressed stream.
type countingReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)

	if c.n > c.limit {
		return n, ErrPackTooLarge
	}

	return n, err
}

// Unpack writes a pack read from r into the empty profile directory root, giving every
// entry to uid and gid (a negative uid leaves them the caller's). It refuses anything a
// Pack would not have written: a name that is not clean and relative, one off the
// allowlist, a link, a device, a duplicate, a size past the bounds, or bytes after the
// stream. A refusal leaves a partial profile, which the caller removes.
func Unpack(r io.Reader, root *os.Root, uid, gid int) error {
	return unpack(r, root, uid, gid, MaxPack, maxProfile)
}

// unpack is Unpack with its bounds: limit compressed bytes, profile unpacked.
func unpack(r io.Reader, root *os.Root, uid, gid int, limit, profile int64) error {
	// ONE BUFFER, OURS, so whatever gzip read past its stream is still here to be found.
	buffered := bufio.NewReader(&countingReader{r: r, limit: limit})

	zr, err := gzip.NewReader(buffered)
	if err != nil {
		return packErr(err)
	}

	zr.Multistream(false)

	tr := tar.NewReader(zr)

	var total int64

	for entries := 0; ; entries++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return packErr(err)
		}

		if entries >= maxPackEntries {
			return ErrPackTooLarge
		}

		name, ok := packName(hdr.Name, hdr.Typeflag)
		if !ok {
			return ErrPackInvalid
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if !packAllowed(name) && !packAncestor(name) {
				return ErrPackInvalid
			}

			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return packErr(err)
			}

			if info, err := root.Lstat(name); err != nil || !info.IsDir() {
				return ErrPackInvalid
			}
		case tar.TypeReg:
			if !packAllowed(name) {
				return ErrPackInvalid
			}

			if hdr.Size < 0 || hdr.Size > profile-total {
				return ErrPackTooLarge
			}

			total += hdr.Size

			if err := unpackFile(root, name, tr, hdr.Size); err != nil {
				return err
			}
		default:
			return ErrPackInvalid
		}

		if uid >= 0 {
			if err := root.Lchown(name, uid, gid); err != nil {
				return packErr(err)
			}
		}

		if !hdr.ModTime.IsZero() {
			_ = root.Chtimes(name, hdr.ModTime, hdr.ModTime) //nolint:errcheck // a time Chrome does not read
		}
	}

	// NOTHING AFTER THE ONE STREAM: a pack is exactly what a Pack wrote. One byte is
	// enough to tell, and all that is read.
	if n, err := io.CopyN(io.Discard, zr, 1); !errors.Is(err, io.EOF) || n != 0 {
		return ErrPackInvalid
	}

	if _, err := buffered.ReadByte(); !errors.Is(err, io.EOF) {
		return ErrPackInvalid
	}

	return packErr(zr.Close())
}

// packName is a tar name as the clean relative path Pack writes, a directory's without
// its trailing slash.
func packName(name string, typ byte) (string, bool) {
	if typ == tar.TypeDir {
		trimmed, ok := strings.CutSuffix(name, "/")
		if !ok {
			return "", false
		}

		name = trimmed
	}

	if name == "" || len(name) > maxPackName || path.IsAbs(name) || path.Clean(name) != name ||
		name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\x00\\") {
		return "", false
	}

	return name, true
}

// unpackFile writes exactly size bytes to a new file at name, which must not exist.
func unpackFile(root *os.Root, name string, r io.Reader, size int64) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return ErrPackInvalid
	}

	_, copyErr := io.CopyN(f, r, size)
	closeErr := f.Close()

	if copyErr != nil {
		return packErr(copyErr)
	}

	return packErr(closeErr)
}

// packErr is err as a refusal of the pack, keeping a bound's own refusal.
func packErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrPackTooLarge):
		return ErrPackTooLarge
	default:
		return ErrPackInvalid
	}
}
