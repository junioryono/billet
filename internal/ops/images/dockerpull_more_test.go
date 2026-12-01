package images

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/imageaccept"
)

// adjacent reports whether args holds key immediately followed by value.
func adjacent(args []string, key, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == value {
			return true
		}
	}

	return false
}

// THE PULL MOUNTS THE FILE IT UNPACKED, ARCHIVES THE MOUNT, AND UNMOUNTS THE SAME
// DIRECTORY, so a pull that imported the staging directory, or unmounted another path,
// fails here.
func TestThePullActsOnTheImageItUnpacked(t *testing.T) {
	d := newDockerPull(t, "")

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	// THE STAGING AS THE PULL RESOLVED IT, with no link in it.
	staging, err := resolveExisting(d.fixture.staging)
	if err != nil {
		t.Fatal(err)
	}

	f := d.tools
	if filepath.Base(f.mountRaw) != "rootfs.img" || !strings.HasPrefix(f.mountRaw, staging+string(filepath.Separator)) {
		t.Errorf("mounted %q, want the rootfs this pull unpacked under %s", f.mountRaw, staging)
	}

	if f.importRoot != f.mountDir || f.unmountDir != f.mountDir || f.mountDir == "" {
		t.Errorf("mounted on %q, archived %q, unmounted %q: all three must be the one mount", f.mountDir,
			f.importRoot, f.unmountDir)
	}
}

// THE IMPORT IS GIVEN WHAT DOCKER READS BACK AS THE IMAGE'S OWN VALUES. The grammar is
// docker's, measured on docker 29.9.2 (2026-11-30, the record of ADR-037): in a
// double-quoted word a backslash escapes the next character, and `$` must be escaped
// or docker expands it. Literal, so an escape production stops writing fails here
// rather than in a fake that unquotes what it was given.
func TestTheImportIsGivenWhatDockerReadsBack(t *testing.T) {
	d := newDockerPull(t, "")

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	changes := d.tools.importArg.changes
	for _, want := range []string{
		`ENV ODD="a \"quoted\" \$VALUE\\path"`,
		`ENV PATH="/home/runner/.local/bin:/usr/bin:/bin"`,
		`ENV ImageOS="ubuntu24"`,
		`ENV HOME="/home/runner"`,
		`USER runner`,
		`WORKDIR /home/runner/runner`,
		`CMD ["./run.sh"]`,
		`LABEL sh.billet.image.deployment="` + acceptanceDeployment + `"`,
	} {
		if !slices.Contains(changes, want) {
			t.Errorf("the import was not given %s:\n%s", want, strings.Join(changes, "\n"))
		}
	}

	for _, e := range []string{"./var/lib/docker", "./var/lib/containerd", "./boot", "./lost+found"} {
		if !slices.Contains(d.tools.importArg.excludes, e) {
			t.Errorf("the import keeps %s", e)
		}
	}
}

// THE PROBE'S SCRIPT, EXECUTED, says what it found: the runner's version from the
// image's own Runner.Listener, whether the runner account's sudo works, and whether
// ImageOS is set. Run with bash in a directory holding a stand-in Listener, with sudo a
// shell function, so the verdict is the script's and not a canned answer.
func TestTheProbeScriptReportsWhatItFinds(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash on this host")
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(filepath.Join(dir, "bin", "Runner.Listener"),
		[]byte("#!/bin/sh\necho 2.336.0\necho noise\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		sudo    string
		imageOS string
		want    []string
	}{
		"everything there":   {sudo: "0", imageOS: "ubuntu24", want: []string{"runner=2.336.0", "sudo=0", "imageos=1"}},
		"no sudo":            {sudo: "1", imageOS: "ubuntu24", want: []string{"runner=2.336.0", "sudo=1", "imageos=1"}},
		"no hosted variable": {sudo: "0", want: []string{"runner=2.336.0", "sudo=0", "imageos=0"}},
	} {
		cmd := exec.CommandContext(t.Context(), bash, "-c", "sudo() { return "+tc.sudo+"; }\n"+probeScript)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin"}

		if tc.imageOS != "" {
			cmd.Env = append(cmd.Env, "ImageOS="+tc.imageOS)
		}

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: the probe script failed: %v", name, err)
		}

		if got := strings.Split(strings.TrimSpace(string(out)), "\n"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: the probe printed %v, want %v", name, got, tc.want)
		}
	}
}

// THE PROBE RUNS AS THE IMAGE'S OWN USER, with no network and never pulling: run as
// root, sudo would always work and prove nothing. THE COMPLETION RUNS AS ROOT IN ITS
// CONTAINER, with nothing that widens the container's boundary.
func TestTheProbeAndTheCompletionRunWhereTheyMust(t *testing.T) {
	d := newDockerPull(t, "google-chrome", leavingOut)
	d.tools.report = "installed=google-chrome 155.0.8059.84\n"

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	p := d.tools.probeArgs
	if !adjacent(p, "--network", "none") || !adjacent(p, "--pull", "never") || slices.Contains(p, "--user") {
		t.Errorf("the probe ran as %v", p)
	}

	// AND RUNS THE SCRIPT TestTheProbeScriptReportsWhatItFinds EXECUTES, in the image the
	// pull made, as bash.
	if !adjacent(p, "--entrypoint", "/bin/bash") || !adjacent(p, fakeFinalID, "-c") || p[len(p)-1] != probeScript {
		t.Errorf("the probe ran %v", p)
	}

	c := d.tools.completionArgs
	if !adjacent(c, "--user", "0") || !adjacent(c, "--pull", "never") ||
		!adjacent(c, "--entrypoint", "/opt/billet/complete/run") {
		t.Errorf("the completion ran as %v", c)
	}

	for _, a := range c {
		if a == "--privileged" || strings.HasPrefix(a, "--cap-add") || strings.HasPrefix(a, "--security-opt") ||
			strings.HasPrefix(a, "--device") || a == "--network=host" {
			t.Errorf("the completion widened its container with %s: %v", a, c)
		}
	}
}

