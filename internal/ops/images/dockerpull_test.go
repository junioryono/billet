package images

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/durablefile"
)

const (
	fakeBaseID  = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	fakeFinalID = "sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeTools stands in for mount(8), tar and the docker CLI: it records what it was
// asked, in order, and answers as the test scripts it. Its Inspect reads the changes
// back as docker's Dockerfile parser does, so it cannot tell whether production quoted
// a value as docker reads it: the literal --change strings are asserted against the
// grammar measured on a real docker (TestTheImportIsGivenWhatDockerReadsBack), and
// inspectEdit makes docker disagree with what was asked.
type fakeTools struct {
	t *testing.T

	calls []string

	// imageEnv is what the mounted image's /etc/billet-image-env holds.
	imageEnv string
	// completedEnv is what the completed container's holds.
	completedEnv string
	// report is what the completer writes, or "" for nothing.
	report string
	// probeOut is what the probe prints.
	probeOut string
	// probeErr fails the probe's run.
	probeErr error
	// importErr fails every import.
	importErr error
	// completionHangs makes the completion's run wait for its bound.
	completionHangs bool
	// onCompletion runs when the completion container is run, and onProbe when the
	// probe is.
	onCompletion, onProbe func()
	// envFIFO puts a FIFO where the image's environment file is.
	envFIFO bool
	// unmountErr fails every unmount.
	unmountErr error
	// stateDir, when set, is where a mount must be recorded before it is taken.
	stateDir string
	// reclaimed is the recorded mount a reclaim was asked to take down, and reclaimErr
	// fails it.
	reclaimed  string
	reclaimErr error
	// inspectEdit changes what docker reads back, as a CLI that read a change
	// differently would.
	inspectEdit func(*imageConfig)
	// missing are image ids docker no longer has.
	missing map[string]bool
	// leftContainers are the containers an earlier pull left, by label.
	leftContainers map[string][]string
	// unremovable are containers never proved gone, and refusedImages images docker
	// will not remove.
	unremovable   map[string]bool
	refusedImages map[string]bool
	// labelledImages are the image ids docker lists as this deployment's, and
	// imageLabels what Inspect answers as an image's labels where the pull made none.
	labelledImages []string
	imageLabels    map[string]map[string]string
	// listed is every listing asked for, with its label and value.
	listed []string

	// What the host was asked to act on.
	mountRaw, mountDir, importRoot, unmountDir string

	changes   map[string][]string // by image id
	removed   []string
	importArg struct {
		excludes, changes []string
		tag               string
	}
	completionArgs []string
	probeArgs      []string
}

func (f *fakeTools) MountReadOnly(_ context.Context, raw, dir string) error {
	f.calls = append(f.calls, "mount")
	f.mountRaw, f.mountDir = raw, dir

	if f.stateDir != "" {
		if got, found, err := containerimage.PendingMount(f.stateDir); err != nil || !found || got.Point != dir {
			f.t.Errorf("mounted %s with its record answering %q, %v, %v", dir, got, found, err)
		}
	}

	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o700); err != nil {
		return err
	}

	if f.envFIFO {
		return syscall.Mkfifo(filepath.Join(dir, imageEnvPath), 0o600)
	}

	return os.WriteFile(filepath.Join(dir, imageEnvPath), []byte(f.imageEnv), 0o600)
}

func (f *fakeTools) ReclaimMount(mnt string) error {
	f.calls = append(f.calls, "reclaim")
	f.reclaimed = mnt

	return f.reclaimErr
}

func (f *fakeTools) Unmount(_ context.Context, dir string) error {
	f.calls = append(f.calls, "unmount")
	f.unmountDir = dir

	if f.unmountErr != nil {
		return f.unmountErr
	}

	return os.RemoveAll(filepath.Join(dir, "etc"))
}

func (f *fakeTools) Import(_ context.Context, root string, excludes, changes []string, tag string) (string, error) {
	f.calls = append(f.calls, "import "+tag)
	f.importArg.excludes, f.importArg.tag, f.importArg.changes = excludes, tag, changes
	f.importRoot = root

	if f.importErr != nil {
		return "", f.importErr
	}

	f.changes[fakeBaseID] = changes

	return fakeBaseID, nil
}

