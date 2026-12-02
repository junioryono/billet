package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE MARK IS TAKEN OUT OF THE ENVIRONMENT BEFORE ANY COMMAND RUNS (#1255): main
// builds the Env cli.Main runs every command with from cli.TakeRefusalMark, so a
// billet a command starts cannot inherit the mark and write it inside this one's
// refusal. Read from main's syntax, so a call left in a comment does not count.
func TestMainTakesTheRefusalMarkOutOfTheEnvironmentBeforeAnyCommand(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	taken := false

	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}

		if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "RefusalMark" {
			return true
		}

		call, ok := kv.Value.(*ast.CallExpr)
		if !ok {
			return true
		}

		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "TakeRefusalMark" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "cli" {
				taken = true
			}
		}

		return true
	})

	if !taken {
		t.Error("main does not build its Env's RefusalMark from cli.TakeRefusalMark()")
	}
}
