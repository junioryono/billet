package guestclone

import (
	"context"
	"errors"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrNoFile is a path at which a commit holds no regular file: nothing, a directory, a
// link or a submodule.
var ErrNoFile = errors.New("guestclone: the commit holds no regular file at the path")

// MaxRead bounds a file ReadFile answers.
const MaxRead = maxStderr

// ReadFile answers the bytes of the regular file at name in commit, as the repository
// whose work tree is checkout stores them (#518): the blob git holds, never the work
// tree's file, which the repository's own attributes may have rewritten, and never what a
// link at name points to. git runs as the checkout's owner, reaching nothing, as every
// inspection here does. A file past MaxRead, and anything git could not answer, is an
// error; only a commit proved to hold no regular file there is ErrNoFile.
func ReadFile(ctx context.Context, checkout, commit, name string, opts Options) ([]byte, error) {
	if !canonicalCommit.MatchString(commit) || name == "" || path.Clean(name) != name ||
		strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || name == ".." {
		return nil, errors.New("guestclone: a file is read by a whole commit and a clean relative path")
	}

	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)

	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil {
		return nil, err
	}

	if st.Uid == 0 || st.Gid == 0 {
		return nil, errors.New("guestclone: git never runs as root")
	}

	r := runner{opts: opts, uid: st.Uid, gid: st.Gid}.at(checkout)

	ctx, cancel := context.WithTimeout(ctx, opts.bound())
	defer cancel()

	// NO REPLACE OBJECT AND NO ATTRIBUTE: what the commit stores, whatever refs/replace or the
	// repository's .gitattributes would have git show in its place.
	entry, err := r.quietOutput(ctx, checkout, "--no-replace-objects", "ls-tree", "-z", "--full-tree", commit,
		"--", name)
	if err != nil {
		return nil, err
	}

	// ONE ENTRY, A REGULAR FILE'S BLOB AT EXACTLY THE PATH ASKED: git answers nothing for a
	// path the commit does not hold, and a link (120000), a tree or a submodule is no file.
	entry, whole := strings.CutSuffix(entry, "\x00")
	if entry == "" {
		return nil, ErrNoFile
	}

	meta, named, ok := strings.Cut(entry, "\t")
	fields := strings.Fields(meta)

	if !whole || !ok || named != name || len(fields) != 3 || strings.Contains(named, "\x00") {
		return nil, errors.New("guestclone: git's listing of the commit is not one entry")
	}

	if (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return nil, ErrNoFile
	}

	if !canonicalCommit.MatchString(fields[2]) {
		return nil, errors.New("guestclone: git's listing names no whole object")
	}

	// ITS SIZE FIRST: git would read a blob of any size whole into its memory to pipe it.
	size, err := r.quietOutput(ctx, checkout, "--no-replace-objects", "cat-file", "-s", fields[2])
	if err != nil {
		return nil, err
	}

	if n, err := strconv.ParseInt(size, 10, 64); err != nil || n < 0 || n > MaxRead {
		return nil, errors.New("guestclone: the file is past its bound")
	}

	return r.rawOutput(ctx, checkout, "--no-replace-objects", "cat-file", "blob", fields[2])
}

// rawOutput runs git with args in dir and answers its standard output as written, an error
// past MaxRead or for anything it warned.
func (r runner) rawOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	home, done, err := r.home()
	if err != nil {
		return nil, err
	}
	defer done()

	var stdout, stderr boundedBuffer

	cmd := r.command(ctx, home, args...)
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, err
	}

	if stderr.b.Len() > 0 {
		return nil, errors.New("guestclone: git warned")
	}

	if stdout.over {
		return nil, errors.New("guestclone: the file is past its bound")
	}

	return stdout.b.Bytes(), nil
}