func (f *fakeTools) ExportImport(_ context.Context, container string, changes []string, tag string) (string, error) {
	f.calls = append(f.calls, "export-import "+container+" "+tag)
	f.changes[fakeFinalID] = changes

	return fakeFinalID, nil
}

// Inspect reads the changes as docker's Dockerfile parser does: ENV and LABEL take a
// double-quoted word whose backslash escapes the next character.
func (f *fakeTools) Inspect(_ context.Context, id string) (imageConfig, error) {
	f.calls = append(f.calls, "inspect "+id)

	if f.missing[id] {
		return imageConfig{}, fmt.Errorf("docker image inspect %s: %w", id, errNoSuchImage)
	}

	cfg := imageConfig{Labels: map[string]string{}}
	for k, v := range f.imageLabels[id] {
		cfg.Labels[k] = v
	}

	unquote := func(v string) string {
		v = strings.TrimSuffix(strings.TrimPrefix(v, `"`), `"`)

		var b strings.Builder

		for i := 0; i < len(v); i++ {
			if v[i] == '\\' && i+1 < len(v) {
				i++
			}

			b.WriteByte(v[i])
		}

		return b.String()
	}

	for _, c := range f.changes[id] {
		switch {
		case strings.HasPrefix(c, "ENV "):
			k, v, _ := strings.Cut(strings.TrimPrefix(c, "ENV "), "=")
			cfg.Env = append(cfg.Env, k+"="+unquote(v))
		case strings.HasPrefix(c, "LABEL "):
			k, v, _ := strings.Cut(strings.TrimPrefix(c, "LABEL "), "=")
			cfg.Labels[k] = unquote(v)
		case strings.HasPrefix(c, "USER "):
			cfg.User = strings.TrimPrefix(c, "USER ")
		case strings.HasPrefix(c, "WORKDIR "):
			cfg.WorkingDir = strings.TrimPrefix(c, "WORKDIR ")
		case c == `CMD ["./run.sh"]`:
			cfg.Cmd = []string{"./run.sh"}
		}
	}

	if f.inspectEdit != nil {
		f.inspectEdit(&cfg)
	}

	return cfg, nil
}

func (f *fakeTools) Run(ctx context.Context, args []string, _ int64) ([]byte, error) {
	name := args[slices.Index(args, "--name")+1]

	if strings.HasPrefix(name, "billetcomplete-") {
		f.calls = append(f.calls, "run-completion")
		f.completionArgs = args

		if f.onCompletion != nil {
			f.onCompletion()
		}

		if f.completionHangs {
			<-ctx.Done()

			return nil, ctx.Err()
		}

		for i, a := range args {
			if a == "-v" {
				dir, _, _ := strings.Cut(args[i+1], ":")
				if f.report != "" {
					if err := os.WriteFile(filepath.Join(dir, "report"), []byte(f.report), 0o600); err != nil {
						f.t.Error(err)
					}
				}
			}
		}

		return nil, errors.New("exit status 1, which decides nothing")
	}

	f.calls = append(f.calls, "run-probe")
	f.probeArgs = args

	if f.onProbe != nil {
		f.onProbe()
	}

	return []byte(f.probeOut), f.probeErr
}

func (f *fakeTools) CopyOut(_ context.Context, container, path string, _ int64) ([]byte, error) {
	f.calls = append(f.calls, "copy "+container+":"+path)

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: filepath.Base(path), Typeflag: tar.TypeReg, Mode: 0o644,
		Size: int64(len(f.completedEnv))}); err != nil {
		return nil, err
	}

	if _, err := tw.Write([]byte(f.completedEnv)); err != nil {
		return nil, err
	}

	return buf.Bytes(), tw.Close()
}

func (f *fakeTools) RemoveContainer(_ context.Context, name string) (bool, error) {
	f.calls = append(f.calls, "rm "+prefixOf(name))

	return !f.unremovable[name], nil
}

func (f *fakeTools) RemoveImage(_ context.Context, ref string) (bool, error) {
	f.calls = append(f.calls, "rmi "+ref)

	if f.refusedImages[ref] {
		return false, errors.New("conflict: unable to remove repository reference (must force) - " +
			"container 0123 is using its referenced image")
	}

	f.removed = append(f.removed, ref)

	return true, nil
}

