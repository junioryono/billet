package guest

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const trustedCheckout = "/work/acme/test"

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
// trusted path, the checkout's, the owner's alone (0600).
func TestAFreshHomeTrustsExactlyItsCheckout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	wrote, err := trustCheckout(dir, trustedCheckout, time.Now)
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

// A HOME'S OTHER STATE IS KEPT: every member billet does not write keeps its value, another
// project's entry included, an entry's other members, and characters an HTML-escaping encoder
// would rewrite; the file's own mode stays.
func TestATrustKeepsEverythingElseTheHomeHolds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	before := `{"hasCompletedOnboarding":true,"oauthAccount":{"emailAddress":"a<b>&c"},"numStartups":7,` +
		`"projects":{"/work/acme/other":{"hasTrustDialogAccepted":true,"allowedTools":["x"]},` +
		`"/work/acme/test":{"history":[{"display":"hi"}],"hasTrustDialogAccepted":false}}}`

	if err := os.WriteFile(filepath.Join(dir, claudeConfigName), []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, time.Now); err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want a write", wrote, err)
	}

	// WHAT THE FILE SHOULD HOLD: the same document with the one key set, compared as decoded
	// JSON re-encoded with sorted keys.
	after := strings.Replace(before, `"hasTrustDialogAccepted":false`, `"hasTrustDialogAccepted":true`, 1)

	var want map[string]any
	if err := json.Unmarshal([]byte(after), &want); err != nil {
		t.Fatal(err)
	}

	gotJSON, err := json.Marshal(configOf(t, dir))
	if err != nil {
		t.Fatal(err)
	}

	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(gotJSON, wantJSON) {
		t.Errorf("the merged file is\n%s\nwant\n%s", gotJSON, wantJSON)
	}

	raw, err := os.ReadFile(filepath.Join(dir, claudeConfigName))
	if err != nil || !strings.Contains(string(raw), `a<b>&c`) {
		t.Errorf("a string's characters were rewritten: %s", raw)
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

	if wrote, err := trustCheckout(dir, trustedCheckout, time.Now); err != nil || wrote {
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

// WHAT BILLET CANNOT MERGE INTO IS LEFT AS IT IS: a file that is not one object, whose projects
// or whose checkout's entry is not an object, or that carries a second value, is answered and
// never overwritten.
func TestAHomeBilletCannotMergeIntoIsNeverOverwritten(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"not json":            `{"projects":`,
		"an array":            `[]`,
		"null":                `null`,
		"projects a list":     `{"projects":[]}`,
		"projects null":       `{"projects":null}`,
		"the entry a string":  `{"projects":{"/work/acme/test":"yes"}}`,
		"the entry null":      `{"projects":{"/work/acme/test":null}}`,
		"two values":          `{} {}`,
		"an object then text": `{"a":1} x`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigName)

			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			wrote, err := trustCheckout(dir, trustedCheckout, time.Now)
			if !errors.Is(err, errTrustUnreadable) || wrote {
				t.Fatalf("trustCheckout = %t, %v; want errTrustUnreadable and nothing written", wrote, err)
			}

			if after, err := os.ReadFile(path); err != nil || string(after) != body {
				t.Errorf("the file was changed to %q, %v", after, err)
			}
		})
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

	if wrote, err := trustCheckout(dir, trustedCheckout, time.Now); err == nil || wrote {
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

		if wrote, err := trustCheckout(dir, path, time.Now); !errors.Is(err, errTrustNotCheckout) || wrote {
			t.Errorf("trustCheckout(%q) = %t, %v; want errTrustNotCheckout", path, wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("trustCheckout(%q) wrote a file", path)
		}
	}
}

