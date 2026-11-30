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

// startedWith is where a fake runner records the version its Runner.Listener
// answered at the moment the runner was started, which is the moment the
// registration reached it.
const startedWith = "runner-started-with"

// runnerTree is a fake runner: a Runner.Listener answering version, and a run.sh
// that records what its listener answers as it starts and then is the stub's
// long-lived runner.
func runnerTree(t *testing.T, s *stub, version string) map[string][]byte {
	t.Helper()

	runSh, err := os.ReadFile(filepath.Join(s.guestHome, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}

	recording := strings.Replace(string(runSh), "#!/bin/sh\n",
		"#!/bin/sh\n\"$HOME/actions-runner/bin/Runner.Listener\" --version > \"$HOME/"+startedWith+"\"\n", 1)

	return map[string][]byte{
		"bin/Runner.Listener": []byte("#!/bin/sh\nprintf '%s\\n' " + version + "\n"),
		"run.sh":              []byte(recording),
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

// runnerFixture is a stub, a provider with a state directory, a guest runner of
// guest's version and, when archive is set, the node's archive of testPinned
// under the pin digest says.
func runnerFixture(t *testing.T, guest string, archive bool, digest func(string) string) (*stub, *Provider) {
	t.Helper()

	s := newStub(t)
	p := newProvider(t, s)
	p.stateDir = t.TempDir()

	installGuestRunner(t, s, guest)

	body, sum := archiveOf(t, runnerTree(t, s, testPinned))
	if digest != nil {
		sum = digest(sum)
	}

	saved := pinnedRunner
	pinnedRunner = func(string) (string, string, bool) { return testPinned, sum, true }

	t.Cleanup(func() { pinnedRunner = saved })

	if archive {
		dir := RunnerArchiveDir(p.stateDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, RunnerArchiveName("linux-arm64", testPinned)), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return s, p
}

// runnerSpec is a Linux tier on the stock runner command, for lease billet-lease1.
func runnerSpec() provider.Spec {
	spec := validSpec("billet-lease1")
	spec.Command = stockRunnerCommand
	spec.GuestOS = config.GuestLinux

	return spec
}

// swaps is how many times a launch streamed the archive into the guest.
func swaps(t *testing.T, s *stub) int {
	t.Helper()

	return strings.Count(s.argv(t), "tar -xzf -")
}

// startedVersion is what the guest's runner answered when it was started, or ""
// if no runner was started.
func startedVersion(t *testing.T, s *stub) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(s.guestHome, startedWith))
	if os.IsNotExist(err) {
		return ""
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(body))
}

// delivered reports whether the registration reached the guest.
func delivered(t *testing.T, s *stub, spec provider.Spec) bool {
	t.Helper()

	body, err := os.ReadFile(s.execStdin)
	if os.IsNotExist(err) {
		return false
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.Contains(string(body), spec.JITConfig)
}

// THE RUNNER THAT RECEIVES THE REGISTRATION IS THE PINNED ONE when the image's is
// older (#972), and the image's own when it is current or newer, with no archive on
// the node, or for a tier that names its own command. An archive that is not the
// pin refuses the launch and withholds the registration. Serial: the pin is
// package state.
func TestALaunchSuppliesThePinnedRunnerToAStaleGuest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		guest       string
		archive     bool
		wrongDigest bool
		command     []string
		wantErr     bool
		wantStarted string
		wantSwaps   int
	}{
		{name: "a stale runner is replaced", guest: "2.336.0", archive: true, wantStarted: testPinned, wantSwaps: 1},
		{name: "a current runner is kept", guest: testPinned, archive: true, wantStarted: testPinned},
		{name: "a newer runner is kept", guest: "10.0.0", archive: true, wantStarted: "10.0.0"},
		{name: "no archive keeps the image's", guest: "2.336.0", wantStarted: "2.336.0"},
		{name: "an archive that is not the pin refuses", guest: "2.336.0", archive: true, wrongDigest: true,
			wantErr: true},
		{name: "a tier's own command is not touched", guest: "2.336.0", archive: true,
			command: []string{"./actions-runner/run.sh", "--once"}, wantStarted: "2.336.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var digest func(string) string
			if tc.wrongDigest {
				digest = func(string) string { return strings.Repeat("0", 64) }
			}

			s, p := runnerFixture(t, tc.guest, tc.archive, digest)

			spec := runnerSpec()
			if tc.command != nil {
				spec.Command = tc.command
			}

			_, err := p.Launch(t.Context(), spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Launch: %v, want an error: %v", err, tc.wantErr)
			}

			if got := startedVersion(t, s); got != tc.wantStarted {
				t.Errorf("the runner was started as %q, want %q", got, tc.wantStarted)
			}

			if tc.wantErr && delivered(t, s, spec) {
				t.Error("a launch refused for its runner delivered the registration anyway")
			}

			if got := swaps(t, s); got != tc.wantSwaps {
				t.Errorf("the archive was streamed in %d times, want %d", got, tc.wantSwaps)
			}
		})
	}
}

