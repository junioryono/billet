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
// 2026-12-04). MEASURED on Claude Code 2.1.331, 2026-12-05, with a dummy key: with
// CLAUDE_CONFIG_DIR set the file is $CLAUDE_CONFIG_DIR/.claude.json (the same entry in
// $HOME/.claude.json still shows the dialog); that one entry alone removes the dialog; an
// entry for a parent does not; and Claude Code keeps every key of the file it does not know.
//
// ITS OWN WRITES ARE COOPERATIVE, NEVER EXCLUSIVE (measured the same day): it takes
// .claude.json.lock by mkdir, breaks one about 10 s old, tries for about 3 s, then writes
// whether or not it holds it; it re-reads the file before each write and renames a temp file
// over it. A trust takes the same lock and NEVER WRITES WITHOUT IT, so two of billet's own
// starts (two workspaces of one owner starting at once) never lose each other's trust; a
// Claude Code writing without it in the same instant may still lose one, which the read-back
// sees only when the loss has already happened, and the next start writes it again.

// The lock's bounds: a trust waits for the lock up to trustLockWait, past Claude Code's own
// staleness, so a lock its holder died holding is broken within it; it breaks a lock older
// than trustLockStale, as 2.1.331 does; and it never removes its own once it has held it that
// long, since another may by then have broken it and taken the name.
const (
	trustLockWait  = 12 * time.Second
	trustLockStale = 10 * time.Second
	trustLockPoll  = 100 * time.Millisecond
)

// maxClaudeConfig bounds the .claude.json a trust reads and writes: it holds every project's
// history.
const maxClaudeConfig = 64 << 20

// trustBound bounds the account's trust command, from the start; trustSaidBound bounds what of
// its standard error is kept.
const (
	trustBound     = 30 * time.Second
	trustSaidBound = 4 << 10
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
	// each naming no member twice and none it could not read whole. It is never overwritten.
	errTrustUnreadable = errors.New("the home's .claude.json is not one JSON object billet can merge into without " +
		"changing it, so it is left as it is")
	// errTrustLockHeld is Claude Code's lock held by another past trustLockWait: could not tell
	// whether a write now would lose someone's.
	errTrustLockHeld = errors.New("the home's .claude.json lock was held by another for longer than a trust waits")
)

// trustClock is what a trust's lock reads the time with and waits on: the one clock its tests
// steer for both.
type trustClock struct {
	now   func() time.Time
	sleep func(time.Duration)
}

// realTrustClock is the wall clock.
var realTrustClock = trustClock{now: time.Now, sleep: time.Sleep}

// trustCheckout records Claude Code's trust of exactly checkout in dir/.claude.json, merged
// into what the file holds, under Claude Code's own lock, and answers whether it wrote. A file
// that is absent becomes one holding the trust alone; one that cannot be read, or that billet
// cannot merge into without changing it, is never written.
func trustCheckout(dir, checkout string, clock trustClock) (bool, error) {
	if filepath.Clean(checkout) != checkout || !checkoutPathRe.MatchString(checkout) {
		return false, errTrustNotCheckout
	}

	unlock, err := lockClaudeConfig(filepath.Join(dir, claudeConfigName+".lock"), clock)
	if err != nil {
		return false, err
	}
	defer unlock()

	path := filepath.Join(dir, claudeConfigName)

	raw, mode, present, err := readClaudeConfig(path)
	if err != nil {
		return false, err
	}

	merged, changed, err := withTrust(raw, present, checkout)
	if err != nil || !changed {
		return false, err
	}

	// NEVER ONE THIS READS BACK REFUSED: a file grown past the bound by the trust is left as it
	// was.
	if len(merged) > maxClaudeConfig {
		return false, fmt.Errorf("the home's %s would grow past %d bytes, so it is left as it is", claudeConfigName,
			maxClaudeConfig)
	}

	write := func(w io.Writer) error {
		_, err := w.Write(merged)

		return err
	}

	_, ierr := installFor(present)(dir, claudeConfigName, mode, write)

	// READ BACK, UNDER THE LOCK: a failure after the rename (the directory's sync) has the trust
	// in place, and anything else is said.
	again, _, _, rerr := readClaudeConfig(path)
	if rerr != nil {
		return ierr == nil, errors.Join(ierr, rerr)
	}

	if _, missing, err := withTrust(again, true, checkout); err != nil || missing {
		return false, errors.Join(ierr, err, errors.New("the trust was not in the home's .claude.json when read "+
			"back"))
	}

	return true, nil
}

