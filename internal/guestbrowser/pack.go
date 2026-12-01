package guestbrowser

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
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

// packKind is whether name may be a directory, and whether a regular file: a listed
// file is a file, a tree's root and a directory on the way to anything saved are
// directories, inside a tree either, and anything else neither.
func packKind(name string) (bool, bool) {
	switch {
	case slices.Contains(packFiles, name):
		return false, true
	case slices.Contains(packTrees, name) || packAncestor(name):
		return true, false
	case packAllowed(name):
		return true, true
	default:
		return false, false
	}
}

// limitWriter refuses what would take w past n bytes.
type limitWriter struct {
	w io.Writer
	n int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.n {
		return 0, ErrPackTooLarge
	}

	n, err := l.w.Write(p)
	l.n -= int64(n)

	return n, err
}

// Pack writes the saved part of the profile under root to w as a gzip tar of at most
// MaxPack bytes: directories and regular files only, each of the kind its place on the
// allowlist names, each named as Unpack reads it, the files opened without following a
// link or waiting on one that is not a file, and each the only name of its file.
// Anything else in a saved place refuses the pack, since what it stands for would be
// missing from it or would not restore.
func Pack(root *os.Root, w io.Writer) error {
	return pack(root, w, maxProfile+tarOverhead)
}

// pack is Pack with the bound on the tar it writes, headers and all: the bound Unpack
// holds a pack to as it decompresses, so no pack is made that its restore would refuse.
func pack(root *os.Root, w io.Writer, expand int64) error {
	zw := gzip.NewWriter(&limitWriter{w: w, n: MaxPack})
	tw := tar.NewWriter(&limitWriter{w: zw, n: expand})

	var total int64

	entries := 0

	walk := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if name == "." {
			return nil
		}

		dir, file := packKind(name)
		if !dir && !file {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		entries++
		if entries > maxPackEntries {
			return ErrPackTooLarge
		}

		switch {
		case d.IsDir() && dir:
			if _, ok := packName(name+"/", tar.TypeDir); !ok {
				return ErrPackInvalid
			}

			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o700,
				ModTime: modTime(d)})
		case d.Type().IsRegular() && file:
			if _, ok := packName(name, tar.TypeReg); !ok {
				return ErrPackInvalid
			}
		default:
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

// packFile writes one regular file of at most budget bytes, opened without following a
// link or waiting on a FIFO and proved regular, and its file's only name, on the
// descriptor.
func packFile(root *os.Root, tw *tar.Writer, name string, budget int64) (int64, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || uint64(st.Nlink) != 1 {
		return 0, ErrPackInvalid
	}

	if info.Size() > budget {
		return 0, ErrPackTooLarge
	}

	// NO FORMAT NAMED: the writer chooses USTAR, its time to the second (Chrome reads no
	// file's time), and an extended header only for a name USTAR cannot hold.
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o600, Size: info.Size(),
		ModTime: info.ModTime()}); err != nil {
		return 0, err
	}

	// A FILE THAT GREW SINCE ITS STAT is written to the size the header promised; one
	// that shrank fails the copy, and so the pack.
	return io.CopyN(tw, f, info.Size())
}

func modTime(d fs.DirEntry) time.Time {
	if info, err := d.Info(); err == nil {
		return info.ModTime()
	}

	return time.Time{}
}

// countingReader bounds a stream at limit bytes: it hands on no byte past the bound,
// and once the stream has gone past it, every read after is refused, so a reader that
// forgives an error on a full read still meets one on its next.
type countingReader struct {
	r     io.Reader
	n     int64
	limit int64
	over  bool
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.over {
		return 0, ErrPackTooLarge
	}

	// ONE BYTE PAST THE BOUND IS ASKED FOR, to tell a stream that ends at the bound from
	// one that goes on.
	if room := c.limit - c.n + 1; int64(len(p)) > room {
		p = p[:room]
	}

	n, err := c.r.Read(p)

	if c.n+int64(n) > c.limit {
		c.over = true
		n = int(c.limit - c.n)
		c.n = c.limit

		return n, ErrPackTooLarge
	}

	c.n += int64(n)

	return n, err
}

// tarOverhead is what a pack's headers and padding may add to its files' bytes once
// decompressed: for each entry a header block, at most one of padding, and for a name
// USTAR cannot hold an extended header of a block and its record of a block more, with
// the end's blocks besides. Pack is held to the same bound as Unpack.
const tarOverhead = maxPackEntries*2048 + 1<<20

// errLocal marks a failure of the guest's own filesystem while restoring, which says
// nothing of the pack; errArchive marks a failure reading the pack.
var (
	errLocal   = errors.New("the guest's own filesystem")
	errArchive = errors.New("the pack")
)

// local is err marked as the guest's filesystem's.
func local(err error) error { return fmt.Errorf("%w: %w", errLocal, err) }

