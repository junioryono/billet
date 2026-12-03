//go:build linux

package guestsecrets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// DefaultRoot is where a guest holds its workspace's secrets: a ramfs of its own.
const DefaultRoot = "/run/billet/secrets"

// ramfsMagic is ramfs's f_type (linux/magic.h).
const ramfsMagic = 0x858458f6

// The names under a store's root. The root and everything in it but the values is
// root's: a value is the workspace user's, read-only.
const (
	lockName     = ".lock"
	setName      = "set"
	nextName     = "next"
	oldName      = "old"
	checkoutName = "checkout"
	placedName   = "placed"
	identityName = "identity"
	digestName   = "digest"
	manifestName = "manifest"
	envName      = "env"
	filesName    = "f"
)

// maxRecord bounds a record the store reads back of its own: a manifest or the placed
// list of MaxEntries paths.
const maxRecord = workspacesecret.MaxEntries*(2*1024+128) + 1024

// Store is a guest's secrets: the set it holds, in a ramfs at Root, and the links that
// place its files.
//
// RAMFS, NEVER TMPFS: tmpfs may swap a value to the root disk, which the guest's 6.1
// kernel cannot refuse per mount (noswap came in 6.4); ramfs never swaps.
type Store struct {
	// Root is the store's directory, a ramfs when Ramfs says so.
	Root string
	// UID and GID are the workspace user's, who owns every value and every link.
	UID, GID int
	// Home is the workspace user's home, where ~/ paths are placed.
	Home string
	// Ramfs mounts a ramfs at Root and refuses a Root that is not one: production's.
	// A test's Root is a directory of its own.
	Ramfs bool
	// Log is where the store says what it could not do, never naming a value.
	Log *slog.Logger
}

// manifest is what a set places: each file's root, its path below it and its name in
// the store.
type manifest struct {
	Files []placement `json:"files"`
}

type placement struct {
	Root workspacesecret.Root `json:"root"`
	Rel  string               `json:"rel"`
	ID   string               `json:"id"`
}

// fileID is the stable name a file's value is held at, so a link placed for one set
// reaches the next set's value at the same path.
func fileID(root workspacesecret.Root, rel string) string {
	sum := sha256.Sum256([]byte(string(root) + "\x00" + rel))

	return hex.EncodeToString(sum[:16])
}

// target is the link a file's path holds.
func (s *Store) target(id string) string { return filepath.Join(s.Root, setName, filesName, id) }

// Apply holds set whole in place of what the store held, unless it holds a newer one,
// and places its files' links where it can: the receiver's answer.
func (s *Store) Apply(set Set) Answer {
	unlock, err := s.lock()
	if err != nil {
		s.Log.Warn("could not open the secrets' store", "error", err)

		return Answer{Outcome: Refused, Reason: ReasonStore}
	}
	defer unlock()

	held, has, err := s.identity()
	if err != nil {
		s.Log.Warn("could not read which set the store holds", "error", err)

		return Answer{Outcome: Refused, Reason: ReasonStore}
	}

	// NOTHING OF AN EARLIER SET REMAINS BESIDE THE ONE HELD before any answer is applied,
	// the same set asked again included: what a wipe could not finish is overwritten
	// again, and while any of it remains every set is refused, never answered as held.
	if err := s.sweep(leftOfASet); err != nil {
		s.Log.Warn("could not overwrite what an earlier set left", "error", err)

		return Answer{Outcome: Refused, Reason: ReasonStore}
	}

	same := has && held.Same(set) && s.heldDigest() == digest(set)

	switch {
	case same:
		// THE SAME SET ASKED AGAIN, its answer lost: held already, its links placed again.
	case has && held.Newer(set) && len(set.Entries) > 0:
		return Answer{Outcome: Superseded, Held: Set{Epoch: held.Epoch, Sequence: held.Sequence}}
	case has && held.Same(set) && len(set.Entries) > 0:
		// THE SAME IDENTITY, OTHER CONTENTS: a controller numbering from a ledger restored
		// behind this guest. Never answered as held: refused, so the controller asks again
		// with the next number.
		return Answer{Outcome: Refused, Reason: ReasonConflict}
	default:
		// THE EMPTY SET IS TAKEN WHATEVER ITS NUMBER: clearing a guest is never the wrong
		// side, and a controller numbering from a ledger restored behind it could otherwise
		// never withdraw what it holds. It holds the empty set's number after.
		if err := s.write(set); err != nil {
			s.Log.Warn("could not hold the set", "error", err, "set", set)

			return Answer{Outcome: Refused, Reason: ReasonStore}
		}
	}

	unplaced, err := s.place()
	if err != nil {
		// A SET WHOSE MANIFEST CANNOT BE READ BACK IS HELD, ITS LINKS NOT PLACED: never
		// answered as one whose every file stands where it should.
		s.Log.Warn("could not place the set's links", "error", err)

		return Answer{Outcome: Refused, Reason: ReasonStore}
	}

	return Answer{Outcome: Applied, Unplaced: unplaced}
}

