package egress

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// ExclusionDir is where a node takes the exclusion on its network namespace's egress
// tables (ADR-049): the host's lock directory, which billet's tmpfiles entry makes at
// boot and the node unit names writable. A FIXED PATH, never node.lock_dir: two nodes
// configured with different lock directories would otherwise both own one namespace's
// tables.
const ExclusionDir = "/run/billet/locks"

// maxHolderRecord bounds reading the holder's record, and maxHolderIDRecord its identity's,
// which holds a predecessor's line beside the holder's own while a holder takes over.
const (
	maxHolderRecord   = 512
	maxHolderIDRecord = 2 * maxHolderRecord
)

// ErrExclusionHeld says another process owns this network namespace's egress tables.
var ErrExclusionHeld = errors.New("another billet node owns this network namespace's egress tables")

// exclusion is the one owner of a network namespace's egress tables: a flock on a file
// named for the namespace, held for as long as the process owns them, its holder's pid
// and state directory written into it.
//
// ONE OWNER, BECAUSE THE TABLES AND THE MARKS ARE THE NAMESPACE'S (#1197). The tables
// are named namespace-wide and so is the mark space a guest's DNS is redirected by, and
// each process knows only what the kernel held when it started: a second process would
// take another's interface names as rules to clear and its marks as free.
type exclusion struct {
	// path is the lock file; empty is the namespace's own under ExclusionDir.
	path string

	mu   sync.Mutex
	held *os.File

	// handed is held as nft's children are handed it (dupHeld), under fdMu alone: take holds
	// mu while mayTakeOver runs nft.
	fdMu   sync.Mutex
	handed *os.File
}

// Holder is who a network namespace's egress exclusion names: the pid and the egress
// state directory its holder wrote, as it wrote them, and that directory's device and
// inode as its holder saw them (#1297), when its identity record says them.
type Holder struct {
	PID      int
	StateDir string
	id       dirID
}

// openStateDir opens the directory at the record's path, proved, on the descriptor it
// answers, the one its holder named where the record says its identity (#1297): what is read
// of it is read through that descriptor, so a directory renamed or mounted over in between is
// never read in its place. Nil, with no error, when nothing is there: a holder that is gone
// left nothing at its path. Could-not-tell is an error.
func (h Holder) openStateDir() (*os.File, error) {
	f, err := os.OpenFile(h.StateDir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // nothing there is not an error
	}

	if err != nil {
		return nil, err
	}

	if !h.id.known {
		return f, nil
	}

	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}

	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !ok:
		return nil, errors.Join(fmt.Errorf("%s's stat carries no device and inode", h.StateDir), f.Close())
	case devOf(st) != h.id.dev || st.Ino != h.id.ino:
		return nil, errors.Join(fmt.Errorf("%s is not the directory its holder named there (device %d, inode %d), "+
			"so its records cannot be read; if this node's own egress state directory was made again at that path "+
			"and no other node's guest runs, remove the holder's identity record (%s beside the exclusion's lock) "+
			"while no node holds it", h.StateDir, h.id.dev, h.id.ino, filepath.Base(HolderIDPath("egress.lock"))),
			f.Close())
	}

	return f, nil
}

// Names says whether this record names the egress state directory dir, as a node that
// would take the exclusion sees it: by the device and inode the record carries, which two
// nodes seeing different directories at one path do not share; and by its path, or one
// directory under two names, for a record that carries none. Could-not-tell is no.
func (h Holder) Names(dir string) bool {
	if h.StateDir == "" {
		return false
	}

	byPath := h.StateDir == dir || sameDir(h.StateDir, dir)

	// THE IDENTITY AND THE PATH TOGETHER where an identity is recorded: an inode number freed
	// and given to another directory elsewhere on the filesystem is no proof it is this one.
	if h.id.known {
		id, err := dirIdentity(dir)

		return byPath && err == nil && id.dev == h.id.dev && id.ino == h.id.ino
	}

	return byPath
}

func (h Holder) String() string {
	return fmt.Sprintf("pid %d with state directory %s", h.PID, h.StateDir)
}

