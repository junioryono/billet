package guestclone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

// maxForkDepth bounds how deep a view's tree is copied: each level holds two descriptors
// open, and a checkout deeper than this is no checkout a person works in.
const maxForkDepth = 256

// maxForkEntries bounds how many entries one directory of a view may hold, read in
// batches, so a directory wider than any checkout's is refused rather than held whole.
const maxForkEntries = 1 << 20

// maxLinkTarget bounds a symbolic link's text, as the kernel bounds a path.
const maxLinkTarget = 4096

// errViewUnsafe is a view holding what a copy refuses (ViewUnsafe).
var errViewUnsafe = errors.New("guestclone: the view holds what a copy refuses")

// errViewRead is a read of the view that failed (ViewUnreadable).
var errViewRead = errors.New("guestclone: the view could not be read")

// Fork copies the checkout the view at view holds into checkout, the root of the fork's
// own checkout filesystem, as the account that owns that root, leaves the copy on
// req.Branch, and answers what became of it (#1150).
//
// WHAT THE CHECKOUT HOLDS DECIDES, as for a clone: a root holding a .git directory whose
// HEAD names the branch is answered copied without copying again, since its owner may
// have worked in it since; one holding an earlier copy that never finished is left as it
// is (Interrupted), and one holding anything else is NotEmpty.
//
// THE VIEW IS READ BY DESCRIPTOR, FOLLOWING NOTHING: every directory is opened beneath its
// parent's descriptor, no link is followed, a link is copied as its text, nothing on
// another filesystem is entered, and no inode is shared with the view. A socket or a FIFO
// is left out, as nothing a copy can carry, and a device file refuses the view. Every
// file is its checkout's owner's, its mode kept without setuid or setgid.
//
// GIT RUNS AS THE OWNER, REACHING NOTHING, with no hook, fsmonitor or filter: the copy's
// repository is refused unless it is plain (plainGitDir) and git finds every object its
// refs reach, then HEAD is moved to the new branch at the copied commit by update-ref and
// symbolic-ref, which touch no file of the worktree, and every push refspec is removed, so
// nothing the source pushed to is aimed at. All of it while the copy is staged; only then
// is it moved into place, .git last.
func Fork(ctx context.Context, req ForkRequest, view, checkout string, opts Options) Outcome {
	if err := req.Check(); err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}

	// AN ABSOLUTE CHECKOUT, since git reads its configuration from the root.
	if !filepath.IsAbs(checkout) {
		return Outcome{State: Refused, Reason: Failed}
	}

	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return Outcome{State: Refused, Reason: Failed}
	}
	defer unix.Close(root)

	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil || st.Uid == 0 || st.Gid == 0 {
		return Outcome{State: Refused, Reason: Failed}
	}

	r := runner{opts: opts, uid: st.Uid, gid: st.Gid}

	ctx, cancel := context.WithTimeout(ctx, opts.bound())
	defer cancel()

	branch := "refs/heads/" + req.Branch

	switch state, err := checkoutState(root); {
	case err != nil:
		return Outcome{State: Refused, Reason: Failed}
	case state == holdsRepository:
		if staged, err := stagedRepository(root); err != nil || staged {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		_ = unix.Unlinkat(root, stagingName, unix.AT_REMOVEDIR) //nolint:errcheck // whatever it holds stays

		if err := syncFilesystem(root); err != nil {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		// THE ROOT'S REPOSITORY IS THE COPY ONLY BY ITS HEAD, the branch the copy was left
		// on, and only a plain one.
		ours, err := retryInspection(ctx, func() (bool, error) {
			plain, err := plainGitDir(root)
			if err != nil || !plain {
				return false, err
			}

			target, err := r.at(checkout).quietOutput(ctx, checkout, "symbolic-ref", "--no-recurse", "-q", "HEAD")
			if exitCode(err) == 1 {
				return false, nil
			}

			return target == branch, err
		})

		switch {
		case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
			return Outcome{State: Refused, Reason: TimedOut}
		case err != nil:
			return Outcome{State: Refused, Reason: Failed}
		case !ours:
			return Outcome{State: Refused, Reason: NotEmpty}
		}

		return r.at(checkout).forked(ctx, checkout)
	case state == holdsStaging:
		return Outcome{State: Refused, Reason: Interrupted}
	case state == holdsOther:
		return Outcome{State: Refused, Reason: NotEmpty}
	}

	// THE VIEW, READ BEFORE ANYTHING IS MADE: a view that holds no plain repository at its
	// root is refused with the checkout left as it was.
	src, err := openDir(unix.AT_FDCWD, view)
	if err != nil {
		return Outcome{State: Refused, Reason: ViewUnreadable}
	}
	defer unix.Close(src)

	var viewRoot unix.Stat_t
	if err := unix.Fstat(src, &viewRoot); err != nil {
		return Outcome{State: Refused, Reason: ViewUnreadable}
	}

	if reason := viewRepository(src); reason != "" {
		return Outcome{State: Refused, Reason: reason}
	}

	// THE STAGING DIRECTORY IS THIS COPY'S OWN, ROOT'S UNTIL THE COPY IS WHOLE: nothing of the
	// owner's runs yet, and nothing but this process writes in it before git does.
	if err := unix.Mkdirat(root, stagingName, 0o700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		return Outcome{State: Refused, Reason: Failed}
	}

	var made unix.Stat_t
	if err := unix.Fstatat(root, stagingName, &made, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return Outcome{State: Refused, Reason: Interrupted}
	}

	refuse := refuser(ctx, root, made, st)

	dst, err := openDir(root, stagingName)
	if err != nil {
		// NOT PROVED THIS COPY'S, SO NOT REMOVED: read as interrupted.
		return Outcome{State: Refused, Reason: Interrupted}
	}
	defer unix.Close(dst)

	// THIS PROCESS'S OWN, AND ITS ALONE, by the descriptor it copies through: its owner and
	// mode, and the inode made, so a directory put in its place before it was opened is
	// never written in.
	var opened unix.Stat_t
	if err := unix.Fstat(dst, &opened); err != nil || opened.Ino != made.Ino || devOf(&opened) != devOf(&made) ||
		opened.Uid != uint32(os.Geteuid()) || permOf(&opened) != 0o700 {
		// NOT PROVED THIS COPY'S, SO NOT REMOVED: it is left as it is, read as interrupted.
		return Outcome{State: Refused, Reason: Interrupted}
	}

	c := copier{uid: int(st.Uid), gid: int(st.Gid), dev: devOf(&viewRoot)}

	if err := c.tree(ctx, src, dst, 0, true); err != nil {
		return refuse(copyReason(ctx, err))
	}

	if err := unix.Fchown(dst, int(st.Uid), int(st.Gid)); err != nil && os.Geteuid() == 0 {
		return refuse(Failed)
	}

	// THE COPY'S REPOSITORY, JUDGED AS IT LIES, before git reads it: plain, and holding no
	// worktree configuration but a regular file, since a link there may name what is read
	// only once the copy is published.
	switch plain, err := plainGitDir(dst); {
	case err != nil:
		return refuse(Failed)
	case !plain:
		return refuse(ViewUnsafe)
	}

	switch regular, err := regularIfAny(dst, ".git", "config.worktree"); {
	case err != nil:
		return refuse(Failed)
	case !regular:
		return refuse(ViewUnsafe)
	}

	staging := checkout + "/" + stagingName
	rs := r.at(staging)

	// WHAT THE REPOSITORY'S CONFIGURATION WOULD HAVE GIT OPEN OR RUN REFUSES THE VIEW BEFORE
	// GIT READS THE REPOSITORY: an include of any kind, a hook configured by name, and a
	// skip list fsck reads by its path. Each file is read as a file, from outside any
	// repository, its includes never followed.
	for _, file := range []string{".git/config", ".git/config.worktree"} {
		path := staging + "/" + file
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return refuse(Failed)
		}

		// READ WHOLE FIRST: a file git could not read answers a query as no match would (git
		// 2.43 and 2.51, measured), and only a listing fails on it. The listing, however long,
		// is never kept; the query then answers only the keys refused.
		if _, err := r.run(ctx, "/", "--no-pager", "config", "--file", path, "--no-includes", "--list"); err != nil {
			return refuse(Failed)
		}

		switch keys, err := r.quietOutput(ctx, "/", "--no-pager", "config", "--file", path, "--no-includes", "--null",
			"--name-only", "--get-regexp", unsafeConfig.String()); {
		case err == nil && keys != "":
			return refuse(ViewUnsafe)
		case err != nil && exitCode(err) != 1:
			return refuse(Failed)
		}
	}

	// A PARTIAL CLONE'S MISSING OBJECTS ARE PROMISED, WHICH fsck ACCEPTS: no object is fetched
	// in a fork, so a repository that promises any is refused before git is asked.
	switch promised, err := rs.promised(ctx, staging); {
	case err != nil:
		return refuse(Failed)
	case promised:
		return refuse(ViewIncomplete)
	}

	// EVERY OBJECT A REF REACHES, so a view taken of a repository with objects missing (an
	// alternates the view could not carry) is no fork.
	if _, err := rs.run(ctx, staging, "fsck", "--connectivity-only", "--no-dangling", "--no-progress"); err != nil {
		if ctx.Err() != nil {
			return refuse(TimedOut)
		}

		return refuse(ViewIncomplete)
	}

	if err := rs.branch(ctx, staging, branch); err != nil {
		return refuse(Failed)
	}

	outcome := rs.forked(ctx, staging)
	if outcome.State != Cloned {
		return refuse(Failed)
	}

	if err := syncFilesystem(root); err != nil {
		return refuse(Failed)
	}

	if ctx.Err() != nil {
		return refuse(Failed)
	}

	if moved, err := moveIntoPlace(ctx, root); err != nil {
		if moved > 0 || rootHoldsGit(root) {
			return Outcome{State: Refused, Reason: Interrupted}
		}

		return refuse(Failed)
	}

	if err := syncFilesystem(root); err != nil {
		return Outcome{State: Refused, Reason: Interrupted}
	}

	return outcome
}

