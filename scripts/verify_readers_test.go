package scripts_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// pathRead is one literal path a Go file names that a change to it would not
// select the file's own package for: the package's directory, the path it names
// (a file, or a directory for a glob or a directory read), both relative to the
// repository's root, and where it is named.
type pathRead struct {
	pkg, target, at string
	dir             bool
}

// trackedFiles is every file of the working tree git does not ignore, tracked
// or not, by its slash path; a tracked file deleted from the tree is left out.
func trackedFiles(t *testing.T, root string) map[string]bool {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}

	tracked := map[string]bool{}

	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" {
			continue
		}

		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); err != nil {
			if os.IsNotExist(err) {
				continue
			}

			t.Fatalf("examine %s: %v", name, err)
		}

		tracked[name] = true
	}

	return tracked
}

// pathReadsIn parses every tracked Go file under root, a directory at a time, and
// returns each path a file names, by a string literal, a constant, a
// concatenation of those or a filepath.Join or path.Join of those, that resolves
// from the file's directory to a tracked file or a directory holding one that is
// not Go source, and that a change would not select the file's own package for by
// proximity: outside its directory, or under a subdirectory of it that is a
// package of its own. A root such as filepath.Join("..", "..") names where a read
// starts and is passed by.
//
// A PATH ASSEMBLED FROM A VARIABLE IS OUT OF ITS REACH: filepath.Join(root,
// "deploy", name) names nothing a parser can resolve, so such a read is
// scripts/verify-readers.tsv's to declare by hand. Another package's Go source,
// which a structural test reads, is tested in its own package and by CI.
func pathReadsIn(t *testing.T, root string, tracked map[string]bool) []pathRead {
	t.Helper()

	byDir := map[string][]string{}

	for name := range tracked {
		if strings.HasSuffix(name, ".go") && !strings.Contains("/"+name, "/testdata/") {
			byDir[path.Dir(name)] = append(byDir[path.Dir(name)], name)
		}
	}

	// A DIRECTORY HOLDING NON-GO FILES, for a target that is a directory.
	holds := map[string]bool{}

	for name := range tracked {
		if strings.HasSuffix(name, ".go") {
			continue
		}

		for d := path.Dir(name); d != "."; d = path.Dir(d) {
			holds[d] = true
		}
	}

	var reads []pathRead

	seen := map[[2]string]bool{}

	for dir, names := range byDir {
		// ONE DIRECTORY'S SYNTAX AT A TIME, released before the next.
		fset := token.NewFileSet()

		var files []*ast.File

		for _, name := range names {
			f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(name)), nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}

			files = append(files, f)
		}

		consts := packageConsts(files)

		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				expr, ok := n.(ast.Expr)
				if !ok {
					return true
				}

				value, ok := evalPath(expr, consts)
				if !ok {
					return true
				}

				target, isDir, ok := readTarget(root, dir, value, tracked, holds)
				if !ok {
					// A WHOLE EXPRESSION THAT NAMES NOTHING READ is not searched
					// inside: the parts of a Join that resolved are not reads of
					// their own.
					return false
				}

				if key := [2]string{dir, target}; !seen[key] {
					seen[key] = true
					reads = append(reads, pathRead{pkg: dir, target: target, dir: isDir,
						at: strings.TrimPrefix(fset.Position(n.Pos()).String(), root+string(filepath.Separator))})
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

// packageConsts is every string constant the files declare at package level, by
// name; a name declared twice with different values (a package and its external
// test sharing a directory) is left out.
func packageConsts(files []*ast.File) map[string]string {
	specs := map[string]ast.Expr{}
	clash := map[string]bool{}

	for _, f := range files {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}

			for _, spec := range gen.Specs {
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
		}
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
// literals, constants, + and filepath.Join or path.Join. An identifier the parser
// resolved within its file is a constant only when it was declared as one, and
// its own declaration is read; one it left to the package is looked up in the
// package's constants.
func evalPath(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}

		v, err := strconv.Unquote(x.Value)

		return v, err == nil
	case *ast.Ident:
		if obj := x.Obj; obj != nil {
			if obj.Kind != ast.Con {
				return "", false
			}

			vs, ok := obj.Decl.(*ast.ValueSpec)
			if !ok {
				return "", false
			}

			for i, name := range vs.Names {
				if name.Name == x.Name && i < len(vs.Values) && name != x {
					return evalPath(vs.Values[i], consts)
				}
			}

			return "", false
		}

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

// holdsGo remembers, by directory, whether it holds a Go file.
var holdsGo sync.Map

// nearestPackage is the directory verify-changed.sh selects for a changed path
// by proximity: the nearest directory at or above the path's own, with anything
// from a testdata component on cut off, that holds a Go file; "" for none.
func nearestPackage(root, target string) string {
	d := path.Dir(target)
	if i := strings.Index("/"+d+"/", "/testdata/"); i >= 0 {
		d = strings.Trim(("/" + d + "/")[:i], "/")
		if d == "" {
			d = "."
		}
	}

	for ; d != "."; d = path.Dir(d) {
		key := root + "\x00" + d

		held, ok := holdsGo.Load(key)
		if !ok {
			// A PATTERN WITHOUT SYNTAX ERRORS, so Glob's one error cannot occur.
			goFiles, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(d), "*.go"))
			held, _ = holdsGo.LoadOrStore(key, err == nil && len(goFiles) > 0)
		}

		if goHere, ok := held.(bool); ok && goHere {
			return d
		}
	}

	return ""
}

