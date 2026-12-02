package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
)

// THE EDGE'S BATCHED READS ARE THE LEDGER'S BATCHED READS (#1114): each adapter's
// ByIDs hands the allocator's one-statement read to readInBatches, and calls the
// allocator for nothing else; readInBatches calls it once a batch of
// alloc.EdgeReadBatch, never once an id.
func TestTheEdgesBatchedReadsAreOneStatementABatch(t *testing.T) {
	t.Parallel()

	var widths []int
	ids := make([]string, alloc.EdgeReadBatch+2)
	got, err := readInBatches(t.Context(), ids, func(_ context.Context, batch []string) ([]string, error) {
		widths = append(widths, len(batch))

		return batch, nil
	})
	if err != nil || len(got) != len(ids) || !slices.Equal(widths, []int{alloc.EdgeReadBatch, 2}) {
		t.Errorf("258 ids were read in calls of %v (%d answered, %v); want %d and 2", widths, len(got), err,
			alloc.EdgeReadBatch)
	}

	fset := token.NewFileSet()
	for file, batched := range map[string]string{
		"edgeworkspaces.go":   "EdgeTokensByID",
		"edgeapplications.go": "ApplicationKeysByID",
	} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		// THE BATCHED READ NAMED ONCE, as readInBatches' argument, and the allocator for
		// nothing else: a direct call of it, a batch at a time or an id at a time,
		// names it a second time.
		var named, asArgument, inLoop int
		var others []string
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "ByIDs" || fn.Recv == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "readInBatches" && len(n.Args) == 3 {
						if arg, ok := n.Args[2].(*ast.SelectorExpr); ok && arg.Sel.Name == batched {
							asArgument++
						}
					}
				case *ast.SelectorExpr:
					if recv, ok := n.X.(*ast.SelectorExpr); ok && recv.Sel.Name == "a" {
						if n.Sel.Name == batched {
							named++
						} else {
							others = append(others, n.Sel.Name)
						}
					}
				}

				return true
			})
			// NEVER IN A LOOP: readInBatches called once an id is one statement an id.
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				var body *ast.BlockStmt
				switch loop := n.(type) {
				case *ast.ForStmt:
					body = loop.Body
				case *ast.RangeStmt:
					body = loop.Body
				default:
					return true
				}
				ast.Inspect(body, func(m ast.Node) bool {
					if call, ok := m.(*ast.CallExpr); ok {
						if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "readInBatches" {
							inLoop++
						}
					}

					return true
				})

				return true
			})
		}
		if named != 1 || asArgument != 1 || inLoop > 0 || len(others) > 0 {
			t.Errorf("%s's ByIDs names %s %d times, %d as readInBatches' argument, calls it in a loop %d times, "+
				"and names the allocator's %v besides; want once, as its argument, outside any loop, and nothing "+
				"else", file, batched, named, asArgument, inLoop, others)
		}
	}
}

// A BATCH PAST THE LEDGER'S BOUND IS READ IN ITS BATCHES, every answer right on
// both sides of the boundary: 257 keys, the 256th and 257th standing and the rest
// revoked, beside an id that names none.
func TestTheKeyAdapterReadsAcrossTheLedgersBatches(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	ctx := t.Context()
	app, err := a.CreateApplication(ctx, alloc.NewApplication{Name: "backend",
		Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
		By:       "operator test"})
	if err != nil {
		t.Fatal(err)
	}

	const made = alloc.EdgeReadBatch + 1
	ids := make([]string, 0, made+1)
	for i := range made {
		sum := sha256.Sum256(fmt.Appendf(nil, "bak_key-%d", i))
		k, err := a.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: app.ID,
			Hash: hex.EncodeToString(sum[:]), Prefix: "bak_abcdefgh", Scopes: []string{"browser:sessions"},
			By: "operator test"})
		if err != nil {
			t.Fatal(err)
		}
		if i < made-2 {
			if _, err := a.RevokeApplicationKey(ctx, k.ID, alloc.ApplicationKeyRevoked, "operator test"); err != nil {
				t.Fatal(err)
			}
		}
		ids = append(ids, k.ID)
	}
	ids = append(ids, strings.Repeat("0", 32))

	got, err := edgeApplications{a: a, now: time.Now}.ByIDs(ctx, ids)
	if err != nil || len(got) != made {
		t.Fatalf("257 keys and an unknown id read as %d keys, %v", len(got), err)
	}
	// EVERY KEY ONCE, the unknown id not at all.
	answered := make([]string, 0, len(got))
	for _, k := range got {
		answered = append(answered, k.ID)
	}
	slices.Sort(answered)
	asked := slices.Clone(ids[:made])
	slices.Sort(asked)
	if !slices.Equal(answered, asked) {
		t.Errorf("the keys answered are not the 257 asked for, each once")
	}
	var standing []string
	for _, k := range got {
		if k.RevokedAt.IsZero() {
			standing = append(standing, k.ID)
		}
	}
	slices.Sort(standing)
	want := []string{ids[made-2], ids[made-1]}
	slices.Sort(want)
	if !slices.Equal(standing, want) {
		t.Errorf("read the standing keys %v; want %v, the 256th in the first batch and the 257th in the second",
			standing, want)
	}
}
