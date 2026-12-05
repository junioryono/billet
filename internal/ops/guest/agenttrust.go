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
// over it. A trust written here therefore takes the same lock the same way, writes either
// way, and is read back; and since every workspace of an owner shares the home, a start
// writes it again whenever it is not there.

// trustLockWait and trustLockStale are how long a trust's write tries for Claude Code's lock,
// and how old a lock it breaks, as 2.1.331 does.
const (
	trustLockWait  = 3 * time.Second
	trustLockStale = 10 * time.Second
	trustLockPoll  = 100 * time.Millisecond
)

// maxClaudeConfig bounds the .claude.json a trust reads: it holds every project's history.
const maxClaudeConfig = 64 << 20

// trustBound bounds the account's trust command, from the start.
const trustBound = 15 * time.Second

// checkoutPathRe is a checkout's path as workspace.CheckoutDir makes one: /work/<owner>/<repo>,
// lower-cased. Nothing wider (a parent, /) is ever trusted.
var checkoutPathRe = regexp.MustCompile(`^/work/[a-z0-9._-]{1,100}/[a-z0-9._-]{1,100}$`)

// claudeConfigName is Claude Code's own state file in its configuration directory.
const claudeConfigName = ".claude.json"

var (
	// errTrustNotCheckout is a path that is not a workspace's checkout.
	errTrustNotCheckout = errors.New("a trust is recorded only for a workspace's checkout, /work/<owner>/<repo>")
	// errTrustUnreadable is a .claude.json that is not one JSON object whose projects, and
	// whose entry for the checkout, are objects: it is never overwritten.
	errTrustUnreadable = errors.New("the home's .claude.json is not one JSON object billet can merge into, so it " +
		"is left as it is")
)

// trustCheckout records Claude Code's trust of exactly checkout in dir/.claude.json, merged
// into what the file holds, and answers whether it wrote. A file that is absent becomes one
// holding the trust alone; one that cannot be read, or is not an object of objects, is never
// written.
func trustCheckout(dir, checkout string, now func() time.Time) (bool, error) {
	if filepath.Clean(checkout) != checkout || !checkoutPathRe.MatchString(checkout) {
		return false, errTrustNotCheckout
	}

	unlock := lockClaudeConfig(filepath.Join(dir, claudeConfigName+".lock"), now)
	defer unlock()

	raw, mode, err := readClaudeConfig(filepath.Join(dir, claudeConfigName))
	if err != nil {
		return false, err
	}

	merged, changed, err := withTrust(raw, checkout)
	if err != nil || !changed {
		return false, err
	}

	if _, err := (durablefile.Installer{}).Install(dir, claudeConfigName, mode, func(w io.Writer) error {
		_, err := w.Write(merged)

		return err
	}); err != nil {
		return false, fmt.Errorf("write the home's %s: %w", claudeConfigName, err)
	}

	// READ BACK: another workspace's Claude Code writes the same file, re-reading it first, so
	// one that read it before this rename may write it again without the trust.
	again, _, err := readClaudeConfig(filepath.Join(dir, claudeConfigName))
	if err != nil {
		return true, err
	}

	if _, missing, err := withTrust(again, checkout); err != nil || missing {
		return true, errors.Join(err, errors.New("the trust written was not there when read back: another "+
			"workspace's agent wrote the file meanwhile"))
	}

	return true, nil
}

// lockClaudeConfig takes Claude Code's own lock on its .claude.json as 2.1.331 takes it, for at
// most trustLockWait, breaking a lock older than trustLockStale; it answers how to let go,
// which removes only a lock it made. A lock it could not take is waited out no longer than
// Claude Code waits for one, and the write goes on, as Claude Code's own does.
func lockClaudeConfig(path string, now func() time.Time) func() {
	deadline := now().Add(trustLockWait)

	for {
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return func() { _ = os.Remove(path) }
		}

		if !errors.Is(err, iofs.ErrExist) {
			return func() {}
		}

		// A LOCK LEFT BY A HOLDER THAT DIED (a VM stopped by SIGKILL while its agent wrote) is
		// broken as Claude Code breaks it, and taken at once; anything at the name that is not a
		// directory is never removed, and a break that failed waits like any held lock.
		if st, err := os.Lstat(path); err == nil && st.IsDir() && now().Sub(st.ModTime()) > trustLockStale &&
			syscall.Rmdir(path) == nil {
			continue
		}

		if !now().Before(deadline) {
			return func() {}
		}

		time.Sleep(trustLockPoll)
	}
}

