package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// readersFixture is verifyFixture with, on origin/main, a package s that embeds
// s/x.sh; u, which imports s; v, which imports u; tt, which imports s in its test
// alone; and w, whose test reads s/y.txt by a path, as scripts/verify-readers.tsv
// declares. v's test fails, so a run that tested an importer's importer fails.
func readersFixture(t *testing.T) (dir, bin string) {
	t.Helper()

	dir, bin = verifyFixture(t)

	for rel, body := range map[string]string{
		"s/s.go":  "package s\n\nimport _ \"embed\"\n\n//go:embed x.sh\nvar X string\n",
		"s/x.sh":  "echo one\n",
		"s/y.txt": "one\n",
		"u/u.go":  "package u\n\nimport \"example.com/fixture/s\"\n\nfunc U() string { return s.X }\n",
		"u/u_test.go": "package u\n\nimport \"testing\"\n\n" +
			"func TestU(t *testing.T) { t.Log(\"package u was tested\") }\n",
		"v/v.go": "package v\n\nimport \"example.com/fixture/u\"\n\nfunc V() string { return u.U() }\n",
		"v/v_test.go": "package v\n\nimport \"testing\"\n\n" +
			"func TestV(t *testing.T) { t.Fatal(\"package v was tested\") }\n",
		"w/w.go": "package w\n",
		"w/w_test.go": "package w\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
			"func TestW(t *testing.T) {\n\tif _, err := os.ReadFile(\"../s/y.txt\"); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n",
		"tt/tt.go": "package tt\n",
		"tt/tt_test.go": "package tt\n\nimport (\n\t\"testing\"\n\n\t\"example.com/fixture/s\"\n)\n\n" +
			"func TestTT(t *testing.T) { t.Log(\"package tt was tested\", len(s.X)) }\n",
		"scripts/verify-readers.tsv": "# What reads a file by a path.\n\ns/y.txt\tw\n",
	} {
		hookWrite(t, dir, rel, body)
	}

	hookGit(t, dir, "add", ".")
	hookGit(t, dir, "commit", "-q", "-m", "readers")
	hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")

	return dir, bin
}

// A CHANGED FILE SELECTS WHAT READS IT (#1161): every package that embeds it and
// each package that imports one of those, a test's import included, read from
// the go tool, and what scripts/verify-readers.tsv declares reads it by a path.
// An importer's importer is CI's, and is not tested here.
func TestVerifyTestsWhatReadsAChangedFile(t *testing.T) {
	t.Parallel()

	t.Run("an embedded file selects its embedder and their importers, and no further", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/x.sh", "echo two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./s (s/x.sh changed beside it)",
			"./u (s/x.sh changed, and u imports s, which embeds it)",
			"./tt (s/x.sh changed, and tt imports s, which embeds it)",
			"ok  \texample.com/fixture/u", "ok  \texample.com/fixture/tt", "every check that ran passed")

		if strings.Contains(out, "./v") || strings.Contains(out, "./w") {
			t.Errorf("a package that does not read s/x.sh was selected:\n%s", out)
		}
	})

	t.Run("a file declared as read by a path selects its reader", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/y.txt", "two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./w (s/y.txt is read by a path (scripts/verify-readers.tsv))",
			"ok  \texample.com/fixture/w")

		if strings.Contains(out, "./u") {
			t.Errorf("a file nothing embeds selected an importer of its package:\n%s", out)
		}
	})

	t.Run("--select-for names each package and the rule, and checks nothing", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)

		script, err := filepath.Abs("verify-changed.sh")
		if err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(t.Context(), script, "--select-for", "s/x.sh", "./s/y.txt")
		cmd.Dir = dir
		cmd.Env = append(hookEnv(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		got, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("--select-for: %v\n%s", err, got)
		}

		for _, want := range []string{
			"verify: select: s/x.sh -> s (s/x.sh changed, and s embeds it)",
			"verify: select: s/x.sh -> u (s/x.sh changed, and u imports s, which embeds it)",
			"verify: select: s/y.txt -> w (s/y.txt is read by a path (scripts/verify-readers.tsv))",
			"verify: select: s/y.txt -> s (s/y.txt changed beside it)",
		} {
			if !strings.Contains(string(got), want) {
				t.Errorf("--select-for does not say %q:\n%s", want, got)
			}
		}

		if strings.Contains(string(got), "go test") || recorded(t, bin, "golangci-lint") != "" {
			t.Errorf("--select-for checked something:\n%s", got)
		}
	})

	t.Run("a declared reader that holds no Go file fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "scripts/verify-readers.tsv", "s/y.txt\tgone\n")
		hookWrite(t, dir, "s/y.txt", "two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "names gone as reading s/y.txt, and gone holds no Go file",
			"FAILED: scripts/verify-readers.tsv (names gone)")
	})

	t.Run("a listing the go tool refuses is could-not-tell, never nothing embeds it", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/x.sh", "echo two\n")

		code, out := runVerify(t, dir, bin, "GOFLAGS=-mod=nonsense")
		wantVerify(t, out, code, 1,
			"so what embeds its changed files is not known",
			"the root module: what embeds the changed files")
	})

	// AND THE LISTING ITSELF, past the module's name: a go that names the module
	// and refuses to list its packages.
	t.Run("a package listing that fails is could-not-tell", func(t *testing.T) {
		t.Parallel()

		goTool, err := exec.LookPath("go")
		if err != nil {
			t.Fatal(err)
		}

		dir, bin := readersFixture(t)
		writeExecutable(t, filepath.Join(bin, "go"), "#!/bin/sh\n"+
			"if [ \"$1\" = list ] && [ \"$2\" = -e ]; then echo 'fixture: no listing' >&2; exit 3; fi\n"+
			"exec "+shellQuote(goTool)+" \"$@\"\n")
		hookWrite(t, dir, "s/x.sh", "echo two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "fixture: no listing",
			"go list could not list the packages, so what embeds its changed files is not known",
			"the root module: what embeds the changed files")

		if strings.Contains(out, "./u") {
			t.Errorf("a listing that failed still selected an importer:\n%s", out)
		}
	})
}
