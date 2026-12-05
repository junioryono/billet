package state

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/deploy"
)

// readinessMargin is a floor the server unit's start bound must leave beyond
// an open's own budgets when systemd grants no extension, for the process's
// own start and its report of readiness. Not a measurement.
const readinessMargin = 10 * time.Second

// THE WHOLE OPEN FITS THE SERVER UNIT'S START BOUND WITHOUT AN EXTENSION.
//
// The unit is Type=notify with TimeoutStartSec, so systemd kills a control
// plane still opening past it whatever billet's own budgets say. The open is
// the scan's bound plus ONE startup budget, because the startup budget is
// paused for the scan rather than restarted after it.
func TestTheIntegrityScanFitsTheServerUnitsStartBound(t *testing.T) {
	if integrityScanFloor+defaultStartupTimeout+readinessMargin > deploy.UnitStartTimeout {
		t.Errorf("the integrity scan may take %s and the rest of the open %s, which with %s to "+
			"report ready is past the server unit's %s start bound", integrityScanFloor,
			defaultStartupTimeout, readinessMargin, deploy.UnitStartTimeout)
	}

	if integrityScanFloor <= 55*time.Second {
		t.Errorf("the integrity scan's floor %s does not cover the 55s cold read the reference "+
			"ledger measured on 2026-10-17", integrityScanFloor)
	}

	if StartupBound() != integrityScanFloor+startupTimeout {
		t.Errorf("StartupBound is %s, want the scan's floor and the startup budget, %s",
			StartupBound(), integrityScanFloor+startupTimeout)
	}
}

// A LEDGER'S SCAN IS GIVEN TIME FOR ITS SIZE (#1553): the floor for a small one,
// and the size read at the measured worst rate for a large one, never less as it
// grows; the 1.1 GiB ledger that failed a reference deployment's upgrade on the
// fixed bound is given more than the floor.
func TestAScansBoundGrowsWithItsLedger(t *testing.T) {
	t.Parallel()

	const gib = int64(1) << 30

	for _, c := range []struct {
		size int64
		want time.Duration
	}{
		{0, integrityScanFloor},
		{-1, integrityScanFloor},
		{80 * coldScanRate, integrityScanFloor},
		{80*coldScanRate + 1, 81 * time.Second},
		{gib + gib/10, time.Duration((gib+gib/10+coldScanRate-1)/coldScanRate) * time.Second},
		{math.MaxInt64, (math.MaxInt64 / time.Second / 2) * time.Second},
	} {
		if got := integrityScanBound(c.size); got != c.want {
			t.Errorf("a ledger of %d bytes is given %s, want %s", c.size, got, c.want)
		}
	}

	if got := integrityScanBound(gib + gib/10); got <= integrityScanFloor {
		t.Errorf("the 1.1 GiB ledger that failed on the fixed bound is given %s, not more than the floor", got)
	}

	// HELD TO THE MEASUREMENT, NOT TO ITSELF: the reference deployment's ledger, which
	// took 174.0 s to integrity_check and 147.1 s to quick_check warm (2026-12-05), is
	// given at least three times the slower, for a cold read on a busy host.
	if got := integrityScanBound(1_169_920_000); got < 3*174*time.Second {
		t.Errorf("the measured 1,169,920,000-byte ledger is given %s, less than three times its 174 s check", got)
	}

	// AND WHAT A CALLER ADDS TO THE LONGEST BOUND STILL HAS NOT PASSED.
	if got := integrityScanBound(math.MaxInt64) + startupTimeout + 10*time.Minute; got <= 0 {
		t.Errorf("the longest bound with a caller's additions overflowed to %s", got)
	}

	previous := time.Duration(0)

	for size := int64(0); size <= 4*gib; size += gib / 8 {
		got := integrityScanBound(size)
		if got < previous {
			t.Errorf("a ledger of %d bytes is given %s, less than a smaller one's %s", size, got, previous)
		}

		previous = got
	}
}

