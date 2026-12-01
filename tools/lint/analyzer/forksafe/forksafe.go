// Package forksafe reports a test that writes an executable without holding
// syscall.ForkLock.
//
// WHAT THE RULE IS. Between the open and the close of os.WriteFile, a fork in any
// other parallel test inherits the write descriptor, and until that child execs,
// exec of the file fails with ETXTBSY, "text file busy" (Go issue 22315). A shell
// that meets it on a shebang reports 126, and one that meets it on a command name
// carries on down PATH to the real binary, so the test fails for nothing or
// passes against something else. syscall's forkExec, the path every os/exec start
// takes, holds syscall.ForkLock while it creates the child, so a write made under
// that lock can be copied by no such child. Every package whose tests write an
// executable does it through its own forkSafeWriteFile, in forksafe_test.go or
// forksafe_ext_test.go, which holds the lock across the write (#233, #995).
//
// HOW IT DECIDES. A call to os.WriteFile or os.OpenFile, resolved through types
// rather than by name, is reported when its mode has an execute bit, unless the
// function it is written in holds syscall.ForkLock at that point:
//
//   - The mode is read from its constant value, so 0o700, os.ModePerm and
//     fs.FileMode(0o755) are all the same question: is any of 0o111 set.
//   - A mode that is not a constant cannot be shown to be safe and is reported as
//     such: a helper that takes the mode as a parameter is exactly how a bare
//     executable write hides from a grep (ec2's writeFile was called with 0o755).
//     Could-not-tell never collapses into no.
//   - Either function taken as a value (`w := os.WriteFile`, a writer handed to
//     the code under test) writes with a mode chosen wherever it is called, and
//     is reported for the same reason.
//
// THE LOCK, NOT A NAME. The exemption is a function whose own top-level
// statements call syscall.ForkLock.Lock() before the statement holding the write,
// with no plain syscall.ForkLock.Unlock() between them (a deferred Unlock leaves
// it held). Checking the lock rather than the name forkSafeWriteFile is what
// proves the mechanism is used: a helper of that name that forgot the lock is
// reported, and a correct helper of another name (a stub writer that locks,
// writes and unlocks) is not. The function is the innermost one, a function
// literal included, because a closure handed to t.Cleanup or a goroutine runs
// after its parent's lock is gone.
//
// # What it does not look at
//
//   - Files other than _test.go ones. The race is between parallel tests in one
//     test binary; production code that writes an executable is a different
//     question, and a test that runs one is not seen here.
//   - Generated files, as go/ast reports them.
//   - os.Create followed by os.Chmod, and any other way to make a file executable
//     after writing it. The same race holds; nothing in billet's tests does it,
//     and following a path from the write to the chmod is not this analyzer.
//   - Whether an os.OpenFile under the lock keeps it until Close. The descriptor
//     is open until then, so a lock released earlier protects nothing; the fix
//     this analyzer points to is forkSafeWriteFile, which cannot get that wrong.
//   - A raw or native fork that does not take syscall.ForkLock. Nothing in billet
//     makes one.
package forksafe

import (
	"go/ast"
	"go/constant"
	"go/types"

	"golang.org/x/tools/go/analysis"

	"github.com/junioryono/billet/tools/lint/suppress"
)

const analyzerName = "forksafe"

// Analyzer is the forksafe analyzer.
var Analyzer = &analysis.Analyzer{
	Name: analyzerName,
	Doc:  "report a test that writes an executable without holding syscall.ForkLock",
	Run:  run,
}

// writers are the os functions that create a file with a mode, and the index of
// that mode among their arguments.
var writers = map[string]int{
	"WriteFile": 2,
	"OpenFile":  2,
}

// execBits are the permission bits that make a file executable by anyone.
const execBits = 0o111

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		name := pass.Fset.Position(file.Pos()).Filename

		if ast.IsGenerated(file) || !isTestFile(name) {
			continue
		}

		// ONLY READ A FILE THAT HAS SOMETHING TO INDEX, as rawsql does: Pass.ReadFile
		// refuses a path outside the package it was handed.
		var ignores suppress.Lines

		if suppress.Present(file) {
			src, err := pass.ReadFile(name)
			if err != nil {
				return nil, err
			}

			ignores = suppress.Index(pass, file, src)
		}

		c := &checker{pass: pass, ignores: ignores, called: map[*ast.Ident]bool{}}

		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				if fn.Body != nil {
					c.walkBody(fn.Body)
				}

				continue
			}

			// A package-level declaration holds no lock, and may hold a function
			// literal or a function value.
			c.inspect(decl, false)
		}

		ignores.ReportUnused(pass, analyzerName)
	}

	return nil, nil
}

type checker struct {
	pass    *analysis.Pass
	ignores suppress.Lines
	// called marks the identifiers already judged as the callee of a call, so the
	// identifier case does not report them again as a function value.
	called map[*ast.Ident]bool
}

