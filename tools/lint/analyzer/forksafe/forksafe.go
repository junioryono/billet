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
// forksafe_ext_test.go, which holds the lock across the write, or under the same
// lock taken inline in the plain shape below (#233, #995).
//
// HOW IT DECIDES. A call to os.WriteFile or os.OpenFile, or to the os.Root methods
// of those names, resolved through types rather than by name, is reported when
// its mode has an execute bit, unless the function it is written in holds
// syscall.ForkLock at that point:
//
//   - The mode is read from its constant value, so 0o700, os.ModePerm and
//     fs.FileMode(0o755) are all the same question: is any of 0o111 set.
//   - A mode that is not a constant, or not an argument of its own (a call
//     spreading another function's results), cannot be shown to be safe and is
//     reported as such: a helper that takes the mode as a parameter is exactly how
//     a bare executable write hides from a grep (writeFile helpers in
//     internal/ops/host and scripts/ were called with 0o755 46 times between them).
//     Could-not-tell never collapses into no.
//   - Either function taken as a value (`w := os.WriteFile`, a writer handed to
//     the code under test) writes with a mode chosen wherever it is called, and
//     is reported for the same reason, wherever the value is taken.
//   - An os.OpenFile whose constant flags open the file read-only makes no write
//     descriptor for a fork to copy, and is not reported whatever its mode.
//
// THE LOCK, NOT A NAME. The exemption is a function whose own top-level
// statements call syscall.ForkLock.Lock() before the statement holding the write,
// with no top-level syscall.ForkLock.Unlock() between them (a deferred Unlock
// leaves it held). Checking the lock rather than the name forkSafeWriteFile is
// what proves the mechanism is used: a helper of that name that forgot the lock
// is reported, and a correct helper of another name (a stub writer that locks,
// writes and unlocks) is not.
//
// ONLY THE PLAIN SHAPE IS CREDITED. A function holds the lock for this analyzer
// from a top-level Lock until a top-level Unlock or until any other top-level
// statement that mentions syscall.ForkLock, a closure it declares or calls
// included, and never in a function with a goto. An Unlock inside an if, a lock
// reached through an alias or a closure, an RLock, or a jump over the Lock would
// each need a proof about which paths run, so each ends the hold or prevents it,
// which can only report more. Every helper in billet takes the plain shape. And
// because an alias taken in one function can release the lock in another
// (`unlock := syscall.ForkLock.Unlock`, captured by a closure that locks
// plainly), every mention of syscall.ForkLock in a test file that is not one of
// the plain statements is itself reported, where it is; an Unlock is plain only
// as the one release of its own function's Lock, since one in a closure that took
// none releases its caller's, and a second release of one Lock releases whoever
// holds it by then.
//
// WHEN THE WRITE RUNS, NOT WHERE IT IS WRITTEN. A function literal is its own
// function and starts unlocked, because a closure handed to t.Cleanup or a
// goroutine runs after its parent's lock is gone. For the same reason a write
// that is itself the call of a go or defer statement is never under its
// function's lock: a goroutine may start after the Unlock, and a deferred write
// runs after a `defer syscall.ForkLock.Unlock()` declared later.
//
// # What it does not look at
//
//   - Files other than _test.go ones, judged by the file's own name and not the
//     one a //line directive gives it. The race is between parallel tests in one
//     test binary; production code that writes an executable is a different
//     question, and a test that runs one is not seen here.
//   - Generated files, as go/ast reports them.
//   - A write that opens an existing executable with a data mode, such as
//     os.WriteFile(path, body, 0o600) over a stub made executable earlier: the mode
//     applies only when the file is created, so the descriptor is open on an
//     executable all the same. Telling that apart needs to follow the path from
//     one call to another, which this analyzer does not do; a test that rewrites a
//     stub writes it through forkSafeWriteFile again.
//   - os.Create followed by os.Chmod, os.CopyFS of an executable, and any other way
//     to make a file executable after writing it. The same race holds; nothing in
//     billet's tests does it, and following a path from the write to the chmod is
//     not this analyzer.
//   - Whether an os.OpenFile under the lock keeps it until Close. The descriptor
//     is open until then, so a lock released earlier protects nothing; the fix
//     this analyzer points to is forkSafeWriteFile, which cannot get that wrong.
//   - A lock released by another function the locking one calls, a helper that
//     unlocks it. The analyzer reads one function at a time, and no billet helper
//     does that.
//   - A raw or native fork that does not take syscall.ForkLock. Nothing in billet
//     makes one.
package forksafe

