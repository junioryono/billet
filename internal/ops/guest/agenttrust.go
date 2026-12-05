package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// The lock's bounds: a trust waits for the lock up to trustLockWait, past trustLockStale, so a
// lock its holder died holding is broken within it; it breaks a lock it has seen unchanged
// (the same directory, its time not set again) for trustLockStale by its own clock, never by
// comparing its clock with the time a file server stamped; and it publishes only while it set
// its own lock's time less than trustLockStale less trustLockMargin ago.
const (
	trustLockWait   = 12 * time.Second
	trustLockStale  = 10 * time.Second
	trustLockMargin = 2 * time.Second
	trustLockPoll   = 100 * time.Millisecond
)

// trustMerges bounds how often a trust merges again into a file that changed under it.
const trustMerges = 3

// maxClaudeConfig bounds the .claude.json a trust reads and writes: it holds every project's
// history.
const maxClaudeConfig = 64 << 20

// trustBound bounds the account's trust command, from the start; trustSaidBound bounds what of
// its standard error is kept; and trustLaunchReserve is what an attended attempt keeps of its
// start's time for its launch and its watch, which a trust never spends.
const (
	trustBound         = 30 * time.Second
	trustSaidBound     = 4 << 10
	trustLaunchReserve = agentWatch + 10*time.Second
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
	// each naming no member twice and none it could not read whole (a lone surrogate, bytes
	// that are not UTF-8, or a U+FFFD, which is refused too since it cannot be told from them).
	// An empty file is not one. It is never overwritten.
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
)

// trustClock is what a trust's lock reads the time with and waits on: the one clock its tests
// steer for both.
type trustClock struct {
	now   func() time.Time
	sleep func(time.Duration)
}

// realTrustClock is the wall clock, which Go reads monotonically.
var realTrustClock = trustClock{now: time.Now, sleep: time.Sleep}

// trustOptions are a trust's clock and, for its tests alone, what runs between a merge and its
// publish.
type trustOptions struct {
	clock         trustClock
	beforePublish func(try int)
}

// trustCheckout records Claude Code's trust of exactly checkout in dir/.claude.json, merged
// into what the file holds, under Claude Code's own lock, and answers whether it wrote. A file
// that is absent becomes one holding the trust alone; one that cannot be read, or that billet
// cannot merge into without changing it, is never written.
func trustCheckout(dir, checkout string, o trustOptions) (bool, error) {
	if filepath.Clean(checkout) != checkout || !checkoutPathRe.MatchString(checkout) {
		return false, errTrustNotCheckout
	}

	lock, err := takeClaudeLock(filepath.Join(dir, claudeConfigName+".lock"), o.clock)
	if err != nil {
		return false, err
	}
	defer lock.release()

	path := filepath.Join(dir, claudeConfigName)

	for try := 0; ; try++ {
		raw, read, err := readClaudeConfig(path)
		if err != nil {
			return false, err
		}

		merged, changed, err := withTrust(raw, read != nil, checkout)
		if err != nil || !changed {
			return false, err
		}

		// NEVER ONE THIS READS BACK REFUSED: a file grown past the bound by the trust is left as
		// it was.
		if len(merged) > maxClaudeConfig {
			return false, fmt.Errorf("the home's %s would grow past %d bytes, so it is left as it is",
				claudeConfigName, maxClaudeConfig)
		}

		if o.beforePublish != nil {
			o.beforePublish(try)
		}

		_, ierr := publisher(lock, path, read).install(read != nil)(dir, claudeConfigName, modeOf(read),
			func(w io.Writer) error {
				_, err := w.Write(merged)

				return err
			})

		// A FILE THAT CHANGED SINCE IT WAS READ, OR APPEARED WHERE NONE WAS, IS MERGED INTO AGAIN,
		// under the same lock.
		if errors.Is(ierr, errTrustFileChanged) || (read == nil && errors.Is(ierr, iofs.ErrExist)) {
			if try+1 < trustMerges {
				continue
			}

			return false, fmt.Errorf("the home's %s changed under the trust %d times: %w", claudeConfigName,
				trustMerges, ierr)
		}

		return readBack(path, checkout, ierr)
	}
}

// readBack is a publish's verdict, read back under the lock: written when the file holds the
// trust, even if the publish said it failed after its rename (the directory's sync); said
// otherwise.
func readBack(path, checkout string, published error) (bool, error) {
	again, read, err := readClaudeConfig(path)

	switch {
	case err != nil:
		return false, errors.Join(published, err)
	case read == nil:
		return false, errors.Join(published, fmt.Errorf("the home's %s was absent when read back",
			claudeConfigName))
	}

	if _, missing, err := withTrust(again, true, checkout); err != nil || missing {
		return false, errors.Join(published, err, fmt.Errorf("the trust was not in the home's %s when read back",
			claudeConfigName))
	}

	return true, nil
}

