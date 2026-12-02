package scripts_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// agentTarget is what this machine's architecture is called in the agents' releases.
func agentTarget(t *testing.T) (claude, codex, codexPinKey string, first bool) {
	t.Helper()

	switch runtime.GOARCH {
	case "amd64":
		return "linux-x64", "x86_64-unknown-linux-musl", "", true
	case "arm64":
		return "linux-arm64", "aarch64-unknown-linux-musl", "aarch64", false
	default:
		t.Skipf("no agent build is pinned for %s", runtime.GOARCH)

		return "", "", "", false
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

// runAgentInstaller runs one of billet's installers with its pin and releases in dir.
func runAgentInstaller(t *testing.T, script, dir, releasesVar string) (string, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join("runner-images", "completer", script))
	cmd.Env = append(os.Environ(), "INSTALLER_SCRIPT_FOLDER="+filepath.Join(dir, "installers"),
		releasesVar+"=file://"+filepath.Join(dir, "releases"), "BILLET_COMPLETE_ROOT="+filepath.Join(dir, "root"))
	out, err := cmd.CombinedOutput()

	return string(out), err
}

// THE CODING AGENT IS INSTALLED ONLY AS PUBLISHED AND PINNED (#1151): the binary whose sum
// is the pin's lands at /usr/local/bin/claude, executable; one whose sum is not installs
// nothing.
func TestTheClaudeCodeInstallerInstallsOnlyThePinnedBinary(t *testing.T) {
	t.Parallel()

	platform, _, _, first := agentTarget(t)

	for name, tc := range map[string]struct {
		pinned, served []byte
		ok             bool
	}{
		"the pinned binary": {[]byte("the agent"), []byte("the agent"), true},
		"another binary":    {[]byte("the agent"), []byte("something else"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			pin := "2.1.331 " + sha256Hex(tc.pinned) + "\nlinux-arm64 " + sha256Hex(tc.pinned) + "\n"
			if !first {
				pin = "2.1.331 " + strings.Repeat("0", 64) + "\nlinux-arm64 " + sha256Hex(tc.pinned) + "\n"
			}

			writeTreeFile(t, dir, "installers/claude-code.pin", pin)
			writeTreeFile(t, dir, "releases/2.1.331/"+platform+"/claude", string(tc.served))

			out, err := runAgentInstaller(t, "install-claude-code.sh", dir, "BILLET_CLAUDE_CODE_RELEASES")

			installed := filepath.Join(dir, "root", "usr", "local", "bin", "claude")
			info, statErr := os.Stat(installed)

			switch {
			case tc.ok && (err != nil || statErr != nil || info.Mode().Perm() != 0o755):
				t.Errorf("the pinned binary was not installed executable: %v %v\n%s", err, statErr, out)
			case !tc.ok && (err == nil || statErr == nil):
				t.Errorf("a binary whose sum is not the pin's was installed (%v):\n%s", err, out)
			}
		})
	}
}

// codexArchive is a release's archive holding files, by name.
func codexArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// codexLink is a release's archive whose one entry, named, is a hard link to target.
func codexLink(t *testing.T, name, target string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	if err := tw.WriteHeader(&tar.Header{Name: name, Linkname: target, Mode: 0o755, Typeflag: tar.TypeLink}); err != nil {
		t.Fatal(err)
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// THE SECOND AGENT IS INSTALLED ONLY FROM THE PINNED ARCHIVE, HOLDING ITS ONE BINARY: an
// archive whose sum is not the pin's, or one holding anything else, installs nothing.
func TestTheCodexInstallerInstallsOnlyThePinnedArchivesBinary(t *testing.T) {
	t.Parallel()

	_, target, key, first := agentTarget(t)
	binary := "codex-" + target

	good := codexArchive(t, map[string]string{binary: "the agent"})
	extra := codexArchive(t, map[string]string{binary: "the agent", "../escape": "x"})
	linked := codexLink(t, binary, "/etc/passwd")

	for name, tc := range map[string]struct {
		pinned, served []byte
		ok             bool
		// says is what the installer's refusal says, where it is its own.
		says string
	}{
		"the pinned archive":       {good, good, true, ""},
		"another archive":          {good, codexArchive(t, map[string]string{binary: "else"}), false, ""},
		"an archive holding more":  {extra, extra, false, "holds something other than"},
		"an archive of other name": {codexArchive(t, map[string]string{"codex": "x"}), codexArchive(t, map[string]string{"codex": "x"}), false, "holds something other than"},
		// REFUSED BY ITS OWN TYPE, before anything is extracted, never by what tar does with it.
		"its binary a hard link": {linked, linked, false, "is not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			sum := sha256Hex(tc.pinned)

			pin := "0.173.0 " + sum + "\naarch64 " + strings.Repeat("0", 64) + "\n"
			if !first {
				pin = "0.173.0 " + strings.Repeat("0", 64) + "\n" + key + " " + sum + "\n"
			}

			writeTreeFile(t, dir, "installers/codex.pin", pin)
			writeTreeFile(t, dir, "releases/rust-v0.173.0/"+binary+".tar.gz", string(tc.served))

			out, err := runAgentInstaller(t, "install-codex.sh", dir, "BILLET_CODEX_RELEASES")

			installed := filepath.Join(dir, "root", "usr", "local", "bin", "codex")
			body, readErr := os.ReadFile(installed)

			switch {
			case tc.ok && (err != nil || readErr != nil || string(body) != "the agent"):
				t.Errorf("the pinned archive's binary was not installed: %v %v\n%s", err, readErr, out)
			case !tc.ok && (err == nil || readErr == nil):
				t.Errorf("an archive that is not the pinned one installed something (%v):\n%s", err, out)
			case tc.says != "" && !strings.Contains(out, tc.says):
				t.Errorf("the installer refused without saying %q:\n%s", tc.says, out)
			}

			if _, err := os.Stat(filepath.Join(dir, "root", "usr", "local", "escape")); err == nil {
				t.Error("an archive's entry escaped where it was unpacked")
			}
		})
	}
}

// EACH AGENT'S PIN NAMES A VERSION AND A SHA256 FOR BOTH MACHINES, which the installers
// read and the trial completion proves before an image is published.
func TestTheAgentsArePinnedForBothMachines(t *testing.T) {
	t.Parallel()

	for pin, second := range map[string]string{"claude-code.pin": "linux-arm64", "codex.pin": "aarch64"} {
		raw, err := os.ReadFile(filepath.Join("runner-images", "completer", pin))
		if err != nil {
			t.Fatal(err)
		}

		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 {
			t.Fatalf("%s holds %d lines, want two", pin, len(lines))
		}

		first, other := strings.Fields(lines[0]), strings.Fields(lines[1])
		if len(first) != 2 || len(other) != 2 || other[0] != second || len(first[1]) != 64 || len(other[1]) != 64 {
			t.Errorf("%s is %q, want `<version> <sha256>` then `%s <sha256>`", pin, lines, second)
		}
	}
}