// archiveReader marks what fails reading the pack apart from what fails writing it.
type archiveReader struct{ r io.Reader }

func (a archiveReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("%w: %w", errArchive, err)
	}

	return n, err
}

// Unpack writes a pack read from r into the empty profile directory root, giving every
// entry to uid and gid (a negative uid leaves them the caller's). It refuses anything a
// Pack would not have written: a name that is not clean and relative, one off the
// allowlist or of another kind than its place names, a link, a device, a name twice
// (which the directory's or the file's own creation refuses), a size past the bounds,
// or bytes after the stream; a failure of the guest's own filesystem is ErrInternal. A
// refusal leaves a partial profile, which the caller removes.
func Unpack(r io.Reader, root *os.Root, uid, gid int) error {
	return unpack(r, root, uid, gid, MaxPack, maxProfile, maxProfile+tarOverhead)
}

// unpack is Unpack with its bounds: limit compressed bytes, profile bytes of files, and
// expand bytes of the tar they decompress to, headers and all.
func unpack(r io.Reader, root *os.Root, uid, gid int, limit, profile, expand int64) error {
	// ONE BUFFER, OURS, so whatever gzip read past its stream is still here to be found.
	buffered := bufio.NewReader(&countingReader{r: r, limit: limit})

	zr, err := gzip.NewReader(buffered)
	if err != nil {
		return packErr(err)
	}

	zr.Multistream(false)

	// BOUNDED BEFORE THE TAR READER, which reads extended headers inside Next: a small
	// stream may not expand without end before any entry is counted.
	tr := tar.NewReader(&countingReader{r: zr, limit: expand})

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
		if !ok || !packHeader(hdr) {
			return ErrPackInvalid
		}

		dir, file := packKind(name)

		switch {
		case hdr.Typeflag == tar.TypeDir && dir && hdr.Size == 0:
			if err := root.Mkdir(name, 0o700); err != nil {
				if shapeError(err) {
					return ErrPackInvalid
				}

				return packErr(local(err))
			}
		case hdr.Typeflag == tar.TypeReg && file:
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
				return packErr(local(err))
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

// packHeaderRecords are the extended header records Pack's writer may give an entry: a
// name USTAR cannot hold, and its times.
var packHeaderRecords = []string{"path", "mtime", "atime", "ctime"}

// packHeader says hdr is as Pack writes it: USTAR, or PAX for a name USTAR cannot hold
// (never GNU's, whose sparse members the reader hands on as regular files, nor a format
// it cannot tell); no extended record but packHeaderRecords (a PAX sparse member is
// one); no link name, owner or group; and the mode Pack gives its kind.
func packHeader(hdr *tar.Header) bool {
	if hdr.Format&(tar.FormatUSTAR|tar.FormatPAX) == 0 || hdr.Format&tar.FormatGNU != 0 {
		return false
	}

	mode := int64(0o600)
	if hdr.Typeflag == tar.TypeDir {
		mode = 0o700
	}

	if hdr.Linkname != "" || hdr.Uid != 0 || hdr.Gid != 0 || hdr.Uname != "" || hdr.Gname != "" || hdr.Mode != mode ||
		hdr.Devmajor != 0 || hdr.Devminor != 0 {
		return false
	}

	for key := range hdr.PAXRecords {
		if !slices.Contains(packHeaderRecords, key) {
			return false
		}
	}

	return true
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

	// A NAME A LATER PACK COULD NOT WALK IS REFUSED NOW: what restores must save again.
	if name == "" || len(name) > maxPackName || path.IsAbs(name) || path.Clean(name) != name ||
		name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\x00\\") || !fs.ValidPath(name) {
		return "", false
	}

	return name, true
}

// unpackFile writes exactly size bytes to a new file at name, which must not exist.
func unpackFile(root *os.Root, name string, r io.Reader, size int64) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if shapeError(err) {
			return ErrPackInvalid
		}

		return packErr(local(err))
	}

	_, copyErr := io.CopyN(f, archiveReader{r}, size)
	closeErr := f.Close()

	if copyErr != nil {
		if errors.Is(copyErr, errArchive) || errors.Is(copyErr, io.EOF) {
			return packErr(copyErr)
		}

		return packErr(local(copyErr))
	}

	if closeErr != nil {
		return packErr(local(closeErr))
	}

	return nil
}

// shapeError says err is what the pack's own names caused, not the guest's disk: a name
// twice, one under a name that is not a directory or not there, one too long.
func shapeError(err error) bool {
	return errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.ELOOP)
}

// packErr is err as a refusal: a bound's own, the guest's filesystem's as internal,
// and anything else as a pack that is not one.
func packErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrPackTooLarge):
		return ErrPackTooLarge
	case errors.Is(err, ErrInternal):
		return ErrInternal
	}

	if errors.Is(err, errLocal) {
		return ErrInternal
	}

	return ErrPackInvalid
}