// unsafeConfig is the configuration a fork's repository is refused for holding, as git
// names its keys: what would have git open a file the copy does not hold, or run anything.
var unsafeConfig = regexp.MustCompile(`^(include\..*|includeif\..*|hook\..*|fsck\.skiplist)$`)

// promised reports whether the repository in dir promises objects it does not hold: a
// partial clone's extension or a remote's filter, whatever their values, or a remote's
// promisor that git reads as true.
func (r runner) promised(ctx context.Context, dir string) (bool, error) {
	filters, err := r.quietOutput(ctx, dir, "config", "--get-regexp",
		`^(extensions\.partialclone|remote\..*\.partialclonefilter)$`)

	switch {
	case err == nil && filters != "":
		return true, nil
	case err != nil && exitCode(err) != 1:
		return false, err
	}

	promisors, err := r.quietOutput(ctx, dir, "config", "-z", "--type=bool", "--get-regexp", `^remote\..*\.promisor$`)
	if err != nil {
		// git config's own answer for a key it does not hold is no promisor.
		if exitCode(err) == 1 {
			return false, nil
		}

		return false, err
	}

	return promises(promisors), nil
}

// promises reports whether git config's NUL-delimited listing of remotes' promisor keys
// (each record its key, a newline and its value as git normalises a boolean) holds one that
// is true. A key may hold spaces, in its remote's name; a value never does.
func promises(listing string) bool {
	for _, record := range strings.Split(listing, "\x00") {
		if _, value, ok := strings.Cut(record, "\n"); ok && value == "true" {
			return true
		}
	}

	return false
}

