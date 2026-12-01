//go:build linux

package guestbrowser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// countingPack counts what is read of it.
type countingPack struct{ read int }

func (c *countingPack) Read(p []byte) (int, error) {
	c.read += len(p)

	return 0, io.EOF
}

// tripwire is an executable that leaves a file behind if it is ever run. The tests that
// write one are not parallel: a file being written while another test forks can be
// held open in the child, and then refuses to run (ETXTBSY), which would read as
// nothing having run.
func tripwire(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "chrome")

	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	return bin, ran
}

// testEngine is an engine whose browser and display are tripwires, with the barrier's
// proof at marker, which is the test's to make.
func testEngine(t *testing.T) (*Engine, string, string) {
	t.Helper()

	bin, ran := tripwire(t)
	marker := filepath.Join(t.TempDir(), "unique")

	e := NewEngine(Config{Chrome: bin, Xvfb: bin, User: "nobody", State: t.TempDir(),
		PolicyDir: t.TempDir(), FontDirs: []string{}})
	e.marker, e.markerOwner = marker, uint32(os.Getuid())

	return e, marker, ran
}

// NOTHING STARTS BEFORE THE BARRIER: without its proof a start is refused before the
// pack is read and before anything is run.
func TestAStartWithoutTheBarriersProofRunsNothing(t *testing.T) {
	e, marker, ran := testEngine(t)
	pack := &countingPack{}

	if _, err := e.Start(t.Context(), validIdentity(), pack); !errors.Is(err, ErrNotUnique) {
		t.Fatalf("Start = %v, want ErrNotUnique", err)
	}

	if pack.read != 0 {
		t.Error("the pack was read before the barrier was proved")
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the browser was run before the barrier was proved")
	}

	if got := e.Status(); got != (Report{State: StateIdle}) {
		t.Errorf("Status = %+v after a refused start", got)
	}

	// WITH THE PROOF THERE, the same start goes on to its next check: the fonts.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Start(t.Context(), validIdentity(), pack); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("with the proof, Start = %v, want the fonts' mismatch", err)
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the browser was run for an identity whose fonts differ")
	}
}

// recordingHook adds what it is given and records that it was asked.
type recordingHook struct {
	add    Addition
	called int
}

func (h *recordingHook) Launch(Identity) (Addition, error) {
	h.called++

	return h.add, nil
}

// THE ENGINE ASKS ITS ONE HOOK, AND REFUSES WHAT IT MAY NOT ADD before anything runs.
func TestTheEngineRefusesAHookThatUndoesTheSandbox(t *testing.T) {
	e, marker, ran := testEngine(t)

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	digest, err := FontDigest([]string{})
	if err != nil {
		t.Fatal(err)
	}

	id := validIdentity()
	id.Fonts = digest

	hook := &recordingHook{add: Addition{Args: []string{"--no-sandbox"}}}
	e.cfg.Hook = hook

	if _, err := e.Start(t.Context(), id, nil); !errors.Is(err, ErrStartFailed) {
		t.Errorf("Start = %v, want ErrStartFailed", err)
	}

	if hook.called != 1 {
		t.Errorf("the hook was asked %d times, want once", hook.called)
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("the browser was run with an addition that undoes its sandbox")
	}

	if entries, err := os.ReadDir(e.cfg.PolicyDir); err != nil || len(entries) != 0 {
		t.Errorf("the policy was installed for a refused launch: %v, %v", entries, err)
	}
}

// A STOP OF A LAUNCH THE ENGINE DOES NOT HAVE TOUCHES NOTHING, with a save or without.
func TestAStopOfAnotherLaunchIsNotRunning(t *testing.T) {
	e := NewEngine(Config{State: t.TempDir()})

	for _, save := range []bool{false, true} {
		if _, err := e.Stop(t.Context(), testLaunch, save); !errors.Is(err, ErrNotRunning) {
			t.Errorf("a stop (save %v) of a launch there is not: %v, want ErrNotRunning", save, err)
		}
	}
}

