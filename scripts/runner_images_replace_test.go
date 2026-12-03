package scripts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// kotlinFilter is the asset filter a Kotlin installer passes to resolve_github_release_asset_url,
// as the shell string unescapes it.
var kotlinFilter = regexp.MustCompile(`resolve_github_release_asset_url "JetBrains/kotlin" "((?:[^"\\]|\\.)*)" "latest"`)

// resolveKotlin runs upstream's own resolve_github_release_asset_url over the filter script
// names, with curl answering Kotlin 2.5.0's release as GitHub listed it on 2026-12-03
// (testdata/kotlin-2.5.0-releases.json): the selection of the latest release and the asset
// filter are the template's, only the network is not.
func resolveKotlin(t *testing.T, script string) (string, error) {
	t.Helper()

	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}

	m := kotlinFilter.FindStringSubmatch(string(body))
	if m == nil {
		t.Fatalf("%s names no Kotlin asset filter", script)
	}

	filter := strings.ReplaceAll(m[1], `\"`, `"`)

	fixture, err := filepath.Abs(filepath.Join("testdata", "kotlin-2.5.0-releases.json"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c",
		`source "$HELPERS"; curl() { cat "$FIXTURE"; }; resolve_github_release_asset_url "JetBrains/kotlin" "$FILTER" "latest"`)
	cmd.Env = append(os.Environ(), "HELPERS="+filepath.Join(runnerImagesDir, "upstream", "images", "ubuntu", "scripts",
		"helpers", "install.sh"), "FIXTURE="+fixture, "FILTER="+filter)
	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err
}

// KOTLIN 2.5.0'S RELEASE IS RESOLVED TO ITS PLAIN COMPILER ARCHIVE BY BILLET'S REPLACEMENT, and
// refused by the template's own filter, which matches the GraalVM native-image zip as well
// (#1382): the build failed so on 2026-12-03.
func TestTheKotlinReplacementResolvesThePlainCompiler(t *testing.T) {
	t.Parallel()

	got, err := resolveKotlin(t, filepath.Join(runnerImagesDir, "replacements", "install-kotlin.sh"))
	want := "https://github.com/JetBrains/kotlin/releases/download/v2.5.0/kotlin-compiler-2.5.0.zip"

	if err != nil || got != want {
		t.Fatalf("the replacement resolved %q (%v), want %s", got, err, want)
	}

	upstream, err := resolveKotlin(t, filepath.Join(runnerImagesDir, "upstream", "images", "ubuntu", "scripts", "build",
		"install-kotlin.sh"))
	if err == nil || !strings.Contains(upstream, "Multiple matches") {
		t.Fatalf("the template's filter resolved %q (%v), want the refusal the build met", upstream, err)
	}
}

// THE REPLACEMENT IS THE TEMPLATE'S SCRIPT WITH ITS ASSET FILTER ALONE CHANGED: every other line
// is upstream's, so nothing else drifts with it.
func TestTheKotlinReplacementChangesOnlyItsFilter(t *testing.T) {
	t.Parallel()

	read := func(path string) []string {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		var lines []string

		for line := range strings.SplitSeq(string(body), "\n") {
			// billet's own comment on the change is no line of upstream's.
			if strings.HasPrefix(line, "# billet: ") || strings.HasPrefix(line, "# native-image compiler zip") {
				continue
			}

			if kotlinFilter.MatchString(line) {
				line = "<filter>"
			}

			lines = append(lines, line)
		}

		return lines
	}

	upstream := read(filepath.Join(runnerImagesDir, "upstream", "images", "ubuntu", "scripts", "build", "install-kotlin.sh"))
	replacement := read(filepath.Join(runnerImagesDir, "replacements", "install-kotlin.sh"))

	if strings.Join(upstream, "\n") != strings.Join(replacement, "\n") {
		t.Fatalf("the replacement differs from upstream beyond its filter:\nupstream:\n%s\nreplacement:\n%s",
			strings.Join(upstream, "\n"), strings.Join(replacement, "\n"))
	}
}

// replacedFixture is a runner fixture whose third.sh is replaced by replacements/third.sh, a
// script logging that it ran, under an entry naming the upstream script's digest as sum.
func replacedFixture(t *testing.T, sum string) runnerFixture {
	t.Helper()

	fx := newRunnerFixture(t)

	if err := os.MkdirAll(filepath.Join(fx.dir, "replacements"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(filepath.Join(fx.dir, "replacements", "third.sh"),
		[]byte("#!/bin/sh\necho replacement >>\"$BILLET_TEST_ROOT/names.log\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if sum == "" {
		body, err := os.ReadFile(filepath.Join(fx.dir, "upstream", "images", "ubuntu", "scripts", "build", "third.sh"))
		if err != nil {
			t.Fatal(err)
		}

		digest := sha256.Sum256(body)
		sum = hex.EncodeToString(digest[:])
	}

	fx.differences = "replace:third.sh:" + sum + "\tthird.sh\t*\tupstream's asset filter matches two\n"

	return fx
}

// A REPLACED STEP RUNS BILLET'S SCRIPT IN ITS PLACE, said so, and the upstream one never runs.
func TestAReplacedStepRunsItsReplacement(t *testing.T) {
	t.Parallel()

	fx := replacedFixture(t, "")

	output, _, err := runRunner(t, fx)
	if err != nil {
		t.Fatalf("run-runner-images.sh: %v\n%s", err, output)
	}

	if !strings.Contains(output, "replaced by replacements/third.sh") {
		t.Errorf("the replacement was not said:\n%s", output)
	}

	names := strings.Join(namesRan(t, fx), ",")
	if !strings.Contains(names, "replacement") || strings.Contains(names, "third.sh") {
		t.Errorf("ran %s, want the replacement in third.sh's place", names)
	}
}

// A REPLACEMENT THAT CANNOT BE HELD TO WHAT IT REPLACES STOPS THE BUILD BEFORE ANYTHING RUNS: an
// upstream script that changed since, a replacement that is not there, a step that is no
// script, a name that is no file of replacements/, an entry naming no digest.
func TestAReplacementThatCannotBeHeldStopsTheBuild(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mutate func(*runnerFixture)
		clause string
	}{
		"upstream changed since": {func(fx *runnerFixture) {
			*fx = replacedFixture(t, strings.Repeat("0", 64))
		}, "look at the replacement again"},
		"no replacement file": {func(fx *runnerFixture) {
			if err := os.Remove(filepath.Join(fx.dir, "replacements", "third.sh")); err != nil {
				t.Fatal(err)
			}
		}, "which is not there"},
		"a step that is no script": {func(fx *runnerFixture) {
			fx.differences = strings.Replace(fx.differences, "\tthird.sh\t", "\tinline:reboot\t", 1)
		}, "which is not a script step"},
		"a path for a name": {func(fx *runnerFixture) {
			fx.differences = strings.Replace(fx.differences, "replace:third.sh:", "replace:../third.sh:", 1)
		}, "which is not a file name under replacements/"},
		"no digest": {func(fx *runnerFixture) {
			fx.differences = "replace:third.sh\tthird.sh\t*\ta reason\n"
		}, "without the sha256"},
	} {
		fx := replacedFixture(t, "")
		tc.mutate(&fx)

		output, calls, err := runRunner(t, fx)
		if err == nil || !strings.Contains(output, tc.clause) {
			t.Errorf("%s: answered %v, want a refusal saying %q:\n%s", name, err, tc.clause, output)
		}

		if len(calls) != 0 {
			t.Errorf("%s: the target was touched before the refusal: %v", name, calls)
		}
	}
}
