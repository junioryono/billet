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
// migrated. This walk refuses a t.TempDir(), directly or through a variable
// assigned one in the same function, given to state.Open, to writeCAConfig as
// the server's state directory, or as a server's IdentityDir.
func TestNoTestHandsALedgerAnEmptyDirectory(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list this package's tests: %v (%d files)", err, len(files))
	}

	fset := token.NewFileSet()

	var found []string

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
	fresh := map[string]bool{}

	ast.Inspect(body, func(n ast.Node) bool {
		if assign, ok := n.(*ast.AssignStmt); ok && len(assign.Lhs) == len(assign.Rhs) {
			for i, lhs := range assign.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && isTempDir(assign.Rhs[i]) {
					fresh[id.Name] = true
				}
			}
		}

		return true
	})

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
			switch callee(n.Fun) {
			case "state.Open":
				if len(n.Args) >= 2 && empty(n.Args[1]) {
					say(n.Pos(), "state.Open of an empty directory")
				}
			case "writeCAConfig":
				if len(n.Args) >= 2 && empty(n.Args[1]) {
					say(n.Pos(), "writeCAConfig with an empty state directory")
				}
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

// isTempDir reports whether e is a call of a test's TempDir.
func isTempDir(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}

	sel, ok := call.Fun.(*ast.SelectorExpr)

	return ok && sel.Sel.Name == "TempDir"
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
