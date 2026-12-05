//go:build linux

package agentguest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
)

// persistHomeMounted refuses a home root that is not a home's filesystem mounted at target
// itself; a variable so a test steers it in a directory that is no mount.
var persistHomeMounted = func(root int, target string) error {
	kind, err := homeKindOf(root)
	if err != nil {
		return err
	}

	if kind == "" {
		return fmt.Errorf("agentguest: %s holds no home", target)
	}

	m, err := mountOf(root)
	if err != nil {
		return err
	}

	if m.point != filepath.Clean(target) {
		return fmt.Errorf("agentguest: %s is inside a mount at %s, not a home mounted there", target, m.point)
	}

	return nil
}

// persistEUID is the account the links are made as; a variable so a test steers it.
var persistEUID = os.Geteuid

// beneath is how every step below opens what it acts on: beneath the directory it starts
// from, following no link and crossing no mount.
const beneath = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS

// PersistHome links each of entries from the account's home, accountHome, into the home
// mounted at home, as PersistOutcome says of each. It refuses to run as root, a list
// config.CheckHomePersist refuses, a home that is not a home's mount at its path, and an
// accountHome that is not this account's own directory; an entry that cannot be linked is
// said, and the rest go on.
//
// THROUGH DESCRIPTORS, NO LINK FOLLOWED: the home's directory for an entry is made, one
// component at a time, beneath the home's root, and ~/<entry>'s parent beneath accountHome,
// each component opened beneath the last; a component that is a link, or that is not a
// directory, is refused. Nothing at ~/<entry> but a link is ever replaced, and a link is
// replaced by an exchange whose loser is inspected before it is removed, so a file the
// account wrote meanwhile is put back, never lost.
func PersistHome(home, accountHome string, entries []string) ([]PersistOutcome, error) {
	if persistEUID() == 0 {
		return nil, errors.New("agentguest: a home's persisted directories are linked as the workspace's account, " +
			"never root")
	}

	if err := config.CheckHomePersist(entries); err != nil {
		return nil, fmt.Errorf("agentguest: the home's persisted directories: %w", err)
	}

	root, err := openDirectory(home)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(root) }()

	if err := persistHomeMounted(root, home); err != nil {
		return nil, err
	}

	own, err := openDirectory(accountHome)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(own) }()

	var st unix.Stat_t
	if err := unix.Fstat(own, &st); err != nil {
		return nil, fmt.Errorf("agentguest: stat %s: %w", accountHome, err)
	}

	if int(st.Uid) != persistEUID() {
		return nil, fmt.Errorf("agentguest: %s is not this account's own directory", accountHome)
	}

	out := make([]PersistOutcome, 0, len(entries))

	for _, e := range entries {
		out = append(out, PersistOutcome{Entry: e, Reason: persistOne(root, own, home, e)})
	}

	return out, nil
}

// openDirectory opens path as a directory with no link anywhere in it.
func openDirectory(path string) (int, error) {
	parent, name, err := pinParent(path)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("agentguest: open %s as a directory: %w", path, err)
	}

	return fd, nil
}

// persistOne links ~/<entry> into the home, answering one of the closed reasons.
func persistOne(root, own int, home, entry string) string {
	// THE HOME'S DIRECTORY FIRST: a link made before it would name nothing.
	dir, reason := makeBeneath(root, config.HomePersistDir+"/"+entry)
	if reason != "" {
		return reason
	}

	_ = unix.Close(dir)

	parts := strings.Split(entry, "/")
	leaf := parts[len(parts)-1]

	parent := own
	if len(parts) > 1 {
		parent, reason = makeBeneath(own, strings.Join(parts[:len(parts)-1], "/"))
		if reason != "" {
			return reason
		}
		defer func() { _ = unix.Close(parent) }()
	}

	return linkAt(parent, leaf, persistTarget(home, entry))
}

