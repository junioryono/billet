// Package onepassword reads workspace secrets' values from 1Password (#1008,
// ADR-043): a reference in billet's own grammar, a service-account token that
// redacts itself, and the one runner of 1Password's `op` CLI.
//
// NOTHING OP WRITES BUT A VALUE IS READ. A read is a value only when `op` exits 0
// and writes one; every other end (a refused token, a missing item, a rate limit, a
// network that did not answer, a CLI this billet has not met) is ErrUnread, which a
// caller treats as could-not-tell and never as absent. Its standard error is never
// read, so nothing 1Password wrote reaches a message, and no rule here depends on its
// wording, which billet has not measured.
//
// THE TOKEN NEVER LEAVES THE CHILD'S ENVIRONMENT: never an argument, never the
// controller's own environment, never a file. The child's environment is built from
// nothing, so it inherits nothing of the controller's (its ledger's connection,
// the edge's secrets), and its home is a directory of its own, removed after.
//
// `op` IS NAMED BY AN ABSOLUTE PATH, never looked up: on an operator's machine a
// PATH lookup would find a CLI signed in as a person, which billet must never use.
package onepassword

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrUnread is a read that did not produce a value: could-not-tell, never absent.
var ErrUnread = errors.New("onepassword: 1Password gave no value")

// ErrTooLarge is a value past what any secret's target holds.
var ErrTooLarge = errors.New("onepassword: the value is past the largest a secret holds")

// ErrBadReference is a reference outside billet's grammar.
var ErrBadReference = errors.New("onepassword: a reference is op://<vault id>/<item id>[/<field>], " +
	"1Password's 26-character ids")

// ErrBadToken is a token that cannot be a service account's.
var ErrBadToken = errors.New("onepassword: a service-account token is one line of printable characters, " +
	"at most 4096 bytes")

// ErrBadRunner is a runner whose `op` is not an absolute path, or that bounds no
// value.
var ErrBadRunner = errors.New("onepassword: op is named by an absolute path, and a read is bounded")

// ErrUntrustedOp is an `op` that another user could have replaced, or named through
// a link: not a regular executable file owned by root or by billet's own user, or
// writable by another user, or in a directory another user could write and is not
// sticky. 1Password was never asked.
var ErrUntrustedOp = errors.New("onepassword: op is named by a path with no link, and it and every " +
	"directory above it are root's or this user's alone")

// ErrOpNotRun is an `op` that could not be started: 1Password was never asked.
var ErrOpNotRun = errors.New("onepassword: op could not be run")

// Reference is one value in 1Password, by the ids of its vault and its item, which
// a rename does not move: a field of the item, or, with no field, a Document item's
// file.
type Reference struct {
	Vault, Item string
	// Field is the field's label or id; empty is the Document's file.
	Field string
}

// idLen is the length of 1Password's vault and item ids (developer.1password.com
// /docs/cli/reference, "a string of 26 numbers and letters", read 2026-12-01).
const idLen = 26

// maxField bounds a field's label.
const maxField = 64

// ParseReference is a reference written as billet writes one: op://<vault id>/
// <item id> for a Document's file, or op://<vault id>/<item id>/<field> for a field,
// the field's label in the characters 1Password allows unescaped (letters, digits,
// -, _, . and a space, never leading or trailing).
func ParseReference(s string) (Reference, error) {
	rest, ok := strings.CutPrefix(s, "op://")
	if !ok {
		return Reference{}, ErrBadReference
	}

	parts := strings.Split(rest, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return Reference{}, ErrBadReference
	}

	r := Reference{Vault: parts[0], Item: parts[1]}
	if len(parts) == 3 {
		r.Field = parts[2]
	}

	if !isID(r.Vault) || !isID(r.Item) || (len(parts) == 3 && !isField(r.Field)) {
		return Reference{}, ErrBadReference
	}

	return r, nil
}

// String is the reference as billet writes it.
func (r Reference) String() string {
	if r.Field == "" {
		return "op://" + r.Vault + "/" + r.Item
	}

	return "op://" + r.Vault + "/" + r.Item + "/" + r.Field
}

