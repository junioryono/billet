package tart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// testPinned is the version the tests' archive carries in place of billet's pin.
const testPinned = "9.9.9"

// runnerTree writes a fake runner into dir: a Runner.Listener answering version
// and a run.sh that is the stub's long-lived runner.
func runnerTree(t *testing.T, s *stub, version string) map[string][]byte {
	t.Helper()

	runSh, err := os.ReadFile(filepath.Join(s.guestHome, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}

	return map[string][]byte{
		"bin/Runner.Listener": []byte("#!/bin/sh\nprintf '%s\\n' " + version + "\n"),
		"run.sh":              runSh,
	}
}

// installGuestRunner puts a runner of version in the fake guest's ~/actions-runner.
func installGuestRunner(t *testing.T, s *stub, version string) {
	t.Helper()

	for name, body := range runnerTree(t, s, version) {
		path := filepath.Join(s.guestHome, "actions-runner", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := forkSafeWriteFile(path, body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// archiveOf is a runner archive laid out as actions/runner's are, and its sha256.
func archiveOf(t *testing.T, files map[string][]byte) ([]byte, string) {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(buf.Bytes())

	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// withTestPin makes billet's pin testPinned with digest, for this test.
func withTestPin(t *testing.T, digest string) {
	t.Helper()

	saved := pinnedRunner
	pinnedRunner = func(string) (string, string, bool) { return testPinned, digest, true }

	t.Cleanup(func() { pinnedRunner = saved })
}

// guestRunnerVersion is what the fake guest's runner answers now.
func guestRunnerVersion(t *testing.T, s *stub) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), filepath.Join(s.guestHome, "actions-runner", "bin", "Runner.Listener"), "--version").Output()
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(out))
}

// runnerSpec is a Linux tier on the stock runner command.
func runnerSpec(name string) provider.Spec {
	spec := validSpec(name)
	spec.Command = stockRunnerCommand
	spec.GuestOS = config.GuestLinux

	return spec
}

// A GUEST WHOSE RUNNER IS OLDER THAN THE PIN IS GIVEN THE PINNED ONE before its
// registration (#972); one whose runner is current is left alone; with no archive
// on the node the launch goes on with the image's own; an archive whose bytes are
// not the pin's refuses the launch; and a tier that names its own command is never
// touched. Serial: the pin is package state.
func TestALaunchSuppliesThePinnedRunnerToAStaleGuest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		guest       string
		archive     bool
		wrongDigest bool
		command     []string
		wantErr     bool
		wantVersion string
	}{
		{name: "a stale runner is replaced", guest: "2.336.0", archive: true, wantVersion: testPinned},
		{name: "a current runner is kept", guest: testPinned, archive: true, wantVersion: testPinned},
		{name: "a newer runner is kept", guest: "10.0.0", archive: true, wantVersion: "10.0.0"},
		{name: "no archive keeps the image's", guest: "2.336.0", wantVersion: "2.336.0"},
		{name: "an archive that is not the pin refuses", guest: "2.336.0", archive: true, wrongDigest: true,
			wantErr: true, wantVersion: "2.336.0"},
		{name: "a tier's own command is not touched", guest: "2.336.0", archive: true,
			command: []string{"./actions-runner/run.sh", "--once"}, wantVersion: "2.336.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStub(t)
			p := newProvider(t, s)
			p.stateDir = t.TempDir()

			installGuestRunner(t, s, tc.guest)

			body, digest := archiveOf(t, runnerTree(t, s, testPinned))
			if tc.wrongDigest {
				digest = strings.Repeat("0", 64)
			}

			withTestPin(t, digest)

			if tc.archive {
				dir := RunnerArchiveDir(p.stateDir)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(dir, RunnerArchiveName("linux-arm64", testPinned)), body, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			spec := runnerSpec("billet-lease1")
			if tc.command != nil {
				spec.Command = tc.command
			}

			_, err := p.Launch(t.Context(), spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Launch: %v, want an error: %v", err, tc.wantErr)
			}

			if got := guestRunnerVersion(t, s); got != tc.wantVersion {
				t.Errorf("the guest's runner answers %q, want %q", got, tc.wantVersion)
			}
		})
	}
}
