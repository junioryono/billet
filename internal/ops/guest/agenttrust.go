package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// THE CHECKOUT'S FOLDER TRUST (#1520). Claude Code asks once per repository per home whether
// to trust the folder it starts in, and an unattended run's agent stops at that dialog with
// nobody to answer it. Its documented way to trust a folder by hand is
// `projects["<repository root>"].hasTrustDialogAccepted = true` in its .claude.json
// (code.claude.com/docs/en/permissions, "What runs before you trust a folder", read
// 2026-12-04). MEASURED on Claude Code 2.1.331, 2026-12-05, with a dummy key: the file is
// $CLAUDE_CONFIG_DIR/.claude.json, or $HOME/.claude.json with none set (the same entry
// elsewhere still shows the dialog); that one entry alone removes the dialog; an entry for a
// parent does not; and Claude Code keeps every key of the file it does not know.
//
// ITS OWN WRITES ARE COOPERATIVE, NEVER EXCLUSIVE (measured the same day): it takes
// .claude.json.lock by mkdir, setting the lock's time as it holds it, breaks one about 10 s
// old, tries for about 3 s, then writes whether or not it holds it; it re-reads the file before
// each write and renames a temp file over it. A trust takes the same lock and NEVER PUBLISHES
// WITHOUT IT: it holds the directory it made open, so its identity passes to no other, sets its
// time as it holds it, and publishes only while the lock is still its own and freshly set and
// the file is still the one it read, merging again into whatever replaced it. So two of
// billet's own starts (two workspaces of one owner at once) never lose each other's trust, and
// a write of Claude Code's made between the read and the publish is merged into, never
// overwritten. A Claude Code writing without the lock in the publish's own instant may still
// lose one, which the read-back sees only once it has, and the next start writes it again.
//
// WHAT IS AT A NAME IS JUDGED BY OPENING IT, never by a stat of the name alone: a home may be an
// NFS mount, whose client answers a stat from its cache but revalidates what it opens (its
// close-to-open consistency). CephFS's clients are coherent through the MDS's capabilities. An
// EFS home's attribute cache under this lock is not measured.

// The lock's bounds: a trust waits for the lock up to trustLockWait, twice trustLockStale, so a
// lock whose holder died within the wait's first trustLockStale is broken within it; it breaks a
// lock it has
// seen unchanged (the same directory, its time and its inode's change time not set again) for
// trustLockStale by its own clock, never by comparing its clock with the time a file server
// stamped; and it publishes only while it set its own lock's time less than trustLockStale less
// trustLockMargin ago.
const (
	trustLockStale  = 10 * time.Second
	trustLockWait   = 2 * trustLockStale
	trustLockMargin = 2 * time.Second
	trustLockPoll   = 100 * time.Millisecond
)

// trustMerges bounds how often a trust merges again into a file that changed under it.
const trustMerges = 3

// maxClaudeConfig bounds the .claude.json a trust reads and writes: it holds every project's
// history.
const maxClaudeConfig = 64 << 20

// trustBound bounds the account's trust command, from the start; trustSaidBound bounds what of
// its standard error is kept; trustLaunchReserve is what a start keeps of its time for its
// attempts, which a trust never spends: two launches and their watches, a begin and the resume a
// begin that ended at once falls back to, and the wait for the begin's end between them (a
// fallback that ends at once too has failed its start whatever its end's record says, which a cut
// wait only words otherwise, so its own wait is not kept for, and the trust keeps time enough to
// break a lock its holder died holding); and
// trustWithinMargin is what of the time its caller gives it a trust keeps for its read, its write
// and its release, never spent waiting for the lock, so it gives up in its own words, its lock let
// go, before it is killed.
const (
	trustBound         = 30 * time.Second
	trustSaidBound     = 4 << 10
	trustLaunchReserve = 2*agentWatch + agentEndWait + 5*time.Second
	trustWithinMargin  = 5 * time.Second
	// trustReadBound is what a start already within its reserve still gives its trust: time to
	// read, without the lock, whether the checkout is trusted already.
	trustReadBound = 2 * time.Second
)

// checkoutPathRe is a checkout's path as workspace.CheckoutDir makes one: /work/<owner>/<repo>,
// lower-cased. Nothing wider (a parent, /) is ever trusted.
var checkoutPathRe = regexp.MustCompile(`^/work/[a-z0-9._-]{1,100}/[a-z0-9._-]{1,100}$`)

