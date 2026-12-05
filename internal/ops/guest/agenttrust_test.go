package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
)

const trustedCheckout = "/work/acme/test"

// fakeTrustClock is a trust's clock that moves only when the lock sleeps, when a test moves it,
// or by jumps scripted for its readings, so a wait that does not sleep never ends and a test's
// bound catches it. It starts on a microsecond, which is what a lock's time is set to. onSleep
// runs at each sleep, as a live holder of the lock sets its time; jumpOn moves it by its value
// as it is read for the time that key counts.
type fakeTrustClock struct {
	t      *testing.T
	at     time.Time
	slept  int
	reads  int
	jumpOn map[int]time.Duration
	// onRead runs as the clock is read for the time its key counts, before it answers.
	onRead  map[int]func()
	onSleep func(now time.Time)
}

// fakeReadsBound is how many readings a fake clock answers before it fails its test: a wait that
// never sleeps reads it for good, and is caught here rather than by the package's timeout.
const fakeReadsBound = 1 << 20

func newFakeTrustClock(t *testing.T) *fakeTrustClock {
	t.Helper()

	return &fakeTrustClock{t: t, at: time.Now().Truncate(time.Microsecond)}
}

func (f *fakeTrustClock) clock() trustClock {
	return trustClock{
		now: func() time.Time {
			f.reads++
			if f.reads > fakeReadsBound {
				f.t.Fatalf("the clock was read %d times without a sleep's end: a wait that never sleeps", f.reads)
			}

			if do := f.onRead[f.reads]; do != nil {
				do()
			}

			f.at = f.at.Add(f.jumpOn[f.reads])

			return f.at
		},
		sleep: func(d time.Duration) {
			f.slept++
			f.at = f.at.Add(d)

			if f.onSleep != nil {
				f.onSleep(f.at)
			}
		},
	}
}

