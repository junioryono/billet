package realsandbox

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Unsandboxed names, read from the source of a package's test files in dir, each real test
// that could run beside a production node, with why:
//
//   - a function whose name begins with prefix and reaches no call of Enter, through any
//     chain of the package's own functions;
//   - a function (of any name) that enters, through Enter or a function that does, other
//     than in the one shape that holds: a statement of the function's own body,
//     `x, ok := enter(t)`, followed at once by `if !ok { ...; return ... }`, so the outer
//     run, whose test the inner run has already run, returns rather than going on beside the
//     node; and with no other call that enters anywhere in it;
//   - a function that, before that statement, changes the host: it calls something that
//     runs a command, writes, makes or removes a file, or makes a system call other than a
//     read, directly or through the package's own functions.
//
// also names what enters besides Enter and the package's own functions that call it: a
// variable an external test file sets to one (a package realsandbox imports cannot import it
// in its own tests). A test of tests, so it reads files and never builds them.
func Unsandboxed(dir, prefix string, also ...string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}

	funcs := map[string]*ast.FuncDecl{}
	fset := token.NewFileSet()

	for _, path := range paths {
		src, err := os.ReadFile(path) //nolint:gosec // G304: a test file of the package under test
		if err != nil {
			return nil, err
		}

		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}

		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && fn.Recv == nil {
				funcs[fn.Name.Name] = fn
			}
		}
	}

	calls := map[string][]string{}
	for name, fn := range funcs {
		calls[name] = calledIn(fn.Body)
	}

	enters := closure(calls, func(c string) bool { return c == "realsandbox.Enter" || slices.Contains(also, c) })
	for _, name := range also {
		enters[name] = true
	}

	changes := closure(calls, changesTheHost)

	var found []string

	for name, fn := range funcs {
		switch {
		case enters[name]:
			if why := badEntry(fset, fn, enters, changes); why != "" {
				found = append(found, name+": "+why)
			}
		case strings.HasPrefix(name, prefix):
			found = append(found, name+": reaches no realsandbox.Enter")
		}
	}

	slices.Sort(found)

	return found, nil
}

// calledIn is every call's function in node, as written, closures' included.
func calledIn(node ast.Node) []string {
	var called []string

	ast.Inspect(node, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			called = append(called, callee(call.Fun))
		}

		return true
	})

	return called
}

// closure is every function of calls that calls one base says yes to, or one of these, to a
// fixed point over the package's own functions.
func closure(calls map[string][]string, base func(string) bool) map[string]bool {
	in := map[string]bool{}

	for changed := true; changed; {
		changed = false

		for name, called := range calls {
			if !in[name] && slices.ContainsFunc(called, func(c string) bool { return base(c) || in[c] }) {
				in[name], changed = true, true
			}
		}
	}

	return in
}

// badEntry is why fn, which enters, does not enter in the one shape that holds, or "".
func badEntry(fset *token.FileSet, fn *ast.FuncDecl, enters, changes map[string]bool) string {
	line := func(n ast.Node) int { return fset.Position(n.Pos()).Line }

	entering := func(n ast.Node) bool {
		found := false

		ast.Inspect(n, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if c := callee(call.Fun); c == "realsandbox.Enter" || enters[c] {
					found = true
				}
			}

			return !found
		})

		return found
	}

	stmts := fn.Body.List

	// THE FIRST STATEMENT OF ITS OWN BODY THAT ENTERS: fn enters, so one does.
	at := slices.IndexFunc(stmts, func(s ast.Stmt) bool { return entering(s) })

	// `if x, ok := enter(t); !ok { return }`, the same shape on one statement.
	if branch, isIf := stmts[at].(*ast.IfStmt); isIf && branch.Init != nil {
		if ok := enteredOK(branch.Init, enters); ok != "" && returnsUnless(&ast.IfStmt{Cond: branch.Cond,
			Body: branch.Body, Else: branch.Else}, ok) && !entering(branch.Body) && !entering(branch.Cond) {
			return afterEntry(stmts, at, entering, changes, line)
		}
	}

	ok := enteredOK(stmts[at], enters)
	if ok == "" {
		if !directCall(stmts[at]) {
			return fmt.Sprintf("enters inside a branch, a loop or a closure at line %d, not as a statement of its "+
				"own body", line(stmts[at]))
		}

		return fmt.Sprintf("enters at line %d other than as `x, ok := enter(t)`", line(stmts[at]))
	}

	if at+1 >= len(stmts) || !returnsUnless(stmts[at+1], ok) {
		return fmt.Sprintf("does not return at once when %s is false after it enters", ok)
	}

	return afterEntry(stmts, at+1, entering, changes, line)
}