// readTarget resolves value against the package directory dir and reports what it
// reads relative to the repository's root, whether that is a directory, and false
// for anything that is not a read a change would miss: a path outside the
// repository, one git does not track (a file a build left), Go source, the
// package's own directory or one above it, or a path whose change selects the
// package by proximity anyway.
func readTarget(root, dir, value string, tracked, holds map[string]bool) (string, bool, bool) {
	if value == "" || strings.ContainsAny(value, "\x00\n") || path.IsAbs(value) || filepath.IsAbs(value) {
		return "", false, false
	}

	target := path.Clean(path.Join(dir, value))
	if strings.ContainsAny(path.Base(target), "*?[") {
		target = path.Dir(target)
	}

	switch {
	case target == "." || target == ".." || strings.HasPrefix(target, "../"):
		return "", false, false
	case strings.HasSuffix(target, ".go"):
		return "", false, false
	case target == dir || strings.HasPrefix(dir+"/", target+"/"):
		return "", false, false
	}

	isDir := false

	switch {
	case tracked[target]:
	case holds[target]:
		isDir = true
	default:
		return "", false, false
	}

	// WHAT PROXIMITY ALREADY SELECTS THE READER FOR is no read to declare: a file,
	// or a directory every file under which, with no package of its own between,
	// is the reader's.
	if !isDir {
		if nearestPackage(root, target) == dir {
			return "", false, false
		}

		return target, false, true
	}

	for name := range tracked {
		if strings.HasPrefix(name, target+"/") && !strings.HasSuffix(name, ".go") &&
			nearestPackage(root, name) != dir {
			return target, true, true
		}
	}

	return "", false, false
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
		// A READER LEFT TO CI IS SELECTED: it is checked, on the platform it builds on.
		rest, ok := strings.CutPrefix(scanner.Text(), "verify: select: ")
		if !ok {
			if rest, ok = strings.CutPrefix(scanner.Text(), "verify: ci: "); !ok {
				continue
			}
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

// declaredReaders is scripts/verify-readers.tsv as key → readers.
func declaredReaders(t *testing.T, root string) map[string][]string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(root, "scripts", "verify-readers.tsv"))
	if err != nil {
		t.Fatal(err)
	}

	declared := map[string][]string{}

	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		if key, reader, ok := strings.Cut(line, "\t"); ok {
			declared[key] = append(declared[key], reader)
		}
	}

	return declared
}

// coversDirectory reports whether a directory rule of the declaration, the
// directory itself or one above it, names reader, or the script's own rule for
// .claude/ and .github/ selects it.
func coversDirectory(declared map[string][]string, target, reader string) bool {
	if reader == "scripts" && (target == ".claude" || strings.HasPrefix(target, ".claude/") ||
		target == ".github" || strings.HasPrefix(target, ".github/")) {
		return true
	}

	for d := target; d != "."; d = path.Dir(d) {
		if slices.Contains(declared[d+"/"], reader) {
			return true
		}
	}

	return false
}