import (
	"go/ast"
	"go/constant"
	"go/token"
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

// writers are the os functions and os.Root methods that create a file with a
// mode, and the index of that mode among their arguments.
var writers = map[string]int{
	"WriteFile": 2,
	"OpenFile":  2,
}

// execBits are the permission bits that make a file executable by anyone.
const execBits = 0o111

// accessMode is O_ACCMODE, the bits of an open's flags that say read, write or
// both: 3 on linux and on darwin, where O_RDONLY is 0.
const accessMode = 0o3

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		// THE FILE'S OWN NAME, not the one a //line directive gives it: a directive
		// naming a .go file must not take a _test.go file out of scope.
		name := pass.Fset.PositionFor(file.Pos(), false).Filename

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

		c := &checker{
			pass:    pass,
			ignores: ignores,
			called:  map[*ast.Ident]bool{},
			judged:  map[*ast.CallExpr]bool{},
		}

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

		c.reportUnplainLockUse(file)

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
	// judged marks the calls a go or defer statement already judged, so the call
	// case does not judge them again under the lock.
	judged map[*ast.CallExpr]bool
}

// walkBody judges one function's body, tracking whether it holds ForkLock across
// its own top-level statements.
//
// IN ORDER, AND ONLY WHILE NOTHING ELSE TOUCHES THE LOCK. It holds from a
// top-level Lock until a top-level Unlock, or until any other top-level statement
// that mentions syscall.ForkLock, in a closure it declares or calls too: a closure
// invoked on the spot that unlocks ends the hold, and a subtest declared after
// the write and its Unlock, locking for itself, takes nothing from the write
// before it. A function with a goto holds nothing, since a jump can skip the
// Lock. A deferred Unlock leaves the lock held for the rest of the body.
func (c *checker) walkBody(body *ast.BlockStmt) {
	jumps := c.hasGoto(body)
	held := false

	for _, stmt := range body.List {
		switch {
		case c.isForkLockStmt(stmt, "Lock"):
			held = !jumps
		case c.isForkLockStmt(stmt, "Unlock"):
			held = false
		case c.isDeferredUnlock(stmt):
		default:
			if c.mentionsForkLock(stmt) {
				held = false
			}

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

		case *ast.GoStmt:
			c.judgeLater(n.Call)

		case *ast.DeferStmt:
			c.judgeLater(n.Call)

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

			if !held && !c.judged[n] {
				c.judgeCall(ident, n, at+c.receiverArgs(n.Fun))
			}

		case *ast.Ident:
			if c.called[n] {
				return true
			}

			if _, ok := c.writer(n); ok {
				c.report(n,
					"%s taken as a value writes with a mode chosen wherever it is called, "+
						"so this cannot be shown not to write an executable outside "+
						"syscall.ForkLock, even if the lock is held where the value is taken. "+
						"Hand over a function that writes through this package's "+
						"forkSafeWriteFile, or refuse an executable mode where it is chosen "+
						"and write `//billet:ignore %s // <why>`",
					c.writerName(n), analyzerName)
			}
		}

		return true
	})
}

// judgeLater judges a write that is itself the call of a go or defer statement as
// one made outside the lock: it runs after the statement, when nothing says the
// lock is still held.
func (c *checker) judgeLater(call *ast.CallExpr) {
	ident := calleeIdent(call.Fun)
	if ident == nil {
		return
	}

	at, ok := c.writer(ident)
	if !ok {
		return
	}

	c.called[ident] = true
	c.judged[call] = true
	c.judgeCall(ident, call, at+c.receiverArgs(call.Fun))
}

// judgeCall reports a write made outside the lock whose mode has, or may have, an
// execute bit.
func (c *checker) judgeCall(ident *ast.Ident, call *ast.CallExpr, at int) {
	// ONE ARGUMENT SPREADING ANOTHER FUNCTION'S RESULTS, os.WriteFile(args()), is a
	// mode with no expression of its own to read.
	if len(call.Args) <= at {
		c.cannotTell(ident)

		return
	}

	// The flags sit just before the mode, wherever a receiver moved both.
	if ident.Name == "OpenFile" && c.readOnly(call.Args[at-1]) {
		return
	}

	mode, known := constantValue(c.pass.TypesInfo.Types[call.Args[at]])
	if !known {
		c.cannotTell(ident)

		return
	}

	if mode&execBits == 0 {
		return
	}

	c.report(ident,
		"%s writes an executable (mode 0o%o) without holding syscall.ForkLock: a "+
			"fork by a parallel test inherits the open write descriptor, and exec of the "+
			"file fails with ETXTBSY until that child execs (Go issue 22315). %s",
		c.writerName(ident), mode, c.fix(ident))
}