// still is the options of a trust whose clock stands still unless it sleeps: a publish on a
// slow host is never refused for the time a test took.
func still(t *testing.T) trustOptions {
	t.Helper()

	return trustOptions{clock: newFakeTrustClock(t).clock()}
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

// noStaging fails the test when dir holds a staged copy a publish left behind.
func noStaging(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".durable-") {
			t.Errorf("a refused publish left its staged copy %s behind", e.Name())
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

	wrote, err := trustCheckout(dir, trustedCheckout, still(t))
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

// A ZERO OPTIONS IS THE WALL CLOCK, never a nil function.
func TestAZeroTrustOptionsIsTheWallClock(t *testing.T) {
	t.Parallel()

	if wrote, err := trustCheckout(t.TempDir(), trustedCheckout, trustOptions{}); err != nil || !wrote {
		t.Errorf("trustCheckout with zero options = %t, %v; want a write", wrote, err)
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

	if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); err != nil || !wrote {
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

	if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); err != nil || wrote {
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
		"a lone surrogate's name":            `{"\ud800":1}`,
		"a low surrogate alone":              `{"\udc00":1}`,
		"a low surrogate before a low one":   `{"\udc00\udc00":1}`,
		"a high surrogate before a private":  `{"\ud800\ue000":1}`,
		"the last low surrogate alone":       `{"\udfff":1}`,
		"a high surrogate before a letter":   `{"\ud800\u0041":1}`,
		"a high surrogate before a high one": `{"\ud800\ud800":1}`,
		"a lone surrogate's project":         `{"projects":{"/work/\ud800":{}}}`,
		"a name of bytes that are not UTF-8": "{\"\xff\":1}",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigName)

			writeMode(t, path, body, 0o600)

			wrote, err := trustCheckout(dir, trustedCheckout, still(t))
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
// a write of Claude Code's renamed over it, one in place that changed its size or only its time,
// or a file that appeared where none was, is kept beside the trust; one that came already
// trusted is not written over, and is trusted; and a file that keeps changing is given up on,
// its last writer's kept.
func TestAFileThatChangedUnderTheTrustIsMergedIntoAgain(t *testing.T) {
	t.Parallel()

	renamed := func(body string) func(t *testing.T, path string, try int) {
		return func(t *testing.T, path string, _ int) { t.Helper(); replaceFile(t, path, body) }
	}

	for _, tc := range []struct {
		name, before string
		// change is another writer's, before the publish of each try in changeOn.
		change   func(t *testing.T, path string, try int)
		changeOn []int
		wrote    bool
		wantErr  error
		want     []string
		// tries is how many merges reach their publish's checks.
		tries int
	}{
		{name: "a present file replaced", before: `{"mine":1}`, change: renamed(`{"mine":1,"theirs":2}`),
			changeOn: []int{0}, wrote: true, tries: 2,
			want: []string{`"theirs":2`, `"mine":1`, `"hasTrustDialogAccepted":true`}},
		{name: "a present file rewritten in place, its size changed", before: `{"mine":1}`,
			change: func(t *testing.T, path string, _ int) {
				t.Helper()

				if err := os.WriteFile(path, []byte(`{"mine":1,"theirs":22}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}, changeOn: []int{0}, wrote: true, tries: 2, want: []string{`"theirs":22`, `"hasTrustDialogAccepted":true`}},
		{name: "a present file touched in place, its time alone changed", before: `{"mine":1}`,
			change: func(t *testing.T, path string, _ int) {
				t.Helper()

				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(path, later, later); err != nil {
					t.Fatal(err)
				}
			}, changeOn: []int{0}, wrote: true, tries: 2, want: []string{`"mine":1`, `"hasTrustDialogAccepted":true`}},
		{name: "an absent file appeared", change: renamed(`{"theirs":2}`), changeOn: []int{0}, wrote: true, tries: 2,
			want: []string{`"theirs":2`, `"hasTrustDialogAccepted":true`}},
		{name: "it appeared trusted already",
			change:   renamed(`{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}},"theirs":2}`),
			changeOn: []int{0}, tries: 1, want: []string{`"theirs":2`, `"hasTrustDialogAccepted":true`}},
		{name: "it keeps changing", before: `{"mine":1}`, change: renamed(`{"theirs":3}`), changeOn: []int{0, 1, 2},
			wantErr: errTrustFileChanged, tries: 3, want: []string{`{"theirs":3}`}},
		{name: "it keeps changing, and another trusted it as it gave up", before: `{"mine":1}`,
			change: func(t *testing.T, path string, try int) {
				t.Helper()

				body := fmt.Sprintf(`{"theirs":%d}`, try)
				if try == trustMerges-1 {
					body = `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`
				}

				replaceFile(t, path, body)
			}, changeOn: []int{0, 1, 2}, tries: 3, want: []string{`"hasTrustDialogAccepted":true`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, claudeConfigName)

			if tc.before != "" {
				writeMode(t, path, tc.before, 0o600)
			}

			tries := 0

			o := still(t)
			o.beforePublish = func(try int) {
				tries++

				if slices.Contains(tc.changeOn, try) {
					tc.change(t, path, try)
				}
			}

			wrote, err := trustCheckout(dir, trustedCheckout, o)
			if wrote != tc.wrote || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("trustCheckout = %t, %v; want wrote %t and %v", wrote, err, tc.wrote, tc.wantErr)
			}

			// THE CHANGE WAS SEEN AS ONE: a trust that published over it on its first try would have
			// taken a file it never read for the one it did.
			if tries != tc.tries {
				t.Errorf("the trust merged %d times, want %d", tries, tc.tries)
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

			if tc.wantErr != nil && strings.Contains(string(raw), "hasTrustDialogAccepted") {
				t.Errorf("a trust that gave up wrote over its last writer's file: %s", raw)
			}

			noStaging(t, dir)
		})
	}
}

// A TRUST WHOSE LOCK IS NO LONGER ITS OWN PUBLISHES NOTHING, AND LEAVES THE LOCK TO GO STALE:
// once its hold has run to the margin before another would call it stale, once it ran as long as
// another calls a lock stale, or once another has broken it and taken the name; over a file it
// read and over none, where its publish is a link. One another trusted meanwhile is trusted, and
// it wrote nothing.
func TestATrustThatLostItsLockPublishesNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		before string
		lose   func(t *testing.T, f *fakeTrustClock, dir string)
		// lockLeft is whether the lock's name is still a directory after the trust lets go.
		lockLeft bool
		wantErr  error
		// theirs is what the other writer left, where it trusted the checkout.
		theirs string
	}{
		{name: "held to the margin", before: `{"mine":1}`, lockLeft: true, wantErr: errTrustLockLost,
			lose: func(_ *testing.T, f *fakeTrustClock, _ string) { f.at = f.at.Add(trustLockStale - trustLockMargin) }},
		{name: "held to the margin, no file", lockLeft: true, wantErr: errTrustLockLost,
			lose: func(_ *testing.T, f *fakeTrustClock, _ string) { f.at = f.at.Add(trustLockStale - trustLockMargin) }},
		{name: "held as long as another calls it stale", before: `{"mine":1}`, lockLeft: true,
			wantErr: errTrustLockLost,
			lose:    func(_ *testing.T, f *fakeTrustClock, _ string) { f.at = f.at.Add(trustLockStale) }},
		{name: "broken and taken", before: `{"mine":1}`, lockLeft: true, wantErr: errTrustLockLost,
			lose: takenFromTheTrust},
		{name: "broken and taken, no file", lockLeft: true, wantErr: errTrustLockLost, lose: takenFromTheTrust},
		{name: "broken and taken by one that trusted it", before: `{"mine":1}`, lockLeft: true,
			theirs: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`,
			lose: func(t *testing.T, f *fakeTrustClock, dir string) {
				t.Helper()
				takenFromTheTrust(t, f, dir)
				replaceFile(t, filepath.Join(dir, claudeConfigName),
					`{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path, lock := filepath.Join(dir, claudeConfigName), filepath.Join(dir, claudeConfigName+".lock")

			if tc.before != "" {
				writeMode(t, path, tc.before, 0o600)
			}

			f := newFakeTrustClock(t)
			o := trustOptions{clock: f.clock(), beforePublish: func(int) { tc.lose(t, f, dir) }}

			wrote, err := trustCheckout(dir, trustedCheckout, o)
			if wrote || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("trustCheckout with its lock lost = %t, %v; want nothing written and %v", wrote, err,
					tc.wantErr)
			}

			raw, err := os.ReadFile(path)

			switch {
			case tc.wantErr == nil && (err != nil || string(raw) != tc.theirs):
				t.Errorf("the other writer's file is %q (%v), want theirs as they wrote it", raw, err)
			case tc.wantErr == nil:
			case tc.before == "" && !errors.Is(err, os.ErrNotExist):
				t.Errorf("a trust that lost its lock made a file: %q, %v", raw, err)
			case tc.before != "" && (err != nil || string(raw) != tc.before):
				t.Errorf("a trust that lost its lock wrote %q, %v", raw, err)
			}

			if st, err := os.Stat(lock); (err == nil && st.IsDir()) != tc.lockLeft {
				t.Errorf("after letting go the lock is there %t (%v), want %t", err == nil, err, tc.lockLeft)
			}

			noStaging(t, dir)
		})
	}
}

// A PUBLISH THAT FAILED AFTER ITS RENAME (the directory's sync) HAS THE TRUST IN PLACE: written,
// as its read back says, never answered as nothing published.
func TestATrustWhoseSyncFailedAfterItsRenameIsWritten(t *testing.T) {
	t.Parallel()

	for name, before := range map[string]string{"over a file": `{"mine":1}`, "a new file": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if before != "" {
				writeMode(t, filepath.Join(dir, claudeConfigName), before, 0o600)
			}

			var synced []string

			o := still(t)
			o.syncDir = func(d string) error {
				synced = append(synced, d)

				return errors.New("the directory could not be flushed")
			}

			if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || !wrote {
				t.Fatalf("trustCheckout whose sync failed after its rename = %t, %v; want written", wrote, err)
			}

			if !slices.Equal(synced, []string{dir}) {
				t.Errorf("the publish's directory sync was asked of %q, want the home's directory once", synced)
			}

			if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{trustedCheckout}) {
				t.Errorf("trusted %q, want %q", got, trustedCheckout)
			}
		})
	}
}

// takenFromTheTrust is another breaking the trust's lock in dir and taking the name.
func takenFromTheTrust(t *testing.T, f *fakeTrustClock, dir string) {
	t.Helper()

	brokenAndTaken(t, f, dir, claudeConfigName+".lock")
}

// brokenAndTaken is another breaking the lock named name in dir and taking the name.
func brokenAndTaken(t *testing.T, _ *fakeTrustClock, dir, name string) {
	t.Helper()

	lock := filepath.Join(dir, name)

	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
}

// A MERGE THAT WOULD GROW THE FILE PAST WHAT A TRUST READS IS NOT WRITTEN, so no start after it
// refuses a file billet wrote.
func TestAMergePastTheBoundIsNotWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)

	// A FEW KIB, THE BOUND THE TRUST IS GIVEN: the rule is the same at 64 MiB, and a test holding
	// several copies of 64 MiB costs a parallel run its memory.
	const bound = 4 << 10

	body := `{"pad":"` + strings.Repeat("x", bound-12) + `"}`

	writeMode(t, path, body, 0o600)

	o := still(t)
	o.maxSize = bound

	if wrote, err := trustCheckout(dir, trustedCheckout, o); err == nil || wrote ||
		!strings.Contains(err.Error(), "would grow past") {
		t.Fatalf("trustCheckout past the bound = %t, %v; want it refused as growing past the bound", wrote, err)
	}

	if st, err := os.Stat(path); err != nil || st.Size() != int64(len(body)) {
		t.Errorf("the file was changed: %v", err)
	}
}

// A LINK AT THE FILE IS NEVER FOLLOWED, nor replaced: refused as it is read, and what the link
// names is untouched.
func TestALinkedClaudeConfigIsRefused(t *testing.T) {
	t.Parallel()

	dir, elsewhere := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "real.json")

	writeMode(t, target, `{}`, 0o600)

	if err := os.Symlink(target, filepath.Join(dir, claudeConfigName)); err != nil {
		t.Fatal(err)
	}

	if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); err == nil || wrote ||
		!strings.Contains(err.Error(), "read the home's .claude.json") || errors.Is(err, errTrustFileChanged) {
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

		if wrote, err := trustCheckout(dir, path, still(t)); !errors.Is(err, errTrustNotCheckout) || wrote {
			t.Errorf("trustCheckout(%q) = %t, %v; want errTrustNotCheckout", path, wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("trustCheckout(%q) wrote a file", path)
		}
	}
}

// THE READ BACK IS THE VERDICT: a file holding the trust is written, even when its publish said
// it failed after its rename; one without it, or no file, is not, and says which.
func TestTheReadBackIsTheVerdict(t *testing.T) {
	t.Parallel()

	afterRename := errors.New("durablefile: cannot flush the directory")

	for _, tc := range []struct {
		name, body string
		published  error
		wrote      bool
		says       string
	}{
		{name: "trusted", body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, wrote: true},
		{name: "trusted, its directory's sync failed",
			body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, published: afterRename,
			wrote: true},
		{name: "not trusted", body: `{"projects":{}}`, says: "was not in"},
		{name: "not trusted, its publish failed", body: `{"projects":{}}`, published: afterRename, says: "was not in"},
		{name: "absent", says: "was absent when read back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), claudeConfigName)
			if tc.body != "" {
				writeMode(t, path, tc.body, 0o600)
			}

			wrote, err := readBack(path, trustedCheckout, tc.published, maxClaudeConfig)
			if wrote != tc.wrote || (err == nil) != tc.wrote {
				t.Fatalf("readBack = %t, %v; want wrote %t, and an error only when not", wrote, err, tc.wrote)
			}

			if !tc.wrote && !strings.Contains(err.Error(), tc.says) {
				t.Errorf("readBack said %v, want it to say %q", err, tc.says)
			}

			if !tc.wrote && tc.published != nil && !errors.Is(err, afterRename) {
				t.Errorf("readBack dropped what the publish said: %v", err)
			}
		})
	}
}

// CLAUDE CODE'S LOCK IS TAKEN AS 2.1.331 TAKES IT, AND NEVER PUBLISHED WITHOUT: a lock its holder
// keeps setting is waited for, sleeping between asks, up to trustLockWait and then refused, and
// left; one this trust saw unchanged for exactly trustLockStale, by its own clock and whatever its
// time says, is broken and taken; a look that stalled proves nothing; a stale one that will not
// go, or anything at its name that is not a directory, is waited out the same way and left as it
// is; and a mkdir that fails otherwise is said at once.
func TestClaudeCodesLockIsTakenAsItTakesIt(t *testing.T) {
	t.Parallel()

	// waitedOut takes lock behind its holder and wants it refused after exactly trustLockWait, and
	// stalled, which a script of the clock adds to the wait.
	waitedOut := func(t *testing.T, lock string, f *fakeTrustClock, stalled time.Duration) {
		t.Helper()

		start := f.at

		if held, err := takeClaudeLock(lock, f.clock(), trustLockWait); !errors.Is(err, errTrustLockHeld) || held != nil {
			t.Fatalf("a lock held by another = %v; want errTrustLockHeld and nothing held", err)
		}

		if waited := f.at.Sub(start); waited < trustLockWait || waited > trustLockWait+stalled {
			t.Errorf("the lock was waited for %s, want %s and the %s stalled", waited, trustLockWait, stalled)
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
		f := newFakeTrustClock(t)
		f.onSleep = refreshing(t, lock)
		waitedOut(t, lock, f, 0)

		if want := int(trustLockWait / trustLockPoll); f.slept != want {
			t.Errorf("the wait slept %d times, want %d: it does not wait between asks", f.slept, want)
		}

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a lock held by another was removed: %v", err)
		}

		// AND THE WHOLE TRUST WRITES NOTHING BEHIND IT.
		g := newFakeTrustClock(t)
		g.onSleep = refreshing(t, lock)

		if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: g.clock()}); !errors.Is(err,
			errTrustLockHeld) || wrote {
			t.Errorf("trustCheckout behind a held lock = %t, %v; want errTrustLockHeld", wrote, err)
		}

		if _, err := os.Stat(filepath.Join(dir, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a trust wrote behind a lock held by another: %v", err)
		}
	})

	t.Run("a look that stalled", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		// ITS HOLDER SETS ITS TIME at every sleep but the first, so the second look finds it as
		// the first did; that look's open stalls past the stale bound (the clock's ninth reading
		// is its after: one for the deadline, then four a pass, asked, the deadline's check,
		// before and after), and proves nothing beyond its start, so the holder, setting its time
		// again after it, is never broken.
		f := newFakeTrustClock(t)
		refresh := refreshing(t, lock)
		f.onSleep = func(now time.Time) {
			// THE SCRIPT LANDS WHERE IT MEANS TO: the second sleep comes after the ninth reading.
			if f.slept == 2 && f.reads != 9 {
				t.Errorf("the second sleep came after reading %d, not the ninth the script jumps on", f.reads)
			}

			if f.slept > 1 {
				refresh(now)
			}
		}
		f.jumpOn = map[int]time.Duration{9: trustLockStale + time.Second}

		waitedOut(t, lock, f, trustLockStale+time.Second)

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a lock its holder kept setting was broken on a look that stalled: %v", err)
		}
	})

	t.Run("a first look that stalled", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		// NOBODY SETS IT AGAIN, and the first look's open stalls 5s (the clock's fifth reading is
		// its after: one for the deadline, then asked, the deadline's check and before): the span it
		// is seen unchanged over starts after that look, so it is broken a stale span after it.
		f := newFakeTrustClock(t)
		f.onSleep = func(time.Time) {
			if f.slept == 1 && f.reads != 5 {
				t.Errorf("the first sleep came after reading %d, not the fifth the script jumps on", f.reads)
			}
		}
		f.jumpOn = map[int]time.Duration{5: 5 * time.Second}
		start := f.at

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatalf("a lock nobody set was not broken and taken: %v", err)
		}

		if waited := f.at.Sub(start); waited != 5*time.Second+trustLockStale {
			t.Errorf("a lock was broken %s into the wait, want a stale span after the first look's end, %s", waited,
				5*time.Second+trustLockStale)
		}

		held.release()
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

			f := newFakeTrustClock(t)
			start := f.at

			held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
			if err != nil {
				t.Fatalf("a lock nobody set for %s was not broken and taken: %v", trustLockStale, err)
			}

			if waited := f.at.Sub(start); waited != trustLockStale {
				t.Errorf("a stale lock was broken after %s of this trust's clock, want exactly %s", waited,
					trustLockStale)
			}

			held.release()

			if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a lock taken was not let go: %v", err)
			}
		})
	}

	t.Run("a holder that died during the wait", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		// ITS HOLDER SETS ITS TIME FOR THE FIRST HALF OF A STALE SPAN, then dies: its lock is broken
		// a stale span after its last set, within the wait.
		f := newFakeTrustClock(t)
		refresh := refreshing(t, lock)
		died := int(trustLockStale / 2 / trustLockPoll)
		f.onSleep = func(now time.Time) {
			if f.slept <= died {
				refresh(now)
			}
		}

		start := f.at

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatalf("the lock of a holder that died %s into the wait was not broken within it: %v",
				trustLockStale/2, err)
		}

		if waited := f.at.Sub(start); waited != trustLockStale/2+trustLockStale {
			t.Errorf("a holder's lock was broken %s into the wait, want a stale span after its last set, %s",
				waited, trustLockStale/2+trustLockStale)
		}

		held.release()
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

		waitedOut(t, lock, newFakeTrustClock(t), 0)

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

			waitedOut(t, lock, newFakeTrustClock(t), 0)

			if _, err := os.Lstat(lock); err != nil {
				t.Errorf("what was at the lock's name was removed: %v", err)
			}
		})
	}

	t.Run("no directory to lock in", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "missing", "x.lock")

		if held, err := takeClaudeLock(lock, realTrustClock, trustLockWait); !errors.Is(err, os.ErrNotExist) || held != nil {
			t.Errorf("a lock in no directory = %v; want the mkdir's own error, at once", err)
		}
	})
}

// LETTING GO REMOVES ONLY THE LOCK A TRUST TOOK, WHILE IT IS STILL ITS OWN: one another put at the
// name meanwhile stays, and so does the trust's own once it went unset as long as another calls
// a lock stale; a lock set again as it is held is let go, and a set that itself stalled past the
// margin is not one.
func TestLettingGoRemovesOnlyTheLockItTook(t *testing.T) {
	t.Parallel()

	t.Run("replaced", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")

		held, err := takeClaudeLock(lock, newFakeTrustClock(t).clock(), trustLockWait)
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
		f := newFakeTrustClock(t)

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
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
		f := newFakeTrustClock(t)

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatal(err)
		}

		f.at = f.at.Add(trustLockStale / 2)

		if !held.held() {
			t.Fatal("a lock of its own, set within its bound, is not held")
		}

		st, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}

		if !st.ModTime().Equal(f.at) {
			t.Errorf("held did not set the lock's time to its clock's %s: %v", f.at, st.ModTime())
		}

		f.at = f.at.Add(trustLockStale / 2)

		held.release()

		if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a lock set again as it was held was not let go: %v", err)
		}
	})

	for name, jumps := range map[string]map[int]time.Duration{
		// HELD READS THE CLOCK THREE TIMES: its freshness before the set, the set's time, and its
		// freshness once the set landed, which counts from the last set, since until it lands the
		// lock others see bears that one.
		"a set that stalled past the margin":               {3: trustLockStale - trustLockMargin},
		"a set that landed past the margin after the last": {2: trustLockStale/2 + time.Second, 3: trustLockStale / 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "x.lock")
			f := newFakeTrustClock(t)

			held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
			if err != nil {
				t.Fatal(err)
			}

			last := held.set
			f.reads, f.jumpOn = 0, jumps

			if held.held() {
				t.Error("a lock whose set landed past the margin after the last was taken as held")
			}

			// THE SCRIPT LANDED WHERE IT MEANT TO: three readings, and the set made with the second.
			if f.reads != 3 {
				t.Errorf("held read the clock %d times, not the three its script counts", f.reads)
			}

			st, err := os.Stat(lock)
			if err != nil {
				t.Fatal(err)
			}

			if !st.ModTime().Equal(last.Add(jumps[2])) {
				t.Errorf("the set was made at %v, want the second reading's %s", st.ModTime(), last.Add(jumps[2]))
			}

			if !held.set.Equal(last) {
				t.Errorf("a set that landed late was taken as the lock's time: %s", held.set)
			}

			// AND IT IS NOT LET GO: another may have judged it stale by then.
			held.release()

			if st, err := os.Stat(lock); err != nil || !st.IsDir() {
				t.Errorf("a lock whose set landed late was let go: %v", err)
			}
		})
	}

	// TAKEN BY ANOTHER WHILE ITS SET WAS UNDER WAY: a set through the descriptor of a directory
	// another removed and retook succeeds, so held asks whose it is after the set, and neither held
	// nor letting go answers for, or removes, the other's.
	t.Run("broken and taken during the set", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := newFakeTrustClock(t)

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatal(err)
		}

		// HELD'S SECOND READING IS THE SET'S TIME: the other takes the name just before it, and the
		// set, a second on, lands on the directory it removed.
		f.at = f.at.Add(time.Second)
		f.reads, f.onRead = 0, map[int]func(){2: func() { brokenAndTaken(t, f, filepath.Dir(lock), filepath.Base(lock)) }}

		if held.held() {
			t.Error("a lock another broke and took during its set was taken as held")
		}

		if st, err := held.dir.Stat(); err != nil || !st.ModTime().Equal(f.at) {
			t.Errorf("the set did not land on the removed directory before whose it was was asked: %v, %v", st, err)
		}

		// WHOSE IT IS IS ASKED BEFORE ITS FRESHNESS: the set's time is the second reading, and a lock
		// found another's answers before the third.
		if f.reads != 2 {
			t.Errorf("held read the clock %d times, want two: whose the lock is asked after the set, before "+
				"its freshness", f.reads)
		}

		held.release()

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("letting go removed the lock another took: %v", err)
		}
	})

	// LETTING GO IS HELD'S JUDGEMENT: a release whose own set lands past the margin removes
	// nothing.
	t.Run("a release whose set stalled", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := newFakeTrustClock(t)

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatal(err)
		}

		f.reads, f.jumpOn = 0, map[int]time.Duration{3: trustLockStale - trustLockMargin}

		held.release()

		if f.reads != 3 {
			t.Errorf("letting go read the clock %d times, not held's three", f.reads)
		}

		if st, err := os.Stat(lock); err != nil || !st.IsDir() {
			t.Errorf("a release whose set landed past the margin removed the lock: %v", err)
		}
	})

	// A LOCK'S FIRST SET IS FROM BEFORE ITS MKDIR: a pause after it is counted.
	t.Run("a pause after the mkdir", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "x.lock")
		f := newFakeTrustClock(t)

		// READINGS: the deadline, then asked, which comes before the directory exists; a reading
		// after the mkdir comes the margin later.
		f.jumpOn = map[int]time.Duration{3: trustLockStale - trustLockMargin}
		f.onRead = map[int]func(){2: func() {
			if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the hold's time was read after its directory was made: %v", err)
			}
		}}

		held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
		if err != nil {
			t.Fatal(err)
		}

		if held.fresh() {
			t.Error("a lock taken across a pause past the margin is fresh: its time is counted from after its mkdir")
		}

		if f.reads != 3 {
			t.Errorf("the take and the look read the clock %d times, not the three the script counts", f.reads)
		}

		held.release()
	})
}

// AN UNATTENDED START RECORDS THE TRUST AND BEGINS NOTHING WITHOUT IT; NONE SPENDS ON IT THE TIME
// ITS ATTEMPTS NEED, AND ONE ALREADY WITHIN THAT TIME STILL READS IT: an attended one says why one
// it could not record failed and goes on; an unattended one answers it.
func TestAnAttemptRecordsTheTrustBeforeItBegins(t *testing.T) {
	t.Parallel()

	failed := errors.New("the home could not be written")

	for _, tc := range []struct {
		name      string
		c         agentStartConfig
		left      time.Duration // the attempt's context's time left; zero is none set
		trustErr  error
		wantAsked bool
		wantErr   error
		wantSaid  string
	}{
		{name: "attended, recorded", c: agentStartConfig{home: true}, wantAsked: true},
		{name: "attended, without a home, recorded", c: agentStartConfig{}, wantAsked: true},
		{name: "attended, not recorded", c: agentStartConfig{home: true}, trustErr: failed, wantAsked: true,
			wantSaid: failed.Error()},
		{name: "attended, within its reserve, trusted already", c: agentStartConfig{home: true},
			left: trustLaunchReserve / 2, wantAsked: true},
		{name: "attended, within its reserve, not trusted", c: agentStartConfig{home: true},
			left: trustLaunchReserve / 2, trustErr: errTrustNoTime, wantAsked: true, wantSaid: errTrustNoTime.Error()},
		{name: "attended, time left", c: agentStartConfig{home: true}, left: trustLaunchReserve + time.Minute,
			wantAsked: true},
		{name: "a scheduled begin, not recorded", c: agentStartConfig{home: true, prompt: "p"}, trustErr: failed,
			wantAsked: true, wantErr: failed},
		{name: "a scheduled begin within its reserve, trusted already", c: agentStartConfig{prompt: "p"},
			left: trustLaunchReserve / 2, wantAsked: true},
		{name: "a scheduled begin within its reserve, not trusted", c: agentStartConfig{prompt: "p"},
			left: trustLaunchReserve / 2, trustErr: errTrustNoTime, wantAsked: true, wantErr: errTrustNoTime},
		{name: "a scheduled begin with less than its read left", c: agentStartConfig{prompt: "p"},
			left: trustReadBound / 2, wantAsked: true},
		{name: "a scheduled begin, time left", c: agentStartConfig{prompt: "p"}, left: trustLaunchReserve + time.Minute,
			wantAsked: true},
		{name: "a scheduled restart in Claude Code's default mode, not recorded",
			c:        agentStartConfig{home: true, resume: true, conversation: "c", scheduled: true},
			trustErr: failed, wantAsked: true, wantErr: failed},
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
				handed   time.Time
				hasBound bool
				said     bytes.Buffer
			)

			// THE ATTEMPT'S OWN CONFIGURATION AND ACCOUNT reach the trust, never another's.
			c := tc.c
			c.checkout = trustedCheckout
			account := agentUser{name: "runner", uid: 1001, gid: 1001}

			before := time.Now()

			var at time.Time

			err := trustBefore(ctx, c, account, &said,
				func(ctx context.Context, got agentStartConfig, gotAccount agentUser) error {
					asked, at = true, time.Now()

					if got.checkout != c.checkout || got.home != c.home || got.unattended() != c.unattended() ||
						gotAccount.uid != account.uid || gotAccount.name != account.name {
						t.Errorf("the trust was handed %+v as %+v, want the attempt's own", got, gotAccount)
					}

					handed, hasBound = ctx.Deadline()

					return tc.trustErr
				})

			if asked != tc.wantAsked || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Errorf("trustBefore asked %t, answered %v; want asked %t and %v", asked, err, tc.wantAsked,
					tc.wantErr)
			}

			if (tc.wantSaid == "") != (said.Len() == 0) || !strings.Contains(said.String(), tc.wantSaid) {
				t.Errorf("trustBefore said %q, want %q", said.String(), tc.wantSaid)
			}

			parent, ok := ctx.Deadline()
			if tc.left == 0 || !asked {
				return
			}

			if !ok || !hasBound {
				t.Fatalf("a trust within a start's deadline was handed none (%t, %t)", ok, hasBound)
			}

			// THE TRUST LEAVES ITS START ITS RESERVE, to the nanosecond; within it, it reads for
			// trustReadBound from when it is asked, never past its start's deadline.
			if tc.left > trustLaunchReserve {
				if !handed.Equal(parent.Add(-trustLaunchReserve)) {
					t.Errorf("a trust was handed a deadline of %s, want its start's %s less %s", handed, parent,
						trustLaunchReserve)
				}

				return
			}

			earliest, latest := before.Add(trustReadBound), at.Add(trustReadBound)
			if parent.Before(earliest) {
				earliest = parent
			}

			if parent.Before(latest) {
				latest = parent
			}

			if handed.Before(earliest) || handed.After(latest) {
				t.Errorf("a trust within its start's reserve was handed %s, want its read's %s from when it was "+
					"asked: between %s and %s", handed, trustReadBound, earliest, latest)
			}
		})
	}
}

// THE TRUST IS RUN WITHIN ITS BOUND AND ITS FAILURE SAID IN ITS OWN WORDS, BOUNDED: a command that
// fails is an error carrying what it wrote, of which only so much was kept; one that succeeds is
// none; one that says nothing leaves nothing dangling.
func TestTheTrustCommandIsRunAndItsFailureSaid(t *testing.T) {
	t.Parallel()

	var (
		built    *exec.Cmd
		deadline time.Time
	)

	c := agentStartConfig{checkout: trustedCheckout, home: true}
	account := agentUser{name: "runner", uid: 1001, gid: 1001}

	command := func(script string) func(context.Context, agentStartConfig, agentUser) *exec.Cmd {
		return func(ctx context.Context, got agentStartConfig, gotAccount agentUser) *exec.Cmd {
			if got.checkout != c.checkout || got.home != c.home || gotAccount.uid != account.uid {
				t.Errorf("the command was built for %+v as %+v, want the caller's own", got, gotAccount)
			}

			deadline, _ = ctx.Deadline()
			built = exec.CommandContext(ctx, "/bin/sh", "-c", script)

			return built
		}
	}

	asked := time.Now()

	if err := trustWith(t.Context(), c, account, command("exit 0")); err != nil {
		t.Errorf("a trust that succeeded answered %v", err)
	}

	if done := time.Now(); deadline.Before(asked.Add(trustBound)) || deadline.After(done.Add(trustBound)) {
		t.Errorf("the trust ran with a deadline of %s, want %s from its call, between %s and %s", deadline,
			trustBound, asked, done)
	}

	// A CALLER'S SHORTER DEADLINE IS THE COMMAND'S, never replaced by the trust's own bound.
	parent, cancel := context.WithTimeout(t.Context(), trustBound/3)
	defer cancel()

	want, _ := parent.Deadline()

	if err := trustWith(parent, c, account, command("exit 0")); err != nil || !deadline.Equal(want) {
		t.Errorf("under a caller's deadline of %s the trust ran with %s (%v), want the caller's", want, deadline, err)
	}

	err := trustWith(t.Context(), c, account,
		command(`echo "the lock was held" >&2; head -c 9000 /dev/zero | tr '\0' x >&2; exit 3`))
	if err == nil || !strings.Contains(err.Error(), "the lock was held") {
		t.Fatalf("a trust that failed answered %v, want its own words", err)
	}

	if len(err.Error()) > 600 {
		t.Errorf("a trust's failure is %d bytes, want it bounded", len(err.Error()))
	}

	if kept, ok := built.Stderr.(*cappedBuffer); !ok || kept.kept.Len() > trustSaidBound {
		t.Errorf("the trust's words were kept to %v, want at most %d bytes", built.Stderr, trustSaidBound)
	}

	err = trustWith(t.Context(), c, account, command("exit 4"))
	if err == nil || strings.HasSuffix(err.Error(), ": ") || !strings.Contains(err.Error(), "exit status 4") {
		t.Errorf("a trust that failed saying nothing answered %q", err)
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

	ownerFile := filepath.Join(filepath.Dir(c.state), "agent-owner-restart")
	if err := writeRootRecord(ownerFile, agentRestart{Attempt: a.id, Request: strings.Repeat("cd", 16),
		Owner: true}); err != nil {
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

		// AN OWNER'S OWN START IS ATTENDED (#1462), whatever its workspace's request.
		owned, _, err := restartOf(begin, ownerFile, yes)
		if err != nil {
			t.Fatalf("an owner's restartOf of %+v: %v", tc.req, err)
		}

		if !owned.owner || owned.unattended() {
			t.Errorf("an owner's start of %+v is unattended %t (owner %t), want attended", tc.req, owned.unattended(),
				owned.owner)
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

	// A HOME THE ACCOUNT'S ENTRY SPELLS UNCLEAN is cleaned, which the trust's command requires.
	if got := trustConfigDir(agentStartConfig{}, agentUser{home: "/home/runner/"}); got != "/home/runner" {
		t.Errorf("a home spelled /home/runner/ gives the trust %s, want /home/runner", got)
	}
}

// THE TIME A START KEEPS FROM ITS TRUST COVERS ITS ATTEMPTS: a begin's launch and watch, the wait for
// its end, and the resume it falls back to.
func TestTheStartKeepsTimeForItsAttempts(t *testing.T) {
	t.Parallel()

	if need := 2*agentWatch + agentEndWait; trustLaunchReserve < need {
		t.Errorf("a start keeps %s from its trust, and two watches and the wait between them take %s",
			trustLaunchReserve, need)
	}

	if left := agentStartBound - trustLaunchReserve - trustWithinMargin; left < trustLockStale {
		t.Errorf("a start's %s leaves a trust %s once it keeps %s and the trust its %s, too little to break a lock "+
			"its holder died holding (%s)", agentStartBound, left, trustLaunchReserve, trustWithinMargin, trustLockStale)
	}

	if slack := trustLaunchReserve - 2*agentWatch - agentEndWait; slack <= trustReadBound+time.Second {
		t.Errorf("a start's reserve keeps %s beyond its attempts, too little for a read past it (%s) and its "+
			"kill's wait (1s)", slack, trustReadBound)
	}

	if trustReadBound >= trustWithinMargin {
		t.Errorf("a start within its reserve gives its trust %s to read, which must leave it no time for the "+
			"lock (%s)", trustReadBound, trustWithinMargin)
	}
}

// THE START RUNS THE TRUST AS THE ACCOUNT, through this binary's own subcommand, from an
// environment of its own, in the directory where the agent reads it, its streams let go soon
// after a kill: never root writing into the owner's home.
func TestTheTrustRunsAsTheAccount(t *testing.T) {
	t.Parallel()

	account := agentUser{name: "runner", home: "/home/runner", uid: 1001, gid: 1001, groups: []uint32{1001, 27}}

	for config, home := range map[string]bool{"/var/lib/billet/home/claude": true, "/home/runner": false} {
		c := agentStartConfig{billet: "/usr/libexec/billet/billet", checkout: trustedCheckout, home: home}

		// A TIME UNLIKE ANY OF THE TRUST'S OWN, bracketed by what was left before and after.
		ctx, cancel := context.WithTimeout(t.Context(), 17*time.Second)
		deadline, _ := ctx.Deadline()
		before := time.Until(deadline)
		cmd := trustCommand(ctx, c, account)
		after := time.Until(deadline)

		cancel()

		// TOLD THE TIME ITS CONTEXT LEAVES IT, which its own lock's wait leaves room in.
		if want := []string{"/usr/libexec/billet/billet", "guest", "agent", "trust", "--config", config,
			"--checkout", trustedCheckout, "--within"}; len(cmd.Args) != len(want)+1 ||
			!slices.Equal(cmd.Args[:len(want)], want) {
			t.Fatalf("with a home %t the trust runs %q, want %q and a time", home, cmd.Args, want)
		}

		if within, err := time.ParseDuration(cmd.Args[len(cmd.Args)-1]); err != nil || within > before ||
			within < after.Truncate(time.Millisecond) {
			t.Errorf("the trust was told it has %s (%v), want what its context left, between %s and %s",
				cmd.Args[len(cmd.Args)-1], err, after, before)
		}

		if cmd.Cancel == nil {
			t.Error("the trust's command is not ended with its context")
		}

		cred := cmd.SysProcAttr.Credential
		if cred == nil || cred.Uid != 1001 || cred.Gid != 1001 || !slices.Equal(cred.Groups, []uint32{1001, 27}) {
			t.Errorf("the trust runs as %+v, want the account", cred)
		}

		if cmd.Dir != "/" || !slices.Equal(cmd.Env, []string{agentPath, "HOME=/home/runner", "LANG=C.UTF-8"}) ||
			cmd.WaitDelay != time.Second {
			t.Errorf("the trust runs in %q with %q and a wait delay of %s, want /, an environment of its own and 1s",
				cmd.Dir, cmd.Env, cmd.WaitDelay)
		}
	}
}

// A COMMAND WHOSE CONTEXT HAS NEXT TO NO TIME LEFT IS TOLD A MILLISECOND, never 0s, which its
// flag would read as a time given and none left as it should, but which a duration's text spells
// the same as nothing.
func TestATrustWithNoTimeLeftIsToldAMillisecond(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Microsecond)
	defer cancel()

	cmd := trustCommand(ctx, agentStartConfig{billet: "/usr/libexec/billet/billet", checkout: trustedCheckout},
		agentUser{home: "/home/runner"})

	if got := cmd.Args[len(cmd.Args)-1]; got != "1ms" {
		t.Errorf("a command with under a millisecond left is told %q, want 1ms", got)
	}
}

// THE TRUST'S COMMAND RECORDS THE TRUST WHERE IT IS TOLD, AND SAYS SO; it refuses a configuration
// directory that is not an absolute, clean path. Run as the test's account, which is never root
// here; a root's run is refused by the command's own first check.
func TestTheTrustsCommandRecordsTheTrust(t *testing.T) {
	t.Parallel()

	// ROOT IS REFUSED FIRST, judged in the source wherever this runs.
	body := bodyOf(t, "agenttrust.go", "func agentTrust(")
	if !strings.Contains(body, "switch {\n\tcase os.Geteuid() == 0:\n\t\treturn errors.New(\"billet guest agent "+
		"trust runs as the workspace's account, never root\")") {
		t.Errorf("agentTrust does not refuse root before anything else:\n%s", body)
	}

	if os.Geteuid() == 0 {
		t.Skip("the trust's command refuses root, and this runs as root")
	}

	dir := t.TempDir()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}

	if err := agent(t.Context(), env, []string{"trust", "--config", dir, "--checkout", trustedCheckout, "--within",
		"1m"}); err != nil {
		t.Fatalf("billet guest agent trust: %v", err)
	}

	if got := trustedIn(t, configOf(t, dir)); !slices.Equal(got, []string{trustedCheckout}) {
		t.Errorf("the command trusted %q, want %q", got, trustedCheckout)
	}

	if !strings.Contains(out.String(), "recorded Claude Code's trust of /work/acme/test in "+dir) {
		t.Errorf("the command said %q", out.String())
	}

	for _, bad := range []string{"relative", dir + "/../" + filepath.Base(dir)} {
		if err := agent(t.Context(), env, []string{"trust", "--config", bad, "--checkout", trustedCheckout}); err == nil ||
			!strings.Contains(err.Error(), "absolute, clean path") {
			t.Errorf("billet guest agent trust --config %q = %v, want it refused", bad, err)
		}
	}

	// THE TIME IT IS GIVEN BOUNDS ITS WAIT: behind a lock held by another, given 8s it gives up
	// after the 3s its margin leaves, in its own words, never waiting out a stale span to write.
	// The bounds are a floor no load can break and a ceiling far past it; the exact wait is
	// TestATrustWaitsNoLongerThanItIsGiven's, on its own clock.
	held := t.TempDir()
	if err := os.Mkdir(filepath.Join(held, claudeConfigName+".lock"), 0o700); err != nil {
		t.Fatal(err)
	}

	asked := time.Now()

	if err := agent(t.Context(), env, []string{"trust", "--config", held, "--checkout", trustedCheckout, "--within",
		(trustWithinMargin + 3*time.Second).String()}); !errors.Is(err, errTrustLockHeld) {
		t.Errorf("billet guest agent trust behind a held lock = %v, want errTrustLockHeld", err)
	}

	if took := time.Since(asked); took < 2900*time.Millisecond || took > trustLockWait {
		t.Errorf("given %s behind a held lock the trust took %s, want about 3s", trustWithinMargin+3*time.Second, took)
	}

	if _, err := os.Stat(filepath.Join(held, claudeConfigName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a trust behind a held lock wrote: %v", err)
	}

	// A TIME TOO SHORT FOR THE LOCK STILL READS: a checkout trusted already is answered, and one
	// that is not is could-not-tell, a 0s given counting as a time given.
	for _, within := range []string{"0s", "1ms", trustWithinMargin.String()} {
		if err := agent(t.Context(), env, []string{"trust", "--config", dir, "--checkout", trustedCheckout, "--within",
			within}); err != nil {
			t.Errorf("billet guest agent trust --within %s of a checkout trusted already = %v", within, err)
		}

		if err := agent(t.Context(), env, []string{"trust", "--config", t.TempDir(), "--checkout", trustedCheckout,
			"--within", within}); !errors.Is(err, errTrustNoTime) {
			t.Errorf("billet guest agent trust --within %s of a checkout not trusted = %v, want errTrustNoTime",
				within, err)
		}
	}

	if err := agent(t.Context(), env, []string{"trust", "--config", dir, "--checkout", trustedCheckout, "--within",
		"-1s"}); err == nil || !strings.Contains(err.Error(), "is none") {
		t.Errorf("billet guest agent trust --within -1s = %v, want it refused", err)
	}

	// ITS CALLER'S TIME IS COUNTED FROM BEFORE ANYTHING IT DOES.
	body = bodyOf(t, "agenttrust.go", "func agentTrust(")
	started, flags := strings.Index(body, "started := time.Now()"), strings.Index(body, "fs := cli.NewFlagSet(")

	if !strings.Contains(body, "o.lockBy = started.Add(*within - trustWithinMargin)") || started < 0 || flags < 0 ||
		started > flags {
		t.Errorf("agentTrust does not count its caller's time from its own start:\n%s", body)
	}
}

// A START RECORDS THE TRUST ONCE, BEFORE ITS ATTEMPTS, as the account (#1520); the start takes
// whether it is scheduled from its request; the account's trust is this binary's own command; a
// lock's hold is timed from before its mkdir; a publish's lock is set again before its staged
// write; and a trust's verdict is its read back, unless it published nothing.
func TestAStartRecordsTheTrustBeforeItsFirstAttempt(t *testing.T) {
	t.Parallel()

	start := bodyOf(t, "agent.go", "func startAdmitted(")

	trust := strings.Index(start, "if err := trustBefore(ctx, c, account, env.Stderr, trustAsAccount); err != nil "+
		"{\n\t\treturn err\n\t}")
	launch := strings.Index(start, "startAndWatch(c, func(c agentStartConfig) (agentStartConfig, string, error) {")

	if trust < 0 || launch < 0 || trust > launch || strings.Count(start, "trustBefore(") != 1 {
		t.Errorf("startAdmitted does not ask its trust once, before its attempts (trust %d, launch %d)", trust,
			launch)
	}

	take := bodyOf(t, "agenttrust.go", "func takeClaudeLock(")
	if asked, mkdir := strings.Index(take, "asked := clock.now()"), strings.Index(take,
		"err := os.Mkdir(path, 0o700)"); asked < 0 || mkdir < 0 || asked > mkdir {
		t.Errorf("takeClaudeLock does not time its hold from before its mkdir:\n%s", take)
	}

	if read := bodyOf(t, "agent.go", "func readAgentRequest("); !strings.Contains(read, "takeRequest(c, req)") {
		t.Errorf("readAgentRequest does not take the request, and whether it is scheduled, through takeRequest:\n%s",
			read)
	}

	if body := bodyOf(t, "agenttrust.go", "func trustAsAccount("); !strings.Contains(body,
		"return trustWith(ctx, c, account, trustCommand)") {
		t.Errorf("trustAsAccount does not run trustCommand:\n%s", body)
	}

	if body := bodyOf(t, "agenttrust.go", "func trustCheckout("); !strings.Contains(body,
		"lock, err := takeClaudeLock(filepath.Join(dir, claudeConfigName+\".lock\"), o.clock, wait)\n\tif err != nil "+
			"{\n\t\treturn false, trustedBy(path, checkout, err, o.maxSize)\n\t}") {
		t.Errorf("trustCheckout does not judge a lock it could not take by trustedBy:\n%s", body)
	}

	if body := bodyOf(t, "agenttrust.go", "func trustCheckout("); !strings.Contains(body,
		"if ierr != nil && !*pub.attempted {\n\t\t\treturn false, trustedBy(path, checkout, ierr, o.maxSize)\n\t\t}"+
			"\n\n\t\treturn readBack(path, checkout, ierr, o.maxSize)") {
		t.Errorf("trustCheckout does not judge a publish by its read back, or one that published nothing by "+
			"trustedBy:\n%s", body)
	}

	if body := bodyOf(t, "agenttrust.go", "func trustCheckout("); !strings.Contains(body,
		"if !lock.held() {\n\t\t\treturn false, trustedBy(path, checkout, errTrustLockLost, o.maxSize)\n\t\t}\n\n"+
			"\t\tpub := publisher(lock, path, read, o.syncDir, o.lockBy)") {
		t.Errorf("trustCheckout does not set its lock again before its staged write:\n%s", body)
	}

	dispatch := bodyOf(t, "agent.go", "func agent(")
	if !strings.Contains(dispatch, "case \"trust\":\n\t\t\treturn agentTrust(env, args[1:])") {
		t.Errorf("billet guest agent has no trust subcommand:\n%s", dispatch)
	}
}

// A CHECKOUT TRUSTED ALREADY ASKS FOR NO LOCK: with the lock held by another, kept fresh, the
// trust answers at once that there is nothing to write, waiting for nothing.
func TestACheckoutTrustedAlreadyAsksForNoLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lock := filepath.Join(dir, claudeConfigName), filepath.Join(dir, claudeConfigName+".lock")

	writeMode(t, path, `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, 0o600)

	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	f := newFakeTrustClock(t)
	f.onSleep = refreshing(t, lock)

	if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock()}); err != nil || wrote {
		t.Fatalf("trustCheckout of a checkout trusted already = %t, %v; want nothing written, no error", wrote, err)
	}

	if f.slept != 0 || f.reads != 0 {
		t.Errorf("a trust with nothing to write waited %d times for the lock, and read the clock %d times", f.slept,
			f.reads)
	}

	// NOR ANY TIME: a caller's time already spent is no reason to refuse it.
	o := trustOptions{clock: f.clock(), lockBy: f.at.Add(-time.Hour)}

	if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || wrote {
		t.Errorf("trustCheckout of a checkout trusted already, its time spent = %t, %v; want nothing, no error", wrote,
			err)
	}

	if f.reads != 0 {
		t.Errorf("a trust with nothing to write, its time spent, read the clock %d times: its time was asked before "+
			"its file", f.reads)
	}

	if st, err := os.Stat(lock); err != nil || !st.IsDir() {
		t.Errorf("the lock another held was touched: %v", err)
	}
}

// A TRUST WAITS FOR THE LOCK NO LONGER THAN IT IS GIVEN: its lockWait bounds the wait, and it
// writes nothing behind the lock.
func TestATrustWaitsNoLongerThanItIsGiven(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock := filepath.Join(dir, claudeConfigName+".lock")

	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	f := newFakeTrustClock(t)
	f.onSleep = refreshing(t, lock)
	start := f.at

	wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock(), lockWait: 3 * time.Second})
	if !errors.Is(err, errTrustLockHeld) || wrote {
		t.Fatalf("trustCheckout given 3s behind a held lock = %t, %v; want errTrustLockHeld", wrote, err)
	}

	if waited := f.at.Sub(start); waited != 3*time.Second {
		t.Errorf("a trust given 3s waited %s", waited)
	}

	// AND NEVER LONGER THAN trustLockWait, whatever it is given.
	g := newFakeTrustClock(t)
	g.onSleep = refreshing(t, lock)
	start = g.at

	if _, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: g.clock(), lockWait: time.Hour}); !errors.Is(err,
		errTrustLockHeld) {
		t.Fatalf("trustCheckout given an hour behind a held lock = %v; want errTrustLockHeld", err)
	}

	if waited := g.at.Sub(start); waited != trustLockWait {
		t.Errorf("a trust given an hour waited %s, want no longer than %s", waited, trustLockWait)
	}

	// AN HOUR OF ITS CALLER'S IS CAPPED THE SAME.
	h := newFakeTrustClock(t)
	h.onSleep = refreshing(t, lock)
	start = h.at

	if _, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: h.clock(),
		lockBy: h.at.Add(time.Hour)}); !errors.Is(err, errTrustLockHeld) {
		t.Fatalf("trustCheckout with an hour of its caller's behind a held lock = %v; want errTrustLockHeld", err)
	}

	if waited := h.at.Sub(start); waited != trustLockWait {
		t.Errorf("a trust whose caller gave it an hour waited %s, want no longer than %s", waited, trustLockWait)
	}
}

