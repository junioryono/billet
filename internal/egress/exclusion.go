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

// take holds the exclusion for this process, writing stateDir as its holder's. It
// answers ErrExclusionHeld naming the holder when another holds it, and any failure to
// place or read the lock as itself: could-not-tell is never taken for free.
func (e *exclusion) take(stateDir string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.held != nil {
		return nil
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

		holder, readErr := readHolder(f)

		_ = f.Close()

		if readErr != nil {
			return fmt.Errorf("%w (%s, whose holder could not be read: %w)", ErrExclusionHeld, path, readErr)
		}

		return fmt.Errorf("%w: %s, through %s", ErrExclusionHeld, holder, path)
	}

	// THE HOLDER'S OWN RECORD, written only once the lock is held, so what a refused
	// process reads is the holder's.
	record := fmt.Sprintf("pid=%d state_dir=%s\n", os.Getpid(), strconv.Quote(stateDir))

	if err := f.Truncate(0); err != nil {
		return errors.Join(fmt.Errorf("egress: write the holder of %s: %w", path, err), f.Close())
	}

	if _, err := f.WriteAt([]byte(record), 0); err != nil {
		return errors.Join(fmt.Errorf("egress: write the holder of %s: %w", path, err), f.Close())
	}

	e.held = f

	return nil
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

// readHolder reads the holder's record through f.
func readHolder(f *os.File) (Holder, error) {
	raw, err := io.ReadAll(io.NewSectionReader(f, 0, maxHolderRecord+1))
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

	return Holder{PID: pid, StateDir: dir}, nil
}

// ExclusionState is what a look at a namespace's exclusion found, changing nothing.
type ExclusionState struct {
	// Held says a process holds it; Holder is who its record names, read only then.
	Held   bool
	Holder Holder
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

// lookAt is LookAtExclusion for the lock at path.
func lookAt(path string) (ExclusionState, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return ExclusionState{}, nil
	}

	if err != nil {
		return ExclusionState{}, fmt.Errorf("egress: open %s: %w", path, err)
	}
	defer f.Close()

	held, err := lockedByAnyone(f)
	if err != nil || !held {
		return ExclusionState{}, err
	}

	holder, err := readHolder(f)
	if err != nil {
		return ExclusionState{Held: true}, fmt.Errorf("egress: %s is held, and its holder could not be read: %w", path,
			err)
	}

	return ExclusionState{Held: true, Holder: holder}, nil
}
