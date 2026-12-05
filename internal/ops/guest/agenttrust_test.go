package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const trustedCheckout = "/work/acme/test"

// realTrust is the options a deployment's trust runs with.
var realTrust = trustOptions{clock: realTrustClock}

// fakeTrustClock is a trust's clock that moves only when the lock sleeps or a test jumps it, so a
// wait that does not sleep never ends and a test's bound catches it; onSleep runs at each sleep,
// as a live holder of the lock sets its time.
type fakeTrustClock struct {
	at      time.Time
	slept   int
	onSleep func(now time.Time)
}

func (f *fakeTrustClock) clock() trustClock {
	return trustClock{now: func() time.Time { return f.at },
		sleep: func(d time.Duration) {
			f.slept++
			f.at = f.at.Add(d)

			if f.onSleep != nil {
				f.onSleep(f.at)
			}
		}}
}

// refreshing is an onSleep that sets lock's time to the clock's now, as a live holder of Claude
// Code's lock does (2.1.331 sets its lock's time as it holds it, measured 2026-12-05).
func refreshing(t *testing.T, lock string) func(time.Time) {
	t.Helper()

	return func(now time.Time) {
		if err := os.Chtimes(lock, now, now); err != nil {
			t.Errorf("refresh the held lock: %v", err)
		}
	}
}

// writeMode writes body at path with exactly mode, whatever the umask: never an executable, so
// it writes at a constant mode and sets mode after.
func writeMode(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()

	if mode&0o111 != 0 {
		t.Fatalf("writeMode writes no executable, and was asked %v", mode)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// modeAt is path's permission bits, failing the test when it cannot be read.
func modeAt(t *testing.T, path string) os.FileMode {
	t.Helper()

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return st.Mode().Perm()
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

// replaceFile puts body at path as Claude Code writes it: a new file renamed over the name.
func replaceFile(t *testing.T, path, body string) {
	t.Helper()

	tmp := path + ".other"
	writeMode(t, tmp, body, 0o600)

	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// A FRESH HOME IS GIVEN THE TRUST OF ITS CHECKOUT AND NOTHING WIDER: the file holds exactly one
// trusted path, the checkout's, the owner's alone (0600), and the lock is let go.
func TestAFreshHomeTrustsExactlyItsCheckout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	wrote, err := trustCheckout(dir, trustedCheckout, realTrust)
	if err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want a write", wrote, err)
	}

	if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{trustedCheckout}) {
		t.Errorf("trusted %q, want exactly %q", got, trustedCheckout)
	}

	if mode := modeAt(t, filepath.Join(dir, claudeConfigName)); mode != 0o600 {
		t.Errorf("a new .claude.json is %v, want 0600", mode)
	}

	if _, err := os.Stat(filepath.Join(dir, claudeConfigName+".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lock is left behind: %v", err)
	}
}

// A HOME'S OTHER STATE IS KEPT BYTE FOR BYTE: every member billet does not write keeps its
// value's bytes (a number past float64's integers, escapes, characters an HTML-escaping encoder
// would rewrite), another project's entry keeps its own, members' order among them, and the
// file's own mode stays.
func TestATrustKeepsEverythingElseTheHomeHolds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	members := []string{
		`"hasCompletedOnboarding":true`,
		`"oauthAccount":{"emailAddress":"a<b>&c","note":"q\"u\\ote\nline "}`,
		`"numStartups":12345678901234567890123`,
		`"ratio":1.000000000000000000001`,
		`"/work/acme/other":{"hasTrustDialogAccepted":true,"allowedTools":["x"]}`,
	}
	before := `{` + members[0] + `, "oauthAccount": {"emailAddress":"a<b>&c","note":"q\"u\\ote\nline "},` +
		members[2] + `,` + members[3] + `,"projects":{` + members[4] +
		`,"/work/acme/test":{"history":[{"display":"hi"}],"hasTrustDialogAccepted":false}}}`

	writeMode(t, path, before, 0o640)

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrust); err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want a write", wrote, err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range append(members, `"/work/acme/test":{"hasTrustDialogAccepted":true,"history":[{"display":"hi"}]}`) {
		if !strings.Contains(string(raw), m) {
			t.Errorf("the merged file does not hold %s as written:\n%s", m, raw)
		}
	}

	if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{"/work/acme/other", trustedCheckout}) {
		t.Errorf("trusted %q, want the other project's and the checkout's", got)
	}

	if mode := modeAt(t, path); mode != 0o640 {
		t.Errorf("the file's mode is %v, want its own 0640", mode)
	}
}