// A LOCK THAT COULD NOT BE TAKEN, OR NO TIME TO TAKE ONE, IS COULD-NOT-TELL, unless the file
// trusts the checkout by then: another trusted it while this trust waited.
func TestALockNotTakenIsJudgedByTheFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// trustedMeanwhile is whether another trusts the checkout while this trust waits.
		trustedMeanwhile bool
		lockBy           time.Duration // from the clock's start; zero is none
		wantErr          error
	}{
		{name: "held, nobody trusted it", wantErr: errTrustLockHeld},
		{name: "held, another trusted it meanwhile", trustedMeanwhile: true},
		{name: "no time to take it", lockBy: -time.Second, wantErr: errTrustNoTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path, lock := filepath.Join(dir, claudeConfigName), filepath.Join(dir, claudeConfigName+".lock")
			writeMode(t, path, `{"mine":1}`, 0o600)

			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}

			f := newFakeTrustClock(t)
			refresh := refreshing(t, lock)
			f.onSleep = func(now time.Time) {
				refresh(now)

				if tc.trustedMeanwhile && f.slept == 3 {
					replaceFile(t, path, `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`)
				}
			}

			o := trustOptions{clock: f.clock()}
			if tc.lockBy != 0 {
				o.lockBy = f.at.Add(tc.lockBy)
			}

			wrote, err := trustCheckout(dir, trustedCheckout, o)
			if wrote || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Errorf("trustCheckout = %t, %v; want nothing written and %v", wrote, err, tc.wantErr)
			}
		})
	}
}

