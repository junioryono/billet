package scripts_test

import (
	"bufio"
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// pathRead is one literal path a Go file reads outside its own package: the
// package's directory, the path it names (a file or, for a glob, its directory),
// both relative to the repository root, and where it is named.
type pathRead struct {
	pkg, target, at string
}

// pathReadsIn walks every Go file under root and returns each path it names, by a
// string literal, a string constant, a concatenation of those or a filepath.Join
// or path.Join of those, that leaves the file's directory, exists in the
// repository, and is neither the directory itself nor one above it (a root such as
// filepath.Join("..", "..") is where a read starts, not what it reads).
//
// A PATH ASSEMBLED FROM A VARIABLE IS OUT OF ITS REACH: filepath.Join(root,
// "deploy", name) names nothing a parser can resolve, so such a read is
// scripts/verify-readers.tsv's to declare by hand. testdata, .git and .claude
// (whose worktrees are other checkouts) are not walked.
func pathReadsIn(t *testing.T, root string) []pathRead {
	t.Helper()

	files := map[string][]*ast.File{}
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "testdata", "node_modules", "vendor":
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(p, ".go") {
			return nil
		}

		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		dir, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}

		files[filepath.ToSlash(dir)] = append(files[filepath.ToSlash(dir)], f)

		return nil
	})
	if err != nil {
		t.Fatalf("walk the repository's Go files: %v", err)
	}

	var reads []pathRead

	seen := map[[2]string]bool{}

	for dir, parsed := range files {
		consts := stringConsts(parsed)

		for _, f := range parsed {
			ast.Inspect(f, func(n ast.Node) bool {
				expr, ok := n.(ast.Expr)
				if !ok {
					return true
				}

				value, ok := evalPath(expr, consts)
				if !ok {
					return true
				}

				target, ok := readTarget(root, dir, value)
				if !ok {
					// A WHOLE EXPRESSION THAT NAMES NOTHING READ is not searched
					// inside: the parts of a Join that resolved are not reads of
					// their own.
					return false
				}

				if key := [2]string{dir, target}; !seen[key] {
					seen[key] = true
					reads = append(reads, pathRead{pkg: dir, target: target, at: fset.Position(n.Pos()).String()})
				}

				return false
			})
		}
	}

	slices.SortFunc(reads, func(a, b pathRead) int {
		return strings.Compare(a.target+"\t"+a.pkg, b.target+"\t"+b.pkg)
	})

	return reads
}

// stringConsts is every string constant the files declare, at any scope, by
// name; a name declared twice with different values is left out.
func stringConsts(files []*ast.File) map[string]string {
	specs := map[string]ast.Expr{}
	clash := map[string]bool{}

	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			decl, ok := n.(*ast.GenDecl)
			if !ok || decl.Tok != token.CONST {
				return true
			}

			for _, spec := range decl.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != len(vs.Values) {
					continue
				}

				for i, name := range vs.Names {
					if _, dup := specs[name.Name]; dup {
						clash[name.Name] = true
					}

					specs[name.Name] = vs.Values[i]
				}
			}

			return true
		})
	}

	consts := map[string]string{}

	// A constant may name another, so resolve until nothing more resolves.
	for changed := true; changed; {
		changed = false

		for name, expr := range specs {
			if _, done := consts[name]; done || clash[name] {
				continue
			}

			if v, ok := evalPath(expr, consts); ok {
				consts[name] = v
				changed = true
			}
		}
	}

	return consts
}

// evalPath is the string an expression names when it is made only of string
// literals, the constants given, + and filepath.Join or path.Join.
func evalPath(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}

		v, err := strconv.Unquote(x.Value)

		return v, err == nil
	case *ast.Ident:
		v, ok := consts[x.Name]

		return v, ok
	case *ast.ParenExpr:
		return evalPath(x.X, consts)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}

		a, ok := evalPath(x.X, consts)
		if !ok {
			return "", false
		}

		b, ok := evalPath(x.Y, consts)

		return a + b, ok
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Join" {
			return "", false
		}

		if pkg, ok := sel.X.(*ast.Ident); !ok || (pkg.Name != "filepath" && pkg.Name != "path") {
			return "", false
		}

		parts := make([]string, 0, len(x.Args))

		for _, arg := range x.Args {
			v, ok := evalPath(arg, consts)
			if !ok {
				return "", false
			}

			parts = append(parts, v)
		}

		return path.Join(parts...), true
	}

	return "", false
}

// readTarget resolves value against the package directory dir and reports what
// it reads relative to the repository root, and false for anything that is not a
// read outside the package: a path inside it, outside the repository, one that
// does not exist, or the package's own directory or one above it.
func readTarget(root, dir, value string) (string, bool) {
	if value != ".." && !strings.HasPrefix(value, "../") {
		return "", false
	}

	target := path.Clean(path.Join(dir, value))
	if strings.ContainsAny(path.Base(target), "*?[") {
		target = path.Dir(target)
	}

	switch {
	case target == "." || target == ".." || strings.HasPrefix(target, "../"):
		return "", false
	case strings.HasSuffix(target, ".go"):
		// ANOTHER PACKAGE'S GO SOURCE, which a change tests in its own package;
		// what a structural test reads of it is CI's.
		return "", false
	case target == dir || strings.HasPrefix(dir+"/", target+"/"):
		return "", false
	case strings.HasPrefix(target, dir+"/"):
		return "", false
	}

	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(target))); err != nil {
		return "", false
	}

	return target, true
}

