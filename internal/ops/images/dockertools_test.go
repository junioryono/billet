package images

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeStub writes an executable under the fork lock, so no fork elsewhere in the
// process inherits it open for writing and makes its exec fail with ETXTBSY
// (golang.org/issue/22315).
func writeStub(t *testing.T, path, body string) {
	t.Helper()

	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte(body), 0o700)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}
}

// stubDockerCLI is a docker that records every call's argv and answers `import` as
// IMPORT_ANSWER says (an id, `fail`, `garbage` or `flood`), and `image rm` as RM_ANSWER
// says (`ok` or `gone`). Returns the stub and the argv log.
func stubDockerCLI(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	stub := filepath.Join(dir, "docker")

	writeStub(t, stub, `#!/bin/sh
echo "$*" >> `+log+`
case "$1" in
import)
	cat >/dev/null
	case "$IMPORT_ANSWER" in
	fail) echo "a file named in the archive: $(printf 'x%.0s' 1 2 3)" >&2; exit 1 ;;
	garbage) echo "not an id" ;;
	flood) head -c 8192 /dev/zero | tr '\0' a ;;
	*) echo "$IMPORT_ANSWER" ;;
	esac ;;
image)
	if [ "$RM_ANSWER" = gone ]; then echo "Error response from daemon: No such image: $3" >&2; exit 1; fi ;;
esac
`)

	return stub, log
}

// BOTH STATUSES OF THE PIPE INTO `docker import` ARE VERDICTS, and whatever docker may
// have imported is removed by its tag on every failure: an archive cut short is a valid
// tar to docker, a CLI that failed may have left an image behind, and an answer that is
// not one id is not an import. "No such image" is proof enough that there is nothing
// to remove.
func TestTheImportPipeJudgesBothEnds(t *testing.T) {
	const id = "sha256:" + "abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd"

	producerDir := t.TempDir()
	good := filepath.Join(producerDir, "good")
	cut := filepath.Join(producerDir, "cut")
	writeStub(t, good, "#!/bin/sh\nhead -c 4096 /dev/zero\n")
	writeStub(t, cut, "#!/bin/sh\nhead -c 1024 /dev/zero\necho 'tar: ./home/x: Cannot read' >&2\nexit 2\n")

	for name, tc := range map[string]struct {
		producer, answer, rm string
		quote                bool
		says                 string // "" for success
		noQuote              string // what the error must not quote
	}{
		"both ends succeed":           {producer: good, answer: id},
		"the archive was cut short":   {producer: cut, answer: id, quote: true, says: "Cannot read"},
		"docker failed":               {producer: good, answer: "fail", quote: true, says: "docker import"},
		"docker failed, nothing made": {producer: good, answer: "fail", rm: "gone", quote: true, says: "docker import"},
		"an answer that is not an id": {producer: good, answer: "garbage", says: "did not answer with an image id"},
		"an answer past its bound":    {producer: good, answer: "flood", says: "more than billet reads"},
		"an export's diagnostics":     {producer: cut, answer: id, says: "not quoted", noQuote: "Cannot read"},
		"an export's import diagnostics": {producer: good, answer: "fail", says: "not quoted",
			noQuote: "a file named in the archive"},
	} {
		t.Run(name, func(t *testing.T) {
			stub, log := stubDockerCLI(t)
			t.Setenv("IMPORT_ANSWER", tc.answer)
			t.Setenv("RM_ANSWER", tc.rm)

			h := hostContainerTools{docker: stub}

			got, err := h.pipeIntoImport(t.Context(), exec.CommandContext(t.Context(), tc.producer), []string{"USER runner"},
				"billet.invalid/d/n:g1", tc.quote)

			calls, rerr := os.ReadFile(log)
			if rerr != nil {
				t.Fatal(rerr)
			}

			removed := strings.Contains(string(calls), "image rm billet.invalid/d/n:g1")

			if tc.says == "" {
				if err != nil || got != id || removed {
					t.Fatalf("answered %q, %v, removed %v; want the id and nothing removed", got, err, removed)
				}

				return
			}

			if err == nil || got != "" || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("answered %q, %v; want no id and an error saying %q", got, err, tc.says)
			}

			if !removed {
				t.Fatalf("what docker may have imported was not removed:\n%s", calls)
			}

			if tc.rm == "gone" && strings.Contains(err.Error(), "was not removed") {
				t.Fatalf("an image docker said it never had was reported unremoved: %v", err)
			}

			if tc.noQuote != "" && strings.Contains(err.Error(), tc.noQuote) {
				t.Fatalf("the error quotes the archive's diagnostics: %v", err)
			}
		})
	}
}

// A REMOVAL'S "No such image: <ref>" IS ABSENCE, and nothing else is: an image a
// container uses is kept, and a daemon that could not be reached says nothing about the
// image, whatever its socket's path says.
func TestAnImageRemovalReadsAbsenceAndNothingElse(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")

	for name, tc := range map[string]struct {
		stderr string
		gone   bool
	}{
		"docker's absence":          {stderr: "Error response from daemon: No such image: x", gone: true},
		"another image's absence":   {stderr: "Error response from daemon: No such image: y"},
		"an image a container uses": {stderr: "Error response from daemon: conflict: unable to remove repository reference \"x\" (must force) - container 0123 is using its referenced image"},
		"an unreachable daemon": {stderr: "Cannot connect to the Docker daemon at unix:///run/No such image: x/docker.sock. " +
			"Is the docker daemon running?"},
		"a socket whose path ends in the words": {stderr: "permission denied while trying to connect to the docker API " +
			"at unix:///run/Error response from daemon: No such image: x"},
		"the CLI's own words": {stderr: "Error: No such image: x", gone: true},
		"the words injected on a line of their own": {stderr: "unable to parse docker host bogus://x\n" +
			"Error: No such image: x"},
	} {
		writeStub(t, stub, "#!/bin/sh\ncat >&2 <<'EOF'\n"+tc.stderr+"\nEOF\nexit 1\n")

		gone, err := (hostContainerTools{docker: stub}).RemoveImage(t.Context(), "x")
		if gone != tc.gone || (err == nil) != tc.gone {
			t.Errorf("%s: answered gone %v, %v", name, gone, err)
		}

		_, err = (hostContainerTools{docker: stub}).Inspect(t.Context(), "x")
		if errors.Is(err, errNoSuchImage) != tc.gone {
			t.Errorf("%s: inspect answered %v", name, err)
		}
	}
}

