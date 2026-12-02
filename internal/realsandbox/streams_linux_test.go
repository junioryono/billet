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

	cmd := exec.CommandContext(t.Context(), "cat")
	wireStreams(cmd, streams{in: f, out: os.Stdout, err: os.Stderr}, &output)

	if err := cmd.Run(); err != nil {
		t.Fatalf("run the inner stand-in: %v", err)
	}

	if got := output.String(); got != "the owner's keys\n" {
		t.Fatalf("the inner run read %q, and wrote it to the test's output; want the outer run's input", got)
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

// THE OUTER RUN GIVES ITS INNER ONE ITS STREAMS THROUGH wireStreams, and sets none itself:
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

	wired := false

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "wireStreams" {
				wired = true
			}
		case *ast.SelectorExpr:
			switch n.Sel.Name {
			case "Stdin", "Stdout", "Stderr":
				if x, ok := n.X.(*ast.Ident); ok && x.Name == "cmd" {
					t.Errorf("runInside sets cmd.%s itself, beside wireStreams", n.Sel.Name)
				}
			}
		}

		return true
	})

	if !wired {
		t.Fatal("runInside never calls wireStreams, so its inner run reads no input")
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