// BETWEEN THE CHECKS AND THE PUBLISH: a file that appeared where none was is merged into again,
// never replaced (the publish of a new file is a link), and a lock whose time went stale meanwhile
// publishes nothing.
func TestBetweenTheChecksAndThePublish(t *testing.T) {
	t.Parallel()

	t.Run("a file appeared", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)

		o := still(t)
		o.afterChecks = func(try int) {
			if try == 0 {
				replaceFile(t, path, `{"theirs":2}`)
			}
		}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || !wrote {
			t.Fatalf("trustCheckout over a file that appeared at its publish = %t, %v; want a merge", wrote, err)
		}

		if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), `"theirs":2`) ||
			!strings.Contains(string(raw), `"hasTrustDialogAccepted":true`) {
			t.Errorf("the file is %q (%v), want theirs kept beside the trust", raw, err)
		}

		noStaging(t, dir)
	})

	// A FILE THAT KEEPS APPEARING AT THE LINK, and so is never linked, says it kept changing: the
	// first try reads none and finds one at its link, the second reads it and sees it gone at its
	// checks, the third reads none again and finds one at its link.
	t.Run("a file that keeps appearing at the link", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)

		o := still(t)
		o.beforePublish = func(try int) {
			if try == 1 {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
		}
		o.afterChecks = func(try int) {
			if try != 1 {
				replaceFile(t, path, fmt.Sprintf(`{"theirs":%d}`, try))
			}
		}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); !errors.Is(err, errTrustFileChanged) || wrote {
			t.Fatalf("trustCheckout of a file that kept appearing = %t, %v; want errTrustFileChanged", wrote, err)
		}

		if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"theirs":2}` {
			t.Errorf("the last writer's file is %q (%v), want theirs kept", raw, err)
		}

		noStaging(t, dir)
	})

	t.Run("the lock went stale", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)
		writeMode(t, path, `{"mine":1}`, 0o600)

		f := newFakeTrustClock(t)
		o := trustOptions{clock: f.clock(), afterChecks: func(int) { f.at = f.at.Add(trustLockStale - trustLockMargin) }}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); !errors.Is(err, errTrustLockLost) || wrote {
			t.Fatalf("trustCheckout whose lock went stale at its publish = %t, %v; want errTrustLockLost", wrote, err)
		}

		if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"mine":1}` {
			t.Errorf("a trust whose lock went stale wrote %q, %v", raw, err)
		}

		noStaging(t, dir)
	})
}

