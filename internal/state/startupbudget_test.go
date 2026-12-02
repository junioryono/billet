package state

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/importcheck"
)

// A STRETCHED BUDGET IS THE OPEN'S BUDGET. With startupTimeout too short for any
// open, an open of an empty directory fails on its own deadline, and the same
// open given WithStartupBudget migrates the ledger. Not parallel: it shortens
// the package's startupTimeout, which parallel tests read.
func TestAStartupBudgetReplacesTheStartupTimeout(t *testing.T) {
	saved := startupTimeout
	startupTimeout = time.Nanosecond

	t.Cleanup(func() { startupTimeout = saved })

	if db, err := Open(t.Context(), t.TempDir()); err == nil {
		_ = db.Close()

		t.Fatal("an open under a one-nanosecond startup budget succeeded, so this test stages nothing")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the open under a one-nanosecond startup budget = %v, want its deadline", err)
	}

	db, err := Open(t.Context(), t.TempDir(), WithStartupBudget(10*time.Minute))
	if err != nil {
		t.Fatalf("an open given a ten-minute startup budget was held to startupTimeout: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if db.budget() != 10*time.Minute {
		t.Errorf("the handle keeps a startup budget of %s, want the ten minutes it was opened with "+
			"(a migration at promotion takes it, and its timeout names it)", db.budget())
	}
}

const (
	// budgetDeclaration is the file that declares WithStartupBudget, whose
	// declared name is the one mention of it that is not a use.
	budgetDeclaration = "internal/state/state.go"
	// budgetCaller is the one file allowed to use it, and WithSchemaThrough.
	budgetCaller = "internal/state/ledgertest/ledgertest.go"
)

// ONLY THE TEST LEDGER STRETCHES THE BUDGET. WithStartupBudget lengthens a guard
// against a sick disk, so a billet process passing it would open a production
// ledger that waits on that disk for as long as it says. Its one use is
// ledgertest's template build, as an argument to state.Open; the walk is
// importcheck's, over every non-test file that imports this package, and this
// package's own non-test files.
func TestOnlyTheTestLedgerStretchesTheStartupBudget(t *testing.T) {
	t.Parallel()

	sources := guardedSources(t)

	uses, inOpen := startupBudgetUses(t, sources)

	if len(uses) != 1 || !strings.HasPrefix(uses[0], budgetCaller+":") {
		t.Errorf("WithStartupBudget is named at %v; its one use is %s's template build", uses, budgetCaller)
	}

	if writes := startupBudgetWrites(t, sources); len(writes) != 0 {
		t.Errorf("the startup budget is set at %v, outside WithStartupBudget and openDir's handle", writes)
	}

	if !inOpen {
		t.Errorf("%s does not pass WithStartupBudget to state.Open, so the template is migrated under "+
			"the production budget", budgetCaller)
	}
}

// ONLY THE TEST LEDGER MIGRATES SHORT OF THE SCHEMA (#1130). WithSchemaThrough
// leaves a ledger behind the binary that opened it, so a billet process passing
// it would serve a schema its own queries do not fit. Its uses are ledgertest's,
// by the same walk as the budget's, and nothing else sets the field it carries.
func TestOnlyTheTestLedgerMigratesShortOfTheSchema(t *testing.T) {
	t.Parallel()

	sources := guardedSources(t)

	uses := namedUses(t, sources, throughField.option)
	if len(uses) == 0 {
		t.Fatalf("WithSchemaThrough is named nowhere, so the walk proves nothing about its callers")
	}

	for _, use := range uses {
		if !strings.HasPrefix(use, budgetCaller+":") {
			t.Errorf("WithSchemaThrough is named at %s; only %s may pass it", use, budgetCaller)
		}
	}

	// AND THE BOUND LIVES NO LONGER THAN THE OPEN: migrate's production calls are
	// exactly openDir's, with its own mode, and the promotion's, with an empty
	// one, so a mode kept from the open cannot bound a promotion.
	if calls := migrateCalls(t, sources); !slices.Equal(calls, wantMigrateCalls) {
		t.Errorf("migrate is called as %v, want exactly %v", calls, wantMigrateCalls)
	}

	if writes := fieldWrites(t, sources, throughField); len(writes) != 0 {
		t.Errorf("the schema bound is set at %v, outside WithSchemaThrough", writes)
	}
}

// AND THE WALK SEES THE NEW FIELD'S WRITES as it sees the budget's: the
// option's own body passes, and a write anywhere else is seen, a handle
// literal in openDir included, since the bound is the open's migration's
// argument and never a handle's.
func TestTheSchemaThroughScanSeesTheFieldSetDirectly(t *testing.T) {
	t.Parallel()

	permitted := []byte(`package state

func WithSchemaThrough(version int) OpenOption {
	return func(m *openMode) { m.schemaThrough = version }
}

func openDir() { moved, err := db.migrate(startupCtx, mode) }
`)

	if writes := fieldWrites(t, map[string][]byte{budgetDeclaration: permitted}, throughField); len(writes) != 0 {
		t.Errorf("the permitted writes scan as %v", writes)
	}

	// A LIST AS WIDE AS THE MODE IS NOT THE MODE: a []string naming its own type
	// is judged by that type, not by its length.
	list := []byte("package state\n\ntype openMode struct {\n\tadmin bool\n\tschemaThrough int\n}\n\n" +
		"var names = []string{\"a\", \"b\"}\n")
	if writes := fieldWrites(t, map[string][]byte{"internal/state/other.go": list}, throughField); len(writes) != 0 {
		t.Errorf("a []string as wide as openMode scans as a write at %v", writes)
	}

	for name, src := range map[string]string{
		"an assignment":               "package state\n\nfunc promote(db *DB) { db.schemaThrough = 3 }\n",
		"a mode literal":              "package state\n\nfunc open() { _ = openMode{schemaThrough: 3} }\n",
		"a handle literal in openDir": "package state\n\nfunc openDir() { _ = &DB{schemaThrough: 3} }\n",
		"the budget's method":         "package state\n\nfunc openDir() { _ = &DB{schemaThrough: mode.budget()} }\n",
		"an increment":                "package state\n\nfunc grow(db *DB) { db.schemaThrough++ }\n",
		"another field of the mode":   "package state\n\nfunc openDir() { _ = &DB{schemaThrough: mode.startupBudget} }\n",
		"the field's address":         "package state\n\nfunc open(m *openMode) { p := &m.schemaThrough; *p = 3 }\n",
		"a parenthesised increment":   "package state\n\nfunc grow(m *openMode) { (m.schemaThrough)++ }\n",
		"a parenthesised address":     "package state\n\nfunc open(m *openMode) { p := &(m.schemaThrough); *p = 3 }\n",
		"a range target":              "package state\n\nfunc open(m *openMode) { for _, m.schemaThrough = range []int{3} {} }\n",
		"an unkeyed mode literal":     "package state\n\nfunc open(m *openMode) { *m = openMode{false, 3} }\n",
		"an unkeyed handle literal":   "package state\n\nfunc open() { _ = &DB{nil, 3} }\n",
		"an alias of the mode":        "package state\n\ntype mode2 = openMode\n",
		"a package-level option": "package state\n\n" +
			"var Behind OpenOption = func(m *openMode) { m.schemaThrough = 3 }\n",
		"an element of a slice literal": "package state\n\ntype openMode struct {\n\tadmin bool\n\tschemaThrough int\n}\n\n" +
			"func open(m *openMode) { *m = []openMode{{false, 3}}[0] }\n",
		"a converted shadow struct": "package state\n\ntype shadow struct {\n\tadmin bool\n\tschemaThrough int\n}\n\n" +
			"func open(m *openMode) { *m = openMode(shadow{false, 3}) }\n",
		"a converted anonymous struct": "package state\n\n" +
			"func open(m *openMode) { *m = openMode(struct {\n\tadmin bool\n\tschemaThrough int\n}{false, 3}) }\n",
		"a handle literal from the mode":    "package state\n\nfunc openDir() { _ = &DB{schemaThrough: mode.schemaThrough} }\n",
		"a parenthesised alias of the mode": "package state\n\ntype alternate = (openMode)\n",
		"a literal of a parenthesised alias": "package state\n\ntype openMode struct {\n\tadmin bool\n\tschemaThrough int\n}\n\n" +
			"func open(m *openMode) { *m = alternate{false, 3} }\n",
		"a literal of a type parameter": "package state\n\ntype openMode struct {\n\tadmin bool\n\tschemaThrough int\n}\n\n" +
			"func open[T openMode](m *T) { *m = T{false, 3} }\n",
		"the option's assignment, elsewhere": "package state\n\n" +
			"func WithStartupBudget(d time.Duration) OpenOption { return func(m *openMode) { m.schemaThrough = 3 } }\n",
	} {
		if writes := fieldWrites(t, map[string][]byte{"internal/state/other.go": []byte(src)}, throughField); len(writes) == 0 {
			t.Errorf("%s of the schema bound was not seen", name)
		}
	}

	uses := namedUses(t, map[string][]byte{
		budgetDeclaration:         []byte("package state\n\nfunc WithSchemaThrough(version int) OpenOption { return nil }\n"),
		"internal/elsewhere/x.go": []byte("package elsewhere\n\nvar behind = state.WithSchemaThrough\n"),
	}, throughField.option)
	if len(uses) != 1 || !strings.HasPrefix(uses[0], "internal/elsewhere/x.go:") {
		t.Errorf("a method value elsewhere scans as %v, want that one use and not the declaration", uses)
	}

	// A //line DIRECTIVE NAMES NO FILE BUT ITS OWN: a use elsewhere that claims to
	// be ledgertest's is placed where it is. The directive's name is relative to
	// its file's directory, as Go resolves it, and the fixture is checked to name
	// the permitted file, so the case stages what it says.
	useSrc := []byte("package elsewhere\n\n//line ../state/ledgertest/ledgertest.go:1\n" +
		"var behind = state.WithSchemaThrough\n")
	if adjusted := lineDirectiveFile(t, "internal/elsewhere/x.go", useSrc); adjusted != budgetCaller {
		t.Fatalf("the use's //line directive names %s, not %s, so the case stages nothing", adjusted, budgetCaller)
	}

	remapped := namedUses(t, map[string][]byte{"internal/elsewhere/x.go": useSrc}, throughField.option)
	if len(remapped) != 1 || !strings.HasPrefix(remapped[0], "internal/elsewhere/x.go:") {
		t.Errorf("a use under a //line directive scans as %v, want it in internal/elsewhere/x.go", remapped)
	}

	writeSrc := []byte("package state\n\n//line state.go:1\nfunc promote(m *openMode) { m.schemaThrough = 3 }\n")
	if adjusted := lineDirectiveFile(t, "internal/state/other.go", writeSrc); adjusted != budgetDeclaration {
		t.Fatalf("the write's //line directive names %s, not %s, so the case stages nothing", adjusted,
			budgetDeclaration)
	}

	remappedWrite := fieldWrites(t, map[string][]byte{"internal/state/other.go": writeSrc}, throughField)
	if len(remappedWrite) != 1 || !strings.HasPrefix(remappedWrite[0], "internal/state/other.go:") {
		t.Errorf("a write under a //line directive scans as %v, want it in internal/state/other.go", remappedWrite)
	}
}

// lineDirectiveFile is the file name the last declaration of src is placed in
// once its //line directives are honoured, as a path from the module root.
func lineDirectiveFile(t *testing.T, rel string, src []byte) string {
	t.Helper()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}

	last := file.Decls[len(file.Decls)-1]

	return filepath.ToSlash(filepath.Clean(fset.PositionFor(last.Pos(), true).Filename))
}

