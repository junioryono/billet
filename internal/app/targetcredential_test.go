package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// A TARGET'S CREDENTIAL IS CHOSEN IN ONE PLACE (#1116): only TargetCredentialOf,
// the receiverless function in internal/app/tokens.go, names a broker's client, a
// target's broker tokens or the App key's token source, so the scale-set client,
// the job records, `billet check` and an application's owner proof authenticate
// as one another. A second copy of the choice is one that drifts; this walks every
// production file in internal/ and cmd/ for a reference to any of them, a call or
// not, in a function or at package level, outside that one function and their own
// declarations.
func TestATargetsCredentialIsChosenInOnePlace(t *testing.T) {
	t.Parallel()

	chooses := map[string]bool{"NewBrokerClient": true, "targetTokens": true, "NewAppKeyTokens": true}
	root := filepath.Join("..", "..")
	home := filepath.Join(root, "internal", "app", "tokens.go")
	fset := token.NewFileSet()
	var found []string

	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				fn, isFunc := decl.(*ast.FuncDecl)
				switch {
				case isFunc && fn.Recv == nil && path == home && fn.Name.Name == "TargetCredentialOf":
					continue
				case isFunc && fn.Recv == nil && chooses[fn.Name.Name]:
					// A DECLARATION OF ONE OF THEM is not a use, its body is.
					ast.Inspect(fn.Body, func(n ast.Node) bool { return inspectChoice(n, fset, chooses, &found) })

					continue
				}
				ast.Inspect(decl, func(n ast.Node) bool { return inspectChoice(n, fset, chooses, &found) })
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, f := range found {
		t.Errorf("%s; a target's credential is TargetCredentialOf's to choose", f)
	}
}

// inspectChoice records a reference to one of chooses at n, by name or as a
// package's selector.
func inspectChoice(n ast.Node, fset *token.FileSet, chooses map[string]bool, found *[]string) bool {
	switch e := n.(type) {
	case *ast.SelectorExpr:
		if chooses[e.Sel.Name] {
			*found = append(*found, fset.Position(e.Pos()).String()+" refers to "+e.Sel.Name)
		}
		// THE RECEIVER TOO, as github.NewAppKeyTokens(...).InstallationToken(ctx)
		// names one inside a selector of something else; the selected name is
		// judged above and not again as a bare identifier.
		ast.Inspect(e.X, func(n ast.Node) bool { return inspectChoice(n, fset, chooses, found) })

		return false
	case *ast.Ident:
		if chooses[e.Name] {
			*found = append(*found, fset.Position(e.Pos()).String()+" refers to "+e.Name)
		}
	}

	return true
}