// A PUBLISH THAT FAILED PUBLISHED NOTHING OF THIS TRUST'S: a rename refused while another trusted
// the file answers trusted, never written.
func TestAFailedPublishIsNeverAWrite(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("a directory's mode refuses no rename to root")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	writeMode(t, path, `{"mine":1}`, 0o600)

	o := still(t)
	o.afterChecks = func(int) {
		// ANOTHER TRUSTS IT IN PLACE, and the directory then refuses this trust's rename.
		if err := os.WriteFile(path, []byte(`{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`),
			0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("give the directory back its mode, so it can be removed: %v", err)
		}
	})

	if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || wrote {
		t.Fatalf("trustCheckout whose rename failed while another trusted it = %t, %v; want trusted, not written",
			wrote, err)
	}
}

// A CHANGE OF THE INODE ALONE (its change time) IS A CHANGE: a holder that set its lock's time to
// the very time it had, or a file rewritten to its own size and time, is still seen to change.
func TestAChangeOfTheInodeAloneIsAChange(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "x")
	writeMode(t, path, "x", 0o600)

	a, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	b, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	if !sameStamp(a, b) {
		t.Fatal("one inode, unchanged, is not the same stamp")
	}

	bumpChanged(t, b)

	if sameStamp(a, b) {
		t.Error("an inode whose change time moved, alone, is taken as unchanged")
	}
}