// AN EARLIER ENGINE'S LAUNCHES AND PACKS ARE REMOVED BEFORE THIS ONE SERVES, and
// nothing else in the state directory is.
func TestAnEarlierEnginesLeftoversAreReclaimed(t *testing.T) {
	state := t.TempDir()

	for _, d := range []string{"launch-10/profile/Default", "launch-1"} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, f := range []string{"launch-10/profile/Default/Cookies", "saved-" + testLaunch, "keep"} {
		if err := os.WriteFile(filepath.Join(state, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	NewEngine(Config{State: state}).reclaim()

	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	if !slices.Equal(names, []string{"keep"}) {
		t.Errorf("the state directory holds %q after a reclaim, want keep alone", names)
	}
}

// AN ACCOUNT'S IDS ARE 32-BIT AND NOT ROOT'S, read so that no larger number narrows to
// root.
func TestTheBrowserAccountsIDsAreNeverRoots(t *testing.T) {
	if uid, gid, err := parseIDs("998", "997"); err != nil || uid != 998 || gid != 997 {
		t.Errorf("parseIDs(998, 997) = %d, %d, %v", uid, gid, err)
	}

	for _, c := range [][2]string{{"0", "998"}, {"998", "0"}, {"4294967296", "998"}, {"998", "4294967296"},
		{"4294967295", "998"}, {"-1", "998"}, {"x", "998"}} {
		if _, _, err := parseIDs(c[0], c[1]); err == nil {
			t.Errorf("parseIDs(%s, %s) was accepted", c[0], c[1])
		}
	}
}

// THE ACCOUNT MUST PASS EVERY DIRECTORY ON THE WAY TO ITS PROFILE.
func TestTheStateDirectoryMustBeReachable(t *testing.T) {
	parent := t.TempDir()
	state := filepath.Join(parent, "state")

	if err := os.Mkdir(state, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := traversable(state); err == nil {
		t.Error("a state directory under one others cannot pass was taken as reachable")
	}

	if err := os.Chmod(parent, 0o711); err != nil {
		t.Fatal(err)
	}

	// THE TEST'S OWN TEMPORARY DIRECTORIES, above parent, decide the rest; only the
	// refusal above is the test's to assert unless they are passable too.
	if err := traversable(parent); err == nil {
		if err := traversable(state); err != nil {
			t.Errorf("a reachable state directory was refused: %v", err)
		}
	}
}

// A LOG LINE ABOUT A PROFILE NAMES THE KIND OF FAILURE, never the path, which an
// IndexedDB directory names a site in.
func TestAProfileFailureIsLoggedByItsKindAlone(t *testing.T) {
	path := "/var/lib/billet/browser/launch-1/profile/Default/IndexedDB/https_secret.example_0.indexeddb.leveldb"

	for err, want := range map[error]string{
		&os.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}: "no space",
		&os.PathError{Op: "open", Path: path, Err: syscall.EACCES}: "permission",
		&os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}: "missing",
		&os.PathError{Op: "mkdir", Path: path, Err: syscall.EROFS}: "read-only",
		fmt.Errorf("walk %s: %w", path, ErrPackInvalid):            "not a profile pack can hold",
		&os.PathError{Op: "open", Path: path, Err: syscall.EIO}:    "other",
	} {
		got := ioClass(err)
		if got != want || strings.Contains(got, "secret") {
			t.Errorf("ioClass(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestDevToolsActivePortIsReadStrictly(t *testing.T) {
	t.Parallel()

	port, path, ok := parsePortFile("45289\n" + testBrowserPath)
	if !ok || port != 45289 || path != testBrowserPath {
		t.Errorf("parsePortFile = %d %q %v", port, path, ok)
	}

	for _, s := range []string{"", "45289", "0\n" + testBrowserPath, "70000\n" + testBrowserPath,
		"45289\n/devtools/page/x", "45289\n" + testBrowserPath + "/../x", "x\n" + testBrowserPath} {
		if _, _, ok := parsePortFile(s); ok {
			t.Errorf("%q was read as a port file", strings.ReplaceAll(s, "\n", `\n`))
		}
	}
}