// Document reports whether the reference is a Document item's file.
func (r Reference) Document() bool { return r.Field == "" }

func isID(s string) bool {
	if len(s) != idLen {
		return false
	}

	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func isField(s string) bool {
	if s == "" || len(s) > maxField || strings.TrimSpace(s) != s {
		return false
	}

	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' &&
			c != '.' && c != ' ' {
			return false
		}
	}

	return true
}

// Token is a service-account token: a bearer for its vaults, which redacts itself on
// every rendering path, its bytes two pointers deep (as sealing.Value's are).
type Token struct{ p **tokenBytes }

type tokenBytes struct{ s string }

// maxToken bounds a token.
const maxToken = 4096

// NewToken holds a token, refusing one that cannot be a service account's.
func NewToken(s string) (Token, error) {
	if s == "" || len(s) > maxToken {
		return Token{}, ErrBadToken
	}

	for _, c := range s {
		if c <= ' ' || c > '~' {
			return Token{}, ErrBadToken
		}
	}

	p := &tokenBytes{s: s}

	return Token{p: &p}, nil
}

// Reveal is the token's bytes, for the one place that seals it and the one that
// gives it to `op`.
func (t Token) Reveal() string {
	if t.p == nil || *t.p == nil {
		return ""
	}

	return (*t.p).s
}

const redactedToken = "[redacted 1Password token]"

func (Token) String() string               { return redactedToken }
func (Token) GoString() string             { return redactedToken }
func (Token) MarshalJSON() ([]byte, error) { return json.Marshal(redactedToken) }
func (Token) MarshalText() ([]byte, error) { return []byte(redactedToken), nil }
func (Token) LogValue() slog.Value         { return slog.StringValue(redactedToken) }

func (Token) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedToken)
}

// Runner runs `op`.
type Runner struct {
	// Path is `op`, absolute.
	Path string
	// Timeout bounds one read; zero is defaultTimeout.
	Timeout time.Duration
	// Max bounds a value, and must be set, at most 64 MiB; a read past it is
	// ErrTooLarge.
	Max int

	// hooks are this runner's alone, for a test; nil is the real cleanup.
	hooks *hooks
}

// hooks let a test make one read give up on op's group, and hold the supervisor it
// then starts as it begins.
type hooks struct {
	untilAlone func(pgid int, deadline time.Time) bool
	// superviseUntilAlone is the supervisor's own killing until op is alone, which a
	// test holds, signalling nothing, to see op still unreaped in its hands.
	superviseUntilAlone func(pgid int, deadline time.Time) bool
}

func (r Runner) untilAlone(pgid int, deadline time.Time) bool {
	if r.hooks != nil && r.hooks.untilAlone != nil {
		return r.hooks.untilAlone(pgid, deadline)
	}

	return killUntilAlone(pgid, deadline)
}

func (r Runner) superviseUntilAlone() func(int, time.Time) bool {
	if r.hooks != nil && r.hooks.superviseUntilAlone != nil {
		return r.hooks.superviseUntilAlone
	}

	return killUntilAlone
}

// defaultTimeout bounds one read of 1Password.
const defaultTimeout = 30 * time.Second