// Place records checkout as where the workspace's checkout is mounted and places every
// held file's link, answering how many could not be placed: the agent's, once the
// checkout is mounted at the first start.
func (s *Store) Place(checkout string) (int, error) {
	if !filepath.IsAbs(checkout) || filepath.Clean(checkout) != checkout {
		return 0, fmt.Errorf("guestsecrets: %q is not a checkout's directory", checkout)
	}

	unlock, err := s.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()

	if err := s.writeRecord(checkoutName, []byte(checkout)); err != nil {
		return 0, err
	}

	return s.place()
}

// lock makes the store's root, a ramfs when Ramfs says so, and holds its lock, which
// Apply, HoldToken and Place take so a set, a token and a placement never interleave.
//
// THE ROOT IS MADE UNDER A LOCK OUTSIDE IT (mountLockName, in its parent): the receiver and
// `billet guest secrets place` are two processes, and two that each found no ramfs at the
// root would each mount one, the second hiding what the first wrote under it.
func (s *Store) lock() (func(), error) {
	mount, err := lockFile(filepath.Join(filepath.Dir(s.Root), mountLockName(s.Root)), true)
	if err != nil {
		return nil, err
	}

	err = s.root()
	if err != nil {
		mount()

		return nil, err
	}

	held, err := lockFile(filepath.Join(s.Root, lockName), false)

	mount()

	return held, err
}

// rootMaking, when a test sets it, runs as a store's root is about to be made, before any
// directory or mount: the seam a test proves the outer lock is held across the making by.
var rootMaking func(root string)

// mountLockName is the lock beside root its making is taken under.
func mountLockName(root string) string { return "." + filepath.Base(root) + ".lock" }

// lockFile opens the lock file at path and holds it, making its parent first when
// parent says so.
func lockFile(path string, parent bool) (func(), error) {
	if parent {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("guestsecrets: make the store's parent: %w", err)
		}
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("guestsecrets: open the store's lock: %w", err)
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return nil, errors.Join(fmt.Errorf("guestsecrets: take the store's lock: %w", err), f.Close())
	}

	return func() { _ = f.Close() }, nil
}

