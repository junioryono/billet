//go:build linux

package realsandbox

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// THE INNER RUN READS WHAT THE OUTER RUN IS GIVEN: a real test that holds a terminal for a
// person reads their keys from its standard input, which an inner run given none reads as
// /dev/null. Off a terminal, its output is still the test's, as before.
func TestTheInnerRunReadsTheOuterRunsInput(t *testing.T) {
	t.Parallel()

	in := filepath.Join(t.TempDir(), "typed")
	if err := os.WriteFile(in, []byte("the owner's keys\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	var output bytes.Buffer

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "cat; echo said >&2")
	wireStreams(cmd, streams{in: f, out: os.Stdout, err: os.Stderr}, &output)

	if err := cmd.Run(); err != nil {
		t.Fatalf("run the inner stand-in: %v", err)
	}

	if got := output.String(); got != "the owner's keys\nsaid\n" {
		t.Fatalf("the inner run wrote %q to the test's output; want the outer run's input, then its error", got)
	}
}

// ON A TERMINAL, THE INNER RUN WRITES TO THE OUTER RUN'S OWN STREAMS, never a line at a
// time through the test's output: a held terminal is drawn as it changes.
func TestATerminalsInnerRunWritesToTheOuterRunsStreams(t *testing.T) {
	t.Parallel()

	tty := pseudoTerminal(t)

	dir := t.TempDir()
	out, errOut := create(t, filepath.Join(dir, "out")), create(t, filepath.Join(dir, "err"))

	var output bytes.Buffer

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "[ -t 0 ] && echo drawn; echo said >&2")
	wireStreams(cmd, streams{in: tty, out: out, err: errOut}, &output)

	// THE OUTER RUN'S OWN FILES, unbuffered by anything between: a redraw reaches the
	// terminal as the inner run writes it.
	if cmd.Stdout != out || cmd.Stderr != errOut || cmd.Stdin != tty {
		t.Fatal("the inner run on a terminal was not given the outer run's own files")
	}

	if err := cmd.Run(); err != nil {
		t.Fatalf("run the inner stand-in: %v", err)
	}

	if output.Len() != 0 {
		t.Fatalf("the inner run on a terminal wrote %q to the test's output", output.String())
	}

	for path, want := range map[string]string{out.Name(): "drawn\n", errOut.Name(): "said\n"} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		if string(got) != want {
			t.Fatalf("%s holds %q, want %q", filepath.Base(path), got, want)
		}
	}
}

// THE OUTER RUN GIVES ITS INNER ONE ITS OWN STREAMS: outerStreams is this process's, and
// runInside passes them, whole, to wireStreams and sets no command's streams itself.
// runInside cannot run here (it needs root and a sandbox), so its body is read.
func TestTheOuterRunWiresItsStreamsThroughOnePlace(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "realsandbox_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var body *ast.BlockStmt

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runInside" {
			body = fn.Body
		}
	}

	if body == nil {
		t.Fatal("realsandbox_linux.go has no runInside")
	}

	if got := outerStreams(); got.in != os.Stdin || got.out != os.Stdout || got.err != os.Stderr {
		t.Fatalf("outerStreams is %+v, not this process's standard streams", got)
	}

	// THE STREAMS wireStreams IS GIVEN are a variable assigned from outerStreams() alone.
	fromOuter := map[string]bool{}
	wired := false

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
				if call, ok := n.Rhs[0].(*ast.CallExpr); ok {
					if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "outerStreams" {
						if v, ok := n.Lhs[0].(*ast.Ident); ok {
							fromOuter[v.Name] = true
						}
					}
				}
			}

			// NO STREAM SET BESIDE IT, on whatever the command is called.
			for _, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "Stdin", "Stdout", "Stderr":
						t.Errorf("runInside sets .%s itself, beside wireStreams", sel.Sel.Name)
					}
				}
			}
		case *ast.CallExpr:
			if fn, ok := n.Fun.(*ast.Ident); ok && fn.Name == "wireStreams" && len(n.Args) == 3 {
				if v, ok := n.Args[1].(*ast.Ident); ok && fromOuter[v.Name] {
					wired = true
				}
			}
		}

		return true
	})

	if !wired {
		t.Fatal("runInside never gives wireStreams this process's own streams, so its inner run reads no input")
	}
}

