package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const trustedCheckout = "/work/acme/test"

// fakeTrustClock is a trust's clock that moves only when the lock sleeps, so a wait that does
// not sleep never ends and a test's bound catches it; onSleep runs at each sleep, as a live
// holder of the lock refreshes its time.
type fakeTrustClock struct {
	at      time.Time
	slept   int
	jumped  time.Duration
	onSleep func(now time.Time)
}

func (f *fakeTrustClock) clock() trustClock {
	return trustClock{now: func() time.Time { return f.at.Add(f.jumped) },
		sleep: func(d time.Duration) {
			f.slept++
			f.at = f.at.Add(d)

			if f.onSleep != nil {
				f.onSleep(f.at)
			}
		}}
}

// refreshing is an onSleep that keeps lock's time at the clock's now, as a live holder of
// Claude Code's lock does (2.1.331 sets its lock's time as it holds it, measured 2026-12-05).
func refreshing(t *testing.T, lock string) func(time.Time) {
	t.Helper()

	return func(now time.Time) {
		if err := os.Chtimes(lock, now, now); err != nil {
			t.Errorf("refresh the held lock: %v", err)
		}
	}
}

// configOf is dir's .claude.json decoded, failing the test when it is not one object.
func configOf(t *testing.T, dir string) map[string]any {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, claudeConfigName))
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("the written .claude.json is not one object: %v", err)
	}

	return got
}

// trustedIn is the projects members of got that hold hasTrustDialogAccepted true.
func trustedIn(t *testing.T, got map[string]any) []string {
	t.Helper()

	projects, ok := got["projects"].(map[string]any)
	if !ok {
		t.Fatalf("the written .claude.json's projects is %T, not an object", got["projects"])
	}

	var trusted []string

	for path, entry := range projects {
		if e, ok := entry.(map[string]any); ok && e["hasTrustDialogAccepted"] == true {
			trusted = append(trusted, path)
		}
	}

	slices.Sort(trusted)

	return trusted
}

// A FRESH HOME IS GIVEN THE TRUST OF ITS CHECKOUT AND NOTHING WIDER: the file holds exactly one
// trusted path, the checkout's, the owner's alone (0600), and the lock is let go.
func TestAFreshHomeTrustsExactlyItsCheckout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock)
	if err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want a write", wrote, err)
	}

	if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{trustedCheckout}) {
		t.Errorf("trusted %q, want exactly %q", got, trustedCheckout)
	}

	st, err := os.Stat(filepath.Join(dir, claudeConfigName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("a new .claude.json is %v, %v; want 0600", st.Mode().Perm(), err)
	}

	if _, err := os.Stat(filepath.Join(dir, claudeConfigName+".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lock is left behind: %v", err)
	}
}

// A HOME'S OTHER STATE IS KEPT BYTE FOR BYTE: every member billet does not write keeps its
// value's bytes (a number past float64's integers, escapes, characters an HTML-escaping encoder
// would rewrite), another project's entry and an entry's other members keep theirs, and the
// file's own mode stays.
func TestATrustKeepsEverythingElseTheHomeHolds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	members := []string{
		`"hasCompletedOnboarding":true`,
		`"oauthAccount":{"emailAddress":"a<b>&c","note":"q\"u\\ote\nline "}`,
		`"numStartups":12345678901234567890123`,
		`"ratio":1.000000000000000000001`,
	}
	before := `{` + strings.Join(members, ",") + `,"projects":{"/work/acme/other":{"hasTrustDialogAccepted":true,` +
		`"allowedTools":["x"]},"/work/acme/test":{"history":[{"display":"hi"}],"hasTrustDialogAccepted":false}}}`

	if err := os.WriteFile(filepath.Join(dir, claudeConfigName), []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock); err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want a write", wrote, err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, claudeConfigName))
	if err != nil {
		t.Fatal(err)
	}

	// EACH MEMBER'S VALUE, compacted, is in the file as it was written.
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		t.Fatalf("the written file is not JSON: %v", err)
	}

	// ANOTHER PROJECT'S ENTRY IS ITS OWN BYTES, its members' order among them.
	for _, m := range append(members, `"/work/acme/other":{"hasTrustDialogAccepted":true,"allowedTools":["x"]}`,
		`"/work/acme/test":{"hasTrustDialogAccepted":true,"history":[{"display":"hi"}]}`) {
		if !strings.Contains(compact.String(), m) {
			t.Errorf("the merged file does not hold %s as written:\n%s", m, compact.String())
		}
	}

	if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{"/work/acme/other", trustedCheckout}) {
		t.Errorf("trusted %q, want the other project's and the checkout's", got)
	}

	if st, err := os.Stat(filepath.Join(dir, claudeConfigName)); err != nil || st.Mode().Perm() != 0o640 {
		t.Errorf("the file's mode is %v, %v; want its own 0640", st.Mode().Perm(), err)
	}
}

