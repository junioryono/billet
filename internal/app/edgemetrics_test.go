package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/junioryono/billet/internal/metrics"
)

// THE EDGE'S BREACHES REACH ITS METRICS (ADR-045): EdgeMetrics' attach gives the
// control plane an observer, ServeEdge hands the plane's to serveEdge, and serveEdge
// puts it on the edge's preview options, so a breach the edge counts is the
// endpoint's. The second and third are read from the source, where a unit test
// cannot see the edge's options.
func TestTheEdgesBreachesReachItsMetrics(t *testing.T) {
	t.Parallel()

	reg, err := metrics.New("server")
	if err != nil {
		t.Fatal(err)
	}
	cp := &ControlPlane{}
	if err := cp.EdgeMetrics().attach(reg); err != nil {
		t.Fatal(err)
	}
	if cp.previewObserver == nil {
		t.Fatal("EdgeMetrics' attach left the control plane without an observer")
	}

	file, err := parser.ParseFile(token.NewFileSet(), "edge.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var handed, placed bool
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "serveEdge" && fn.Name.Name == "ServeEdge" {
					last, ok := n.Args[len(n.Args)-1].(*ast.SelectorExpr)
					x, xok := last.X.(*ast.Ident)
					handed = ok && xok && x.Name == "cp" && last.Sel.Name == "previewObserver"
				}
			case *ast.AssignStmt:
				if fn.Name.Name != "serveEdge" || len(n.Lhs) != 1 || len(n.Rhs) != 1 {
					return true
				}
				lhs, ok := n.Lhs[0].(*ast.SelectorExpr)
				rhs, rok := n.Rhs[0].(*ast.Ident)
				if !ok || !rok || lhs.Sel.Name != "Observer" || rhs.Name != "observer" {
					return true
				}
				previews, ok := lhs.X.(*ast.SelectorExpr)
				opts, ook := previews.X.(*ast.Ident)
				placed = placed || (ok && ook && opts.Name == "opts" && previews.Sel.Name == "Previews")
			}

			return true
		})
	}

	if !handed || !placed {
		t.Errorf("ServeEdge hands the plane's observer to serveEdge: %t; serveEdge puts it on opts.Previews: %t; "+
			"want both", handed, placed)
	}
}