// root makes the store's directory, root's and 0711, and mounts a ramfs on it when
// Ramfs says so, refusing one that is anything else.
func (s *Store) root() error {
	if rootMaking != nil {
		rootMaking(s.Root)
	}

	if err := os.MkdirAll(filepath.Dir(s.Root), 0o755); err != nil {
		return fmt.Errorf("guestsecrets: make the store's parent: %w", err)
	}

	if err := os.Mkdir(s.Root, 0o711); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("guestsecrets: make the store: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Lstat(s.Root, &st); err != nil {
		return fmt.Errorf("guestsecrets: read the store: %w", err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("guestsecrets: the store is not a directory")
	}

	if !s.Ramfs {
		return nil
	}

	if st.Uid != 0 {
		return errors.New("guestsecrets: the store is not root's")
	}

	// A ROOT WHOSE FILESYSTEM CANNOT BE READ IS NEVER MOUNTED OVER: it may be the ramfs.
	mounted, err := isRamfs(s.Root)
	if err != nil || mounted {
		return err
	}

	if err := unix.Mount("ramfs", s.Root, "ramfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0711"); err != nil {
		return fmt.Errorf("guestsecrets: mount a ramfs for the store: %w", err)
	}

	// A FILESYSTEM THAT CANNOT BE READ IS ITS OWN ERROR, never one called no ramfs.
	mounted, err = isRamfs(s.Root)

	switch {
	case err != nil:
		return err
	case !mounted:
		return errors.New("guestsecrets: the store is not a ramfs after it was mounted")
	}

	return nil
}

// isRamfs reports whether dir is a ramfs, an error for one whose filesystem cannot be read.
func isRamfs(dir string) (bool, error) {
	var st unix.Statfs_t

	if err := unix.Statfs(dir, &st); err != nil {
		return false, fmt.Errorf("guestsecrets: read the store's filesystem: %w", err)
	}

	return uint64(st.Type) == ramfsMagic, nil
}

// digest is a set's contents as one hex string: every target, name and value, in order.
func digest(set Set) string {
	h := sha256.New()

	for _, e := range set.Entries {
		value := e.Value.Reveal()
		_, _ = fmt.Fprintf(h, "%s\x00%d:%s\x00%d:", e.Target, len(e.Name), e.Name, len(value))
		_, _ = h.Write(value)
		clear(value)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// heldDigest is the digest of the set the store holds, "" when it cannot be read.
func (s *Store) heldDigest() string {
	raw, err := readSmall(filepath.Join(s.Root, setName, digestName), 128)
	if err != nil {
		return ""
	}

	return string(raw)
}

// identity is the set the store holds, has false for none.
func (s *Store) identity() (Set, bool, error) {
	raw, err := readSmall(filepath.Join(s.Root, setName, identityName), 64)
	if errors.Is(err, os.ErrNotExist) {
		return Set{}, false, nil
	}

	if err != nil {
		return Set{}, false, err
	}

	epoch, sequence, ok := strings.Cut(strings.TrimSpace(string(raw)), " ")

	e, eerr := strconv.ParseInt(epoch, 10, 64)
	q, qerr := strconv.ParseInt(sequence, 10, 64)

	if !ok || eerr != nil || qerr != nil || e <= 0 || q <= 0 {
		return Set{}, false, errors.New("guestsecrets: the store's identity is not one")
	}

	return Set{Epoch: e, Sequence: q}, true, nil
}

// write holds set whole: written beside the set held, then exchanged with it, the old
// one overwritten and removed.
func (s *Store) write(set Set) error {
	next := filepath.Join(s.Root, nextName)

	if err := passable(next); err != nil {
		return fmt.Errorf("guestsecrets: make the next set: %w", err)
	}

	if err := passable(filepath.Join(next, filesName)); err != nil {
		return fmt.Errorf("guestsecrets: make the next set's files: %w", err)
	}

	var env []byte

	var m manifest

	for _, e := range set.Entries {
		switch e.Target {
		case workspacesecret.TargetEnv:
			env = append(env, e.Name...)
			env = append(env, '=')
			env = append(env, e.Value.Reveal()...)
			env = append(env, 0)
		case workspacesecret.TargetFile:
			p, err := workspacesecret.ParsePath(e.Name)
			if err != nil {
				return err
			}

			id := fileID(p.Root, p.Rel)
			if err := s.writeValue(filepath.Join(next, filesName, id), e.Value.Reveal()); err != nil {
				return err
			}

			m.Files = append(m.Files, placement{Root: p.Root, Rel: p.Rel, ID: id})
		}
	}

	err := s.writeValue(filepath.Join(next, envName), env)
	clear(env)

	if err != nil {
		return err
	}

	raw, err := marshal(m)
	if err != nil {
		return fmt.Errorf("guestsecrets: encode the manifest: %w", err)
	}

	if err := writeRoot(filepath.Join(next, manifestName), raw); err != nil {
		return err
	}

	identity := strconv.FormatInt(set.Epoch, 10) + " " + strconv.FormatInt(set.Sequence, 10) + "\n"
	if err := writeRoot(filepath.Join(next, identityName), []byte(identity)); err != nil {
		return err
	}

	if err := writeRoot(filepath.Join(next, digestName), []byte(digest(set))); err != nil {
		return err
	}

	return s.swap(next)
}

// swap makes next the set held (exchangeDir).
func (s *Store) swap(next string) error {
	return exchangeDir(next, filepath.Join(s.Root, setName), filepath.Join(s.Root, oldName))
}

// exchangeDir makes the directory next the one at held, in one exchange where the filesystem
// offers one, and overwrites and removes what was held; old is where a filesystem without
// one moves it aside first, or, empty, the replacement is refused: what is held is never
// absent for a moment then (the token's, whose absence its helper reads as none given).
func exchangeDir(next, held, old string) error {
	if _, err := os.Lstat(held); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(next, held); err != nil {
			return fmt.Errorf("guestsecrets: hold %s: %w", filepath.Base(held), err)
		}

		return nil
	}

	// ONE EXCHANGE, which ramfs on the guest's 6.1.155 kernel takes (measured 2026-12-01).
	err := unix.Renameat2(unix.AT_FDCWD, next, unix.AT_FDCWD, held, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.EINVAL) && old == "" {
		return fmt.Errorf("guestsecrets: this filesystem cannot exchange the held %s for the next, and it is "+
			"never absent for a moment: %w", filepath.Base(held), err)
	}

	if errors.Is(err, unix.EINVAL) {
		// NO EXCHANGE ON THIS FILESYSTEM: what is held is moved aside and the next takes its
		// place, so a link reaches nothing for that moment, and never an old value.
		if err := wipe(old); err != nil {
			return err
		}

		if err := os.Rename(held, old); err != nil {
			return fmt.Errorf("guestsecrets: move the held %s aside: %w", filepath.Base(held), err)
		}

		if err := os.Rename(next, held); err != nil {
			return fmt.Errorf("guestsecrets: hold %s: %w", filepath.Base(held), err)
		}

		return wipe(old)
	}

	if err != nil {
		return fmt.Errorf("guestsecrets: exchange the held %s for the next: %w", filepath.Base(held), err)
	}

	return wipe(next)
}

// tokenNextName is where a token is written beside the one held (tokenDir).
const tokenNextName = tokenDir + ".next"

// HoldToken holds a repository token's document in place of the one held, the receiver's
// answer: written beside it as the workspace user's, read-only, then exchanged with it,
// and the old one overwritten and removed, as a set is (#1191), and never by moving the
// held one aside, so a token held is never absent for a moment, which its helper would read
// as none given. The document is the handler's to judge; nothing of it is logged.
func (s *Store) HoldToken(document []byte) TokenAnswer {
	unlock, err := s.lock()
	if err != nil {
		s.Log.Warn("could not open the secrets' store", "error", err)

		return TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}
	}
	defer unlock()

	// NOTHING OF AN EARLIER TOKEN REMAINS BESIDE THE ONE HELD before another is written.
	if err := s.sweep(leftOfAToken); err != nil {
		s.Log.Warn("could not overwrite what an earlier token left", "error", err)

		return TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}
	}

	next := filepath.Join(s.Root, tokenNextName)

	err = passable(next)
	if err == nil {
		err = s.writeValue(filepath.Join(next, TokenFile), document)
	}

	if err == nil {
		err = exchangeDir(next, filepath.Join(s.Root, tokenDir), "")
	}

	if err != nil {
		s.Log.Warn("could not hold the repository token", "error", err)

		return TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}
	}

	return TokenAnswer{Outcome: Held}
}