// notReads are what the walk finds that reads nothing a change to a file that is
// not Go would break, each with why: a structural test that walks another
// package's directory for its Go source, and a string that is a name rather than
// a path.
var notReads = map[[2]string]string{
	{"internal/app", "cmd/billet"}:               "ledger_test.go walks it for Go source",
	{"internal/app", "internal/node"}:            "ledger_test.go walks it for Go source",
	{"internal/app", "internal/nodeplane"}:       "ledger_test.go walks it for Go source",
	{"internal/app", "internal/ops"}:             "ledger_test.go walks it for Go source",
	{"internal/app", "internal/server"}:          "ledger_test.go walks it for Go source",
	{"internal/nodeclient", "cmd/billet"}:        "record_drain_test.go reads its Go source",
	{"internal/nodeclient", "internal/app"}:      "record_drain_test.go reads its Go source",
	{"internal/nodeclient", "internal/ops/host"}: "record_drain_test.go reads its Go source",
	{"cmd/billet", "internal/ops"}:               "cliSources globs it for each family's Go source",
	{"internal/guestclone", "internal/api"}:      "\"../api\" is a repository name guestclone refuses, not a path",
}

// copiedPaths is every path scripts/mknotices/copies.json names that its tests
// read: the license files the notices are written from, the copies and where a
// notice is kept.
func copiedPaths(t *testing.T, root string) []string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(root, "scripts", "mknotices", "copies.json"))
	if err != nil {
		t.Fatal(err)
	}

	var copies []struct {
		LicenseFiles []string `json:"license_files"`
		Copies       []string `json:"copies"`
		NoticeIn     string   `json:"notice_in"`
	}

	if err := json.Unmarshal(body, &copies); err != nil {
		t.Fatal(err)
	}

	var paths []string

	for _, c := range copies {
		paths = append(paths, c.LicenseFiles...)
		paths = append(paths, c.Copies...)

		if c.NoticeIn != "" {
			paths = append(paths, c.NoticeIn)
		}
	}

	return paths
}

