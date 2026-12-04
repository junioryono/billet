package realsandbox

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
//     alone (quietCall: the test's own skips, logs and temporary directory, reads of the
//     environment, a file's status and an executable's path, a few named pure functions, a
//     configuration's normalisation, and the package's own functions that call no more), or
//     returns anything but false where it answers a bool, or whose entering call is given
//     anything but the test itself;
//   - a method, or a function value a package-level variable holds, that enters, since the
//     walk follows only named functions; and a name declared twice, of which it reads one.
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
	imports := map[string]map[string]bool{}
	fset := token.NewFileSet()

	var (
		files []*ast.File
		found []string
		// unfollowed are the methods and package-level declarations, by what a finding calls
		// them: the walk follows neither, so one that enters at all, directly or through a
		// function that does, is a finding.
		unfollowed = map[string]ast.Node{}
	)

	for _, path := range paths {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}

		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}

		files = append(files, file)

		pkgs := map[string]bool{}
		for _, imp := range file.Imports {
			pkgs[importName(imp)] = true
		}

		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				switch {
				case d.Body == nil:
				case d.Recv != nil:
					unfollowed[fset.Position(d.Pos()).String()+": the method "+d.Name.Name+" enters, which the walk "+
						"does not follow"] = d.Body

					// A METHOD OF A HOOK'S NAME is taken for no hook, and said, since a call of it reads as one.
					if slices.Contains(also, d.Name.Name) {
						found = append(found, fmt.Sprintf("%s: the method %s has a hook's name", fset.Position(d.Pos()),
							d.Name.Name))
					}
				case funcs[d.Name.Name] != nil:
					found = append(found, d.Name.Name+": is declared twice, and the walk reads one")
				default:
					funcs[d.Name.Name] = d
					imports[d.Name.Name] = pkgs
				}
			case *ast.GenDecl:
				unfollowed[fset.Position(d.Pos()).String()+": a package-level declaration enters, which the walk does "+
					"not follow"] = d
			}
		}
	}

	calls := map[string][]string{}
	for name, fn := range funcs {
		calls[name] = calledIn(fn.Body)
	}

	// A HOOK CALLED THROUGH ITS PACKAGE (egress.RealSandbox(t), from an external test file) is the
	// hook: each such spelling is a way in too, where what it selects from is one of that file's
	// imports. Through anything else (a value's method of the hook's name) it is not, and its
	// caller reaches no way in by it.
	hooks := slices.Clone(also)

	for _, file := range files {
		imported := map[string]bool{}
		for _, imp := range file.Imports {
			imported[importName(imp)] = true
		}

		for _, c := range calledIn(file) {
			if pkg, name, dotted := strings.Cut(c, "."); dotted && imported[pkg] && slices.Contains(hooks, name) &&
				!slices.Contains(also, c) {
				also = append(also, c)
			}
		}
	}

	enters := closure(calls, func(c string) bool { return c == "realsandbox.Enter" || slices.Contains(also, c) })
	for _, name := range also {
		enters[name] = true
	}

	quiet := quietFuncs(calls, enters, imports)

	for finding, node := range unfollowed {
		if slices.ContainsFunc(calledIn(node), func(c string) bool { return c == "realsandbox.Enter" || enters[c] }) {
			found = append(found, finding)
		}
	}

	// A WAY IN TAKEN AS A VALUE, not called: whatever calls it later is not seen to enter.
	for _, file := range files {
		found = append(found, enterValues(fset, file, enters, also)...)
	}

	for name, fn := range funcs {
		switch {
		case enters[name]:
			if why := badEntry(fset, fn, enters, quiet, imports[name]); why != "" {
				found = append(found, name+": "+why)
			}
		case strings.HasPrefix(name, prefix):
			found = append(found, name+": reaches no realsandbox.Enter")
		}
	}

	slices.Sort(found)

	return found, nil
}