// A LISTING OF THIS DEPLOYMENT'S IMAGES ANSWERS IDS OR NOTHING: a line that is not one is
// a listing billet cannot read, never a shorter one.
func TestTheImageListingRefusesWhatItCannotRead(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")

	writeStub(t, stub, "#!/bin/sh\necho sha256:"+strings.Repeat("a", 64)+"\necho WARNING: something\n")

	if _, err := (hostContainerTools{docker: stub}).ImagesLabelled(t.Context(), "l", "v"); err == nil {
		t.Fatal("a listing with a line that is not an id was read")
	}

	argv := filepath.Join(dir, "argv")
	writeStub(t, stub, "#!/bin/sh\necho \"$*\" > "+argv+"\necho sha256:"+strings.Repeat("a", 64)+
		"\necho sha256:"+strings.Repeat("a", 64)+"\n")

	ids, err := (hostContainerTools{docker: stub}).ImagesLabelled(t.Context(), "l", "v")
	if err != nil || len(ids) != 1 {
		t.Fatalf("a listing of one image twice answered %v, %v", ids, err)
	}

	// EVERY IMAGE, untagged ones included, by its whole id, and only those of the label.
	asked, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"image ls", "--all", "--no-trunc", "--filter label=l=v", "--format {{.ID}}"} {
		if !strings.Contains(string(asked), want) {
			t.Errorf("the listing asked %q, without %q", asked, want)
		}
	}
}

// AN UNMOUNT OF NOTHING IS NO ERROR, as a mount that failed before it mounted leaves;
// any other failure is.
func TestAnUnmountOfNothingIsNoError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for answer, wantErr := range map[string]bool{
		"umount: /x: not mounted.":    false,
		"umount: /x: target is busy.": true,
		// A PATH HOLDING THE WORDS is not umount saying them.
		"umount: /srv/not mounted/x: target is busy.": true,
		// NOR IS A DIAGNOSTIC CUT where the words fall: what it held is not how it ended.
		"umount: /" + strings.Repeat("a", maxToolStderr-len("umount: /: not mounted.")) + ": not mounted./x: target is busy.": true,
	} {
		writeStub(t, filepath.Join(dir, "umount"), "#!/bin/sh\necho '"+answer+"' >&2\nexit 32\n")

		err := (hostContainerTools{docker: "docker"}).Unmount(t.Context(), "/x")
		if (err != nil) != wantErr {
			t.Errorf("%q answered %v", answer, err)
		}
	}
}

// A DAEMON THAT WILL NOT ANSWER DOES NOT HOLD THE PULL: an import that never ends is
// cut off by the pull's context, and the removal it owes then is bounded too, so the
// mount and the record's lock are released and the image is left to a later sweep.
func TestAnImportADaemonNeverAnswersIsBounded(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")

	// exec, so the kill reaches the sleep itself and no child holds the pipes open. The
	// removal says it started, so the test sees it ran past the import's cancellation.
	started := filepath.Join(dir, "rm-started")
	writeStub(t, stub, "#!/bin/sh\nif [ \"$1\" = image ]; then : > "+started+"; fi\nexec sleep 300\n")

	orig := cleanupWait
	cleanupWait = 300 * time.Millisecond
	t.Cleanup(func() { cleanupWait = orig })

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()

	producer := filepath.Join(dir, "producer")
	writeStub(t, producer, "#!/bin/sh\nhead -c 1024 /dev/zero\n")

	_, err := (hostContainerTools{docker: stub}).pipeIntoImport(ctx, exec.CommandContext(ctx, producer), nil,
		"billet.invalid/d/n:g1", true)
	if err == nil || !strings.Contains(err.Error(), "was not removed") {
		t.Fatalf("an import the daemon never answered said %v", err)
	}

	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("the import held the pull for %s", took)
	}

	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the removal the import owed never ran once the import was cut off: %v", err)
	}
}

// THE CONTAINERS A SWEEP LISTS ARE THIS DEPLOYMENT'S, by the label and value asked, and
// stopped ones too.
func TestTheContainerListingIsByItsLabel(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	argv := filepath.Join(dir, "argv")
	writeStub(t, stub, "#!/bin/sh\necho \"$*\" > "+argv+"\necho billetprobe-x\n")

	names, err := (hostContainerTools{docker: stub}).ContainersLabelled(t.Context(), "l", "v")
	if err != nil || len(names) != 1 || names[0] != "billetprobe-x" {
		t.Fatalf("answered %v, %v", names, err)
	}

	asked, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}

	if got := strings.TrimSpace(string(asked)); got != "ps --all --filter label=l=v --format {{.Names}}" {
		t.Fatalf("the listing asked %q", got)
	}
}
