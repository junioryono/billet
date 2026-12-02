package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// forgotRows records each kind's forget, and fails sessions' when told to.
type forgotRows struct {
	mu       sync.Mutex
	asked    map[string][]time.Time
	sessions error
}

func (f *forgotRows) note(kind string, before time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.asked == nil {
		f.asked = map[string][]time.Time{}
	}
	f.asked[kind] = append(f.asked[kind], before)
}

func (f *forgotRows) ForgetEdgeSessionsBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("sessions", before)

	return 0, f.sessions
}

func (f *forgotRows) ForgetEdgeTokensBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("tokens", before)

	return 1, nil
}

func (f *forgotRows) ForgetApplicationKeysBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("keys", before)

	return 2, nil
}

// THE RETENTION FORGETS EVERY KIND THE EDGE KEEPS, EVERY HOUR, thirty days back
// (#1122): sessions, tokens and applications' keys, a failure of one never keeping
// the others from theirs.
func TestTheEdgesRowsAreForgottenEveryHour(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rows := &forgotRows{sessions: errors.New("ledger busy")}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go retainEdgeRows(ctx, rows, time.Now, slog.New(slog.DiscardHandler))

		time.Sleep(2*edgeRetentionEvery + time.Second)
		synctest.Wait()
		want := []time.Time{time.Now().Add(-edgeRetentionEvery - time.Second - edgeRowsKept),
			time.Now().Add(-time.Second - edgeRowsKept)}

		rows.mu.Lock()
		defer rows.mu.Unlock()
		for _, kind := range []string{"sessions", "tokens", "keys"} {
			got := rows.asked[kind]
			if len(got) != 2 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) {
				t.Errorf("two hours forgot the %s before %v; want %v", kind, got, want)
			}
		}
	})
}

// THE RETENTION RUNS WHETHER OR NOT AN EDGE IS SERVED (#1122): ServeEdge starts it
// before it asks whether server.edge is set, so a control plane that serves no
// edge, or one whose edge failed to start, still forgets the edge's old rows.
func TestTheEdgesRetentionRunsWithoutAnEdge(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "edge.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var retention, noEdge token.Pos
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ServeEdge" || fn.Recv == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "retainEdgeRows" && retention == token.NoPos {
					retention = n.Pos()
				}
			case *ast.IfStmt:
				if cmp, ok := n.Cond.(*ast.BinaryExpr); ok && noEdge == token.NoPos {
					if sel, ok := cmp.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Edge" {
						noEdge = n.Pos()
					}
				}
			}

			return true
		})
	}

	switch {
	case retention == token.NoPos:
		t.Error("ServeEdge does not start the retention of the edge's rows")
	case noEdge == token.NoPos:
		t.Error("ServeEdge asks no longer whether server.edge is set; teach this test where it does")
	case retention > noEdge:
		t.Errorf("ServeEdge starts the retention at %s, after it returns for a control plane with no edge at %s",
			fset.Position(retention), fset.Position(noEdge))
	}
}