// Read is the value ref names, read with tok.
func (r Runner) Read(ctx context.Context, tok Token, ref Reference) ([]byte, error) {
	if !filepath.IsAbs(r.Path) || r.Max <= 0 || r.Max > maxRead {
		return nil, ErrBadRunner
	}

	if tok.Reveal() == "" {
		return nil, ErrBadToken
	}

	if !isID(ref.Vault) || !isID(ref.Item) || (!ref.Document() && !isField(ref.Field)) {
		return nil, ErrBadReference
	}

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	// THE READ'S TIME RUNS FROM HERE, its checks included.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// THE TOKEN GOES ONLY TO AN OP NO OTHER USER COULD HAVE PUT THERE, named by a path
	// that holds no link and that no other user can change.
	if err := checkOp(r.Path); err != nil {
		return nil, err
	}

	// A READ WHOSE TIME RAN OUT BEFORE OP STARTED NEVER ASKED 1PASSWORD.
	if ctx.Err() != nil {
		return nil, ErrOpNotRun
	}

	home, err := newHome()
	if err != nil {
		return nil, err
	}

	value, err := r.run(ctx, tok, ref, home.path)

	// A HOME THAT CANNOT BE PUT AWAY WITHHOLDS THE VALUE: op could have left the token
	// in it, and nothing read beside that is trusted. An op that never ran stays one.
	if cerr := home.remove(); cerr != nil {
		clear(value)

		if errors.Is(err, ErrOpNotRun) {
			return nil, errors.Join(ErrOpNotRun, cerr)
		}

		return nil, cerr
	}

	// NOTHING IS ANSWERED PAST THE READ'S TIME, its removal of the home included, nor
	// in the moment before the context says so.
	if deadline, _ := ctx.Deadline(); err == nil && (ctx.Err() != nil || !time.Now().Before(deadline)) {
		clear(value)

		return nil, ErrUnread
	}

	return value, err
}

