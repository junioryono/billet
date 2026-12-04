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
//     `x, ok := enter(t)`, followed at once by `if !ok { return ... }` (or the two on one
//     `if` statement), the branch one return of no call whose last value, where the function
//     answers one, is false, so the outer run, whose test the inner run has already run,
//     returns rather than going on beside the node; and with no other call that enters
//     anywhere in it;
//   - a function that, before that statement, calls anything not known to leave the host
//     alone: only the test's own skips, logs and temporary directory, reads of the
//     environment, a file's status and an executable's path, pure packages' functions, a
//     configuration's normalisation, and the package's own functions that call no more.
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
	pkgs := map[string]bool{}
	fset := token.NewFileSet()

	for _, path := range paths {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}

		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}

		for _, imp := range file.Imports {
			pkgs[importName(imp)] = true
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

	quiet := quietFuncs(calls, enters, pkgs)

	var found []string

	for name, fn := range funcs {
		switch {
		case enters[name]:
			if why := badEntry(fset, fn, enters, quiet, pkgs); why != "" {
				found = append(found, name+": "+why)
			}
		case strings.HasPrefix(name, prefix):
			found = append(found, name+": reaches no realsandbox.Enter")
		}
	}

	slices.Sort(found)

	return found, nil
}

// importName is the name a file calls an import by.
func importName(imp *ast.ImportSpec) string {
	if imp.Name != nil {
		return imp.Name.Name
	}

	path := strings.Trim(imp.Path.Value, `"`)

	return path[strings.LastIndex(path, "/")+1:]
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

// quietFuncs is every function of calls that enters nothing and calls only what leaves the
// host alone (quietCall) or another of these: every function, less each found to call
// anything else, to a fixed point.
func quietFuncs(calls map[string][]string, enters, pkgs map[string]bool) map[string]bool {
	quiet := map[string]bool{}

	for name := range calls {
		quiet[name] = !enters[name]
	}

	for changed := true; changed; {
		changed = false

		for name, called := range calls {
			if quiet[name] && slices.ContainsFunc(called, func(c string) bool { return !quietCall(c, pkgs) && !quiet[c] }) {
				quiet[name], changed = false, true
			}
		}
	}

	return quiet
}

// badEntry is why fn, which enters, does not enter in the one shape that holds, or "".
func badEntry(fset *token.FileSet, fn *ast.FuncDecl, enters, quiet, pkgs map[string]bool) string {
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

	// THE FIRST STATEMENT OF ITS OWN BODY THAT ENTERS; none where fn is only named like a way in.
	at := slices.IndexFunc(stmts, func(s ast.Stmt) bool { return entering(s) })
	if at < 0 {
		return "is named as a way in, and enters in no statement of its own body"
	}

	var next int

	// `if x, ok := enter(t); !ok { return }`, the same shape on one statement.
	if branch, isIf := stmts[at].(*ast.IfStmt); isIf && branch.Init != nil && enteredOK(branch.Init, enters) != "" {
		ok := enteredOK(branch.Init, enters)
		if branch.Else != nil || !returnsUnless(fn, branch.Cond, branch.Body, ok) {
			return fmt.Sprintf("does not return false at once when %s is false after it enters, at line %d", ok,
				line(stmts[at]))
		}

		next = at
	} else {
		ok := enteredOK(stmts[at], enters)
		if ok == "" {
			if !directCall(stmts[at]) {
				return fmt.Sprintf("enters inside a branch, a loop or a closure at line %d, not as a statement of "+
					"its own body", line(stmts[at]))
			}

			return fmt.Sprintf("enters at line %d other than as `x, ok := enter(t)`", line(stmts[at]))
		}

		branch, isIf := stmts[at+1].(*ast.IfStmt)
		if at+1 >= len(stmts) || !isIf || branch.Init != nil || branch.Else != nil ||
			!returnsUnless(fn, branch.Cond, branch.Body, ok) {
			return fmt.Sprintf("does not return false at once when %s is false after it enters", ok)
		}

		next = at + 1
	}

	for _, s := range stmts[next+1:] {
		if entering(s) {
			return fmt.Sprintf("enters again at line %d", line(s))
		}
	}

	for _, s := range stmts[:at] {
		for _, c := range calledIn(s) {
			if !quietCall(c, pkgs) && !quiet[c] {
				return fmt.Sprintf("calls %s at line %d before it enters, which is not known to leave the host alone",
					displayed(c), line(s))
			}
		}
	}

	return ""
}

// displayed is a call's function as a finding names it.
func displayed(c string) string {
	if c == "" {
		return "a function value"
	}

	return c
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

// returnsUnless says cond is `!ok` and body is one return of no call, whose last value is
// false where fn answers a bool last; a function answering values but no bool last refuses,
// since its caller has nothing to return on.
func returnsUnless(fn *ast.FuncDecl, cond ast.Expr, body *ast.BlockStmt, ok string) bool {
	not, isUnary := cond.(*ast.UnaryExpr)
	if !isUnary || not.Op != token.NOT {
		return false
	}

	if id, isIdent := not.X.(*ast.Ident); !isIdent || id.Name != ok {
		return false
	}

	if len(body.List) != 1 {
		return false
	}

	ret, isReturn := body.List[0].(*ast.ReturnStmt)
	if !isReturn || slices.ContainsFunc(ret.Results, func(e ast.Expr) bool { return len(calledIn(e)) > 0 }) {
		return false
	}

	results := fn.Type.Results
	if results == nil || len(results.List) == 0 {
		return len(ret.Results) == 0
	}

	last, isIdent := results.List[len(results.List)-1].Type.(*ast.Ident)
	if !isIdent || last.Name != "bool" || len(ret.Results) == 0 {
		return false
	}

	value, isIdent := ret.Results[len(ret.Results)-1].(*ast.Ident)

	return isIdent && value.Name == "false"
}

// quietCall says a call's function, as written, is known to leave the host alone: the test's
// own skips, logs and temporary directory, reads of the environment, a file's status and an
// executable's path, pure packages' functions, a builtin, or a configuration's normalisation.
// pkgs are the names the package's files import by, which tell a package's function from a
// method.
func quietCall(c string, pkgs map[string]bool) bool {
	pkg, name, dotted := strings.Cut(c, ".")

	switch {
	case !dotted:
		return slices.Contains([]string{"len", "cap", "append", "make", "new", "copy", "min", "max", "string", "int",
			"int64", "uint64", "byte", "rune", "bool", "float64"}, c)
	case pkgs[pkg]:
		return slices.Contains([]string{"strings", "fmt", "strconv", "filepath", "path", "errors", "slices", "maps",
			"netip", "regexp", "bytes", "sort", "unicode", "math", "config"}, pkg) ||
			slices.Contains([]string{"os.Getenv", "os.LookupEnv", "os.Stat", "os.Lstat", "os.Geteuid", "os.Getuid",
				"os.Getpid", "exec.LookPath", "user.Lookup"}, c)
	case pkg == "t" || pkg == "tb":
		return slices.Contains([]string{"Helper", "Skip", "Skipf", "SkipNow", "Log", "Logf", "Fatal", "Fatalf",
			"Error", "Errorf", "Name", "TempDir", "Context", "Setenv", "Deadline", "Failed", "Skipped"}, name)
	}

	// A METHOD OF A VALUE: only a configuration's normalisation is known to touch nothing.
	return name == "Normalize"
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