// wantMigrateCalls is migrate's production calls, as migrateCalls lists them.
var wantMigrateCalls = []string{"ClaimController: openMode{}", "openDir: mode"}

// migrateCalls lists every call of a method named migrate in the sources under
// internal/state, as "<enclosing function>: <its mode argument>", where the
// argument is the bare identifier it names, `openMode{}` for an empty mode
// literal, or `other` for anything else, sorted.
func migrateCalls(t *testing.T, sources map[string][]byte) []string {
	t.Helper()

	fset := token.NewFileSet()

	var calls []string

	for rel, body := range sources {
		if filepath.ToSlash(filepath.Dir(rel)) != "internal/state" {
			continue
		}

		file, err := parser.ParseFile(fset, rel, body, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		for _, decl := range file.Decls {
			within := ""
			if fd, ok := decl.(*ast.FuncDecl); ok {
				within = fd.Name.Name
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}

				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "migrate" {
					return true
				}

				arg := "other"

				if len(call.Args) == 2 {
					switch a := ast.Unparen(call.Args[1]).(type) {
					case *ast.Ident:
						arg = a.Name
					case *ast.CompositeLit:
						if id, ok := a.Type.(*ast.Ident); ok && id.Name == "openMode" && len(a.Elts) == 0 {
							arg = "openMode{}"
						}
					}
				}

				calls = append(calls, within+": "+arg)

				return true
			})
		}
	}

	slices.Sort(calls)

	return calls
}

