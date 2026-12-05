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

// persistAccess asks whether the account may read, write and search the directory open at
// dir, as its filesystem judges it; a variable so a test steers a refusal.
var persistAccess = func(dir int) error {
	return unix.Faccessat2(dir, "", unix.R_OK|unix.W_OK|unix.X_OK, unix.AT_EMPTY_PATH|unix.AT_EACCESS)
}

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
// directory, is refused. Nothing at ~/<entry> is ever replaced. It acts as the account
// alone, so what it races (a directory renamed under it, say) is the account's own doing,
// which could already write anywhere this does.
//
// EACH OUTCOME IS HANDED TO report AS IT IS HAD, before the next entry is begun: every entry
// a caller ended part way (a home that stopped answering) reported is as reported, and one it
// never reported is unknown, a link made just before the end among them.
func PersistHome(home, accountHome string, entries []string, report func(PersistOutcome)) ([]PersistOutcome, error) {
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
		o := PersistOutcome{Entry: e, Reason: persistOne(root, own, home, e)}
		out = append(out, o)

		if report != nil {
			report(o)
		}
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

	reason = holdPrivate(dir)
	_ = unix.Close(dir)

	if reason != "" {
		return reason
	}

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
// the last, answering it and "" or a closed reason. Each is opened O_PATH, a handle that
// reads nothing, so a component the account may search and not read (0300, its own) is
// passed, and its last held to its mode by holdPrivate.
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
			Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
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

// holdPrivate holds the home's directory for an entry, open at dir, to 0700, as mkdirat
// made it, and to one the account may use: one found otherwise (made by an earlier hand, or
// changed since) is put back where the account may, and failed where it may not, as on a
// CephFS home where another uid made it; and one the account cannot read, write and search,
// whatever its mode, is failed, so a tool is never pointed at a directory it cannot write, or
// one others may read. On an EFS home the access point forces the uid of every request, and
// the server judges each one; an inode it holds may still be another uid's, which the check
// below finds as it does on CephFS.
func holdPrivate(dir int) string {
	var st unix.Stat_t
	if err := unix.Fstat(dir, &st); err != nil {
		return PersistFailed
	}

	if st.Mode&0o7777 != 0o700 {
		// THROUGH THE HANDLE'S OWN MAGIC LINK, which names the inode it holds and no path:
		// fchmod refuses an O_PATH handle.
		if err := unix.Chmod("/proc/self/fd/"+strconv.Itoa(dir), 0o700); err != nil {
			return PersistFailed
		}

		if err := unix.Fstat(dir, &st); err != nil || st.Mode&0o7777 != 0o700 {
			return PersistFailed
		}
	}

	// THE ACCOUNT'S OWN USE OF IT, by the handle itself and as the filesystem judges it (the
	// server's ACCESS on NFS): a mode of 0700 says nothing of whose it is.
	if err := persistAccess(dir); err != nil {
		return PersistFailed
	}

	return ""
}

// linkAt makes name in dir a link to target, answering one of the closed reasons: a link
// to target there already is kept, and anything else there (a file, a directory, a link to
// anywhere else) is kept and answered as existing. NOTHING IS EVER REPLACED OR REMOVED, so
// nothing of the account's, a secret's link the start placed before among it, is lost to a
// race with what the account does meanwhile.
func linkAt(dir int, name, target string) string {
	// NEVER OVER WHAT IS THERE: symlinkat refuses an existing name, which is then looked at.
	err := unix.Symlinkat(target, dir, name)

	switch {
	case err == nil:
		return PersistLinked
	case !errors.Is(err, unix.EEXIST):
		return PersistFailed
	}

	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return PersistFailed
	}

	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return PersistExists
	}

	// A LINK WHOSE TARGET CANNOT BE READ IS NOT KNOWN TO BE ANOTHER'S: failed, never exists.
	got, err := readlinkat(dir, name)

	switch {
	case err != nil:
		return PersistFailed
	case got == target:
		return PersistLinked
	default:
		return PersistExists
	}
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
