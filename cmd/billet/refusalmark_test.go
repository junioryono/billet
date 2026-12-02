package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE MARK IS TAKEN OUT OF THE ENVIRONMENT BEFORE ANY COMMAND RUNS (#1255): main
// is two statements, the Env built with its RefusalMark from cli.TakeRefusalMark,
// and that Env handed to cli.Main unchanged, so a billet a command starts cannot
// inherit the mark and the failed command still writes it. Read from main's
// syntax, so a call left in a comment does not count.
func TestMainTakesTheRefusalMarkOutOfTheEnvironmentBeforeAnyCommand(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	var body []ast.Stmt

	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
			body = fn.Body.List
		}
	}

	if len(body) != 2 {
		t.Fatalf("main has %d statements; want the Env built and handed to cli.Main, nothing between", len(body))
	}

	if !buildsEnvWithTakenMark(body[0]) {
		t.Error("main's first statement does not build env with RefusalMark: cli.TakeRefusalMark()")
	}

	if !handsEnvToMain(body[1]) {
		t.Error("main's second statement does not hand env to cli.Main")
	}
}

// buildsEnvWithTakenMark reports whether stmt is `env := cli.Env{...}` with the
// RefusalMark taken by cli.TakeRefusalMark().
func buildsEnvWithTakenMark(stmt ast.Stmt) bool {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}

	if name, ok := assign.Lhs[0].(*ast.Ident); !ok || name.Name != "env" {
		return false
	}

	lit, ok := assign.Rhs[0].(*ast.CompositeLit)
	if !ok || !isSelector(lit.Type, "cli", "Env") {
		return false
	}

	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}

		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "RefusalMark" {
			call, ok := kv.Value.(*ast.CallExpr)

			return ok && len(call.Args) == 0 && isSelector(call.Fun, "cli", "TakeRefusalMark")
		}
	}

	return false
}

// handsEnvToMain reports whether stmt is `os.Exit(cli.Main(os.Args[1:], env, ...))`.
func handsEnvToMain(stmt ast.Stmt) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}

	exit, ok := expr.X.(*ast.CallExpr)
	if !ok || !isSelector(exit.Fun, "os", "Exit") || len(exit.Args) != 1 {
		return false
	}

	run, ok := exit.Args[0].(*ast.CallExpr)
	if !ok || !isSelector(run.Fun, "cli", "Main") || len(run.Args) < 2 {
		return false
	}

	env, ok := run.Args[1].(*ast.Ident)

	return ok && env.Name == "env"
}

func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}

	id, ok := sel.X.(*ast.Ident)

	return ok && id.Name == pkg
}