// THE SIZE IS THE FILE'S AND ITS LOG'S, AS THEY ARE NOW, and a state directory
// named by nobody is never the working directory's ledger.
func TestAScansBoundReadsItsLedgerAndItsLog(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db := filepath.Join(dir, "billet.db")

	if got := StartupBoundAt(dir); got != integrityScanFloor+startupTimeout {
		t.Errorf("a state directory with no ledger has an open bound of %s, want the floor's %s", got,
			integrityScanFloor+startupTimeout)
	}

	// SPARSE, so a ledger past the floor costs no disk.
	for path, size := range map[string]int64{db: 300 * coldScanRate, db + "-wal": 20 * coldScanRate} {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}

		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if got, want := StartupBoundAt(dir), 320*time.Second+startupTimeout; got != want {
		t.Errorf("a ledger of 300 and a log of 20 seconds' read has an open bound of %s, want %s", got, want)
	}

	if got, want := ScanBeyondFloorAt(dir), 320*time.Second-integrityScanFloor; got != want {
		t.Errorf("its scan is given %s beyond the floor, want %s", got, want)
	}

	if got := (&sqliteBackend{path: db}).integrityScanBound(); got != 320*time.Second {
		t.Errorf("the open gives its scan %s, want the 320s its size needs", got)
	}
}

// NO STATE DIRECTORY NAMED IS NEVER THE WORKING DIRECTORY'S LEDGER: a host with no
// control plane is given the floor, whatever lies where it runs. Not parallel: it
// changes the process's working directory.
func TestNoStateDirectoryIsNeverTheWorkingDirectorysLedger(t *testing.T) {
	dir := t.TempDir()

	f, err := os.Create(filepath.Join(dir, "billet.db"))
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Truncate(300 * coldScanRate); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)

	if got := StartupBoundAt(""); got != integrityScanFloor+startupTimeout {
		t.Errorf("no state directory has an open bound of %s, want the floor's", got)
	}

	if got := ScanBeyondFloorAt(""); got != 0 {
		t.Errorf("no state directory is given %s beyond the floor, want none", got)
	}
}

