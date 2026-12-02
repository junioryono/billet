package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// readersFixture is verifyFixture with, on origin/main, a package s that embeds
// s/x.sh and the directory s/assets (a session's CLAUDE.md among its files), and
// whose tests embed s/t.txt (package s) and s/xt.txt (package s_test); u, which
// imports s; v, which imports u; tt, which imports s in its test alone; lx, which
// imports s from a file built only on linux; and w, whose test reads s/y.txt by a
// path, as scripts/verify-readers.tsv declares. v's test fails, so a run that
// tested an importer's importer fails.
func readersFixture(t *testing.T) (dir, bin string) {
	t.Helper()

	dir, bin = verifyFixture(t)

	for rel, body := range map[string]string{
		"s/s.go": "package s\n\nimport \"embed\"\n\n//go:embed x.sh\nvar X string\n\n" +
			"//go:embed assets\nvar Assets embed.FS\n\n//go:embed g?.txt\nvar G embed.FS\n",
		"s/g1.txt":               "g1\n",
		"s/g2.txt":               "g2\n",
		"s/x.sh":                 "echo one\n",
		"s/y.txt":                "one\n",
		"s/z.txt":                "nothing reads or embeds this\n",
		"s/assets/a.txt":         "a\n",
		"s/assets/b.txt":         "b\n",
		"s/assets/CLAUDE.md":     "# instructions, embedded all the same\n",
		"s/assets/deep/only.txt": "the one file of its directory\n",
		"lxe/lxe_linux.go":       "package lxe\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar D string\n",
		"lxe/lxe_linux_test.go": "package lxe\n\nimport \"testing\"\n\n" +
			"func TestD(t *testing.T) { t.Log(\"package lxe was tested\", D) }\n",
		"lxe/data.txt":      "data\n",
		"dxe/dxe_darwin.go": "package dxe\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar D string\n",
		"dxe/dxe_darwin_test.go": "package dxe\n\nimport \"testing\"\n\n" +
			"func TestD(t *testing.T) { t.Log(\"package dxe was tested\", D) }\n",
		"dxe/data.txt":   "data\n",
		"s/s_test.go":    "package s\n\nimport _ \"embed\"\n\n//go:embed t.txt\nvar T string\n",
		"s/t.txt":        "t\n",
		"s/x_test.go":    "package s_test\n\nimport _ \"embed\"\n\n//go:embed xt.txt\nvar XT string\n",
		"s/xt.txt":       "xt\n",
		"lx/lx_linux.go": "package lx\n\nimport \"example.com/fixture/s\"\n\nfunc L() string { return s.X }\n",
		"lx/lx_linux_test.go": "package lx\n\nimport \"testing\"\n\n" +
			"func TestL(t *testing.T) { t.Log(\"package lx was tested\") }\n",
		"u/u.go": "package u\n\nimport \"example.com/fixture/s\"\n\nfunc U() string { return s.X }\n",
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

		// AN IMPORTER BUILT ONLY ON LINUX is tested where it builds, and named for
		// CI where it does not.
		lx := "./lx (s/x.sh changed, and lx imports s, which embeds it)"
		if runtime.GOOS != "linux" {
			lx = "s/x.sh changed, and lx imports s, which embeds it; CI tests it, not this check"
		}

		if !strings.Contains(out, lx) {
			t.Errorf("the output does not say %q\n%s", lx, out)
		}
	})

	for _, tc := range []struct{ name, path, rule string }{
		{"a file a package's test embeds", "s/t.txt", "embeds it"},
		{"a file an external test embeds", "s/xt.txt", "embeds it"},
		{"a session's instructions inside an embedded directory", "s/assets/CLAUDE.md", "embeds it"},
	} {
		t.Run(tc.name+" selects the embedder's importers", func(t *testing.T) {
			t.Parallel()

			dir, bin := readersFixture(t)
			hookWrite(t, dir, tc.path, "changed\n")

			code, out := runVerify(t, dir, bin)
			wantVerify(t, out, code, 0, "./u ("+tc.path+" changed, and u imports s, which "+tc.rule+")",
				"ok  \texample.com/fixture/u")
		})
	}

	for _, deleted := range []string{"s/assets/a.txt", "s/assets/deep/only.txt", "s/g1.txt"} {
		t.Run("a file deleted from an embedded directory selects the embedder's importers: "+deleted, func(t *testing.T) {
			t.Parallel()

			dir, bin := readersFixture(t)
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(deleted))); err != nil {
				t.Fatal(err)
			}

			code, out := runVerify(t, dir, bin)
			wantVerify(t, out, code, 0, "./u ("+deleted+" changed, and u imports s, which embedded it)")
		})
	}

	// A FILE DELETED BESIDE ONE EMBEDDED BY NAME WAS NOT EMBEDDED: no pattern of s
	// names it, so no importer of s is selected for it.
	t.Run("a file deleted beside one embedded by name selects no importer", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		if err := os.Remove(filepath.Join(dir, "s", "z.txt")); err != nil {
			t.Fatal(err)
		}

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./s (s/z.txt changed beside it)")

		if strings.Contains(out, "./u (") {
			t.Errorf("a deleted file no pattern names selected an importer:\n%s", out)
		}
	})

	// A PACKAGE THAT DOES NOT BUILD HERE IS CI'S, however it was selected: lxe and
	// dxe each sit beside a changed file they embed, lxe with linux files alone and
	// dxe with darwin files alone, so on either host one is checked and the other
	// left to CI, and --select-for says which.
	for _, pkg := range []struct{ name, goos string }{{"lxe", "linux"}, {"dxe", "darwin"}} {
		t.Run("a package built only for "+pkg.goos, func(t *testing.T) {
			t.Parallel()

			dir, bin := readersFixture(t)
			hookWrite(t, dir, pkg.name+"/data.txt", "changed\n")

			code, out := runVerify(t, dir, bin)
			selectCode, selectOut := runSelectFor(t, dir, bin, pkg.name+"/data.txt")

			if selectCode != 0 {
				t.Fatalf("--select-for exited %d\n%s", selectCode, selectOut)
			}

			if runtime.GOOS == pkg.goos {
				wantVerify(t, out, code, 0, "ok  \texample.com/fixture/"+pkg.name)
				wantVerify(t, selectOut, 0, 0, "verify: select: "+pkg.name+"/data.txt -> "+pkg.name)

				return
			}

			wantVerify(t, out, code, 0, pkg.name+" does not build on this host", "CI tests it, not this check")
			wantVerify(t, selectOut, 0, 0, "verify: ci: "+pkg.name+"/data.txt -> "+pkg.name)

			if strings.Contains(out, "go vet ./"+pkg.name) || strings.Contains(out, "go test -p 2 ./"+pkg.name) ||
				strings.Contains(selectOut, "verify: select: "+pkg.name+"/data.txt -> "+pkg.name+" ") {
				t.Errorf("a package that does not build here was checked or reported selected:\n%s\n%s", out, selectOut)
			}
		})
	}

	t.Run("an error in a test's embed is could-not-tell", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/bad_test.go", "package s\n\nimport _ \"embed\"\n\n//go:embed nothere-test.txt\nvar BT string\n")

		code, out := runSelectFor(t, dir, bin, "s/x.sh")
		wantVerify(t, out, code, 2, "go list names an error in example.com/fixture/s", "nothere-test.txt",
			"could not tell what the paths select")
	})

	t.Run("an embedder past the importers tested here leaves them to CI", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/x.sh", "echo two\n")

		code, out := runVerify(t, dir, bin, "VERIFY_MAX_IMPORTERS=1")
		wantVerify(t, out, code, 0, "u imports s, which embeds it, one of 3 past the 1 tested here; CI tests it",
			"tt imports s, which embeds it, one of 3 past the 1 tested here; CI tests it")

		if strings.Contains(out, "./u (") || strings.Contains(out, "./tt (") {
			t.Errorf("an importer past the bound was tested here:\n%s", out)
		}
	})

	t.Run("a package error in a listing is could-not-tell", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "s/bad_linux.go", "package s\n\nimport _ \"embed\"\n\n//go:embed nothere.txt\nvar B string\n")

		code, out := runSelectFor(t, dir, bin, "s/x.sh")
		wantVerify(t, out, code, 2, "go list names an error in example.com/fixture/s",
			"could not tell what the paths select")
	})

	// A DEPENDENCY'S ERROR IS NEVER A PLATFORM'S EXCLUSION, though its words are:
	// on linux, a test of dep imports dxe, whose files are darwin's alone.
	t.Run("a dependency's error in a listing is could-not-tell", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "dep/dep.go", "package dep\n")
		hookWrite(t, dir, "dep/dep_test.go", "package dep\n\nimport _ \"example.com/fixture/dxe\"\n")

		code, out := runSelectFor(t, dir, bin, "s/x.sh")
		wantVerify(t, out, code, 2, "go list names an error in example.com/fixture/dep", "dependency",
			"could not tell what the paths select")
	})

	t.Run("a path outside the checkout is refused", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)

		for _, p := range []string{"/etc/hosts", "../outside", "s/../../outside", ".//etc/hosts", "s/./x.sh",
			"s//x.sh", "s/y.txt/", ".", ""} {
			code, out := runSelectFor(t, dir, bin, p)
			wantVerify(t, out, code, 2, "--select-for takes paths inside the checkout")
		}
	})

	t.Run("a missing declaration fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookGit(t, dir, "rm", "-q", "scripts/verify-readers.tsv")
		hookWrite(t, dir, "s/y.txt", "two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "scripts/verify-readers.tsv is missing",
			"FAILED: scripts/verify-readers.tsv (missing)")
	})

	t.Run("a line of the declaration that is not two fields fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "scripts/verify-readers.tsv", "s/y.txt\tw\t# a comment the parser does not take\n")
		hookWrite(t, dir, "s/y.txt", "two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "line 1 is not a path, a tab and a package directory",
			"FAILED: scripts/verify-readers.tsv (line 1)")
	})

	t.Run("a directory in the declaration selects its reader for every file under it", func(t *testing.T) {
		t.Parallel()

		dir, bin := readersFixture(t)
		hookWrite(t, dir, "scripts/verify-readers.tsv", "s/assets/\tw\n")
		hookWrite(t, dir, "s/assets/b.txt", "changed\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./w (s/assets/b.txt is read by a path (scripts/verify-readers.tsv))")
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

		code, got := runSelectFor(t, dir, bin, "s/x.sh", "./s/y.txt")
		if code != 0 {
			t.Fatalf("--select-for exited %d\n%s", code, got)
		}

		for _, want := range []string{
			"verify: select: s/x.sh -> s (s/x.sh changed, and s embeds it)",
			"verify: select: s/x.sh -> u (s/x.sh changed, and u imports s, which embeds it)",
			"verify: select: s/y.txt -> w (s/y.txt is read by a path (scripts/verify-readers.tsv))",
			"verify: select: s/y.txt -> s (s/y.txt changed beside it)",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("--select-for does not say %q:\n%s", want, got)
			}
		}

		if strings.Contains(got, "go test") || recorded(t, bin, "golangci-lint") != "" {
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

// runSelectFor runs verify-changed.sh --select-for paths in dir, with the
// stand-ins first on PATH, and answers its exit status and combined output.
func runSelectFor(t *testing.T, dir, bin string, paths ...string) (int, string) {
	t.Helper()

	script, err := filepath.Abs("verify-changed.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), script, append([]string{"--select-for"}, paths...)...)
	cmd.Dir = dir
	cmd.Env = append(hookEnv(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), string(got)
	}

	if err != nil {
		t.Fatalf("--select-for: %v\n%s", err, got)
	}

	return 0, string(got)
}
