//go:build linux

package realsandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/regularfile"
)

// teardownMargin is what the outer run keeps of its deadline for the sandbox's teardown
// after the inner run's own; minInner is the least an inner run is started with.
const (
	teardownMargin = 4 * time.Minute
	minInner       = time.Minute
)

// netnsEtc is where `ip netns exec` finds the files it binds over /etc for a namespace,
// and netnsRun where `ip netns add` pins a named one.
const (
	netnsEtc = "/etc/netns"
	netnsRun = "/run/netns"
)

// sandboxName is a sandbox's namespace name, whole: nothing a path could escape through.
var sandboxName = regexp.MustCompile(`^billet-selftest-[0-9a-f]{6}$`)

// plainPath is a path that is safe to write into a shell script as it is.
var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._+-]+$`)

// command is one command a sandbox is built, run or taken down with: its program and
// arguments are this package's own or the test's environment, an operator's.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: the sandbox's own commands
}

// Enter answers the sandbox this test runs in, and true, inside one. In the machine's first
// network namespace it builds one, runs this test again inside it, and answers false: this
// run's outcome is then the inner run's (it passes, fails or skips as that one did), and the
// caller returns at once, since its test has already run. A namespace that is neither the
// machine's first nor the sandbox the environment names is refused, since nothing says what
// else it holds. The caller is root and has decided the test can run here.
//
//	sandbox, ok := realsandbox.Enter(t)
//	if !ok {
//		return
//	}
//
// Unsandboxed holds every caller to that shape.
func Enter(t *testing.T) (Sandbox, bool) {
	t.Helper()

	if name := os.Getenv(EnvName); name != "" {
		return inside(t, name), true
	}

	first, err := inFirstNamespace()
	if err != nil {
		t.Fatalf("realsandbox: could not tell which network namespace this test runs in: %v", err)
	}

	if !first {
		t.Fatal("realsandbox: this test runs in a network namespace that is neither the machine's own nor a " +
			"sandbox's; run it in the machine's, and it runs itself in a sandbox of its own")
	}

	// TIME FOR THE RUN AND THE TEARDOWN BEFORE ANYTHING IS MADE.
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < teardownMargin+minInner {
		t.Fatalf("realsandbox: %s is left before the test's deadline, less than a sandbox's run and teardown",
			time.Until(deadline))
	}

	// A SIGNAL TO THIS RUN ENDS THE INNER ONE AND LETS THE TEARDOWN RUN, rather than end this
	// process with the sandbox left behind: held from before anything is made until after
	// the teardown (cleanups run last-registered first).
	signalled, stop := signal.NotifyContext(context.WithoutCancel(t.Context()), syscall.SIGTERM, syscall.SIGINT)
	t.Cleanup(stop)

	s := build(signalled, t)

	// THE OUTER RUN HAS NO BODY OF ITS OWN: the inner run's outcome is the test's. A pass
	// returns, so this run passes as the caller returns; a skip is a skip here too.
	if runInside(signalled, t, s) == resultSkip {
		t.SkipNow()
	}

	return outerRun, false
}

// Inside answers the sandbox this run is inside, proved as Enter's inner run proves it, and
// fails t anywhere else: for a helper that acts only inside a sandbox its test entered, such
// as one that drops the namespace's tables. It never builds one.
func Inside(t *testing.T) Sandbox {
	t.Helper()

	name := os.Getenv(EnvName)
	if name == "" {
		t.Fatalf("realsandbox: %s is not set, so this run is not inside a sandbox its test entered", EnvName)
	}

	return verified(t, name)
}

// inside is the sandbox named name, verified, whose test's outcome is recorded for the outer
// run when it ends.
func inside(t *testing.T, name string) Sandbox {
	t.Helper()

	s := verified(t, name)
	recordOutcome(t)

	return s
}

// verified is the sandbox named name, read from the environment the outer run gave, once
// this process proves its network namespace is that one, by the device and inode of the
// namespace `ip netns add` pinned under its name.
func verified(t *testing.T, name string) Sandbox {
	t.Helper()

	if !sandboxName.MatchString(name) {
		t.Fatalf("realsandbox: %s=%q does not name a sandbox", EnvName, name)
	}

	same, err := sameNamespace("/proc/thread-self/ns/net", filepath.Join(netnsRun, name))
	if err != nil || !same {
		t.Fatalf("realsandbox: %s=%s, and this process does not run in that namespace (%v)", EnvName, name, err)
	}

	// AND NOT THE MACHINE'S, whatever name was pinned to it.
	if first, err := inFirstNamespace(); err != nil || first {
		t.Fatalf("realsandbox: %s=%s names the machine's own network namespace, or that could not be told (%v)",
			EnvName, name, err)
	}

	// WITH A /run/netns OF ITS OWN (innerSetup), never another's: the sandbox's staging mount
	// itself, a filesystem apart from the directory it is made in. A namespace it names there
	// goes with its run even when its timeout ended it.
	var here, stage, parent syscall.Stat_t

	statErr := errors.Join(syscall.Stat(netnsRun, &here), syscall.Stat(stagePrefix+name, &stage),
		syscall.Stat(stagePrefix, &parent))
	if statErr != nil || here.Dev != stage.Dev || here.Ino != stage.Ino || stage.Dev == parent.Dev {
		t.Fatalf("realsandbox: this run's %s is not %s's own staging mount, or that could not be told (%v): only "+
			"Enter's outer run starts a run that enters", netnsRun, name, statErr)
	}

	// THE BRIDGE AND THE CHROOT BASE ARE THE VERIFIED NAME'S, never what an environment
	// says: one that disagrees is a stale one, refused.
	tag := strings.TrimPrefix(name, "billet-selftest-")

	s := Sandbox{
		Name: name, Bridge: "bst" + tag, RBD: os.Getenv(EnvRBD), ChrootBase: chrootBase(tag),
		JailUIDMin: jailUIDMin(t), JailUIDCount: DefaultJailUIDCount,
	}

	for env, want := range map[string]string{EnvBridge: s.Bridge, EnvChrootBase: s.ChrootBase} {
		if got := os.Getenv(env); got != want {
			t.Fatalf("realsandbox: %s=%q, and %s's is %q", env, got, name, want)
		}
	}

	return s
}

// recordOutcome writes, when t ends, its outcome to the file the outer run named, for the
// outer run to carry out: registered here, so it runs after every cleanup the test
// registers from now on, which may still fail it. A test that ends without running its
// cleanups (its binary's timeout) records nothing, which the outer run reads as a failure.
func recordOutcome(t *testing.T) {
	t.Helper()

	path := os.Getenv(EnvResult)
	if path == "" {
		t.Fatalf("realsandbox: %s is not set, so this run's outcome could not be carried out: a test that enters "+
			"runs only in a sandbox its own outer run built, never in a held one", EnvResult)
	}

	// A FILE YET TO BE WRITTEN IN A DIRECTORY ROOT ALONE MAY WRITE IN, as the outer run's own
	// temporary directory is: never /dev/null, a file already there, or a directory another may
	// write in. (A root operator who names such a directory of their own on purpose is not
	// refused; this keeps out mistakes, not root.) The directory is held open from here, and the
	// file made in it, exclusively and following no link, so nothing renamed meanwhile takes the
	// write.
	if !filepath.IsAbs(path) {
		t.Fatalf("realsandbox: %s=%q is not an absolute path, as only Enter's outer run names", EnvResult, path)
	}

	dirFD, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("realsandbox: open the directory of %s=%q: %v", EnvResult, path, err)
	}

	var dir unix.Stat_t

	if err := unix.Fstat(dirFD, &dir); err != nil || dir.Uid != 0 || dir.Mode&0o077 != 0 {
		_ = unix.Close(dirFD)

		t.Fatalf("realsandbox: the directory of %s=%q is not root's alone, as only Enter's outer run names (owner %d, "+
			"mode %o, %v)", EnvResult, path, dir.Uid, dir.Mode&0o7777, err)
	}

	leaf := filepath.Base(path)

	if err := unix.Fstatat(dirFD, leaf, &dir, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
		_ = unix.Close(dirFD)

		t.Fatalf("realsandbox: %s=%q is already there, or that could not be told (%v), so it is not this run's",
			EnvResult, path, err)
	}

	t.Cleanup(func() {
		defer unix.Close(dirFD)

		outcome := resultPass

		switch {
		case t.Failed():
			outcome = resultFail
		case t.Skipped():
			outcome = resultSkip
		}

		fd, err := unix.Openat(dirFD, leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			t.Errorf("realsandbox: record this run's outcome in %s: %v", path, err)

			return
		}

		f := os.NewFile(uintptr(fd), path)
		if _, err := f.WriteString(outcome); err != nil {
			t.Errorf("realsandbox: record this run's outcome in %s: %v", path, err)
		}

		if err := f.Close(); err != nil {
			t.Errorf("realsandbox: record this run's outcome in %s: %v", path, err)
		}
	})
}

// sameNamespace says whether two namespace files name one namespace.
func sameNamespace(a, b string) (bool, error) {
	var sa, sb syscall.Stat_t

	if err := syscall.Stat(a, &sa); err != nil {
		return false, err
	}

	if err := syscall.Stat(b, &sb); err != nil {
		return false, err
	}

	return sa.Dev == sb.Dev && sa.Ino == sb.Ino, nil
}

// chrootBase is the sandbox's own, under DefaultChrootPrefix: never one an operator
// names, since what its teardown ends is judged by a jail under it.
func chrootBase(tag string) string {
	return DefaultChrootPrefix + tag
}

func jailUIDMin(t *testing.T) int {
	t.Helper()

	raw := os.Getenv(EnvJailUIDMin)
	if raw == "" {
		return DefaultJailUIDMin
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n < 1000 {
		t.Fatalf("%s=%q is not a uid above the system's", EnvJailUIDMin, raw)
	}

	return n
}

// inFirstNamespace says whether this process shares the network namespace of the
// machine's first process.
func inFirstNamespace() (bool, error) {
	return sameNamespace("/proc/thread-self/ns/net", "/proc/1/ns/net")
}

// runInside runs t's test again inside s, its output this run's, and answers its outcome,
// resultPass or resultSkip, failing t for anything else: an exit that was not clean, an
// outcome recorded as a failure, or none recorded at all. It is ended at the outer run's
// deadline less three minutes of the teardown's margin, whatever the inner run's own timeout
// made of it.
func runInside(signalled context.Context, t *testing.T, s Sandbox) string {
	t.Helper()

	// THE OUTCOME'S FILE, in a directory made before the inner run starts, so its removal is a
	// cleanup that runs after this run has read it, and root's alone, as the inner run requires:
	// a test's temporary directory is made 0755 inside a parent of 0700.
	dir, err := os.MkdirTemp(t.TempDir(), "outcome-")
	if err != nil {
		t.Fatalf("realsandbox: make the outcome's directory: %v", err)
	}

	// HELD FROM HERE, and the outcome read through it: what the inner run wrote, wherever the
	// directory's name points by then.
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("realsandbox: hold the outcome's directory %s: %v", dir, err)
	}

	defer unix.Close(dirFD)

	result := filepath.Join(dir, "outcome")

	outer := ""
	if f := flag.Lookup("test.run"); f != nil {
		outer = f.Value.String()
	}

	// THE INNER RUN'S OWN /run/netns, holding only its sandbox's pin: a namespace it names there
	// goes with its mount namespace, even when its binary's timeout runs none of its cleanups,
	// and it sees no other run's names. Its mounts stay its own: `ip netns exec` made its mount
	// namespace a slave of the host's.
	args := []string{"netns", "exec", s.Name, "sh", "-c", innerSetup, "sh", s.Name, os.Args[0],
		"-test.run", innerPattern(t.Name(), outer), "-test.v", "-test.count", "1"}

	// WHAT THE OUTER RUN SKIPS, THE INNER RUN SKIPS: its pattern is matched against the same names.
	if f := flag.Lookup("test.skip"); f != nil && f.Value.String() != "" {
		args = append(args, "-test.skip", f.Value.String())
	}

	// NOT THE TEST'S CONTEXT: the inner run's cleanups must run before the sandbox they
	// need is taken down, so it ends at its own deadline, and this one only after, or on a
	// signal to this run.
	ctx := signalled

	if deadline, ok := t.Deadline(); ok {
		left := time.Until(deadline) - teardownMargin
		if left < minInner {
			t.Fatalf("realsandbox: %s is left for the test inside its sandbox, less than %s", left, minInner)
		}

		args = append(args, "-test.timeout", left.Truncate(time.Second).String())

		var cancel context.CancelFunc

		// THREE MINUTES OF THE MARGIN ARE THE TEARDOWN'S, whatever became of the inner run.
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-3*time.Minute))
		defer cancel()
	}

	cmd := command(ctx, "ip", args...)
	cmd.Env = append(os.Environ(), EnvName+"="+s.Name, EnvBridge+"="+s.Bridge, EnvRBD+"="+s.RBD,
		EnvChrootBase+"="+s.ChrootBase, fmt.Sprintf("%s=%d", EnvJailUIDMin, s.JailUIDMin), EnvResult+"="+result)
	std := outerStreams()
	wireStreams(cmd, std, t.Output())

	// THE TERMINAL IS PUT BACK AS IT WAS, whatever became of the inner run: one killed at its
	// deadline, or by a signal to this run alone, never ran the restore of a terminal it made
	// raw, and the person is left at a shell that echoes nothing.
	if restore := keepTerminal(t, std.in); restore != nil {
		defer restore()
	}

	// A PROCESS THE INNER RUN LEFT HOLDING ITS OUTPUT does not hold this run past its end.
	cmd.WaitDelay = 10 * time.Second

	t.Logf("realsandbox: running %s inside %s", t.Name(), s.Name)

	if err := cmd.Run(); err != nil {
		t.Fatalf("realsandbox: %s failed inside %s: %v", t.Name(), s.Name, err)
	}

	return carriedOutcome(t, s, dirFD, result)
}

// readAt reads the regular file leaf in the directory dirFD holds, following no link, at most a
// kilobyte: an outcome is a word.
func readAt(dirFD int, leaf string) ([]byte, error) {
	fd, err := unix.Openat(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()

	return io.ReadAll(io.LimitReader(f, 1024))
}

// carriedOutcome is the outcome the inner run recorded at result, once it exited cleanly:
// resultPass or resultSkip, and a failure of t for a failure recorded, an outcome unknown,
// or none recorded (a clean exit that never ran the test).
func carriedOutcome(t *testing.T, s Sandbox, dirFD int, result string) string {
	t.Helper()

	raw, err := readAt(dirFD, filepath.Base(result))

	outcome, err := readOutcome(raw, err)
	if err != nil {
		t.Fatalf("realsandbox: %s exited cleanly inside %s, and %v", t.Name(), s.Name, err)
	}

	t.Logf("realsandbox: %s %s inside %s, as its own output above says", t.Name(),
		map[string]string{resultPass: "passed", resultSkip: "skipped"}[outcome], s.Name)

	return outcome
}

// streams are the outer run's own standard streams.
type streams struct {
	in, out, err *os.File
}

// outerStreams is this process's standard streams, which runInside gives its inner run.
func outerStreams() streams {
	//nolint:forbidigo // a test-side package handing the test process's own streams to the run it starts, as main does
	return streams{in: os.Stdin, out: os.Stdout, err: os.Stderr}
}

// keepTerminal reads in's settings when it is a terminal this run may write, and answers
// what sets them back; nil for anything else.
//
// NOT FROM THE BACKGROUND, asked when the settings are read and again when they would be
// written: a process that writes its controlling terminal's settings from a group that is not
// the terminal's foreground one is stopped by SIGTTOU (unless it blocks or ignores it; an
// orphaned group is answered EIO), and a run started by `timeout` without --foreground is in
// such a group, as is one a person put in the background meanwhile. The write-back after the
// inner run stopped the outer run there, past its own timeout, with its sandbox never taken
// down (measured 2026-12-04). There, the terminal is the foreground job's to restore. A
// terminal that was this run's controlling one when its settings were read and is no longer
// may be another session's by then, and is left too. A move to the background between the
// second asking and the write is not closed.
func keepTerminal(t *testing.T, in *os.File) func() {
	t.Helper()

	if !isTerminal(in) {
		return nil
	}

	kept := jobOf(int(in.Fd()))
	if kept.background {
		t.Logf("realsandbox: this run is not in its terminal's foreground, so the terminal's " +
			"settings are left to the foreground job")

		return nil
	}

	state, err := term.GetState(int(in.Fd()))
	if err != nil {
		t.Fatalf("realsandbox: read the terminal's settings: %v", err)
	}

	return func() {
		if now := jobOf(int(in.Fd())); now.background || kept.controlling && !now.controlling {
			t.Logf("realsandbox: this run is no longer in its terminal's foreground, so the " +
				"terminal's settings are left to the foreground job")

			return
		}

		if err := term.Restore(int(in.Fd()), state); err != nil {
			t.Errorf("realsandbox: put the terminal's settings back: %v", err)
		}
	}
}

// wireStreams gives the inner run the outer run's standard input, always: a real test that
// holds a terminal for a person (a sign-in, a confirmation) reads what they type from it,
// and an inner run given none reads /dev/null (as `go test` gives the test binary none: a
// held terminal is the binary's, built with `go test -c` and run on a terminal). When that
// input is a terminal, the inner
// run writes to the outer run's own terminal too, so a held terminal is raw, sized and
// drawn as it changes rather than a line at a time; otherwise it writes to output, the
// test's.
func wireStreams(cmd *exec.Cmd, std streams, output io.Writer) {
	cmd.Stdin = std.in

	if isTerminal(std.in) {
		cmd.Stdout, cmd.Stderr = std.out, std.err

		return
	}

	cmd.Stdout, cmd.Stderr = output, output
}

// terminalJob is a terminal as job control sees this process: whether it is this process's
// controlling terminal, and whether another group is in its foreground, which is what a write
// of its settings would be stopped for.
type terminalJob struct {
	controlling, background bool
}

// jobOf reads fd, a terminal, as job control sees this process.
func jobOf(fd int) terminalJob {
	foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)

	return judgeJob(foreground, err, unix.Getpgrp())
}

// judgeJob is jobOf's answer from what TIOCGPGRP said and this process's group. A terminal
// that is not the controlling one (ENOTTY) holds no job control over this process.
// Could-not-tell is the background, so nothing is written, and so is a foreground group the
// kernel names as none of this PID namespace's (0).
func judgeJob(foreground int, err error, own int) terminalJob {
	switch {
	case errors.Is(err, unix.ENOTTY):
		return terminalJob{}
	case err != nil, foreground <= 0:
		return terminalJob{controlling: true, background: true}
	}

	return terminalJob{controlling: true, background: foreground != own}
}

// isTerminal says whether f is a terminal.
func isTerminal(f *os.File) bool {
	return f != nil && term.IsTerminal(int(f.Fd()))
}

// sandboxNet is the names and addresses a sandbox's network is made of.
type sandboxNet struct {
	uplink, table, hostEnd, inside, subnet string
}

// made is what a Build has made, each recorded once it is made and taken down by name.
type made struct {
	netns, uplink, table, etc, leases, chroot bool
	dnsmasq                                   *exec.Cmd
	// ns is the namespace `ip netns add` made, by device and inode, read once it was made:
	// what teardown judges processes by, and what the name must still pin to be removed;
	// nsFile holds it open, so its inode is never another namespace's while teardown runs.
	ns     syscall.Stat_t
	nsFile *os.File
	// stage says this build made its staging directory; uplinkIndex is the uplink's ifindex,
	// read once it was made, by which its teardown knows that link from a later one of its name.
	stage       bool
	uplinkIndex string
}

// Build makes a sandbox for t, removed by name when t ends, whatever made it end. Each
// piece is made only where its name is free, and only what this Build made is taken down:
// a sandbox another run holds under the same tag is never this one's to remove.
func Build(t *testing.T) Sandbox {
	t.Helper()

	return build(t.Context(), t)
}

// build is Build whose setup commands end with setup, as a signal to the outer run ends it,
// and at the test's deadline less the teardown's margin: a setup command that hangs ends
// there, before the binary's own timeout panics past every cleanup.
func build(setup context.Context, t *testing.T) Sandbox {
	t.Helper()

	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc

		setup, cancel = context.WithDeadline(setup, deadline.Add(-teardownMargin))
		defer cancel()
	}

	raw := make([]byte, 3)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}

	if fixed := os.Getenv(EnvTag); fixed != "" {
		decoded, err := hex.DecodeString(fixed)
		if err != nil || len(decoded) != 3 {
			t.Fatalf("realsandbox: %s=%q is not six hex digits", EnvTag, fixed)
		}

		raw = decoded
	}

	tag := hex.EncodeToString(raw)

	// A TEST OF HOMES GETS THE ROLE'S OWN GUARD, rendered from network.nft.j2 for this
	// sandbox's bridge, never a copy of its shape: what a deployment's workspace reaches
	// its storage network through is what this one does.
	guard := os.Getenv(EnvGuard)
	if os.Getenv(EnvCephFSNetwork) != "" && guard == "" {
		t.Fatalf("realsandbox: %s is set, so the sandbox needs the host role's guard rendered from network.nft.j2 "+
			"for its bridge bst<%s> in %s", EnvCephFSNetwork, EnvTag, EnvGuard)
	}

	// THE GUARD IS READ BEFORE ANYTHING IS MADE, as a regular file of bounded size: a FIFO or a
	// device named here would block an open no deadline ends, past every cleanup.
	var rendered []byte

	if guard != "" {
		var err error

		if rendered, err = regularfile.ReadFile(guard, 1<<20, regularfile.Options{}); err != nil {
			t.Fatalf("realsandbox: read the rendered guard %s: %v", guard, err)
		}
	}

	// DNSMASQ AND ITS OWN ACCOUNT, which it drops to, or the sandbox's resolver never starts: a
	// host without either is refused before anything is made, never run some other way.
	if _, err := exec.LookPath("dnsmasq"); err != nil {
		t.Fatalf("realsandbox: no dnsmasq on PATH, which answers the sandbox's DHCP and DNS: %v", err)
	}

	if _, err := user.Lookup("dnsmasq"); err != nil {
		t.Fatalf("realsandbox: this host has no dnsmasq account, which dnsmasq drops to, so the sandbox's resolver "+
			"would not start: %v", err)
	}

	// ITS OWN BLOCK OF JAIL UIDS, from its tag unless an operator named one, apart from a
	// production node's and, but for a chance of 1 in about 16000, another sandbox's. Drawn
	// only from the blocks that end at or below the highest uid billet will use: drawn from
	// 16384, one tag in about 120 named a block past it, and the sandbox refused itself.
	blocks := (config.MaxJailUID + 1 - DefaultJailUIDMin) / DefaultJailUIDCount
	uidMin := DefaultJailUIDMin + (int(raw[1]&0x3f)<<8|int(raw[2]))%blocks*DefaultJailUIDCount
	if os.Getenv(EnvJailUIDMin) != "" {
		uidMin = jailUIDMin(t)
	}

	s := Sandbox{
		Name: "billet-selftest-" + tag, Bridge: "bst" + tag, ChrootBase: chrootBase(tag), JailUIDMin: uidMin,
		JailUIDCount: DefaultJailUIDCount,
	}

	// THE UPLINK IS NAMED FOR ITS /30, not the tag, so its exclusive add in the host's namespace
	// reserves the range: two sandboxes whose tags give one range cannot both make it.
	n := sandboxNet{uplink: fmt.Sprintf("bsu%02x%02x", raw[0], raw[1]&0xfc), table: "billet_selftest_" + tag,
		hostEnd: fmt.Sprintf("198.19.%d.%d", raw[0], raw[1]&0xfc|1),
		inside:  fmt.Sprintf("198.19.%d.%d", raw[0], raw[1]&0xfc|2),
		subnet:  fmt.Sprintf("10.250.%d", raw[2])}

	var m made

	// THE TEARDOWN IS NOT THE SETUP'S: it runs whatever ended the setup, on bounds of its own.
	t.Cleanup(func() { teardown(t, s, n, &m) }) //nolint:contextcheck // its own bounded contexts, after the setup's

	inNS := func(args ...string) []string { return append([]string{"netns", "exec", s.Name}, args...) }

	// EACH REFUSED WHERE ITS NAME IS TAKEN: `ip netns add`, a link's add and `nft create`
	// fail on a name that exists, and a directory is made only where none is.
	run(setup, t, "ip", "netns", "add", s.Name)
	m.netns = true

	nsFile, err := os.Open(filepath.Join(netnsRun, s.Name)) //nolint:gosec // G703: a name of the prefix and six hex digits
	if err != nil {
		t.Fatalf("realsandbox: hold the namespace %s just made: %v", s.Name, err)
	}

	m.nsFile = nsFile

	if err := syscall.Fstat(int(nsFile.Fd()), &m.ns); err != nil {
		t.Fatalf("realsandbox: read the namespace %s just made: %v", s.Name, err)
	}

	// ITS OWN CHROOT BASE, made exclusively: the jails, claims and locks of this sandbox's
	// runs and no other's, and what its teardown knows its VMMs by.
	if err := os.Mkdir(s.ChrootBase, 0o700); err != nil { //nolint:gosec // G703: the prefix and a tag of six hex digits
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", s.ChrootBase, err)
	}

	m.chroot = true

	// ITS STAGING DIRECTORY, made exclusively, which its runs mount their own /run/netns on.
	if err := os.MkdirAll(stagePrefix, 0o700); err != nil {
		t.Fatalf("realsandbox: make %s: %v", stagePrefix, err)
	}

	if err := os.Mkdir(stagePrefix+s.Name, 0o700); err != nil { //nolint:gosec // G703: the prefix and a sandbox's name
		t.Fatalf("realsandbox: %s%s is another sandbox's or could not be made: %v", stagePrefix, s.Name, err)
	}

	m.stage = true

	// THE UPLINK'S RANGE RESERVED BY ITS NAME'S EXCLUSIVE ADD, before the range is checked: from
	// here no other sandbox can take it, and a range the host already uses or routes is refused.
	if out, err := command(setup, "ip", "link", "add", n.uplink, "type", "veth", "peer", "name", "eth0", "netns",
		s.Name).CombinedOutput(); err != nil {
		t.Fatalf("realsandbox: make the uplink %s, which reserves the range %s/30: another sandbox, or one a crash left "+
			"(ip link show %s), holds it, or it could not be made: %v: %s", n.uplink, n.hostEnd, n.uplink, err, out)
	}

	m.uplink = true

	// ITS INDEX, by which its teardown knows it from a later uplink of the same range.
	index, err := os.ReadFile("/sys/class/net/" + n.uplink + "/ifindex") //nolint:gosec // G703: a link name this package derived from its tag
	if err != nil || strings.TrimSpace(string(index)) == "" {
		t.Fatalf("realsandbox: read the index of the uplink %s just made: %v", n.uplink, err)
	}

	m.uplinkIndex = strings.TrimSpace(string(index))

	t.Logf("realsandbox: building %s, its uplink %s (index %s) and its host table %s", s.Name, n.uplink,
		m.uplinkIndex, n.table)

	if out, err := command(setup, "ip", "-4", "-o", "addr", "show", "to", n.hostEnd+"/30").Output(); err != nil ||
		strings.TrimSpace(string(out)) != "" {
		t.Fatalf("realsandbox: the uplink's range %s/30 is in use on this host or could not be read (%v): %s",
			n.hostEnd, err, out)
	}

	// NOR ROUTED: a route in any table over the uplink's range, a tunnel's or a policy's, would
	// send what the host means for it into the sandbox.
	routes, err := command(setup, "ip", "-4", "-o", "route", "show", "table", "all").Output()
	if err != nil {
		t.Fatalf("realsandbox: read this host's routes: %v", err)
	}

	if route := overlappingRoute(string(routes), n.hostEnd); route != "" {
		t.Fatalf("realsandbox: the uplink's range %s/30 is routed on this host, or a route could not be read: %s",
			n.hostEnd, route)
	}

	for _, step := range [][]string{
		{"ip", "addr", "add", n.hostEnd + "/30", "dev", n.uplink},
		{"ip", "link", "set", n.uplink, "up"},
		{"ip", "-n", s.Name, "link", "set", "lo", "up"},
		{"ip", "-n", s.Name, "addr", "add", n.inside + "/30", "dev", "eth0"},
		{"ip", "-n", s.Name, "link", "set", "eth0", "up"},
		{"ip", "-n", s.Name, "route", "add", "default", "via", n.hostEnd},
		append([]string{"ip"}, inNS("sysctl", "-qw", "net.ipv4.ip_forward=1")...),
		{"ip", "-n", s.Name, "link", "add", s.Bridge, "type", "bridge"},
		{"ip", "-n", s.Name, "addr", "add", n.subnet + ".1/24", "dev", s.Bridge},
		{"ip", "-n", s.Name, "link", "set", s.Bridge, "up"},
	} {
		run(setup, t, step...)
	}

	nft(setup, t, nil, fmt.Sprintf("create table ip %s\n", n.table))
	m.table = true

	// ONLY WHAT CAME IN BY THE UPLINK, so nothing the host routes elsewhere from that source is
	// rewritten.
	nft(setup, t, nil, fmt.Sprintf("table ip %s {\n\tchain postrouting {\n\t\ttype nat hook postrouting priority srcnat; "+
		"policy accept;\n\t\tiifname %q ip saddr %s/30 oifname != %q masquerade\n\t}\n}\n", n.table, n.uplink,
		n.inside, n.uplink))

	// INSIDE: the bridge's guests masqueraded out of the uplink, and the host role's guard:
	// rendered (EnvGuard), or as far as a node's egress host asks it (egress.GuardRuleComment).
	nft(setup, t, inNS(), fmt.Sprintf("table ip sandbox_nat {\n\tchain postrouting {\n\t\ttype nat hook postrouting "+
		"priority srcnat; policy accept;\n\t\tip saddr %s.0/24 oifname \"eth0\" masquerade\n\t}\n}\n", n.subnet))

	if guard != "" {
		nft(setup, t, inNS(), string(rendered))
	} else {
		nft(setup, t, inNS(), fmt.Sprintf("table inet billet_guard {\n\tchain input {\n\t\ttype filter hook input "+
			"priority filter; policy accept;\n\t\tiifname %q ct status dnat ct original proto-dst 53 accept "+
			"comment %q\n\t}\n}\n", s.Bridge, egress.GuardRuleComment))
	}

	// THE TEST'S OWN PROCESS RESOLVES THROUGH THE SANDBOX: `ip netns exec` binds this over
	// /etc/resolv.conf, whose stub listens in the host's namespace alone.
	etc := filepath.Join(netnsEtc, s.Name)
	if err := os.MkdirAll(netnsEtc, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(etc, 0o755); err != nil { //nolint:gosec // G301: read by every process in the sandbox
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", etc, err)
	}

	m.etc = true

	if err := os.WriteFile(filepath.Join(etc, "resolv.conf"), []byte("nameserver "+n.subnet+".1\n"), //nolint:gosec // G306: read by every process in the sandbox
		0o644); err != nil {
		t.Fatal(err)
	}

	leases := filepath.Join(config.DHCPLeaseDir, s.Bridge)
	if err := os.MkdirAll(config.DHCPLeaseDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(leases, 0o755); err != nil { //nolint:gosec // G301: dnsmasq's, as a node's bridge's is
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", leases, err)
	}

	m.leases = true

	dnsmasq := command(context.WithoutCancel(setup), "ip", inNS("dnsmasq", "--keep-in-foreground",
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+s.Bridge, "--except-interface=lo",
		fmt.Sprintf("--dhcp-range=%s.10,%s.250,12h", n.subnet, n.subnet), "--server=1.1.1.1", "--server=8.8.8.8",
		// NO HOSTS FILE: the host's /etc/hosts would answer the resolver's proof without the uplink.
		"--no-resolv", "--no-hosts", "--dhcp-leasefile="+filepath.Join(leases, "dnsmasq.leases"), "--log-facility=-",
		// NO PID FILE: its default is the host's dnsmasq's, in the /run the sandbox shares.
		"--pid-file=")...)

	if err := dnsmasq.Start(); err != nil {
		t.Fatalf("realsandbox: start the sandbox's dnsmasq: %v", err)
	}

	m.dnsmasq = dnsmasq

	s.RBD = rbdThroughTheHost(t)

	waitForResolver(setup, t, s, n)

	return s
}

// rbdThroughTheHost writes an rbd that runs the host's in the host's network and mount
// namespaces, so it maps where udev answers and resolves as the host does; none where the
// host has no rbd. Written under ForkLock, since an executable written while another
// goroutine forks can be held open by that child and refuse to exec.
//
// A MAP AN INNER RUN LEAVES (its binary's timeout runs no cleanup) IS NOT UNDONE HERE: a
// device number the kernel reuses, or a snapshot another party maps under the same spec,
// cannot be told from this run's by a listing, so the teardown acts on no mapping (#1451).
func rbdThroughTheHost(t *testing.T) string {
	t.Helper()

	hostRBD, err := exec.LookPath("rbd")
	if err != nil {
		t.Logf("realsandbox: no rbd on this host, so the sandbox has none: %v", err)

		return ""
	}

	if !plainPath.MatchString(hostRBD) {
		t.Fatalf("realsandbox: the host's rbd at %q cannot be written into a script as it is", hostRBD)
	}

	path := filepath.Join(t.TempDir(), "rbd")
	script := "#!/bin/sh\nexec nsenter --net=/proc/1/ns/net --mount=/proc/1/ns/mnt -- " + hostRBD + " \"$@\"\n"

	syscall.ForkLock.Lock()
	err = os.WriteFile(path, []byte(script), 0o755) //nolint:gosec // G306: an executable the inner run execs
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	return path
}

// waitForResolver waits, within a bound, for the sandbox's dnsmasq on its bridge's address
// to answer a name from the internet, asked over a socket made inside the sandbox: what a
// guest's resolver will ask, through the uplink. Never through the name service, whose
// /etc/hosts or cache can answer without the sandbox's dnsmasq.
func waitForResolver(setup context.Context, t *testing.T, s Sandbox, n sandboxNet) {
	t.Helper()

	ctx, cancel := context.WithTimeout(setup, 30*time.Second)
	defer cancel()

	server := n.subnet + ".1:53"

	for {
		// EACH QUERY ITS OWN BOUND, so one lost datagram leaves time to ask again.
		query, cancelQuery := context.WithTimeout(ctx, 5*time.Second)
		err := resolvesThrough(query, filepath.Join(netnsRun, s.Name), server, "example.com.")

		cancelQuery()

		if err == nil {
			return
		}

		if ctx.Err() != nil {
			t.Fatalf("realsandbox: the sandbox's resolver on %s answered no address within 30s, so a guest's name "+
				"would not resolve either; a host that forwards no routed traffic (an iptables FORWARD policy of DROP, "+
				"Docker's default) gives the sandbox no uplink: %v", server, err)
		}

		time.Sleep(time.Second)
	}
}

// resolvesThrough asks server, from a UDP socket made in the network namespace pinned at
// nsPath, for name's IPv4 addresses, and answers nil only for a reply to this query that
// succeeded and carries one.
func resolvesThrough(ctx context.Context, nsPath, server, name string) error {
	conn, err := dialIn(nsPath, server)
	if err != nil {
		return err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}

	raw := make([]byte, 2)
	if _, err := rand.Read(raw); err != nil {
		return err
	}

	id := uint16(raw[0])<<8 | uint16(raw[1])

	q, err := dnsmessage.NewName(name)
	if err != nil {
		return err
	}

	query, err := (&dnsmessage.Message{
		Header:    dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: q, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}).Pack()
	if err != nil {
		return err
	}

	if _, err := conn.Write(query); err != nil {
		return fmt.Errorf("ask %s: %w", server, err)
	}

	buf := make([]byte, 1500)

	for {
		got, err := conn.Read(buf)
		if err != nil {
			return fmt.Errorf("read %s's answer: %w", server, err)
		}

		var reply dnsmessage.Message
		if err := reply.Unpack(buf[:got]); err != nil || reply.ID != id || !reply.Response {
			// ANOTHER DATAGRAM, or one that is not this query's answer: read on, within the deadline.
			continue
		}

		if reply.RCode != dnsmessage.RCodeSuccess {
			return fmt.Errorf("%s answered %s for %s", server, reply.RCode, name)
		}

		for i := range reply.Answers {
			if reply.Answers[i].Header.Type == dnsmessage.TypeA {
				return nil
			}
		}

		return fmt.Errorf("%s answered %s with no address", server, name)
	}
}

// dialIn makes a UDP socket to addr in the network namespace pinned at nsPath, on a thread
// of its own that enters that namespace and is put back after: a socket keeps the namespace
// it was made in. A thread that could not be put back is never given to anything else.
func dialIn(nsPath, addr string) (net.Conn, error) {
	type dialed struct {
		conn net.Conn
		err  error
	}

	done := make(chan dialed, 1)

	go func() {
		runtime.LockOSThread()

		conn, restored, err := dialOnThisThread(nsPath, addr)
		if restored {
			runtime.UnlockOSThread()
		}

		done <- dialed{conn, err}
	}()

	d := <-done

	return d.conn, d.err
}

// dialOnThisThread is dialIn's work on its locked thread: restored says the thread is back in
// the namespace it started in.
func dialOnThisThread(nsPath, addr string) (net.Conn, bool, error) {
	home, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		return nil, true, err
	}
	defer home.Close()

	target, err := os.Open(nsPath)
	if err != nil {
		return nil, true, err
	}
	defer target.Close()

	if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
		return nil, true, fmt.Errorf("enter %s: %w", nsPath, err)
	}

	conn, dialErr := (&net.Dialer{}).Dial("udp4", addr)

	if err := unix.Setns(int(home.Fd()), unix.CLONE_NEWNET); err != nil {
		if conn != nil {
			_ = conn.Close()
		}

		return nil, false, fmt.Errorf("leave %s: %w", nsPath, err)
	}

	return conn, true, dialErr
}

// teardown removes what Build made, by name, and says what it could not.
func teardown(t *testing.T, s Sandbox, n sandboxNet, m *made) {
	t.Helper()

	if m.dnsmasq != nil && m.dnsmasq.Process != nil {
		if err := m.dnsmasq.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("realsandbox: end the sandbox's dnsmasq: %v", err)
		}

		// REAPED WITHIN A BOUND, so the rest of the teardown runs whatever it does.
		reaped := make(chan error, 1)

		go func() { reaped <- m.dnsmasq.Wait() }()

		wait := time.NewTimer(10 * time.Second)

		select {
		case err := <-reaped:
			if err != nil && !isKilled(err) {
				t.Logf("realsandbox: the sandbox's dnsmasq ended: %v", err)
			}
		case <-wait.C:
			t.Errorf("realsandbox: the sandbox's dnsmasq was not reaped within 10s")
		}

		wait.Stop()
	}

	// EACH STEP ITS OWN BOUND, so one that hangs (a process in D state) leaves the rest to
	// be removed rather than failing them all at once.
	bounded := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
	}

	// NOTHING LEFT RUNNING IN IT: a process an inner run that timed out left behind, in the
	// sandbox's namespace or jailed under its chroot base (a workspace's VMM is in a
	// namespace of its own; jailedUnder), would keep its devices, jails and maps once its
	// name is gone.
	ended := true

	if m.netns || m.chroot {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		ended = endEveryProcessOf(ctx, t, s, m)
		cancel()
	}

	// THE NAME STILL PINS WHAT WAS MADE, or nothing under it is this sandbox's to remove.
	if m.netns {
		var now syscall.Stat_t
		if err := syscall.Stat(filepath.Join(netnsRun, s.Name), &now); err != nil || now.Dev != m.ns.Dev ||
			now.Ino != m.ns.Ino {
			t.Errorf("realsandbox: %s no longer names the namespace this sandbox made (%v), so it and the uplink "+
				"are left", s.Name, err)

			// THE NAME AND THE UPLINK MAY BE ANOTHER RUN'S BY NOW, since the namespace's end took
			// the uplink with it; the table, chroot base and directories this run made exclusively
			// are still its own, since a run under the same tag could not make them again.
			m.netns, m.uplink = false, false
		}
	}

	// THE UPLINK GOES WITH THE NAMESPACE, which holds its peer: never deleted by a name a
	// replacement could hold by now.
	var steps [][]string

	if m.table {
		steps = append(steps, []string{"nft", "delete", "table", "ip", n.table})
	}

	if m.netns {
		steps = append(steps, []string{"ip", "netns", "del", s.Name})
	}

	for _, step := range steps {
		ctx, cancel := bounded()
		out, err := command(ctx, step[0], step[1:]...).CombinedOutput()

		cancel()

		if err != nil && !absent(string(out)) {
			t.Errorf("realsandbox: %v: %v: %s", step, err, out)
		}
	}

	// THE SANDBOX'S OWN EXCLUSION, named for its namespace, in the host's /run, only once its
	// name is proved gone, so nothing can enter it to take the lock again, and nothing that
	// could hold it is proved left.
	if m.netns && ended {
		switch _, err := os.Lstat(filepath.Join(netnsRun, s.Name)); {
		case errors.Is(err, os.ErrNotExist):
			removeExclusionOf(t, m.ns)
		default:
			t.Errorf("realsandbox: %s is still named, or that could not be told (%v), so its exclusion is left",
				s.Name, err)
		}
	}

	if m.nsFile != nil {
		_ = m.nsFile.Close()
	}

	ctx, cancel := bounded()
	defer cancel()

	// THE CHROOT BASE, only once no jail is left in it.
	if m.chroot {
		// ANY EXECUTABLE'S DIRECTORY, as the provider finds them, and only once nothing
		// rooted in the base is left running.
		jails, err := jailsUnder(s.ChrootBase)

		switch {
		case !ended:
			t.Errorf("realsandbox: %s is left, since what ran in it could not all be ended", s.ChrootBase)
		case err != nil || len(jails) > 0:
			t.Errorf("realsandbox: %s still holds jails, so it is left: %v (%v)", s.ChrootBase, jails, err)
		default:
			if err := os.RemoveAll(s.ChrootBase); err != nil {
				t.Errorf("realsandbox: remove %s: %v", s.ChrootBase, err)
			}
		}
	}

	// ITS STAGING DIRECTORY, empty as the host sees it: only its runs' own mount namespaces
	// mounted anything on it.
	if m.stage {
		if err := os.Remove(stagePrefix + s.Name); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("realsandbox: remove %s%s: %v", stagePrefix, s.Name, err)
		}
	}

	for dir, ok := range map[string]bool{
		filepath.Join(netnsEtc, s.Name): m.etc, filepath.Join(config.DHCPLeaseDir, s.Bridge): m.leases,
	} {
		if ok {
			if err := os.RemoveAll(dir); err != nil {
				t.Errorf("realsandbox: remove %s: %v", dir, err)
			}
		}
	}

	// WHAT IT MADE IS GONE, read back from listings that succeeded.
	if m.netns {
		if out, err := command(ctx, "ip", "netns", "list").Output(); err != nil || strings.Contains(string(out), s.Name) {
			t.Errorf("realsandbox: the namespace %s is still there, or could not be told (%v)", s.Name, err)
		}
	}

	// THE UPLINK GOES WHEN THE KERNEL DESTROYS THE NAMESPACE, after its last reference has
	// closed and on a queue of its own, so it is waited for within a bound.
	if m.uplink {
		waitCtx, waitCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 12*time.Second)
		defer waitCancel()

		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			// THIS LINK, by its index where it was read: a later sandbox of the same range may make
			// one of its name as soon as this one is gone.
			out, err := command(waitCtx, "ip", "-o", "link", "show").Output()
			if err == nil && !uplinkListed(string(out), n.uplink, m.uplinkIndex) {
				break
			}

			if time.Now().After(deadline) {
				t.Errorf("realsandbox: the uplink %s is still there 10s after its namespace, or could not be told "+
					"(%v)", n.uplink, err)

				break
			}
		}
	}

	if m.table {
		tableCtx, tableCancel := bounded()
		defer tableCancel()

		if out, err := command(tableCtx, "nft", "list", "tables").Output(); err != nil ||
			strings.Contains(string(out), n.table) {
			t.Errorf("realsandbox: the table %s is still there, or could not be told (%v)", n.table, err)
		}
	}
}

// uplinkListed says listing, `ip -o link show`, has the uplink: by its index alone where it is
// known, whatever the link is called now, and by its name otherwise.
func uplinkListed(listing, uplink, index string) bool {
	for _, line := range strings.Split(listing, "\n") {
		idx, rest, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}

		if index != "" {
			if idx == index {
				return true
			}

			continue
		}

		if strings.HasPrefix(rest, uplink+"@") || strings.HasPrefix(rest, uplink+":") {
			return true
		}
	}

	return false
}

// endEveryProcessOf kills every process in the sandbox's namespace or jailed under its
// chroot base, and waits, within ctx, until none is left, answering whether that is
// proved: a process whose namespace or root could not be read keeps the answer no. Each
// is signalled through a pidfd opened before it is judged again, so a pid reused since it
// was read is never signalled.
func endEveryProcessOf(ctx context.Context, t *testing.T, s Sandbox, m *made) bool {
	t.Helper()

	for {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			t.Errorf("realsandbox: list the host's processes: %v", err)

			return false
		}

		var left, unknown []int

		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 1 || pid == os.Getpid() {
				continue
			}

			switch belongs(pid, s, m) {
			case notOurs:
				continue
			case cannotTell:
				unknown = append(unknown, pid)

				continue
			}

			left = append(left, pid)

			fd, err := unix.PidfdOpen(pid, 0)
			if err != nil {
				continue
			}

			// JUDGED AGAIN THROUGH THE PIDFD'S PROCESS, so a pid reused between the read and
			// the open is not this sandbox's.
			if belongs(pid, s, m) == isOurs {
				if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
					t.Errorf("realsandbox: end process %d of %s: %v", pid, s.Name, err)
				}
			}

			_ = unix.Close(fd)
		}

		if len(left) == 0 {
			if len(unknown) > 0 {
				t.Errorf("realsandbox: whether processes %v are %s's could not be told, so it is not proved empty",
					unknown, s.Name)

				return false
			}

			return true
		}

		t.Logf("realsandbox: ending what is left of %s: %v", s.Name, left)

		wait := time.NewTimer(200 * time.Millisecond)

		select {
		case <-ctx.Done():
			wait.Stop()
			t.Errorf("realsandbox: processes of %s are still running: %v", s.Name, left)

			return false
		case <-wait.C:
		}
	}
}

// membership is whether a process is a sandbox's: it is, it is not, or that could not be
// told.
type membership int

const (
	notOurs membership = iota
	isOurs
	cannotTell
)

// belongs judges pid by the kernel's identities: its network namespace against the one
// the sandbox made and holds, and its root directory against each jail's root under the
// sandbox's chroot base, which a jailed VMM, in a namespace of its own and pivoted into its
// jail, still has for its root. Never by its arguments, which any process can carry. A
// process gone meanwhile is not the sandbox's; one whose links cannot be read is could-not-
// tell.
func belongs(pid int, s Sandbox, m *made) membership {
	var ns syscall.Stat_t

	switch err := syscall.Stat(fmt.Sprintf("/proc/%d/ns/net", pid), &ns); {
	case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH):
		return notOurs
	case err != nil:
		return cannotTell
	case m.netns && ns.Dev == m.ns.Dev && ns.Ino == m.ns.Ino:
		return isOurs
	}

	if !m.chroot {
		return notOurs
	}

	var root syscall.Stat_t

	switch err := syscall.Stat(fmt.Sprintf("/proc/%d/root", pid), &root); {
	case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH):
		return notOurs
	case err != nil:
		return cannotTell
	}

	roots, err := jailRoots(s.ChrootBase)
	if err != nil {
		return cannotTell
	}

	for i := range roots {
		if roots[i].Dev == root.Dev && roots[i].Ino == root.Ino {
			return isOurs
		}
	}

	return notOurs
}

// jailsUnder is every jail directory under base, any executable's, with every read that
// failed an error.
func jailsUnder(base string) ([]string, error) {
	execs, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}

	var jails []string

	for _, e := range execs {
		if !e.IsDir() || !strings.Contains(e.Name(), "firecracker") {
			continue
		}

		entries, err := os.ReadDir(filepath.Join(base, e.Name()))
		if err != nil {
			return nil, err
		}

		for _, j := range entries {
			jails = append(jails, filepath.Join(base, e.Name(), j.Name()))
		}
	}

	return jails, nil
}

// jailRoots is every jail's root directory under base, each by its own identity: read
// without following a link, so a link at a jail's root names nothing, and with every read
// that failed an error, never an inventory that left something out. A jail with no root
// yet has none.
func jailRoots(base string) ([]syscall.Stat_t, error) {
	execs, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}

	var roots []syscall.Stat_t

	for _, e := range execs {
		if !e.IsDir() || !strings.Contains(e.Name(), "firecracker") {
			continue
		}

		jails, err := os.ReadDir(filepath.Join(base, e.Name()))
		if err != nil {
			return nil, err
		}

		for _, j := range jails {
			var st syscall.Stat_t

			switch err := syscall.Lstat(filepath.Join(base, e.Name(), j.Name(), "root"), &st); {
			case errors.Is(err, syscall.ENOENT):
				continue
			case err != nil:
				return nil, err
			case st.Mode&syscall.S_IFMT != syscall.S_IFDIR:
				continue
			}

			roots = append(roots, st)
		}
	}

	return roots, nil
}

// removeExclusionOf removes the egress exclusion a node in the namespace st names took,
// named by the namespace's device and inode.
func removeExclusionOf(t *testing.T, st syscall.Stat_t) {
	t.Helper()

	lock := filepath.Join(egress.ExclusionDir, fmt.Sprintf("egress-%d-%d.lock", uint64(st.Dev), st.Ino)) //nolint:unconvert // Dev's width differs by architecture

	// TAKEN BEFORE IT GOES, so a holder that entered the namespace keeps it: a lock this
	// teardown cannot take is left, with its record.
	f, err := os.OpenFile(lock, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(egress.HolderPath(lock))
		_ = os.Remove(egress.HolderIDPath(lock))

		return
	}

	if err != nil {
		t.Errorf("realsandbox: open the sandbox's egress exclusion %s: %v", lock, err)

		return
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("realsandbox: the sandbox's egress exclusion %s is held (%v), so it is left", lock, err)

		return
	}

	for _, file := range []string{egress.HolderIDPath(lock), egress.HolderPath(lock), lock} {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("realsandbox: remove the sandbox's egress exclusion %s: %v", file, err)
		}
	}
}

// isKilled says a process's end was the kill teardown sent it.
func isKilled(err error) bool {
	exit, found := errors.AsType[*exec.ExitError](err)
	if !found {
		return false
	}

	status, ok := exit.Sys().(syscall.WaitStatus)

	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

// absent says a removal failed because the thing was not there.
func absent(out string) bool {
	return strings.Contains(out, "No such file or directory") || strings.Contains(out, "Cannot find device") ||
		strings.Contains(out, "does not exist")
}

// run runs one command of a sandbox's build, failing t if it fails.
func run(setup context.Context, t *testing.T, args ...string) {
	t.Helper()

	if out, err := command(setup, args[0], args[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("realsandbox: %v: %v: %s", args, err, out)
	}
}

// nft loads script, in the namespace prefix runs in (none for the host's).
func nft(setup context.Context, t *testing.T, prefix []string, script string) {
	t.Helper()

	args := []string{"nft", "-f", "-"}
	if prefix != nil {
		args = append(append([]string{"ip"}, prefix...), args...)
	}

	cmd := command(setup, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(script)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("realsandbox: load %q: %v: %s", script, err, out)
	}
}