func (f *fakeTools) ContainersLabelled(_ context.Context, label, value string) ([]string, error) {
	f.listed = append(f.listed, "containers "+label+"="+value)

	return f.leftContainers[label], nil
}

func (f *fakeTools) ImagesLabelled(_ context.Context, label, value string) ([]string, error) {
	f.listed = append(f.listed, "images "+label+"="+value)

	return f.labelledImages, nil
}

func prefixOf(name string) string {
	p, _, _ := strings.Cut(name, "-")

	return p
}

const fakeImageEnv = "ImageOS=ubuntu24\nImageVersion=20261123.1\nPATH=/home/runner/.local/bin:/usr/bin:/bin\n" +
	"JAVA_HOME_21_X64=/usr/lib/jvm/temurin-21-jdk-amd64\nODD=a \"quoted\" $VALUE\\path\n"

// dockerPull is a sideloaded pull on a Docker node, with the host's tools replaced.
type dockerPull struct {
	fixture *pullFixture
	tools   *fakeTools
	node    string
}

func newDockerPull(t *testing.T, accept string, opts ...fixtureOption) *dockerPull {
	t.Helper()

	fixture := newPullFixture(t, opts...)
	if fixture.manifest.RootfsMultipart != nil {
		part := fixture.manifest.RootfsMultipart.Parts[0].Name
		writeAsset(t, filepath.Join(fixture.from, part), []byte("a root filesystem, for the purposes of this test"))
	}

	dir := filepath.Dir(fixture.cfgPath)
	arch, _ := config.HostArch(runtime.GOARCH)

	body := fmt.Sprintf(`server:
  listen: 127.0.0.1:7717
  state_dir: %s
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 1
  private_key_path: %s
node:
  server_addr: 127.0.0.1:7717
  provider: docker
  state_dir: %s
tiers:
  - label: billet-4vcpu-ubuntu-2404
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ubuntu-2404-x64@verified
    arch: %s
    trust: trusted
    runner_group: ci
    workflows:
      - acme/app/.github/workflows/ci.yml@refs/heads/main
images:
  accept: [%s]
`, filepath.Join(dir, "server"), filepath.Join(dir, "app.pem"), filepath.Join(dir, "node"), arch, accept)

	if err := os.WriteFile(fixture.cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	usePullSeams(t, fixture.publisher, durablefile.Installer{}, currentRunner)
	useMountOrigin(t, hereBoot, hereNamespace, false)

	tools := &fakeTools{
		t: t, imageEnv: fakeImageEnv, completedEnv: fakeImageEnv + "CHROME_BIN=/usr/bin/google-chrome\n",
		probeOut: "runner=" + fixtureRunner + "\nsudo=0\nimageos=1\n", changes: map[string][]string{},
	}

	newTools, euid, goos := newContainerTools, pullEUID, pullGOOS
	t.Cleanup(func() { newContainerTools, pullEUID, pullGOOS = newTools, euid, goos })

	newContainerTools = func() containerTools { return tools }
	pullEUID = func() int { return 0 }
	pullGOOS = "linux"

	return &dockerPull{fixture: fixture, tools: tools, node: filepath.Join(dir, "node")}
}

func (d *dockerPull) pull(t *testing.T, extra ...string) error {
	t.Helper()

	args := []string{
		"--config", d.fixture.cfgPath,
		"--from", d.fixture.from,
		"--staging-dir", d.fixture.staging,
		"--skip-signature-verification",
		"--completion-wait", "1m",
	}

	return cmdImagesPull(t.Context(), processEnv(), append(args, extra...))
}

func (d *dockerPull) recorded(t *testing.T) []containerimage.Image {
	t.Helper()

	rec, ok, err := containerimage.Read(d.node)
	if err != nil {
		t.Fatal(err)
	}

	if !ok {
		return nil
	}

	return rec.Images
}

// A PULL ON A DOCKER NODE MAKES A CONTAINER OF THE PUBLISHED IMAGE (ADR-037): mounted,
// imported with the hosted environment, the runner's account and directory, unmounted,
// read back, proved by a container that runs its runner, and only then recorded, so a
// launch never resolves to an image that was not proved.
func TestADockerPullMakesProvesAndRecordsTheImage(t *testing.T) {
	d := newDockerPull(t, "")

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	want := []string{"mount", "import " + d.tools.importArg.tag, "unmount", "inspect " + fakeBaseID,
		"run-probe", "rm billetprobe"}
	if !slices.Equal(d.tools.calls, want) {
		t.Fatalf("the pull did %v, want %v", d.tools.calls, want)
	}

	images := d.recorded(t)
	if len(images) != 1 {
		t.Fatalf("recorded %+v, want one image", images)
	}

	img := images[0]
	if img.Name != "ubuntu-2404-x64" || img.ID != fakeBaseID || img.RunnerVersion != fixtureRunner ||
		img.Tag != d.tools.importArg.tag || img.Machine != hostArch() ||
		!img.BuiltAt.Equal(d.fixture.manifest.BuiltAt) {
		t.Fatalf("recorded %+v", img)
	}

	if !strings.HasPrefix(img.Tag, "billet.invalid/"+acceptanceDeployment+"/ubuntu-2404-x64:g") {
		t.Fatalf("the image is tagged %q, under a registry that never resolves, by deployment", img.Tag)
	}

	for _, e := range []string{"./var/lib/docker", "./var/lib/containerd"} {
		if !slices.Contains(d.tools.importArg.excludes, e) {
			t.Errorf("the import keeps %s, which a container without a daemon cannot use", e)
		}
	}

	// THE ENVIRONMENT IS THE IMAGE'S, EXACTLY, quotes, dollar signs and backslashes
	// included, and the account a job is not a login of.
	cfg, err := d.tools.Inspect(t.Context(), fakeBaseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"ImageOS=ubuntu24", `ODD=a "quoted" $VALUE\path`, "HOME=/home/runner",
		"USER=runner", "JAVA_HOME_21_X64=/usr/lib/jvm/temurin-21-jdk-amd64"} {
		if !slices.Contains(cfg.Env, kv) {
			t.Errorf("the image's environment lacks %q: %v", kv, cfg.Env)
		}
	}

	if cfg.Labels[labelImageDeployment] != acceptanceDeployment || cfg.Labels["sh.billet.owner"] != "" {
		t.Errorf("the image's labels are %v: it names its deployment, and never the label the node "+
			"lists its jobs by", cfg.Labels)
	}

	// THE PROBE RUNS WITH NO NETWORK, NEVER PULLS, AND IS NOT A JOB.
	for _, arg := range []string{"--network", "none", "--pull", "never"} {
		if !slices.Contains(d.tools.probeArgs, arg) {
			t.Errorf("the probe ran without %s: %v", arg, d.tools.probeArgs)
		}
	}

	if slices.ContainsFunc(d.tools.probeArgs, func(a string) bool { return strings.Contains(a, "sh.billet.owner") }) {
		t.Errorf("the probe carries the label the node lists its jobs by: %v", d.tools.probeArgs)
	}
}

// A PULL THAT CANNOT PROVE THE IMAGE KEEPS NOTHING: every image it made is removed and
// nothing is recorded, so a launch still resolves to what it did before.
func TestADockerPullThatCannotProveTheImageKeepsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*fakeTools)
		says string
	}{
		"no ImageOS": {
			set:  func(f *fakeTools) { f.imageEnv = "PATH=/usr/bin\n" },
			says: "names no ImageOS",
		},
		"a line that is not NAME=VALUE": {
			set:  func(f *fakeTools) { f.imageEnv = "ImageOS=ubuntu24\nnot a variable\n" },
			says: "line 2 of the image's environment is not NAME=VALUE",
		},
		"an import that failed": {
			set:  func(f *fakeTools) { f.importErr = errors.New("tar: short read") },
			says: "could not be imported",
		},
		"an image read back as another user": {
			set:  func(f *fakeTools) { f.inspectEdit = func(c *imageConfig) { c.User = "root" } },
			says: "does not run as the runner account",
		},
		"an image read back without a variable": {
			set: func(f *fakeTools) {
				f.inspectEdit = func(c *imageConfig) {
					c.Env = slices.DeleteFunc(c.Env, func(kv string) bool { return strings.HasPrefix(kv, "JAVA_HOME_21_X64=") })
				}
			},
			says: "does not carry JAVA_HOME_21_X64",
		},
		"an image read back without its label": {
			set:  func(f *fakeTools) { f.inspectEdit = func(c *imageConfig) { delete(c.Labels, labelImageGeneration) } },
			says: "does not carry the label " + labelImageGeneration,
		},
		"an image read back in another directory": {
			set:  func(f *fakeTools) { f.inspectEdit = func(c *imageConfig) { c.WorkingDir = "/" } },
			says: "does not start in the runner's directory",
		},
		"an image read back with another command": {
			set:  func(f *fakeTools) { f.inspectEdit = func(c *imageConfig) { c.Cmd = []string{"/bin/bash"} } },
			says: "does not run the runner by default",
		},
		"another runner": {
			set:  func(f *fakeTools) { f.probeOut = "runner=2.300.0\nsudo=0\nimageos=1\n" },
			says: "did not answer as " + fixtureRunner,
		},
		"no sudo": {
			set:  func(f *fakeTools) { f.probeOut = "runner=" + fixtureRunner + "\nsudo=1\nimageos=1\n" },
			says: "sudo does not work",
		},
		"no hosted environment": {
			set:  func(f *fakeTools) { f.probeOut = "runner=" + fixtureRunner + "\nsudo=0\nimageos=0\n" },
			says: "does not see ImageOS",
		},
		"a probe that did not run": {
			set:  func(f *fakeTools) { f.probeErr = errors.New("exit status 125") },
			says: "probe did not run",
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, "")
			tc.set(d.tools)

			err := d.pull(t)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("images pull = %v, want a refusal saying %q", err, tc.says)
			}

			if got := d.recorded(t); len(got) != 0 {
				t.Fatalf("recorded %+v after a refusal", got)
			}

			if slices.Contains(d.tools.calls, "mount") && !slices.Contains(d.tools.calls, "unmount") {
				t.Fatalf("the image was left mounted: %v", d.tools.calls)
			}

			if slices.ContainsFunc(d.tools.calls, func(c string) bool { return strings.HasPrefix(c, "inspect") }) &&
				!slices.Contains(d.tools.removed, d.tools.importArg.tag) {
				t.Fatalf("the image the pull made was not removed: %v", d.tools.calls)
			}
		})
	}
}