// ExclusionPath is the lock file this process's network namespace is owned through:
// one per namespace, named by the namespace's device and inode.
func ExclusionPath() (string, error) {
	dev, ino, err := netnsKey()
	if err != nil {
		return "", err
	}

	return filepath.Join(ExclusionDir, fmt.Sprintf("egress-%d-%d.lock", dev, ino)), nil
}

// lockPath is the file this exclusion takes.
func (e *exclusion) lockPath() (string, error) {
	if e.path != "" {
		return e.path, nil
	}

	return ExclusionPath()
}

// ErrTablesInUse says the exclusion is free but its tables still carry a running guest of
// another node's, which this process holds no record of: a node of another deployment's
// that is restarting, or that ended with its guests still running.
var ErrTablesInUse = errors.New("this network namespace's egress tables still carry another node's running guest")

// take holds the exclusion for this process, writing stateDir as its holder's. It
// answers ErrExclusionHeld naming the holder when another holds it, and any failure to
// place or read the lock as itself: could-not-tell is never taken for free.
//
// A FREE EXCLUSION LAST HELD BY ANOTHER NODE is taken only once mayTakeOver, asked while
// the lock is held and before the record is written, says nothing of that node's still
// runs; otherwise it is let go again with its record as it stood, so that node's next
// process takes it back (ADR-049).
//
// THE LOCK AND ITS RECORD ARE OPENED RELATIVE TO THEIR DIRECTORY, once it is proved this
// user's or root's and writable by nobody else (#1297): one that someone else could write
// to could have its names replaced between a check and a use.
func (e *exclusion) take(stateDir string, mayTakeOver func(previous Holder) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.held != nil {
		return nil
	}

	// THE DIRECTORY AS EVERY PROCESS NAMES IT, whatever directory each started in: a
	// relative one would be read by another against its own.
	stateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return fmt.Errorf("egress: name the state directory absolutely: %w", err)
	}

	if err := CheckHolderRecord(stateDir); err != nil {
		return err
	}

	// NAMED BY ITS IDENTITY AS WELL AS ITS PATH, where it exists (a node's prepare makes it
	// first): two nodes that see different directories at one path are told apart (#1297).
	id, err := dirIdentity(stateDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("egress: read the identity of %s: %w", stateDir, err)
	}

	record := holderRecord(os.Getpid(), stateDir)

	path, err := e.lockPath()
	if err != nil {
		return fmt.Errorf("egress: find this network namespace's exclusion: %w", err)
	}

	dir, err := openLockDir(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("egress: place %s: %w", path, err)
	}
	defer dir.Close()

	name, holderName := filepath.Base(path), filepath.Base(HolderPath(path))

	f, err := openLockAt(dir, name)
	if err != nil {
		return err
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return errors.Join(fmt.Errorf("egress: take %s: %w", path, err), f.Close())
		}

		holder, readErr := readHolderAt(dir, holderName)
		pid, locked, lockErr := lockedByAnyone(f)

		_ = f.Close()

		// THE RECORD NAMES THE HOLDER ONLY WHEN THE KERNEL SAYS ITS PID HOLDS THE LOCK.
		switch {
		case readErr != nil:
			return fmt.Errorf("%w (%s, whose holder could not be read: %w)", ErrExclusionHeld, path, readErr)
		case lockErr == nil && locked && pid == holder.PID:
			return fmt.Errorf("%w: %s, through %s", ErrExclusionHeld, holder, path)
		case lockErr == nil && locked:
			return fmt.Errorf("%w: pid %d, through %s, whose record still names its predecessor (%s)",
				ErrExclusionHeld, pid, path, holder)
		}

		return fmt.Errorf("%w (%s; who holds it could not be confirmed, its record naming %s)", ErrExclusionHeld,
			path, holder)
	}

	// THE NAME STILL NAMES WHAT WAS LOCKED: a file unlinked under its holder and made again
	// would otherwise give the namespace a second owner.
	if err := sameFileAt(f, dir, name); err != nil {
		return errors.Join(fmt.Errorf("egress: take %s: %w", path, err), f.Close())
	}

	// NO RECORD ONLY WHEN THERE IS NONE: one that cannot be read is could-not-tell, since
	// it may name an owner whose guests still run.
	prev, err := readHolderAt(dir, holderName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fmt.Errorf("egress: read who held %s last: %w", path, err), f.Close())
	}

	if !prev.Names(stateDir) {
		if err := mayTakeOver(prev); err != nil {
			return errors.Join(err, f.Close())
		}
	}

	// ITS IDENTITY FIRST, in a record of its own that names the same pid and directory, so a
	// release that reads only the holder's record (one without #1297) still reads this one,
	// and a reader trusts an identity only beside the record it matches. THE PREDECESSOR'S
	// STAYS IN IT UNTIL THE HOLDER'S RECORD IS REPLACED: a holder that dies between the two
	// writes leaves the predecessor's record beside an identity that still names it.
	idName := filepath.Base(HolderIDPath(path))

	writeID := func(lines string) error {
		if lines == "" {
			if err := os.Remove(filepath.Join(dirName(dir), idName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}

			return nil
		}

		_, err := (durablefile.Installer{}).Install(dirName(dir), idName, 0o600, func(w io.Writer) error {
			_, err := io.WriteString(w, lines)

			return err
		})

		return err
	}

	mine := ""
	if id.known {
		mine = holderIDRecord(os.Getpid(), stateDir, id)
	}

	predecessor := ""
	if prev.id.known {
		predecessor = holderIDRecord(prev.PID, prev.StateDir, prev.id)
	}

	if err := writeID(predecessor + mine); err != nil {
		return errors.Join(fmt.Errorf("egress: write the identity of %s's holder: %w", path, err), f.Close())
	}

	// THE HOLDER'S OWN RECORD, written only once the lock is held, so what a refused process
	// reads is the holder's; and installed whole, by a rename beside the lock, so a process
	// that dies while writing it leaves its predecessor's record, never an empty one that
	// would let another node take tables whose last owner's guests still run. INTO THE
	// DIRECTORY HELD OPEN, by its descriptor's name where the platform has one.
	if _, err := (durablefile.Installer{}).Install(dirName(dir), holderName, 0o600,
		func(w io.Writer) error {
			_, err := io.WriteString(w, record)

			return err
		}); err != nil {
		return errors.Join(fmt.Errorf("egress: write the holder of %s: %w", path, err), f.Close())
	}

	// THEN ITS OWN ALONE. A failure leaves both lines, of which a reader takes the one that
	// names the holder's record.
	if predecessor != "" {
		if err := writeID(mine); err != nil {
			return errors.Join(fmt.Errorf("egress: write the identity of %s's holder: %w", path, err), f.Close())
		}
	}

	e.held = f

	e.fdMu.Lock()
	e.handed = f
	e.fdMu.Unlock()

	return nil
}