// passable makes the directory dir, root's and 0711 whatever the receiver's umask: the
// workspace user passes through it to a value or the token, and a directory the umask
// left 0700 would hold one nobody but root reads, answered held.
func passable(dir string) error {
	if err := os.Mkdir(dir, 0o711); err != nil {
		return err
	}

	return os.Chmod(dir, 0o711)
}

// writeValue writes a value the workspace user reads and nobody writes.
func (s *Store) writeValue(path string, value []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o400)
	if err != nil {
		return fmt.Errorf("guestsecrets: make a value's file: %w", err)
	}

	// 0400 WHATEVER THE RECEIVER'S UMASK, which may have taken its owner's read.
	err = errors.Join(f.Chmod(0o400), f.Chown(s.UID, s.GID), writeAll(f, value))

	if cerr := f.Close(); err == nil && cerr != nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("guestsecrets: write a value's file: %w", err)
	}

	return nil
}

// writeRoot writes a record of the store's own, root's alone.
func writeRoot(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("guestsecrets: make a record: %w", err)
	}

	err = writeAll(f, data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	return err
}

func writeAll(w io.Writer, data []byte) error {
	_, err := w.Write(data)

	return err
}

// writeRecord replaces one of the root's records whole.
func (s *Store) writeRecord(name string, data []byte) error {
	tmp := filepath.Join(s.Root, "."+name+".tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("guestsecrets: clear a record: %w", err)
	}

	if err := writeRoot(tmp, data); err != nil {
		return err
	}

	if err := os.Rename(tmp, filepath.Join(s.Root, name)); err != nil {
		return fmt.Errorf("guestsecrets: write a record: %w", err)
	}

	return nil
}

// wipeChunk is how much of a file wipe writes at once, so a value grown past any bound
// costs no more memory than this to overwrite.
const wipeChunk = 64 << 10

// wipe overwrites every file under dir with zeros and removes dir: the guest's kernel
// does not zero a freed page (INIT_ON_FREE is off), so a value removed and not
// overwritten would stay in memory a later capture could hold. Walked beneath dir alone
// (os.Root), a dir that is a link refused, and every file overwritten that can be, the
// errors joined, before dir is removed only when every one was.
func wipe(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("guestsecrets: read a set to overwrite: %w", err)
	}

	if !info.IsDir() {
		return errors.New("guestsecrets: a set to overwrite is not a directory")
	}

	// ROOT'S ALONE BEFORE ANYTHING ELSE: no value in it is opened by its path again, so a
	// wipe that cannot finish leaves nothing the workspace user can newly read.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("guestsecrets: close a set to overwrite: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("guestsecrets: open a set to overwrite: %w", err)
	}

	var errs []error

	walkErr := fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, err)

			return nil
		}

		if d.Type().IsRegular() {
			errs = append(errs, overwrite(root, path))
		}

		return nil
	})

	err = errors.Join(append(errs, walkErr, root.Close())...)
	if err != nil {
		return fmt.Errorf("guestsecrets: overwrite a set: %w", err)
	}

	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("guestsecrets: remove a set: %w", err)
	}

	return nil
}

// overwrite writes zeros over the file at path beneath root, in chunks. Opened as it is:
// the store runs as root in a guest, which writes a value read-only to its owner; only a
// process that may not, a test's, is given the file's mode first.
func overwrite(root *os.Root, path string) error {
	f, err := root.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, os.ErrPermission) {
		if cerr := root.Chmod(path, 0o600); cerr != nil {
			return errors.Join(err, cerr)
		}

		f, err = root.OpenFile(path, os.O_WRONLY, 0)
	}

	if err != nil {
		return err
	}

	// NO MORE THAN A VALUE MAY BE: every byte billet wrote is within the bound, so a
	// file its owner grew past it, sparse or not, is overwritten to the bound and cut
	// there, which frees every page past it without writing them.
	info, err := f.Stat()
	if err == nil {
		zeros := make([]byte, wipeChunk)

		for left := min(info.Size(), int64(maxWiped)); left > 0 && err == nil; left -= int64(len(zeros)) {
			_, err = f.Write(zeros[:min(int64(len(zeros)), left)])
		}

		if info.Size() > int64(maxWiped) {
			err = errors.Join(err, f.Truncate(int64(maxWiped)))
		}
	}

	return errors.Join(err, f.Close())
}