// THE CALL SCAN TELLS A PROMOTION GIVEN A KEPT MODE FROM ONE GIVEN AN EMPTY ONE.
func TestTheMigrateCallScanSeesAKeptMode(t *testing.T) {
	t.Parallel()

	permitted := []byte(`package state

func openDir() { moved, err := db.migrate(startupCtx, mode) }

func (db *DB) ClaimController() { promoted, err := db.migrate(ctx, openMode{}) }
`)

	if calls := migrateCalls(t, map[string][]byte{budgetDeclaration: permitted}); !slices.Equal(calls,
		wantMigrateCalls) {
		t.Errorf("the permitted calls scan as %v, want %v", calls, wantMigrateCalls)
	}

	for name, src := range map[string]string{
		"a kept mode at promotion": "package state\n\nfunc openDir() { db.migrate(ctx, mode) }\n\n" +
			"func (db *DB) ClaimController() { db.migrate(ctx, db.openedWith) }\n",
		"a bounded mode at promotion": "package state\n\nfunc openDir() { db.migrate(ctx, mode) }\n\n" +
			"func (db *DB) ClaimController() { db.migrate(ctx, openMode{schemaThrough: 3}) }\n",
		"a third call": "package state\n\nfunc openDir() { db.migrate(ctx, mode) }\n\n" +
			"func (db *DB) ClaimController() { db.migrate(ctx, openMode{}) }\n\n" +
			"func elsewhere() { db.migrate(ctx, openMode{}) }\n",
	} {
		if calls := migrateCalls(t, map[string][]byte{budgetDeclaration: []byte(src)}); slices.Equal(calls,
			wantMigrateCalls) {
			t.Errorf("%s scans as the permitted calls %v", name, calls)
		}
	}
}

