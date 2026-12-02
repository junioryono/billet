package scripts_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// verifyFixture is a throwaway module shaped like billet for scripts/verify-changed.sh:
// main and origin/main hold package a, whose test always fails, so any run that
// reaches a package nobody changed fails; e, whose test passes and reads a
// testdata file; f, which imports g; scripts, which the hook and skill files
// select; a docs page; and a scripts/gates/docs.sh that stands in for Sphinx. HEAD
// is a working branch. The returned bin directory holds stand-ins for
// golangci-lint, sphinx-build and terraform that record their argv and exit as
// told; tools/lint is a nested module whose cmd/billetlint is a stand-in that
// the script really builds, and that records its marker, its platform and each
// argument in bin/billetlint.argv and exits 3 when FAKE_BILLETLINT_STATUS is 1.
func verifyFixture(t *testing.T) (dir, bin string) {
	t.Helper()

	return verifyFixtureNamed(t, "repo")
}

// verifyFixtureNamed is verifyFixture in a checkout directory of the given name.
func verifyFixtureNamed(t *testing.T, name string) (dir, bin string) {
	t.Helper()

	dir = filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	hookGit(t, dir, "init", "-q", "-b", "main")
	hookGit(t, dir, "config", "user.email", "test@example.com")
	hookGit(t, dir, "config", "user.name", "test")
	hookGit(t, dir, "config", "commit.gpgsign", "false")

	for rel, body := range map[string]string{
		"go.mod":                            "module example.com/fixture\n\ngo 1.22\n",
		"a/a.go":                            "package a\n\nfunc A() int { return 1 }\n",
		"a/a_test.go":                       "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { t.Fatal(\"package a was tested\") }\n",
		"e/e.go":                            "package e\n\nfunc E() int { return 1 }\n",
		"e/e_test.go":                       "package e\n\nimport \"testing\"\n\nfunc TestE(t *testing.T) { t.Log(\"package e was tested\") }\n",
		"e/testdata/in.txt":                 "one\n",
		"g/g.go":                            "package g\n\nfunc G() int { return 7 }\n",
		"f/f.go":                            "package f\n\nimport \"example.com/fixture/g\"\n\nfunc F() int { return g.G() }\n",
		"scripts/s_test.go":                 "package scripts\n\nimport \"testing\"\n\nfunc TestS(t *testing.T) {}\n",
		"docs/index.rst":                    "Fixture\n=======\n",
		"scripts/verify-readers.tsv":        "# What reads a file by a path.\n",
		"tools/lint/go.mod":                 "module example.com/fixture/tools/lint\n\ngo 1.22\n",
		"tools/lint/cmd/billetlint/main.go": fakeBilletlint,
	} {
		hookWrite(t, dir, rel, body)
	}

	if err := os.MkdirAll(filepath.Join(dir, "scripts", "gates"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeExecutable(t, filepath.Join(dir, "scripts", "gates", "docs.sh"), "#!/bin/sh\necho fixture docs built\nexit \"${FAKE_DOCS_STATUS:-0}\"\n")

	hookGit(t, dir, "add", ".")
	hookGit(t, dir, "commit", "-q", "-m", "base")
	hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	hookGit(t, dir, "checkout", "-q", "-b", "junior-oct15-work")

	bin = t.TempDir()
	for _, name := range []string{"golangci-lint", "sphinx-build", "terraform"} {
		writeExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \""+
			filepath.Join(bin, name+".argv")+"\"\nexit \"${VERIFY_FAKE_STATUS:-0}\"\n")
	}

	return dir, bin
}

// fakeBilletlint is the fixture's cmd/billetlint: it appends its marker and
// "GOOS/GOARCH" to FAKE_BILLETLINT_LOG, then each argument quoted on its own line,
// so one argument holding a space cannot pass for two; and it reports a finding
// when FAKE_BILLETLINT_STATUS is 1.
const fakeBilletlint = `package main

import (
	"fmt"
	"os"
)

const marker = "v1"

func main() {
	log, err := os.OpenFile(os.Getenv("FAKE_BILLETLINT_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Fprintf(log, "%s %s/%s\n", marker, os.Getenv("GOOS"), os.Getenv("GOARCH"))
	for _, arg := range os.Args[1:] {
		fmt.Fprintf(log, "  %q\n", arg)
	}
	log.Close()
	if os.Getenv("FAKE_BILLETLINT_STATUS") == "1" {
		fmt.Fprintln(os.Stderr, "fixture: a bare executable write")
		os.Exit(3)
	}
}
`

// runVerify runs the script in dir with the stand-ins first on PATH, and answers
// its exit status and combined output.
func runVerify(t *testing.T, dir, bin string, extraEnv ...string) (int, string) {
	t.Helper()

	script, err := filepath.Abs("verify-changed.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), script)
	cmd.Dir = dir

	var env []string

	for _, kv := range hookEnv() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, "VERIFY_") && !strings.HasPrefix(kv, "GOFLAGS=") {
			env = append(env, kv)
		}
	}

	env = append(env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_BILLETLINT_LOG="+filepath.Join(bin, "billetlint.argv"))
	env = append(env, extraEnv...)
	cmd.Env = env

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if err == nil {
		return 0, out.String()
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), out.String()
	}

	t.Fatalf("run %s: %v\n%s", script, err, out.String())

	return -1, ""
}