// CLAUDE CODE'S LOCK IS TAKEN AS 2.1.331 TAKES IT: a lock held fresh is waited for no longer
// than trustLockWait and left in place, one older than trustLockStale is broken, and anything
// at its name that is not a directory is never removed.
func TestClaudeCodesLockIsTakenAsItTakesIt(t *testing.T) {
	t.Parallel()

	t.Run("fresh", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		clock := start
		now := func() time.Time { clock = clock.Add(trustLockPoll); return clock }

		unlock := lockClaudeConfig(lock, now)
		unlock()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a fresh lock held by another was removed: %v", err)
		}

		if waited := clock.Sub(start); waited < trustLockWait || waited > trustLockWait+time.Second {
			t.Errorf("a fresh lock was waited for %s, want about %s", waited, trustLockWait)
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

		unlock := lockClaudeConfig(lock, time.Now)

		st, err := os.Stat(lock)
		if err != nil || !st.IsDir() || !st.ModTime().After(old.Add(time.Second)) {
			t.Fatalf("a stale lock was not broken and taken: %v", err)
		}

		unlock()

		if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a lock taken was not let go: %v", err)
		}
	})

	t.Run("stale and not removable", func(t *testing.T) {
		t.Parallel()

		// A STALE LOCK THAT WILL NOT GO (here, not empty) is waited out no longer than a held
		// one, never retried at once for good, and left as it is.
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

		start := time.Now()
		clock := start

		lockClaudeConfig(lock, func() time.Time { clock = clock.Add(trustLockPoll); return clock })()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a stale lock that would not go is gone: %v", err)
		}

		if waited := clock.Sub(start); waited < trustLockWait || waited > trustLockWait+time.Second {
			t.Errorf("a stale lock that would not go was waited for %s, want about %s", waited, trustLockWait)
		}
	})

	t.Run("a file at its name", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(lock, old, old); err != nil {
			t.Fatal(err)
		}

		clock := time.Now()
		lockClaudeConfig(lock, func() time.Time { clock = clock.Add(trustLockPoll); return clock })()

		if st, err := os.Lstat(lock); err != nil || !st.Mode().IsRegular() {
			t.Errorf("a file at the lock's name was removed: %v", err)
		}
	})
}

// A START IS UNATTENDED WHEN IT IS A SCHEDULED RUN'S: its begin, which carries its prompt, or
// its supervisor's resume of it, which keeps its mode and drops its prompt.
func TestAScheduledRunsStartIsUnattended(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		c    agentStartConfig
		want bool
	}{
		{agentStartConfig{}, false},
		{agentStartConfig{conversation: "c", resume: true}, false},
		{agentStartConfig{prompt: "p"}, true},
		{agentStartConfig{prompt: "p", permissionMode: "auto"}, true},
		{agentStartConfig{resume: true, permissionMode: "auto"}, true},
	} {
		if got := tc.c.unattended(); got != tc.want {
			t.Errorf("%+v.unattended() = %t, want %t", tc.c, got, tc.want)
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

// THE START RECORDS THE TRUST BEFORE THE AGENT'S SESSION, WITH A HOME ALONE, and a scheduled
// run's start that could not record it starts no agent, which would wait at the dialog for
// nobody (#1520).
func TestTheStartRecordsTheTrustBeforeItsSession(t *testing.T) {
	t.Parallel()

	start := bodyOf(t, "agent.go", "func startAdmitted(")

	trust, session := strings.Index(start, "trustAsAccount(ctx, c, account)"), strings.Index(start, "startAndWatch(")
	if trust < 0 || session < 0 || trust > session {
		t.Fatalf("startAdmitted does not record the trust before its session (trust %d, session %d)", trust,
			session)
	}

	if !strings.Contains(start, "if c.home {\n\t\tif err := trustAsAccount(ctx, c, account)") {
		t.Errorf("startAdmitted records the trust other than for a start with a home:\n%s", start)
	}

	if !strings.Contains(start[trust:session], "if c.unattended() {") {
		t.Errorf("startAdmitted starts a scheduled run's agent whose trust could not be recorded:\n%s",
			start[trust:session])
	}

	dispatch := bodyOf(t, "agent.go", "func agent(")
	if !strings.Contains(dispatch, "case \"trust\":\n\t\t\treturn agentTrust(env, args[1:])") {
		t.Errorf("billet guest agent has no trust subcommand:\n%s", dispatch)
	}
}