// WHAT AN EARLIER PULL LEFT IS REMOVED BEFORE ANYTHING IS MOUNTED: its probe and
// completion containers, refusing when one cannot be proved gone, and every image this
// deployment's pulls made that the record does not name. A recorded image is never
// swept.
func TestAPullSweepsWhatAnEarlierPullLeft(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261122060004", time.Now().Add(-24*time.Hour), nil)

	recorded := "sha256:" + strings.Repeat("4", 64)
	orphan := "sha256:" + strings.Repeat("9", 64)
	d.tools.labelledImages = []string{recorded, orphan}
	d.tools.imageLabels = orphanLabels(orphan, "g20261101060001")
	d.tools.leftContainers = map[string][]string{
		labelCompletion: {"billetcomplete-old"}, labelProbe: {"billetprobe-old"},
	}

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	mount := slices.Index(d.tools.calls, "mount")
	for _, want := range []string{"rm billetcomplete", "rm billetprobe", "rmi " + orphan} {
		if i := slices.Index(d.tools.calls, want); i < 0 || i > mount {
			t.Errorf("%q was not done before the mount: %v", want, d.tools.calls)
		}
	}

	if slices.Contains(d.tools.removed, recorded) {
		t.Errorf("the sweep removed the recorded image: %v", d.tools.removed)
	}

	// EVERY LISTING IS THIS DEPLOYMENT'S, by its own label.
	for _, want := range []string{
		"containers " + labelCompletion + "=" + acceptanceDeployment,
		"containers " + labelProbe + "=" + acceptanceDeployment,
		"images " + labelImageDeployment + "=" + acceptanceDeployment,
	} {
		if !slices.Contains(d.tools.listed, want) {
			t.Errorf("the sweep did not list %q: %v", want, d.tools.listed)
		}
	}

	// A LEFTOVER CONTAINER NOT PROVED GONE STOPS THE PULL before it stages anything.
	d = newDockerPull(t, "")
	d.tools.leftContainers = map[string][]string{labelProbe: {"billetprobe-stuck"}}
	d.tools.unremovable = map[string]bool{"billetprobe-stuck": true}

	if err := d.pull(t); err == nil || !strings.Contains(err.Error(), "billetprobe-stuck, left by an earlier pull") {
		t.Fatalf("a stuck leftover answered %v", err)
	}

	if slices.Contains(d.tools.calls, "mount") {
		t.Fatalf("the pull went on past a stuck leftover: %v", d.tools.calls)
	}
}

// EVERY COMMAND THAT CHANGES THE IMAGES TAKES THE RECORD'S LOCK: held by another, each
// waits and gives up when its context ends, having touched nothing.
func TestEveryDockerImageCommandTakesTheRecordsLock(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261115060003", time.Now(), nil)
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	release, err := containerimage.Lock(t.Context(), d.node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})

	for name, run := range map[string]func(context.Context) error{
		"pull": func(ctx context.Context) error {
			return cmdImagesPull(ctx, processEnv(), []string{"--config", d.fixture.cfgPath, "--from",
				d.fixture.from, "--staging-dir", d.fixture.staging, "--skip-signature-verification"})
		},
		"reap": func(ctx context.Context) error {
			return cmdImagesReap(ctx, processEnv(), []string{"--config", d.fixture.cfgPath, "--keep", "1"})
		},
		"unpromote": func(ctx context.Context) error {
			return cmdImagesPromote(ctx, processEnv(), []string{"--config", d.fixture.cfgPath,
				"ubuntu-2404-x64@g20261122060004"}, false)
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		err := run(ctx)

		cancel()

		if err == nil || !strings.Contains(err.Error(), "another billet holds") {
			t.Errorf("%s under a held lock answered %v", name, err)
		}
	}

	if len(d.tools.calls) != 0 {
		t.Fatalf("a command acted while another held the lock: %v", d.tools.calls)
	}

	if got := generationsOf(t, d); len(got) != 2 {
		t.Fatalf("the record changed under a held lock: %v", got)
	}
}