// holds says whether this process holds the exclusion now.
func (e *exclusion) holds() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.held != nil
}

// release lets the exclusion go. The record stays: the next holder writes its own. A
// child an nft run was handed the lock to keeps it until that child exits (dupHeld).
func (e *exclusion) release() {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.fdMu.Lock()
	e.handed = nil
	e.fdMu.Unlock()

	if e.held != nil {
		_ = e.held.Close()
		e.held = nil
	}
}

// dupHeld is a descriptor of the held lock for a child to inherit, nil when none is held:
// a flock belongs to the open file, so the kernel keeps the exclusion until every
// descriptor of it has closed, and a mutating nft a killed owner had started cannot commit
// after a successor has taken the tables (#1297). The caller closes it once the child has
// started. Under a lock of its own, never mu, which take holds while mayTakeOver runs nft.
func (e *exclusion) dupHeld() (*os.File, error) {
	e.fdMu.Lock()
	defer e.fdMu.Unlock()

	if e.handed == nil {
		return nil, nil //nolint:nilnil // nothing held is not an error
	}

	fd, err := dupCloexec(int(e.handed.Fd()))
	if err != nil {
		return nil, fmt.Errorf("egress: hand the exclusion to nft: %w", err)
	}

	return os.NewFile(uintptr(fd), e.handed.Name()), nil
}