// guardedSources is every non-test file that imports this package, by
// importcheck's walk, and this package's own non-test files, keyed by path from
// the module root.
func guardedSources(t *testing.T) map[string][]byte {
	t.Helper()

	files := importcheck.ProductionImporters(t, "github.com/junioryono/billet/internal/state")

	own, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("list this package's files: %v", err)
	}

	for _, name := range own {
		if !strings.HasSuffix(name, "_test.go") {
			files = append(files, filepath.Join("internal", "state", name))
		}
	}

	if !slices.Contains(files, budgetCaller) || !slices.Contains(files, budgetDeclaration) {
		t.Fatalf("the walk did not find %s and %s, so it proves nothing about the callers", budgetCaller,
			budgetDeclaration)
	}

	root := importcheck.ModuleRoot(t)
	sources := make(map[string][]byte, len(files))

	for _, rel := range files {
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}

		sources[filepath.ToSlash(rel)] = body
	}

	return sources
}

// THE SCAN SEES EVERY WAY TO NAME IT: a wrapper of the same name, whose body the
// first version skipped with its declaration, and a dot import, whose bare name
// it counted only inside this package.
func TestTheStartupBudgetScanSeesAWrapperAndADotImport(t *testing.T) {
	t.Parallel()

	declaration := []byte(`package state

func WithStartupBudget(d time.Duration) OpenOption { return nil }
`)
	caller := []byte(`package ledgertest

import "github.com/junioryono/billet/internal/state"

func build() { state.Open(nil, "", state.WithStartupBudget(templateBudget)) }
`)

	for name, extra := range map[string]string{
		"a wrapper of the same name": `package elsewhere

import "github.com/junioryono/billet/internal/state"

func WithStartupBudget(d time.Duration) state.OpenOption { return state.WithStartupBudget(d) }
`,
		"a dot import": `package elsewhere

import . "github.com/junioryono/billet/internal/state"

func open() { Open(nil, "", WithStartupBudget(time.Hour)) }
`,
		"a method value": `package elsewhere

import "github.com/junioryono/billet/internal/state"

var stretch = state.WithStartupBudget
`,
	} {
		uses, _ := startupBudgetUses(t, map[string][]byte{
			budgetDeclaration:         declaration,
			budgetCaller:              caller,
			"internal/elsewhere/x.go": []byte(extra),
		})

		var elsewhere int

		for _, use := range uses {
			if strings.HasPrefix(use, "internal/elsewhere/x.go:") {
				elsewhere++
			}
		}

		if elsewhere == 0 {
			t.Errorf("%s: the scan found WithStartupBudget only at %v", name, uses)
		}
	}

	uses, inOpen := startupBudgetUses(t, map[string][]byte{budgetDeclaration: declaration, budgetCaller: caller})
	if len(uses) != 1 || !inOpen {
		t.Errorf("the permitted caller alone scans as %v (passed to Open: %v), want its one use", uses, inOpen)
	}

	// AND ONLY build PASSING templateBudget ITSELF counts as the template's open:
	// any other value, or the call outside build, leaves it on the production
	// budget.
	for name, src := range map[string]string{
		"another value": "package ledgertest\n\nimport \"github.com/junioryono/billet/internal/state\"\n\n" +
			"func build() { state.Open(nil, \"\", state.WithStartupBudget(0)) }\n",
		"another function": "package ledgertest\n\nimport \"github.com/junioryono/billet/internal/state\"\n\n" +
			"func seed() { state.Open(nil, \"\", state.WithStartupBudget(templateBudget)) }\n",
	} {
		if _, inOpen := startupBudgetUses(t, map[string][]byte{budgetCaller: []byte(src)}); inOpen {
			t.Errorf("%s: the scan counts it as the template's open", name)
		}
	}
}

