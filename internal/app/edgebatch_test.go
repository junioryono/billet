package app

import (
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

// THE EDGE'S BATCHED READS ARE THE LEDGER'S BATCHED READS (#1114): the token and
// key adapters' ByIDs call the allocator's one-statement reads, never its
// one-row reads in a loop, which would answer alike and cost a statement a row.
func TestTheEdgesBatchedReadsAreOneStatementABatch(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	for file, want := range map[string]struct{ batch, single string }{
		"edgeworkspaces.go":   {"EdgeTokensByID", "EdgeToken"},
		"edgeapplications.go": {"ApplicationKeysByID", "ApplicationKey"},
	} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		var batched, single bool
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "ByIDs" || fn.Recv == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				// A CALL ON THE ALLOCATOR, s.a.X(...), never a type named alike.
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					if recv, ok := sel.X.(*ast.SelectorExpr); ok && recv.Sel.Name == "a" {
						batched = batched || sel.Sel.Name == want.batch
						single = single || sel.Sel.Name == want.single
					}
				}

				return true
			})
		}
		if !batched || single {
			t.Errorf("%s's ByIDs calls %s %t and %s %t; want the batched read alone", file, want.batch, batched,
				want.single, single)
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