// fix is the remedy a diagnostic names: this package's forkSafeWriteFile for a
// path, and the lock around the call itself for an os.Root method, because a
// path-based helper would write relative to the working directory instead of
// inside the root.
func (c *checker) fix(ident *ast.Ident) string {
	if c.isMethod(ident) {
		return "Hold syscall.ForkLock across this call, in the plain shape " +
			"forkSafeWriteFile takes around os.WriteFile; a path-based helper would " +
			"write outside the root"
	}

	return "Write it through this package's forkSafeWriteFile (forksafe_test.go or " +
		"forksafe_ext_test.go), which holds syscall.ForkLock across the write"
}

// writerName is how a diagnostic names the writer: os.WriteFile, or
// (*os.Root).WriteFile for the method.
func (c *checker) writerName(ident *ast.Ident) string {
	if c.isMethod(ident) {
		return "(*os.Root)." + ident.Name
	}

	return "os." + ident.Name
}

// isMethod reports whether ident uses a method, os.Root's, rather than a
// function of package os.
func (c *checker) isMethod(ident *ast.Ident) bool {
	fn, ok := c.pass.TypesInfo.Uses[ident].(*types.Func)
	if !ok {
		return false
	}

	sig, ok := fn.Type().(*types.Signature)

	return ok && sig.Recv() != nil
}

func (c *checker) cannotTell(ident *ast.Ident) {
	c.report(ident,
		"%s's mode is not a constant here, so this cannot be shown not to write an "+
			"executable outside syscall.ForkLock. Pass a constant mode, hold the lock "+
			"(%s), or refuse an executable mode where it is chosen and write "+
			"`//billet:ignore %s // <why>`",
		c.writerName(ident), lowerFirst(c.fix(ident)), analyzerName)
}

// lowerFirst lowers a remedy's first letter, to set it inside a sentence.
func lowerFirst(s string) string {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return s
	}

	return string(s[0]+'a'-'A') + s[1:]
}

// readOnly reports whether an open's flags are a constant that asks for neither
// writing nor reading and writing, so the open makes no write descriptor.
func (c *checker) readOnly(flags ast.Expr) bool {
	tv := c.pass.TypesInfo.Types[flags]
	if tv.Value == nil {
		return false
	}

	// SIGNED: flags are an int, and a negative constant is still a set of bits.
	v, exact := constant.Int64Val(constant.ToInt(tv.Value))

	return exact && v&accessMode == 0
}

func (c *checker) report(ident *ast.Ident, format string, args ...any) {
	if c.ignores.Skip(c.pass, ident.Pos(), analyzerName) {
		return
	}

	c.pass.Reportf(ident.Pos(), format, args...)
}

// receiverArgs is 1 when fun is a method expression, (*os.Root).WriteFile, whose
// call passes the receiver as its first argument and so moves every other one
// along by one; 0 otherwise.
func (c *checker) receiverArgs(fun ast.Expr) int {
	sel, ok := ast.Unparen(fun).(*ast.SelectorExpr)
	if !ok {
		return 0
	}

	if s, ok := c.pass.TypesInfo.Selections[sel]; ok && s.Kind() == types.MethodExpr {
		return 1
	}

	return 0
}

// writer reports whether ident uses os.WriteFile or os.OpenFile, or os.Root's
// methods of those names, and where its mode sits among the arguments.
//
// Uses, so a declaration of a local function of the same name is not one.
func (c *checker) writer(ident *ast.Ident) (int, bool) {
	fn, ok := c.pass.TypesInfo.Uses[ident].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "os" {
		return 0, false
	}

	at, ok := writers[fn.Name()]

	return at, ok
}

// hasGoto reports whether body has a goto of its own: walkBody follows the lock
// by position, and a jump can skip the Lock. Not in a closure, whose labels a
// jump cannot leave, and which walkBody judges as its own function.
func (c *checker) hasGoto(body *ast.BlockStmt) bool {
	found := false

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BranchStmt:
			if n.Tok == token.GOTO {
				found = true
			}
		}

		return !found
	})

	return found
}

