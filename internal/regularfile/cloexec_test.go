package regularfile

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

// A DESCRIPTOR THIS PACKAGE MAKES IS CLOSE-ON-EXEC FROM ITS FIRST INSTANT (#988), so no
// call that makes one and then sets the flag may appear in it: between the two, a fork by
// another goroutine inherits the descriptor. Read from the package's own source, every
// platform's file at once, since a darwin build is what carried the two-step dup and a
// linux run of this test would not compile it.
func TestNoDescriptorIsMadeAndThenMarkedCloseOnExec(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	banned := map[string]bool{"Dup": true, "Dup2": true, "Dup3": true, "CloseOnExec": true}
	fset := token.NewFileSet()
	checked := 0

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		checked++

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}

			pkg, ok := sel.X.(*ast.Ident)
			if ok && (pkg.Name == "syscall" || pkg.Name == "unix") && banned[sel.Sel.Name] {
				t.Errorf("%s calls %s.%s, which makes a descriptor a fork can inherit before it is marked "+
					"close-on-exec; duplicate with F_DUPFD_CLOEXEC", fset.Position(call.Pos()), pkg.Name, sel.Sel.Name)
			}

			return true
		})
	}

	if checked < 3 {
		t.Fatalf("read %d of the package's files; the check would pass on nothing", checked)
	}
}

// The child's side of TestAForkBesideAnOpenInheritsNothing: it reports whether any
// descriptor it was born with is the file the parent keeps opening.
const (
	forkScanEnv  = "BILLET_TEST_REGULARFILE_SCAN"
	forkScanHeld = "HELD"
	forkScanNone = "NONE"
)

// TestForkScanHelper is not a test. It is the child a fork starts: it looks at every
// descriptor it was born with for the file the parent named, and says whether it holds
// it.
func TestForkScanHelper(t *testing.T) {
	want := os.Getenv(forkScanEnv)
	if want == "" {
		t.Skip("not the helper process")
	}

	for fd := 3; fd < 1024; fd++ {
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			continue
		}

		if strconv.FormatUint(uint64(st.Dev), 10)+":"+strconv.FormatUint(st.Ino, 10) == want {
			_, _ = os.Stdout.WriteString(forkScanHeld + "\n")

			return
		}
	}

	_, _ = os.Stdout.WriteString(forkScanNone + "\n")
}

// A FORK BESIDE AN OPEN INHERITS NOTHING (#988). One goroutine forks children in a loop
// while others open the file through Open as fast as they can; a child born holding the
// file means a descriptor existed without close-on-exec, which is the window a `tart
// run` started beside an open falls into. The children are this test binary, because Go
// opens everything else it makes close-on-exec, so a descriptor a child finds is one
// this package made.
//
// A CHANCE, NOT A CERTAINTY: a fork has to land in the window. Against the two-step dup on
// the development Mac (macOS 27, 2026-11-30) it failed 5 runs of 5, with 3 to 11 of the 300
// children born holding the file; the structural test above is the deterministic guard.
func TestAForkBesideAnOpenInheritsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("forks a few hundred children")
	}

	// LINUX REOPENS THROUGH /proc/self/fd WITH O_CLOEXEC IN THE ONE CALL, so the dup this
	// probes is not there, and the probe is not cheap: 303 s under -race on the shared Linux
	// host (2026-11-30). The structural test above holds every platform's source.
	if runtime.GOOS == "linux" {
		t.Skip("the dup this probes is Darwin's; Linux reopens with close-on-exec in one call")
	}

	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}

	identity := strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(st.Ino, 10)

	var (
		stop    atomic.Bool
		opens   atomic.Int64
		openErr atomic.Value
		wg      sync.WaitGroup
	)

	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				f, _, err := Open(path, Options{})
				if err != nil {
					openErr.Store(err)

					return
				}

				_ = f.Close()

				opens.Add(1)
			}
		})
	}

	const forks = 300

	held := 0

	for range forks {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestForkScanHelper$")
		cmd.Env = append(os.Environ(), forkScanEnv+"="+identity)

		out, err := cmd.Output()
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("the child failed: %v", err)
		}

		if bytes.Contains(out, []byte(forkScanHeld)) {
			held++
		} else if !bytes.Contains(out, []byte(forkScanNone)) {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("the child said neither %s nor %s: %q", forkScanHeld, forkScanNone, out)
		}
	}

	stop.Store(true)
	wg.Wait()

	if err, ok := openErr.Load().(error); ok {
		t.Fatalf("an open beside the forks failed: %v", err)
	}

	if opens.Load() == 0 {
		t.Fatal("no open ran beside the forks, so nothing was tested")
	}

	if held > 0 {
		t.Errorf("%d of %d children were born holding the file, across %d opens: a descriptor this package "+
			"made existed without close-on-exec", held, forks, opens.Load())
	}
}