// claudeConfigName is Claude Code's own state file in its configuration directory.
const claudeConfigName = ".claude.json"

var (
	// errTrustNotCheckout is a path that is not a workspace's checkout.
	errTrustNotCheckout = errors.New("a trust is recorded only for a workspace's checkout, /work/<owner>/<repo>")
	// errTrustUnreadable is a .claude.json billet cannot merge into without changing what it
	// holds: not one JSON object whose projects, and whose entry for the checkout, are objects,
	// each naming no member twice and none a rewrite would change (bytes that are not UTF-8, or
	// a surrogate escaped alone, each of which Go reads as U+FFFD). An empty file is not one. It
	// is never overwritten.
	errTrustUnreadable = errors.New("the home's .claude.json is not one JSON object billet can merge into without " +
		"changing it, so it is left as it is")
	// errTrustLockHeld is Claude Code's lock held by another past trustLockWait: could not tell
	// whether a write now would lose someone's.
	errTrustLockHeld = errors.New("the home's .claude.json lock was held by another for longer than a trust waits")
	// errTrustLockLost is a trust whose lock is no longer its own, or was not set again in time:
	// it publishes nothing.
	errTrustLockLost = errors.New("the home's .claude.json lock was no longer this trust's to publish under")
	// errTrustFileChanged is a file replaced since it was read, which is merged into again.
	errTrustFileChanged = errors.New("the home's .claude.json changed since it was read")
	// errTrustNoTime is an unattended attempt whose start has no time left for the trust and its
	// launch: it begins nothing.
	errTrustNoTime = errors.New("no time was left to record the checkout's trust and still start the agent")
)

// trustClock is what a trust's lock reads the time with and waits on: the one clock its tests
// steer for both.
type trustClock struct {
	now   func() time.Time
	sleep func(time.Duration)
}

// realTrustClock is the wall clock, which Go reads monotonically.
var realTrustClock = trustClock{now: time.Now, sleep: time.Sleep}

// trustOptions are a trust's clock (the zero value is the wall clock), how long it waits for
// the lock (zero is trustLockWait, and never longer), when its caller's time for waiting ends (zero
// is no such end), and, for its tests alone, the most of a file it reads (zero is maxClaudeConfig),
// what runs between a merge and its publish's checks, what runs between those checks and the
// publish, and the directory's sync a publish ends with (nil is durablefile's own).
type trustOptions struct {
	clock         trustClock
	lockWait      time.Duration
	lockBy        time.Time
	maxSize       int
	beforePublish func(try int)
	afterChecks   func(try int)
	syncDir       func(dir string) error
}