// AND EVERY WAY PAST THE OPTION: the field set by assignment or in a literal,
// anywhere in the package but the option's own body and the handle openDir
// builds from the mode.
func TestTheStartupBudgetScanSeesTheFieldSetDirectly(t *testing.T) {
	t.Parallel()

	permitted := []byte(`package state

func WithStartupBudget(d time.Duration) OpenOption {
	return func(m *openMode) { m.startupBudget = d }
}

func openDir() { db := &DB{startupBudget: mode.budget()} }
`)

	if writes := startupBudgetWrites(t, map[string][]byte{budgetDeclaration: permitted}); len(writes) != 0 {
		t.Errorf("the permitted writes scan as %v", writes)
	}

	for name, src := range map[string]string{
		"an assignment":               "package state\n\nfunc promote(db *DB) { db.startupBudget = time.Hour }\n",
		"a mode literal":              "package state\n\nfunc open() { _ = openMode{startupBudget: time.Hour} }\n",
		"a handle literal in openDir": "package state\n\nfunc openDir() { _ = &DB{startupBudget: time.Hour} }\n",
		"an increment":                "package state\n\nfunc grow(db *DB) { db.startupBudget++ }\n",
		"the field's address":         "package state\n\nfunc open(m *openMode) { p := &m.startupBudget; *p = time.Hour }\n",
		"an unkeyed mode literal": "package state\n\nfunc open(m *openMode) " +
			"{ *m = openMode{false, false, false, false, false, false, \"\", time.Hour} }\n",
		"an unkeyed handle literal": "package state\n\nfunc open() { _ = &DB{nil, nil, nil, nil, time.Hour} }\n",
		"a package-level option": "package state\n\n" +
			"var Stretch OpenOption = func(m *openMode) { m.startupBudget = time.Hour }\n",
		"an alias of the mode":      "package state\n\ntype mode2 = openMode\n",
		"a parenthesised increment": "package state\n\nfunc grow(m *openMode) { (m.startupBudget)++ }\n",
		"a parenthesised address":   "package state\n\nfunc open(m *openMode) { p := &(m.startupBudget); *p = time.Hour }\n",
		"a range target": "package state\n\nfunc open(m *openMode) " +
			"{ for _, m.startupBudget = range []time.Duration{time.Hour} {} }\n",
		"an element of a slice literal": "package state\n\ntype openMode struct {\n\tadmin bool\n\tstartupBudget time.Duration\n}\n\n" +
			"func open(m *openMode) { *m = []openMode{{false, time.Hour}}[0] }\n",
	} {
		if writes := startupBudgetWrites(t, map[string][]byte{"internal/state/other.go": []byte(src)}); len(writes) == 0 {
			t.Errorf("%s of the startup budget was not seen", name)
		}
	}
}

