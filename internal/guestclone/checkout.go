package guestclone

import (
	"context"
	"errors"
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
// there, root's or a link, is removed as itself.
func EmptyCheckout(checkout string) error {
	root, err := openDir(unix.AT_FDCWD, checkout)
	if err != nil {
		return err
	}
	defer unix.Close(root)

	var self unix.Stat_t
	if err := unix.Fstat(root, &self); err != nil {
		return err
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