// AN UNPROMOTE WITHDRAWS THE ENTRY FIRST, then removes the image: a bad image a running
// job still uses is withdrawn all the same, and its image is left for a later sweep.
func TestADockerUnpromoteWithdrawsBeforeItRemoves(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261115060003", time.Now(), nil)
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	busy := "sha256:" + strings.Repeat("4", 64)
	d.tools.refusedImages = map[string]bool{busy: true}

	if err := cmdImagesPromote(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath,
		"ubuntu-2404-x64@g20261122060004"}, false); err != nil {
		t.Fatalf("unpromote of a busy image: %v", err)
	}

	newest, found, err := containerimage.Newest(d.node, acceptanceDeployment, "ubuntu-2404-x64")
	if err != nil || !found || newest.Generation != "g20261115060003" {
		t.Fatalf("after the unpromote @verified resolves to %s (%v, %v)", newest.Generation, found, err)
	}

	if !slices.Contains(d.tools.calls, "rmi "+busy) {
		t.Fatalf("the withdrawn image was not asked to go: %v", d.tools.calls)
	}

	// KEPT, AS WITHDRAWN, WHILE DOCKER WILL NOT REMOVE IT; a reap once nothing uses it
	// removes the image and only then its entry.
	if got := generationsOf(t, d); !slices.Equal(got, []string{"g20261115060003", "g20261122060004"}) {
		t.Fatalf("the busy image's entry was dropped before docker removed it: %v", got)
	}

	d.tools.refusedImages = nil

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	if got := generationsOf(t, d); !slices.Equal(got, []string{"g20261115060003"}) || !slices.Contains(d.tools.removed, busy) {
		t.Fatalf("after the reap the record holds %v and docker removed %v", got, d.tools.removed)
	}

	// AND AN IMAGE DOCKER WILL REMOVE IS REMOVED.
	recordDocker(t, d, "g20261129060005", time.Now(), nil)

	if err := cmdImagesPromote(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath,
		"ubuntu-2404-x64@g20261129060005"}, false); err != nil {
		t.Fatal(err)
	}

	if want := "sha256:" + strings.Repeat("5", 64); !slices.Contains(d.tools.removed, want) {
		t.Fatalf("the withdrawn image was not removed: %v", d.tools.removed)
	}
}

// AN IMAGE THE RECORD NAMES AND DOCKER NO LONGER HAS IS ONE EVERY LAUNCH REFUSES, so a
// refresh pulls and `billet check` says so; one docker could not answer about is
// could-not-tell, never current.
func TestAnImageDockerLostIsPulledAgainAndSaid(t *testing.T) {
	built := time.Date(2026, 11, 23, 4, 17, 0, 0, time.UTC)
	gone := "sha256:" + strings.Repeat("4", 64)

	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261123060004", built, nil)
	d.tools.missing = map[string]bool{gone: true}

	pulled := useDockerRefresh(t, refreshManifest(built))

	if err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "--keep", "0"}); err != nil {
		t.Fatalf("images refresh: %v", err)
	}

	if !slices.Equal(*pulled, []string{"ubuntu-2404-x64"}) {
		t.Fatalf("pulled %v, want the image docker lost", *pulled)
	}

	cfg, err := config.Load(d.fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	ReportDockerImages(t.Context(), cli.Env{Stdout: &out}, cfg)

	if !strings.Contains(out.String(), "docker no longer has it") {
		t.Fatalf("the check said %q", out.String())
	}

	// COULD NOT TELL.
	d.tools.missing = nil
	failing := &inspectFailer{fakeTools: d.tools}
	newContainerTools = func() containerTools { return failing }
	*pulled = nil

	err = cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "--keep", "0"})
	if err == nil || !strings.Contains(err.Error(), "could not tell whether docker still has") || len(*pulled) != 0 {
		t.Fatalf("a refresh docker could not answer said %v and pulled %v", err, *pulled)
	}

	out.Reset()
	ReportDockerImages(t.Context(), cli.Env{Stdout: &out}, cfg)

	if !strings.Contains(out.String(), "UNKNOWN whether docker still has it") {
		t.Fatalf("the check said %q", out.String())
	}
}

type inspectFailer struct{ *fakeTools }

func (f *inspectFailer) Inspect(context.Context, string) (imageConfig, error) {
	return imageConfig{}, errors.New("Cannot connect to the Docker daemon")
}

// A REFRESH'S PULL KEEPS TWO IMAGES OF EACH NAME BY DEFAULT, because each is the whole
// toolset; --keep says otherwise.
func TestADockerRefreshKeepsTwoByDefault(t *testing.T) {
	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261101060001", built, nil)
	recordDocker(t, d, "g20261108060002", built, nil)

	useDockerRefresh(t, refreshManifest(built.Add(30*24*time.Hour)))

	refreshDockerPull = func(context.Context, cli.Env, string, string) error {
		recordDocker(t, d, "g20261130060003", built.Add(30*24*time.Hour), nil)

		return nil
	}

	if err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatalf("images refresh: %v", err)
	}

	if got, want := generationsOf(t, d), []string{"g20261108060002", "g20261130060003"}; !slices.Equal(got, want) {
		t.Fatalf("after the refresh the record holds %v, want %v", got, want)
	}
}

// THE REFRESH'S PULL IS A DOCKER NODE'S PULL OF THE BARE NAME, which reaches its own
// refusals: here, the one a pull without root meets.
func TestTheRefreshsPullIsTheDockerPullOfTheName(t *testing.T) {
	d := newDockerPull(t, "")
	pullEUID = func() int { return 1000 }

	err := refreshDockerPull(t.Context(), processEnv(), d.fixture.cfgPath, "ubuntu-2404-x64")
	if err == nil || !strings.Contains(err.Error(), "needs root") {
		t.Fatalf("the refresh's pull answered %v, want the docker pull's refusal", err)
	}
}

