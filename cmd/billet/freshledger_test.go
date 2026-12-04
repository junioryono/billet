package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// NO TEST HERE HANDS A LEDGER AN EMPTY DIRECTORY (#1440). An open of an empty
// directory applies every migration, more than a hundred and growing, inside the
// production startup budget, and under the race gate's instrumentation on a
// loaded runner that alone missed thirty seconds and failed the release cut. A
// test seeds its ledger from ledgertest's migrated template (ledgertest.Dir,
// ledgertest.Seed), or ledgertest.DirOneBehind for a test of what an open
// migrated. This walk refuses a t.TempDir() (or a path joined under one),
// directly or through a variable given one in the same function and not seeded
// there, handed to state.Open or state.OpenAdmin, to writeCAConfig or
// writeAdminConfig as the server's state directory, or as a server's
// IdentityDir; and it fails if it saw none of those calls at all, so a renamed
// helper cannot leave it checking nothing.
//
// WHAT IT DOES NOT SEE: it reads a function whole, closures included, so a seed
// in one subtest exempts a same-named directory in another; a state directory a
// helper writes into YAML (writeTargetConfig's, whose tests ask
// requireMigratedLedger instead); and the acceptance workspaces, which take
// their ledger from acceptanceInputs' seedLedger. A test about migrating from
// empty would need an exemption here; there is none in this package.
func TestNoTestHandsALedgerAnEmptyDirectory(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list this package's tests: %v (%d files)", err, len(files))
	}

	fset := token.NewFileSet()

	var (
		found []string
		calls = map[string]int{}
	)

	for _, name := range files {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			found = append(found, emptyLedgerDirs(fset, fn.Body)...)

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && ledgerCallees[callee(call.Fun)] {
					calls[callee(call.Fun)]++
				}

				return true
			})
		}
	}

	// A WALK THAT SAW NONE OF WHAT IT GUARDS proves nothing: a helper renamed or an import aliased.
	for _, name := range []string{"state.Open", "writeCAConfig"} {
		if calls[name] == 0 {
			t.Errorf("the walk saw no call of %s in this package's tests, so it checks nothing there", name)
		}
	}

	if len(found) != 0 {
		t.Errorf("a ledger is handed an empty directory, so its open migrates every step inside the "+
			"production startup budget; seed it with ledgertest.Dir or ledgertest.Seed:\n%s",
			strings.Join(found, "\n"))
	}
}

// emptyLedgerDirs names, by position, each place body hands a ledger a fresh t.TempDir().
func emptyLedgerDirs(fset *token.FileSet, body *ast.BlockStmt) []string {
	fresh, seeded := map[string]bool{}, map[string]bool{}

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && isTempDir(n.Rhs[i]) {
						fresh[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, id := range n.Names {
					if isTempDir(n.Values[i]) {
						fresh[id.Name] = true
					}
				}
			}
		case *ast.CallExpr:
			// A DIRECTORY THE FUNCTION SEEDS holds a migrated ledger, wherever it was made.
			if c := callee(n.Fun); (c == "ledgertest.Seed" || c == "ledgertest.SeedOneBehind") && len(n.Args) >= 2 {
				if id, ok := n.Args[1].(*ast.Ident); ok {
					seeded[id.Name] = true
				}
			}
		}

		return true
	})

	for name := range seeded {
		delete(fresh, name)
	}

	empty := func(e ast.Expr) bool {
		if isTempDir(e) {
			return true
		}

		id, ok := e.(*ast.Ident)

		return ok && fresh[id.Name]
	}

	var found []string

	say := func(pos token.Pos, what string) {
		found = append(found, fset.Position(pos).String()+": "+what)
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if c := callee(n.Fun); ledgerCallees[c] && len(n.Args) >= 2 && empty(n.Args[1]) {
				say(n.Pos(), c+" of an empty directory")
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "IdentityDir" && i < len(n.Rhs) &&
					empty(n.Rhs[i]) {
					say(n.Pos(), "a server's IdentityDir set to an empty directory")
				}
			}
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok && key.Name == "IdentityDir" && empty(n.Value) {
				say(n.Pos(), "a server's IdentityDir set to an empty directory")
			}
		}

		return true
	})

	return found
}

// ledgerCallees are the calls whose second argument is a directory a ledger is opened in, by
// the code under test or by the command a config it writes is given.
var ledgerCallees = map[string]bool{
	"state.Open": true, "state.OpenAdmin": true, "writeCAConfig": true, "writeAdminConfig": true,
}

// isTempDir reports whether e is a call of a test's TempDir, or a path filepath.Join puts under one.
func isTempDir(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}

	if callee(call.Fun) == "filepath.Join" {
		return len(call.Args) > 0 && isTempDir(call.Args[0])
	}

	sel, ok := call.Fun.(*ast.SelectorExpr)

	return ok && len(call.Args) == 0 && sel.Sel.Name == "TempDir"
}

// callee names a call's function as written: a bare name, or a package and name.
func callee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok {
			return pkg.Name + "." + f.Sel.Name
		}
	}

	return ""
}

// THE WALK SEES WHAT IT NAMES, and nothing it exempts: each case is a test body as written.
func TestTheEmptyLedgerWalkSeesWhatItNames(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]int{
		`db, _ := state.Open(ctx, t.TempDir())`:                                           1,
		`dir := t.TempDir(); db, _ := state.Open(ctx, dir)`:                               1,
		`dir := t.TempDir(); _ = writeCAConfig(t, dir)`:                                   1,
		`cfg.Server.IdentityDir = t.TempDir()`:                                            1,
		`_ = config.ServerConfig{IdentityDir: t.TempDir()}`:                               1,
		`dir := t.TempDir(); ledgertest.Seed(t, dir); db, _ := state.Open(ctx, dir)`:      0,
		`dir := t.TempDir(); ledgertest.SeedOneBehind(t, dir); _ = writeCAConfig(t, dir)`: 0,
		`db, _ := state.Open(ctx, ledgertest.Dir(t))`:                                     0,
		`cfg.Server.IdentityDir = ledgertest.DirOneBehind(t)`:                             0,
		`key := filepath.Join(t.TempDir(), "key.pem"); _ = key`:                           0,
		`db, _ := state.OpenAdmin(ctx, filepath.Join(t.TempDir(), "server"))`:             1,
		`var dir = t.TempDir(); _ = writeAdminConfig(t, dir)`:                             1,
	} {
		fset := token.NewFileSet()

		file, err := parser.ParseFile(fset, "case.go", "package main\nfunc f() {\n"+body+"\n}\n", 0)
		if err != nil {
			t.Fatalf("parse %q: %v", body, err)
		}

		fn, ok := file.Decls[0].(*ast.FuncDecl)
		if !ok {
			t.Fatalf("%q did not parse as a function", body)
		}

		if got := emptyLedgerDirs(fset, fn.Body); len(got) != want {
			t.Errorf("the walk over %q found %v, want %d", body, got, want)
		}
	}
}