// A CHECKOUT ALREADY TRUSTED IS NOT WRITTEN AGAIN: the file's bytes and its inode stay.
func TestAnAlreadyTrustedCheckoutWritesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	before := []byte(`{"projects": {"/work/acme/test": {"hasTrustDialogAccepted": true}}, "z": 1}`)

	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}

	was, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock); err != nil || wrote {
		t.Fatalf("trustCheckout = %t, %v; want nothing written", wrote, err)
	}

	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, before) {
		t.Errorf("an already trusted file was rewritten: %s, %v", after, err)
	}

	if now, err := os.Stat(path); err != nil || !os.SameFile(was, now) {
		t.Errorf("an already trusted file was replaced: %v", err)
	}
}

// WHAT BILLET CANNOT MERGE INTO WITHOUT CHANGING IT IS LEFT AS IT IS: a file that is not one
// object, whose projects or whose checkout's entry is not an object, that carries a second
// value, names a member twice, or names one Go reads as other than it is written, or that is
// there and empty, is answered and never overwritten.
func TestAHomeBilletCannotMergeIntoIsNeverOverwritten(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"not json":                           `{"projects":`,
		"an array":                           `[]`,
		"null":                               `null`,
		"a string":                           `"x"`,
		"empty":                              ``,
		"whitespace":                         " \n\t",
		"a byte order mark":                  "\ufeff{}",
		"projects a list":                    `{"projects":[]}`,
		"projects null":                      `{"projects":null}`,
		"the entry a string":                 `{"projects":{"/work/acme/test":"yes"}}`,
		"the entry null":                     `{"projects":{"/work/acme/test":null}}`,
		"two values":                         `{} {}`,
		"an object then text":                `{"a":1} x`,
		"a top member twice":                 `{"a":1,"a":2}`,
		"a project twice":                    `{"projects":{"/work/x/y":{},"/work/x/y":{"k":1}}}`,
		"an entry's member twice":            `{"projects":{"/work/acme/test":{"k":1,"k":2}}}`,
		"a lone surrogate's name":            `{"\ud800":1,"�":2}`,
		"a lone surrogate's project":         `{"projects":{"/work/\ud800":{}}}`,
		"a name of bytes that are not UTF-8": "{\"\xff\":1}",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigName)

			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock)
			if !errors.Is(err, errTrustUnreadable) || wrote {
				t.Fatalf("trustCheckout = %t, %v; want errTrustUnreadable and nothing written", wrote, err)
			}

			if after, err := os.ReadFile(path); err != nil || string(after) != body {
				t.Errorf("the file was changed to %q, %v", after, err)
			}
		})
	}
}

// A FILE THAT APPEARS WHILE A TRUST WRITES ONE FOR A HOME THAT HAD NONE IS KEPT: an absent file
// is published without replacing whatever is at its name by then.
func TestAFileThatAppearedMeanwhileIsKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)

	merged, changed, err := withTrust(nil, false, trustedCheckout)
	if err != nil || !changed {
		t.Fatalf("withTrust of an absent file = %t, %v", changed, err)
	}

	// WHAT trustCheckout's absent branch publishes with, over a name taken meanwhile.
	if err := os.WriteFile(path, []byte(`{"theirs":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := installFor(false)(dir, claudeConfigName, 0o600, func(w io.Writer) error {
		_, err := w.Write(merged)

		return err
	}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publishing over a file that appeared = %v, want an error matching os.ErrExist", err)
	}

	if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"theirs":1}` {
		t.Errorf("the file that appeared was replaced: %q, %v", raw, err)
	}
}

// A MERGE THAT WOULD GROW THE FILE PAST WHAT A TRUST READS IS NOT WRITTEN, so no start after it
// refuses a file billet wrote.
func TestAMergePastTheBoundIsNotWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	body := `{"pad":"` + strings.Repeat("x", maxClaudeConfig-12) + `"}`

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock); err == nil || wrote {
		t.Fatalf("trustCheckout past the bound = %t, %v; want a refusal", wrote, err)
	}

	if st, err := os.Stat(path); err != nil || st.Size() != int64(len(body)) {
		t.Errorf("the file was changed: %v", err)
	}
}