// installFor is how a trust publishes the file it merged: over the one it read, or, for one
// that was absent, WITHOUT REPLACING ONE THAT APPEARED MEANWHILE, which it did not read.
func installFor(present bool) func(dir, name string, mode iofs.FileMode, write func(io.Writer) error) (string,
	error,
) {
	if present {
		return durablefile.Installer{}.Install
	}

	return durablefile.Installer{}.InstallNew
}

// lockClaudeConfig takes Claude Code's own lock on its .claude.json as 2.1.331 takes it, a
// directory made by mkdir, waiting at most trustLockWait and breaking one older than
// trustLockStale; it answers how to let go. Letting go removes only the directory this took,
// as its identity says, and only while it has held it less than trustLockStale: a lock that
// is no longer its own, or that another may have judged stale, is never removed. A lock held
// past the wait is errTrustLockHeld, and anything else that stops the mkdir is said.
func lockClaudeConfig(path string, clock trustClock) (func(), error) {
	deadline := clock.now().Add(trustLockWait)

	for {
		err := os.Mkdir(path, 0o700)
		if err == nil {
			held, err := os.Lstat(path)
			if err != nil || !held.IsDir() {
				// WHAT WAS TAKEN CANNOT BE TOLD FROM WHAT IS THERE: nothing is removed.
				return nil, fmt.Errorf("read back the home's %s lock it took: %w", claudeConfigName,
					errors.Join(err, errors.New("it is not the directory made")))
			}

			taken := clock.now()

			return func() {
				if clock.now().Sub(taken) >= trustLockStale {
					return
				}

				if now, err := os.Lstat(path); err == nil && os.SameFile(now, held) {
					//nolint:errcheck // a lock that would not go is left to go stale, and is broken then as
					// Claude Code breaks the lock of a holder that died.
					syscall.Rmdir(path)
				}
			}, nil
		}

		if !errors.Is(err, iofs.ErrExist) {
			return nil, fmt.Errorf("take the home's %s lock: %w", claudeConfigName, err)
		}

		if !clock.now().Before(deadline) {
			return nil, errTrustLockHeld
		}

		// A LOCK LEFT BY A HOLDER THAT DIED (a VM stopped by SIGKILL while its agent wrote) is
		// broken as Claude Code breaks it, and taken at once; anything at the name that is not a
		// directory is never removed, and a break that failed waits like any held lock.
		if st, err := os.Lstat(path); err == nil && st.IsDir() && clock.now().Sub(st.ModTime()) > trustLockStale &&
			syscall.Rmdir(path) == nil {
			continue
		}

		clock.sleep(trustLockPoll)
	}
}

// readClaudeConfig is the file at path, whether it is there, and the mode a rewrite keeps: its
// own, or 0600 for a new one. A link, or anything but a regular file, is refused.
func readClaudeConfig(path string) ([]byte, iofs.FileMode, bool, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return nil, 0o600, false, nil
	case err != nil:
		return nil, 0, false, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxClaudeConfig+1))
	if err != nil {
		return nil, 0, false, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}

	if len(raw) > maxClaudeConfig {
		return nil, 0, false, fmt.Errorf("the home's %s is larger than %d bytes", claudeConfigName, maxClaudeConfig)
	}

	return raw, st.Mode().Perm(), true, nil
}