// enterValues names each place file takes realsandbox.Enter, or a function that enters, as a
// value rather than calling it, and each import of realsandbox under another name, whose Enter
// the walk would not know. A hook also names is the designed value, and only its designed uses
// pass: its declaration, an assignment to it of a function that enters (anything else is named),
// a comparison of it with nil, and a call of it.
func enterValues(fset *token.FileSet, file *ast.File, enters map[string]bool, also []string) []string {
	var found []string

	say := func(n ast.Node, what string) {
		found = append(found, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), what))
	}

	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err == nil && path == "github.com/junioryono/billet/internal/realsandbox" && imp.Name != nil &&
			imp.Name.Name != "realsandbox" {
			say(imp, "imports realsandbox as "+imp.Name.Name+", whose Enter the walk does not know")
		}
	}

	hook := func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return slices.Contains(also, e.Name)
		case *ast.SelectorExpr:
			_, onAPackage := e.X.(*ast.Ident)

			return onAPackage && slices.Contains(also, e.Sel.Name)
		}

		return false
	}

	isNil := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)

		return ok && id.Name == "nil"
	}

	designed := map[ast.Node]bool{}

	// WHAT A HOOK IS GIVEN MUST ENTER, or a test that calls it goes on beside the node: a function
	// that enters, by its name; anything else (a tuple's share is a call's, an index's or an
	// assertion's, never a name) is named.
	given := func(target, value ast.Expr) {
		if id, ok := value.(*ast.Ident); ok && enters[id.Name] && !slices.Contains(also, id.Name) {
			designed[id] = true

			return
		}

		say(target, "assigns to a hook something not known to enter")
	}

	topLevel := map[*ast.ValueSpec]bool{}

	for _, decl := range file.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					topLevel[vs] = true
				}
			}
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			designed[n.Fun] = true
		case *ast.FuncDecl:
			designed[n.Name] = true
		case *ast.ValueSpec:
			for i, id := range n.Names {
				switch {
				case slices.Contains(also, id.Name) && topLevel[n]:
					// A HOOK'S DECLARATION, with no value or one that enters.
					designed[id] = true

					if i < len(n.Values) || len(n.Values) == 1 && len(n.Names) > 1 {
						value := n.Values[min(i, len(n.Values)-1)]
						given(id, value)
					}
				case slices.Contains(also, id.Name) || enters[id.Name]:
					// A NAME DECLARED AGAIN INSIDE A FUNCTION shadows the way in its callers mean.
					designed[id] = true

					say(id, "declares "+id.Name+" again, shadowing a way in")
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if !hook(lhs) {
					continue
				}

				designed[lhs] = true

				if len(n.Rhs) == len(n.Lhs) {
					given(lhs, n.Rhs[i])
				} else {
					given(lhs, n.Rhs[0])
				}
			}
		case *ast.BinaryExpr:
			if n.Op == token.EQL || n.Op == token.NEQ {
				if isNil(n.Y) && hook(n.X) {
					designed[n.X] = true
				}

				if isNil(n.X) && hook(n.Y) {
					designed[n.Y] = true
				}
			}
		}

		return true
	})

	var visit func(ast.Node) bool

	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			// A DESIGNED USE (a call's function, a hook's own use) passes for its selected name, and
			// what it selects from is still visited: a method of a value built from a way in.
			if designed[n] {
				ast.Inspect(n.X, visit)

				return false
			}

			if pkg, ok := n.X.(*ast.Ident); ok && pkg.Name+"."+n.Sel.Name == "realsandbox.Enter" {
				say(n, "takes realsandbox.Enter as a value, which the walk does not follow")

				return false
			}

			// A HOOK'S COPY is named by its selected name, below, as a bare one is.
			return true
		case *ast.Ident:
			if enters[n.Name] && !designed[n] {
				say(n, "takes "+n.Name+" as a value, which the walk does not follow")
			}
		}

		return true
	}

	ast.Inspect(file, visit)

	return found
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
// host alone (quietCall, read against its own file's imports) or another of these: every
// function, less each found to call anything else, to a fixed point.
func quietFuncs(calls map[string][]string, enters map[string]bool, imports map[string]map[string]bool) map[string]bool {
	quiet := map[string]bool{}

	for name := range calls {
		quiet[name] = !enters[name]
	}

	for changed := true; changed; {
		changed = false

		for name, called := range calls {
			if quiet[name] && slices.ContainsFunc(called, func(c string) bool {
				return !quietCall(c, imports[name]) && !quiet[c]
			}) {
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

	// NO JUMP: a goto could pass over the entry, and the body after it would run in the outer run.
	jumps := false

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.LabeledStmt:
			jumps = true
		case *ast.BranchStmt:
			jumps = jumps || n.Tok == token.GOTO
		}

		return !jumps
	})

	if jumps {
		return "uses a goto or a label, which could pass over its entry"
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

		if at+1 >= len(stmts) {
			return fmt.Sprintf("does not return false at once when %s is false after it enters", ok)
		}

		branch, isIf := stmts[at+1].(*ast.IfStmt)
		if !isIf || branch.Init != nil || branch.Else != nil || !returnsUnless(fn, branch.Cond, branch.Body, ok) {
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

		// A RETURN BEFORE THE ENTRY IS AN OUTER RUN'S TOO, so it says false where fn says one.
		var early *ast.ReturnStmt

		ast.Inspect(s, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}

			if ret, isReturn := n.(*ast.ReturnStmt); isReturn && early == nil && !returnsFalse(fn, ret) {
				early = ret
			}

			return early == nil
		})

		if early != nil {
			return fmt.Sprintf("returns at line %d before it enters other than false", line(early))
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

	// GIVEN THE TEST ITSELF AND NOTHING ELSE: an argument is evaluated before the entry, in the
	// outer run, beside the node.
	if len(call.Args) != 1 {
		return ""
	}

	if _, isIdent := call.Args[0].(*ast.Ident); !isIdent {
		return ""
	}

	// EVERY OPERAND A NAME: an index or a field is evaluated before the entry, in the outer run.
	if slices.ContainsFunc(assign.Lhs, func(e ast.Expr) bool { _, isIdent := e.(*ast.Ident); return !isIdent }) {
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

	return isReturn && returnsFalse(fn, ret)
}

// returnsFalse says ret calls nothing and, where fn answers values, answers false last, fn
// answering a bool last; a function answering values but no bool last never does, since its
// caller has nothing to return on. A function answering nothing returns nothing.
func returnsFalse(fn *ast.FuncDecl, ret *ast.ReturnStmt) bool {
	if slices.ContainsFunc(ret.Results, func(e ast.Expr) bool { return len(calledIn(e)) > 0 }) {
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
		// NAMED FUNCTIONS, never a package whole: a package of pure functions still has one that
		// takes a callback or reads the terminal.
		return slices.Contains([]string{"os.Getenv", "os.LookupEnv", "os.Stat", "os.Lstat", "os.Geteuid",
			"os.Getuid", "os.Getpid", "exec.LookPath", "user.Lookup", "strings.Fields", "strings.TrimSpace",
			"strings.HasPrefix", "strings.HasSuffix", "strings.Contains", "strings.Split", "strings.TrimPrefix",
			"fmt.Sprintf", "fmt.Sprint", "fmt.Errorf", "errors.Is", "errors.New", "filepath.Join", "strconv.Atoi",
			"strconv.Itoa", "netip.MustParseAddr", "netip.MustParsePrefix", "netip.ParseAddr", "netip.ParsePrefix",
			"slices.Contains", "time.Now", "time.Since", "config.DefaultHomesUser"}, c)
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