// A TERMINAL'S SETTINGS ARE PUT BACK as they were read, though what ran between changed them
// (an inner run made it raw and was killed before its own restore); a file is no terminal
// and has nothing to put back.
func TestATerminalsSettingsArePutBack(t *testing.T) {
	t.Parallel()

	tty := pseudoTerminal(t)
	fd := int(tty.Fd())

	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}

	restore := keepTerminal(t, tty)
	if restore == nil {
		t.Fatal("a terminal's settings were not kept")
	}

	if _, err := term.MakeRaw(fd); err != nil {
		t.Fatal(err)
	}

	if raw, err := unix.IoctlGetTermios(fd, unix.TCGETS); err != nil || raw.Lflag == before.Lflag {
		t.Fatalf("the terminal was not made raw (%v), so its restore proves nothing", err)
	}

	restore()

	after, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}

	if after.Lflag != before.Lflag || after.Iflag != before.Iflag || after.Oflag != before.Oflag {
		t.Fatalf("the terminal's settings are %+v after the restore, want %+v", after, before)
	}

	if keepTerminal(t, create(t, filepath.Join(t.TempDir(), "file"))) != nil {
		t.Fatal("a file's settings were kept, as a terminal's")
	}
}

// leaderRole and keeperRole are the last argument of a run of this test binary as a terminal's
// leader or its keeper, followed by the case; nothing else runs either, so neither a variable
// left in an environment nor an ordinary -test.run turns a run of this package's tests into one.
const (
	leaderRole = "realsandbox-terminal-leader="
	keeperRole = "realsandbox-terminal-keeper="
)

func init() {
	if len(os.Args) == 4 && os.Args[1] == "-test.run" && os.Args[2] == "^$" &&
		strings.HasPrefix(os.Args[3], leaderRole) {
		os.Exit(leadTerminal(strings.TrimPrefix(os.Args[3], leaderRole)))
	}
}

// leadTerminal is the leader of a session whose controlling terminal is its standard input. It
// runs TestTheTerminalKeeper on it, in a group of its own for the background, or in a group of
// its own in the foreground for a keeper the terminal is taken from, and says whether it
// returned within a bound, or what state it was in.
func leadTerminal(where string) int {
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run", "^TestTheTerminalKeeper$",
		keeperRole+where)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stdout
	// ENDED WITH ITS LEADER, which is its only watchdog.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}

	switch where {
	case "background":
		cmd.SysProcAttr.Setpgid = true
	case "moved":
		cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Foreground, cmd.SysProcAttr.Ctty = true, true, 0
	}

	if err := cmd.Start(); err != nil {
		fmt.Printf("LEADER: start the keeper: %v\n", err)

		return 2
	}

	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			fmt.Printf("LEADER: the keeper failed: %v\n", err)

			return 1
		}

		fmt.Println("LEADER: the keeper returned")

		return 0
	case <-time.After(10 * time.Second):
		state := "unread"

		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		if i := bytes.LastIndexByte(stat, ')'); err == nil && i >= 0 && i+2 < len(stat) {
			state = string(stat[i+2])
		}

		fmt.Printf("LEADER: the keeper did not return within 10s; its state is %s\n", state)

		if err := cmd.Process.Kill(); err != nil {
			fmt.Printf("LEADER: end the keeper: %v\n", err)
		}

		<-done

		return 3
	}
}

// TestTheTerminalKeeper keeps its standard input's settings and puts them back, as runInside
// does around its inner run, for TestATerminalIsKeptOnlyFromItsForeground. Between the two it
// turns echo off, so a restore that writes nothing is told from one that puts it back; then a
// moved keeper hands the terminal's foreground to its leader, as a shell's `bg` does, and a
// detached one gives up its controlling terminal.
func TestTheTerminalKeeper(t *testing.T) {
	t.Parallel()

	args := flag.Args()
	if len(args) != 1 || !strings.HasPrefix(args[0], keeperRole) {
		t.Skip("run by TestATerminalIsKeptOnlyFromItsForeground, on a terminal of its own")
	}

	where := strings.TrimPrefix(args[0], keeperRole)
	fd := int(os.Stdin.Fd())

	restore := keepTerminal(t, os.Stdin)
	fmt.Printf("KEEPER: kept=%t\n", restore != nil)

	if restore != nil {
		tio, err := unix.IoctlGetTermios(fd, unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}

		tio.Lflag &^= unix.ECHO

		if err := unix.IoctlSetTermios(fd, unix.TCSETS, tio); err != nil {
			t.Fatal(err)
		}

		switch where {
		case "moved":
			leader, err := unix.Getpgid(os.Getppid())
			if err != nil {
				t.Fatal(err)
			}

			if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, leader); err != nil {
				t.Fatalf("give the terminal's foreground to the leader: %v", err)
			}
		case "detached":
			if err := unix.IoctlSetInt(fd, unix.TIOCNOTTY, 0); err != nil {
				t.Fatalf("give up the controlling terminal: %v", err)
			}
		}

		restore()
	}

	tio, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}

	fmt.Printf("KEEPER: echo=%t\n", tio.Lflag&unix.ECHO != 0)
	fmt.Println("KEEPER: put back")
}

