package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE NODE'S REGISTRATION CARRIES NodeArchitectures: Node.Run hands its loop
// `Architectures: NodeArchitectures(<cfg>, runtime.GOARCH)`. A node that left it
// out would register no architecture, and every tier naming one (each tier
// `billet init` writes) would place nowhere, while the e2e harness, which builds
// its own loop, went on passing. Asserted on the source for the reason
// TestNodeRunHandsTheLoopTheRecordWriter is: a running loop needs a control plane
// this package's tests do not stand up.
func TestNodeRunRegistersItsArchitectures(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var run *ast.FuncDecl

	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Run" && fd.Recv != nil {
			run = fd
		}
	}

	if run == nil {
		t.Fatal("node.go has no Node.Run")
	}

	found := false

	ast.Inspect(run.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "RunNodeLoop" || len(call.Args) == 0 {
			return true
		}

		found = true

		opts, ok := call.Args[len(call.Args)-1].(*ast.CompositeLit)
		if !ok {
			t.Error("RunNodeLoop's options are not a literal this test can read")

			return false
		}

		for _, el := range opts.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}

			if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Architectures" {
				continue
			}

			if value, ok := kv.Value.(*ast.CallExpr); ok && isGOARCHCall(value, "NodeArchitectures") {
				return false
			}

			t.Error("RunNodeLoop's Architectures is not NodeArchitectures(cfg, runtime.GOARCH)")

			return false
		}

		t.Error("RunNodeLoop is handed no Architectures, so the node registers none and a tier naming one never places")

		return false
	})

	if !found {
		t.Fatal("Node.Run never calls RunNodeLoop")
	}
}

// isGOARCHCall says call is `<name>(<anything>, runtime.GOARCH)`.
func isGOARCHCall(call *ast.CallExpr, name string) bool {
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || fn.Name != name || len(call.Args) != 2 {
		return false
	}

	sel, ok := call.Args[1].(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "GOARCH" {
		return false
	}

	pkg, ok := sel.X.(*ast.Ident)

	return ok && pkg.Name == "runtime"
}