// regularIfAny reports whether name, beneath dir's directory sub, is a regular file or
// absent; anything else, a link above all, is not, and nothing is followed.
func regularIfAny(dir int, sub, name string) (bool, error) {
	fd, err := openDir(dir, sub)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)

	var st unix.Stat_t

	switch err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return true, nil
	case err != nil:
		return false, err
	}

	return typeOf(&st) == unix.S_IFREG, nil
}

// viewRepository is why the view at src cannot be forked from, judged before anything is
// copied: no .git directory at its root, or one that is not plain. Empty for a view that
// can be.
func viewRepository(src int) Reason {
	var st unix.Stat_t

	switch err := unix.Fstatat(src, ".git", &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return ViewNoRepository
	case err != nil:
		return ViewUnreadable
	case typeOf(&st) != unix.S_IFDIR:
		// A .git FILE NAMES A REPOSITORY ELSEWHERE: a linked worktree's, or a submodule's.
		return ViewUnsafe
	}

	switch plain, err := plainGitDir(src); {
	case err != nil:
		return ViewUnreadable
	case !plain:
		return ViewUnsafe
	}

	// A WORKTREE CONFIGURATION THAT IS NO REGULAR FILE: a link may name what is read only once
	// the copy is published, and a FIFO or a socket would be left out of the copy unseen.
	switch regular, err := regularIfAny(src, ".git", "config.worktree"); {
	case err != nil:
		return ViewUnreadable
	case !regular:
		return ViewUnsafe
	}

	return ""
}