// trustCheckout records Claude Code's trust of exactly checkout in dir/.claude.json, merged
// into what the file holds, under Claude Code's own lock, and answers whether it wrote. A file
// that is absent becomes one holding the trust alone; one that cannot be read, or that billet
// cannot merge into without changing it, is never written. One another trusted meanwhile, as
// it gave up, is trusted, and answers no error.
func trustCheckout(dir, checkout string, o trustOptions) (bool, error) {
	if filepath.Clean(checkout) != checkout || !checkoutPathRe.MatchString(checkout) {
		return false, errTrustNotCheckout
	}

	if o.clock.now == nil || o.clock.sleep == nil {
		o.clock = realTrustClock
	}

	if o.lockWait <= 0 || o.lockWait > trustLockWait {
		o.lockWait = trustLockWait
	}

	if o.maxSize <= 0 {
		o.maxSize = maxClaudeConfig
	}

	path := filepath.Join(dir, claudeConfigName)

	// A CHECKOUT TRUSTED ALREADY ASKS FOR NO LOCK, NOR ANY TIME: the file is read whole as Claude
	// Code renames it into place, so a read without the lock says whether there is anything to
	// write, and every start of every workspace of an owner that finds its trust there leaves the
	// shared lock alone.
	if raw, read, err := readClaudeConfig(path, o.maxSize); err == nil {
		if trusted, err := trusts(raw, read != nil, checkout); err == nil && trusted {
			return false, nil
		}
	}

	// THE WAIT IS WHAT IS LEFT OF ITS CALLER'S TIME, counted from when the caller gave it, and none
	// left is could-not-tell.
	wait := o.lockWait
	if !o.lockBy.IsZero() {
		wait = min(wait, o.lockBy.Sub(o.clock.now()))
	}

	if wait <= 0 {
		return false, trustedBy(path, checkout, errTrustNoTime, o.maxSize)
	}

	lock, err := takeClaudeLock(filepath.Join(dir, claudeConfigName+".lock"), o.clock, wait)
	if err != nil {
		return false, trustedBy(path, checkout, err, o.maxSize)
	}
	defer lock.release()

	for try := 0; ; try++ {
		raw, read, err := readClaudeConfig(path, o.maxSize)
		if err != nil {
			return false, err
		}

		// TRUSTED MEANWHILE, read as the first read reads, though a merge could not keep it whole.
		if trusted, err := trusts(raw, read != nil, checkout); err == nil && trusted {
			return false, nil
		}

		merged, changed, err := withTrust(raw, read != nil, checkout)
		if err != nil || !changed {
			return false, err
		}

		// NEVER ONE THIS READS BACK REFUSED: a file grown past the bound by the trust is left as
		// it was.
		if len(merged) > o.maxSize {
			return false, fmt.Errorf("the home's %s would grow past %d bytes, so it is left as it is",
				claudeConfigName, o.maxSize)
		}

		if o.beforePublish != nil {
			o.beforePublish(try)
		}

		// NOT PAST ITS CALLER'S TIME, less half the margin kept for the write and the release, so it
		// gives up in its own words, its lock let go, before it is killed.
		if !o.lockBy.IsZero() && o.clock.now().After(o.lockBy.Add(trustWithinMargin/2)) {
			return false, trustedBy(path, checkout, errTrustNoTime, o.maxSize)
		}

		// ITS LOCK SET AGAIN BEFORE THE STAGED WRITE, so the read and the merge are not counted
		// against the publish.
		if !lock.held() {
			return false, trustedBy(path, checkout, errTrustLockLost, o.maxSize)
		}

		pub := publisher(lock, path, read, o.syncDir, o.lockBy)
		if o.afterChecks != nil {
			pub.afterChecks = func() { o.afterChecks(try) }
		}

		_, ierr := pub.install(read != nil)(dir, claudeConfigName, modeOf(read), func(w io.Writer) error {
			_, err := w.Write(merged)

			return err
		})

		// A FILE THAT CHANGED SINCE IT WAS READ, OR APPEARED WHERE NONE WAS, IS MERGED INTO AGAIN,
		// under the same lock.
		if errors.Is(ierr, errTrustFileChanged) || (read == nil && errors.Is(ierr, iofs.ErrExist)) {
			if try+1 < trustMerges {
				continue
			}

			return false, trustedBy(path, checkout, fmt.Errorf("the home's %s changed under the trust %d times: %w",
				claudeConfigName, trustMerges, errTrustFileChanged), o.maxSize)
		}

		// NOTHING PUBLISHED: what the file holds now is another's, never this trust's write.
		if ierr != nil && !*pub.attempted {
			return false, trustedBy(path, checkout, ierr, o.maxSize)
		}

		return readBack(path, checkout, ierr, o.maxSize)
	}
}

// trustedBy is what a trust that published nothing answers: no error when the file holds the
// trust by now, another's write, else why it published nothing.
func trustedBy(path, checkout string, why error, maxSize int) error {
	if raw, read, err := readClaudeConfig(path, maxSize); err == nil {
		if trusted, err := trusts(raw, read != nil, checkout); err == nil && trusted {
			return nil
		}
	}

	return why
}

// readBack is a publish's verdict, read back under the lock: written when the file holds the
// trust, even if the publish said it failed after its rename (the directory's sync); said
// otherwise.
func readBack(path, checkout string, published error, maxSize int) (bool, error) {
	again, read, err := readClaudeConfig(path, maxSize)

	switch {
	case err != nil:
		return false, errors.Join(published, err)
	case read == nil:
		return false, errors.Join(published, fmt.Errorf("the home's %s was absent when read back",
			claudeConfigName))
	}

	if trusted, err := trusts(again, true, checkout); err != nil || !trusted {
		return false, errors.Join(published, err, fmt.Errorf("the trust was not in the home's %s when read back",
			claudeConfigName))
	}

	return true, nil
}