// modeOf is the mode a rewrite keeps: the file's own, or 0600 for a new one.
func modeOf(read iofs.FileInfo) iofs.FileMode {
	if read == nil {
		return 0o600
	}

	return read.Mode().Perm()
}

// trustPublisher publishes a merged file only while its trust's lock is its own and the file is
// still the one it read.
type trustPublisher struct {
	lock *claudeLock
	path string
	read iofs.FileInfo
}

func publisher(lock *claudeLock, path string, read iofs.FileInfo) trustPublisher {
	return trustPublisher{lock: lock, path: path, read: read}
}

// install is durablefile's install, its publish (the rename over a file that was read, or the
// link of a new one, which never replaces one that appeared) held to the trust's checks.
func (p trustPublisher) install(present bool) func(dir, name string, mode iofs.FileMode,
	write func(io.Writer) error,
) (string, error) {
	installer := durablefile.Installer{Rename: p.checked(os.Rename), Link: p.checked(os.Link)}
	if present {
		return installer.Install
	}

	return installer.InstallNew
}

// checked is op, done only once the lock is proved still the trust's and the file still the one
// it read.
func (p trustPublisher) checked(op func(from, to string) error) func(from, to string) error {
	return func(from, to string) error {
		if !p.lock.held() {
			return errTrustLockLost
		}

		if !unchanged(p.path, p.read) {
			return errTrustFileChanged
		}

		return op(from, to)
	}
}

// unchanged says the file at path is still the one read (by identity, size and time), or still
// absent where none was read.
func unchanged(path string, read iofs.FileInfo) bool {
	now, err := os.Lstat(path)

	if read == nil {
		return errors.Is(err, iofs.ErrNotExist)
	}

	return err == nil && os.SameFile(now, read) && now.Size() == read.Size() && now.ModTime().Equal(read.ModTime())
}

// claudeLock is Claude Code's lock on its .claude.json as a trust holds it: the directory it
// made, held open so the name's identity can be compared with it however long the hold, and
// when its time was last set.
type claudeLock struct {
	path  string
	dir   *os.File
	clock trustClock
	fresh time.Time
}

// takeClaudeLock takes Claude Code's own lock on its .claude.json as 2.1.331 takes it, a
// directory made by mkdir, waiting at most trustLockWait and breaking one it has seen unchanged
// for trustLockStale. A lock held past the wait is errTrustLockHeld; one whose directory cannot
// be told for the one made is refused, and nothing is removed; anything else that stops the
// mkdir is said.
func takeClaudeLock(path string, clock trustClock) (*claudeLock, error) {
	deadline := clock.now().Add(trustLockWait)

	var (
		// seen is another's lock as last seen, and since when it has not changed.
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
		// broken once this trust has seen it unchanged for trustLockStale, and taken at once;
		// anything at the name that is not a directory is never removed, and a break that
		// failed waits like any held lock.
		st, err := os.Lstat(path)

		switch {
		case err != nil || !st.IsDir():
			seen = nil
		case seen == nil || !os.SameFile(seen, st) || !seen.ModTime().Equal(st.ModTime()):
			seen, seenSince = st, clock.now()
		case clock.now().Sub(seenSince) >= trustLockStale && syscall.Rmdir(path) == nil:
			seen = nil

			continue
		}

		clock.sleep(trustLockPoll)
	}
}

// heldLock is the lock at path a mkdir just made, opened without following a link and proved
// the directory at the name, or refused with nothing removed.
func heldLock(path string, clock trustClock, asked time.Time) (*claudeLock, error) {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open the home's %s lock it took: %w", claudeConfigName, err)
	}

	held, herr := dir.Stat()
	now, nerr := os.Lstat(path)

	if herr != nil || nerr != nil || !held.IsDir() || !os.SameFile(held, now) {
		_ = dir.Close()

		return nil, fmt.Errorf("the home's %s lock it took could not be told for the one it made: %w",
			claudeConfigName, errors.Join(herr, nerr))
	}

	return &claudeLock{path: path, dir: dir, clock: clock, fresh: asked}, nil
}

// held sets the lock's time again and says it is still this trust's: its own directory at the
// name, its time set less than trustLockStale less trustLockMargin ago, so no other has judged it
// stale.
func (l *claudeLock) held() bool {
	if l.clock.now().Sub(l.fresh) >= trustLockStale-trustLockMargin || !l.ours() {
		return false
	}

	at := l.clock.now()
	tv := syscall.NsecToTimeval(at.UnixNano())

	if err := syscall.Futimes(int(l.dir.Fd()), []syscall.Timeval{tv, tv}); err != nil {
		return false
	}

	l.fresh = at

	return true
}