// run runs op once in home, answering what it wrote only when it, and everything it
// started, ended before the read's time, and it exited 0 having written a value.
func (r Runner) run(ctx context.Context, tok Token, ref Reference, home string) ([]byte, error) {
	args := []string{"read", "--no-newline", ref.String()}
	if ref.Document() {
		args = []string{"document", "get", ref.Item, "--vault", ref.Vault}
	}

	// STDOUT IS A PIPE BILLET OWNS, so its end is billet's to wait for: a pipe os/exec
	// copied would be waited on only after the child it watched was reaped.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: a pipe for op", ErrOpNotRun)
	}
	defer func() { _ = pr.Close() }()

	//nolint:gosec // G204: the absolute, link-free path checkOp proved no other user can change, with billet's own arguments over a reference its grammar admitted.
	cmd := exec.CommandContext(ctx, r.Path, args...)
	// A SESSION OF ITS OWN, so op leads its group and cannot move itself into another
	// one of billet's session, out of the kill's reach.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	// THE GROUP IS KILLED ONCE, AND ONLY WHILE OP IS UNREAPED: its id is then still
	// its own and no other group's. os/exec's watcher calls Cancel when the read's
	// time runs out, which may be after the reap below, so a second call does nothing.
	var (
		groupMu     sync.Mutex
		groupKilled bool
	)

	killGroup := func() error {
		groupMu.Lock()
		defer groupMu.Unlock()

		if groupKilled {
			return nil
		}

		groupKilled = true

		// ESRCH is a group already empty. EPERM is macOS's answer for a group whose one
		// member is op, exited and unreaped (measured 2026-12-01, macOS 27), and for
		// one whose op is exiting; there it decides nothing, because the process
		// table is asked next (killUntilAlone) and the group's end after the reap, and
		// either withholds the value. On Linux, which may answer a zombie's group with
		// success, EPERM is a member this kill could not reach, and withholds the value.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == nil || errors.Is(err, syscall.ESRCH) || (errors.Is(err, syscall.EPERM) && epermProvedLater) {
			return nil
		}

		// THE LEADER IS STILL OURS, UNREAPED: killed alone, so the reap below never
		// waits on an op the group's kill could not reach.
		if kerr := cmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
			err = errors.Join(err, kerr)
		}

		return err
	}

	cmd.Cancel = killGroup
	cmd.Dir = home
	// NO CACHE: op caches items and the keys to an account in a daemon of its own by
	// default on Unix (1Password's CLI reference, read 2026-12-01), which would
	// outlive the read. Its temporary files go in the home removed after it.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "XDG_CONFIG_HOME=" + home, "TMPDIR=" + home,
		"LC_ALL=C", "OP_CACHE=false", "OP_SERVICE_ACCOUNT_TOKEN=" + tok.Reveal()}
	// STDIN AND STDERR ARE THE NULL DEVICE: nothing is given op, and nothing it says
	// is read.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, pw, nil

	// A READ WHOSE TIME RAN OUT BEFORE OP STARTED NEVER ASKED 1PASSWORD, its deadline
	// asked as well as its context, which says so a moment later.
	if deadline, _ := ctx.Deadline(); ctx.Err() != nil || !time.Now().Before(deadline) {
		_ = pw.Close()

		return nil, ErrOpNotRun
	}

	if err := cmd.Start(); err != nil {
		_ = pw.Close()

		return nil, ErrOpNotRun
	}

	_ = pw.Close()

	out := &bounded{max: r.Max + 1}
	copied := make(chan error, 1)

	go func() {
		_, err := io.Copy(out, pr)
		copied <- err
	}()

	// THE OUTPUT IS WHOLE ONLY ONCE NOTHING HOLDS IT: an end of file, reached before
	// anything is killed, proves no process op started can still write into the
	// value. A value something op left still held when the read's time ran out is
	// withheld, never cut short by the kill below and answered.
	var copyErr error

	settled := false

	select {
	case copyErr = <-copied:
		settled = true
	case <-ctx.Done():
	}

	// EVERYTHING OP STARTED ENDS WITH IT, before op is reaped: a process it left, with
	// the token in its environment, outlives no read.
	killErr := killGroup()

	if !settled {
		_ = pr.Close()
		<-copied
	}

	// ONE BOUND FOR ALL OF THE CLEANUP, however its steps divide it.
	cleanup := time.Now().Add(reapGrace)

	// NOTHING OP STARTED IS LEFT BUT OP, unreaped: what one kill missed is killed
	// again while op's being unreaped keeps the group's id its own. A group not left
	// with op alone is not reaped here, which would free its id with a member in it:
	// a supervisor of its own goes on killing it, and reaps op only once it is alone.
	if !r.untilAlone(cmd.Process.Pid, cleanup) {
		supervisors.Add(1)

		go func() {
			defer supervisors.Done()
			supervise(cmd, r.superviseUntilAlone())
		}()
		out.clear()

		return nil, ErrUnread
	}

	// OP EXITED 0 OF ITS OWN ACCORD: it closed its output by exiting, so the kill
	// above found its status already decided, and one it ended reports the signal.
	// The reap is bounded: an op no kill reached is never waited on past the read.
	reaped, waitErr := reap(cmd, cleanup)

	// NOTHING OP STARTED IS LEFT, proved by a signal that sends nothing: macOS reports
	// a group's kill done when it signalled any one member, so the kill's answer is
	// no proof the group is gone. A group whose id another took since is refused
	// too, without signalling it. Asked whenever op was reaped, whatever it exited
	// with, so nothing it started is still ending as the home is removed; not asked
	// of an op the reap did not see end.
	gone := reaped && groupGone(cmd.Process.Pid, cleanup)

	// A GROUP NOT PROVED GONE AFTER OP WAS REAPED is one Drain reports: its id is free
	// once op is reaped, so nothing may signal it again, and something op started may
	// still hold the token.
	if reaped && !gone {
		gaveUp.Add(1)
	}

	switch {
	case waitErr != nil || killErr != nil || !gone || !settled || copyErr != nil || ctx.Err() != nil:
		out.clear()

		return nil, ErrUnread
	case out.buf.Len() > r.Max:
		out.clear()

		return nil, ErrTooLarge
	case out.buf.Len() == 0:
		// AN EMPTY READ IS NO VALUE: an empty secret is one billet holds, never one a
		// read it cannot tell from a failure supplies.
		return nil, ErrUnread
	}

	return out.buf.Bytes(), nil
}

// maxRead bounds any runner's Max, well past the largest a secret holds.
const maxRead = 64 << 20

// reapGrace bounds the cleanup after the kill, every step of it together: what was
// killed is gone at once, and a member that outlasts it is one the kill did not
// reach.
const reapGrace = 10 * time.Second

// superviseFor bounds a supervisor's killing of a group not left with op alone, after
// which it reaps op whatever the group holds: a member a kill has not reached in
// that long is beyond it.
const superviseFor = 10 * time.Minute