// copyReason says which reason of the closed set a copy that failed is.
func copyReason(ctx context.Context, err error) Reason {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return TimedOut
	case errors.Is(err, errViewUnsafe):
		return ViewUnsafe
	case errors.Is(err, errViewRead):
		return ViewUnreadable
	}

	return Failed
}

// copier copies a view's tree into a staging directory, every entry its owner's.
type copier struct {
	uid, gid int
	// dev is the view's filesystem, the one entries are copied from.
	dev uint64
	// inGit is a copy within the repository's own directory, where no link is carried but
	// a hook's (inHooks, which git is never let run); gitTop is the repository's directory
	// itself.
	inGit, gitTop, inHooks bool
}

// tree copies every entry of src into dst, descending at most maxForkDepth: at the
// view's root, its lost+found and any staging directory of billet's are left out, as the
// fork's own filesystem makes the first and the second is no part of the checkout.
func (c copier) tree(ctx context.Context, src, dst, depth int, top bool) error {
	if depth > maxForkDepth {
		return fmt.Errorf("%w: a tree deeper than %d", errViewUnsafe, maxForkDepth)
	}

	names, err := boundedNames(ctx, src, maxForkEntries)

	switch {
	case err != nil && ctx.Err() != nil:
		return err
	case err != nil:
		return fmt.Errorf("%w: %w", errViewRead, err)
	case names == nil:
		return fmt.Errorf("%w: a directory of more than %d entries", errViewUnsafe, maxForkEntries)
	}

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}

		// ONLY A DIRECTORY OF A RESERVED NAME IS LEFT OUT: anything else of the name is no
		// filesystem's or billet's, and refuses the view rather than vanish from the copy.
		if top && (name == lostFound || name == stagingName) {
			var st unix.Stat_t
			if err := unix.Fstatat(src, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return fmt.Errorf("%w: %w", errViewRead, err)
			}

			if typeOf(&st) != unix.S_IFDIR {
				return fmt.Errorf("%w: a %s that is no directory", errViewUnsafe, name)
			}

			// AND ONLY ONE THAT HOLDS NOTHING: what a reserved directory holds is no one's
			// but its owner's, and refuses the view rather than vanish from the copy.
			if err := emptyDir(ctx, src, name); err != nil {
				return err
			}

			continue
		}

		// WITHIN THE REPOSITORY'S OWN DIRECTORY NO LINK IS CARRIED: git opens what it names
		// there by pathname, and appends to a reflog it names wherever it leads.
		within := c

		switch {
		case top && name == ".git":
			within.inGit, within.gitTop = true, true
		case c.gitTop:
			within.gitTop = false
			within.inHooks = name == "hooks"

			// A REMOTE DEFINED THE OLD WAY, in a file of its own, may map a push to the
			// source's branch that no configuration key the fork removes holds.
			if name == "remotes" || name == "branches" {
				var st unix.Stat_t
				if err := unix.Fstatat(src, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					return fmt.Errorf("%w: %w", errViewRead, err)
				}

				if typeOf(&st) != unix.S_IFDIR {
					return fmt.Errorf("%w: a %s that is no directory", errViewUnsafe, name)
				}

				// ONE THAT CANNOT BE READ IS SAID SO, never as one that holds something.
				if err := emptyDir(ctx, src, name); err != nil {
					return err
				}

				continue
			}
		}

		if err := within.entry(ctx, src, dst, name, depth); err != nil {
			return err
		}
	}

	return nil
}