// A CHECKOUT ALREADY TRUSTED IS NOT WRITTEN AGAIN: the file's bytes and its inode stay.
func TestAnAlreadyTrustedCheckoutWritesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	before := `{"projects": {"/work/acme/test": {"hasTrustDialogAccepted": true}}, "z": 1}`

	writeMode(t, path, before, 0o600)

	was, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrust); err != nil || wrote {
		t.Fatalf("trustCheckout = %t, %v; want nothing written", wrote, err)
	}

	if after, err := os.ReadFile(path); err != nil || string(after) != before {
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

			writeMode(t, path, body, 0o600)

			wrote, err := trustCheckout(dir, trustedCheckout, realTrust)
			if !errors.Is(err, errTrustUnreadable) || wrote {
				t.Fatalf("trustCheckout = %t, %v; want errTrustUnreadable and nothing written", wrote, err)
			}

			if after, err := os.ReadFile(path); err != nil || string(after) != body {
				t.Errorf("the file was changed to %q, %v", after, err)
			}
		})
	}
}

// A FILE THAT CHANGED BETWEEN THE READ AND THE PUBLISH IS MERGED INTO AGAIN, NEVER OVERWRITTEN:
// a write of Claude Code's (or a file that appeared where none was) is kept beside the trust;
// one that came already trusted is not written over; and a file that keeps changing is given
// up on, its last writer's kept.
func TestAFileThatChangedUnderTheTrustIsMergedIntoAgain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, before string
		// changeOn are the tries before whose publish another writer replaces the file with
		// theirs.
		changeOn []int
		theirs   string
		wrote    bool
		wantErr  bool
		want     []string
	}{
		{name: "a present file changed", before: `{"mine":1}`, changeOn: []int{0}, theirs: `{"mine":1,"theirs":2}`,
			wrote: true, want: []string{`"theirs":2`, `"mine":1`, `"hasTrustDialogAccepted":true`}},
		{name: "an absent file appeared", changeOn: []int{0}, theirs: `{"theirs":2}`, wrote: true,
			want: []string{`"theirs":2`, `"hasTrustDialogAccepted":true`}},
		{name: "it appeared trusted already", changeOn: []int{0},
			theirs: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}},"theirs":2}`,
			want:   []string{`"theirs":2`, `"hasTrustDialogAccepted":true`}},
		{name: "it keeps changing", before: `{"mine":1}`, changeOn: []int{0, 1, 2}, theirs: `{"theirs":3}`,
			wantErr: true, want: []string{`{"theirs":3}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigName)

			if tc.before != "" {
				writeMode(t, path, tc.before, 0o600)
			}

			o := realTrust
			o.beforePublish = func(try int) {
				if slices.Contains(tc.changeOn, try) {
					// A NEW FILE OF THEIRS, its time apart from the one read.
					replaceFile(t, path, tc.theirs)

					if err := os.Chtimes(path, time.Now().Add(time.Duration(try+1)*time.Second),
						time.Now().Add(time.Duration(try+1)*time.Second)); err != nil {
						t.Fatal(err)
					}
				}
			}

			wrote, err := trustCheckout(dir, trustedCheckout, o)
			if wrote != tc.wrote || (err != nil) != tc.wantErr {
				t.Fatalf("trustCheckout = %t, %v; want wrote %t and an error %t", wrote, err, tc.wrote, tc.wantErr)
			}

			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			for _, w := range tc.want {
				if !strings.Contains(string(raw), w) {
					t.Errorf("the file holds %s, want %s in it", raw, w)
				}
			}

			if tc.wantErr && strings.Contains(string(raw), "hasTrustDialogAccepted") {
				t.Errorf("a trust that gave up wrote over its last writer's file: %s", raw)
			}
		})
	}
}