// A PROBE CONTAINER NOT PROVED GONE RECORDS NOTHING, whatever it printed: the image is
// removed and the pull says which container is left.
func TestADockerProbeNotProvedGoneRecordsNothing(t *testing.T) {
	d := newDockerPull(t, "")
	newContainerTools = func() containerTools { return &probeKeeper{fakeTools: d.tools} }

	err := d.pull(t)
	if err == nil || !strings.Contains(err.Error(), "was not proved gone") {
		t.Fatalf("images pull = %v, want a refusal naming the probe", err)
	}

	if got := d.recorded(t); len(got) != 0 {
		t.Fatalf("recorded %+v", got)
	}

	if !slices.Contains(d.tools.removed, d.tools.importArg.tag) {
		t.Fatalf("the image the pull made was not removed: %v", d.tools.calls)
	}
}

// probeKeeper is fakeTools whose probe container is never proved gone.
type probeKeeper struct{ *fakeTools }

func (p *probeKeeper) RemoveContainer(_ context.Context, name string) (bool, error) {
	p.calls = append(p.calls, "rm "+prefixOf(name))

	return !strings.HasPrefix(name, "billetprobe-"), nil
}

// A DOCKER PULL REFUSES BEFORE IT STAGES ANYTHING when it cannot do what it must: off
// Linux, without root, on a node that has not registered, or asked for a Firecracker
// generation's handling.
func TestADockerPullRefusesBeforeStagingWhatItCannotDo(t *testing.T) {
	for name, tc := range map[string]struct {
		set   func(*dockerPull)
		extra []string
		says  string
	}{
		"off Linux":    {set: func(*dockerPull) { pullGOOS = "darwin" }, says: "only Linux can"},
		"not root":     {set: func(*dockerPull) { pullEUID = func() int { return 1000 } }, says: "needs root"},
		"--verify":     {extra: []string{"--verify"}, says: "--verify are for a firecracker node"},
		"--kernel-dir": {extra: []string{"--kernel-dir", "/x"}, says: "--kernel-dir are for a firecracker node"},
		"not registered": {
			set: func(d *dockerPull) {
				if err := os.Remove(filepath.Join(d.node, "image-acceptance.json")); err != nil {
					t.Fatal(err)
				}
			},
			says: "has not recorded what its control plane accepts",
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, "")
			if tc.set != nil {
				tc.set(d)
			}

			err := d.pull(t, tc.extra...)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("images pull = %v, want a refusal saying %q", err, tc.says)
			}

			if len(d.tools.calls) != 0 {
				t.Fatalf("the pull touched the host: %v", d.tools.calls)
			}

			if _, err := os.Stat(d.fixture.staging); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the pull staged something (%v)", err)
			}
		})
	}
}