// supervisors are the supervisors still running, which a process waits for before
// it exits (Drain): one that died with it would leave what it was killing running;
// and gaveUp counts those that ended with op's group still holding something. One
// tracker for the process, as a CLI runs one sync: a long-lived caller (a scheduled
// sync) gives each its own before it exists.
var (
	supervisors sync.WaitGroup
	gaveUp      atomic.Int32
)

// Drain waits for every supervisor this process started to finish, at most until ctx
// ends, and reports whether they all did and left op's group empty: false when one
// is still running, or ended with something op started still alive, the token in its
// environment. A process that ran a read calls it before it exits: a supervisor is a
// goroutine, and dies with the process.
func Drain(ctx context.Context) bool {
	done := make(chan struct{})

	go func() {
		supervisors.Wait()
		close(done)
	}()

	select {
	case <-done:
		return gaveUp.Load() == 0
	case <-ctx.Done():
		return false
	}
}

// SuperviseFor is the longest a supervisor runs, which bounds Drain's useful wait.
const SuperviseFor = superviseFor

// supervise goes on killing op's group until op is alone in it, or superviseFor has
// passed, and then reaps op: the only waiter op has once a read gave up on it.
func supervise(cmd *exec.Cmd, untilAlone func(int, time.Time) bool) {
	if !untilAlone(cmd.Process.Pid, time.Now().Add(superviseFor)) {
		gaveUp.Add(1)
	}

	_ = cmd.Wait() //nolint:errcheck // nothing waits on this answer; the read already withheld its value.
}

// errUnreaped is an op the reap did not see end.
var errUnreaped = errors.New("onepassword: op did not end once it was killed")

// reap waits for op, at most until deadline, answering whether it was reaped at all
// and how it exited. One it does not see end is left to the reaper it started, which
// is the only waiter op then has.
func reap(cmd *exec.Cmd, deadline time.Time) (bool, error) {
	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	select {
	case err := <-done:
		// REAPED ONLY IF WAIT SAYS HOW OP ENDED: a failed wait reaps nothing.
		return cmd.ProcessState != nil, err
	case <-timer.C:
		// THE WAITER GOES ON, and Drain waits for it: an op no kill reached still holds
		// the token. However it ends, its cleanup is never proved: its group is not asked
		// after the reap, whose id is free by then, so Drain reports it.
		gaveUp.Add(1)
		supervisors.Add(1)

		go func() {
			defer supervisors.Done()
			<-done
		}()

		return false, errUnreaped
	}
}

// groupGone reports whether group pgid has no member left, by a signal that sends
// nothing, by deadline: ESRCH, and nothing else, is gone. A member being reaped by
// its new parent answers otherwise for a moment, so it is asked again.
func groupGone(pgid int, deadline time.Time) bool {
	for {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return true
		}

		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// privateHome is op's home for one read: a directory of its own, under an absolute
// parent, removed after only if it is still the directory that was made.
type privateHome struct {
	path string
	made os.FileInfo
}

func newHome() (*privateHome, error) {
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, fmt.Errorf("%w: a home for op", ErrOpNotRun)
	}

	// A PARENT NO OTHER USER CAN RENAME BILLET'S HOME IN, NOR ANY DIRECTORY ABOVE IT:
	// every one writable by no other user, or sticky, where no other user renames an
	// entry it does not own, so the home made there is the one used and removed. Its
	// links are resolved first, as macOS's /var is one.
	if parent, err = filepath.EvalSymlinks(parent); err != nil ||
		!trustedDirs(parent, func(string) bool { return true }) {
		return nil, fmt.Errorf("%w: the temporary directory is one another user could replace op's home in",
			ErrOpNotRun)
	}

	path, err := os.MkdirTemp(parent, "billet-op-")
	if err != nil {
		return nil, fmt.Errorf("%w: a home for op", ErrOpNotRun)
	}

	made, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: a home for op", ErrOpNotRun)
	}

	return &privateHome{path: path, made: made}, nil
}