// withTrust is raw with projects[checkout].hasTrustDialogAccepted true and every other member
// as it was, and whether that changed anything. A file that was present must be one JSON object
// whose projects, and whose entry for checkout, are objects where present, each object naming
// no member twice and none Go would read as other than it is written; one that was absent
// becomes an object holding the trust alone.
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
	if projects[checkout], err = encodeNoEscape(entry, false); err != nil {
		return nil, false, err
	}

	if top["projects"], err = encodeNoEscape(projects, false); err != nil {
		return nil, false, err
	}

	// INDENTED AS CLAUDE CODE WRITES THE FILE (two spaces), so a person reading it finds the
	// same shape; every member's value keeps its bytes but for whitespace.
	out, err := encodeNoEscape(top, true)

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

// encodeNoEscape is v as JSON with no HTML escaping, so each member keeps its characters, and
// indented by two spaces when indent says so.
func encodeNoEscape(v any, indent bool) (json.RawMessage, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if indent {
		enc.SetIndent("", "  ")
	}

	if err := enc.Encode(v); err != nil {
		return nil, err
	}

	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// agentTrust is `billet guest agent trust`, which the agent's start runs as the workspace's
// account before every attempt with a home: never root, so nothing of root's is written into
// the owner's home, and nothing in it is followed by root.
func agentTrust(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent trust", env.Stdout)

	dir := fs.String("config", filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir),
		"Claude Code's configuration directory in the owner's home")
	checkout := fs.String("checkout", "", "the workspace's checkout, the one folder trusted (required)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if os.Geteuid() == 0 {
		return errors.New("billet guest agent trust runs as the workspace's account, never root")
	}

	wrote, err := trustCheckout(*dir, *checkout, realTrustClock)
	if err != nil {
		return fmt.Errorf("billet guest agent trust: %w", err)
	}

	if wrote {
		_, _ = fmt.Fprintf(env.Stdout, "recorded Claude Code's trust of %s in the owner's home\n", *checkout)
	}

	return nil
}

// unattended says the start is a scheduled run's (#1321), its begin or a resume its guest's
// supervisor or a settle asked: nobody is at its terminal to answer a dialog. scheduled is
// taken from the start's request before a restart drops its prompt.
func (c agentStartConfig) unattended() bool {
	return c.scheduled || c.prompt != "" || c.permissionMode != ""
}

// trustBefore is what one attempt with a home does about the checkout's trust before it begins:
// it records it through trust, and answers an error only when the attempt is unattended and
// could not, so that attempt starts no agent; any other says why on warn and goes on, its owner
// there to answer.
func trustBefore(ctx context.Context, c agentStartConfig, account agentUser, warn io.Writer,
	trust func(context.Context, agentStartConfig, agentUser) error,
) error {
	if !c.home {
		return nil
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
// environment of its own, in the root directory.
func trustCommand(ctx context.Context, c agentStartConfig, account agentUser) *exec.Cmd {
	//nolint:gosec // G204: this binary, its own subcommand, and the checkout check() held to its rule.
	cmd := exec.CommandContext(ctx, c.billet, "guest", "agent", "trust", "--config",
		filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir), "--checkout", c.checkout)
	cmd.Dir = "/"
	cmd.Env = []string{agentPath, "HOME=" + account.home, "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}
	// ITS STREAMS ARE LET GO SOON AFTER IT IS KILLED, so a child that kept them open holds the
	// start no longer.
	cmd.WaitDelay = time.Second

	return cmd
}

// trustAsAccount runs trustCommand within trustBound and answers what it said when it failed,
// its own words, bounded.
func trustAsAccount(ctx context.Context, c agentStartConfig, account agentUser) error {
	ctx, cancel := context.WithTimeout(ctx, trustBound)
	defer cancel()

	said := &cappedBuffer{limit: trustSaidBound}

	cmd := trustCommand(ctx, c, account)
	cmd.Stderr = said

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("record the checkout's trust in the owner's home: %w: %s", err,
			boundedText(strings.TrimSpace(said.String()), 400))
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