// walkBody judges one function's body, tracking whether it holds ForkLock across
// its own top-level statements.
//
// TOP-LEVEL ONLY. A Lock inside an if or a loop is not counted as held after it,
// which can only report more, never less: every helper in billet locks as its
// first statement.
func (c *checker) walkBody(body *ast.BlockStmt) {
	held := false

	for _, stmt := range body.List {
		switch {
		case c.isForkLockCall(stmt, "Lock"):
			held = true
		case c.isForkLockCall(stmt, "Unlock"):
			held = false
		default:
			c.inspect(stmt, held)
		}
	}
}

// inspect judges every write and function value under n, with held saying
// whether the enclosing function holds ForkLock there.
func (c *checker) inspect(n ast.Node, held bool) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			// ITS OWN FUNCTION, starting unlocked: it runs whenever it is called,
			// which for a closure handed to t.Cleanup or a goroutine is after the
			// parent's lock is gone.
			c.walkBody(n.Body)

			return false

		case *ast.CallExpr:
			ident := calleeIdent(n.Fun)
			if ident == nil {
				return true
			}

			at, ok := c.writer(ident)
			if !ok {
				return true
			}

			c.called[ident] = true

			if !held {
				c.judgeCall(ident, n, at)
			}

			return true

		case *ast.Ident:
			if c.called[n] {
				return true
			}

			if _, ok := c.writer(n); ok {
				c.report(n,
					"os.%s taken as a value writes with a mode chosen wherever it is called, "+
						"so this cannot be shown not to write an executable outside "+
						"syscall.ForkLock. Hand over a function that writes through this "+
						"package's forkSafeWriteFile, or refuse an executable mode where it "+
						"is chosen and write `//billet:ignore %s // <why>`",
					n.Name, analyzerName)
			}
		}

		return true
	})
}

// judgeCall reports a write made outside the lock whose mode has, or may have, an
// execute bit.
func (c *checker) judgeCall(ident *ast.Ident, call *ast.CallExpr, at int) {
	if len(call.Args) <= at {
		return
	}

	mode, known := constantMode(c.pass.TypesInfo.Types[call.Args[at]])
	if !known {
		c.report(ident,
			"os.%s's mode is not a constant, so this cannot be shown not to write an "+
				"executable outside syscall.ForkLock. Pass a constant mode, write through "+
				"this package's forkSafeWriteFile, or refuse an executable mode where it "+
				"is chosen and write `//billet:ignore %s // <why>`",
			ident.Name, analyzerName)

		return
	}

	if mode&execBits == 0 {
		return
	}

	c.report(ident,
		"os.%s writes an executable (mode 0o%o) without holding syscall.ForkLock: a "+
			"fork by a parallel test inherits the open write descriptor, and exec of the "+
			"file fails with ETXTBSY until that child execs (Go issue 22315). Write it "+
			"through this package's forkSafeWriteFile (forksafe_test.go or "+
			"forksafe_ext_test.go), which holds syscall.ForkLock across the write",
		ident.Name, mode)
}

func (c *checker) report(ident *ast.Ident, format string, args ...any) {
	if c.ignores.Skip(c.pass, ident.Pos(), analyzerName) {
		return
	}

	c.pass.Reportf(ident.Pos(), format, args...)
}

// writer reports whether ident uses os.WriteFile or os.OpenFile, and where its
// mode sits among the arguments.
//
// Uses, so a declaration of a local function of the same name is not one.
func (c *checker) writer(ident *ast.Ident) (int, bool) {
	fn, ok := c.pass.TypesInfo.Uses[ident].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "os" {
		return 0, false
	}

	if sig, ok := fn.Type().(*types.Signature); !ok || sig.Recv() != nil {
		return 0, false
	}

	at, ok := writers[fn.Name()]

	return at, ok
}

// isForkLockCall reports whether stmt is exactly `syscall.ForkLock.<method>()`.
func (c *checker) isForkLockCall(stmt ast.Stmt, method string) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}

	call, ok := expr.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}

	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}

	ident := calleeIdent(sel.X)
	if ident == nil {
		return false
	}

	v, ok := c.pass.TypesInfo.Uses[ident].(*types.Var)

	return ok && v.Name() == "ForkLock" && v.Pkg() != nil && v.Pkg().Path() == "syscall"
}

// calleeIdent is the identifier an expression names: `os.WriteFile`'s WriteFile,
// a dot-imported `WriteFile`, either in parentheses.
func calleeIdent(expr ast.Expr) *ast.Ident {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e
	case *ast.SelectorExpr:
		return e.Sel
	default:
		return nil
	}
}

// constantMode is the mode's value when the type checker knows it.
func constantMode(tv types.TypeAndValue) (uint64, bool) {
	if tv.Value == nil {
		return 0, false
	}

	return constant.Uint64Val(constant.ToInt(tv.Value))
}

// isTestFile reports whether a path is a Go test file, by suffix, as rawsql's
// does: a test package's Files hold both its own sources and its _test.go ones.
func isTestFile(path string) bool {
	const suffix = "_test.go"

	return len(path) > len(suffix) && path[len(path)-len(suffix):] == suffix
}
