package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// browserUnit is the browser engine's unit exactly as build-guest-image.sh writes it.
func browserUnit(t *testing.T) string {
	t.Helper()

	build := readScriptFile(t, "build-guest-image.sh")

	const opening = `"$rootfs/etc/systemd/system/billet-guest-browser.service" <<'UNIT'` + "\n"

	start := strings.Index(build, opening)
	if start < 0 {
		t.Fatal("build-guest-image.sh writes no billet-guest-browser.service")
	}

	body := build[start+len(opening):]

	end := strings.Index(body, "\nUNIT\n")
	if end < 0 {
		t.Fatal("the browser engine's unit has no end")
	}

	return body[:end+1]
}

// browserRoot is a mounted image's files as far as the browser check reads them.
type browserRoot struct {
	unit    string // "" for none
	passwd  string
	wantsAt string // a .wants directory holding a link to the unit, or ""
}

// runBrowserCheck runs check_browser_engine, as the gate carries it, against r, and
// answers whether it failed the image, and what it said.
func runBrowserCheck(t *testing.T, r browserRoot) (bool, string) {
	t.Helper()

	root := t.TempDir()
	system := filepath.Join(root, "etc", "systemd", "system")

	if err := os.MkdirAll(system, 0o755); err != nil {
		t.Fatal(err)
	}

	if r.unit != "" {
		if err := os.WriteFile(filepath.Join(system, "billet-guest-browser.service"), []byte(r.unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if r.wantsAt != "" {
		wants := filepath.Join(root, "etc", "systemd", filepath.FromSlash(r.wantsAt))
		if err := os.MkdirAll(wants, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("/etc/systemd/system/billet-guest-browser.service",
			filepath.Join(wants, "billet-guest-browser.service")); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "etc", "passwd"), []byte(r.passwd), 0o644); err != nil {
		t.Fatal(err)
	}

	script := "#!/usr/bin/env bash\nset -euo pipefail\nFAILED=0\n" +
		"pass() { echo \"ok $*\"; }\nfail() { echo \"FAIL $*\"; FAILED=1; }\n" +
		checkImageFunction(t, "check_browser_engine") + "\n" +
		"check_browser_engine \"$1\"\necho \"FAILED=$FAILED\"\n"

	path := filepath.Join(t.TempDir(), "gate.sh")
	if err := forkSafeWriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	out, err := exec.CommandContext(t.Context(), "bash", path, root).CombinedOutput()
	if err != nil {
		t.Fatalf("the check did not run to its verdict: %v\n%s", err, out)
	}

	switch {
	case strings.Contains(string(out), "FAILED=1\n"):
		return true, string(out)
	case strings.Contains(string(out), "FAILED=0\n"):
		return false, string(out)
	default:
		t.Fatalf("the check gave no verdict:\n%s", out)

		return false, ""
	}
}

const browserAccount = "root:x:0:0:root:/root:/bin/bash\n" +
	"billet-browser:x:998:998::/var/lib/billet-browser:/usr/sbin/nologin\n"

// THE IMAGE CARRIES THE BROWSER ENGINE, STARTED BY THE AGENT ALONE, AND THE GATE REFUSES
// ONE THAT IS MISSING OR THAT ANYTHING ELSE STARTS: a golden that started a browser
// before its capture would give every fork its random seed (ADR-017).
func TestTheGateRefusesABrowserEngineThatIsMissingOrEnabled(t *testing.T) {
	t.Parallel()

	built := browserUnit(t)

	if failed, out := runBrowserCheck(t, browserRoot{unit: built, passwd: browserAccount}); failed {
		t.Fatalf("the unit the build writes, with its account, failed the gate:\n%s", out)
	}

	cases := map[string]browserRoot{
		"no unit": {passwd: browserAccount},
		"a unit that runs something else": {unit: strings.Replace(built, "browser serve", "attach-serve", 1),
			passwd: browserAccount},
		"a unit a target wants": {unit: built + "\n[Install]\nWantedBy=multi-user.target\n", passwd: browserAccount},
		"a unit enabled by a link": {unit: built, passwd: browserAccount,
			wantsAt: "system/multi-user.target.wants"},
		"a unit enabled by a link elsewhere": {unit: built, passwd: browserAccount,
			wantsAt: "system/sysinit.target.wants"},
		"no account": {unit: built, passwd: "root:x:0:0:root:/root:/bin/bash\n"},
		"an account that is root": {unit: built,
			passwd: "billet-browser:x:0:0::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"an account that can log in": {unit: built,
			passwd: "billet-browser:x:998:998::/var/lib/billet-browser:/bin/bash\n"},
	}

	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if failed, out := runBrowserCheck(t, r); !failed {
				t.Errorf("the gate passed it:\n%s", out)
			}
		})
	}
}

// AND THE GATE ASKS IT: a check defined and never called passes every image.
func TestTheGateAsksForTheBrowserEngine(t *testing.T) {
	t.Parallel()

	if !hasExactLine(readScriptFile(t, "check-guest-image.sh"), `check_browser_engine "$MNT"`) {
		t.Error(`check-guest-image.sh never runs check_browser_engine "$MNT"`)
	}
}

// AND THE BUILD MAKES ITS ACCOUNT, NOT ROOT AND NO LOGIN, AND ENABLES NOTHING OF IT.
func TestTheGuestBuildMakesTheBrowserAccountAndEnablesNothing(t *testing.T) {
	t.Parallel()

	build := readScriptFile(t, "build-guest-image.sh")

	if !strings.Contains(build, "useradd --system --create-home --home-dir /var/lib/billet-browser "+
		"--shell /usr/sbin/nologin billet-browser") {
		t.Error("build-guest-image.sh does not make the billet-browser account as the gate wants it")
	}

	for _, line := range strings.Split(build, "\n") {
		if strings.Contains(line, "systemctl enable") && strings.Contains(line, "billet-guest-browser") {
			t.Errorf("the build enables the browser engine: %s", strings.TrimSpace(line))
		}
	}
}