// emptyDir answers nil only for src's directory name that holds nothing.
func emptyDir(ctx context.Context, src int, name string) error {
	dir, err := openDir(src, name)
	if err != nil {
		return fmt.Errorf("%w: %w", errViewRead, err)
	}
	defer unix.Close(dir)

	names, err := boundedNames(ctx, dir, 1)

	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", errViewRead, err)
	case names == nil || len(names) != 0:
		return fmt.Errorf("%w: a %s that holds something", errViewUnsafe, name)
	}

	return nil
}

// entry copies one entry of src named name into dst.
func (c copier) entry(ctx context.Context, src, dst int, name string, depth int) error {
	var st unix.Stat_t
	if err := unix.Fstatat(src, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%w: %w", errViewRead, err)
	}

	if devOf(&st) != c.dev {
		return fmt.Errorf("%w: an entry on another filesystem", errViewUnsafe)
	}

	mode := permOf(&st) &^ (unix.S_ISUID | unix.S_ISGID)
	times := []unix.Timespec{st.Atim, st.Mtim}

	switch typeOf(&st) {
	case unix.S_IFDIR:
		if err := c.directory(ctx, src, dst, name, &st, depth); err != nil {
			return err
		}

		// ITS MODE AND TIMES ONCE IT IS FULL, since every entry made in it moves its time.
		return c.settle(dst, name, mode, times, true)
	case unix.S_IFREG:
		// A LOCK ANOTHER PROCESS HELD AT THE VIEW'S MOMENT is no one's in the fork, and its
		// transaction did not happen: what it would have replaced is still there.
		if c.inGit && !c.inHooks && strings.HasSuffix(name, ".lock") {
			return nil
		}

		if err := c.file(ctx, src, dst, name, &st); err != nil {
			return err
		}

		return c.settle(dst, name, mode, times, true)
	case unix.S_IFLNK:
		if c.inGit && !c.inHooks {
			return fmt.Errorf("%w: a link in the repository's own directory", errViewUnsafe)
		}

		target, err := readLink(src, name)
		if err != nil {
			return fmt.Errorf("%w: %w", errViewRead, err)
		}

		if err := unix.Symlinkat(target, dst, name); err != nil {
			return err
		}

		return c.settle(dst, name, 0, times, false)
	case unix.S_IFSOCK, unix.S_IFIFO:
		// NOTHING A COPY CAN CARRY: a socket or a FIFO means something only to the process
		// that made it, in the source.
		return nil
	}

	return fmt.Errorf("%w: a device file", errViewUnsafe)
}

// directory makes name in dst and copies src's directory of the name into it, opened
// beneath src and proved the entry that was read.
func (c copier) directory(ctx context.Context, src, dst int, name string, st *unix.Stat_t, depth int) error {
	from, err := openDir(src, name)
	if err != nil {
		return fmt.Errorf("%w: %w", errViewRead, err)
	}
	defer unix.Close(from)

	var opened unix.Stat_t
	if err := unix.Fstat(from, &opened); err != nil || opened.Ino != st.Ino || devOf(&opened) != devOf(st) {
		return fmt.Errorf("%w: a directory changed while it was copied", errViewRead)
	}

	if err := unix.Mkdirat(dst, name, 0o700); err != nil {
		return err
	}

	to, err := openDir(dst, name)
	if err != nil {
		return err
	}
	defer unix.Close(to)

	return c.tree(ctx, from, to, depth+1, false)
}