// A LINK AT THE FILE IS NEVER FOLLOWED, nor replaced: the start answers it, and what the link
// names is untouched.
func TestALinkedClaudeConfigIsRefused(t *testing.T) {
	t.Parallel()

	dir, elsewhere := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "real.json")

	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(dir, claudeConfigName)); err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrustClock); err == nil || wrote {
		t.Fatalf("trustCheckout through a link = %t, %v; want a refusal", wrote, err)
	}

	if raw, err := os.ReadFile(target); err != nil || string(raw) != `{}` {
		t.Errorf("the link's target was changed: %q, %v", raw, err)
	}

	if st, err := os.Lstat(filepath.Join(dir, claudeConfigName)); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v", err)
	}
}

// ONLY A CHECKOUT'S PATH IS TRUSTED: a parent, the root, a path outside /work, one not clean or
// one with an upper-case letter writes nothing.
func TestOnlyACheckoutsPathIsTrusted(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/", "/work", "/work/acme", "/work/acme/test/sub", "/home/runner/acme/test",
		"/work/acme/../test", "/work/acme/./test", "/work/./test", "/work/../test", "/work/acme/..", "/work/acme/.",
		"/work/Acme/test", "work/acme/test", "/work/acme/test/", ""} {
		dir := t.TempDir()

		if wrote, err := trustCheckout(dir, path, realTrustClock); !errors.Is(err, errTrustNotCheckout) || wrote {
			t.Errorf("trustCheckout(%q) = %t, %v; want errTrustNotCheckout", path, wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("trustCheckout(%q) wrote a file", path)
		}
	}
}

// CLAUDE CODE'S LOCK IS TAKEN AS 2.1.331 TAKES IT, AND NEVER WRITTEN WITHOUT: a lock held fresh
// is waited for, sleeping between asks, up to trustLockWait and then refused, its holder's left
// in place and the file untouched; one older than trustLockStale is broken and taken; a stale
// one that will not go, or anything at its name that is not a directory, is waited out the same
// way and left as it is; and a mkdir that fails otherwise is said at once.
func TestClaudeCodesLockIsTakenAsItTakesIt(t *testing.T) {
	t.Parallel()

	waitedOut := func(t *testing.T, lock string, onSleep func(time.Time)) {
		t.Helper()

		f := &fakeTrustClock{at: time.Now(), onSleep: onSleep}
		start := f.at

		unlock, err := lockClaudeConfig(lock, f.clock())
		if !errors.Is(err, errTrustLockHeld) || unlock != nil {
			t.Fatalf("a lock held by another = %v; want errTrustLockHeld and no unlock", err)
		}

		if waited := f.at.Sub(start); waited < trustLockWait || waited > trustLockWait+trustLockPoll {
			t.Errorf("the lock was waited for %s, want %s", waited, trustLockWait)
		}

		if want := int(trustLockWait / trustLockPoll); f.slept != want {
			t.Errorf("the wait slept %d times, want %d: it does not wait between asks", f.slept, want)
		}
	}

	t.Run("fresh", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		lock := filepath.Join(dir, claudeConfigName+".lock")

		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		// ITS HOLDER KEEPS IT FRESH as the wait goes on.
		waitedOut(t, lock, refreshing(t, lock))

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a fresh lock held by another was removed: %v", err)
		}

		// AND THE WHOLE TRUST WRITES NOTHING BEHIND IT.
		f := &fakeTrustClock{at: time.Now(), onSleep: refreshing(t, lock)}
		if wrote, err := trustCheckout(dir, trustedCheckout, f.clock()); !errors.Is(err, errTrustLockHeld) || wrote {
			t.Errorf("trustCheckout behind a held lock = %t, %v; want errTrustLockHeld", wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a trust wrote behind a lock held by another: %v", err)
		}
	})

	t.Run("stale", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		old := time.Now().Add(-trustLockStale - time.Second)
		if err := os.Chtimes(lock, old, old); err != nil {
			t.Fatal(err)
		}

		unlock, err := lockClaudeConfig(lock, realTrustClock)
		if err != nil {
			t.Fatalf("a stale lock was not broken and taken: %v", err)
		}

		if st, err := os.Stat(lock); err != nil || !st.IsDir() || !st.ModTime().After(old.Add(time.Second)) {
			t.Fatalf("a stale lock was not broken and taken: %v", err)
		}

		unlock()

		if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a lock taken was not let go: %v", err)
		}
	})

	t.Run("stale and not removable", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(lock, "held"), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(lock, old, old); err != nil {
			t.Fatal(err)
		}

		waitedOut(t, lock, nil)

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a stale lock that would not go is gone: %v", err)
		}
	})

	// AN OLD FILE, AND A LINK TO A DIRECTORY, at the lock's name: neither is a lock to break.
	for name, place := range map[string]func(string) error{
		"a file at its name": func(p string) error {
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				return err
			}

			old := time.Now().Add(-time.Hour)

			return os.Chtimes(p, old, old)
		},
		"a link at its name": func(p string) error { return os.Symlink(filepath.Dir(p), p) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "x.lock")
			if err := place(lock); err != nil {
				t.Fatal(err)
			}

			waitedOut(t, lock, nil)

			if _, err := os.Lstat(lock); err != nil {
				t.Errorf("what was at the lock's name was removed: %v", err)
			}
		})
	}

	t.Run("no directory to lock in", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "missing", "x.lock")

		if unlock, err := lockClaudeConfig(lock, realTrustClock); err == nil || errors.Is(err, errTrustLockHeld) ||
			unlock != nil {
			t.Errorf("a lock in no directory = %v; want the mkdir's own error, at once", err)
		}
	})
}

