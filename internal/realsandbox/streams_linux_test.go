//go:build linux

package realsandbox

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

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