// file copies src's regular file name into a new file of the name in dst, opened without
// blocking and proved the entry that was read, so nothing is waited on or opened that is
// not a regular file.
func (c copier) file(ctx context.Context, src, dst int, name string, st *unix.Stat_t) error {
	in, err := unix.Openat(src, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%w: %w", errViewRead, err)
	}

	from := os.NewFile(uintptr(in), name)
	defer from.Close()

	var opened unix.Stat_t
	if err := unix.Fstat(in, &opened); err != nil || typeOf(&opened) != unix.S_IFREG || opened.Ino != st.Ino ||
		devOf(&opened) != devOf(st) {
		return fmt.Errorf("%w: a file changed while it was copied", errViewRead)
	}

	out, err := unix.Openat(dst, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}

	to := os.NewFile(uintptr(out), name)

	if _, err := io.Copy(to, readOnly{ctx: ctx, f: from}); err != nil {
		_ = to.Close()

		return err
	}

	return to.Close()
}

// readOnly is a view's file as a reader alone, so a failed read is told from a failed
// write, which stops at the copy's bound: one file as large as the checkout is not read
// past it.
type readOnly struct {
	ctx context.Context //nolint:containedctx // a reader io.Copy calls, which takes no context
	f   *os.File
}

func (r readOnly) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	n, err := r.f.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("%w: %w", errViewRead, err)
	}

	return n, err
}

// settle gives name in dst to the checkout's owner, with mode (a link takes none) and the
// times the view's entry had.
func (c copier) settle(dst int, name string, mode uint32, times []unix.Timespec, chmod bool) error {
	if err := unix.Fchownat(dst, name, c.uid, c.gid, unix.AT_SYMLINK_NOFOLLOW); err != nil && os.Geteuid() == 0 {
		return err
	}

	if chmod {
		if err := unix.Fchmodat(dst, name, mode, 0); err != nil {
			return err
		}
	}

	return unix.UtimesNanoAt(dst, name, times, unix.AT_SYMLINK_NOFOLLOW)
}

// readLink reads name's text beneath dir, refused past maxLinkTarget.
func readLink(dir int, name string) (string, error) {
	buf := make([]byte, maxLinkTarget+1)

	n, err := unix.Readlinkat(dir, name, buf)
	if err != nil {
		return "", err
	}

	if n > maxLinkTarget {
		return "", errors.New("guestclone: a link's text past its bound")
	}

	return string(buf[:n]), nil
}