// A PULL REFUSES BEFORE IT STAGES what it can already tell: no identity yet, another
// deployment's record, a name no record could hold, and a clock that stepped back
// behind the newest recorded image.
func TestADockerPullRefusesEarlyWhatItCanTell(t *testing.T) {
	for name, tc := range map[string]struct {
		set   func(*testing.T, *dockerPull)
		extra []string
		says  string
	}{
		"no deployment identity": {
			set: func(t *testing.T, d *dockerPull) {
				t.Helper()

				if err := os.RemoveAll(filepath.Join(filepath.Dir(d.fixture.cfgPath), "server")); err != nil {
					t.Fatal(err)
				}
			},
			says: "no deployment identity yet",
		},
		"another deployment's record": {
			set: func(t *testing.T, d *dockerPull) {
				t.Helper()

				if err := containerimage.Add(d.node, "fedcba9876543210", containerimage.Image{
					Name: "ubuntu-2404-x64", Generation: "g20261101060001", ID: "sha256:" + strings.Repeat("1", 64),
					Tag: "x", Machine: hostArch(), BuiltAt: time.Now(), VerifiedAt: time.Now(),
					RunnerVersion: fixtureRunner, GuestContract: "10",
				}); err != nil {
					t.Fatal(err)
				}
			},
			says: "another deployment's",
		},
		"a name no record holds": {extra: []string{"Ubuntu_Bad Name"}, says: "is not an image name"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, "")
			if tc.set != nil {
				tc.set(t, d)
			}

			err := d.pull(t, tc.extra...)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("images pull = %v, want a refusal saying %q", err, tc.says)
			}

			if _, err := os.Stat(d.fixture.staging); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the pull staged something before refusing (%v)", err)
			}
		})
	}

	d := newDockerPull(t, "")
	recordDocker(t, d, "g29991231235959", time.Now(), nil)

	err := d.pull(t)
	if err == nil || !strings.Contains(err.Error(), "is not after ubuntu-2404-x64@g29991231235959") {
		t.Fatalf("a clock behind the newest recorded image answered %v", err)
	}

	if _, err := os.Stat(d.fixture.staging); !errors.Is(err, os.ErrNotExist) || len(d.tools.calls) != 0 {
		t.Fatalf("the pull staged (%v) or acted (%v) under a clock that stepped back", err, d.tools.calls)
	}
}

// THE STAGING GOES BEFORE A COMPLETION, which needs the room the parts and the raw
// image hold.
func TestTheStagingGoesBeforeACompletion(t *testing.T) {
	d := newDockerPull(t, "google-chrome", leavingOut)
	d.tools.report = "installed=google-chrome 155.0.8059.84\n"

	staged := -1
	d.tools.onCompletion = func() {
		entries, err := os.ReadDir(d.fixture.staging)
		if err != nil {
			t.Error(err)
		}

		staged = len(entries)
	}

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	if staged != 0 {
		t.Fatalf("the completion ran with %d entries still staged", staged)
	}
}

// `billet images list` SAYS WHAT THE NODE MADE, newest first, marking the one @verified
// runs, and says when it made none.
func TestADockerListSaysWhatTheNodeMade(t *testing.T) {
	d := newDockerPull(t, "")

	out := capture(t, func() {
		if err := cmdImagesList(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
			t.Fatal(err)
		}
	})

	if !strings.Contains(out, "ubuntu-2404-x64: none made on this node") {
		t.Fatalf("with nothing made the list said %q", out)
	}

	recordDocker(t, d, "g20261115060003", time.Now(), nil)
	recordDocker(t, d, "g20261122060004", time.Now(), map[string]string{"google-chrome": "155.0"})

	out = capture(t, func() {
		if err := cmdImagesList(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
			t.Fatal(err)
		}
	})

	first, second := strings.Index(out, "g20261122060004 (@verified)"), strings.Index(out, "g20261115060003")
	if first < 0 || second < first || !strings.Contains(out, "google-chrome 155.0") ||
		strings.Contains(out, "g20261115060003 (@verified)") {
		t.Fatalf("the list said %q", out)
	}
}

// A FIFO WHERE THE IMAGE'S ENVIRONMENT FILE IS, OR A DEVICE, IS REFUSED, never opened:
// the pull runs as root and must not wait on whatever an image put there. Bounded, so
// a pull that opened it fails here rather than hanging the package.
func TestAFIFOForTheImagesEnvironmentIsRefused(t *testing.T) {
	d := newDockerPull(t, "")
	d.tools.envFIFO = true

	done := make(chan error, 1)

	go func() { done <- d.pull(t) }()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no regular /etc/billet-image-env") {
			t.Fatalf("a FIFO answered %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the pull waited on a FIFO the image put where its environment is")
	}

	if !slices.Contains(d.tools.calls, "unmount") || slices.ContainsFunc(d.tools.calls, func(c string) bool {
		return strings.HasPrefix(c, "import")
	}) {
		t.Fatalf("the pull did %v", d.tools.calls)
	}
}

// A MOUNT THAT WOULD NOT COME DOWN FAILS THE PULL AND KEEPS ITS STAGING: the raw image
// is under it, and removing the tree would walk into the image.
func TestAMountThatWouldNotComeDownFailsThePull(t *testing.T) {
	d := newDockerPull(t, "")
	d.tools.unmountErr = errors.New("umount: target is busy")

	err := d.pull(t)
	if err == nil || !strings.Contains(err.Error(), "may still be mounted") {
		t.Fatalf("a busy mount answered %v", err)
	}

	if got := d.recorded(t); len(got) != 0 {
		t.Fatalf("recorded %+v", got)
	}

	if !slices.Contains(d.tools.removed, d.tools.importArg.tag) {
		t.Fatalf("the image the pull made was not removed: %v", d.tools.calls)
	}

	if _, err := os.Stat(d.tools.mountRaw); err != nil {
		t.Fatalf("the staging under a mount was removed: %v", err)
	}
}