// mentionsForkLock reports whether syscall.ForkLock appears anywhere under n.
func (c *checker) mentionsForkLock(n ast.Node) bool {
	found := false

	ast.Inspect(n, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && c.isForkLock(ident) {
			found = true
		}

		return !found
	})

	return found
}

// isDeferredUnlock reports whether stmt is exactly `defer syscall.ForkLock.Unlock()`.
func (c *checker) isDeferredUnlock(stmt ast.Stmt) bool {
	d, ok := stmt.(*ast.DeferStmt)

	return ok && c.isForkLockCall(d.Call, "Unlock")
}

// reportUnplainLockUse reports every mention of syscall.ForkLock in file that is
// not one of the plain statements: a top-level Lock of a function's body with no
// goto, and one top-level Unlock or deferred Unlock after it.
//
// AT THE MENTION, WHEREVER IT IS. An alias of the lock taken in one function and
// used in another, `unlock := syscall.ForkLock.Unlock` or `var l sync.Locker =
// &syscall.ForkLock` captured by a closure that locks plainly and then unlocks
// through it, leaves the closure's own mentions plain, and so does one taken at
// package level. Reporting the alias where it is taken closes every such shape at
// once, and costs nothing: every lock in billet's tests takes the plain shape.
func (c *checker) reportUnplainLockUse(file *ast.File) {
	plain := map[*ast.Ident]bool{}

	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt

		switch n := n.(type) {
		case *ast.FuncDecl:
			body = n.Body
		case *ast.FuncLit:
			body = n.Body
		}

		if body == nil {
			return true
		}

		// AN UNLOCK IS PLAIN ONLY AS THE ONE RELEASE OF ITS OWN FUNCTION'S LOCK.
		// One in a function that took no lock releases its caller's: `release :=
		// func() { syscall.ForkLock.Unlock() }`, defined before the Lock and called
		// after it, would otherwise end a hold walkBody cannot see end. A second
		// release of one Lock, a deferred Unlock and a plain one, releases whoever
		// holds the lock by then; and a Lock taken twice deadlocks. In a function
		// with a goto of its own a jump can skip the Lock, so none of its lock
		// statements is plain.
		if c.hasGoto(body) {
			return true
		}

		locked, released := false, false

		for _, stmt := range body.List {
			var call *ast.CallExpr

			switch s := stmt.(type) {
			case *ast.ExprStmt:
				if x, ok := s.X.(*ast.CallExpr); ok {
					switch {
					case !locked && c.isForkLockCall(x, "Lock"):
						call, locked, released = x, true, false
					case locked && !released && c.isForkLockCall(x, "Unlock"):
						call, locked = x, false
					}
				}
			case *ast.DeferStmt:
				if locked && !released && c.isForkLockCall(s.Call, "Unlock") {
					call, released = s.Call, true
				}
			}

			if call != nil {
				plain[calleeIdent(ast.Unparen(call.Fun).(*ast.SelectorExpr).X)] = true
			}
		}

		return true
	})

	ast.Inspect(file, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok || plain[ident] || !c.isForkLock(ident) {
			return true
		}

		c.report(ident,
			"syscall.ForkLock used other than as a top-level syscall.ForkLock.Lock(), "+
				"syscall.ForkLock.Unlock() or defer syscall.ForkLock.Unlock() statement: "+
				"forksafe cannot follow the lock through it, so no write it guards can be "+
				"shown to be under it. Take the lock in that plain shape, as "+
				"forkSafeWriteFile does, or write `//billet:ignore %s // <why>`",
			analyzerName)

		return true
	})
}

// isForkLockStmt reports whether stmt is exactly `syscall.ForkLock.<method>()`.
func (c *checker) isForkLockStmt(stmt ast.Stmt, method string) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}

	call, ok := expr.X.(*ast.CallExpr)

	return ok && c.isForkLockCall(call, method)
}

// isForkLockCall reports whether call is exactly `syscall.ForkLock.<method>()`.
func (c *checker) isForkLockCall(call *ast.CallExpr, method string) bool {
	if len(call.Args) != 0 {
		return false
	}

	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}

	ident := calleeIdent(sel.X)

	return ident != nil && c.isForkLock(ident)
}

// isForkLock reports whether ident uses the variable syscall.ForkLock.
func (c *checker) isForkLock(ident *ast.Ident) bool {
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

// constantValue is an argument's value when the type checker knows it.
func constantValue(tv types.TypeAndValue) (uint64, bool) {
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