// ANOTHER INODE IS ANOTHER FILE, though its size, its time and its change time are the same: a file
// replaced by an exact copy, between a read and a publish, is still a change.
func TestAnotherInodeIsAnotherFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	one, other := filepath.Join(dir, "one"), filepath.Join(dir, "other")

	writeMode(t, one, "x", 0o600)
	writeMode(t, other, "y", 0o600)

	same := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, p := range []string{one, other} {
		if err := os.Chtimes(p, same, same); err != nil {
			t.Fatal(err)
		}
	}

	a, err := os.Lstat(one)
	if err != nil {
		t.Fatal(err)
	}

	b, err := os.Lstat(other)
	if err != nil {
		t.Fatal(err)
	}

	copyChanged(t, b, a)

	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		t.Fatalf("the two files differ in size or time: %d %s, %d %s", a.Size(), a.ModTime(), b.Size(), b.ModTime())
	}

	if sameStamp(a, b) {
		t.Error("two inodes alike in size, time and change time are taken as one")
	}
}

// A PUBLISH SETS ITS LOCK'S TIME: a merge whose checks come 5s after its lock was taken, and
// whose publish 5s after that, publishes, its lock set at its checks, so 10s after the take no other
// judged it stale.
func TestAPublishSetsItsLocksTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path, lock := filepath.Join(dir, claudeConfigName), filepath.Join(dir, claudeConfigName+".lock")
	writeMode(t, path, `{"mine":1}`, 0o600)

	f := newFakeTrustClock(t)
	o := trustOptions{clock: f.clock(),
		beforePublish: func(int) { f.at = f.at.Add(trustLockStale / 2) },
		afterChecks: func(int) {
			st, err := os.Stat(lock)
			if err != nil {
				t.Fatal(err)
			}

			if !st.ModTime().Equal(f.at) {
				t.Errorf("at its checks the lock's time is %s, want the checks' %s", st.ModTime(), f.at)
			}

			f.at = f.at.Add(trustLockStale / 2)
		}}

	if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || !wrote {
		t.Fatalf("trustCheckout whose publish came 10s after its take, its lock set at 5s = %t, %v; want a write",
			wrote, err)
	}
}