// budgetTypes are the types that carry a startup budget.
var budgetTypes = []string{"openMode", "DB"}

// guardedField is a field one test-only option sets: the option whose body may
// assign it, and the openMode method openDir's handle literal may take it from,
// or none for a field the handle does not carry (the schema bound is an
// argument to the open's migration, never a handle's, so a promotion cannot
// inherit it).
type guardedField struct {
	field, option, modeMethod string
}

var (
	budgetField  = guardedField{field: "startupBudget", option: "WithStartupBudget", modeMethod: "budget"}
	throughField = guardedField{field: "schemaThrough", option: "WithSchemaThrough"}
)

// fromMode reports whether expr is what openDir's handle literal may set g's
// field from.
func (g guardedField) fromMode(expr ast.Expr) bool {
	return g.modeMethod != "" && isMethodCall(expr, "mode", g.modeMethod)
}

// startupBudgetWrites is fieldWrites for the startup budget.
func startupBudgetWrites(t *testing.T, sources map[string][]byte) []string {
	t.Helper()

	return fieldWrites(t, sources, budgetField)
}

// fieldWrites lists, as file:line:column, every way the sources under
// internal/state set g's field: an assignment or increment, its address taken,
// a keyed literal that names it, an unkeyed literal of a type that carries it,
// or an alias of such a type, in a function or a package-level declaration
// alike. Only g's option's own assignment and openDir's
// `<field>: mode.<modeMethod>()` are permitted. Positions are the file's own,
// never a //line directive's.
func fieldWrites(t *testing.T, sources map[string][]byte, g guardedField) []string {
	t.Helper()

	fset := token.NewFileSet()

	var writes []string

	write := func(n ast.Node) { writes = append(writes, fset.PositionFor(n.Pos(), false).String()) }

	var files []*ast.File

	for rel, body := range sources {
		if filepath.ToSlash(filepath.Dir(rel)) != "internal/state" {
			continue
		}

		file, err := parser.ParseFile(fset, rel, body, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		files = append(files, file)
	}

	// HOW MANY FIELDS EACH BUDGET TYPE HAS, from its declaration: an unkeyed
	// literal with that many elements is refused unless its type is an array,
	// slice or map, since an element of a slice literal names no type at all and
	// a local name can be an alias or a type parameter of the mode.
	widths := budgetTypeWidths(files)
	own := budgetStructs(files)

	for _, file := range files {
		for _, decl := range file.Decls {
			// The function a write is in; empty at package level.
			within := ""
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil {
				within = fd.Name.Name
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						if isField(lhs, g.field) && within != g.option {
							write(lhs)
						}
					}
				case *ast.RangeStmt:
					if node.Tok == token.ASSIGN && (isField(node.Key, g.field) || isField(node.Value, g.field)) {
						write(node)
					}
				case *ast.IncDecStmt:
					if isField(node.X, g.field) {
						write(node)
					}
				case *ast.UnaryExpr:
					if node.Op == token.AND && isField(node.X, g.field) {
						write(node)
					}
				case *ast.KeyValueExpr:
					key, ok := node.Key.(*ast.Ident)
					if ok && key.Name == g.field && (within != "openDir" || !g.fromMode(node.Value)) {
						write(node)
					}
				case *ast.CompositeLit:
					unkeyed := len(node.Elts) > 0
					for _, elt := range node.Elts {
						if _, keyed := elt.(*ast.KeyValueExpr); keyed {
							unkeyed = false
						}
					}

					if !unkeyed {
						return true
					}

					// ONLY A LITERAL PROVABLY NOT A STRUCT ESCAPES THE WIDTH RULE: an
					// array, slice or map literal, which an unrelated []string of as
					// many elements is. Any other unkeyed literal of a budget type's
					// width is refused whatever its type is spelled as, because a
					// local name can be an alias of the mode, a parenthesised one, or
					// a type parameter constrained to it.
					_, array := node.Type.(*ast.ArrayType)
					_, dict := node.Type.(*ast.MapType)

					if id, ok := node.Type.(*ast.Ident); ok && slices.Contains(budgetTypes, id.Name) {
						write(node)
					} else if !array && !dict && slices.Contains(widths, len(node.Elts)) {
						write(node)
					}
				case *ast.TypeSpec:
					if id, ok := ast.Unparen(node.Type).(*ast.Ident); ok && slices.Contains(budgetTypes, id.Name) {
						write(node)
					}
				case *ast.StructType:
					// ANOTHER STRUCT DECLARING THE FIELD, named or anonymous, is
					// how an unkeyed literal of a type the rules above cannot name
					// converts into the mode or the handle: a conversion needs the
					// field names to match.
					if !own[node] && declaresField(node, g.field) {
						write(node)
					}
				}

				return true
			})
		}
	}

	return writes
}