// makeBeneath makes each component of rel beneath dir that is not there, 0700, and opens
// the last, answering it and "" or a closed reason.
func makeBeneath(dir int, rel string) (int, string) {
	cur, err := unix.Dup(dir)
	if err != nil {
		return -1, PersistFailed
	}

	for _, part := range strings.Split(rel, "/") {
		if err := unix.Mkdirat(cur, part, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(cur)

			return -1, PersistFailed
		}

		next, err := unix.Openat2(cur, part, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
			Resolve: beneath,
		})

		_ = unix.Close(cur)

		switch {
		case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EXDEV):
			return -1, PersistLinkInPath
		case err != nil:
			return -1, PersistFailed
		}

		cur = next
	}

	return cur, ""
}

// linkAt makes name in dir a link to target, answering one of the closed reasons: a link
// to target there already is kept, a link to anything else is replaced, and anything else
// there is kept.
func linkAt(dir int, name, target string) string {
	for range 2 {
		var st unix.Stat_t

		switch err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case errors.Is(err, unix.ENOENT):
			// NEVER OVER WHAT APPEARED MEANWHILE: symlinkat refuses an existing name, which
			// is looked at again.
			if err := unix.Symlinkat(target, dir, name); err == nil {
				return PersistLinked
			} else if !errors.Is(err, unix.EEXIST) {
				return PersistFailed
			}

			continue
		case err != nil:
			return PersistFailed
		case st.Mode&unix.S_IFMT != unix.S_IFLNK:
			return PersistExists
		}

		if got, err := readlinkat(dir, name); err == nil && got == target {
			return PersistLinked
		}

		return replaceLink(dir, name, target)
	}

	return PersistFailed
}

// replaceLink swaps a new link to target into name, which was a link, and removes what it
// swapped out only if that is a link: anything else that appeared at name meanwhile is
// swapped back and kept.
func replaceLink(dir int, name, target string) string {
	tmp := "." + name + ".billet-persist-" + strconv.Itoa(os.Getpid())

	// ONLY A LINK AN EARLIER RUN LEFT AT THE NAME IS REMOVED: anything else there is the
	// account's, and nothing is replaced over it.
	var left unix.Stat_t

	switch err := unix.Fstatat(dir, tmp, &left, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
	case err != nil || left.Mode&unix.S_IFMT != unix.S_IFLNK:
		return PersistFailed
	default:
		if err := unix.Unlinkat(dir, tmp, 0); err != nil {
			return PersistFailed
		}
	}

	if err := unix.Symlinkat(target, dir, tmp); err != nil {
		return PersistFailed
	}

	if err := unix.Renameat2(dir, tmp, dir, name, unix.RENAME_EXCHANGE); err != nil {
		_ = unix.Unlinkat(dir, tmp, 0)

		return PersistFailed
	}

	var st unix.Stat_t
	if err := unix.Fstatat(dir, tmp, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return PersistFailed
	}

	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		// THE ACCOUNT'S OWN, PUT BACK: the new link is swapped out again and removed.
		if err := unix.Renameat2(dir, tmp, dir, name, unix.RENAME_EXCHANGE); err != nil {
			return PersistFailed
		}

		_ = unix.Unlinkat(dir, tmp, 0)

		return PersistExists
	}

	if err := unix.Unlinkat(dir, tmp, 0); err != nil {
		return PersistFailed
	}

	return PersistLinked
}

// persistTarget is the absolute path ~/<entry> is linked to: the entry's directory beneath
// the home mounted at home.
func persistTarget(home, entry string) string {
	return filepath.Join(home, config.HomePersistDir, entry)
}

// readlinkat is what the link name in dir names.
func readlinkat(dir int, name string) (string, error) {
	buf := make([]byte, unix.PathMax)

	n, err := unix.Readlinkat(dir, name, buf)
	if err != nil {
		return "", err
	}

	if n >= len(buf) {
		return "", errors.New("agentguest: a link longer than a path")
	}

	return string(buf[:n]), nil
}