// ours says the directory at the lock's name is the one this trust made, which its open
// descriptor keeps from passing to any other.
func (l *claudeLock) ours() bool {
	held, herr := l.dir.Stat()
	now, nerr := os.Lstat(l.path)

	return herr == nil && nerr == nil && os.SameFile(held, now)
}

// release lets the lock go: its directory is removed only while it is still this trust's and
// its time was set less than trustLockStale ago, so a lock another may have judged stale, and
// taken, is never removed.
func (l *claudeLock) release() {
	defer l.dir.Close()

	if l.clock.now().Sub(l.fresh) < trustLockStale && l.ours() {
		//nolint:errcheck // a lock that would not go is left to go stale, and is broken then as a
		// holder's that died is.
		syscall.Rmdir(l.path)
	}
}

// readClaudeConfig is the file at path and what it was when read, nil for a file that is not
// there. A link, or anything but a regular file, is refused.
func readClaudeConfig(path string) ([]byte, iofs.FileInfo, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxClaudeConfig+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}

	if len(raw) > maxClaudeConfig {
		return nil, nil, fmt.Errorf("the home's %s is larger than %d bytes", claudeConfigName, maxClaudeConfig)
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
// are not UTF-8, which it reads as U+FFFD, and which a rewrite would change or collapse).
func objectOf(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return nil, errTrustUnreadable
	}

	members := map[string]json.RawMessage{}

	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, errTrustUnreadable
		}

		name, ok := key.(string)
		if _, twice := members[name]; !ok || twice || strings.ContainsRune(name, utf8.RuneError) {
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
// account before every attempt: never root, so nothing of root's is written into the owner's
// home, and nothing in it is followed by root.
func agentTrust(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent trust", env.Stdout)

	dir := fs.String("config", filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir),
		"Claude Code's configuration directory: the owner's home's, or the account's own home without one")
	checkout := fs.String("checkout", "", "the workspace's checkout, the one folder trusted (required)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if os.Geteuid() == 0 {
		return errors.New("billet guest agent trust runs as the workspace's account, never root")
	}

	wrote, err := trustCheckout(*dir, *checkout, trustOptions{clock: realTrustClock})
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
// taken from the start's request before a restart drops its prompt.
func (c agentStartConfig) unattended() bool {
	return c.scheduled || c.prompt != "" || c.permissionMode != ""
}

// trustConfigDir is where the agent's Claude Code keeps its .claude.json: the owner's home's
// claude/ where one is mounted (its CLAUDE_CONFIG_DIR), else the account's own home, where
// Claude Code keeps it with no CLAUDE_CONFIG_DIR set (measured 2026-12-05, 2.1.331).
func trustConfigDir(c agentStartConfig, account agentUser) string {
	if c.home {
		return filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir)
	}

	return account.home
}

// trustBefore is what one attempt does about the checkout's trust before it begins: it records it
// through trust, and answers an error only when the attempt is unattended and could not, so that
// attempt starts no agent. An attended attempt never spends on it the time its launch and watch
// need (trustLaunchReserve): it skips the trust when none is left, and one that could not record
// it says why on warn and goes on, its owner there to answer.
func trustBefore(ctx context.Context, c agentStartConfig, account agentUser, warn io.Writer,
	trust func(context.Context, agentStartConfig, agentUser) error,
) error {
	if c.unattended() {
		return trust(ctx, c, account)
	}

	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline) - trustLaunchReserve
		if left <= 0 {
			_, _ = fmt.Fprintln(warn, "no time was left to record the checkout's trust; the agent may ask its owner "+
				"to trust the checkout")

			return nil
		}

		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, left)
		defer cancel()
	}

	if err := trust(ctx, c, account); err != nil {
		_, _ = fmt.Fprintf(warn, "%v; the agent may ask its owner to trust the checkout\n", err)
	}

	return nil
}

// trustCommand is the start's run of `billet guest agent trust` as the account, from an
// environment of its own, in the root directory.
func trustCommand(ctx context.Context, c agentStartConfig, account agentUser) *exec.Cmd {
	//nolint:gosec // G204: this binary, its own subcommand, and the checkout check() held to its rule.
	cmd := exec.CommandContext(ctx, c.billet, "guest", "agent", "trust", "--config", trustConfigDir(c, account),
		"--checkout", c.checkout)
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

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("record the checkout's trust: %w: %s", err, boundedText(strings.TrimSpace(said.String()),
			400))
	}

	return nil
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