// recorded is what a stand-in was called with, one argument per line; empty when
// it was never called.
func recorded(t *testing.T, bin, name string) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(bin, name+".argv"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}

	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

// forksafeCalls is what the fixture's billetlint records for one run of
// verify-changed.sh over pkgs: darwin/arm64, then linux/amd64, each with the
// marker its source was built with and every argument on its own line.
func forksafeCalls(marker string, pkgs ...string) string {
	var b strings.Builder

	for _, platform := range []string{"darwin/arm64", "linux/amd64"} {
		b.WriteString(marker + " " + platform + "\n")

		for _, arg := range append([]string{"-forksafe"}, pkgs...) {
			b.WriteString("  \"" + arg + "\"\n")
		}
	}

	return b.String()
}

func wantVerify(t *testing.T, out string, code, wantCode int, says ...string) {
	t.Helper()

	if code != wantCode {
		t.Errorf("exit %d, want %d\n%s", code, wantCode, out)
	}

	for _, s := range says {
		if !strings.Contains(out, s) {
			t.Errorf("the output does not say %q\n%s", s, out)
		}
	}
}

// MAKE VERIFY CHECKS WHAT CHANGED, AND ONLY THAT. Package a's test fails in every
// fixture, so a run that tested an unchanged package would fail; each case below
// that passes proves the run stayed inside the change, and each that fails
// proves the gate can.
func TestVerifyChecksTheChangedPackagesAndNothingElse(t *testing.T) {
	t.Parallel()

	t.Run("nothing changed", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "nothing changed against origin/main")

		if got := recorded(t, bin, "golangci-lint"); got != "" {
			t.Errorf("golangci-lint ran with nothing changed: %q", got)
		}

		if got := recorded(t, bin, "billetlint"); got != "" || strings.Contains(out, "building billetlint") {
			t.Errorf("billetlint was built or ran with nothing changed: %q\n%s", got, out)
		}
	})

	t.Run("a committed package is built, vetted, tested and linted", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
		hookWrite(t, dir, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "b")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "go build ./...", "$ go vet ./b", "$ go test -p 2 ./b", "ok  \texample.com/fixture/b",
			"every check that ran passed")

		if strings.Contains(out, "./a") {
			t.Errorf("the unchanged package a was named:\n%s", out)
		}

		if got, want := recorded(t, bin, "golangci-lint"), "run\n--allow-serial-runners\n--concurrency=4\n./b\n"; got != want {
			t.Errorf("golangci-lint was called with %q, want %q", got, want)
		}

		// BOTH PLATFORMS CI LINTS, from the binary the script built out of
		// tools/lint, on the changed package alone.
		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v1", "./b"); got != want {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, want, out)
		}
	})

	// A CHANGE TO ANY PACKAGE RUNS THE TREE'S INDEXES, which read the whole tree: a
	// stale ci-scope replay rule or fuzz matrix fails the run although scripts/ itself
	// is unchanged, which is how #1034 and #1087 broke main.
	t.Run("a package change runs the tree's indexes, and a stale one fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/index_test.go", "package scripts\n\nimport \"testing\"\n\n"+
			"func TestEveryFuzzTargetIsSearchedNightly(t *testing.T) { t.Fatal(\"fixture: a fuzz target is missing\") }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a stale index on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "TestEveryFuzzTargetIsSearchedNightly", "fixture: a fuzz target is missing",
			"FAILED: the tree's indexes")
	})

	t.Run("a forksafe finding fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "FAKE_BILLETLINT_STATUS=1")
		wantVerify(t, out, code, 1, "fixture: a bare executable write",
			"FAILED: billetlint forksafe darwin/arm64 billetlint forksafe linux/amd64")
	})

	t.Run("billetlint is this checkout's, uncommitted edits included", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "building billetlint from tools/lint")

		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v1", "./b", "./e"); got != want {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, want, out)
		}

		// AN EDIT TO A SOURCE ALREADY BUILT, its name unchanged, is the binary the
		// next run lints with, on both platforms.
		main := filepath.Join(dir, "tools", "lint", "cmd", "billetlint", "main.go")
		hookWrite(t, dir, "tools/lint/cmd/billetlint/main.go",
			strings.Replace(string(mustRead(t, main)), `marker = "v1"`, `marker = "v2"`, 1))

		if err := os.Remove(filepath.Join(bin, "billetlint.argv")); err != nil {
			t.Fatal(err)
		}

		code, out = runVerify(t, dir, bin)
		wantVerify(t, out, code, 0)

		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v2", "./b", "./e"); got != want {
			t.Errorf("after the edit billetlint was called with %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("billetlint that does not build fails the run, and the rest still runs", func(t *testing.T) {
		t.Parallel()

		// THE BROKEN ANALYZER IS IN THE BASE, so tools/lint is no changed module
		// and its own build, vet and test never run: billetlint's build is the one
		// step here that can fail.
		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "tools/lint/cmd/billetlint/broken.go", "package main\n\nfunc broken() { undefined() }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a broken analyzer")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "FAILED: billetlint (could not build tools/lint)", "fixture docs built")

		if got := recorded(t, bin, "billetlint"); got != "" {
			t.Errorf("a billetlint that did not build ran: %q", got)
		}
	})

	t.Run("an unformatted file fails gofmt", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "c/c.go", "package c\n\nfunc  C( ) int {return 3}\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "need gofmt -s", "c/c.go", "FAILED: gofmt")
	})

	t.Run("an untracked package's failing test fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "d/d.go", "package d\n")
		hookWrite(t, dir, "d/d_test.go",
			"package d\n\nimport \"testing\"\n\nfunc TestD(t *testing.T) { t.Fatal(\"package d was tested\") }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "package d was tested", "FAILED: the root module: go test")

		if strings.Contains(out, "package a was tested") {
			t.Errorf("the unchanged package a was tested:\n%s", out)
		}
	})

	t.Run("a staged edit to a test file selects its package", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
		hookGit(t, dir, "add", "a/a_test.go")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "$ go test -p 2 ./a", "./a (a/a_test.go changed)")
	})

	t.Run("a lint finding fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "VERIFY_FAKE_STATUS=1")
		wantVerify(t, out, code, 1, "FAILED: golangci-lint")
	})

	t.Run("a non-Go input selects the package that reads it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/testdata/in.txt", "two\n")
		hookWrite(t, dir, ".claude/hooks/guard.py", "print('hook')\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./e (e/testdata/in.txt changed beside it)",
			"./scripts (.claude/hooks/guard.py changed, and scripts/ tests what it says)", "$ go test -p 2 ./scripts ./e")
	})

	t.Run("a directory's CLAUDE.md selects nothing", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/CLAUDE.md", "Gates: scripts/gates/verify.sh.\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "changed paths: 1", "every check that ran passed")

		if strings.Contains(out, "go build") || strings.Contains(out, "./e") {
			t.Errorf("an instructions file selected a package:\n%s", out)
		}
	})

	t.Run("a Go file under testdata selects the package above it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/testdata/src/fixture.go", "package fixture\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./e (e/testdata/src/fixture.go changed)", "$ go test -p 2 ./e\n")
	})

	t.Run("docs and terraform name what CI runs and run what is cheap", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")
		hookWrite(t, dir, "infra/main.tf", "locals {}\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "CI's docs job", "fixture docs built", "terraform.sh fmt, validate",
			"terraform.sh lint and scan")

		if got, want := recorded(t, bin, "terraform"), "fmt\n-check\ninfra/main.tf\n"; got != want {
			t.Errorf("terraform was called with %q, want %q", got, want)
		}

		if strings.Contains(out, "go build") {
			t.Errorf("a change with no Go in it built the module:\n%s", out)
		}
	})

	t.Run("a docs build that fails fails the verify", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out := runVerify(t, dir, bin, "FAKE_DOCS_STATUS=1")
		wantVerify(t, out, code, 1, "fixture docs built", "FAILED: docs")
	})

	t.Run("a deleted package still builds the module that imported it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookGit(t, dir, "rm", "-q", "-r", "g")
		hookGit(t, dir, "commit", "-q", "-m", "drop g")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "g holds no Go file any more", "go build ./...",
			"FAILED: the root module: build or tidy")
	})

	t.Run("a checkout path holding glob syntax is refused before lint", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixtureNamed(t, "billet[2]")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "contains glob syntax", "FAILED: golangci-lint (checkout path)")

		if got := recorded(t, bin, "golangci-lint"); got != "" {
			t.Errorf("golangci-lint ran from a glob path: %q", got)
		}
	})

	t.Run("no merge base is could-not-tell", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		code, out := runVerify(t, dir, bin, "VERIFY_BASE=refs/remotes/origin/absent")
		wantVerify(t, out, code, 2, "could not tell what changed")
	})
}