// trusts says raw (nil for an absent file) already trusts checkout, encoding nothing. It reads as
// Claude Code reads the one path it looks up, and refuses only what makes that path ambiguous: a
// member of it named twice, or an object on it that is not one. A name elsewhere in the file that a
// merge could not keep whole (another project's, U+FFFD in it) decides nothing here: a file that
// trusts the checkout needs no merge.
func trusts(raw []byte, present bool, checkout string) (bool, error) {
	if !present {
		return false, nil
	}

	projects, ok, err := memberOf(raw, "projects")
	if err != nil || !ok {
		return false, err
	}

	entry, ok, err := memberOf(projects, checkout)
	if err != nil || !ok {
		return false, err
	}

	accepted, ok, err := memberOf(entry, "hasTrustDialogAccepted")

	return ok && string(accepted) == "true", err
}

// memberOf is name's value in raw, which must be one JSON object, and whether it names it: refused
// as errTrustUnreadable when raw is not one object or names name twice. Every other member is read
// whole and passed over, whatever its name.
func memberOf(raw []byte, name string) (json.RawMessage, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return nil, false, errTrustUnreadable
	}

	var (
		value json.RawMessage
		found bool
	)

	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false, errTrustUnreadable
		}

		k, ok := key.(string)
		if !ok {
			return nil, false, errTrustUnreadable
		}

		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false, errTrustUnreadable
		}

		if k != name {
			continue
		}

		if found {
			return nil, false, errTrustUnreadable
		}

		value, found = v, true
	}

	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, false, errTrustUnreadable
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false, errTrustUnreadable
	}

	return value, found, nil
}

// modeOf is the mode a rewrite keeps: the file's own, or 0600 for a new one.
func modeOf(read iofs.FileInfo) iofs.FileMode {
	if read == nil {
		return 0o600
	}

	return read.Mode().Perm()
}

// trustPublisher publishes a merged file only while its trust's lock is its own and the file is
// still the one it read, and says whether it came to publish at all.
type trustPublisher struct {
	lock        *claudeLock
	path        string
	read        iofs.FileInfo
	attempted   *bool
	syncDir     func(dir string) error
	by          time.Time
	afterChecks func()
}

func publisher(lock *claudeLock, path string, read iofs.FileInfo, syncDir func(string) error,
	by time.Time,
) trustPublisher {
	return trustPublisher{lock: lock, path: path, read: read, attempted: new(bool), syncDir: syncDir, by: by}
}

// install is durablefile's install, its publish (the rename over a file that was read, or the
// link of a new one, which never replaces one that appeared) held to the trust's checks.
func (p trustPublisher) install(present bool) func(dir, name string, mode iofs.FileMode,
	write func(io.Writer) error,
) (string, error) {
	installer := durablefile.Installer{Rename: p.checked(os.Rename), Link: p.checked(os.Link), SyncDir: p.syncDir}
	if present {
		return installer.Install
	}

	return installer.InstallNew
}

// checked is op, done only within its caller's time (less half the margin), once the lock is
// proved still the trust's and the file still the one it read, and the lock still freshly set once
// both are proved, since a check on a network filesystem can itself stall. An op that succeeded is
// the one publish attempted: one that failed published nothing of this trust's.
func (p trustPublisher) checked(op func(from, to string) error) func(from, to string) error {
	return func(from, to string) error {
		if !p.by.IsZero() && p.lock.clock.now().After(p.by.Add(trustWithinMargin/2)) {
			return errTrustNoTime
		}

		if !p.lock.held() {
			return errTrustLockLost
		}

		if !unchanged(p.path, p.read) {
			return errTrustFileChanged
		}

		if p.afterChecks != nil {
			p.afterChecks()
		}

		if !p.lock.fresh() {
			return errTrustLockLost
		}

		if err := op(from, to); err != nil {
			return err
		}

		*p.attempted = true

		return nil
	}
}

// unchanged says the file at path is still the one read (by identity, size, time and its inode's
// change time, judged on a fresh open), or still absent where none was read.
func unchanged(path string, read iofs.FileInfo) bool {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	if read == nil {
		if err == nil {
			_ = f.Close()
		}

		return errors.Is(err, iofs.ErrNotExist)
	}

	if err != nil {
		return false
	}
	defer f.Close()

	now, err := f.Stat()

	return err == nil && sameStamp(now, read)
}