// CheckHolderRecord answers nil when a node whose egress state directory is stateDir can
// name it in the exclusion's record, which a reader refuses past maxHolderRecord bytes: the
// one rule a node's start and `billet check` both apply.
func CheckHolderRecord(stateDir string) error {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return fmt.Errorf("egress: name the state directory absolutely: %w", err)
	}

	// THE WIDEST A RECORD OF IT CAN BE: the largest pid and device and inode numbers.
	if len(holderIDRecord(math.MaxInt32, abs, dirID{dev: math.MaxUint64, ino: math.MaxUint64, known: true})) >
		maxHolderRecord {
		return fmt.Errorf("egress: the state directory %s is too long to name in the exclusion's record", abs)
	}

	return nil
}

// dirID is a directory's identity: its device and inode, when known.
type dirID struct {
	dev, ino uint64
	known    bool
}

// dirIdentity reads path's identity, following a link at it as every reader of the path
// does.
func dirIdentity(path string) (dirID, error) {
	info, err := os.Stat(path)
	if err != nil {
		return dirID{}, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return dirID{}, errors.New("its stat carries no device and inode")
	}

	return dirID{dev: devOf(st), ino: st.Ino, known: true}, nil
}

// holderRecord is the one line a holder writes: its pid and its state directory quoted.
func holderRecord(pid int, stateDir string) string {
	return fmt.Sprintf("pid=%d state_dir=%s\n", pid, strconv.Quote(stateDir))
}

// holderIDRecord is the holder's identity record: its record's line, and its state
// directory's device and inode.
func holderIDRecord(pid int, stateDir string, id dirID) string {
	return fmt.Sprintf("pid=%d state_dir=%s dev=%d ino=%d\n", pid, strconv.Quote(stateDir), id.dev, id.ino)
}

// HolderIDPath is the record of the identity of the state directory the holder at lock
// names (#1297), beside its record.
func HolderIDPath(lock string) string { return HolderPath(lock) + ".id" }

// openLockDir opens the exclusion's directory, made if missing, refusing a link at its
// name and one anybody but this user or root owns or can write to.
func openLockDir(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("egress: create %s: %w", dir, err)
	}

	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("egress: open %s: %w", dir, err)
	}

	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("egress: stat %s: %w", dir, err), f.Close())
	}

	if err := lockDirSafe(dir, info); err != nil {
		return nil, errors.Join(err, f.Close())
	}

	return f, nil
}

// lockDirSafe refuses a lock directory anybody but this user or root owns or can write to:
// its names could be replaced between a check and a use.
func lockDirSafe(dir string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !ok:
		return fmt.Errorf("egress: %s's stat carries no owner", dir)
	case !info.IsDir():
		return fmt.Errorf("egress: %s is not a directory", dir)
	case st.Uid != 0 && int(st.Uid) != os.Geteuid():
		return fmt.Errorf("egress: %s is owned by uid %d, neither root nor this user, so its names could be "+
			"replaced under the lock", dir, st.Uid)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("egress: %s is writable by others (%s), so its names could be replaced under the lock",
			dir, info.Mode().Perm())
	}

	return nil
}

// openLockAt opens the lock file in dir for writing without following a link at its name,
// and only a regular file.
func openLockAt(dir *os.File, name string) (*os.File, error) {
	fd, err := openatCloexec(dir, name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("egress: open %s: %w", filepath.Join(dir.Name(), name), err)
	}

	f := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))

	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("egress: stat %s: %w", f.Name(), err), f.Close())
	}

	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("egress: %s is not a regular file", f.Name()), f.Close())
	}

	return f, nil
}