// afterEntry is why a body whose entry is stmts up to at, well formed, still does not hold: a
// statement after it that enters again, or one before the entry that changes the host.
func afterEntry(stmts []ast.Stmt, at int, entering func(ast.Node) bool, changes map[string]bool,
	line func(ast.Node) int,
) string {
	for _, s := range stmts[at+1:] {
		if entering(s) {
			return fmt.Sprintf("enters again at line %d", line(s))
		}
	}

	for _, s := range stmts[:at] {
		if entering(s) {
			continue
		}

		for _, c := range calledIn(s) {
			if changesTheHost(c) || changes[c] {
				return fmt.Sprintf("changes the host before it enters: %s at line %d", c, line(s))
			}
		}
	}

	return ""
}

// enteredOK is the name the boolean of an entering statement is given, `x, ok := enter(t)`
// or `x, y, ok := enter(t)`, or "" for any other shape.
func enteredOK(s ast.Stmt, enters map[string]bool) string {
	assign, isAssign := s.(*ast.AssignStmt)
	if !isAssign || len(assign.Lhs) < 2 || len(assign.Rhs) != 1 {
		return ""
	}

	call, isCall := assign.Rhs[0].(*ast.CallExpr)
	if !isCall {
		return ""
	}

	if c := callee(call.Fun); c != "realsandbox.Enter" && !enters[c] {
		return ""
	}

	ok, isIdent := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
	if !isIdent || ok.Name == "_" {
		return ""
	}

	return ok.Name
}

// directCall says s is a call, or an assignment of one, as a statement of its own: not a
// branch, a loop or a closure holding one.
func directCall(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.ExprStmt:
		_, isCall := s.X.(*ast.CallExpr)

		return isCall
	case *ast.AssignStmt:
		return len(s.Rhs) == 1 && isCallExpr(s.Rhs[0])
	}

	return false
}

func isCallExpr(e ast.Expr) bool {
	_, isCall := e.(*ast.CallExpr)

	return isCall
}

// returnsUnless says s is `if !ok { ...; return ... }`, with no else.
func returnsUnless(s ast.Stmt, ok string) bool {
	branch, isIf := s.(*ast.IfStmt)
	if !isIf || branch.Init != nil || branch.Else != nil || len(branch.Body.List) == 0 {
		return false
	}

	not, isUnary := branch.Cond.(*ast.UnaryExpr)
	if !isUnary || not.Op != token.NOT {
		return false
	}

	if id, isIdent := not.X.(*ast.Ident); !isIdent || id.Name != ok {
		return false
	}

	_, returns := branch.Body.List[len(branch.Body.List)-1].(*ast.ReturnStmt)

	return returns
}

// changesTheHost says a call's function, as written, changes the host it runs on: runs a
// command, writes, makes, moves or removes a file or its mode, or makes a system call other
// than a read. Calls the test's own temporary directory makes are not the host's.
func changesTheHost(c string) bool {
	switch c {
	case "exec.Command", "exec.CommandContext", "os.WriteFile", "os.Mkdir", "os.MkdirAll", "os.MkdirTemp",
		"os.CreateTemp", "os.Create", "os.OpenFile", "os.Remove", "os.RemoveAll", "os.Rename", "os.Symlink",
		"os.Link", "os.Chmod", "os.Chown", "os.Lchown", "os.Chtimes", "os.Truncate":
		return true
	}

	pkg, name, ok := strings.Cut(c, ".")
	if !ok || (pkg != "syscall" && pkg != "unix") {
		return false
	}

	for _, read := range []string{"Stat", "Lstat", "Fstat", "Statfs", "Fstatfs", "Statx", "Get", "Uname", "Access",
		"Faccessat", "Readlink", "Sysinfo"} {
		if strings.HasPrefix(name, read) {
			return false
		}
	}

	// A TYPE'S CONVERSION is written as a call too (syscall.Signal(9)), and is no system call.
	switch name {
	case "Signal", "WaitStatus", "Errno":
		return false
	}

	return name != "" && name[0] >= 'A' && name[0] <= 'Z'

}

// callee is a call's function as written: a name, or a package's name and a name.
func callee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok {
			return pkg.Name + "." + f.Sel.Name
		}
	case *ast.IndexExpr:
		return callee(f.X)
	}

	return ""
}