// A COMPONENT THIS DEPLOYMENT ACCEPTS IS INSTALLED BY THE IMAGE'S OWN COMPLETER IN A
// CONTAINER, as root in it and never on the host, judged by its report alone, and the
// result flattened into the image the record names, with the environment the
// completer wrote; the base is removed.
func TestADockerPullCompletesWhatItAcceptsInAContainer(t *testing.T) {
	d := newDockerPull(t, "google-chrome", leavingOut)
	d.tools.report = "installed=google-chrome 155.0.8059.84\n"

	if err := d.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	tag := strings.TrimSuffix(d.tools.importArg.tag, "-base")
	want := []string{"mount", "import " + tag + "-base", "unmount", "run-completion",
		"copy billetcomplete-" + acceptanceDeployment + "-" + tag[strings.LastIndex(tag, ":")+1:] +
			":/etc/billet-image-env",
		"export-import billetcomplete-" + acceptanceDeployment + "-" + tag[strings.LastIndex(tag, ":")+1:] + " " + tag,
		"rm billetcomplete", "rmi " + tag + "-base", "inspect " + fakeFinalID, "run-probe", "rm billetprobe"}
	if !slices.Equal(d.tools.calls, want) {
		t.Fatalf("the pull did\n%v\nwant\n%v", d.tools.calls, want)
	}

	for _, arg := range []string{"--user", "0", "--entrypoint", "/opt/billet/complete/run", fakeBaseID,
		"google-chrome", "-e", "BILLET_COMPLETION_REPORT=/run/billet-completion/report"} {
		if !slices.Contains(d.tools.completionArgs, arg) {
			t.Errorf("the completion ran without %q: %v", arg, d.tools.completionArgs)
		}
	}

	if slices.Contains(d.tools.completionArgs, "--privileged") {
		t.Errorf("the completion ran privileged: %v", d.tools.completionArgs)
	}

	images := d.recorded(t)
	if len(images) != 1 || images[0].ID != fakeFinalID || images[0].Installed["google-chrome"] != "155.0.8059.84" ||
		!slices.Equal(images[0].LeftOut, []string{"google-chrome"}) {
		t.Fatalf("recorded %+v", images)
	}

	cfg, err := d.tools.Inspect(t.Context(), fakeFinalID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cfg.Env, "CHROME_BIN=/usr/bin/google-chrome") {
		t.Fatalf("the completed image lacks what its completer added to the environment: %v", cfg.Env)
	}
}