// maxWiped is the most of one file a wipe overwrites: the largest a value or the
// environment may be.
const maxWiped = max(workspacesecret.MaxFileValue, workspacesecret.MaxEnvironment)

// asideName prefixes a set an earlier wipe could not finish, moved aside.
const asideName = "aside."

// leftOfASet names what a set's write leaves beside the set held: the next a failed write
// left, the old one a move left, and any moved aside by an earlier billet.
func leftOfASet(name string) bool {
	return name == nextName || name == oldName || strings.HasPrefix(name, asideName)
}

// leftOfAToken names what a token's write leaves beside the token held.
func leftOfAToken(name string) bool { return name == tokenNextName }

// sweep overwrites and removes everything left names the store holds beside what it holds:
// a set's leftovers before a set is answered, and a token's before a token is, so neither
// one's wipe that cannot finish ever refuses the other, the withdrawal of a set included.
// An error is something that remains.
func (s *Store) sweep(left func(name string) bool) error {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return fmt.Errorf("guestsecrets: read the store: %w", err)
	}

	var errs []error

	for _, e := range entries {
		if left(e.Name()) {
			errs = append(errs, wipe(filepath.Join(s.Root, e.Name())))
		}
	}

	return errors.Join(errs...)
}

// readSmall reads a file of the store's own, refusing one past most bytes.
func readSmall(path string, most int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, most+1))
	if err != nil {
		return nil, err
	}

	if int64(len(raw)) > most {
		return nil, fmt.Errorf("guestsecrets: %s is past its bound", filepath.Base(path))
	}

	return raw, nil
}

// place places the held set's links, removes the links of files it no longer holds,
// lists the checkout's links in its git exclude file, and answers how many of its files
// have something else standing at their path. A file in the checkout before the
// checkout is mounted is placed by Place, and not counted.
func (s *Store) place() (int, error) {
	var want manifest

	raw, err := readSmall(filepath.Join(s.Root, setName, manifestName), maxRecord)

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return 0, fmt.Errorf("read the set's manifest: %w", err)
	default:
		if err := json.Unmarshal(raw, &want); err != nil {
			return 0, fmt.Errorf("the set's manifest is not one: %w", err)
		}
	}

	var had []placement

	// A RECORD OF PLACED LINKS THAT CANNOT BE READ IS PLACED AFRESH: a link is named by its
	// path's digest, so one forgotten only reaches nothing once its value is gone.
	raw, err = readSmall(filepath.Join(s.Root, placedName), maxRecord)

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		s.Log.Warn("could not read the record of placed links; placing afresh", "error", err)
	default:
		if err := json.Unmarshal(raw, &had); err != nil {
			s.Log.Warn("the record of placed links is not one; placing afresh", "error", err)

			had = nil
		}
	}

	// THE CHECKOUT'S LINKS ONLY ONCE IT IS A REPOSITORY: a link in an empty checkout would
	// stop the clone that fills it. They are placed by the first set that finds .git, or by
	// Place.
	checkout := s.checkout()
	if checkout != "" && !isRepository(checkout) {
		checkout = ""
	}

	dirs := map[workspacesecret.Root]string{workspacesecret.RootHome: s.Home, workspacesecret.RootCheckout: checkout}

	// WHAT THE SET NO LONGER HOLDS LOSES ITS LINK, and only a link of billet's own.
	var kept []placement

	for _, p := range had {
		if slices.ContainsFunc(want.Files, func(w placement) bool { return w.Root == p.Root && w.Rel == p.Rel }) {
			continue
		}

		if dirs[p.Root] == "" {
			if len(kept) < workspacesecret.MaxEntries {
				kept = append(kept, p)
			}

			continue
		}

		if err := removeLink(dirs[p.Root], p.Rel, s.target(p.ID)); err != nil {
			s.Log.Warn("could not remove a link to a value no longer held", "path", p.Rel, "error", err)

			// BOUNDED, so links that will never come away cannot grow the record past what it
			// is read back to: one forgotten reaches nothing once its value is gone.
			if len(kept) < workspacesecret.MaxEntries {
				kept = append(kept, p)
			}
		}
	}

	unplaced := 0
	// THE RECORD HOLDS WHAT IS PLACED FIRST, then what is kept for a later removal, never
	// more than it is read back to.
	var placed []placement

	var excluded []string

	for _, p := range want.Files {
		dir := dirs[p.Root]
		if dir == "" {
			continue
		}

		// EVERY DECLARED CHECKOUT PATH STAYS EXCLUDED, placed or not: what stands there in
		// place of billet's link is most often the owner's editor saving the value over it, a
		// plaintext file `git add -A` must not take.
		if p.Root == workspacesecret.RootCheckout {
			excluded = append(excluded, p.Rel)
		}

		ok, err := s.placeLink(dir, p.Rel, s.target(p.ID))
		if err != nil {
			s.Log.Warn("could not place a link", "path", p.Rel, "error", err)
		}

		if !ok {
			unplaced++

			continue
		}

		placed = append(placed, p)
	}

	placed = append(placed, kept[:min(len(kept), max(0, workspacesecret.MaxEntries-len(placed)))]...)

	if checkout != "" {
		if err := s.exclude(checkout, excluded); err != nil {
			s.Log.Warn("could not list the checkout's links in its git exclude file", "error", err)
		}
	}

	if raw, err := marshal(placed); err == nil {
		if err := s.writeRecord(placedName, raw); err != nil {
			s.Log.Warn("could not record the links placed", "error", err)
		}
	}

	return unplaced, nil
}

