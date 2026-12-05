package guestclone

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckoutCommit writes commit into the work tree of the repository at checkout, detached,
// as the checkout's owner, reaching nothing (#518): a golden's build, which fetched the
// commit writing no work tree while its token was held (Options.NoCheckout), checks it out
// only once the token is gone. git runs with no hook, monitor or filter the repository
// could configure, as every git here does, and the commit HEAD names afterwards is checked.
func CheckoutCommit(ctx context.Context, checkout, commit string, opts Options) error {
	if !canonicalCommit.MatchString(commit) {
		return errors.New("guestclone: a checkout is of a whole commit")
	}

	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return err
	}
	defer unix.Close(root)

	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil {
		return err
	}

	if st.Uid == 0 || st.Gid == 0 {
		return errors.New("guestclone: git never runs as root")
	}

	r := runner{opts: opts, uid: st.Uid, gid: st.Gid}.at(checkout)

	ctx, cancel := context.WithTimeout(ctx, opts.bound())
	defer cancel()

	if _, err := r.run(ctx, checkout, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--force",
		"--detach", commit); err != nil {
		return errors.New("guestclone: git could not check the commit out")
	}

	head, err := r.head(ctx, checkout)
	if err != nil || !strings.EqualFold(head, commit) {
		return errors.New("guestclone: the checkout is not at the commit")
	}

	return nil
}

// EmptyCheckout removes everything under checkout and leaves checkout itself, by
// descriptor, following no link and never leaving checkout's filesystem (#518): a golden's
// build, once nothing runs from it, so the golden carries none of the repository's files
// and every fork mounts its own checkout over an empty directory. What a container left
// there, root's or a link, is removed as itself. checkout is reopened from the root one
// component at a time, following no link at any of them, and a checkout that is a mount of
// its own (another filesystem than its parent's) is refused: what the repository's code may
// have left at /work or over the checkout is never what is emptied. A mount anywhere on the
// path is refused with it (EXDEV on Linux), so a checkout is emptied only on the filesystem
// its root is: a build guest's /work/<repo>, on its root disk.
func EmptyCheckout(checkout string) error {
	rel, ok := strings.CutPrefix(checkout, "/")
	if !ok || rel == "" || filepath.Clean(checkout) != checkout {
		return errors.New("guestclone: a checkout is an absolute, clean path")
	}

	return emptyBeneath("/", rel)
}

// emptyBeneath is EmptyCheckout of the checkout at rel beneath base, a clean relative path
// walked one component at a time from base as it is, which is opened following no link of
// its own: "/" for a guest's checkout, and a test's own directory, which a host may reach
// only through a mount, for a test.
func emptyBeneath(base, rel string) error {
	root, parentDev, err := openPathNoFollow(base, rel)
	if err != nil {
		return err
	}
	defer unix.Close(root)

	var self unix.Stat_t
	if err := unix.Fstat(root, &self); err != nil {
		return err
	}

	if devOf(&self) != parentDev {
		return errors.New("guestclone: the checkout is a mount of its own, so it is not emptied")
	}

	names, err := dirNames(root)
	if err != nil {
		return err
	}

	var errs []error

	for _, n := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(root, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			errs = append(errs, err)

			continue
		}

		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			errs = append(errs, removeTree(root, n, devOf(&self)))

			continue
		}

		errs = append(errs, unix.Unlinkat(root, n, 0))
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	// AND PROVED EMPTY: what could not be read or removed is no empty checkout.
	left, err := dirNames(root)
	if err != nil {
		return err
	}

	if len(left) != 0 {
		return errors.New("guestclone: the checkout is not empty")
	}

	return nil
}

// openPathNoFollow opens the clean relative path rel beneath base as a directory, one
// component at a time from base, following no link and crossing no mount at any of them
// (openUnder: a bind mount of the same filesystem included), and answers the device of its
// parent.
func openPathNoFollow(base, rel string) (int, uint64, error) {
	if rel == "" || rel == "." || filepath.IsAbs(rel) || filepath.Clean(rel) != rel ||
		rel == ".." || strings.HasPrefix(rel, "../") {
		return -1, 0, errors.New("guestclone: a checkout is an absolute, clean path")
	}

	fd, err := openDir(unix.AT_FDCWD, base)
	if err != nil {
		return -1, 0, err
	}

	var parent unix.Stat_t

	for _, name := range strings.Split(rel, "/") {
		if err := unix.Fstat(fd, &parent); err != nil {
			_ = unix.Close(fd)

			return -1, 0, err
		}

		next, err := openUnder(fd, name)
		_ = unix.Close(fd)

		if err != nil {
			return -1, 0, err
		}

		fd = next
	}

	return fd, devOf(&parent), nil
}