// branch leaves the repository in dir on branch, a full ref name, at the commit HEAD
// holds, creating it and refusing one that already exists; a repository whose HEAD holds
// no commit is left on it unborn. Every remote's push refspecs are removed, and the
// branch HEAD named before, if any, loses where it pushed, so no push is aimed where the
// source's went.
func (r runner) branch(ctx context.Context, dir, branch string) error {
	if _, err := r.quietOutput(ctx, dir, "check-ref-format", branch); err != nil {
		return err
	}

	previous, err := r.quietOutput(ctx, dir, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil && exitCode(err) != 1 {
		return err
	}

	// THE BRANCH IS NEW, whatever HEAD holds: one of the name the source already had is never
	// moved, nor HEAD pointed at it.
	if _, err := r.quietOutput(ctx, dir, "show-ref", "--exists", branch); exitCode(err) != 2 {
		return errors.Join(errors.New("guestclone: the branch is the source's, or could not be told not to be"), err)
	}

	commit, err := r.head(ctx, dir)

	switch {
	case err == nil:
		// AN EMPTY OLD VALUE IS ONE THAT MUST NOT EXIST, for a branch made since.
		if _, err := r.run(ctx, dir, "update-ref", "--no-deref", "-m", "billet: fork", branch, commit, ""); err != nil {
			return err
		}
	case previous == "":
		return errors.Join(errors.New("guestclone: HEAD names no commit and no branch"), err)
	default:
		// UNBORN ONLY ON PROOF: HEAD names a branch git holds no ref of. A HEAD that could not
		// be read is no unborn branch.
		if _, unborn := r.quietOutput(ctx, dir, "show-ref", "--exists", previous); exitCode(unborn) != 2 {
			return errors.Join(errors.New("guestclone: HEAD could not be read, and is not unborn"), err)
		}
	}

	if _, err := r.run(ctx, dir, "symbolic-ref", "-m", "billet: fork", "HEAD", branch); err != nil {
		return err
	}

	remotes, err := r.quietOutput(ctx, dir, "remote")
	if err != nil {
		return err
	}

	for _, remote := range strings.Fields(remotes) {
		if err := r.unset(ctx, dir, "remote."+remote+".push"); err != nil {
			return err
		}
	}

	if short, ok := strings.CutPrefix(previous, "refs/heads/"); ok && short != "" {
		for _, key := range []string{"pushRemote", "remote", "merge"} {
			if err := r.unset(ctx, dir, "branch."+short+"."+key); err != nil {
				return err
			}
		}
	}

	for _, key := range []string{"remote.pushDefault", "push.default"} {
		if err := r.unset(ctx, dir, key); err != nil {
			return err
		}
	}

	for _, remote := range strings.Fields(remotes) {
		if err := r.unset(ctx, dir, "remote."+remote+".mirror"); err != nil {
			return err
		}
	}

	// WHAT GIT WOULD READ, includes and all: a push setting the repository's own file does not
	// hold (an included file's, a worktree's) is not removed by an unset, and refuses the fork;
	// so does any upstream the new branch already has, a mirror or a push mode that follows
	// one, and any include at all, since what an include names may hold a push setting once
	// the repository is published at its own place and not now.
	branches := []string{regexp.QuoteMeta(strings.TrimPrefix(branch, "refs/heads/"))}
	if short, ok := strings.CutPrefix(previous, "refs/heads/"); ok && short != "" {
		branches = append(branches, regexp.QuoteMeta(short))
	}

	pattern := `^(remote\..*\.(push|mirror)|remote\.pushdefault|push\.default|include\..*|includeif\..*|` +
		`branch\.(` + strings.Join(branches, "|") + `)\.(pushremote|remote|merge))$`

	switch left, err := r.quietOutput(ctx, dir, "config", "--get-regexp", pattern); {
	case err == nil && left != "":
		return errors.New("guestclone: push settings remain that the fork cannot remove")
	case err != nil && exitCode(err) != 1:
		return err
	}

	return nil
}

// unset removes every value of key from the repository's own configuration, a key it
// does not hold being nothing to remove (git config's 5).
func (r runner) unset(ctx context.Context, dir, key string) error {
	_, err := r.run(ctx, dir, "config", "--local", "--unset-all", key)
	if err != nil && exitCode(err) != 5 {
		return err
	}

	return nil
}

// forked is the outcome of a repository in dir left on its branch: HEAD's commit, or no
// commit for one whose branch is unborn.
func (r runner) forked(ctx context.Context, dir string) Outcome {
	if commit, err := r.head(ctx, dir); err == nil {
		return Outcome{State: Cloned, Commit: commit}
	}

	// AN UNBORN BRANCH, AND ONLY ONE: HEAD names a branch git takes, which holds nothing.
	target, err := r.quietOutput(ctx, dir, "symbolic-ref", "--no-recurse", "-q", "HEAD")
	if err != nil || !strings.HasPrefix(target, "refs/heads/") {
		return Outcome{State: Refused, Reason: Failed}
	}

	if _, err := r.quietOutput(ctx, dir, "show-ref", "--exists", target); exitCode(err) != 2 {
		return Outcome{State: Refused, Reason: Failed}
	}

	return Outcome{State: Cloned}
}