// WHAT THE DEPLOYMENT ACCEPTS IS ASKED AGAIN IMMEDIATELY BEFORE THE RECORD: a
// registration that accepted a component while the image was made means the image
// lacks it, and it is not recorded.
func TestAnAcceptanceThatChangedDuringThePullRecordsNothing(t *testing.T) {
	d := newDockerPull(t, "", leavingOut)
	d.tools.onProbe = func() {
		if err := imageaccept.Write(d.node, acceptanceDeployment, true, []string{"google-chrome"},
			time.Now()); err != nil {
			t.Error(err)
		}
	}

	err := d.pull(t)
	if err == nil || !strings.Contains(err.Error(), "what this deployment accepts changed") {
		t.Fatalf("a changed acceptance answered %v", err)
	}

	if got := d.recorded(t); len(got) != 0 {
		t.Fatalf("recorded %+v", got)
	}
}

// A RECORD WRITE THAT FAILED AFTER IT RECORDED KEEPS THE IMAGE, since the record names
// it and a launch resolves to it; one that recorded nothing removes it.
func TestARecordWriteThatRecordedKeepsItsImage(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded bool
		says     string
	}{
		"failed after it recorded": {recorded: true, says: "may have recorded it, so it is kept"},
		"failed before":            {says: "could not be recorded, so it was removed"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, "")

			orig := recordContainerImage
			t.Cleanup(func() { recordContainerImage = orig })

			recordContainerImage = func(dir, deployment string, img containerimage.Image) error {
				if tc.recorded {
					if err := orig(dir, deployment, img); err != nil {
						return err
					}
				}

				return errors.New("sync the directory: input/output error")
			}

			err := d.pull(t)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("images pull = %v, want %q", err, tc.says)
			}

			kept := !slices.Contains(d.tools.removed, d.tools.importArg.tag)
			if kept != tc.recorded {
				t.Fatalf("the image was kept %v, want %v: %v", kept, tc.recorded, d.tools.calls)
			}
		})
	}
}

// A REAP SWEEPS WHAT A PULL MADE AND NEVER RECORDED too, and keeps every recorded image
// it is told to keep.
func TestADockerReapSweepsUnrecordedImages(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	recorded := "sha256:" + strings.Repeat("4", 64)
	orphan := "sha256:" + strings.Repeat("9", 64)
	newer := "sha256:" + strings.Repeat("8", 64)
	unlabelled := "sha256:" + strings.Repeat("7", 64)
	noGeneration := "sha256:" + strings.Repeat("6", 64)
	otherName := "sha256:" + strings.Repeat("5", 64)
	d.tools.labelledImages = []string{recorded, orphan, newer, unlabelled, noGeneration, otherName}
	d.tools.imageLabels = orphanLabels(orphan, "g20261101060001")
	maps.Copy(d.tools.imageLabels, orphanLabels(newer, "g20261129060000"))
	d.tools.imageLabels[unlabelled] = map[string]string{}
	d.tools.imageLabels[noGeneration] = map[string]string{labelImageName: "ubuntu-2404-x64"}
	d.tools.imageLabels[otherName] = map[string]string{labelImageName: "ubuntu-2404-arm64",
		labelImageGeneration: "g20261101060001"}

	// A DRY RUN SAYS WHAT IT WOULD SWEEP and removes nothing.
	out := capture(t, func() {
		if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "--dry-run"}); err != nil {
			t.Fatal(err)
		}
	})

	if !strings.Contains(out, "would remove "+shortID(orphan)) || len(d.tools.removed) != 0 {
		t.Fatalf("a dry run said %q and removed %v", out, d.tools.removed)
	}

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	// THE OLDER UNRECORDED IMAGE GOES; the recorded one, one NEWER than anything recorded
	// (a state directory restored from before the pull that made it), one whose name or
	// generation cannot be told, and one of a name the record holds nothing of stay.
	if !slices.Equal(d.tools.removed, []string{orphan}) {
		t.Fatalf("the reap removed %v, want the older unrecorded image alone", d.tools.removed)
	}
}

// orphanLabels are the labels a pull of this deployment gives an image of generation.
func orphanLabels(id, generation string) map[string]map[string]string {
	return map[string]map[string]string{id: {
		labelImageDeployment: acceptanceDeployment, labelImageName: "ubuntu-2404-x64", labelImageGeneration: generation,
	}}
}

// A REAP REMOVES WHAT A KILLED PULL'S CONTAINERS PIN, containers first, since docker will
// not remove an image a container uses; a dry run says so and removes neither.
func TestADockerReapRemovesAbandonedContainersBeforeTheirImages(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	orphan := "sha256:" + strings.Repeat("9", 64)
	d.tools.labelledImages = []string{orphan}
	d.tools.imageLabels = orphanLabels(orphan, "g20261101060001")
	d.tools.leftContainers = map[string][]string{labelCompletion: {"billetcomplete-killed"}}

	out := capture(t, func() {
		if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "--dry-run"}); err != nil {
			t.Fatal(err)
		}
	})

	if !strings.Contains(out, "would remove billetcomplete-killed") || slices.Contains(d.tools.calls, "rm billetcomplete") {
		t.Fatalf("a dry run said %q and did %v", out, d.tools.calls)
	}

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	rm, rmi := slices.Index(d.tools.calls, "rm billetcomplete"), slices.Index(d.tools.calls, "rmi "+orphan)
	if rm < 0 || rmi < 0 || rm > rmi {
		t.Fatalf("the reap did %v, want the container removed before the image it pins", d.tools.calls)
	}
}