// remove removes the home, refusing one replaced since it was made.
func (h *privateHome) remove() error {
	now, err := os.Lstat(h.path)
	if err != nil || !now.IsDir() || !os.SameFile(now, h.made) {
		return fmt.Errorf("%w: op's home is not the one billet made", ErrUnread)
	}

	if err := os.RemoveAll(h.path); err != nil {
		return fmt.Errorf("%w: op's home could not be removed", ErrUnread)
	}

	return nil
}

// bounded keeps at most max bytes and discards the rest, so a program that writes
// without end cannot grow a value without end.
type bounded struct {
	buf bytes.Buffer
	max int
}

func (b *bounded) Write(p []byte) (int, error) {
	if left := b.max - b.buf.Len(); left > 0 {
		b.buf.Write(p[:min(len(p), left)])
	}

	return len(p), nil
}

func (b *bounded) clear() {
	clear(b.buf.Bytes())
	b.buf.Reset()
}

// checkOp refuses an op another user could have replaced. Its path must hold no link,
// and is read from the root down, without following anything, each directory
// checked before its entry is looked up: every entry must be no link, owned by root
// or by this process's user, on a file system that keeps its owners, carrying no ACL
// that allows anything, and writable by no other user, a directory above op's own
// writable by others only when sticky (as /tmp is), where no other user can rename an
// entry it does not own. A directory so checked is one no other user can change, so
// what each name holds cannot change under the walk, nor after it: the path checked
// is the path run. Anything it cannot read is refused.
func checkOp(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return ErrUntrustedOp
	}

	// OP'S OWN DIRECTORY IS WRITABLE BY NO OTHER USER, sticky or not: a sticky one lets
	// another user take op's name in the moment its owner replaces op, which an update
	// does, between this check and the exec. A sticky directory higher up (/tmp) is
	// accepted: the same opening there needs op's owner to remove or rename a directory
	// of its own on the path, which no update of op does.
	dir := filepath.Dir(path)
	if !trustedDirs(dir, func(at string) bool { return at != dir }) {
		return ErrUntrustedOp
	}

	// ONE NAME FOR THE FILE: a hard link another user made, in a directory they could
	// create entries in, would carry root's file under their name.
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !ownershipHonoured(path) || !noAllowingACL(path) ||
		!fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 || !trustedEntry(fi, false) || links(fi) != 1 {
		return ErrUntrustedOp
	}

	return nil
}

// trustedDirs reports whether dir, an absolute path holding no link, and every
// directory above it are directories no other user can change, read from the root
// down without following anything: each owned by root or by this process's user, on a
// file system that keeps its owners, carrying no ACL that allows anything, and
// writable by no other user, or writable by others and sticky where sticky says.
func trustedDirs(dir string, sticky func(at string) bool) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return false
	}

	at := "/"

	parts := []string{}
	if dir != "/" {
		parts = strings.Split(strings.TrimPrefix(dir, "/"), "/")
	}

	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			at = filepath.Join(at, parts[i])
		}

		// OWNERS MEAN SOMETHING ONLY WHERE THE VOLUME KEEPS THEM, asked of every entry,
		// since a directory on the way may be another volume's mount.
		fi, err := os.Lstat(at)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !ownershipHonoured(at) ||
			!noAllowingACL(at) || !trustedEntry(fi, sticky(at)) {
			return false
		}
	}

	return true
}

// links is how many names fi has, zero when it cannot be read.
func links(fi os.FileInfo) uint64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}

	//nolint:unconvert,nolintlint // Nlink is uint64 on linux/amd64 and uint16 on darwin
	return uint64(st.Nlink)
}

// trustedEntry is a file or a directory owned by root or by this process's user and
// writable by no other user, or, where sticky says so, a directory writable by others
// only when sticky.
func trustedEntry(fi os.FileInfo, sticky bool) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != 0 && int(st.Uid) != os.Getuid()) {
		return false
	}

	if fi.Mode().Perm()&0o022 == 0 {
		return true
	}

	return sticky && fi.IsDir() && fi.Mode()&os.ModeSticky != 0
}