// LETTING GO REMOVES ONLY THE LOCK A TRUST TOOK: one another put at the name meanwhile (it broke
// this one, and took the name) stays, and so does the trust's own once it has held it as long as
// Claude Code calls a lock stale.
func TestLettingGoRemovesOnlyTheLockItTook(t *testing.T) {
	t.Parallel()

	t.Run("replaced", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")

		unlock, err := lockClaudeConfig(lock, realTrustClock)
		if err != nil {
			t.Fatal(err)
		}

		// ANOTHER BREAKS IT AND TAKES THE NAME.
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}

		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		unlock()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("letting go removed another's lock: %v", err)
		}
	})

	t.Run("held past stale", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := &fakeTrustClock{at: time.Now()}

		unlock, err := lockClaudeConfig(lock, f.clock())
		if err != nil {
			t.Fatal(err)
		}

		f.jumped = trustLockStale

		unlock()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("letting go of a lock held past stale removed it: %v", err)
		}
	})
}

// AN ATTEMPT WITH A HOME RECORDS THE TRUST BEFORE IT BEGINS: one that could not is said and goes
// on, unless it is unattended, when it begins nothing; one without a home asks nothing.
func TestAnAttemptRecordsTheTrustBeforeItBegins(t *testing.T) {
	t.Parallel()

	failed := errors.New("the home could not be written")

	for _, tc := range []struct {
		name      string
		c         agentStartConfig
		trustErr  error
		wantAsked bool
		wantErr   bool
		wantSaid  bool
	}{
		{name: "no home", c: agentStartConfig{prompt: "p"}, trustErr: failed},
		{name: "a home, recorded", c: agentStartConfig{home: true, prompt: "p"}, wantAsked: true},
		{name: "attended, not recorded", c: agentStartConfig{home: true}, trustErr: failed, wantAsked: true,
			wantSaid: true},
		{name: "a scheduled begin, not recorded", c: agentStartConfig{home: true, prompt: "p"}, trustErr: failed,
			wantAsked: true, wantErr: true},
		{name: "a scheduled resume in Claude Code's default mode, not recorded",
			c:        agentStartConfig{home: true, resume: true, conversation: "c", scheduled: true},
			trustErr: failed, wantAsked: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				asked bool
				said  bytes.Buffer
			)

			err := trustBefore(t.Context(), tc.c, agentUser{}, &said,
				func(context.Context, agentStartConfig, agentUser) error {
					asked = true

					return tc.trustErr
				})

			if asked != tc.wantAsked || (err != nil) != tc.wantErr || (said.Len() > 0) != tc.wantSaid {
				t.Errorf("trustBefore asked %t, answered %v, said %q; want asked %t, an error %t, said %t", asked, err,
					said.String(), tc.wantAsked, tc.wantErr, tc.wantSaid)
			}

			if tc.wantErr && !errors.Is(err, failed) {
				t.Errorf("trustBefore answered %v, want the trust's own error", err)
			}
		})
	}
}