// WITH NO RECORD AT ALL, ONLY A BASE IS SWEPT: a state directory restored from before
// the first pull holds none, and the image every launch ran is not evidence of anything,
// while a base, left by a first pull killed after its import, is never run.
func TestADockerSweepWithNoRecordRemovesOnlyABase(t *testing.T) {
	d := newDockerPull(t, "")

	orphan := "sha256:" + strings.Repeat("9", 64)
	base := "sha256:" + strings.Repeat("b", 64)
	d.tools.labelledImages = []string{orphan, base}
	d.tools.imageLabels = orphanLabels(orphan, "g20261101060001")
	maps.Copy(d.tools.imageLabels, orphanLabels(base, "g20261101060001"))
	d.tools.imageLabels[base][labelImageBase] = "true"

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(d.tools.removed, []string{base}) {
		t.Fatalf("a node with no record removed %v, want the base alone", d.tools.removed)
	}
}

// A REAP OF ONE NAME REMOVES ONLY THAT NAME'S WITHDRAWN IMAGES, as it reaps only that
// name's others.
func TestAReapOfOneNameLeavesAnothersWithdrawnImages(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261115060003", time.Now(), nil)
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	other := containerimage.Image{
		Name: "ubuntu-2404-other", Generation: "g20261122060007", ID: "sha256:" + strings.Repeat("7", 64),
		Tag: "billet.invalid/x/ubuntu-2404-other:g20261122060007", Machine: hostArch(), BuiltAt: time.Now(),
		VerifiedAt: time.Now(), RunnerVersion: fixtureRunner, GuestContract: "10",
	}
	if err := containerimage.Add(d.node, acceptanceDeployment, other); err != nil {
		t.Fatal(err)
	}

	for _, w := range [][2]string{{"ubuntu-2404-x64", "g20261122060004"}, {"ubuntu-2404-other", "g20261122060007"}} {
		if err := containerimage.Withdraw(d.node, acceptanceDeployment, w[0], w[1]); err != nil {
			t.Fatal(err)
		}
	}

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath, "ubuntu-2404-x64"}); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(d.tools.removed, "sha256:"+strings.Repeat("4", 64)) || slices.Contains(d.tools.removed, other.ID) {
		t.Fatalf("a reap of ubuntu-2404-x64 removed %v", d.tools.removed)
	}
}

// A COMPLETION'S BASE THAT COULD NOT BE REMOVED IS SWEPT LATER, though it shares its
// generation with the completed image the record names: a base is never recorded, so
// its generation is no evidence of a restore. An unlabelled image of that generation is.
func TestABaseLeftByACompletionIsSweptLater(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	base := "sha256:" + strings.Repeat("b", 64)
	twin := "sha256:" + strings.Repeat("c", 64)
	d.tools.labelledImages = []string{base, twin}
	d.tools.imageLabels = orphanLabels(base, "g20261122060004")
	d.tools.imageLabels[base][labelImageBase] = "true"
	maps.Copy(d.tools.imageLabels, orphanLabels(twin, "g20261122060004"))

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(d.tools.removed, []string{base}) {
		t.Fatalf("the reap removed %v, want the base alone", d.tools.removed)
	}
}

// AND THE PULL MARKS ITS BASE so: the import a completion starts from carries the base
// label, and the completed image does not.
func TestACompletionsBaseIsLabelledAsOne(t *testing.T) {
	d := newDockerPull(t, "google-chrome", leavingOut)
	d.tools.report = "installed=google-chrome 155.0.8059.84\n"

	if err := d.pull(t); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(d.tools.changes[fakeBaseID], `LABEL `+labelImageBase+`="true"`) {
		t.Fatalf("the base was imported without its label: %v", d.tools.changes[fakeBaseID])
	}

	if slices.ContainsFunc(d.tools.changes[fakeFinalID], func(c string) bool { return strings.Contains(c, labelImageBase) }) {
		t.Fatalf("the completed image carries the base's label: %v", d.tools.changes[fakeFinalID])
	}
}

// A BASE LEFT BY THE COMPLETION OF A GENERATION SINCE WITHDRAWN IS STILL SWEPT: the
// record no longer holds that generation, and the base's own label is the evidence.
func TestABaseOfAWithdrawnGenerationIsSwept(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261115060003", time.Now(), nil)

	base := "sha256:" + strings.Repeat("b", 64)
	d.tools.labelledImages = []string{base}
	d.tools.imageLabels = orphanLabels(base, "g20261122060004")
	d.tools.imageLabels[base][labelImageBase] = "true"

	if err := cmdImagesReap(t.Context(), processEnv(), []string{"--config", d.fixture.cfgPath}); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(d.tools.removed, []string{base}) {
		t.Fatalf("the reap removed %v, want the base", d.tools.removed)
	}
}

// A MOUNT IS RECORDED BEFORE IT IS TAKEN AND FORGOTTEN ONLY ONCE IT IS DOWN: the fake
// checks the record as it mounts, and a mount that would not come down keeps it.
func TestAPullRecordsItsMountUntilItIsDown(t *testing.T) {
	d := newDockerPull(t, "")
	d.tools.stateDir = d.node

	if err := d.pull(t); err != nil {
		t.Fatal(err)
	}

	if _, found, err := containerimage.PendingMount(d.tools.stateDir); found || err != nil {
		t.Fatalf("a mount proved down is still recorded: %v, %v", found, err)
	}

	d = newDockerPull(t, "")
	d.tools.stateDir = d.node
	d.tools.unmountErr = errors.New("umount: target is busy")

	if err := d.pull(t); err == nil {
		t.Fatal("a pull whose mount would not come down succeeded")
	}

	if got, found, err := containerimage.PendingMount(d.tools.stateDir); !found || err != nil || got.Point != d.tools.mountDir {
		t.Fatalf("a mount that would not come down is recorded as %q, %v, %v", got, found, err)
	}
}