// THE CALLER'S TIME BOUNDS THE WAIT EXACTLY: none left at all is could-not-tell with the lock
// free and nothing written, and 3s left waits 3s behind a held lock.
func TestTheCallersTimeBoundsTheWait(t *testing.T) {
	t.Parallel()

	t.Run("none left", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		f := newFakeTrustClock(t)

		if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock(), lockBy: f.at}); !errors.Is(err,
			errTrustNoTime) || wrote {
			t.Errorf("trustCheckout with no time left = %t, %v; want errTrustNoTime", wrote, err)
		}

		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("a trust with no time left made %v (%v)", entries, err)
		}
	})

	t.Run("3s left", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		lock := filepath.Join(dir, claudeConfigName+".lock")

		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}

		f := newFakeTrustClock(t)
		f.onSleep = refreshing(t, lock)
		start := f.at

		if _, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock(),
			lockBy: f.at.Add(3 * time.Second)}); !errors.Is(err, errTrustLockHeld) {
			t.Fatalf("trustCheckout with 3s left behind a held lock = %v; want errTrustLockHeld", err)
		}

		if waited := f.at.Sub(start); waited != 3*time.Second {
			t.Errorf("a trust with 3s left waited %s", waited)
		}
	})
}

// A PUBLISH NEVER RUNS PAST ITS CALLER'S TIME: a merge that reaches its publish past it, less
// half its margin, gives up as could-not-tell and writes nothing.
func TestAPublishNeverRunsPastItsCallersTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	writeMode(t, path, `{"mine":1}`, 0o600)

	f := newFakeTrustClock(t)
	o := trustOptions{clock: f.clock(), lockBy: f.at.Add(time.Second),
		beforePublish: func(int) { f.at = f.at.Add(time.Second + trustWithinMargin/2 + time.Millisecond) }}

	if wrote, err := trustCheckout(dir, trustedCheckout, o); !errors.Is(err, errTrustNoTime) || wrote {
		t.Fatalf("trustCheckout past its caller's time = %t, %v; want errTrustNoTime", wrote, err)
	}

	// READINGS: the wait, the take's deadline and asked, the bound before the staged write, and the
	// release's three: given up before its lock was set again or anything staged.
	if f.reads != 7 {
		t.Errorf("the trust read the clock %d times, not the seven that give up before the staged write", f.reads)
	}

	noStaging(t, dir)

	if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"mine":1}` {
		t.Errorf("a trust past its caller's time wrote %q, %v", raw, err)
	}

	if _, err := os.Stat(filepath.Join(dir, claudeConfigName+".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a trust that gave up kept its lock: %v", err)
	}
}

// A PUBLISH AT ITS CALLER'S TIME, LESS HALF ITS MARGIN, STILL WRITES; ONE THAT GAVE UP WITH THE
// FILE TRUSTED BY THEN ANSWERS IT TRUSTED; AND THE TIME IS ASKED AGAIN BEFORE THE RENAME.
func TestAPublishsBoundIsItsCallersTime(t *testing.T) {
	t.Parallel()

	t.Run("at the bound", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeMode(t, filepath.Join(dir, claudeConfigName), `{"mine":1}`, 0o600)

		f := newFakeTrustClock(t)
		by := f.at.Add(time.Second)
		o := trustOptions{clock: f.clock(), lockBy: by,
			beforePublish: func(int) { f.at = by.Add(trustWithinMargin / 2) }}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || !wrote {
			t.Fatalf("trustCheckout at its bound = %t, %v; want a write", wrote, err)
		}
	})

	t.Run("past it, the file trusted by then", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)
		writeMode(t, path, `{"mine":1}`, 0o600)

		f := newFakeTrustClock(t)
		o := trustOptions{clock: f.clock(), lockBy: f.at.Add(time.Second), beforePublish: func(int) {
			replaceFile(t, path, `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`)
			f.at = f.at.Add(time.Second + trustWithinMargin)
		}}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || wrote {
			t.Fatalf("trustCheckout past its time with the file trusted = %t, %v; want nothing, no error", wrote, err)
		}
	})

	t.Run("no time to wait, the file trusted by then", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)
		writeMode(t, path, `{"mine":1}`, 0o600)

		// ITS FIRST READING IS THE WAIT'S, after the read without the lock.
		f := newFakeTrustClock(t)
		f.onRead = map[int]func(){1: func() {
			replaceFile(t, path, `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`)
		}}

		if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock(), lockBy: f.at}); err != nil ||
			wrote || f.reads != 1 {
			t.Fatalf("trustCheckout with no time, the file trusted meanwhile = %t, %v after %d readings; want "+
				"nothing, no error, one reading", wrote, err, f.reads)
		}
	})

	t.Run("past it before the rename", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)
		writeMode(t, path, `{"mine":1}`, 0o600)

		// READINGS: the wait (1), the take's deadline and asked (2, 3), the publish's bound (4), its
		// lock set again (5 to 7), the bound before the rename (8), which comes past it, and the
		// release's held (9 to 11).
		f := newFakeTrustClock(t)
		f.jumpOn = map[int]time.Duration{8: time.Second + trustWithinMargin/2 + time.Millisecond}
		o := trustOptions{clock: f.clock(), lockBy: f.at.Add(time.Second)}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); !errors.Is(err, errTrustNoTime) || wrote {
			t.Fatalf("trustCheckout past its time before the rename = %t, %v; want errTrustNoTime", wrote, err)
		}

		if f.reads != 11 {
			t.Errorf("the trust read the clock %d times, not the eleven the script counts", f.reads)
		}

		if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a trust that gave up before its rename kept its lock: %v", err)
		}

		if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"mine":1}` {
			t.Errorf("a trust past its time before the rename wrote %q, %v", raw, err)
		}

		noStaging(t, dir)
	})
}

// A FILE PAST THE BOUND IS REFUSED AS ONE, never read as one that is not JSON.
func TestAFilePastTheBoundIsRefusedAsOne(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	body := `{"pad":"` + strings.Repeat("x", 90) + `"}`
	writeMode(t, path, body, 0o600)

	o := still(t)
	o.maxSize = 64

	if wrote, err := trustCheckout(dir, trustedCheckout, o); err == nil || wrote ||
		!strings.Contains(err.Error(), "is larger than 64 bytes") {
		t.Fatalf("trustCheckout of a file past the bound = %t, %v; want it refused as larger", wrote, err)
	}

	if raw, err := os.ReadFile(path); err != nil || string(raw) != body {
		t.Errorf("the file was changed: %v", err)
	}
}

// A FILE THAT TRUSTS THE CHECKOUT IS READ AS CLAUDE CODE READS IT: a name elsewhere that a merge
// could not keep whole, or another member named twice, decides nothing, and asks for no lock; but
// the path it reads named twice is refused.
func TestAFileThatTrustsTheCheckoutIsReadOnItsOwnPath(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body    string
		trusted bool
		refused bool
	}{
		"another project's name, unpaired": {body: `{"projects":{"/work/acme/other\udc80x":{},` +
			`"/work/acme/test":{"hasTrustDialogAccepted":true}}}`, trusted: true},
		"another member twice": {body: `{"x":1,"x":2,"projects":{"/work/acme/test":` +
			`{"hasTrustDialogAccepted":true}}}`, trusted: true},
		"the checkout twice": {body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true},` +
			`"/work/acme/test":{}}}`, refused: true},
		"projects twice": {body: `{"projects":{},"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`,
			refused: true},
		"its trust twice": {body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":false,` +
			`"hasTrustDialogAccepted":true}}}`, refused: true},
		"its trust an escaped spelling": {body: `{"\u0070rojects":{"/work/acme/test":` +
			`{"hasTrustDialogAccepted":true}}}`, trusted: true},
		"a value after it": {body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}} {}`,
			refused: true},
		"its end missing": {body: `{"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}`, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			trusted, err := trusts([]byte(tc.body), true, trustedCheckout)
			if trusted != tc.trusted || errors.Is(err, errTrustUnreadable) != tc.refused {
				t.Errorf("trusts = %t, %v; want %t, refused %t", trusted, err, tc.trusted, tc.refused)
			}

			if !tc.trusted {
				// AND THE WHOLE TRUST ANSWERS IT AS ONE IT CANNOT READ, writing nothing.
				dir := t.TempDir()
				writeMode(t, filepath.Join(dir, claudeConfigName), tc.body, 0o600)

				if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); wrote || !errors.Is(err,
					errTrustUnreadable) {
					t.Errorf("trustCheckout of it = %t, %v; want errTrustUnreadable", wrote, err)
				}

				return
			}

			// AND THE WHOLE TRUST ANSWERS IT WITH NO LOCK, behind one another holds.
			dir := t.TempDir()
			writeMode(t, filepath.Join(dir, claudeConfigName), tc.body, 0o600)

			lock := filepath.Join(dir, claudeConfigName+".lock")
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}

			f := newFakeTrustClock(t)
			f.onSleep = refreshing(t, lock)

			if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock()}); err != nil || wrote ||
				f.slept != 0 {
				t.Errorf("trustCheckout of a file that trusts the checkout = %t, %v after %d waits; want nothing, "+
					"at once", wrote, err, f.slept)
			}
		})
	}
}