// sameFileAt says whether name in dir still names f's file.
func sameFileAt(f *os.File, dir *os.File, name string) error {
	held, err := f.Stat()
	if err != nil {
		return err
	}

	id, err := regularfile.OpenIdentityAt(dir, name)
	if err != nil {
		return fmt.Errorf("the lock's name could not be read again: %w", err)
	}
	defer id.Close()

	named, err := id.Stat()
	if err != nil {
		return fmt.Errorf("the lock's name could not be read again: %w", err)
	}

	if !os.SameFile(held, named) {
		return errors.New("the lock's name was replaced while it was taken")
	}

	return nil
}

// readHolderAt reads the holder's record name in dir, with its identity where its record
// beside it matches; a record that is not there is fs.ErrNotExist, as no holder has written
// one.
func readHolderAt(dir *os.File, name string) (Holder, error) {
	read := func(name string, limit int64) ([]byte, error) {
		f, _, err := regularfile.OpenAt(dir, name)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		return regularfile.ReadAllLimited(f, f.Name(), limit)
	}

	raw, err := read(name, maxHolderRecord)
	if err != nil {
		return Holder{}, err
	}

	holder, err := parseHolder(raw)
	if err != nil {
		return Holder{}, err
	}

	idRaw, err := read(name+".id", maxHolderIDRecord)

	return withIdentity(holder, idRaw, err)
}

// withIdentity is holder with the identity its identity record raw says, read with readErr:
// none where there is no such record or it names another holder, which a holder that knew
// no identity, or an earlier one, leaves; one that cannot be read is could-not-tell.
func withIdentity(holder Holder, raw []byte, readErr error) (Holder, error) {
	switch {
	case errors.Is(readErr, fs.ErrNotExist):
		return holder, nil
	case readErr != nil:
		return Holder{}, fmt.Errorf("the holder's identity could not be read: %w", readErr)
	}

	body, ok := bytes.CutSuffix(raw, []byte("\n"))
	if !ok {
		return Holder{}, errors.New("the holder's identity does not end its line")
	}

	// EVERY LINE ONE A HOLDER WRITES, at most a predecessor's and its own; the one that names
	// the holder's record is its identity.
	lines := strings.Split(string(body), "\n")
	if len(lines) > 2 {
		return Holder{}, errors.New("the holder's identity holds more lines than any holder writes")
	}

	matched := false

	for _, line := range lines {
		var (
			pid      int
			dev, ino uint64
		)

		pidField, rest, _ := strings.Cut(line, " state_dir=")

		if n, err := fmt.Sscanf(pidField, "pid=%d", &pid); err != nil || n != 1 {
			return Holder{}, errors.New("the holder's identity names no pid")
		}

		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return Holder{}, errors.New("the holder's identity names no quoted state directory")
		}

		dir, err := strconv.Unquote(quoted)
		if err != nil {
			return Holder{}, errors.New("the holder's identity names no quoted state directory")
		}

		if n, err := fmt.Sscanf(rest[len(quoted):], " dev=%d ino=%d", &dev, &ino); err != nil || n != 2 ||
			holderIDRecord(pid, dir, dirID{dev: dev, ino: ino, known: true}) != line+"\n" {
			return Holder{}, errors.New("the holder's identity is not one a holder writes")
		}

		// TWO LINES NAMING THE RECORD WITH TWO IDENTITIES say nothing of which is its: it is
		// read as recording none, and own-ness falls back to the directory's path.
		if pid == holder.PID && dir == holder.StateDir {
			id := dirID{dev: dev, ino: ino, known: true}
			if matched && holder.id != id {
				holder.id = dirID{}

				return holder, nil
			}

			holder.id, matched = id, true
		}
	}

	return holder, nil
}

// sameDir says whether two paths name one directory, as a state directory moved to a link
// or a bind mount of itself does; could-not-tell is no.
func sameDir(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)

	switch {
	case errA == nil && errB == nil:
		return os.SameFile(ia, ib)
	case errors.Is(errA, fs.ErrNotExist) && errors.Is(errB, fs.ErrNotExist) &&
		filepath.Base(a) == filepath.Base(b) && filepath.Dir(a) != a && filepath.Dir(b) != b:
		// NOT MADE YET UNDER EITHER NAME (a node makes its egress directory at its first
		// attach): one name under the same parent is one directory.
		return sameDir(filepath.Dir(a), filepath.Dir(b))
	default:
		return false
	}
}