// A MOUNT A KILLED PULL LEFT IS TAKEN DOWN BY THE NEXT REAP, and its record with it; a
// dry run only says so, and one that will not come down keeps its record.
func TestAReapTakesDownTheMountAKilledPullLeft(t *testing.T) {
	d := newDockerPull(t, "")
	recordDocker(t, d, "g20261122060004", time.Now(), nil)

	left := filepath.Join(t.TempDir(), "pull-123", "rootfs")

	if err := containerimage.RecordMount(d.node, leftHere(left)); err != nil {
		t.Fatal(err)
	}

	reap := func(args ...string) {
		t.Helper()

		if err := cmdImagesReap(t.Context(), processEnv(), append([]string{"--config", d.fixture.cfgPath}, args...)); err != nil {
			t.Fatal(err)
		}
	}

	reap("--dry-run")

	if d.tools.reclaimed != "" {
		t.Fatalf("a dry run took down %s", d.tools.reclaimed)
	}

	d.tools.reclaimErr = errors.New("umount: target is busy")
	reap()

	if _, found, err := containerimage.PendingMount(d.node); !found || err != nil {
		t.Fatalf("a mount that would not come down lost its record: %v", err)
	}

	d.tools.reclaimErr = nil
	reap()

	if d.tools.reclaimed != left {
		t.Fatalf("the reap took down %q, want %q", d.tools.reclaimed, left)
	}

	if _, found, err := containerimage.PendingMount(d.node); found || err != nil {
		t.Fatalf("a mount taken down is still recorded: %v, %v", found, err)
	}
}