// isField reports whether expr is x.<name>, parenthesised or not.
func isField(expr ast.Expr, name string) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)

	return ok && sel.Sel.Name == name
}

// budgetTypeWidths is how many fields each budget type declared in files has.
func budgetTypeWidths(files []*ast.File) []int {
	var widths []int

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || !slices.Contains(budgetTypes, spec.Name.Name) {
				return true
			}

			st, ok := spec.Type.(*ast.StructType)
			if !ok {
				return true
			}

			width := 0
			for _, field := range st.Fields.List {
				width += max(len(field.Names), 1)
			}

			widths = append(widths, width)

			return true
		})
	}

	return widths
}

// budgetStructs is the struct type of each budget type's own declaration in
// files.
func budgetStructs(files []*ast.File) map[*ast.StructType]bool {
	own := map[*ast.StructType]bool{}

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || !slices.Contains(budgetTypes, spec.Name.Name) {
				return true
			}

			if st, ok := spec.Type.(*ast.StructType); ok {
				own[st] = true
			}

			return true
		})
	}

	return own
}

// declaresField reports whether st has a field named name.
func declaresField(st *ast.StructType, name string) bool {
	for _, field := range st.Fields.List {
		for _, id := range field.Names {
			if id.Name == name {
				return true
			}
		}
	}

	return false
}

// isMethodCall reports whether expr is recv.name() with no arguments.
func isMethodCall(expr ast.Expr, recv, name string) bool {
	call, ok := expr.(*ast.CallExpr)

	return ok && len(call.Args) == 0 && isSelector(call.Fun, recv, name)
}

// startupBudgetUses is namedUses for WithStartupBudget, and reports whether
// budgetCaller's build passes state.WithStartupBudget(templateBudget) to
// state.Open.
func startupBudgetUses(t *testing.T, sources map[string][]byte) ([]string, bool) {
	t.Helper()

	uses := namedUses(t, sources, budgetField.option)

	fset := token.NewFileSet()

	inOpen := false

	for rel, body := range sources {
		if rel != budgetCaller {
			continue
		}

		file, err := parser.ParseFile(fset, rel, body, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != "build" {
				continue
			}

			ast.Inspect(fd.Body, func(n ast.Node) bool {
				open, ok := n.(*ast.CallExpr)
				if !ok || !isSelector(open.Fun, "state", "Open") {
					return true
				}

				for _, arg := range open.Args {
					call, ok := arg.(*ast.CallExpr)
					if !ok || !isSelector(call.Fun, "state", "WithStartupBudget") || len(call.Args) != 1 {
						continue
					}

					if budget, ok := call.Args[0].(*ast.Ident); ok && budget.Name == "templateBudget" {
						inOpen = true
					}
				}

				return true
			})
		}
	}

	return uses, inOpen
}

// namedUses lists every place the sources name option, as file:line:column,
// except its declared name in budgetDeclaration. Every identifier counts, so a
// selector, a bare name under a dot import, a method value and a same-named
// wrapper are each a use. Positions are the file's own, never a //line
// directive's, so a use cannot claim to be in the permitted file.
func namedUses(t *testing.T, sources map[string][]byte, option string) []string {
	t.Helper()

	fset := token.NewFileSet()

	var uses []string

	for rel, body := range sources {
		file, err := parser.ParseFile(fset, rel, body, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		var declared *ast.Ident

		if rel == budgetDeclaration {
			for _, decl := range file.Decls {
				if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == option {
					declared = fd.Name
				}
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == option && id != declared {
				uses = append(uses, fset.PositionFor(id.Pos(), false).String())
			}

			return true
		})
	}

	slices.Sort(uses)

	return uses
}

func isSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}

	id, ok := sel.X.(*ast.Ident)

	return ok && id.Name == pkg
}