// A SWAP THAT FAILED PART-WAY IS FINISHED BY THE RETRY THAT ADOPTS THE VM, before
// the registration; and a runner already started is never swapped under it.
// Serial: the pin is package state.
func TestAnAdoptedVMIsGivenThePinnedRunnerBeforeItsRegistration(t *testing.T) {
	s, p := runnerFixture(t, "2.336.0", true, nil)

	// The guest's tar fails once, AFTER extracting everything: what a stream cut
	// short or a full disk leaves at its worst, a listener that already answers the
	// pinned version beside files that never arrived.
	failOnce := filepath.Join(t.TempDir(), "tar-fails")
	if err := os.WriteFile(failOnce, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(s.guestBin, 0o755); err != nil {
		t.Fatal(err)
	}

	tarShim := "#!/bin/sh\nif [ -e " + shellQuote(failOnce) + " ]; then rm -f " + shellQuote(failOnce) +
		"; PATH=/usr/bin:/bin tar \"$@\"; exit 1; fi\nPATH=/usr/bin:/bin exec tar \"$@\"\n"
	if err := forkSafeWriteFile(filepath.Join(s.guestBin, "tar"), []byte(tarShim), 0o755); err != nil {
		t.Fatal(err)
	}

	spec := runnerSpec()

	if _, err := p.Launch(t.Context(), spec); err == nil {
		t.Fatal("a launch whose swap failed succeeded")
	}

	if delivered(t, s, spec) || startedVersion(t, s) != "" {
		t.Fatal("a launch whose swap failed delivered the registration")
	}

	if got := guestListenerVersion(t, s); got != testPinned {
		t.Fatalf("the failed swap left a listener answering %q; the fixture wants one that already "+
			"answers the pin, which is the case the in-progress mark exists for", got)
	}

	// WITH NO ARCHIVE TO FINISH IT, the retry refuses and still withholds the
	// registration: the part-replaced runner is not the image's own to fall back on.
	archive := filepath.Join(RunnerArchiveDir(p.stateDir), RunnerArchiveName("linux-arm64", testPinned))
	held := archive + ".held"

	if err := os.Rename(archive, held); err != nil {
		t.Fatal(err)
	}

	if _, err := p.Launch(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "left part-replaced") {
		t.Fatalf("an unfinished swap with no archive to finish it was not refused for that: %v", err)
	}

	if delivered(t, s, spec) || startedVersion(t, s) != "" {
		t.Fatal("an unfinished swap with no archive received the registration")
	}

	if err := os.Rename(held, archive); err != nil {
		t.Fatal(err)
	}

	if _, err := p.Launch(t.Context(), spec); err != nil {
		t.Fatalf("the retry that adopts the VM: %v", err)
	}

	if got := startedVersion(t, s); got != testPinned {
		t.Errorf("the adopted VM's runner was started as %q, want %q", got, testPinned)
	}

	if got := swaps(t, s); got != 2 {
		t.Errorf("the archive was streamed in %d times, want 2: the unfinished swap was not done again", got)
	}

	// A THIRD LAUNCH FINDS THE RUNNER STARTED and streams nothing more in.
	before := swaps(t, s)

	if _, err := p.Launch(t.Context(), spec); err != nil {
		t.Fatalf("adopting a started runner: %v", err)
	}

	if got := swaps(t, s); got != before {
		t.Errorf("a started runner was swapped under it (%d swaps, was %d)", got, before)
	}
}

// AN AGENT THAT IS NOT LISTENING YET IS WAITED FOR, never read as a runner with no
// version: a newer runner is not replaced because its guest was still booting.
// Serial: the pin is package state.
func TestAGuestStillBootingIsNotReadAsAStaleRunner(t *testing.T) {
	s, p := runnerFixture(t, "10.0.0", true, nil)

	if err := os.WriteFile(s.execFails, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := p.Launch(t.Context(), runnerSpec()); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if got := swaps(t, s); got != 0 {
		t.Errorf("a newer runner on a guest still booting was swapped %d times", got)
	}

	if got := startedVersion(t, s); got != "10.0.0" {
		t.Errorf("the runner was started as %q, want 10.0.0", got)
	}
}

// A `@verified` REFERENCE IS NEVER GIVEN A RUNNER: its verification judged the one it
// boots. Asked directly, so no record need exist; nothing reaches the guest.
func TestAVerifiedImageIsNotGivenARunner(t *testing.T) {
	s, p := runnerFixture(t, "2.336.0", true, nil)

	spec := runnerSpec()
	spec.Image = testImage + "@verified"

	if err := p.ensureCurrentRunner(t.Context(), spec); err != nil {
		t.Fatalf("ensureCurrentRunner: %v", err)
	}

	if strings.Contains(s.argv(t), "Runner.Listener") || swaps(t, s) != 0 {
		t.Errorf("a @verified reference's guest was asked about or given a runner:\n%s", s.argv(t))
	}
}

// guestListenerVersion is what the fake guest's listener answers now.
func guestListenerVersion(t *testing.T, s *stub) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(),
		filepath.Join(s.guestHome, "actions-runner", "bin", "Runner.Listener"), "--version").Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// A RUNNER ALREADY STARTED IS NEVER REPLACED UNDER IT, even one older than the pin:
// started while the node had no archive, then adopted once it has one. Serial: the
// pin is package state.
func TestAStartedRunnerIsNotReplacedWhenAnArchiveArrives(t *testing.T) {
	s, p := runnerFixture(t, "2.336.0", true, nil)

	archive := filepath.Join(RunnerArchiveDir(p.stateDir), RunnerArchiveName("linux-arm64", testPinned))
	held := archive + ".held"

	if err := os.Rename(archive, held); err != nil {
		t.Fatal(err)
	}

	spec := runnerSpec()

	if _, err := p.Launch(t.Context(), spec); err != nil {
		t.Fatalf("Launch with no archive: %v", err)
	}

	if got := startedVersion(t, s); got != "2.336.0" {
		t.Fatalf("the runner was started as %q, want the image's 2.336.0", got)
	}

	if err := os.Rename(held, archive); err != nil {
		t.Fatal(err)
	}

	if _, err := p.Launch(t.Context(), spec); err != nil {
		t.Fatalf("adopting the started runner: %v", err)
	}

	if got := swaps(t, s); got != 0 {
		t.Errorf("a started runner was replaced under it (%d swaps)", got)
	}
}

// A RUNNER A BILLET OLDER THAN THE CLAIM STARTED, which left a pid announcement and
// no claim, is never replaced either. Asked directly: the launcher's own proof is
// what decides that adoption. Serial: the pin is package state.
func TestALegacyAnnouncedRunnerIsNotReplaced(t *testing.T) {
	s, p := runnerFixture(t, "2.336.0", true, nil)

	if err := os.WriteFile(filepath.Join(s.guestHome, runnerPIDFile), []byte("12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.ensureCurrentRunner(t.Context(), runnerSpec()); err != nil {
		t.Fatalf("ensureCurrentRunner: %v", err)
	}

	if got := swaps(t, s); got != 0 {
		t.Errorf("a legacy announced runner was replaced (%d swaps)", got)
	}
}

// A RUNNER MID-START, whose launcher has taken its claim and not yet announced a
// pid, is never replaced: the claim is taken before the spawn, and the pid written
// last. Serial: the pin is package state.
func TestARunnerMidStartIsNotReplaced(t *testing.T) {
	s, p := runnerFixture(t, "2.336.0", true, nil)

	if err := os.WriteFile(filepath.Join(s.guestHome, launchClaim), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.ensureCurrentRunner(t.Context(), runnerSpec()); err != nil {
		t.Fatalf("ensureCurrentRunner: %v", err)
	}

	if got := swaps(t, s); got != 0 {
		t.Errorf("a runner mid-start was replaced (%d swaps)", got)
	}
}