// A START IS UNATTENDED WHEN IT IS A SCHEDULED RUN'S: its begin, which carries its prompt, or a
// restart of it, which keeps its mode and drops its prompt, recorded scheduled from its request
// even in Claude Code's default mode, which names none.
func TestAScheduledRunsStartIsUnattended(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		req  agentRequest
		want bool
	}{
		{agentRequest{Checkout: "/work/a/b", Name: "n"}, false},
		{agentRequest{Conversation: "c", Resume: true}, false},
		{agentRequest{Conversation: "c", Prompt: "p"}, true},
		{agentRequest{Conversation: "c", Prompt: "p", PermissionMode: "auto"}, true},
		{agentRequest{Conversation: "c", Resume: true, PermissionMode: "auto"}, true},
	} {
		var c agentStartConfig
		takeRequest(&c, tc.req)

		if got := c.unattended(); got != tc.want {
			t.Errorf("a start of %+v is unattended %t, want %t", tc.req, got, tc.want)
		}

		// A RESTART DROPS ITS PROMPT AND KEEPS WHAT IT WAS.
		c.prompt = ""
		if got := c.unattended(); got != tc.want {
			t.Errorf("a restart of %+v is unattended %t, want %t", tc.req, got, tc.want)
		}
	}
}

// THE START RUNS THE TRUST AS THE ACCOUNT, through this binary's own subcommand, from an
// environment of its own: never root writing into the owner's home.
func TestTheTrustRunsAsTheAccount(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{billet: "/usr/libexec/billet/billet", checkout: trustedCheckout}
	account := agentUser{name: "runner", home: "/home/runner", uid: 1001, gid: 1001, groups: []uint32{1001, 27}}

	cmd := trustCommand(t.Context(), c, account)

	if want := []string{"/usr/libexec/billet/billet", "guest", "agent", "trust", "--config",
		"/var/lib/billet/home/claude", "--checkout", trustedCheckout}; !slices.Equal(cmd.Args, want) {
		t.Errorf("the trust runs %q, want %q", cmd.Args, want)
	}

	cred := cmd.SysProcAttr.Credential
	if cred == nil || cred.Uid != 1001 || cred.Gid != 1001 || !slices.Equal(cred.Groups, []uint32{1001, 27}) {
		t.Errorf("the trust runs as %+v, want the account", cred)
	}

	if cmd.Dir != "/" || !slices.Equal(cmd.Env, []string{agentPath, "HOME=/home/runner", "LANG=C.UTF-8"}) {
		t.Errorf("the trust runs in %q with %q, want / and an environment of its own", cmd.Dir, cmd.Env)
	}
}

// WHAT THE ACCOUNT'S TRUST SAYS IS KEPT BOUNDED, however much it writes.
func TestTheTrustsWordsAreBounded(t *testing.T) {
	t.Parallel()

	b := &cappedBuffer{limit: 8}

	for range 3 {
		if n, err := b.Write([]byte("0123456789")); n != 10 || err != nil {
			t.Fatalf("Write = %d, %v; want every byte taken", n, err)
		}
	}

	// NOR BY ANY OTHER WAY TO WRITE: io.WriteString takes a WriteString where there is one.
	if _, err := io.WriteString(b, "abcdefghij"); err != nil {
		t.Fatal(err)
	}

	if b.String() != "01234567" {
		t.Errorf("kept %q, want the first 8 bytes alone", b.String())
	}
}

// EVERY ATTEMPT WITH A HOME RECORDS THE TRUST BEFORE IT BEGINS, the fallback resume a begin that
// ended at once makes among them, as the account (#1520); and the start takes whether it is
// scheduled from its request.
func TestEveryAttemptRecordsTheTrustBeforeItBegins(t *testing.T) {
	t.Parallel()

	start := bodyOf(t, "agent.go", "func startAdmitted(")

	launch := strings.Index(start, "startAndWatch(c, func(c agentStartConfig) (string, error) {")
	trust := strings.Index(start, "if err := trustBefore(ctx, c, account, env.Stderr, trustAsAccount); err != nil "+
		"{\n\t\t\treturn \"\", err\n\t\t}")
	begin := strings.Index(start, "attempt, err := beginAttempt(ctx, c, env.Stderr)")

	if launch < 0 || trust < 0 || begin < 0 || launch > trust || trust > begin {
		t.Errorf("startAdmitted's launch does not record the trust before each attempt begins (launch %d, trust "+
			"%d, begin %d)", launch, trust, begin)
	}

	read := bodyOf(t, "agent.go", "func readAgentRequest(")
	if !strings.Contains(read, "takeRequest(c, req)") {
		t.Errorf("readAgentRequest does not take the request, and whether it is scheduled, through takeRequest:\n%s",
			read)
	}

	dispatch := bodyOf(t, "agent.go", "func agent(")
	if !strings.Contains(dispatch, "case \"trust\":\n\t\t\treturn agentTrust(env, args[1:])") {
		t.Errorf("billet guest agent has no trust subcommand:\n%s", dispatch)
	}
}
