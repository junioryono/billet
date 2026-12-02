//go:build linux

package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// countingPack counts what is read of it.
type countingPack struct{ read int }

func (c *countingPack) Read(p []byte) (int, error) {
	c.read += len(p)

	return 0, io.EOF
}

// tripwire is an executable that leaves a file behind if it is ever run, by anyone: it
// and its directory are open to every account, and it is run once here, so that the
// file's absence later means nothing ran rather than that nothing could. The tests that
// write one are not parallel: a file being written while another test forks can be
// held open in the child, and then refuses to run (ETXTBSY), which would read as
// nothing having run.
func tripwire(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "chrome")

	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
	}

	if err := forkSafeWriteFile(bin, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// THE POSITIVE CONTROL: run, it leaves its file.
	if err := exec.CommandContext(t.Context(), bin).Run(); err != nil {
		t.Fatalf("the tripwire does not run: %v", err)
	}

	if err := os.Remove(ran); err != nil {
		t.Fatalf("the tripwire ran and left nothing: %v", err)
	}

	return bin, ran
}

// notRun fails unless ran is absent, and only absent: a file that cannot be read is no
// proof nothing ran.
func notRun(t *testing.T, ran, what string) {
	t.Helper()

	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: the tripwire's file: %v", what, err)
	}
}

// testEngine is an engine whose browser and display are tripwires, with the barrier's
// proof at marker, which is the test's to make.
func testEngine(t *testing.T) (*Engine, string, string) {
	t.Helper()

	bin, ran := tripwire(t)
	marker := filepath.Join(t.TempDir(), "unique")

	e := NewEngine(Config{Chrome: bin, Xvfb: bin, User: "nobody", State: t.TempDir(),
		PolicyDir: t.TempDir(), FontDirs: []string{}})
	e.marker, e.markerOwner, e.stateOwner = marker, uint32(os.Getuid()), uint32(os.Getuid())

	// CHROME'S PATH TAKEN, so these tests reach what they test.
	e.hardened = filepath.Join(t.TempDir(), "hardened")
	if err := os.WriteFile(e.hardened, proofOf(bin), 0o644); err != nil {
		t.Fatal(err)
	}

	return e, marker, ran
}

// NOTHING STARTS BEFORE THE BARRIER: without its proof a start is refused before the
// pack is read and before anything is run.
func TestAStartWithoutTheBarriersProofRunsNothing(t *testing.T) {
	e, marker, ran := testEngine(t)
	pack := &countingPack{}

	if _, err := e.Start(t.Context(), validIdentity(), false, pack); !errors.Is(err, ErrNotUnique) {
		t.Fatalf("Start = %v, want ErrNotUnique", err)
	}

	if pack.read != 0 {
		t.Error("the pack was read before the barrier was proved")
	}

	notRun(t, ran, "before the barrier was proved")

	if got := e.Status(); got != (Report{State: StateIdle}) {
		t.Errorf("Status = %+v after a refused start", got)
	}

	// WITH THE PROOF THERE, the same start goes on to its next check: the fonts.
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Start(t.Context(), validIdentity(), false, pack); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("with the proof, Start = %v, want the fonts' mismatch", err)
	}

	notRun(t, ran, "for an identity whose fonts differ")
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

	if _, err := e.Start(t.Context(), id, false, nil); !errors.Is(err, ErrStartFailed) {
		t.Errorf("Start = %v, want ErrStartFailed", err)
	}

	if hook.called != 1 {
		t.Errorf("the hook was asked %d times, want once", hook.called)
	}

	notRun(t, ran, "with an addition that undoes its sandbox")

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