// A COMPLETION THAT DID NOT INSTALL WHAT WAS ACCEPTED RECORDS NOTHING, whatever its exit
// status said, and leaves neither its container nor the base image.
func TestADockerCompletionThatFailedRecordsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		report string
		hangs  bool
		says   string
	}{
		"a failed component":         {report: "failed=google-chrome\n", says: "google-chrome did not install"},
		"no report":                  {says: "wrote no report"},
		"a field the contract lacks": {report: "jit=x\ninstalled=google-chrome 1.0\n", says: "does not name"},
		"a component not asked for":  {report: "installed=firefox 1.0\n", says: "did not ask for"},
		"a completion that hung":     {hangs: true, says: "ran past its"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDockerPull(t, "google-chrome", leavingOut)
			d.tools.report, d.tools.completionHangs = tc.report, tc.hangs

			args := []string{}
			if tc.hangs {
				args = append(args, "--completion-wait", "50ms")
			}

			err := d.pull(t, args...)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("images pull = %v, want a refusal saying %q", err, tc.says)
			}

			if got := d.recorded(t); len(got) != 0 {
				t.Fatalf("recorded %+v", got)
			}

			if !slices.Contains(d.tools.calls, "rm billetcomplete") {
				t.Fatalf("the completion container was not removed: %v", d.tools.calls)
			}

			if !slices.Contains(d.tools.removed, d.tools.importArg.tag) {
				t.Fatalf("the base image was not removed: %v", d.tools.calls)
			}
		})
	}
}