// HolderPath is the record of who holds, or last held, the exclusion at lock: a file
// beside the lock, replaced whole by each holder, so the lock itself is never rewritten.
func HolderPath(lock string) string { return lock + ".holder" }

// readHolderFile reads the holder's record at path, with its identity where its record
// beside it matches; a record that is not there is fs.ErrNotExist, as no holder has written
// one.
func readHolderFile(path string) (Holder, error) {
	raw, err := regularfile.ReadFile(path, maxHolderRecord, regularfile.Options{NoFollow: true})
	if err != nil {
		return Holder{}, err
	}

	holder, err := parseHolder(raw)
	if err != nil {
		return Holder{}, err
	}

	idRaw, err := regularfile.ReadFile(path+".id", maxHolderIDRecord, regularfile.Options{NoFollow: true})

	return withIdentity(holder, idRaw, err)
}

// parseHolder reads `pid=<pid> state_dir=<quoted path>`.
func parseHolder(raw []byte) (Holder, error) {
	if len(raw) > maxHolderRecord {
		return Holder{}, errors.New("the record is longer than any holder writes")
	}

	line, ok := bytes.CutSuffix(raw, []byte("\n"))
	if !ok || bytes.ContainsRune(line, '\n') {
		return Holder{}, errors.New("the record is not one line")
	}

	pidField, dirField, ok := strings.Cut(string(line), " ")
	if !ok {
		return Holder{}, errors.New("the record does not name a pid and a state directory")
	}

	rawPID, ok := strings.CutPrefix(pidField, "pid=")
	if !ok {
		return Holder{}, errors.New("the record does not begin with a pid")
	}

	pid, err := strconv.Atoi(rawPID)
	if err != nil || pid <= 0 {
		return Holder{}, errors.New("the record's pid is not one")
	}

	rawDir, ok := strings.CutPrefix(dirField, "state_dir=")
	if !ok {
		return Holder{}, errors.New("the record does not name a state directory")
	}

	dir, err := strconv.Unquote(rawDir)
	if err != nil {
		return Holder{}, errors.New("the record's state directory is not quoted")
	}

	if !filepath.IsAbs(dir) {
		return Holder{}, errors.New("the record names no absolute state directory")
	}

	return Holder{PID: pid, StateDir: dir}, nil
}

// ExclusionState is what a look at a namespace's exclusion found, changing nothing.
type ExclusionState struct {
	// Held says a process holds it; Holder is who its record names, read only then.
	Held   bool
	Holder Holder
	// Last is who the record names while nobody holds it, the zero Holder when it names
	// nobody: the node that takes the tables back whatever runs.
	Last Holder
}

// LookAtExclusion says whether this network namespace's egress exclusion is held and
// by whom, without taking it: a look that held it for an instant could make a starting
// node's Prepare find it held. It reads the record and asks the kernel's table of locks
// whether the file is locked; an error is could-not-tell.
func LookAtExclusion() (ExclusionState, error) {
	path, err := ExclusionPath()
	if err != nil {
		return ExclusionState{}, err
	}

	return lookAt(path, look{inInitialPIDNamespace: inInitialPIDNamespace})
}

// look is what lookAt asks of its process, and a pause a test steps into between its two
// reads of a free lock.
type look struct {
	// inInitialPIDNamespace says whether the kernel's table of locks shows this process
	// every holder.
	inInitialPIDNamespace func() (bool, error)
	// between runs after the first read of a lock found free or missing and before the
	// second; nil in production.
	between func()
}