// checkout is the checkout's directory as Place recorded it, "" when none is, or when
// nothing is mounted there.
func (s *Store) checkout() string {
	raw, err := readSmall(filepath.Join(s.Root, checkoutName), 4096)
	if err != nil {
		return ""
	}

	dir := string(raw)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ""
	}

	if s.Ramfs && !mountRoot(dir) {
		return ""
	}

	return dir
}

// isRepository reports whether checkout holds a .git directory of its own, every
// component read without following a link.
func isRepository(checkout string) bool {
	root, err := openRoot(checkout)
	if err != nil {
		return false
	}
	defer unix.Close(root)

	git, err := openDir(root, ".git")
	if err != nil {
		return false
	}

	_ = unix.Close(git)

	return true
}

// mountRoot reports whether dir is a mount's root, read without following a link.
func mountRoot(dir string) bool {
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, dir, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_TYPE, &stx); err != nil {
		return false
	}

	return stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0
}

// beneath is how every path under a root is resolved: no link followed, nothing above
// the root, no mount crossed.
const beneath = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

// openRoot opens dir, every component of it not a link.
func openRoot(dir string) (int, error) {
	return unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
}

// openDir opens the directory name beneath dirfd.
func openDir(dirfd int, name string) (int, error) {
	return unix.Openat2(dirfd, name, &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: beneath})
}

// walk opens the directory that holds rel's last component beneath dir, making each
// missing directory the workspace user's when make says so, and answers it and that
// component; a missing directory without make is os.ErrNotExist.
func (s *Store) walk(dir, rel string, mk bool) (int, string, error) {
	fd, err := openRoot(dir)
	if err != nil {
		return -1, "", fmt.Errorf("open %s: %w", dir, err)
	}

	components := strings.Split(rel, "/")

	for _, c := range components[:len(components)-1] {
		next, err := openDir(fd, c)
		if errors.Is(err, unix.ENOENT) && mk {
			if merr := unix.Mkdirat(fd, c, 0o755); merr != nil && !errors.Is(merr, unix.EEXIST) {
				_ = unix.Close(fd)

				return -1, "", fmt.Errorf("make a directory: %w", merr)
			}

			next, err = openDir(fd, c)

			// GIVEN THROUGH THE DESCRIPTOR OF THE DIRECTORY OPENED, never by its name, which
			// another account writing here could have swapped for a link to a file of root's.
			if err == nil {
				if cerr := chownFD(next, s.UID, s.GID); cerr != nil {
					_ = unix.Close(next)
					_ = unix.Close(fd)

					return -1, "", fmt.Errorf("give a directory to the workspace user: %w", cerr)
				}
			}
		}

		_ = unix.Close(fd)

		if errors.Is(err, unix.ENOENT) {
			return -1, "", os.ErrNotExist
		}

		if err != nil {
			return -1, "", fmt.Errorf("open a directory: %w", err)
		}

		fd = next
	}

	return fd, components[len(components)-1], nil
}

// placeLink makes rel beneath dir a link to target, the workspace user's, where nothing
// stands or billet's own link does, and reports whether it holds that link.
func (s *Store) placeLink(dir, rel, target string) (bool, error) {
	fd, base, err := s.walk(dir, rel, true)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)

	if ours, exists := isLinkTo(fd, base, target); exists {
		return ours, nil
	}

	if err := unix.Symlinkat(target, fd, base); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return false, nil
		}

		return false, fmt.Errorf("make a link: %w", err)
	}

	// GIVEN THROUGH A DESCRIPTOR OF THE LINK ITSELF, read again as a link, never by its
	// name, which another account writing here could have swapped meanwhile.
	lfd, err := unix.Openat2(fd, base, &unix.OpenHow{Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: beneath})
	if err != nil {
		return true, fmt.Errorf("open the link placed: %w", err)
	}
	defer unix.Close(lfd)

	var st unix.Stat_t
	if err := unix.Fstat(lfd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false, nil
	}

	if err := chownFD(lfd, s.UID, s.GID); err != nil {
		return true, fmt.Errorf("give a link to the workspace user: %w", err)
	}

	return true, nil
}