// sameStamp says a and b are one inode that has not changed between them: its identity, size,
// time and change time.
func sameStamp(a, b iofs.FileInfo) bool {
	ac, aok := changedAt(a)
	bc, bok := changedAt(b)

	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && aok == bok && ac == bc
}

// claudeLock is Claude Code's lock on its .claude.json as a trust holds it: the directory it
// made, held open so the name's identity can be compared with it however long the hold, and
// when its time was last set.
type claudeLock struct {
	path  string
	dir   *os.File
	clock trustClock
	set   time.Time
}

// takeClaudeLock takes Claude Code's own lock on its .claude.json as 2.1.331 takes it, a
// directory made by mkdir, waiting at most trustLockWait and breaking one it has seen unchanged
// for trustLockStale. A lock held past the wait is errTrustLockHeld; one whose directory cannot
// be told for the one made is refused, and nothing is removed; anything else that stops the
// mkdir is said.
func takeClaudeLock(path string, clock trustClock, wait time.Duration) (*claudeLock, error) {
	deadline := clock.now().Add(wait)

	var (
		// seen is another's lock as last seen, and seenSince when it was first seen so, taken
		// after that look: the span it is proved unchanged over ends before the latest look.
		seen      iofs.FileInfo
		seenSince time.Time
	)

	for {
		// THE HOLD IS TIMED FROM BEFORE THE MKDIR, so a pause after it is counted.
		asked := clock.now()

		err := os.Mkdir(path, 0o700)
		if err == nil {
			return heldLock(path, clock, asked)
		}

		if !errors.Is(err, iofs.ErrExist) {
			return nil, fmt.Errorf("take the home's %s lock: %w", claudeConfigName, err)
		}

		if !clock.now().Before(deadline) {
			return nil, errTrustLockHeld
		}

		// A LOCK LEFT BY A HOLDER THAT DIED (a VM stopped by SIGKILL while its agent wrote) is
		// broken once this trust has seen it unchanged for trustLockStale, counted only between
		// the end of the first look and the start of the latest, so a look that stalled proves
		// nothing; the latest look breaks it only if it did not itself stall, since another may
		// have broken and taken it meanwhile; anything at the name that is not a directory is never
		// removed, and a break that failed waits like any held lock.
		before := clock.now()
		st, err := openedDir(path)
		after := clock.now()

		switch {
		case err != nil:
			seen = nil
		case seen == nil || !sameStamp(seen, st):
			seen, seenSince = st, after
		case before.Sub(seenSince) >= trustLockStale && after.Sub(before) < trustLockMargin &&
			syscall.Rmdir(path) == nil:
			seen = nil

			continue
		}

		clock.sleep(trustLockPoll)
	}
}

// openedDir is the directory at path as a fresh open of it, following no link, says it is.
func openedDir(path string) (iofs.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return f.Stat()
}

// heldLock is the lock at path a mkdir just made, opened without following a link and proved
// the directory at the name, or refused with nothing removed.
func heldLock(path string, clock trustClock, asked time.Time) (*claudeLock, error) {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open the home's %s lock it took: %w", claudeConfigName, err)
	}

	held, herr := dir.Stat()
	now, nerr := openedDir(path)

	if err := errors.Join(herr, nerr); err != nil || !held.IsDir() || !os.SameFile(held, now) {
		_ = dir.Close()

		return nil, fmt.Errorf("the home's %s lock it took could not be told for the one it made: %w",
			claudeConfigName, errors.Join(err, errTrustLockLost))
	}

	return &claudeLock{path: path, dir: dir, clock: clock, set: asked}, nil
}

// held says the lock is still this trust's, and sets its time again: its own directory at the
// name, before and after the set, and the set and that last look both done less than
// trustLockStale less trustLockMargin after the last set, since until a set lands the lock others
// see bears the last time, and a look that stalled says nothing of the time it took.
func (l *claudeLock) held() bool {
	if !l.ours() || !l.fresh() {
		return false
	}

	at := l.clock.now()

	if !l.setTime(at) || !l.ours() || !l.fresh() {
		return false
	}

	l.set = at

	return true
}