// A PULL GOES NO FURTHER WHILE A RECORDED MOUNT STANDS, or while its record cannot be
// read: its own mount would replace the record and lose the one it names. Nothing is
// fetched or mounted, and the record still names the old mount.
func TestAPullGoesNoFurtherWhileARecordedMountStands(t *testing.T) {
	d := newDockerPull(t, "")

	left := filepath.Join(t.TempDir(), "pull-123", "rootfs")

	if err := containerimage.RecordMount(d.node, leftHere(left)); err != nil {
		t.Fatal(err)
	}

	d.tools.reclaimErr = errors.New("umount: target is busy")

	err := d.pull(t)
	if err == nil || !strings.Contains(err.Error(), left) || !strings.Contains(err.Error(), "may still be mounted") {
		t.Fatalf("a pull over a mount that would not come down answered %v", err)
	}

	if slices.Contains(d.tools.calls, "mount") {
		t.Fatalf("the pull mounted anyway: %v", d.tools.calls)
	}

	if got, found, err := containerimage.PendingMount(d.node); got.Point != left || !found || err != nil {
		t.Fatalf("the record names %q, %v, %v, want the old mount", got, found, err)
	}

	if err := os.WriteFile(filepath.Join(d.node, containerimage.MountName), []byte("/etc\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d.tools.reclaimErr = nil
	d.tools.reclaimed = ""

	err = d.pull(t)
	if err == nil || !strings.Contains(err.Error(), "could not tell whether a pull left its mount") {
		t.Fatalf("a pull over a record it cannot read answered %v", err)
	}

	if d.tools.reclaimed != "" || slices.Contains(d.tools.calls, "mount") {
		t.Fatalf("a record naming /etc was acted on: reclaimed %q, calls %v", d.tools.reclaimed, d.tools.calls)
	}

	if err := containerimage.RecordMount(d.node, leftHere(left)); err != nil {
		t.Fatal(err)
	}

	if err := d.pull(t); err != nil {
		t.Fatal(err)
	}

	if d.tools.reclaimed != left {
		t.Fatalf("the pull took down %q, want %q", d.tools.reclaimed, left)
	}
}

// A RELATIVE --staging-dir IS RESOLVED BEFORE ANYTHING IS FETCHED, so the mount's
// record, which refuses a relative path, names an absolute one.
func TestADockerPullResolvesARelativeStagingDirectory(t *testing.T) {
	d := newDockerPull(t, "")
	d.tools.stateDir = d.node

	// THROUGH A LINK TOO, to a staging not made yet: the record names the path the link
	// leads to, as mount(8) does, and nothing is made before the pull is sure to run.
	parent, err := filepath.EvalSymlinks(filepath.Dir(d.fixture.staging))
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "staging-link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}

	t.Chdir(filepath.Dir(link))

	if err := d.pull(t, "--staging-dir", filepath.Join(filepath.Base(link), filepath.Base(d.fixture.staging))); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(parent, filepath.Base(d.fixture.staging)) + string(filepath.Separator)
	if !strings.HasPrefix(d.tools.mountDir, want) {
		t.Fatalf("the pull mounted at %q, want under %q", d.tools.mountDir, want)
	}
}

// A MOUNT TAKEN ELSEWHERE IS JUDGED BY WHERE: one taken before this boot went with it,
// and its record is cleared without asking anything to unmount; one taken in this boot
// in another mount namespace, out of this process's reach, keeps its record and stops
// the pull, saying what the operator can do, since nothing seen from here proves it
// gone.
func TestAMountTakenElsewhereIsJudgedByWhere(t *testing.T) {
	left := filepath.Join(t.TempDir(), "pull-123", "rootfs")

	for name, tc := range map[string]struct {
		mount   containerimage.Mount
		cleared bool
	}{
		"another boot": {
			mount:   containerimage.Mount{Point: left, Boot: "11111111-2222-3333-4444-555555555555", Namespace: hereNamespace},
			cleared: true,
		},
		"another namespace": {
			mount: containerimage.Mount{Point: left, Boot: hereBoot, Namespace: "mnt:[4026532999]"},
		},
	} {
		d := newDockerPull(t, "")

		if err := containerimage.RecordMount(d.node, tc.mount); err != nil {
			t.Fatal(err)
		}

		// THROUGH A REAP, which takes no mount of its own, so the record's fate is the
		// judgement's alone.
		out := &bytes.Buffer{}
		env := processEnv()
		env.Stdout = out

		err := cmdImagesReap(t.Context(), env, []string{"--config", d.fixture.cfgPath})
		if err == nil && !tc.cleared {
			err = errors.New(out.String())
		}

		_, found, rerr := containerimage.PendingMount(d.node)
		if rerr != nil {
			t.Fatal(rerr)
		}

		if tc.cleared {
			if err != nil || found || !strings.Contains(out.String(), "went with the boot it was taken in") {
				t.Errorf("%s: the reap answered %v, %q, with the record still there %v", name, err, out, found)
			}
		} else if err == nil || !found || !strings.Contains(err.Error(), "cannot be told from here") ||
			!strings.Contains(err.Error(), "run `sudo billet images reap` from a shell on the host") {
			t.Errorf("%s: the pull answered %v, the record kept %v", name, err, found)
		}

		if d.tools.reclaimed != "" {
			t.Errorf("%s: a mount taken elsewhere was taken down here", name)
		}
	}
}

// A STAGING THROUGH A LINK TO NOTHING is refused before anything is done, never kept
// with the link in it; a part still to be made under real directories is kept as it is.
func TestAStagingThroughALinkToNothingIsRefused(t *testing.T) {
	dir := t.TempDir()

	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := resolveExisting(filepath.Join(base, "a", "b")); err != nil || got != filepath.Join(base, "a", "b") {
		t.Fatalf("a staging still to be made resolved as %q, %v", got, err)
	}

	if err := os.Symlink(filepath.Join(base, "missing"), filepath.Join(base, "dangling")); err != nil {
		t.Fatal(err)
	}

	if got, err := resolveExisting(filepath.Join(base, "dangling", "new")); err == nil {
		t.Fatalf("a staging through a link to nothing resolved as %q", got)
	}

	d := newDockerPull(t, "")

	err = d.pull(t, "--staging-dir", filepath.Join(base, "dangling", "new"))
	if err == nil || !strings.Contains(err.Error(), "a link to something that is not there") {
		t.Fatalf("a pull through a link to nothing answered %v", err)
	}

	if len(d.tools.calls) != 0 {
		t.Fatalf("the pull acted before refusing: %v", d.tools.calls)
	}
}

// A PART MADE WHILE THE STAGING IS RESOLVED resolves, and an answer about a part other
// than "not there" is never read as a part still to be made.
func TestAStagingResolvesThroughAPartMadeMeanwhile(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	staging := filepath.Join(base, "staging")
	resolve, lstat := resolveLinks, lstatPath

	t.Cleanup(func() { resolveLinks, lstatPath = resolve, lstat })

	// Made between the first resolve and the look at it.
	lstatPath = func(path string) (os.FileInfo, error) {
		if path == staging {
			if err := os.Mkdir(staging, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
		}

		return lstat(path)
	}

	if got, err := resolveExisting(staging); err != nil || got != staging {
		t.Fatalf("a staging made meanwhile resolved as %q, %v", got, err)
	}

	lstatPath = func(path string) (os.FileInfo, error) {
		if path == filepath.Join(base, "unreadable") {
			return nil, fs.ErrPermission
		}

		return lstat(path)
	}

	if got, err := resolveExisting(filepath.Join(base, "unreadable", "staging")); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("a part that could not be read resolved as %q, %v", got, err)
	}

	// A LINK WHOSE TARGET COULD NOT BE READ on the second look is not a link to nothing.
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "target"), link); err != nil {
		t.Fatal(err)
	}

	lstatPath = lstat
	looks := 0
	resolveLinks = func(path string) (string, error) {
		if path == link {
			looks++
			if looks > 1 {
				return "", fs.ErrPermission
			}
		}

		return resolve(path)
	}

	if got, err := resolveExisting(link); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("a link whose target could not be read resolved as %q, %v", got, err)
	}

	// A PARENT MADE A LINK MEANWHILE, to a place where the rest is a link already: the
	// answer is worked out again, and keeps no link.
	resolveLinks = resolve
	target, final := filepath.Join(base, "target2"), filepath.Join(base, "final")

	for _, dir := range []string{target, final} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(final, filepath.Join(target, "staging")); err != nil {
		t.Fatal(err)
	}

	parent := filepath.Join(base, "new")
	lstatPath = func(path string) (os.FileInfo, error) {
		if path == parent {
			if _, err := lstat(parent); errors.Is(err, fs.ErrNotExist) {
				if err := os.Symlink(target, parent); err != nil {
					return nil, err
				}
			}
		}

		return lstat(path)
	}

	if got, err := resolveExisting(filepath.Join(parent, "staging")); err != nil || got != final {
		t.Fatalf("a staging whose parent became a link meanwhile resolved as %q, %v, want %q", got, err, final)
	}
}
