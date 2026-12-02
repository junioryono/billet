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

// A TARGET'S CREDENTIAL IS CHOSEN IN ONE PLACE (#1116): only TargetCredentialOf
// asks a broker for a target's tokens or mints them on the App key, so the
// scale-set client, the job records, `billet check` and an application's owner
// proof authenticate as one another. A second copy of the choice is one that
// drifts; this walks every production file in internal/ and cmd/ for one.
func TestATargetsCredentialIsChosenInOnePlace(t *testing.T) {
	t.Parallel()

	chooses := map[string]bool{"NewBrokerClient": true, "targetTokens": true, "NewAppKeyTokens": true}
	root := filepath.Join("..", "..")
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
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || fn.Name.Name == "TargetCredentialOf" {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					name := ""
					switch f := call.Fun.(type) {
					case *ast.Ident:
						name = f.Name
					case *ast.SelectorExpr:
						name = f.Sel.Name
					}
					if chooses[name] {
						found = append(found, fset.Position(call.Pos()).String()+" "+fn.Name.Name+" calls "+name)
					}

					return true
				})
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