// readClaudeConfig is the file at path, nil when there is none, and the mode a rewrite keeps:
// its own, or 0600 for a new one. A link, or anything but a regular file, is refused.
func readClaudeConfig(path string) ([]byte, iofs.FileMode, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, iofs.ErrNotExist):
		return nil, 0o600, nil
	case err != nil:
		return nil, 0, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxClaudeConfig+1))
	if err != nil {
		return nil, 0, fmt.Errorf("read the home's %s: %w", claudeConfigName, err)
	}

	if len(raw) > maxClaudeConfig {
		return nil, 0, fmt.Errorf("the home's %s is larger than %d bytes", claudeConfigName, maxClaudeConfig)
	}

	return raw, st.Mode().Perm(), nil
}

// withTrust is raw (nil for none) with projects[checkout].hasTrustDialogAccepted true and
// every other member as it was, and whether that changed anything. raw must be one JSON
// object whose projects, and whose entry for checkout, are objects where present.
func withTrust(raw []byte, checkout string) ([]byte, bool, error) {
	top := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := decodeOne(raw, &top); err != nil || top == nil {
			return nil, false, errTrustUnreadable
		}
	}

	projects := map[string]json.RawMessage{}
	if p, ok := top["projects"]; ok {
		if err := decodeOne(p, &projects); err != nil || projects == nil {
			return nil, false, errTrustUnreadable
		}
	}

	entry := map[string]json.RawMessage{}
	if e, ok := projects[checkout]; ok {
		if err := decodeOne(e, &entry); err != nil || entry == nil {
			return nil, false, errTrustUnreadable
		}
	}

	if string(bytes.TrimSpace(entry["hasTrustDialogAccepted"])) == "true" {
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

// decodeOne decodes raw into v, refusing anything after its one value.
func decodeOne(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		return err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one JSON value")
	}

	return nil
}

// encodeNoEscape is v as JSON with no HTML escaping, so each member's bytes keep their meaning
// and their characters.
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
// account before every start with a home: never root, so nothing of root's is written into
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

	wrote, err := trustCheckout(*dir, *checkout, time.Now)
	if err != nil {
		return fmt.Errorf("billet guest agent trust: %w", err)
	}

	if wrote {
		_, _ = fmt.Fprintf(env.Stdout, "recorded Claude Code's trust of %s in the owner's home\n", *checkout)
	}

	return nil
}

// unattended says the start is a scheduled run's (#1321), its begin or a resume its guest's
// supervisor asked: nobody is at its terminal to answer a dialog.
func (c agentStartConfig) unattended() bool { return c.prompt != "" || c.permissionMode != "" }

// trustCommand is the start's run of `billet guest agent trust` as the account, from an
// environment of its own, in the root directory.
func trustCommand(ctx context.Context, c agentStartConfig, account agentUser) *exec.Cmd {
	//nolint:gosec // G204: this binary, its own subcommand, and the checkout check() held to its rule.
	cmd := exec.CommandContext(ctx, c.billet, "guest", "agent", "trust", "--config",
		filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir), "--checkout", c.checkout)
	cmd.Dir = "/"
	cmd.Env = []string{agentPath, "HOME=" + account.home, "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}

	return cmd
}

// trustAsAccount runs trustCommand within trustBound and answers what it said when it failed,
// its own words, bounded.
func trustAsAccount(ctx context.Context, c agentStartConfig, account agentUser) error {
	ctx, cancel := context.WithTimeout(ctx, trustBound)
	defer cancel()

	var said bytes.Buffer

	cmd := trustCommand(ctx, c, account)
	cmd.Stderr = &said

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("record the checkout's trust in the owner's home: %w: %s", err,
			boundedText(strings.TrimSpace(said.String()), 400))
	}

	return nil
}