// fresh says the lock's time was last set less than trustLockStale less trustLockMargin ago, so no
// other has judged it stale.
func (l *claudeLock) fresh() bool {
	return l.clock.now().Sub(l.set) < trustLockStale-trustLockMargin
}

// setTime sets the held directory's time to at, through its own descriptor. It says nothing of
// whether that directory is still at the name: a set through a descriptor of a directory another
// removed succeeds on a local filesystem and on CephFS, so ours is asked after it.
func (l *claudeLock) setTime(at time.Time) bool {
	tv := syscall.NsecToTimeval(at.UnixNano())

	return syscall.Futimes(int(l.dir.Fd()), []syscall.Timeval{tv, tv}) == nil
}

// ours says the directory at the lock's name, freshly opened, is the one this trust made, which
// its open descriptor keeps from passing to any other.
func (l *claudeLock) ours() bool {
	held, herr := l.dir.Stat()
	now, nerr := openedDir(l.path)

	return herr == nil && nerr == nil && os.SameFile(held, now)
}

// release lets the lock go: its directory is removed only while it is still held, as held judges
// it, set again and still its own after the set, so a lock another may have judged stale, and
// taken, is never removed.
func (l *claudeLock) release() {
	defer l.dir.Close()

	if !l.held() {
		return
	}

	//nolint:errcheck // a lock that would not go is left to go stale, and is broken then as a holder's that
	// died is.
	syscall.Rmdir(l.path)
}

// readClaudeConfig is the file at path and what it was when read, nil for a file that is not
// there, refused past maxSize bytes. A link, or anything but a regular file, is refused.
func readClaudeConfig(path string, maxSize int) ([]byte, iofs.FileInfo, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}
	defer f.Close()

	// WHAT WAS READ IS STAMPED BY THE DESCRIPTOR THAT READ IT, after its open.
	st, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}

	raw, err := io.ReadAll(io.LimitReader(f, int64(maxSize)+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}

	if len(raw) > maxSize {
		return nil, nil, fmt.Errorf("the home's %s is larger than %d bytes", claudeConfigName, maxSize)
	}

	return raw, st, nil
}

// withTrust is raw with projects[checkout].hasTrustDialogAccepted true and every other member
// as it was, and whether that changed anything. A file that was present must be one JSON object
// whose projects, and whose entry for checkout, are objects where present, each object naming
// no member twice and none Go would read as other than it is written; one that was absent
// becomes an object holding the trust alone. Written compact, so it never outgrows what was read
// but for the one entry.
func withTrust(raw []byte, present bool, checkout string) ([]byte, bool, error) {
	top := map[string]json.RawMessage{}

	if present {
		var err error
		if top, err = objectOf(raw); err != nil {
			return nil, false, err
		}
	}

	projects := map[string]json.RawMessage{}
	if p, ok := top["projects"]; ok {
		var err error
		if projects, err = objectOf(p); err != nil {
			return nil, false, err
		}
	}

	entry := map[string]json.RawMessage{}
	if e, ok := projects[checkout]; ok {
		var err error
		if entry, err = objectOf(e); err != nil {
			return nil, false, err
		}
	}

	if string(entry["hasTrustDialogAccepted"]) == "true" {
		return raw, false, nil
	}

	entry["hasTrustDialogAccepted"] = json.RawMessage("true")

	var err error
	if projects[checkout], err = encodeNoEscape(entry); err != nil {
		return nil, false, err
	}

	if top["projects"], err = encodeNoEscape(projects); err != nil {
		return nil, false, err
	}

	out, err := encodeNoEscape(top)

	return append(out, '\n'), true, err
}

// objectOf is raw as one JSON object, each member's value as its bytes, refused as
// errTrustUnreadable when it is anything else: another type, a second value after it, a member
// named twice, or a name Go reads as other than it is written (a lone surrogate or bytes that
// are not UTF-8, which it reads as U+FFFD, and which a rewrite would change or collapse); a
// U+FFFD written as one is kept.
func objectOf(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return nil, errTrustUnreadable
	}

	members := map[string]json.RawMessage{}

	for dec.More() {
		from := dec.InputOffset()

		key, err := dec.Token()
		if err != nil {
			return nil, errTrustUnreadable
		}

		name, ok := key.(string)
		if _, twice := members[name]; !ok || twice || !readsAsWritten(raw[from:dec.InputOffset()]) {
			return nil, errTrustUnreadable
		}

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errTrustUnreadable
		}

		members[name] = value
	}

	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, errTrustUnreadable
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errTrustUnreadable
	}

	return members, nil
}