// selectedFor asks scripts/verify-changed.sh --select-for which packages each of
// paths selects, by path.
func selectedFor(t *testing.T, root string, paths ...string) map[string][]string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), filepath.Join(root, "scripts", "verify-changed.sh"),
		append([]string{"--select-for"}, paths...)...)
	cmd.Dir = root

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "VERIFY_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("verify-changed.sh --select-for: %v\n%s%s", err, stdout.String(), stderr.String())
	}

	selected := map[string][]string{}

	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		rest, ok := strings.CutPrefix(scanner.Text(), "verify: select: ")
		if !ok {
			continue
		}

		p, pkg, ok := strings.Cut(rest, " -> ")
		if !ok {
			t.Fatalf("a selection line names no package: %q", scanner.Text())
		}

		pkg, _, _ = strings.Cut(pkg, " (")
		selected[p] = append(selected[p], pkg)
	}

	if len(selected) == 0 {
		t.Fatalf("verify-changed.sh --select-for selected nothing for %d paths:\n%s%s", len(paths),
			stdout.String(), stderr.String())
	}

	return selected
}

// fileUnder is target itself when it is a file, and otherwise the first file
// under it by name that is not Go and not a session's instructions, so a
// directory a package reads is asked about by a path a change could touch; empty
// for a directory of Go source alone.
func fileUnder(t *testing.T, root, target string) string {
	t.Helper()

	var first string

	err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(target)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || first != "" {
			return err
		}

		switch d.Name() {
		case "CLAUDE.md", "AGENTS.md":
			return nil
		}

		if d.Type().IsRegular() && !strings.HasSuffix(d.Name(), ".go") {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}

			first = filepath.ToSlash(rel)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("find a file under %s: %v", target, err)
	}

	return first
}

// EVERY PATH A GO FILE READS OUTSIDE ITS PACKAGE SELECTS THAT PACKAGE (#1161).
// verify-changed.sh tests the package a changed file sits in, every package that
// embeds it and their importers, and what scripts/verify-readers.tsv declares; a
// read none of those covers is a change that breaks main with every local check
// green, as #1140's change to build-guest-image.sh did to internal/provider/ec2.
// A failure prints the lines to add to the declaration.
func TestEveryPathAGoFileReadsOutsideItsPackageSelectsIt(t *testing.T) {
	t.Parallel()

	root := repositoryRoot(t)
	reads := pathReadsIn(t, root)

	// THE WALK FINDS WHAT IT IS FOR, or every read passes for want of any.
	if !slices.ContainsFunc(reads, func(r pathRead) bool {
		return r.pkg == "internal/provider/firecracker" && r.target == "scripts/build-guest-image.sh"
	}) {
		t.Fatalf("the walk did not find internal/provider/firecracker reading scripts/build-guest-image.sh; "+
			"it found %d reads", len(reads))
	}

	asked := map[string]string{}

	var paths []string

	for _, r := range reads {
		if _, ok := asked[r.target]; !ok {
			asked[r.target] = fileUnder(t, root, r.target)
			if asked[r.target] != "" {
				paths = append(paths, asked[r.target])
			}
		}
	}

	selected := selectedFor(t, root, paths...)

	var missing []string

	for _, r := range reads {
		if asked[r.target] == "" {
			continue
		}

		if !slices.Contains(selected[asked[r.target]], r.pkg) {
			entry := r.target
			if asked[r.target] != r.target {
				entry += "/"
			}

			missing = append(missing, entry+"\t"+r.pkg+"\t# "+r.at)
		}
	}

	if len(missing) > 0 {
		t.Errorf("%d paths a Go file reads outside its package select no package that reads them; add to "+
			"scripts/verify-readers.tsv (path or directory/, a tab, the reading package's directory):\n%s",
			len(missing), strings.Join(missing, "\n"))
	}
}

// THE CHANGE THAT BROKE MAIN (#1161): #1140 changed the guest agent in
// build-guest-image.sh, verify.sh tested scripts alone, and internal/provider/ec2,
// which reads the agent's cache block through package scripts, failed on main.
// The same change now selects ec2 by the embed, and internal/provider/firecracker,
// whose tests read the script by a path, by the declaration.
func TestAChangeToTheGuestBuildSelectsEveryPackageThatReadsIt(t *testing.T) {
	t.Parallel()

	selected := selectedFor(t, repositoryRoot(t), "scripts/build-guest-image.sh")

	for _, pkg := range []string{"scripts", "internal/provider/ec2", "internal/provider/firecracker"} {
		if !slices.Contains(selected["scripts/build-guest-image.sh"], pkg) {
			t.Errorf("a change to scripts/build-guest-image.sh does not select %s; it selects %v", pkg,
				selected["scripts/build-guest-image.sh"])
		}
	}
}

// EVERY LINE OF THE DECLARATION NAMES A PACKAGE AND A PATH THAT EXIST, so a
// package or a file that moved does not leave an entry that selects nothing.
func TestEveryDeclaredReaderExists(t *testing.T) {
	t.Parallel()

	root := repositoryRoot(t)

	body, err := os.ReadFile(filepath.Join(root, "scripts", "verify-readers.tsv"))
	if err != nil {
		t.Fatal(err)
	}

	lines := 0

	for i, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		lines++

		target, pkg, ok := strings.Cut(line, "\t")
		if !ok || strings.Contains(pkg, "\t") || target == "" || pkg == "" {
			t.Errorf("line %d is not a path, a tab and a package directory: %q", i+1, line)

			continue
		}

		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(target, "/")))); err != nil {
			t.Errorf("line %d names %s, which does not exist: %v", i+1, target, err)
		}

		goFiles, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pkg), "*.go"))
		if err != nil || len(goFiles) == 0 {
			t.Errorf("line %d names %s as a reader, which holds no Go file", i+1, pkg)
		}
	}

	if lines == 0 {
		t.Fatal("scripts/verify-readers.tsv declares no reader")
	}
}