// A BREAKING LOOK THAT STALLED BREAKS NOTHING: the lock nobody set is broken on the next look,
// which did not stall, and never on one that might have seen another take it meanwhile; and a
// look that stalled under the margin counts its span to its start, never its end.
func TestABreakingLookThatStalledBreaksNothing(t *testing.T) {
	t.Parallel()

	// READINGS: the deadline, then four a pass (asked, the deadline's check, before, after); the
	// first look's after (5) starts the span, pass 100's before (400) is 9.9s past it and pass
	// 101's before (404) the first 10s past it.
	for _, tc := range []struct {
		name   string
		jumpOn map[int]time.Duration
		want   time.Duration
	}{
		{name: "the breaking look stalled the margin", jumpOn: map[int]time.Duration{405: trustLockMargin},
			want: trustLockStale + trustLockMargin + trustLockPoll},
		{name: "a look before it stalled under the margin, ending past the span",
			jumpOn: map[int]time.Duration{401: trustLockMargin * 3 / 4},
			want:   trustLockStale - trustLockPoll + trustLockMargin*3/4 + trustLockPoll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "x.lock")
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}

			f := newFakeTrustClock(t)
			f.jumpOn = tc.jumpOn
			start := f.at

			// THE SCRIPT LANDS AS ITS COMMENT COUNTS: four readings a pass.
			f.onSleep = func(time.Time) {
				if f.slept == 100 && f.reads != 401 {
					t.Errorf("after 100 passes the clock was read %d times, not the 401 the script counts", f.reads)
				}
			}

			held, err := takeClaudeLock(lock, f.clock(), trustLockWait)
			if err != nil {
				t.Fatalf("a lock nobody set was not broken and taken: %v", err)
			}

			if waited := f.at.Sub(start); waited != tc.want {
				t.Errorf("a stale lock was broken %s into the wait, want %s", waited, tc.want)
			}

			held.release()
		})
	}
}

// A NAME THAT READS AS IT IS WRITTEN IS KEPT, a U+FFFD among them, written or escaped, and an
// escaped pair: only a name a rewrite would change is refused.
func TestANameThatReadsAsItIsWrittenIsKept(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ body, key string }{
		"a replacement character escaped": {body: `{"\ufffd":1}`, key: "\ufffd"},
		"a replacement character written": {body: "{\"\ufffd\":1}", key: "\ufffd"},
		"an escaped pair":                 {body: `{"\ud83d\ude00":1}`, key: "\U0001f600"},
		"an escaped quote and backslash":  {body: `{"a\"b\\c":1}`, key: "a\"b\\c"},
		"an escaped backslash before u":   {body: `{"C:\\users":1}`, key: "C:\\users"},
		"the first pair":                  {body: `{"\ud800\udc00":1}`, key: "\U00010000"},
		"the last pair":                   {body: `{"\udbff\udfff":1}`, key: "\U0010ffff"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeMode(t, filepath.Join(dir, claudeConfigName), tc.body, 0o600)

			if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); err != nil || !wrote {
				t.Fatalf("trustCheckout = %t, %v; want the trust written", wrote, err)
			}

			top := configOf(t, dir)
			if v, ok := top[tc.key]; !ok || v != float64(1) {
				t.Errorf("the merge kept %q as %v (%t), want 1", tc.key, v, ok)
			}

			if got := trustedIn(t, top); !slices.Equal(got, []string{trustedCheckout}) {
				t.Errorf("the merge trusted %q", got)
			}
		})
	}
}

// A FILE ANOTHER TRUSTED WHILE THIS TRUST TOOK ITS LOCK IS TRUSTED, though a merge could not keep it
// whole: the read under the lock is judged as the first read is, and nothing is written.
func TestAFileTrustedWhileTheLockWasTakenIsTrusted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigName)
	writeMode(t, path, `{"mine":1}`, 0o600)

	trusted := `{"x":1,"x":2,"projects":{"/work/acme/test":{"hasTrustDialogAccepted":true}}}`

	// THE TAKE'S FIRST READING IS ITS DEADLINE, after the read without the lock.
	f := newFakeTrustClock(t)
	f.onRead = map[int]func(){1: func() { replaceFile(t, path, trusted) }}

	if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock()}); err != nil || wrote {
		t.Fatalf("trustCheckout of a file trusted as it took its lock = %t, %v; want nothing, no error", wrote, err)
	}

	if f.reads < 1 {
		t.Fatal("the trust read no clock: the script never ran")
	}

	if raw, err := os.ReadFile(path); err != nil || string(raw) != trusted {
		t.Errorf("the file is %q, %v; want it as another left it", raw, err)
	}

	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lock was kept: %v", err)
	}
}

// A STAMP'S SIZE AND TIME EACH TELL A CHANGE ON THEIR OWN, the inode and its change time the same.
func TestAStampsSizeAndTimeEachTellAChange(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(t *testing.T, path string, was os.FileInfo){
		"its size alone": func(t *testing.T, path string, was os.FileInfo) {
			t.Helper()

			if err := os.WriteFile(path, []byte("xy"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Chtimes(path, was.ModTime(), was.ModTime()); err != nil {
				t.Fatal(err)
			}
		},
		"its time alone": func(t *testing.T, path string, was os.FileInfo) {
			t.Helper()

			if err := os.Chtimes(path, was.ModTime().Add(time.Second), was.ModTime().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "f")
			writeMode(t, path, "x", 0o600)

			same := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(path, same, same); err != nil {
				t.Fatal(err)
			}

			a, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}

			change(t, path, a)

			b, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}

			copyChanged(t, b, a)

			if !os.SameFile(a, b) {
				t.Fatal("the change replaced the file")
			}

			if sameStamp(a, b) {
				t.Errorf("a file whose %s changed is taken as unchanged", name)
			}
		})
	}
}

// A VALUE'S ESCAPES ARE NEVER READ AS A NAME'S: a value holding a surrogate alone is kept as its
// bytes, and the name after it is judged on its own.
func TestAValuesEscapesAreNotANames(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeMode(t, filepath.Join(dir, claudeConfigName), `{"v":"\ud800","w":1}`, 0o600)

	if wrote, err := trustCheckout(dir, trustedCheckout, still(t)); err != nil || !wrote {
		t.Fatalf("trustCheckout = %t, %v; want the trust written", wrote, err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, claudeConfigName))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(raw, []byte(`"v":"\ud800"`)) || !bytes.Contains(raw, []byte(`"w":1`)) {
		t.Errorf("the merge did not keep the value as its bytes: %s", raw)
	}
}

// A PUBLISH'S OWN CHECKS ASK WHOSE ITS LOCK IS, AND SET IT AGAIN: a lock another broke and took while
// the merge was staged is never published over, and a staged write that took 4s, its lock set
// before it 5s after the take, is published, whatever the set before the write did.
func TestAPublishAsksForItsLockAtItsRename(t *testing.T) {
	t.Parallel()

	// staged runs do on the first reading of the clock once a staged copy is in dir.
	staged := func(t *testing.T, f *fakeTrustClock, dir string, do func()) {
		t.Helper()

		done := false
		f.onRead = map[int]func(){}

		for i := 1; i <= 64; i++ {
			f.onRead[i] = func() {
				if done {
					return
				}

				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Error(err)

					return
				}

				for _, e := range entries {
					if strings.HasPrefix(e.Name(), ".durable-") {
						done = true

						do()

						return
					}
				}
			}
		}
	}

	t.Run("taken while it was staged", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		path := filepath.Join(dir, claudeConfigName)
		writeMode(t, path, `{"mine":1}`, 0o600)

		f := newFakeTrustClock(t)
		staged(t, f, dir, func() { takenFromTheTrust(t, f, dir) })

		if wrote, err := trustCheckout(dir, trustedCheckout, trustOptions{clock: f.clock()}); !errors.Is(err,
			errTrustLockLost) || wrote {
			t.Fatalf("trustCheckout whose lock was taken while it staged = %t, %v; want errTrustLockLost", wrote, err)
		}

		if raw, err := os.ReadFile(path); err != nil || string(raw) != `{"mine":1}` {
			t.Errorf("a trust whose lock was taken wrote %q, %v", raw, err)
		}

		if st, err := os.Stat(path + ".lock"); err != nil || !st.IsDir() {
			t.Errorf("the lock another took was let go: %v", err)
		}
	})

	t.Run("a staged write that took 4s", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeMode(t, filepath.Join(dir, claudeConfigName), `{"mine":1}`, 0o600)

		f := newFakeTrustClock(t)
		staged(t, f, dir, func() { f.at = f.at.Add(4 * time.Second) })

		o := trustOptions{clock: f.clock(), beforePublish: func(int) { f.at = f.at.Add(trustLockStale / 2) }}

		if wrote, err := trustCheckout(dir, trustedCheckout, o); err != nil || !wrote {
			t.Fatalf("trustCheckout whose staged write took 4s, 5s after its take = %t, %v; want a write", wrote, err)
		}
	})
}