// chownFD gives what fd, opened O_PATH or otherwise, names to uid and gid, through the
// descriptor alone.
func chownFD(fd, uid, gid int) error {
	return unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
}

// removeLink removes rel beneath dir when it is a link to target, and leaves anything
// else; a path whose directories are gone holds no link.
func removeLink(dir, rel, target string) error {
	var s Store

	fd, base, err := s.walk(dir, rel, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}
	defer unix.Close(fd)

	if ours, _ := isLinkTo(fd, base, target); !ours {
		return nil
	}

	// MOVED ASIDE FIRST, THEN JUDGED, so an editor saving the owner's file over the link
	// between the look and the removal never has that file removed: what was moved is
	// removed only when it is billet's link, and anything else is put back, or, its name
	// taken meanwhile, left beside it under the name it was moved to.
	aside := ".billet-removing-" + base
	if len(aside) > 255 {
		aside = aside[:255]
	}

	if err := unix.Renameat2(fd, base, fd, aside, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return fmt.Errorf("move a link aside: %w", err)
	}

	if ours, _ := isLinkTo(fd, aside, target); !ours {
		if err := unix.Renameat2(fd, aside, fd, base, unix.RENAME_NOREPLACE); err != nil {
			return fmt.Errorf("put back what stood at a link's path, left as %s: %w", aside, err)
		}

		return nil
	}

	if err := unix.Unlinkat(fd, aside, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove a link: %w", err)
	}

	return nil
}

// isLinkTo reports whether name in dirfd is a link to target, and whether anything
// stands there at all.
func isLinkTo(dirfd int, name, target string) (bool, bool) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, !errors.Is(err, unix.ENOENT)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false, true
	}

	buf := make([]byte, len(target)+1)

	n, err := unix.Readlinkat(dirfd, name, buf)

	return err == nil && n == len(target) && string(buf[:n]) == target, true
}

// The lines billet keeps in a checkout's .git/info/exclude.
const (
	excludeBegin = "# BEGIN billet workspace secrets: links to values held in memory, never committed\n"
	excludeEnd   = "# END billet workspace secrets\n"
	maxExclude   = 1 << 20
)

// exclude writes rels as the block billet keeps in checkout's .git/info/exclude, so git
// never offers to add a link: only a repository's own, a regular file of the workspace
// user's with one name. A checkout that is no repository, or whose .git is a file, is
// left alone.
func (s *Store) exclude(checkout string, rels []string) error {
	root, err := openRoot(checkout)
	if err != nil {
		return fmt.Errorf("open the checkout: %w", err)
	}
	defer unix.Close(root)

	git, err := openDir(root, ".git")
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open .git: %w", err)
	}
	defer unix.Close(git)

	info, err := openDir(git, "info")
	if errors.Is(err, unix.ENOENT) {
		if len(rels) == 0 {
			return nil
		}

		if err := unix.Mkdirat(git, "info", 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("make .git/info: %w", err)
		}

		info, err = openDir(git, "info")
		if err == nil {
			if cerr := chownFD(info, s.UID, s.GID); cerr != nil {
				_ = unix.Close(info)

				return fmt.Errorf("give .git/info to the workspace user: %w", cerr)
			}
		}
	}

	if err != nil {
		return fmt.Errorf("open .git/info: %w", err)
	}
	defer unix.Close(info)

	// NON-BLOCKING AND NO TERMINAL, so a FIFO or a device the owner put there neither holds
	// the receiver nor is acted on: anything but a regular file is refused below.
	fd, err := unix.Openat2(info, "exclude", &unix.OpenHow{
		Flags:   unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY,
		Resolve: beneath,
	})
	if errors.Is(err, unix.ENOENT) {
		if len(rels) == 0 {
			return nil
		}

		fd, err = unix.Openat2(info, "exclude", &unix.OpenHow{
			Flags: unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_CREAT | unix.O_EXCL, Mode: 0o644,
			Resolve: beneath,
		})
		if err == nil {
			err = unix.Fchown(fd, s.UID, s.GID)
		}
	}

	if err != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}

		return fmt.Errorf("open .git/info/exclude: %w", err)
	}

	f := os.NewFile(uintptr(fd), "exclude")
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("read .git/info/exclude: %w", err)
	}

	// ONLY A FILE OF THE WORKSPACE USER'S WITH ONE NAME is written as root: a link made to
	// another file would have root write it.
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || int(st.Uid) != s.UID || st.Size > maxExclude {
		return errors.New(".git/info/exclude is not a file of the workspace user's alone")
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxExclude+1))
	if err != nil {
		return fmt.Errorf("read .git/info/exclude: %w", err)
	}

	out := withBlock(string(raw), append(rels, s.stillStanding(root, string(raw), rels)...))
	if out == string(raw) {
		return nil
	}

	if _, err := f.WriteAt([]byte(out), 0); err != nil {
		return fmt.Errorf("write .git/info/exclude: %w", err)
	}

	if err := f.Truncate(int64(len(out))); err != nil {
		return fmt.Errorf("write .git/info/exclude: %w", err)
	}

	return nil
}