// readsAsWritten says the name whose literal ends lit (the bytes the decoder read for it, from the
// end of what came before) is read as it is written: UTF-8, with every escaped surrogate one half
// of a pair.
func readsAsWritten(lit []byte) bool {
	start, end := bytes.IndexByte(lit, '"'), bytes.LastIndexByte(lit, '"')
	if start < 0 || end <= start {
		return false
	}

	s := lit[start+1 : end]
	if !utf8.Valid(s) {
		return false
	}

	for i := 0; i < len(s); {
		switch {
		case s[i] != '\\':
			i++

			continue
		case i+1 < len(s) && s[i+1] != 'u':
			i += 2

			continue
		}

		r, ok := escapedRune(s, i)
		if !ok {
			return false
		}

		i += 6

		if r < 0xd800 || r > 0xdfff {
			continue
		}

		if low, ok := escapedRune(s, i); r > 0xdbff || !ok || low < 0xdc00 || low > 0xdfff {
			return false
		}

		i += 6
	}

	return true
}

// escapedRune is the \uXXXX escape at s[i:], and whether one is there.
func escapedRune(s []byte, i int) (rune, bool) {
	if i+6 > len(s) || s[i] != '\\' || s[i+1] != 'u' {
		return 0, false
	}

	v, err := strconv.ParseUint(string(s[i+2:i+6]), 16, 16)

	return rune(v), err == nil
}

// encodeNoEscape is v as compact JSON with no HTML escaping, so each member keeps its
// characters.
func encodeNoEscape(v any) (json.RawMessage, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return nil, err
	}

	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// agentTrust is `billet guest agent trust`, which the agent's start runs as the workspace's
// account before its first attempt: never root, so nothing of root's is written into the owner's
// home, and nothing in it is followed by root.
func agentTrust(env cli.Env, args []string) error {
	// ITS CALLER'S TIME IS COUNTED FROM HERE, before anything it does.
	started := time.Now()

	fs := cli.NewFlagSet("billet guest agent trust", env.Stdout)

	dir := fs.String("config", filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir),
		"Claude Code's configuration directory: the owner's home's, or the account's own home without one")
	checkout := fs.String("checkout", "", "the workspace's checkout, the one folder trusted (required)")
	within := fs.Duration("within", 0, "how long its caller gives it, which its lock's wait leaves room in; as long "+
		"as it waits when not given")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// A TIME GIVEN IS ONE, its zero among them: only a time not given at all is as long as it waits.
	given := false

	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "within" })

	switch {
	case os.Geteuid() == 0:
		return errors.New("billet guest agent trust runs as the workspace's account, never root")
	case !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir:
		return errors.New("--config is Claude Code's configuration directory, by its absolute, clean path")
	case *within < 0:
		return fmt.Errorf("--within is a time left, and %s is none", *within)
	}

	// A TIME TOO SHORT FOR THE LOCK STILL READS: a checkout trusted already needs none of it.
	o := trustOptions{clock: realTrustClock}
	if given {
		o.lockBy = started.Add(*within - trustWithinMargin)
	}

	wrote, err := trustCheckout(*dir, *checkout, o)
	if err != nil {
		return fmt.Errorf("billet guest agent trust: %w", err)
	}

	if wrote {
		_, _ = fmt.Fprintf(env.Stdout, "recorded Claude Code's trust of %s in %s\n", *checkout, *dir)
	}

	return nil
}

// unattended says the start is a scheduled run's (#1321), its begin or a resume its guest's
// supervisor or a settle asked: nobody is at its terminal to answer a dialog. scheduled is
// taken from the start's request before a restart drops its prompt. An owner's own start
// (#1462) is attended, whatever its workspace's request: its owner asked it, and may answer.
func (c agentStartConfig) unattended() bool {
	return !c.owner && (c.scheduled || c.prompt != "" || c.permissionMode != "")
}