// A TERMINAL'S SETTINGS ARE KEPT AND PUT BACK ONLY FROM ITS FOREGROUND: a run in the background
// of its controlling terminal, as `timeout` without --foreground starts one, is stopped by
// SIGTTOU when it writes them back, past its own timeout and with its sandbox never taken
// down, so it keeps nothing; one that was in the foreground when it kept them and is not when
// it would put them back (a person's `bg`) leaves them, and so does one that is no longer
// the terminal's session's; one in the foreground throughout puts them back. Each on a new
// pseudo-terminal, the controlling terminal of a session the leader makes, whose echo is on.
func TestATerminalIsKeptOnlyFromItsForeground(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ where, kept, echo string }{
		{"foreground", "true", "true"},
		{"background", "false", "true"},
		{"moved", "true", "false"},
		{"detached", "true", "false"},
	} {
		t.Run(c.where, func(t *testing.T) {
			t.Parallel()

			tty := pseudoTerminal(t)

			// ITS OWN DEADLINE, past the leader's ten seconds: a leader that never returns is
			// killed, and its keeper with it.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			var out bytes.Buffer

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", "^$", leaderRole+c.where)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, &out, &out
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			cmd.WaitDelay = 5 * time.Second

			if err := cmd.Run(); err != nil {
				t.Fatalf("the keeper in the %s: %v\n%s", c.where, err, out.String())
			}

			for _, want := range []string{
				"KEEPER: kept=" + c.kept + "\n", "KEEPER: echo=" + c.echo + "\n", "KEEPER: put back\n",
				"LEADER: the keeper returned\n",
			} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("the keeper in the %s said %q, want %q in it", c.where, out.String(), want)
				}
			}
		})
	}
}

// WHAT TIOCGPGRP SAYS IS JUDGED, could-not-tell as the background: an answer other than ENOTTY
// is the controlling terminal's, and a foreground group of 0, which the kernel answers for one
// outside this PID namespace, is never this run's, even where this run's own group reads 0.
func TestATerminalsJobIsJudgedFromWhatTheKernelSaid(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name            string
		foreground, own int
		err             error
		want            terminalJob
	}{
		{"this run's foreground", 5, 5, nil, terminalJob{controlling: true}},
		{"another group's foreground", 6, 5, nil, terminalJob{controlling: true, background: true}},
		{"a group outside this namespace", 0, 0, nil, terminalJob{controlling: true, background: true}},
		{"no group", -1, 5, nil, terminalJob{controlling: true, background: true}},
		{"not the controlling terminal", 0, 5, unix.ENOTTY, terminalJob{}},
		{"could not tell", 5, 5, unix.EIO, terminalJob{controlling: true, background: true}},
	} {
		if got := judgeJob(c.foreground, c.err, c.own); got != c.want {
			t.Errorf("%s: judged %+v, want %+v", c.name, got, c.want)
		}
	}
}

// pseudoTerminal is the terminal end of a new pseudo-terminal, closed with the test.
func pseudoTerminal(t *testing.T) *os.File {
	t.Helper()

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}

	t.Cleanup(func() { _ = ptmx.Close() })

	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock the pseudo-terminal: %v", err)
	}

	n, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("name the pseudo-terminal: %v", err)
	}

	tty, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open the pseudo-terminal: %v", err)
	}

	t.Cleanup(func() { _ = tty.Close() })

	if !isTerminal(tty) {
		t.Fatal("a pseudo-terminal is not taken for a terminal")
	}

	return tty
}

func create(t *testing.T, path string) *os.File {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	return f
}