// THE REPOSITORY'S READERS ARE SELECTED (#1161), asked of verify-changed.sh once
// for every path the checks below need. verify-changed.sh tests the package a
// changed file sits in, every package that embeds it and their importers, and
// what scripts/verify-readers.tsv declares; a read none of those covers is a
// change that breaks main with every local check green, as #1140's change to
// build-guest-image.sh did to internal/provider/ec2.
func TestTheRepositorysReadersAreSelected(t *testing.T) {
	t.Parallel()

	root := repositoryRoot(t)
	reads := pathReadsIn(t, root, trackedFiles(t, root))
	copied := copiedPaths(t, root)
	declared := declaredReaders(t, root)

	breaking := [][2]string{
		{"scripts/build-guest-image.sh", "scripts"},
		{"scripts/build-guest-image.sh", "internal/provider/ec2"},
		{"scripts/build-guest-image.sh", "internal/provider/firecracker"},
		{"scripts/knownanswer/testdata/power-log/power.csv", "scripts"},
	}

	var files []string

	add := func(p string) {
		if !slices.Contains(files, p) {
			files = append(files, p)
		}
	}

	for _, r := range reads {
		if !r.dir {
			add(r.target)
		}
	}

	for _, b := range breaking {
		add(b[0])
	}

	for _, c := range copied {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(c))); err == nil && !info.IsDir() {
			add(c)
		}
	}

	selected := selectedFor(t, root, files...)

	// EVERY PATH A GO FILE READS THAT A CHANGE WOULD MISS SELECTS ITS PACKAGE. A
	// file is asked of the script itself; a directory is held to a directory rule
	// of the declaration, since one file of it selecting the package proves
	// nothing of the rest. A failure prints the lines to add.
	t.Run("every literal read", func(t *testing.T) {
		t.Parallel()

		// THE WALK FINDS WHAT IT IS FOR, or every read passes for want of any: a
		// read across packages by "..", and one into a package nested inside the
		// reader's.
		for _, want := range []pathRead{
			{pkg: "internal/provider/firecracker", target: "scripts/build-guest-image.sh"},
			{pkg: "scripts", target: "scripts/knownanswer/testdata/power-log/power.csv"},
		} {
			if !slices.ContainsFunc(reads, func(r pathRead) bool { return r.pkg == want.pkg && r.target == want.target }) {
				t.Fatalf("the walk did not find %s reading %s; it found %d reads", want.pkg, want.target, len(reads))
			}
		}

		var missing, where []string

		for _, r := range reads {
			if _, ok := notReads[[2]string{r.pkg, r.target}]; ok {
				continue
			}

			covered := slices.Contains(selected[r.target], r.pkg)
			if r.dir {
				covered = coversDirectory(declared, r.target, r.pkg)
			}

			if covered {
				continue
			}

			entry := r.target
			if r.dir {
				entry += "/"
			}

			missing = append(missing, entry+"\t"+r.pkg)
			where = append(where, entry+" is read by "+r.pkg+" at "+r.at)
		}

		if len(missing) > 0 {
			t.Errorf("%d paths a Go file reads select no package that reads them; add these lines to "+
				"scripts/verify-readers.tsv (a path or a directory/, a tab, the reading package's "+
				"directory):\n%s\n\nwhere each is read:\n%s", len(missing), strings.Join(missing, "\n"),
				strings.Join(where, "\n"))
		}
	})

	// THE CHANGE THAT BROKE MAIN: #1140 changed the guest agent in
	// build-guest-image.sh, verify.sh tested scripts alone, and
	// internal/provider/ec2, which reads the agent's cache block through package
	// scripts, failed on main. The same change now selects ec2 by the embed, and
	// internal/provider/firecracker, whose tests read the script by a path, by the
	// declaration; and a fixture under a package nested in scripts selects
	// scripts, whose test compares it.
	t.Run("the change that broke main", func(t *testing.T) {
		t.Parallel()

		for _, want := range breaking {
			if !slices.Contains(selected[want[0]], want[1]) {
				t.Errorf("a change to %s does not select %s; it selects %v", want[0], want[1], selected[want[0]])
			}
		}
	})

	// EVERY PATH scripts/mknotices's TESTS READ THROUGH copies.json SELECTS IT: a
	// path no parser sees, which its tests stat and the notices are written from.
	t.Run("every path copies.json names", func(t *testing.T) {
		t.Parallel()

		if len(copied) == 0 {
			t.Fatal("copies.json names no path")
		}

		for _, c := range copied {
			info, err := os.Stat(filepath.Join(root, filepath.FromSlash(c)))
			if err != nil {
				t.Errorf("copies.json names %s: %v", c, err)

				continue
			}

			covered := slices.Contains(selected[c], "scripts/mknotices")
			if info.IsDir() {
				covered = coversDirectory(declared, c, "scripts/mknotices")
			}

			if !covered {
				t.Errorf("a change to %s, which scripts/mknotices reads through copies.json, does not select it; "+
					"add %s\tscripts/mknotices to scripts/verify-readers.tsv", c, c+map[bool]string{true: "/"}[info.IsDir()])
			}
		}
	})
}

// A DIRECTORY READ IS A READ TO DECLARE WHEREVER A FILE UNDER IT BELONGS TO
// ANOTHER PACKAGE: proximity selects the reader for its own files, and the
// nested package for the files under it.
func TestADirectoryReadCrossingANestedPackageIsARead(t *testing.T) {
	t.Parallel()

	// tree writes files under a root of its own, since what a directory holds is
	// remembered by root.
	tree := func(names ...string) (string, map[string]bool) {
		root := t.TempDir()
		tracked := map[string]bool{}

		for _, name := range names {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(root, name), []byte("package x\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			tracked[name] = true
		}

		return root, tracked
	}

	holds := map[string]bool{"pkg": true, "pkg/fixtures": true, "pkg/fixtures/sub": true}

	root, tracked := tree("pkg/a.go", "pkg/fixtures/x.json", "pkg/fixtures/sub/y.json")
	if _, _, ok := readTarget(root, "pkg", "fixtures", tracked, holds); ok {
		t.Fatal("a directory every file under which is the reader's was taken for a read to declare")
	}

	root, tracked = tree("pkg/a.go", "pkg/fixtures/x.json", "pkg/fixtures/sub/y.json", "pkg/fixtures/sub/b.go")
	if target, isDir, ok := readTarget(root, "pkg", "fixtures", tracked, holds); !ok || !isDir ||
		target != "pkg/fixtures" {
		t.Fatalf("a directory under which a nested package holds a file read as %q, %v, %v; want a "+
			"directory read to declare", target, isDir, ok)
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