func TestTheImageEnvironmentIsReadStrictly(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body string
		says string
	}{
		"a name with a dash": {body: "ImageOS=u\nBAD-NAME=1\n", says: "line 2"},
		"a carriage return":  {body: "ImageOS=u\r\n", says: "line 1"},
		"a name twice":       {body: "ImageOS=u\nImageOS=v\n", says: "twice"},
		"too many lines":     {body: "ImageOS=u\n" + strings.Repeat("A=1\n", maxImageEnvLines), says: "past the"},
	} {
		if _, err := parseImageEnv([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: answered %v, want %q", name, err, tc.says)
		}
	}

	got, err := parseImageEnv([]byte("ImageOS=u\nHOME=/root\n\n"))
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(got, []string{"ImageOS=u", "HOME=/root", "USER=runner", "LOGNAME=runner"}) {
		t.Fatalf("read %v: the image's own HOME is kept and the missing account variables added", got)
	}
}

// THE ENVIRONMENT FILE ARRIVES AS AN ARCHIVE OF ONE REGULAR FILE, and anything else in
// it, a link above all, is refused rather than followed.
func TestTheCompletedEnvironmentIsOneRegularFile(t *testing.T) {
	t.Parallel()

	archive := func(hdrs ...*tar.Header) []byte {
		var buf bytes.Buffer

		tw := tar.NewWriter(&buf)
		for _, h := range hdrs {
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}

			if h.Size > 0 {
				if _, err := tw.Write(bytes.Repeat([]byte("a"), int(h.Size))); err != nil {
					t.Fatal(err)
				}
			}
		}

		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		return buf.Bytes()
	}

	file := &tar.Header{Name: "billet-image-env", Typeflag: tar.TypeReg, Size: 3, Mode: 0o644}

	if got, err := singleFileFromTar(archive(file), "billet-image-env", 64); err != nil || string(got) != "aaa" {
		t.Fatalf("one file read %q, %v", got, err)
	}

	for name, tc := range map[string]struct {
		body []byte
		says string
	}{
		"a link": {archive(&tar.Header{Name: "billet-image-env", Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"}),
			"is not a regular file"},
		"another name": {archive(&tar.Header{Name: "other", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644}),
			"is not a regular file"},
		"two files": {archive(file, &tar.Header{Name: "x", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644}),
			"with more beside it"},
		"past its size": {archive(&tar.Header{Name: "billet-image-env", Typeflag: tar.TypeReg, Size: 65, Mode: 0o644}),
			"is not a regular file of a size"},
		"no archive": {[]byte("not a tar"), "did not arrive as an archive"},
	} {
		if _, err := singleFileFromTar(tc.body, "billet-image-env", 64); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s answered %v, want %q", name, err, tc.says)
		}
	}
}

// hereBoot and hereNamespace are where the test's pull takes its mounts.
const (
	hereBoot      = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
	hereNamespace = "mnt:[4026531841]"
)

// useMountOrigin makes this process's boot and mount namespace boot and ns, and
// answers held for whether any other namespace is still held.
func useMountOrigin(t *testing.T, boot, ns string, held bool) {
	t.Helper()

	origin, holds := mountOrigin, namespaceHeld

	t.Cleanup(func() { mountOrigin, namespaceHeld = origin, holds })

	mountOrigin = func() (string, string, error) { return boot, ns, nil }
	namespaceHeld = func(string) (bool, error) { return held, nil }
}

// leftHere is a mount at point, taken where the test's pull takes its own.
func leftHere(point string) containerimage.Mount {
	return containerimage.Mount{Point: point, Boot: hereBoot, Namespace: hereNamespace}
}