// THE SCAN RUNS UNDER ITS OWN BOUND, AND THE STARTUP BUDGET IS PAUSED FOR IT.
//
// A cold quick_check of a large ledger cannot be produced in a unit test, so
// the open path is asserted structurally. openDir:
//   - takes started before the first startup budget is derived;
//   - measures spent := time.Since(started) before the scan;
//   - scans under scanCtx := context.WithTimeout(ctx, scanBound), its bound read
//     from the backend's integrityScanBound before it, from the caller's context
//     and not the one carrying the startup budget;
//   - derives both startup budgets from budget, the one the open was given
//     (startupTimeout unless WithStartupBudget said otherwise), and resumes
//     context.WithTimeout(ctx, budget - spent) after the scan.
//
// And the SQLite scan reads through the context it is handed, so the open's
// bound reaches the read and `billet check`'s unbounded context does too.
func TestTheIntegrityScanRunsOutsideTheStartupBudget(t *testing.T) {
	fset := token.NewFileSet()

	open := funcDecl(t, fset, "state.go", "openDir")
	if open == nil {
		t.Fatal("state.go no longer declares openDir, the open path this test reads")
	}

	var started, firstBudget, spent, sized, bound, scan, resumed token.Pos

	ast.Inspect(open.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Rhs) != 1 {
				return true
			}

			call, ok := node.Rhs[0].(*ast.CallExpr)
			if !ok {
				return true
			}

			lhs := exprName(node.Lhs[0])

			switch {
			case lhs == "started" && exprName(call.Fun) == "time.Now":
				started = node.Pos()
			case lhs == "spent" && exprName(call.Fun) == "time.Since" && len(call.Args) == 1 &&
				exprName(call.Args[0]) == "started":
				spent = node.Pos()
			case lhs == "scanBound" && len(call.Args) == 0:
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "integrityScanBound" {
					t.Error("the scan's bound is not read from the backend's integrityScanBound")
				}

				sized = node.Pos()
			case lhs == "scanCtx" && exprName(call.Fun) == "context.WithTimeout" && len(call.Args) == 2:
				if exprName(call.Args[0]) != "ctx" || exprName(call.Args[1]) != "scanBound" {
					t.Error("the scan's context is not context.WithTimeout(ctx, scanBound)")
				}

				bound = node.Pos()
			case lhs == "startupCtx" && exprName(call.Fun) == "context.WithTimeout" && len(call.Args) == 2:
				if !firstBudget.IsValid() {
					firstBudget = node.Pos()

					if exprName(call.Args[1]) != "budget" {
						t.Errorf("the first startup budget is %s, not budget, the one this open was given",
							exprName(call.Args[1]))
					}

					return true
				}

				if resumed.IsValid() {
					return true
				}

				resumed = node.Pos()

				if exprName(call.Args[0]) != "ctx" {
					t.Errorf("the startup budget after the scan derives from %s; deriving from the "+
						"first startup context resumes one that may already have expired",
						exprName(call.Args[0]))
				}

				left, ok := call.Args[1].(*ast.BinaryExpr)
				if !ok || left.Op != token.SUB || exprName(left.X) != "budget" ||
					exprName(left.Y) != "spent" {
					t.Error("the startup budget after the scan is not budget - spent; " +
						"restarting it whole lets an open outlast the unit's start bound")
				}
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "integrityCheck" || len(node.Args) == 0 {
				return true
			}

			if exprName(node.Args[0]) != "scanCtx" {
				t.Errorf("openDir scans under %s at %s; the scan runs under scanCtx, its own bound",
					exprName(node.Args[0]), fset.Position(node.Pos()))
			}

			scan = node.Pos()
		}

		return true
	})

	for _, step := range []struct {
		what   string
		at     token.Pos
		before token.Pos
	}{
		{"started := time.Now()", started, firstBudget},
		{"the first startup budget", firstBudget, spent},
		{"spent := time.Since(started)", spent, scan},
		{"the scan's bound read from its ledger", sized, bound},
		{"the scan's bound", bound, scan},
		{"the scan", scan, resumed},
	} {
		if !step.at.IsValid() || !step.before.IsValid() || step.at > step.before {
			t.Errorf("%s is missing or out of order in openDir; the open takes started, derives the "+
				"startup budget, measures spent, bounds and runs the scan, then resumes the budget", step.what)
		}
	}

	// What ran under the first budget must be measured into spent, and what runs
	// after the scan under the resumed one: a step between the two would be
	// either counted twice or not at all. Source order is execution order only
	// outside a closure, a defer and a go statement, so startupCtx is refused
	// in those; and the ping and the preparation are named, because a count of
	// steps on each side would pass with either of them moved past spent.
	usedBefore := map[string]bool{}

	var after int

	walk := func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit, *ast.DeferStmt, *ast.GoStmt:
			ast.Inspect(node, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok && id.Name == "startupCtx" {
					t.Errorf("startupCtx is used at %s inside a closure, a defer or a go statement, "+
						"where its source position is not when it runs", fset.Position(id.Pos()))
				}

				return true
			})

			return false
		case *ast.CallExpr:
			uses := false

			for _, arg := range node.Args {
				ast.Inspect(arg, func(m ast.Node) bool {
					if id, ok := m.(*ast.Ident); ok && id.Name == "startupCtx" {
						uses = true
					}

					return true
				})
			}

			if !uses {
				return true
			}

			switch at := node.Pos(); {
			case spent.IsValid() && at < spent:
				if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
					usedBefore[sel.Sel.Name] = true
				}
			case resumed.IsValid() && at > resumed:
				after++
			default:
				t.Errorf("a step at %s runs under startupCtx between spent and the resumed budget",
					fset.Position(at))
			}
		}

		return true
	}

	ast.Inspect(open.Body, walk)

	if after == 0 {
		t.Error("nothing in openDir runs under the resumed startup budget")
	}

	for _, step := range []string{"PingContext", "prepare"} {
		if !usedBefore[step] {
			t.Errorf("openDir's %s does not run under the startup budget before spent is measured; "+
				"the time it took would be handed back to the open", step)
		}
	}

	check := funcDecl(t, fset, "sqlitebackend.go", "integrityCheck")
	if check == nil {
		t.Fatal("sqlitebackend.go no longer declares integrityCheck")
	}

	reads := false

	ast.Inspect(check.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && len(c.Args) > 0 {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "QueryRowContext" {
				reads = exprName(c.Args[0]) == "ctx"
			}
		}

		return true
	})

	if !reads {
		t.Error("the SQLite scan does not read through the context it is handed")
	}
}

// funcDecl is the function or method named name in one of this package's files.
func funcDecl(t *testing.T, fset *token.FileSet, file, name string) *ast.FuncDecl {
	t.Helper()

	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}

	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name {
			return fd
		}
	}

	return nil
}

// exprName is an identifier or a selector as written.
func exprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return exprName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprName(x.X) + "." + x.Sel.Name
	default:
		return "an expression"
	}
}