// A TRUST WHOSE LOCK IS NO LONGER ITS OWN PUBLISHES NOTHING: neither once its hold has run past
// the time another would call it stale, nor once another has broken it and taken the name.
func TestATrustThatLostItsLockPublishesNothing(t *testing.T) {
	t.Parallel()

	for name, lose := range map[string]func(t *testing.T, f *fakeTrustClock, lock string){
		// HELD AS LONG AS ANOTHER CALLS A LOCK STALE: published under no longer, and never
		// removed, since another may have broken it by then.
		"held too long": func(_ *testing.T, f *fakeTrustClock, _ string) {
			f.at = f.at.Add(trustLockStale)
		},
		"broken and taken": func(t *testing.T, _ *fakeTrustClock, lock string) {
			t.Helper()

			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}

			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path, lock := filepath.Join(dir, claudeConfigName), filepath.Join(dir, claudeConfigName+".lock")
			writeMode(t, path, `{"mine":1}`, 0o600)

			f := &fakeTrustClock{at: time.Now()}
			o := trustOptions{clock: f.clock(), beforePublish: func(int) { lose(t, f, lock) }}

			if wrote, err := trustCheckout(dir, trustedCheckout, o); !errors.Is(err, errTrustLockLost) || wrote {
				t.Fatalf("trustCheckout with its lock lost = %t, %v; want errTrustLockLost", wrote, err)
			}

			if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"mine":1}` {
				t.Errorf("a trust that lost its lock wrote %q, %v", raw, err)
			}

			// AND WHAT IS AT THE LOCK'S NAME NOW IS LEFT: another's, or its own held too long.
			if st, err := os.Stat(lock); err != nil || !st.IsDir() {
				t.Errorf("letting go removed a lock it could not prove its own: %v", err)
			}
		})
	}
}

// A MERGE THAT WOULD GROW THE FILE PAST WHAT A TRUST READS IS NOT WRITTEN, so no start after it
// refuses a file billet wrote.
func TestAMergePastTheBoundIsNotWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	body := `{"pad":"` + strings.Repeat("x", maxClaudeConfig-12) + `"}`

	writeMode(t, path, body, 0o600)

	if wrote, err := trustCheckout(dir, trustedCheckout, realTrust); err == nil || wrote {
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

	writeMode(t, target, `{}`, 0o600)

	if err := os.Symlink(target, filepath.Join(dir, claudeConfigName)); err != nil {
		t.Fatal(err)
	}

	// REFUSED AT ITS READ, never read through and then caught at the publish.
	if wrote, err := trustCheckout(dir, trustedCheckout, realTrust); err == nil || wrote ||
		errors.Is(err, errTrustFileChanged) {
		t.Fatalf("trustCheckout through a link = %t, %v; want it refused as it is read", wrote, err)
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

		if wrote, err := trustCheckout(dir, path, realTrust); !errors.Is(err, errTrustNotCheckout) || wrote {
			t.Errorf("trustCheckout(%q) = %t, %v; want errTrustNotCheckout", path, wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("trustCheckout(%q) wrote a file", path)
		}
	}
}

// THE READ BACK IS THE VERDICT: a file holding the trust is written, even when its publish said
// it failed after its rename; one without it, or no file, is not, and says why.
func TestTheReadBackIsTheVerdict(t *testing.T) {
	t.Parallel()

	afterRename := errors.New("durablefile: cannot flush the directory")

	for _, tc := range []struct {
		name, body string
		published  error
		wrote      bool
	}{
		{name: "trusted", body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, wrote: true},
		{name: "trusted, its directory's sync failed",
			body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, published: afterRename,
			wrote: true},
		{name: "not trusted", body: `{"projects":{}}`},
		{name: "not trusted, its publish failed", body: `{"projects":{}}`, published: afterRename},
		{name: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), claudeConfigName)
			if tc.body != "" {
				writeMode(t, path, tc.body, 0o600)
			}

			wrote, err := readBack(path, trustedCheckout, tc.published)
			if wrote != tc.wrote || (err == nil) != tc.wrote {
				t.Errorf("readBack = %t, %v; want wrote %t, and an error only when not", wrote, err, tc.wrote)
			}

			if !tc.wrote && tc.published != nil && !errors.Is(err, afterRename) {
				t.Errorf("readBack dropped what the publish said: %v", err)
			}
		})
	}
}

// CLAUDE CODE'S LOCK IS TAKEN AS 2.1.331 TAKES IT, AND NEVER PUBLISHED WITHOUT: a lock its holder
// keeps setting is waited for, sleeping between asks, up to trustLockWait and then refused, and
// left; one this trust saw unchanged for trustLockStale, by its own clock and whatever its time
// says, is broken and taken; a stale one that will not go, or anything at its name that is not a
// directory, is waited out the same way and left as it is; and a mkdir that fails otherwise is
// said at once.
func TestClaudeCodesLockIsTakenAsItTakesIt(t *testing.T) {
	t.Parallel()

	waitedOut := func(t *testing.T, lock string, onSleep func(time.Time)) {
		t.Helper()

		f := &fakeTrustClock{at: time.Now(), onSleep: onSleep}
		start := f.at

		if held, err := takeClaudeLock(lock, f.clock()); !errors.Is(err, errTrustLockHeld) || held != nil {
			t.Fatalf("a lock held by another = %v; want errTrustLockHeld and nothing held", err)
		}

		if waited := f.at.Sub(start); waited < trustLockWait || waited > trustLockWait+trustLockPoll {
			t.Errorf("the lock was waited for %s, want %s", waited, trustLockWait)
		}

		if want := int(trustLockWait / trustLockPoll); f.slept != want {
			t.Errorf("the wait slept %d times, want %d: it does not wait between asks", f.slept, want)
		}
	}

	t.Run("held fresh", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		lock := filepath.Join(dir, claudeConfigName+".lock")

		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		// ITS HOLDER SETS ITS TIME as the wait goes on.
		waitedOut(t, lock, refreshing(t, lock))

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a lock held by another was removed: %v", err)
		}

		// AND THE WHOLE TRUST WRITES NOTHING BEHIND IT.
		f := &fakeTrustClock{at: time.Now(), onSleep: refreshing(t, lock)}
		if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock()}); !errors.Is(err,
			errTrustLockHeld) || wrote {
			t.Errorf("trustCheckout behind a held lock = %t, %v; want errTrustLockHeld", wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a trust wrote behind a lock held by another: %v", err)
		}
	})

	for name, age := range map[string]time.Duration{
		// STALENESS IS WHAT THIS TRUST SAW, never the lock's time against its clock: a lock dated
		// now that nobody sets again is broken once this clock says trustLockStale passed, and
		// one dated an hour ago is not broken before that.
		"left by a holder that died, dated now": 0,
		"left an hour ago":                      time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "x.lock")
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}

			stamp := time.Now().Add(-age)
			if err := os.Chtimes(lock, stamp, stamp); err != nil {
				t.Fatal(err)
			}

			f := &fakeTrustClock{at: time.Now()}
			start := f.at

			held, err := takeClaudeLock(lock, f.clock())
			if err != nil {
				t.Fatalf("a lock nobody set for %s was not broken and taken: %v", trustLockStale, err)
			}

			if waited := f.at.Sub(start); waited < trustLockStale || waited > trustLockStale+2*trustLockPoll {
				t.Errorf("a stale lock was broken after %s of this trust's clock, want %s", waited, trustLockStale)
			}

			held.release()

			if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a lock taken was not let go: %v", err)
			}
		})
	}

	t.Run("stale and not removable", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(lock, "held"), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		waitedOut(t, lock, nil)

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a stale lock that would not go is gone: %v", err)
		}
	})

	// A FILE, AND A LINK TO A DIRECTORY, at the lock's name: neither is a lock to break.
	for name, place := range map[string]func(string) error{
		"a file at its name": func(p string) error { return os.WriteFile(p, nil, 0o600) },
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

		if held, err := takeClaudeLock(lock, realTrustClock); err == nil || errors.Is(err, errTrustLockHeld) ||
			held != nil {
			t.Errorf("a lock in no directory = %v; want the mkdir's own error, at once", err)
		}
	})
}

// LETTING GO REMOVES ONLY THE LOCK A TRUST TOOK, WHILE IT IS STILL ITS OWN: one another put at the
// name meanwhile stays, and so does the trust's own once it went unset as long as another calls
// a lock stale; a lock set again as it is held is let go.
func TestLettingGoRemovesOnlyTheLockItTook(t *testing.T) {
	t.Parallel()

	t.Run("replaced", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")

		held, err := takeClaudeLock(lock, realTrustClock)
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

		held.release()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("letting go removed another's lock: %v", err)
		}
	})

	t.Run("unset past stale", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := &fakeTrustClock{at: time.Now()}

		held, err := takeClaudeLock(lock, f.clock())
		if err != nil {
			t.Fatal(err)
		}

		f.at = f.at.Add(trustLockStale)

		held.release()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("letting go of a lock unset past stale removed it: %v", err)
		}
	})

	t.Run("set again as it is held", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := &fakeTrustClock{at: time.Now()}

		held, err := takeClaudeLock(lock, f.clock())
		if err != nil {
			t.Fatal(err)
		}

		f.at = f.at.Add(trustLockStale / 2)

		if !held.held() {
			t.Fatal("a lock of its own, set within its bound, is not held")
		}

		if st, err := os.Stat(lock); err != nil || !st.ModTime().Equal(f.at.Truncate(time.Microsecond)) {
			t.Errorf("held did not set the lock's time to its clock's %s: %v", f.at, err)
		}

		f.at = f.at.Add(trustLockStale / 2)

		held.release()

		if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a lock set again as it was held was not let go: %v", err)
		}
	})
}

// AN UNATTENDED ATTEMPT RECORDS THE TRUST AND BEGINS NOTHING WITHOUT IT; AN ATTENDED ONE NEVER
// SPENDS ON IT THE TIME ITS LAUNCH AND WATCH NEED: it skips the trust, saying so, when none is
// left, bounds it otherwise, and says why one it could not record failed and goes on.
func TestAnAttemptRecordsTheTrustBeforeItBegins(t *testing.T) {
	t.Parallel()

	failed := errors.New("the home could not be written")

	for _, tc := range []struct {
		name      string
		c         agentStartConfig
		left      time.Duration // the attempt's context's time left; zero is none set
		trustErr  error
		wantAsked bool
		wantErr   bool
		wantSaid  bool
	}{
		{name: "attended, recorded", c: agentStartConfig{home: true}, wantAsked: true},
		{name: "attended, without a home, recorded", c: agentStartConfig{}, wantAsked: true},
		{name: "attended, not recorded", c: agentStartConfig{home: true}, trustErr: failed, wantAsked: true,
			wantSaid: true},
		{name: "attended, no time left for it", c: agentStartConfig{home: true}, left: trustLaunchReserve / 2,
			wantSaid: true},
		{name: "attended, time left", c: agentStartConfig{home: true}, left: trustLaunchReserve + time.Minute,
			wantAsked: true},
		{name: "a scheduled begin, not recorded", c: agentStartConfig{home: true, prompt: "p"}, trustErr: failed,
			wantAsked: true, wantErr: true},
		{name: "a scheduled begin with little time, asked all the same", c: agentStartConfig{prompt: "p"},
			left: trustLaunchReserve / 2, wantAsked: true},
		{name: "a scheduled restart in Claude Code's default mode, not recorded",
			c:        agentStartConfig{home: true, resume: true, conversation: "c", scheduled: true},
			trustErr: failed, wantAsked: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()

			if tc.left > 0 {
				var cancel context.CancelFunc

				ctx, cancel = context.WithTimeout(ctx, tc.left)
				defer cancel()
			}

			var (
				asked    bool
				bound    time.Duration
				hasBound bool
				said     bytes.Buffer
			)

			err := trustBefore(ctx, tc.c, agentUser{}, &said,
				func(ctx context.Context, _ agentStartConfig, _ agentUser) error {
					asked = true

					if deadline, ok := ctx.Deadline(); ok {
						bound, hasBound = time.Until(deadline), true
					}

					return tc.trustErr
				})

			if asked != tc.wantAsked || (err != nil) != tc.wantErr || (said.Len() > 0) != tc.wantSaid {
				t.Errorf("trustBefore asked %t, answered %v, said %q; want asked %t, an error %t, said %t", asked, err,
					said.String(), tc.wantAsked, tc.wantErr, tc.wantSaid)
			}

			if tc.wantErr && !errors.Is(err, failed) {
				t.Errorf("trustBefore answered %v, want the trust's own error", err)
			}

			// AN ATTENDED TRUST LEAVES ITS LAUNCH ITS RESERVE.
			if !tc.c.unattended() && tc.left > 0 && asked && (!hasBound || bound > tc.left-trustLaunchReserve) {
				t.Errorf("an attended trust had %s of the attempt's %s, want at most %s", bound, tc.left,
					tc.left-trustLaunchReserve)
			}
		})
	}
}

// THE TRUST IS RUN AND ITS FAILURE SAID IN ITS OWN WORDS, BOUNDED: a command that fails is an
// error carrying what it wrote, cut short; one that succeeds is none.
func TestTheTrustCommandIsRunAndItsFailureSaid(t *testing.T) {
	t.Parallel()

	command := func(script string) func(context.Context, agentStartConfig, agentUser) *exec.Cmd {
		return func(ctx context.Context, _ agentStartConfig, _ agentUser) *exec.Cmd {
			return exec.CommandContext(ctx, "/bin/sh", "-c", script)
		}
	}

	if err := trustWith(t.Context(), agentStartConfig{}, agentUser{}, command("exit 0")); err != nil {
		t.Errorf("a trust that succeeded answered %v", err)
	}

	err := trustWith(t.Context(), agentStartConfig{}, agentUser{},
		command(`echo "the lock was held" >&2; head -c 9000 /dev/zero | tr '\0' x >&2; exit 3`))
	if err == nil || !strings.Contains(err.Error(), "the lock was held") {
		t.Fatalf("a trust that failed answered %v, want its own words", err)
	}

	if len(err.Error()) > 600 {
		t.Errorf("a trust's failure is %d bytes, want it bounded", len(err.Error()))
	}
}

// WHAT THE ACCOUNT'S TRUST SAYS IS KEPT BOUNDED, however much it writes and however.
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

// A START IS UNATTENDED WHEN IT IS A SCHEDULED RUN'S: its begin, which carries its prompt, and its
// restart through restartOf, which drops the prompt and keeps its mode, recorded scheduled from its
// request even in Claude Code's default mode, which names none.
func TestAScheduledRunsStartIsUnattended(t *testing.T) {
	t.Parallel()

	c := served(t)
	a := started(t, c)
	restartFile := filepath.Join(filepath.Dir(c.state), "agent-restart")
	yes := func(os.FileInfo) bool { return true }

	if err := writeRootRecord(restartFile, agentRestart{Attempt: a.id, Request: strings.Repeat("ab", 16)}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		req  agentRequest
		want bool
	}{
		{agentRequest{Conversation: conversation}, false},
		{agentRequest{Conversation: conversation, Resume: true}, false},
		{agentRequest{Conversation: conversation, Prompt: "Fix the flaky test."}, true},
		{agentRequest{Conversation: conversation, Prompt: "Fix the flaky test.", PermissionMode: "acceptEdits"}, true},
		{agentRequest{Conversation: conversation, Resume: true, PermissionMode: "acceptEdits"}, true},
	} {
		begin := agentStartConfig{attempt: c.attempt, state: c.state}
		takeRequest(&begin, tc.req)

		if got := begin.unattended(); got != tc.want {
			t.Errorf("a start of %+v is unattended %t, want %t", tc.req, got, tc.want)
		}

		restarted, _, err := restartOf(begin, restartFile, yes)
		if err != nil {
			t.Fatalf("restartOf of %+v: %v", tc.req, err)
		}

		if restarted.prompt != "" || restarted.unattended() != tc.want {
			t.Errorf("a restart of %+v is unattended %t with prompt %q, want %t and none", tc.req,
				restarted.unattended(), restarted.prompt, tc.want)
		}
	}
}

// THE TRUST IS RECORDED WHERE THE AGENT'S CLAUDE CODE READS IT: the owner's home's claude/ where
// one is mounted, else the account's own home.
func TestTheTrustIsRecordedWhereTheAgentReadsIt(t *testing.T) {
	t.Parallel()

	account := agentUser{home: "/home/runner"}

	if got := trustConfigDir(agentStartConfig{home: true}, account); got != "/var/lib/billet/home/claude" {
		t.Errorf("with a home the trust goes to %s, want the home's claude/", got)
	}

	if got := trustConfigDir(agentStartConfig{}, account); got != "/home/runner" {
		t.Errorf("without a home the trust goes to %s, want the account's own home", got)
	}
}

// THE START RUNS THE TRUST AS THE ACCOUNT, through this binary's own subcommand, from an
// environment of its own: never root writing into the owner's home.
func TestTheTrustRunsAsTheAccount(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{billet: "/usr/libexec/billet/billet", checkout: trustedCheckout, home: true}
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

// EVERY ATTEMPT RECORDS THE TRUST BEFORE IT BEGINS, the fallback resume a begin that ended at once
// makes among them, as the account (#1520); the start takes whether it is scheduled from its
// request; and the account's trust is this binary's own command.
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

	if read := bodyOf(t, "agent.go", "func readAgentRequest("); !strings.Contains(read, "takeRequest(c, req)") {
		t.Errorf("readAgentRequest does not take the request, and whether it is scheduled, through takeRequest:\n%s",
			read)
	}

	if body := bodyOf(t, "agenttrust.go", "func trustAsAccount("); !strings.Contains(body,
		"return trustWith(ctx, c, account, trustCommand)") {
		t.Errorf("trustAsAccount does not run trustCommand:\n%s", body)
	}

	dispatch := bodyOf(t, "agent.go", "func agent(")
	if !strings.Contains(dispatch, "case \"trust\":\n\t\t\treturn agentTrust(env, args[1:])") {
		t.Errorf("billet guest agent has no trust subcommand:\n%s", dispatch)
	}
}