// lookAt is LookAtExclusion for the lock at path, opened only as a regular file, so
// nothing at its name can hold the look.
//
// THE RECORD IS THE HOLDER'S ONLY WHEN IT NAMES THE PID THE KERNEL SAYS HOLDS THE LOCK: a
// holder that has just taken it has not yet written its own, and its predecessor's would
// otherwise be read as the owner's.
//
// A LOCK THE TABLE SHOWS FREE IS FREE ONLY TO A PROCESS IN THE INITIAL PID NAMESPACE: the
// kernel lists a lock only where its holder's pid can be named (Linux 4.20 and later), so
// in any other a holder outside it reads as nobody (measured on kernel 7.0, 2026-12-03:
// a held flock is absent from /proc/locks read from `unshare -p -f --mount-proc`). There
// it is could-not-tell (#1297).
func lookAt(path string, l look) (ExclusionState, error) {
	pause := func() {
		if l.between != nil {
			l.between()
		}
	}

	// ONLY IN A DIRECTORY A TAKER WOULD TAKE IT IN, so the look and the node agree: one
	// anybody else can write to answers nothing (#1297). Nothing there is nobody's.
	switch info, err := os.Lstat(filepath.Dir(path)); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return ExclusionState{}, fmt.Errorf("egress: look at %s: %w", filepath.Dir(path), err)
	default:
		if err := lockDirSafe(filepath.Dir(path), info); err != nil {
			return ExclusionState{}, err
		}
	}

	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		// NOBODY HOLDS WHAT IS NOT THERE, but a record beside it still names who last did,
		// which a taker reads (take).
		last, err := readHolderFile(HolderPath(path))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			last = Holder{}
		case err != nil:
			return ExclusionState{}, fmt.Errorf("egress: read who held %s last: %w", path, err)
		}

		pause()

		// STILL NOT THERE ONCE THE RECORD IS READ, or the record may be a new holder's.
		switch _, err := os.Lstat(path); {
		case err == nil:
			return ExclusionState{}, fmt.Errorf("egress: %s was made while it was looked at", path)
		case !errors.Is(err, fs.ErrNotExist):
			return ExclusionState{}, fmt.Errorf("egress: look at %s again: %w", path, err)
		}

		return ExclusionState{Last: last}, nil
	}

	if err != nil {
		return ExclusionState{}, fmt.Errorf("egress: open %s: %w", path, err)
	}
	defer f.Close()

	pid, held, err := lockedByAnyone(f)
	if err != nil {
		return ExclusionState{}, err
	}

	if !held {
		initial, err := l.inInitialPIDNamespace()

		switch {
		case err != nil:
			return ExclusionState{}, fmt.Errorf("egress: whether the kernel's locks show every holder of %s "+
				"could not be told: %w", path, err)
		case !initial:
			return ExclusionState{}, fmt.Errorf("egress: %s reads as free, and this process is not in the "+
				"initial pid namespace, whose locks alone the kernel shows it all of", path)
		}

		last, err := readHolderFile(HolderPath(path))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			last = Holder{}
		case err != nil:
			return ExclusionState{}, fmt.Errorf("egress: read who held %s last: %w", path, err)
		}

		pause()

		// STILL FREE ONCE THE RECORD IS READ, or the record may be a new holder's.
		_, heldNow, err := lockedByAnyone(f)

		switch {
		case err != nil:
			return ExclusionState{}, err
		case heldNow:
			return ExclusionState{}, fmt.Errorf("egress: %s was taken while it was looked at", path)
		}

		return ExclusionState{Last: last}, nil
	}

	holder, err := readHolderFile(HolderPath(path))
	if err != nil {
		return ExclusionState{Held: true}, fmt.Errorf("egress: %s is held, and its holder could not be read: %w", path,
			err)
	}

	if holder.PID != pid {
		return ExclusionState{Held: true}, fmt.Errorf("egress: %s is held by pid %d, and its record names pid %d: "+
			"its holder may not have written its own yet", path, pid, holder.PID)
	}

	return ExclusionState{Held: true, Holder: holder}, nil
}

// dupCloexec duplicates fd close-on-exec, under the fork lock, so no child started
// meanwhile inherits it by accident.
func dupCloexec(fd int) (int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	dup, err := syscall.Dup(fd)
	if err != nil {
		return -1, err
	}

	syscall.CloseOnExec(dup)

	return dup, nil
}