// trustConfigDir is where the agent's Claude Code keeps its .claude.json: the owner's home's
// claude/ where one is mounted (its CLAUDE_CONFIG_DIR), else the account's own home, where
// Claude Code keeps it with no CLAUDE_CONFIG_DIR set (measured 2026-12-05, 2.1.331).
func trustConfigDir(c agentStartConfig, account agentUser) string {
	if c.home {
		return filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir)
	}

	return filepath.Clean(account.home)
}

// trustBefore is what a start does about the checkout's trust before its attempts begin: it
// records it through trust, never spending on it the time the start's attempts need
// (trustLaunchReserve), and a start already within that reserve still asks, for trustReadBound
// and never past its own deadline, whether the checkout is trusted already, which needs no lock.
// An unattended start that could not record it answers an error and starts no agent; an attended
// one says why and goes on, its owner there to answer.
func trustBefore(ctx context.Context, c agentStartConfig, account agentUser, warn io.Writer,
	trust func(context.Context, agentStartConfig, agentUser) error,
) error {
	if deadline, ok := ctx.Deadline(); ok {
		until := deadline.Add(-trustLaunchReserve)

		// WITHIN IT, A READ'S TIME, which never runs past the start's own deadline: a context's
		// deadline is never later than its parent's.
		if now := time.Now(); !now.Before(until) {
			until = now.Add(trustReadBound)
		}

		var cancel context.CancelFunc

		ctx, cancel = context.WithDeadline(ctx, until)
		defer cancel()
	}

	err := trust(ctx, c, account)

	switch {
	case err == nil:
		return nil
	case c.unattended():
		return err
	}

	_, _ = fmt.Fprintf(warn, "%v; the agent may ask its owner to trust the checkout\n", err)

	return nil
}

// trustCommand is the start's run of `billet guest agent trust` as the account, from an
// environment of its own, in the root directory, told the time its context leaves it.
func trustCommand(ctx context.Context, c agentStartConfig, account agentUser) *exec.Cmd {
	args := []string{"guest", "agent", "trust", "--config", trustConfigDir(c, account), "--checkout", c.checkout}
	if deadline, ok := ctx.Deadline(); ok {
		// NEVER LONGER THAN IT HAS, and never under a millisecond, which a duration's text would
		// spell 0s.
		args = append(args, "--within", max(time.Until(deadline).Truncate(time.Millisecond), time.Millisecond).String())
	}

	//nolint:gosec // G204: this binary, its own subcommand, and the checkout check() held to its rule.
	cmd := exec.CommandContext(ctx, c.billet, args...)
	cmd.Dir = "/"
	cmd.Env = []string{agentPath, "HOME=" + account.home, "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}
	// ITS STREAMS ARE LET GO SOON AFTER IT IS KILLED, so a child that kept them open holds the
	// start no longer.
	cmd.WaitDelay = time.Second

	return cmd
}

// trustAsAccount runs trustCommand within trustBound: the account's own trust.
func trustAsAccount(ctx context.Context, c agentStartConfig, account agentUser) error {
	return trustWith(ctx, c, account, trustCommand)
}

// trustWith runs the command build makes within trustBound and answers what it said when it
// failed, its own words, bounded.
func trustWith(ctx context.Context, c agentStartConfig, account agentUser,
	build func(context.Context, agentStartConfig, agentUser) *exec.Cmd,
) error {
	ctx, cancel := context.WithTimeout(ctx, trustBound)
	defer cancel()

	said := &cappedBuffer{limit: trustSaidBound}

	cmd := build(ctx, c, account)
	cmd.Stderr = said

	err := cmd.Run()
	if err == nil {
		return nil
	}

	if words := strings.TrimSpace(said.String()); words != "" {
		return fmt.Errorf("record the checkout's trust: %w: %s", err, boundedText(words, 400))
	}

	return fmt.Errorf("record the checkout's trust: %w", err)
}

// cappedBuffer keeps at most limit bytes of what is written to it, taking the rest unkept. Its
// buffer is a field, never embedded, so no method of the buffer's writes past the cap.
type cappedBuffer struct {
	kept  bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.kept.Len(); room > 0 {
		b.kept.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

// String is what was kept.
func (b *cappedBuffer) String() string { return b.kept.String() }