// stillStanding is every path the block in text lists that rels no longer does, and at
// which something other than billet's own link stands, or might: most often the value
// an editor saved over a link in plaintext, which `git add -A` must not take once its
// secret is withdrawn. A path where nothing stands, or only billet's link, leaves the
// block; the owner removes the file to remove the line. Bounded as a set is.
func (s *Store) stillStanding(checkout int, text string, rels []string) []string {
	var out []string

	for _, rel := range blockRels(text) {
		if len(out) >= workspacesecret.MaxEntries {
			break
		}

		if slices.Contains(rels, rel) || slices.Contains(out, rel) {
			continue
		}

		if s.standsOther(checkout, rel) {
			out = append(out, rel)
		}
	}

	return out
}

// standsOther reports whether something other than billet's link stands at rel beneath
// the checkout, or might: anything it cannot read says yes.
func (s *Store) standsOther(checkout int, rel string) bool {
	dir, base := filepath.Split(rel)

	parent := checkout
	if dir != "" {
		fd, err := unix.Openat2(checkout, strings.TrimSuffix(dir, "/"), &unix.OpenHow{
			Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: beneath,
		})
		if errors.Is(err, unix.ENOENT) {
			return false
		}

		if err != nil {
			return true
		}
		defer unix.Close(fd)

		parent = fd
	}

	ours, present := isLinkTo(parent, base, s.target(fileID(workspacesecret.RootCheckout, rel)))

	return present && !ours
}

// blockRels is the paths the block in text lists, as their patterns were written.
func blockRels(text string) []string {
	begin := strings.Index(text, excludeBegin)
	if begin < 0 {
		return nil
	}

	body := text[begin+len(excludeBegin):]

	end := strings.Index(body, excludeEnd)
	if end < 0 {
		return nil
	}

	var out []string

	for line := range strings.Lines(body[:end]) {
		pattern, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "/")
		if !ok || pattern == "" {
			continue
		}

		var b strings.Builder

		escaped := false

		for _, r := range pattern {
			if r == '\\' && !escaped {
				escaped = true

				continue
			}

			escaped = false

			b.WriteRune(r)
		}

		if p, err := workspacesecret.ParsePath(b.String()); err == nil && p.Root == workspacesecret.RootCheckout &&
			p.Rel == b.String() {
			out = append(out, b.String())
		}
	}

	return out
}

// withBlock is text with billet's block replaced by one listing rels, or removed when
// rels is empty.
func withBlock(text string, rels []string) string {
	if begin := strings.Index(text, excludeBegin); begin >= 0 {
		if end := strings.Index(text[begin:], excludeEnd); end >= 0 {
			text = text[:begin] + text[begin+end+len(excludeEnd):]
		}
	}

	if len(rels) == 0 {
		return text
	}

	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}

	var b strings.Builder

	b.WriteString(text)
	b.WriteString(excludeBegin)

	for _, rel := range rels {
		b.WriteString("/")
		b.WriteString(gitPattern(rel))
		b.WriteString("\n")
	}

	b.WriteString(excludeEnd)

	return b.String()
}

// gitPattern is rel as a pattern git matches literally: every character git reads as
// a wildcard, a negation, a comment or trimmed space, escaped. A path carries no
// backslash (workspacesecret.ParsePath).
func gitPattern(rel string) string {
	var b strings.Builder

	for _, r := range rel {
		if strings.ContainsRune(`*?[]!# `, r) {
			b.WriteByte('\\')
		}

		b.WriteRune(r)
	}

	return b.String()
}

// ReadEnvironment is the environment the store at root holds, NAME=value each, nil for
// none: what a terminal session adds to its own. A name the rules refuse is left out.
func ReadEnvironment(root string) ([]string, error) {
	raw, err := readSmall(filepath.Join(root, setName, envName), workspacesecret.MaxEnvironment)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("guestsecrets: read the environment: %w", err)
	}

	var env []string

	for record := range strings.SplitSeq(string(raw), "\x00") {
		name, _, ok := strings.Cut(record, "=")
		if !ok || workspacesecret.CheckEnvName(name) != nil {
			continue
		}

		env = append(env, record)
	}

	return env, nil
}