// AN EARLIER ENGINE'S LAUNCHES AND PACKS ARE REMOVED BEFORE THIS ONE SERVES, by the
// exact names the engine makes, and nothing else in the state directory is.
func TestAnEarlierEnginesLeftoversAreReclaimed(t *testing.T) {
	state := t.TempDir()

	for _, d := range []string{"launch-10/profile/Default", "launch-1", "launch-notes", "launch-01"} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, f := range []string{"launch-10/profile/Default/Cookies", "saved-" + testLaunch, "keep", "saved-notes",
		"saved-" + strings.ToUpper(testLaunch)} {
		if err := os.WriteFile(filepath.Join(state, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	e := NewEngine(Config{State: state})
	e.stateOwner = uint32(os.Getuid())

	if err := e.reclaim(); err != nil {
		t.Fatalf("reclaim: %v", err)
	}

	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	want := []string{"keep", "launch-01", "launch-notes", "saved-" + strings.ToUpper(testLaunch), "saved-notes"}
	if !slices.Equal(names, want) {
		t.Errorf("the state directory holds %q after a reclaim, want %q", names, want)
	}
}

// A STATE DIRECTORY ANOTHER ACCOUNT COULD WRITE, OR REACHED THROUGH A LINK, IS NOT
// SERVED FROM: the engine, as root, removes and gives away names there.
func TestTheStateDirectoryMustBeTrusted(t *testing.T) {
	me := uint32(os.Getuid())
	base := t.TempDir()

	good := filepath.Join(base, "good")
	if err := os.Mkdir(good, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := trusted(good, me); err != nil {
		t.Fatalf("a state directory only root and its owner write was refused: %v", err)
	}

	sticky := filepath.Join(base, "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}

	under := filepath.Join(sticky, "state")
	if err := os.Mkdir(under, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := trusted(under, me); err != nil {
		t.Errorf("a state directory under a sticky world-writable one, as /tmp, was refused: %v", err)
	}

	if err := trusted(sticky, me); err == nil {
		t.Error("a world-writable state directory was trusted")
	}

	writable := filepath.Join(base, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(writable, 0o771); err != nil {
		t.Fatal(err)
	}

	if err := trusted(writable, me); err == nil {
		t.Error("a state directory its group may write was trusted")
	}

	inner := filepath.Join(writable, "state")
	if err := os.Mkdir(inner, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := trusted(inner, me); err == nil {
		t.Error("a state directory under one another account may write was trusted")
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}

	if err := trusted(link, me); err == nil {
		t.Error("a state directory reached through a link was trusted")
	}

	for _, p := range []string{"state", good + "/../good"} {
		if err := trusted(p, me); err == nil {
			t.Errorf("%q was trusted", p)
		}
	}

	if err := trusted(good, me+1); err == nil && me != 0 {
		t.Error("a state directory of another account's was trusted")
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

// THE ACCOUNT MUST PASS EVERY DIRECTORY ON THE WAY TO ITS PROFILE, and read its policy,
// by the class the kernel judges it by: owner, group or other, never a laxer one.
func TestTheAccountMustPassAndReadAsTheKernelWouldJudgeIt(t *testing.T) {
	parent := t.TempDir()
	state := filepath.Join(parent, "state")

	if err := os.Mkdir(state, 0o711); err != nil {
		t.Fatal(err)
	}

	// THE TEST'S OWN DIRECTORIES, above state, are made passable by anyone, so what is
	// asserted is the test's to decide.
	for _, d := range []string{filepath.Dir(parent), parent} {
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	const other = 65534 // no account the test's files belong to

	if err := passable(state, "", other, other); err != nil {
		t.Fatalf("a state directory others may pass was refused: %v", err)
	}

	if err := os.Chmod(parent, 0o710); err != nil {
		t.Fatal(err)
	}

	if err := passable(state, "", other, other); err == nil {
		t.Error("a state directory under one others cannot pass was taken as reachable")
	}

	// OTHERS MAY PASS, AND ITS GROUP MAY NOT: an account of that group may not.
	if err := os.Chmod(parent, 0o701); err != nil {
		t.Fatal(err)
	}

	if err := passable(state, "", other, uint32(os.Getgid())); err == nil && os.Getuid() != 0 {
		t.Error("an account of a group that may not pass was taken as passing, by the other class's bit")
	}

	// THE OWNER IS JUDGED BY THE OWNER'S BITS ALONE.
	if err := os.Chmod(parent, 0o011); err != nil {
		t.Fatal(err)
	}

	if err := passable(state, "", uint32(os.Getuid()), other); err == nil {
		t.Error("an owner who may not pass was taken as passing, by the others' bit")
	}

	if err := os.Chmod(parent, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := passable("relative/state", "", other, other); err == nil {
		t.Error("a relative path was taken as passable")
	}

	// A DIRECTORY OTHERS MAY LIST, so only the file's own mode is asked below.
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(state, policyFile), policyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := passable(state, policyFile, other, other); err == nil {
		t.Error("a policy others cannot read was taken as readable")
	}

	if err := os.Chmod(filepath.Join(state, policyFile), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := passable(state, policyFile, other, other); err != nil {
		t.Errorf("a policy others can read was refused: %v", err)
	}
}

// runningBrowser is a launch as Stop finds it running: a process standing for Chrome,
// which exits cleanly when it is asked to close over a CDP connection of its own, and
// the launch's profile at dir.
func runningBrowser(t *testing.T, launch, dir string) *browser {
	t.Helper()

	// READY ONLY ONCE ITS TRAP IS SET, which it says: a TERM before would end it
	// uncleanly.
	cmd := exec.Command("/bin/sh", "-c", "trap 'exit 0' TERM; echo ready; while :; do sleep 0.1; done") //nolint:noctx // ended by the test's close
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("the stand-in for Chrome did not say it was ready: %q, %v", line, err)
	}

	f := newFakeChrome(t)

	go func() {
		for c := range f.commands {
			if _, err := io.WriteString(f.out, fmt.Sprintf(`{"id":%v,"result":{}}`, c["id"])+"\x00"); err != nil {
				return
			}

			if c["method"] == "Browser.close" {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Errorf("the stand-in for Chrome could not be asked to exit: %v", err)
				}
			}
		}
	}()

	b := &browser{launch: launch, uid: testAccount, dir: dir, profile: filepath.Join(dir, "profile"), chrome: cmd, cdp: f.conn,
		exited: make(chan struct{}), reaped: make(chan struct{}), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{}}

	exited, lost, _ := child(cmd)
	b.lost = lost

	go func() {
		select {
		case <-exited:
			close(b.exited)
		case <-b.reaped:
		}
	}()

	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill() //nolint:errcheck // a stand-in already gone
			_ = cmd.Wait()         //nolint:errcheck // reaped, whatever its status
		}
	})

	return b
}

// A SAVE THAT FAILED KEEPS THE CLOSED PROFILE FOR A SAVE ASKED AGAIN, of its launch
// alone, as the stop that failed leaves it: a stop naming another launch touches nothing
// of it, a sweep spares it, and a stop of its launch packs it once the profile can be
// packed.
func TestAProfileKeptAfterAFailedSaveIsPackedWhenAskedAgain(t *testing.T) {
	state := t.TempDir()

	e := NewEngine(Config{State: state})
	e.stateOwner = uint32(os.Getuid())
	e.accountEnded = func(uint32) error { return nil }

	dir := filepath.Join(state, launchPrefix+"1")
	b := runningBrowser(t, testLaunch, dir)

	if err := os.MkdirAll(filepath.Join(b.profile, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}

	cookies := filepath.Join(b.profile, "Default", "Cookies")
	if err := os.WriteFile(cookies, []byte("signed in"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A SECOND NAME FOR THE COOKIES, which Pack refuses.
	second := filepath.Join(dir, "second-name")
	if err := os.Link(cookies, second); err != nil {
		t.Fatal(err)
	}

	e.cur = b

	if _, err := e.Stop(t.Context(), testLaunch, true); !errors.Is(err, ErrPackInvalid) {
		t.Fatalf("the stop with a save = %v, want the pack refused", err)
	}

	if got := e.Status(); got != (Report{State: StateUnsaved, Launch: testLaunch}) {
		t.Errorf("Status = %+v, want the profile kept unsaved", got)
	}

	other := strings.Repeat("f", 32)
	if _, err := e.Stop(t.Context(), other, true); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a stop of another launch: %v, want ErrNotRunning", err)
	}

	if err := e.sweep(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(cookies); err != nil {
		t.Fatalf("the kept profile did not survive a stop of another launch and a sweep: %v", err)
	}

	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}

	saved, err := e.Stop(t.Context(), testLaunch, true)
	if err != nil {
		t.Fatalf("the save asked again: %v", err)
	}
	defer saved.Body.Close()

	into := t.TempDir()
	if err := Unpack(io.LimitReader(saved.Body, saved.Size), openRoot(t, into), -1, -1); err != nil {
		t.Fatalf("the pack the save asked again answered does not restore: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(into, "Default", "Cookies")); err != nil || string(got) != "signed in" {
		t.Errorf("the restored cookies are %q, %v", got, err)
	}

	if got := e.Status(); got != (Report{State: StateIdle}) {
		t.Errorf("Status = %+v after the save, want idle", got)
	}

	// THE KEPT PACK IS A SAVE THE STOP ASKED FOR: a stop asked again without one is
	// refused, and the pack, the node's only copy, is answered still to one with it.
	if _, err := e.Stop(t.Context(), testLaunch, false); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a stop without a save of a launch whose pack is kept: %v, want ErrRequestInvalid", err)
	}

	again, err := e.Stop(t.Context(), testLaunch, true)
	if err != nil {
		t.Fatalf("the kept pack asked for again: %v", err)
	}

	_ = again.Body.Close()

	if again.Size != saved.Size {
		t.Errorf("the kept pack asked for again is %d bytes, want the %d first answered", again.Size, saved.Size)
	}

	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the packed profile's directory: %v, want it gone", err)
	}
}

// A PAGE THAT CANNOT BE PREPARED ENDS ITS BROWSER ONLY WHEN IT IS STILL THERE AND CANNOT
// BE CLOSED: a page gone under its preparation, as one a script opened and closed at
// once is, ends nothing.
func TestAPageThatCouldNotBePreparedEndsItsBrowserOnlyWhenItRemains(t *testing.T) {
	cases := map[string]struct {
		attached bool
		listed   bool
		ended    bool
	}{
		// LISTED, so only its being gone from the launch's own record can spare it.
		"gone before its close was asked": {attached: false, listed: true, ended: false},
		"gone by the time it was closed":  {attached: true, listed: false, ended: false},
		"there and not closed":            {attached: true, listed: true, ended: true},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeChrome(t)

			go func() {
				for cmd := range f.commands {
					reply := fmt.Sprintf(`{"id":%v,"error":{"code":-32602}}`, cmd["id"])

					if cmd["method"] == "Target.getTargets" {
						listed := `[]`
						if c.listed {
							listed = `[{"targetId":"T1","type":"page","url":"","title":""}]`
						}

						reply = fmt.Sprintf(`{"id":%v,"result":{"targetInfos":%s}}`, cmd["id"], listed)
					}

					if _, err := io.WriteString(f.out, reply+"\x00"); err != nil {
						return
					}
				}
			}()

			b := &browser{cdp: f.conn, attached: map[string]string{}}
			if c.attached {
				b.attached["T1"] = "S1"
			}

			e := NewEngine(Config{})

			done := make(chan struct{})

			go func() {
				defer close(done)

				e.unprepared(t.Context(), b, "S1", "T1")
			}()

			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the page's end never came")
			}

			select {
			case <-f.conn.Done():
				if !c.ended {
					t.Error("the browser was ended for a page that was gone")
				}
			case <-time.After(time.Second):
				if c.ended {
					t.Error("a page that could be neither closed nor shown gone left its browser running")
				}
			}
		})
	}
}

// WHAT AN EARLIER ENGINE LEFT THAT CANNOT BE REMOVED KEEPS THIS ONE FROM SERVING: the
// next launch's Chrome would be in its reach.
func TestALeftoverThatCannotBeRemovedRefusesToServe(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes what the test makes unremovable")
	}

	state := t.TempDir()
	locked := filepath.Join(state, launchPrefix+"7", "locked")

	if err := os.MkdirAll(filepath.Join(locked, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o700); err != nil {
			t.Errorf("the test's own directory could not be given back: %v", err)
		}
	})

	e := NewEngine(Config{State: state})
	e.stateOwner = uint32(os.Getuid())

	// THE STATE DIRECTORY ITSELF IS ONE THE ENGINE TAKES, so only the leftover refuses.
	if err := e.stateDir(); err != nil {
		t.Fatalf("the test's state directory was refused: %v", err)
	}

	ls := Listeners{Control: listen(t), CDP: listen(t), View: listen(t), Input: listen(t)}

	err := ServeOn(t.Context(), e, ls)
	if err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("ServeOn = %v, want a refusal for the leftover", err)
	}

	for name, l := range map[string]net.Listener{"control": ls.Control, "cdp": ls.CDP, "view": ls.View, "input": ls.Input} {
		if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("the %s listener was left open: %v", name, err)
		}
	}
}

// NOTHING IS MADE THROUGH A LINK: a state directory under one is refused before it is
// made, and nothing is made where the link leads.
func TestAStateDirectoryUnderALinkIsNeverMade(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o711); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(Config{State: filepath.Join(base, "link", "browser")})
	e.stateOwner = uint32(os.Getuid())

	if err := e.stateDir(); err == nil {
		t.Fatal("a state directory under a link was taken")
	}

	if _, err := os.Lstat(filepath.Join(elsewhere, "browser")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("something was made where the link leads: %v", err)
	}
}

// A POLICY CHROME CANNOT FIND BY LISTING ITS DIRECTORY IS NO POLICY.
func TestThePolicyDirectoryMustBeListable(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range []string{filepath.Dir(base), base} {
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(base, policyFile), policyBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	const other = 65534

	if err := passable(base, policyFile, other, other); err == nil {
		t.Error("a policy in a directory others may not list was taken as readable")
	}

	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := passable(base, policyFile, other, other); err != nil {
		t.Errorf("a policy others can list and read was refused: %v", err)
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

// A COMMIT OF A PAGE'S MAIN FRAME, AS CHROME WRITES IT INTO THE ENGINE'S PIPE, IS A NEW
// DOCUMENT AS SOON AS IT IS READ, with no events loop running at all; a subframe's is not.
// Each commit is judged on its own: the reader reads in order, so another page's commit
// read after a subframe's proves the subframe's was read.
func TestAMainFrameCommitInThePipeMakesANewDocument(t *testing.T) {
	f := newFakeChrome(t)

	b := &browser{cdp: f.conn, hub: newHub(&fakeCaller{}, quiet()), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{}}
	b.hub.addPage("S1", "T1", "https://a.example/", "")
	b.hub.addPage("S2", "T2", "https://b.example/", "")
	b.watchCommits()

	doc := func(session string) uint64 {
		b.hub.mu.Lock()
		defer b.hub.mu.Unlock()

		for _, p := range b.hub.pages {
			if p.session == session {
				return p.doc
			}
		}

		t.Fatalf("no page %s", session)

		return 0
	}

	// DOCUMENTS ARE NUMBERED ACROSS PAGES, so a commit is a page's number changing.
	first := map[string]uint64{"S1": doc("S1"), "S2": doc("S2")}

	waitForNew := func(session string) {
		t.Helper()

		for deadline := time.Now().Add(10 * time.Second); doc(session) == first[session]; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s is still document %d: a commit of its main frame was not taken as it was read",
					session, first[session])
			}
		}
	}

	f.write(t, `{"method":"Page.frameNavigated","sessionId":"S1","params":{"frame":{"id":"F2","parentId":"F1","url":"https://ads.example/"}}}`)
	f.write(t, `{"method":"Page.frameNavigated","sessionId":"S2","params":{"frame":{"id":"G1","url":"https://c.example/"}}}`)
	waitForNew("S2")

	if got := doc("S1"); got != first["S1"] {
		t.Errorf("a subframe's commit made S1 document %d, want %d", got, first["S1"])
	}

	f.write(t, `{"method":"Page.frameNavigated","sessionId":"S1","params":{"frame":{"id":"F1","url":"https://d.example/"}}}`)
	waitForNew("S1")
}

// testAccount is the browser account a unit test's launches name: never the test's own,
// and never ended for real, since the engine's seam stands in.
const testAccount = 4242

// NOTHING IS PACKED OR REMOVED WHILE ANYTHING OF THE ACCOUNT MAY RUN: a stop whose
// account could not be proved empty keeps the profile and the launch and answers
// internal, and a stop of the launch asked again, once the account is empty, packs the
// profile Chrome closed cleanly. A launch is not started while the account may run.
func TestNothingOfTheAccountMayOutliveALaunch(t *testing.T) {
	state := t.TempDir()

	// THE TEST'S DIRECTORIES ARE PASSABLE BY ANYONE, so a launch's refusal below is the
	// account's and not its path's.
	for _, d := range []string{filepath.Dir(state), state} {
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	e := NewEngine(Config{State: state})
	e.stateOwner = uint32(os.Getuid())

	var (
		asked []uint32
		empty bool
	)

	e.accountEnded = func(uid uint32) error {
		asked = append(asked, uid)

		if empty {
			return nil
		}

		return errAccountNotEnded
	}

	dir := filepath.Join(state, launchPrefix+"1")
	b := runningBrowser(t, testLaunch, dir)

	if err := os.MkdirAll(filepath.Join(b.profile, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(b.profile, "Default", "Cookies"), []byte("signed in"), 0o600); err != nil {
		t.Fatal(err)
	}

	e.cur = b

	if _, err := e.Stop(t.Context(), testLaunch, true); !errors.Is(err, ErrInternal) {
		t.Errorf("a stop whose account could not be proved empty: %v, want ErrInternal", err)
	}

	if got := e.Status(); got != (Report{State: StateUnsaved, Launch: testLaunch}) {
		t.Errorf("Status = %+v, want the profile and launch kept", got)
	}

	if _, err := os.Stat(filepath.Join(b.profile, "Default", "Cookies")); err != nil {
		t.Fatalf("the profile of a clean close was not kept: %v", err)
	}

	pb := &browser{uid: testAccount, gid: testAccount}
	if err := e.prepare(pb, nil); !errors.Is(err, ErrInternal) {
		t.Errorf("a launch while the account may run: %v, want ErrInternal", err)
	}

	// A LAUNCH REFUSED LEAVES THE KEPT PROFILE: nothing is removed while the account may
	// still be writing it.
	if _, err := os.Stat(filepath.Join(b.profile, "Default", "Cookies")); err != nil {
		t.Fatalf("a launch refused for the account removed the kept profile: %v", err)
	}

	// A STOP ASKED AGAIN WHILE THE ACCOUNT STILL RUNS keeps it all, and says so again.
	if _, err := e.Stop(t.Context(), testLaunch, true); !errors.Is(err, ErrInternal) {
		t.Errorf("a stop asked again while the account still ran: %v, want ErrInternal", err)
	}

	// AND ASKS WHAT THE FIRST ASKED: a save is never made a discard.
	if _, err := e.Stop(t.Context(), testLaunch, false); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a stop asked again without the save the first asked for: %v, want ErrRequestInvalid", err)
	}

	if !slices.Equal(asked, []uint32{testAccount, testAccount, testAccount}) {
		t.Errorf("the accounts asked to end were %v, want the launch's at its stop, at the next launch and at "+
			"the stop asked again", asked)
	}

	if _, err := os.Stat(filepath.Join(b.profile, "Default", "Cookies")); err != nil {
		t.Fatalf("the kept profile went while the account could still run: %v", err)
	}

	empty = true

	saved, err := e.Stop(t.Context(), testLaunch, true)
	if err != nil {
		t.Fatalf("the stop asked again, the account empty: %v", err)
	}
	defer saved.Body.Close()

	into := t.TempDir()
	if err := Unpack(io.LimitReader(saved.Body, saved.Size), openRoot(t, into), -1, -1); err != nil {
		t.Fatalf("the pack does not restore: %v", err)
	}

	if got, err := os.ReadFile(filepath.Join(into, "Default", "Cookies")); err != nil || string(got) != "signed in" {
		t.Errorf("the restored cookies are %q, %v", got, err)
	}
}

// THE ACCOUNT ENDED IS NEVER ROOT'S OR THE ENGINE'S OWN.
func TestEndingAnAccountRefusesRootsAndItsOwn(t *testing.T) {
	for _, uid := range []uint32{0, uint32(os.Getuid())} {
		if err := endAccount(uid); err == nil {
			t.Errorf("endAccount(%d) was not refused", uid)
		}
	}
}

// A PROCESS'S OWNER IS READ AS THE KERNEL HAS IT: this test's own; and one gone is
// told as gone, never as the walk's failure.
func TestAProcesssOwnerIsReadFromItsStatus(t *testing.T) {
	uid, err := processOwner(os.Getpid())
	if err != nil || uid != uint32(os.Getuid()) {
		t.Errorf("processOwner(self) = %d, %v; want %d", uid, err, os.Getuid())
	}

	if _, err := processOwner(1 << 30); !gone(err) {
		t.Errorf("processOwner of no process = %v, want it gone", err)
	}
}

// A PAGE'S PLACE IS WHEN IT ATTACHED: two pages attached in turn, the first's
// preparation held until the second's has ended, leave the second the newer, and the
// one watched.
func TestPagesKeepTheOrderTheyAttachedInThroughTheirPreparation(t *testing.T) {
	f := newFakeChrome(t)
	release := make(chan struct{})

	go func() {
		for c := range f.commands {
			if c["sessionId"] == "S1" {
				go func(id any) {
					<-release
					_, _ = io.WriteString(f.out, fmt.Sprintf(`{"id":%v,"result":{}}`, id)+"\x00") //nolint:errcheck // a test that ended
				}(c["id"])

				continue
			}

			if _, err := io.WriteString(f.out, fmt.Sprintf(`{"id":%v,"result":{}}`, c["id"])+"\x00"); err != nil {
				return
			}
		}
	}()

	b := &browser{cdp: f.conn, hub: newHub(&fakeCaller{}, quiet()), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{},
		order: map[string]uint64{}}

	e := NewEngine(Config{})

	done := make(chan struct{})

	go func() {
		defer close(done)

		e.events(t.Context(), b)
	}()

	for _, n := range []string{"1", "2"} {
		f.write(t, `{"method":"Target.attachedToTarget","params":{"sessionId":"S`+n+`","targetInfo":{"targetId":"T`+n+
			`","type":"page","url":"","title":""},"waitingForDebugger":false}}`)
	}

	published := func(target string) bool {
		b.hub.mu.Lock()
		defer b.hub.mu.Unlock()

		return slices.ContainsFunc(b.hub.pages, func(p livePage) bool { return p.target == target })
	}

	for deadline := time.Now().Add(10 * time.Second); !published("T2"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second page was never published")
		}
	}

	close(release)

	for deadline := time.Now().Add(10 * time.Second); !published("T1"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first page was never published")
		}
	}

	b.hub.mu.Lock()
	current, _ := b.hub.currentLocked()
	b.hub.mu.Unlock()

	if current.target != "T2" {
		t.Errorf("the page watched is %q, want T2, which attached last though it was prepared first", current.target)
	}

	_ = f.out.Close()
	<-done
	b.loops.Wait()
}

