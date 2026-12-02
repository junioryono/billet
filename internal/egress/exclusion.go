package egress

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// maxHolderRecord bounds reading the holder's record.
const maxHolderRecord = 512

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
}

// Holder is who a network namespace's egress exclusion names: the pid and the egress
// state directory its holder wrote, as it wrote them.
type Holder struct {
	PID      int
	StateDir string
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
func (e *exclusion) take(stateDir string, mayTakeOver func(previous string) error) error {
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

	// NO RECORD THE READER WOULD REFUSE: one it cannot read is could-not-tell.
	record := fmt.Sprintf("pid=%d state_dir=%s\n", os.Getpid(), strconv.Quote(stateDir))
	if len(record) > maxHolderRecord {
		return fmt.Errorf("egress: the state directory %s is too long to name in the exclusion's record", stateDir)
	}

	path, err := e.lockPath()
	if err != nil {
		return fmt.Errorf("egress: find this network namespace's exclusion: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("egress: create the directory of %s: %w", path, err)
	}

	f, err := openLock(path)
	if err != nil {
		return err
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return errors.Join(fmt.Errorf("egress: take %s: %w", path, err), f.Close())
		}

		holder, readErr := readHolderFile(HolderPath(path))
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
	if err := sameFile(f, path); err != nil {
		return errors.Join(fmt.Errorf("egress: take %s: %w", path, err), f.Close())
	}

	// NO RECORD ONLY WHEN THERE IS NONE: one that cannot be read is could-not-tell, since
	// it may name an owner whose guests still run.
	prev, err := readHolderFile(HolderPath(path))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fmt.Errorf("egress: read who held %s last: %w", path, err), f.Close())
	}

	if prev.StateDir != stateDir && !sameDir(prev.StateDir, stateDir) {
		if err := mayTakeOver(prev.StateDir); err != nil {
			return errors.Join(err, f.Close())
		}
	}

	// THE HOLDER'S OWN RECORD, written only once the lock is held, so what a refused process
	// reads is the holder's; and installed whole, by a rename beside the lock, so a process
	// that dies while writing it leaves its predecessor's record, never an empty one that
	// would let another node take tables whose last owner's guests still run.
	if _, err := (durablefile.Installer{}).Install(filepath.Dir(path), filepath.Base(HolderPath(path)), 0o600,
		func(w io.Writer) error {
			_, err := io.WriteString(w, record)

			return err
		}); err != nil {
		return errors.Join(fmt.Errorf("egress: write the holder of %s: %w", path, err), f.Close())
	}

	e.held = f

	return nil
}

// holds says whether this process holds the exclusion now.
func (e *exclusion) holds() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.held != nil
}

// release lets the exclusion go. The record stays: the next holder writes its own.
func (e *exclusion) release() {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.held != nil {
		_ = e.held.Close()
		e.held = nil
	}
}

// SameStateDir says whether two paths name one state directory: equal, or one directory by
// two names (a link or a bind mount of itself), as take judges a record its own.
func SameStateDir(a, b string) bool { return a == b || sameDir(a, b) }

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

// sameFile says whether path still names f's file.
func sameFile(f *os.File, path string) error {
	held, err := f.Stat()
	if err != nil {
		return err
	}

	named, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("the lock's name could not be read again: %w", err)
	}

	if !os.SameFile(held, named) {
		return errors.New("the lock's name was replaced while it was taken")
	}

	return nil
}

// openLock opens the lock file for writing without following a link at its name, and
// only a regular file.
func openLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("egress: open %s: %w", path, err)
	}

	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("egress: stat %s: %w", path, err), f.Close())
	}

	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("egress: %s is not a regular file", path), f.Close())
	}

	return f, nil
}

// HolderPath is the record of who holds, or last held, the exclusion at lock: a file
// beside the lock, replaced whole by each holder, so the lock itself is never rewritten.
func HolderPath(lock string) string { return lock + ".holder" }

// readHolderFile reads the holder's record at path; a record that is not there is
// fs.ErrNotExist, as no holder has written one.
func readHolderFile(path string) (Holder, error) {
	raw, err := regularfile.ReadFile(path, maxHolderRecord, regularfile.Options{NoFollow: true})
	if err != nil {
		return Holder{}, err
	}

	return parseHolder(raw)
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

	return lookAt(path)
}

// lookAt is LookAtExclusion for the lock at path, opened only as a regular file, so
// nothing at its name can hold the look.
//
// THE RECORD IS THE HOLDER'S ONLY WHEN IT NAMES THE PID THE KERNEL SAYS HOLDS THE LOCK: a
// holder that has just taken it has not yet written its own, and its predecessor's would
// otherwise be read as the owner's.
func lookAt(path string) (ExclusionState, error) {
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
		last, err := readHolderFile(HolderPath(path))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			last = Holder{}
		case err != nil:
			return ExclusionState{}, fmt.Errorf("egress: read who held %s last: %w", path, err)
		}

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
