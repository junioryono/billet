package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE NODE'S REGISTRATION CARRIES NodeArchitectures: Node.Run hands its loop
// `Architectures: NodeArchitectures(cfg, runtime.GOARCH)`, cfg being n.cfg. A
// node that left it out would register no architecture, and every tier naming
// one (each tier `billet init` writes) would place nowhere, while the e2e
// harness, which builds its own loop, went on passing. Asserted on the source for
// the reason TestNodeRunHandsTheLoopTheRecordWriter is: a running loop needs a
// control plane this package's tests do not stand up.
func TestNodeRunRegistersItsArchitectures(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	run := nodeRun(t, file)

	// cfg is n.cfg: `cfg, p := n.cfg, n.provider` binds it first.
	if !bindsConfig(run) {
		t.Fatal("Node.Run no longer binds cfg to n.cfg first, so this test cannot tell which config it reports")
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

func nodeRun(t *testing.T, file *ast.File) *ast.FuncDecl {
	t.Helper()

	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "Run" || fd.Recv == nil || len(fd.Recv.List) != 1 {
			continue
		}

		recv := fd.Recv.List[0].Type
		if star, ok := recv.(*ast.StarExpr); ok {
			recv = star.X
		}

		if name, ok := recv.(*ast.Ident); ok && name.Name == "Node" {
			return fd
		}
	}

	t.Fatal("node.go has no Node.Run")

	return nil
}

// bindsConfig says Run's first statement assigns `<recv>.cfg` to cfg.
func bindsConfig(run *ast.FuncDecl) bool {
	if len(run.Body.List) == 0 || len(run.Recv.List) == 0 || len(run.Recv.List[0].Names) == 0 {
		return false
	}

	assign, ok := run.Body.List[0].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != len(assign.Rhs) {
		return false
	}

	recv := run.Recv.List[0].Names[0].Name

	for i, lhs := range assign.Lhs {
		if name, ok := lhs.(*ast.Ident); !ok || name.Name != "cfg" {
			continue
		}

		sel, ok := assign.Rhs[i].(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "cfg" {
			return false
		}

		x, ok := sel.X.(*ast.Ident)

		return ok && x.Name == recv
	}

	return false
}

// isGOARCHCall says call is `<name>(cfg, runtime.GOARCH)`.
func isGOARCHCall(call *ast.CallExpr, name string) bool {
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || fn.Name != name || len(call.Args) != 2 {
		return false
	}

	if cfg, ok := call.Args[0].(*ast.Ident); !ok || cfg.Name != "cfg" {
		return false
	}

	sel, ok := call.Args[1].(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "GOARCH" {
		return false
	}

	pkg, ok := sel.X.(*ast.Ident)

	return ok && pkg.Name == "runtime"
}
