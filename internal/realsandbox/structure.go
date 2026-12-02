package realsandbox

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Unsandboxed names the functions of a package's test files whose name begins with
// prefix and that reach no function calling Enter, among the package's own, read from
// the source in dir: the real tests that would run beside a production node. A test of
// tests, so it reads files and never builds them.
func Unsandboxed(dir, prefix string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}

	calls := map[string][]string{}
	fset := token.NewFileSet()

	for _, path := range paths {
		src, err := os.ReadFile(path) //nolint:gosec // G304: a test file of the package under test
		if err != nil {
			return nil, err
		}

		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv != nil {
				continue
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					calls[fn.Name.Name] = append(calls[fn.Name.Name], callee(call.Fun))
				}

				return true
			})
		}
	}

	// WHAT ENTERS A SANDBOX, to a fixed point over the package's own functions.
	enters := map[string]bool{}

	for changed := true; changed; {
		changed = false

		for name, called := range calls {
			if enters[name] {
				continue
			}

			if slices.ContainsFunc(called, func(c string) bool { return c == "realsandbox.Enter" || enters[c] }) {
				enters[name], changed = true, true
			}
		}
	}

	var missing []string

	for name := range calls {
		if strings.HasPrefix(name, prefix) && !enters[name] {
			missing = append(missing, name)
		}
	}

	slices.Sort(missing)

	return missing, nil
}

// callee is a call's function as written: a name, or a package's name and a name.
func callee(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok {
			return pkg.Name + "." + f.Sel.Name
		}
	case *ast.IndexExpr:
		return callee(f.X)
	}

	return ""
}