// A PROFILE CHROME DID NOT CLOSE CLEANLY IS NEVER SAVED, even by a stop asked again once
// the account is empty.
func TestAProfileThatDidNotCloseCleanlyIsNeverSaved(t *testing.T) {
	state := t.TempDir()

	e := NewEngine(Config{State: state})
	e.stateOwner = uint32(os.Getuid())
	e.accountEnded = func(uint32) error { return nil }

	dir := filepath.Join(state, launchPrefix+"1")
	if err := os.MkdirAll(filepath.Join(dir, "profile", "Default"), 0o700); err != nil {
		t.Fatal(err)
	}

	e.keepPending(&browser{launch: testLaunch, uid: testAccount, dir: dir, profile: filepath.Join(dir, "profile"),
		closedClean: false, saveAsked: true})

	if _, err := e.Stop(t.Context(), testLaunch, true); !errors.Is(err, ErrUncleanExit) {
		t.Errorf("a save of a profile that did not close cleanly: %v, want ErrUncleanExit", err)
	}

	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the profile that could not be saved was left: %v", err)
	}
}

// AN ACCESS LIST THAT GRANTS THE ACCOUNT WHAT THE BITS DENY makes a policy file one
// Chrome reads: it is judged, not skipped as unreadable.
func TestAPolicyFileAnAccessListLetsTheAccountReadIsJudged(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, []byte(`{"PasswordManagerEnabled": true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	grantRead(t, other, browserAccountID)

	if err := installPolicy(dir, uint32(os.Getuid()), browserAccountID, browserAccountID); err == nil {
		t.Error("a policy file an access list lets the account read was skipped as unreadable")
	}
}

// THE FILE CHECKED IS THE FILE RUN: a program named by a bare or relative name, which exec
// would look up elsewhere, is refused before anything is checked.
func TestAProgramNotNamedByAnAbsolutePathIsRefused(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"sh", "bin/sh", "/bin/../bin/sh", "/bin//sh"} {
		if ok, err := executable(path, 0); ok || err == nil {
			t.Errorf("executable(%q) = %v, %v; want a refusal", path, ok, err)
		}
	}

	if ok, err := executable("/bin/sh", 0); !ok || err != nil {
		t.Errorf("executable(/bin/sh) = %v, %v", ok, err)
	}
}

// A LOST WATCH IS ANSWERED BY ONE WAIT ON THE PROCESS'S OWN HANDLE, and from then that
// wait alone: a reap asked again finds it, and what follows a reap is done once.
func TestALostWatchIsAnsweredByOneWaitOnTheProcess(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var lost atomic.Bool

	lost.Store(true)

	var (
		fb    fallbackWait
		after atomic.Int32
	)

	never := make(chan struct{})

	for range 2 {
		//nolint:errcheck // the wait's error is the kill's, whatever it reads
		if ok, _ := reapProcess(cmd, never, &lost, &fb, func() { after.Add(1) }); !ok {
			t.Fatal("a process whose watch was lost was not reaped")
		}
	}

	if cmd.ProcessState == nil {
		t.Error("the process was answered reaped and was not")
	}

	if n := after.Load(); n != 1 {
		t.Errorf("what follows a reap was done %d times, want once", n)
	}
}

// A FRAME CHROME WROTE BEFORE A COMMIT IS STAMPED WITH THE LAST DOCUMENT AS IT IS READ:
// the engine's own events loop, reaching it after the commit, hands the hub that stamp,
// and the frame is acknowledged and never counted as showing the new document. A frame
// written after the commit shows it.
func TestAFrameReadBeforeACommitNeverShowsTheNewDocument(t *testing.T) {
	f := newFakeChrome(t)
	caller := &fakeCaller{}

	b := &browser{cdp: f.conn, hub: newHub(caller, quiet()), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{},
		order: map[string]uint64{}}
	b.hub.addPage("S1", "T1", "https://a.example/", "")
	b.watchCommits()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go b.hub.run(ctx)

	v, _ := b.hub.join(false)
	if v == nil {
		t.Fatal("no viewer joined")
	}

	waitUntil := func(what string, cond func() bool) {
		t.Helper()

		for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}

	shown := func() bool {
		b.hub.mu.Lock()
		defer b.hub.mu.Unlock()

		p, ok := b.hub.castingLocked()

		return ok && p.shown
	}

	waitUntil("the page was never cast", func() bool {
		b.hub.mu.Lock()
		defer b.hub.mu.Unlock()

		return b.hub.casting == "S1"
	})

	before := b.hub.docOf("S1")
	frame := `{"method":"Page.screencastFrame","sessionId":"S1","params":{"data":"cGl4ZWxz","sessionId":%d,"metadata":{}}}`

	// BOTH ARE READ BEFORE ANYTHING HANDLES EITHER: no events loop runs yet.
	f.write(t, fmt.Sprintf(frame, 1))
	f.write(t, `{"method":"Page.frameNavigated","sessionId":"S1","params":{"frame":{"id":"F1","url":"https://b.example/"}}}`)
	waitUntil("the commit was not taken as it was read", func() bool { return b.hub.docOf("S1") != before })

	go NewEngine(Config{}).events(ctx, b)

	// THE LOOP HANDLES ONE EVENT AT A TIME: a frame for no page, written after, is
	// acknowledged only once the stale frame has been judged in full.
	f.write(t, `{"method":"Page.screencastFrame","sessionId":"S9","params":{"data":"bm9uZQ==","sessionId":9,"metadata":{}}}`)
	waitUntil("the frame written after was never acknowledged", func() bool {
		return slices.Contains(caller.of("Page.screencastFrameAck"), "S9")
	})

	// THE STALE FRAME IS ACKNOWLEDGED ALL THE SAME: Chrome sends nothing more until it is.
	// Each acknowledgement goes on its own, so it is waited for.
	waitUntil("the frame read before the commit was never acknowledged", func() bool {
		return slices.Contains(caller.of("Page.screencastFrameAck"), "S1")
	})

	if shown() {
		t.Fatal("a frame read before the commit showed the new document")
	}

	if _, ok := frameOf(v); ok {
		t.Fatal("a frame read before the commit was sent to a viewer")
	}

	f.write(t, `{"method":"Page.screencastFrame","sessionId":"S1","params":{"data":"ZnJlc2g=","sessionId":2,"metadata":{}}}`)
	waitUntil("a frame of the new document did not show it", shown)

	if got, ok := frameOf(v); !ok || !bytes.Contains(got, []byte("fresh")) {
		t.Errorf("the viewer was sent %q, want the new document's frame", got)
	}
}

// A PROGRAM REACHED THROUGH A DIRECTORY ANOTHER ACCOUNT MAY WRITE IS REFUSED: whoever may
// write it could put another file there between the check and the run.
func TestAProgramAnotherAccountCouldReplaceIsRefused(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}

	program := filepath.Join(open, "chrome")
	if err := forkSafeWriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	owner := uint32(os.Getuid())

	if ok, err := executable(program, owner); !ok || err != nil {
		t.Fatalf("a program only its owner may change: %v, %v", ok, err)
	}

	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	if ok, err := executable(program, owner); ok || err == nil {
		t.Error("a program in a directory any account may write was taken")
	}

	// AND THROUGH A LINK, the directory it leads through judged as well.
	link := filepath.Join(dir, "linked")
	if err := os.Symlink(program, link); err != nil {
		t.Fatal(err)
	}

	if ok, err := executable(link, owner); ok || err == nil {
		t.Error("a program reached by a link through a directory any account may write was taken")
	}

	// A PROGRAM ANOTHER ACCOUNT OWNS, which its owner may change: only root can give one.
	if os.Getuid() != 0 {
		return
	}

	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chown(program, browserAccountID, browserAccountID); err != nil {
		t.Fatal(err)
	}

	if ok, err := executable(program, owner); ok || err == nil {
		t.Error("a program another account owns was taken")
	}
}

// A CLEAN EXIT WHOSE WATCH WAS LOST IS STILL A CLEAN EXIT: the wait on Chrome's own handle
// answers it, not the watch's silence.
func TestACleanExitWhoseWatchWasLostIsClean(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	lost := new(atomic.Bool)
	lost.Store(true)

	b := &browser{chrome: cmd, exited: make(chan struct{}), lost: lost, reaped: make(chan struct{})}

	if !chromeExited(b, 10*time.Second) {
		t.Fatal("a Chrome that exited, its watch lost, was taken for one still running")
	}

	reaped, err := reapChrome(b)
	if !reaped || err != nil {
		t.Errorf("reapChrome = %v, %v; want reaped with its clean status", reaped, err)
	}

	select {
	case <-b.reaped:
	default:
		t.Error("the launch was not told its Chrome was reaped")
	}
}

// A CHROME THAT WILL NOT EXIT, ITS WATCH LOST, IS STILL KILLED: a reap kills it through its
// handle before it joins the wait on it, and a stop asked again finds it reaped.
func TestAChromeWhoseWatchWasLostIsKilledByAReap(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	lost := new(atomic.Bool)
	lost.Store(true)

	b := &browser{chrome: cmd, exited: make(chan struct{}), lost: lost, reaped: make(chan struct{})}

	if chromeExited(b, 200*time.Millisecond) {
		t.Fatal("a Chrome still running was taken for one that exited")
	}

	//nolint:errcheck // the wait's error is the kill's
	if reaped, _ := reapChrome(b); !reaped {
		t.Error("a Chrome whose watch was lost was not killed and reaped")
	}

	if cmd.ProcessState == nil {
		t.Error("the process was not reaped")
	}
}

// A CHROME THAT EXITS BY ITSELF, ITS WATCH LOST, IS TOLD AS EXITED: the wait on its handle
// answers for the watch, and the launch's exit is closed.
func TestAChromeThatExitsAfterItsWatchWasLostIsToldExited(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	b := &browser{chrome: cmd, exited: make(chan struct{}), reaped: make(chan struct{})}
	watchLost := make(chan struct{})
	close(watchLost)

	go b.observe(make(chan struct{}), watchLost)

	if !within(b.exited, 10*time.Second) {
		t.Fatal("a Chrome that exited after its watch was lost was never told as exited")
	}

	if reaped, err := b.chromeWait.result(); !reaped || err != nil {
		t.Errorf("the wait on its handle found %v, %v; want reaped cleanly", reaped, err)
	}
}

// grantRead gives the account uid read of path by an access list: user::rw-,
// user:<uid>:r--, group::---, mask::r--, other::---, as the kernel's
// system.posix_acl_access holds it (version 2, then tag, permission and id each). A file
// system that keeps none skips the test.
func grantRead(t *testing.T, path string, uid uint32) {
	t.Helper()

	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 6, 0xffffffff}, {0x02, 4, uid}, {0x04, 0, 0xffffffff}, {0x10, 4, 0xffffffff}, {0x20, 0, 0xffffffff}} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}

	if err := unix.Setxattr(path, "system.posix_acl_access", acl, 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("this file system keeps no access lists")
		}

		t.Fatal(err)
	}
}

// AN ACCESS LIST ON A FONT IS PART OF THE DIGEST: the same bytes, mode and owner that
// another account may now read, or not, are another set of fonts.
func TestAFontsAccessListIsPartOfTheDigest(t *testing.T) {
	t.Parallel()

	fonts := t.TempDir()
	font := filepath.Join(fonts, "font.ttf")

	if err := os.WriteFile(font, []byte("glyphs"), 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	grantRead(t, font, browserAccountID)

	info, err := os.Stat(font)
	if err != nil {
		t.Fatal(err)
	}

	one, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if before == one {
		t.Error("an access list on a font left the digest as it was")
	}

	// THE SAME MASK, SO THE SAME MODE, FOR ANOTHER ACCOUNT: only the list itself differs.
	grantRead(t, font, browserAccountID+1)

	again, err := os.Stat(font)
	if err != nil {
		t.Fatal(err)
	}

	if again.Mode() != info.Mode() {
		t.Fatalf("the mode moved from %v to %v; the case needs it held", info.Mode(), again.Mode())
	}

	other, err := FontDigest([]string{fonts})
	if err != nil {
		t.Fatal(err)
	}

	if other == one {
		t.Error("an access list granting another account left the digest as it was")
	}
}

// A PROGRAM NAMED AS A DIRECTORY IS NO PROGRAM: a link to it with a trailing "/", which
// exec would refuse, is refused before anything is discarded for the launch.
func TestAProgramNamedAsADirectoryIsRefused(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	program := filepath.Join(dir, "chrome")
	if err := forkSafeWriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "linked")
	if err := os.Symlink(program+"/", link); err != nil {
		t.Fatal(err)
	}

	if ok, err := executable(link, uint32(os.Getuid())); ok || err == nil {
		t.Errorf("executable of a link to %s/ = %v, %v; want a refusal", program, ok, err)
	}
}

// NO CHROME WITHOUT THE PROOF ITS WHOLE PATH WAS TAKEN (#1022): a start where the proof is
// missing is answered as no Chrome, which ends its fork, and runs nothing.
func TestAStartWithoutTheHardeningsProofRunsNoChrome(t *testing.T) {
	e, marker, ran := testEngine(t)

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(e.hardened); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Start(t.Context(), validIdentity(), false, nil); !errors.Is(err, ErrChromeAbsent) {
		t.Errorf("Start without the hardening's proof = %v, want ErrChromeAbsent", err)
	}

	notRun(t, ran, "without the hardening's proof")
}

// A PROOF OF ANOTHER CHROME ADMITS NOT THIS ONE: an engine whose Chrome is not the one the
// proof names runs none.
func TestAProofOfAnotherChromeAdmitsNone(t *testing.T) {
	e, marker, ran := testEngine(t)

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(e.hardened, proofOf("/opt/other/chrome"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Start(t.Context(), validIdentity(), false, nil); !errors.Is(err, ErrChromeAbsent) {
		t.Errorf("Start with a proof of another Chrome = %v, want ErrChromeAbsent", err)
	}

	notRun(t, ran, "with a proof of another Chrome")
}

// A PROOF THAT IS SHOWN TO BE NONE ADMITS NO CHROME, AND ONE THAT COULD NOT BE READ IS
// COULD-NOT-TELL: a directory at the proof's name, a proof longer than its bound or one
// naming this Chrome with more after it is no Chrome, ended by the node; a proof's
// directory that cannot be read is an internal failure, retried.
func TestAProofIsJudgedThreeWays(t *testing.T) {
	cases := []struct {
		name  string
		plant func(t *testing.T, e *Engine, chrome string)
		want  error
	}{
		{"a directory at its name", func(t *testing.T, e *Engine, _ string) {
			t.Helper()

			if err := os.Mkdir(e.hardened, 0o755); err != nil {
				t.Fatal(err)
			}
		}, ErrChromeAbsent},
		{"this Chrome with more after it", func(t *testing.T, e *Engine, chrome string) {
			t.Helper()

			if err := os.WriteFile(e.hardened, append(proofOf(chrome), 'x'), 0o644); err != nil {
				t.Fatal(err)
			}
		}, ErrChromeAbsent},
		{"longer than its bound", func(t *testing.T, e *Engine, chrome string) {
			t.Helper()

			long := append(proofOf(chrome), bytes.Repeat([]byte{'x'}, maxProof)...)
			if err := os.WriteFile(e.hardened, long, 0o644); err != nil {
				t.Fatal(err)
			}
		}, ErrChromeAbsent},
		{"in a directory that cannot be read", func(t *testing.T, e *Engine, _ string) {
			t.Helper()

			// A NAME TOO LONG FOR THE KERNEL is a read that failed, never an absence.
			e.hardened = filepath.Join(filepath.Dir(e.hardened), strings.Repeat("d", 300), "proof")
		}, ErrInternal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, marker, ran := testEngine(t)

			if err := os.WriteFile(marker, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(e.hardened); err != nil {
				t.Fatal(err)
			}

			tc.plant(t, e, e.cfg.Chrome)

			if _, err := e.Start(t.Context(), validIdentity(), false, nil); !errors.Is(err, tc.want) {
				t.Errorf("Start with a proof %s = %v, want %v", tc.name, err, tc.want)
			}

			notRun(t, ran, "with a proof "+tc.name)
		})
	}
}

// THE BARRIER'S PROOF THAT COULD NOT BE READ IS COULD-NOT-TELL: both proofs live in one
// directory, and a read of it that failed is an internal failure the node retries, never
// a fork that will not be made unique, which it would end.
func TestABarrierProofThatCouldNotBeReadIsCouldNotTell(t *testing.T) {
	e, _, ran := testEngine(t)

	// A NAME TOO LONG FOR THE KERNEL is a read that failed, never an absence: the barrier's
	// marker alone, so the hardening's proof, which stays valid, cannot answer for it.
	e.marker = filepath.Join(t.TempDir(), strings.Repeat("d", 300), "unique")

	if _, err := e.Start(t.Context(), validIdentity(), false, nil); !errors.Is(err, ErrInternal) {
		t.Errorf("Start with the proofs' directory unreadable = %v, want ErrInternal", err)
	}

	notRun(t, ran, "with the proofs' directory unreadable")
}

// A PROOF EXACTLY AS LONG AS ITS BOUND IS READ WHOLE, AND ONE BYTE MORE IS NONE: a reader
// that stopped at the bound would take the longer one for the shorter.
func TestAProofIsReadToItsBoundAndNoFurther(t *testing.T) {
	dir := t.TempDir()
	proof := filepath.Join(dir, "browser-path")
	owner := uint32(os.Getuid())

	chrome := "/" + strings.Repeat("c", maxProof-2)
	if len(proofOf(chrome)) != maxProof {
		t.Fatalf("the proof is %d bytes, want %d", len(proofOf(chrome)), maxProof)
	}

	if err := os.WriteFile(proof, proofOf(chrome), 0o644); err != nil {
		t.Fatal(err)
	}

	if taken, err := pathTaken(proof, owner, chrome); err != nil || !taken {
		t.Errorf("a proof of exactly its bound is taken %t (%v), want it taken", taken, err)
	}

	if err := os.WriteFile(proof, append(proofOf(chrome), 'x'), 0o644); err != nil {
		t.Fatal(err)
	}

	if taken, err := pathTaken(proof, owner, chrome); err != nil || taken {
		t.Errorf("a proof one byte past its bound is taken %t (%v), want it not taken", taken, err)
	}
}
