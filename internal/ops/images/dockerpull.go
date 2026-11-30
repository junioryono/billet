package images

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/imagesource"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A DOCKER TIER RUNS BILLET'S PUBLISHED GUEST IMAGE AS A CONTAINER (ADR-037). The
// image a Firecracker node boots is the hosted runner's toolset, built weekly from
// GitHub's own template and signed; a Docker node takes the same manifest and the same
// root filesystem, verified the same way, and turns it into a docker image here:
// mounted read-only, archived with tar, and handed to `docker import` with the
// environment a hosted runner exports, the runner's account and its directory. What
// the image leaves out because billet may not redistribute it, and this deployment
// accepts, is installed by the image's own completer in a container, never in a
// chroot on the host. The image is proved by a container that runs its runner, and
// only then recorded, under node.state_dir, where the node's launch resolves a tier's
// `<name>@verified` to it (internal/containerimage).

// imageEnvPath is the environment billet's agent hands a job, inside the image.
const imageEnvPath = "etc/billet-image-env"

// maxImageEnvBytes bounds the image's environment: about sixty lines of names and paths.
const maxImageEnvBytes = 64 << 10

// maxImageEnvLines bounds how many variables an image may declare.
const maxImageEnvLines = 512

// runnerDir is where the guest image installs the Actions runner, and the container's
// working directory, so the tier's `./run.sh` runs it.
const runnerDir = "/home/runner/runner"

// containerExcludes are what the container is made without: Docker's and containerd's
// own stores (the template pre-pulls images no container can use, since it has no
// daemon), the kernel's directory and the filesystem's lost+found. Each is relative to
// the mount, as tar names it.
var containerExcludes = []string{
	"./var/lib/docker",
	"./var/lib/containerd",
	"./boot",
	"./lost+found",
}

// envName is what a variable in the image's environment may be called.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// runnerVersionLine is what the probe's runner answers.
var runnerVersionLine = regexp.MustCompile(`^runner=([0-9A-Za-z.+_-]{1,64})$`)

// containerTools is what a pull asks of the host: a mount and the container CLI. A
// seam, so the order and the refusals are tested without root or docker; the host's
// implementation is hostContainerTools.
type containerTools interface {
	// MountReadOnly mounts the filesystem image at raw on dir, read-only, without
	// replaying its journal.
	MountReadOnly(ctx context.Context, raw, dir string) error
	// Unmount unmounts dir.
	Unmount(ctx context.Context, dir string) error
	// ReclaimMount takes down the mount at mnt a pull recorded, once it is proved to
	// be one; nil says nothing of a pull's is mounted there any more.
	ReclaimMount(mnt string) error
	// Import archives root, without the excluded paths, into a new docker image with
	// the given changes and tag, and returns the image's id.
	Import(ctx context.Context, root string, excludes, changes []string, tag string) (string, error)
	// ExportImport flattens a stopped container into a new image with the given
	// changes and tag, and returns the image's id.
	ExportImport(ctx context.Context, container string, changes []string, tag string) (string, error)
	// Inspect reads an image's configuration.
	Inspect(ctx context.Context, id string) (imageConfig, error)
	// Run runs a container in the foreground and returns at most limit bytes of its
	// standard output. Its exit status is returned as an error.
	Run(ctx context.Context, args []string, limit int64) ([]byte, error)
	// CopyOut reads a file of a container as the tar stream `docker cp` writes.
	CopyOut(ctx context.Context, container, path string, limit int64) ([]byte, error)
	// RemoveContainer removes a container whether or not it runs, and says whether it
	// is proved gone.
	RemoveContainer(ctx context.Context, name string) (bool, error)
	// RemoveImage removes an image, never forcing it from a container that uses it,
	// and says whether it is proved gone.
	RemoveImage(ctx context.Context, ref string) (bool, error)
	// ContainersLabelled lists the containers, running or not, that carry label=value.
	ContainersLabelled(ctx context.Context, label, value string) ([]string, error)
	// ImagesLabelled lists the ids of the images that carry label=value.
	ImagesLabelled(ctx context.Context, label, value string) ([]string, error)
}

// imageConfig is the part of an image's configuration a pull sets and checks.
type imageConfig struct {
	Env        []string
	User       string
	WorkingDir string
	Cmd        []string
	Labels     map[string]string
}

// The seams a docker pull runs through.
var (
	newContainerTools = func() containerTools { return hostContainerTools{docker: "docker"} }
	// recordContainerImage is the record's write, a seam so a test can fail it after it
	// recorded, as a directory sync that fails after the rename does.
	recordContainerImage = containerimage.Add
	pullEUID             = os.Geteuid
	pullGOOS             = runtime.GOOS
	pullNow              = time.Now
)

// The labels a pull's images and containers carry. NEVER the provider's
// sh.billet.owner: an image's labels are every container's from it, and the node
// lists its jobs by that one.
const (
	labelImageDeployment = "sh.billet.image.deployment"
	labelImageName       = "sh.billet.image.name"
	labelImageGeneration = "sh.billet.image.generation"
	// labelImageBase marks the image a completion starts from, which shares its
	// generation with the completed image and is never recorded itself.
	labelImageBase  = "sh.billet.image.base"
	labelCompletion = "sh.billet.completion"
	labelProbe      = "sh.billet.probe"
)

// dockerPullOptions are the flags a pull on a Docker node reads.
type dockerPullOptions struct {
	stage          stageOptions
	keep           bool
	allowStale     bool
	completionWait time.Duration
}

// resolveExisting resolves every link in the part of an absolute path that exists, and
// keeps the rest as it is: a staging directory not made yet, which nothing may be made
// before a pull is sure it will run, still resolves through its parents.
func resolveExisting(path string) (string, error) {
	// HELD TO WHAT IT PROMISES, whatever changed while it ran: an answer is kept only
	// when its existing part resolves to itself, and is otherwise worked out again.
	for range 3 {
		out, err := resolveOnce(path)
		if err != nil {
			return "", err
		}

		clean, err := noLinkInExisting(out)
		if err != nil {
			return "", err
		}

		if clean {
			return out, nil
		}
	}

	return "", fmt.Errorf("%s changed while it was being resolved", path)
}

// noLinkInExisting reports whether the part of p that exists resolves to itself, so no
// link is in it; the rest does not exist, so is no link either.
func noLinkInExisting(p string) (bool, error) {
	for dir := p; ; dir = filepath.Dir(dir) {
		_, err := lstatPath(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if filepath.Dir(dir) == dir {
				return false, nil
			}

			continue
		}

		if err != nil {
			return false, fmt.Errorf("cannot read %s: %w", dir, err)
		}

		resolved, err := resolveLinks(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}

		if err != nil {
			return false, fmt.Errorf("cannot resolve %s: %w", dir, err)
		}

		return resolved == dir, nil
	}
}

// resolveOnce is one pass of resolveExisting.
func resolveOnce(path string) (string, error) {
	var rest []string

	for dir := path; ; dir = filepath.Dir(dir) {
		resolved, err := resolveLinks(dir)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}

		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", err
		}

		// ONLY A PART THAT IS NOT THERE is a part still to be made; any other answer
		// about it could not tell.
		info, lerr := lstatPath(dir)
		if errors.Is(lerr, fs.ErrNotExist) {
			rest = append([]string{filepath.Base(dir)}, rest...)

			continue
		}

		if lerr != nil {
			return "", fmt.Errorf("cannot read %s: %w", dir, lerr)
		}

		// THERE AFTER ALL: made since it was resolved, which resolving again settles, or
		// a link to nothing, which is refused.
		resolved, err = resolveLinks(dir)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
		}

		if info.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%s is a link to something that is not there", dir)
		}

		return "", fmt.Errorf("%s changed while it was being resolved", dir)
	}
}

// resolveLinks and lstatPath are the two reads resolveExisting makes, seams so a test
// can change the path between them.
var (
	resolveLinks = filepath.EvalSymlinks
	lstatPath    = os.Lstat
)

// refuseFirecrackerFlags refuses the pull's flags that name a Firecracker generation's
// handling, by name, rather than ignore them.
func refuseFirecrackerFlags(set []string) error {
	var named []string

	for _, name := range set {
		if slices.Contains([]string{"verify", "result-file", "kernel-dir"}, name) {
			named = append(named, "--"+name)
		}
	}

	if len(named) == 0 {
		return nil
	}

	return fmt.Errorf("billet images pull: %s are for a firecracker node's generations; a docker "+
		"node's pull always verifies the image it makes before it records it", strings.Join(named, ", "))
}

// DockerTierImages are the distinct published images this node's Docker tiers name as
// `<name>@verified`, for this host's machine.
func DockerTierImages(cfg *config.Config) []string {
	var names []string

	for i := range cfg.Tiers {
		t := &cfg.Tiers[i]
		if cfg.Node != nil && t.Node != "" && t.Node != cfg.Node.Name {
			continue
		}

		if !t.AcceptsProvider(config.ProviderDocker) {
			continue
		}

		name, verified := config.DockerVerifiedImage(t.ImageFor(config.ProviderDocker))
		if !verified || (t.Arch != "" && t.Arch.Machine() != hostArch()) {
			continue
		}

		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	return names
}

// refuseDockerImageOfAnotherMachine refuses to make image on this host when every
// Docker tier naming it runs on another machine, as a Firecracker pull refuses one.
func refuseDockerImageOfAnotherMachine(cfg *config.Config, image string) error {
	var machines []string

	for i := range cfg.Tiers {
		t := &cfg.Tiers[i]
		if !t.AcceptsProvider(config.ProviderDocker) || t.Arch == "" {
			continue
		}

		if name, verified := config.DockerVerifiedImage(t.ImageFor(config.ProviderDocker)); !verified || name != image {
			continue
		}

		if m := t.Arch.Machine(); !slices.Contains(machines, m) {
			machines = append(machines, m)
		}
	}

	if len(machines) > 0 && !slices.Contains(machines, hostArch()) {
		return fmt.Errorf("billet images pull: the docker tiers that name %s@verified run on %s, and "+
			"this host is %s, so it makes nothing of it; pull it on a node of that architecture",
			image, strings.Join(machines, " and "), hostArch())
	}

	return nil
}

// pullDockerImages makes and records a container of each image this Docker node's
// tiers name, or of the one named.
func pullDockerImages(ctx context.Context, env cli.Env, cfg *config.Config, image string,
	opts dockerPullOptions,
) error {
	// THE MOUNT IS LINUX'S AND ROOT'S. Docker Desktop on a Mac runs its daemon in a VM
	// of its own, and nothing on macOS mounts an ext4 image.
	if pullGOOS != "linux" {
		return errors.New("billet images pull: a docker node makes its runner image from billet's " +
			"guest image by mounting it, which only Linux can; on this host a docker tier names a " +
			"registry image, such as ghcr.io/actions/actions-runner:latest")
	}

	if pullEUID() != 0 {
		return errors.New("billet images pull: a docker node's pull mounts billet's guest image to " +
			"make its runner image, which needs root; run it with sudo")
	}

	// AN ABSOLUTE STAGING WITH NO LINK IN IT, before a byte is fetched: the mount's
	// record names its path, which a reclaim opens without following a link, and
	// mount(8) records the path a link leads to.
	staging, err := filepath.Abs(opts.stage.staging)
	if err != nil {
		return fmt.Errorf("billet images pull: cannot resolve the staging directory: %w", err)
	}

	staging, err = resolveExisting(staging)
	if err != nil {
		return fmt.Errorf("billet images pull: cannot resolve the staging directory: %w", err)
	}

	opts.stage.staging = staging

	names := []string{image}
	if image == "" {
		names = DockerTierImages(cfg)
	}

	if len(names) == 0 {
		return errors.New("billet images pull: no image name given, and no docker tier on this node " +
			"names one as <name>@verified")
	}

	for _, name := range names {
		if strings.Contains(name, "@") {
			return fmt.Errorf("billet images pull: %q names a generation, and a pull makes its own; "+
				"give the image name alone", name)
		}

		if err := containerimage.CheckName(name); err != nil {
			return fmt.Errorf("billet images pull: %w", err)
		}

		if err := refuseDockerImageOfAnotherMachine(cfg, name); err != nil {
			return err
		}
	}

	deployment, known, err := app.PeekNodeDeploymentID(cfg)
	if err != nil {
		return fmt.Errorf("billet images pull: could not read this node's deployment identity: %w", err)
	}

	if !known {
		return errors.New("billet images pull: this node has no deployment identity yet; start it " +
			"once so it registers, then pull")
	}

	// BEFORE ANYTHING IS FETCHED: another deployment's record would refuse the image
	// only once it was made, about twenty gigabytes later, every time the timer ran.
	if err := containerimage.CheckOwner(cfg.Node.StateDir, deployment); err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	}

	accepted, err := acceptedComponents(cfg)
	if err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	}

	tools := newContainerTools()

	release, err := containerimage.Lock(ctx, cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	}

	defer func() {
		if err := release(); err != nil {
			fmt.Fprintf(env.Stdout, "warning: the container image lock was not released: %v\n", err)
		}
	}()

	if err := reclaimMount(env, tools, cfg.Node.StateDir, false); err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	}

	if err := sweepPullContainers(ctx, env, tools, deployment, false); err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	}

	sweepUnrecordedImages(ctx, env, tools, cfg, deployment, false)

	for _, name := range names {
		if err := pullDockerImage(ctx, env, cfg, tools, deployment, name, accepted, opts); err != nil {
			return err
		}
	}

	return nil
}

// sweepPullContainers removes the completion and probe containers an earlier pull of
// this deployment left, under the lock that pull held, so none is mistaken for one of
// this pull's.
func sweepPullContainers(ctx context.Context, env cli.Env, tools containerTools, deployment string,
	dryRun bool,
) error {
	for _, label := range []string{labelCompletion, labelProbe} {
		names, err := tools.ContainersLabelled(ctx, label, deployment)
		if err != nil {
			return fmt.Errorf("could not list the containers an earlier pull may "+
				"have left: %w", err)
		}

		for _, name := range names {
			if dryRun {
				fmt.Fprintf(env.Stdout, "would remove %s, which an earlier pull left\n", name)

				continue
			}

			gone, err := tools.RemoveContainer(ctx, name)
			if err != nil || !gone {
				return fmt.Errorf("%s, left by an earlier pull, could not be "+
					"removed: %w", name, errors.Join(err, errors.New("not proved gone")))
			}

			fmt.Fprintf(env.Stdout, "removed %s, which an earlier pull left\n", name)
		}
	}

	return nil
}

// sweepUnrecordedImages removes every image this deployment's pulls made that its
// record does not name: what a pull killed between its import and its record left,
// about seventy gigabytes each, which nothing else would ever find. Under the record's
// lock, which every pull holds from before its import to after its record, so an image
// a pull is still making is never taken. docker refuses one a container uses, which is
// left for the next sweep. REPORTED, NEVER FATAL: it is housekeeping.
//
// REMOVED ONLY ON EVIDENCE IT WAS SUPERSEDED: its own labels name a name and a
// generation billet writes, and the record holds a newer generation of that name. Any
// other unrecorded image is kept and said: one newer than anything recorded is what a
// state directory restored from before the last pull looks like (its record does not
// name the image every launch was running), no record at all is the same restore from
// before the first, and labels that cannot be read or judged decide nothing.
func sweepUnrecordedImages(ctx context.Context, env cli.Env, tools containerTools, cfg *config.Config,
	deployment string, dryRun bool,
) {
	rec, ok, err := containerimage.Read(cfg.Node.StateDir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "warning: images this node made and did not record were not swept, "+
			"because its record could not be read: %v\n", err)

		return
	}

	recorded := map[string]bool{}

	if ok && rec.Deployment == deployment {
		for i := range rec.Images {
			recorded[rec.Images[i].ID] = true
		}
	}

	ids, err := tools.ImagesLabelled(ctx, labelImageDeployment, deployment)
	if err != nil {
		fmt.Fprintf(env.Stdout, "warning: images this node made and did not record were not swept: %v\n", err)

		return
	}

	for _, id := range ids {
		if recorded[id] {
			continue
		}

		// ITS NAME AND GENERATION FROM ITS OWN LABELS; one that cannot be read is kept,
		// since could-not-tell is not "older".
		got, err := tools.Inspect(ctx, id)
		if err != nil {
			fmt.Fprintf(env.Stdout, "warning: %s, made by an earlier pull and never recorded, was kept: "+
				"its labels could not be read: %v\n", shortID(id), err)

			continue
		}

		name, generation := got.Labels[labelImageName], got.Labels[labelImageGeneration]
		if containerimage.CheckName(name) != nil || containerimage.CheckGeneration(generation) != nil {
			fmt.Fprintf(env.Stdout, "warning: %s, labelled this deployment's and never recorded, was kept: "+
				"its labels name no image and generation billet writes\n", shortID(id))

			continue
		}

		// A COMPLETION'S BASE IS NEVER RECORDED AND NEVER RUN, so its label alone says it
		// is a leftover, of whatever generation: the completed image is what was
		// recorded, and may since have been withdrawn.
		// A BASE GOES WHERE THE RECORD IS THIS DEPLOYMENT'S OR THERE IS NONE YET (a first
		// pull killed after its import); never beside another deployment's record.
		own := ok && rec.Deployment == deployment
		newest, found := rec.NewestGeneration(name)
		superseded := got.Labels[labelImageBase] == "true" && (own || !ok) || own && found && generation < newest

		if !superseded {
			fmt.Fprintf(env.Stdout, "kept %s (%s@%s), made by a pull this node's record does not name and no "+
				"older than anything it records of %s (a restored state directory?); it goes once a newer one "+
				"is recorded\n", shortID(id), name, generation, name)

			continue
		}

		if dryRun {
			fmt.Fprintf(env.Stdout, "would remove %s, made by an earlier pull and never recorded\n", shortID(id))

			continue
		}

		if gone, err := tools.RemoveImage(ctx, id); err != nil || !gone {
			fmt.Fprintf(env.Stdout, "warning: %s, made by an earlier pull and never recorded, was not "+
				"removed: %v\n", shortID(id), err)

			continue
		}

		fmt.Fprintf(env.Stdout, "removed %s, made by an earlier pull and never recorded\n", shortID(id))
	}
}

// pullDockerImage makes one image of the published name, proves it and records it.
//
// A PULL THAT FAILS KEEPS NOTHING: every image it made is removed again, and the
// record is written last, so a launch never resolves to an image that was not proved.
func pullDockerImage(ctx context.Context, env cli.Env, cfg *config.Config, tools containerTools,
	deployment, name string, accepted []config.ImageComponent, opts dockerPullOptions,
) error {
	generation := ceph.GenerationPrefix + pullNow().UTC().Format(ceph.GenerationLayout)

	// A GENERATION IS NEWER THAN EVERY ONE RECORDED, or a clock that stepped back would
	// move a recorded image's tag onto this one and leave the recorded image to a prune.
	// Asked before anything is fetched.
	if rec, ok, err := containerimage.Read(cfg.Node.StateDir); err != nil {
		return fmt.Errorf("billet images pull: %w", err)
	} else if newest, found := rec.NewestGeneration(name); ok && found && newest >= generation {
		return fmt.Errorf("billet images pull: this host's clock says %s, which is not after %s@%s, the "+
			"newest recorded; nothing was made", generation, name, newest)
	}

	manifest, dir, cleanup, err := stageImage(ctx, env, cfg, opts.stage)
	if err != nil {
		return err
	}

	staged := true
	unstage := func() {
		if staged && !opts.keep {
			cleanup()
		}

		staged = false
	}

	defer unstage()

	if err := refuseExpiredRunner(ctx, env, manifest.RunnerVersion, opts.allowStale); err != nil {
		return err
	}

	if manifest.Aging(pullNow()) {
		fmt.Fprintf(env.Stdout, "note: this image was built %d days ago; a newer one is probably "+
			"published\n\n", int(manifest.Age(pullNow()).Hours()/24))
	}

	raw, err := unpackRootfs(ctx, env, manifest, dir)
	if err != nil {
		return err
	}

	plan := planCompletion(manifest, accepted)
	tag := fmt.Sprintf("billet.invalid/%s/%s:%s", deployment, name, generation)
	labels := map[string]string{
		labelImageDeployment: deployment,
		labelImageName:       name,
		labelImageGeneration: generation,
	}

	// EVERY IMAGE THIS PULL MAKES IS REMOVED AGAIN UNLESS IT IS RECORDED.
	var made []string
	keepMade := false

	defer func() {
		if keepMade {
			return
		}

		for _, ref := range made {
			rctx, cancel := cleanupContext(ctx)
			gone, rmErr := tools.RemoveImage(rctx, ref)

			cancel()

			if rmErr != nil || !gone {
				fmt.Fprintf(env.Stdout, "warning: %s, which this pull made and did not record, was not "+
					"removed, and the next pull or reap sweeps it: %v\n", ref, rmErr)
			}
		}
	}()

	importTag, importLabels := tag, labels
	if len(plan.Install) > 0 {
		importTag = tag + "-base"
		importLabels = maps.Clone(labels)
		importLabels[labelImageBase] = "true"
	}

	// OWED BEFORE THE IMPORT IS ASKED: docker may make the image and the CLI fail to
	// say so.
	made = append(made, importTag)

	imageEnv, id, mounted, err := importRootfs(ctx, env, tools, cfg.Node.StateDir, raw, dir, importLabels, importTag)
	if mounted {
		// A MOUNT THAT WOULD NOT COME DOWN KEEPS ITS STAGING: removing the tree under it
		// would walk into the image.
		staged = false
	}

	if err != nil {
		return err
	}

	// THE STAGING GOES BEFORE A COMPLETION, which needs the room: the parts, the
	// compressed image and the raw file are the image's size again.
	unstage()

	installed := map[string]string{}

	if len(plan.Install) > 0 {
		var finalID string

		made = append(made, tag)

		finalID, installed, imageEnv, err = completeInContainer(ctx, env, cfg, tools, deployment, generation,
			id, plan, labels, tag, opts.completionWait)
		if err != nil {
			return err
		}

		id = finalID

		// THE BASE GOES ONCE THE COMPLETED IMAGE STANDS ON ITS OWN, which a flattened
		// import does; one that would not go stays among what this pull made, and the
		// next pull's sweep takes it if this one cannot.
		rctx, cancel := cleanupContext(ctx)
		gone, err := tools.RemoveImage(rctx, importTag)

		cancel()

		if err == nil && gone {
			made = slices.DeleteFunc(made, func(ref string) bool { return ref == importTag })
		} else {
			fmt.Fprintf(env.Stdout, "warning: the base image %s was not removed: %v\n", importTag, err)
		}
	}

	if err := checkImageConfig(ctx, tools, id, imageEnv, labels); err != nil {
		return err
	}

	if err := probeContainerImage(ctx, env, tools, deployment, generation, id, manifest); err != nil {
		return err
	}

	// ASKED AGAIN IMMEDIATELY BEFORE THE RECORD, after the download, the import and the
	// completion, any of which can take long enough for a registration to record a
	// different list: an image completed with less than is accepted now, or with what
	// is no longer accepted, is not recorded.
	now, err := acceptedComponents(cfg)
	if err != nil {
		return fmt.Errorf("billet images pull: nothing was recorded: %w", err)
	}

	if completed, wanted := plan.names(), planCompletion(manifest, now).names(); !slices.Equal(completed, wanted) {
		return fmt.Errorf("billet images pull: what this deployment accepts changed while %s was made, from "+
			"%v to %v, so nothing was recorded; the next `billet images refresh` makes it with what is "+
			"accepted now", name, completed, wanted)
	}

	if err := recordContainerImage(cfg.Node.StateDir, deployment, containerimage.Image{
		Name:          name,
		Generation:    generation,
		ID:            id,
		Tag:           tag,
		Machine:       manifest.Arch,
		BuiltAt:       manifest.BuiltAt,
		RunnerVersion: manifest.RunnerVersion,
		GuestContract: manifest.GuestContract,
		LeftOut:       plan.LeftOut,
		Installed:     installed,
		VerifiedAt:    pullNow(),
	}); err != nil {
		// A WRITE CAN FAIL AFTER ITS RENAME (the directory's sync), and then the record
		// names this image: removing it would leave every launch resolving to nothing.
		// Removed only once the record is read and proved not to name it.
		if rec, ok, rerr := containerimage.Read(cfg.Node.StateDir); rerr != nil || ok && recordNames(rec, name, generation) {
			keepMade = true

			return fmt.Errorf("billet images pull: %s was made and proved, and recording it failed in a way "+
				"that may have recorded it, so it is kept: %w", tag, errors.Join(err, rerr))
		}

		return fmt.Errorf("billet images pull: %s was made and proved, and could not be recorded, so "+
			"it was removed: %w", tag, err)
	}

	keepMade = true

	fmt.Fprintf(env.Stdout, "\nrecorded %s@%s (runner %s, image %s)\n", name, generation,
		manifest.RunnerVersion, shortID(id))
	fmt.Fprintf(env.Stdout, "a docker tier naming %s@verified runs it from its next job; "+
		"`billet images reap --keep 2` removes older ones\n", name)

	if len(plan.LeftOut) > len(installed) {
		var missing []string

		for _, c := range plan.LeftOut {
			if _, ok := installed[c]; !ok {
				missing = append(missing, c)
			}
		}

		fmt.Fprintf(env.Stdout, "it leaves out %s, which this deployment does not accept "+
			"(images.accept)\n", strings.Join(missing, ", "))
	}

	return nil
}

// recordNames reports whether rec holds name@generation.
func recordNames(rec containerimage.Record, name, generation string) bool {
	return slices.ContainsFunc(rec.Of(name), func(img containerimage.Image) bool {
		return img.Generation == generation
	})
}

// importRootfs mounts the image read-only, reads its environment and imports it, and
// unmounts it on every path. Its third answer says the mount could not be taken down,
// so the caller must not remove the tree it is in.
//
// THE UNMOUNT IS OWED WHATEVER THE MOUNT ANSWERED: mount(8) can fail after it mounted
// (it says so when it cannot record the mount), and a failure read as "nothing
// mounted" would leave the image mounted under a tree about to be removed. An unmount
// of nothing is no error. ON A CONTEXT OF ITS OWN: a cancelled pull still owes the
// host its mount.
func importRootfs(ctx context.Context, env cli.Env, tools containerTools, stateDir, raw, dir string,
	labels map[string]string, tag string,
) ([]string, string, bool, error) {
	mnt := filepath.Join(dir, "rootfs")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		return nil, "", false, fmt.Errorf("billet images pull: cannot make the mount point: %w", err)
	}

	// RECORDED BEFORE IT IS TAKEN, with where it is taken: a pull killed while it holds
	// the mount leaves the next pull or reap its name, and nothing else would find it.
	boot, namespace, err := mountOrigin()
	if err != nil {
		return nil, "", false, fmt.Errorf("billet images pull: cannot tell where the mount would be taken: %w", err)
	}

	if err := containerimage.RecordMount(stateDir, containerimage.Mount{
		Point: mnt, Boot: boot, Namespace: namespace,
	}); err != nil {
		return nil, "", false, fmt.Errorf("billet images pull: %w", err)
	}

	imageEnv, id, err := mountAndImport(ctx, env, tools, raw, mnt, labels, tag)

	uctx, cancel := cleanupContext(ctx)
	defer cancel()

	// A MOUNT THAT WOULD NOT COME DOWN FAILS THE PULL: it holds the raw image, which its
	// staging may not be removed from under, and its record stays for the next pull.
	if uerr := tools.Unmount(uctx, mnt); uerr != nil {
		return nil, "", true, errors.Join(err, fmt.Errorf("billet images pull: %s may still be mounted, so "+
			"its staging is kept and no image is recorded; unmount it: %w", mnt, uerr))
	}

	if cerr := containerimage.ClearMount(stateDir); cerr != nil {
		fmt.Fprintf(env.Stdout, "warning: %v; the next pull or reap finds the mount already down\n", cerr)
	}

	return imageEnv, id, false, err
}

// reclaimMount takes down the mount a pull recorded and never proved down, as a pull
// killed while it held one leaves it, and says so. Under the record's lock, which every
// pull holds for its whole run, so the mount is no live pull's. What it cannot take
// down, or cannot tell about, is an error, and the record stays: a pull goes no
// further, since its own mount would replace the record and lose the one it names.
// Its staging is left for the operator: the record names a path, and a path is not
// proof of what is under it.
func reclaimMount(env cli.Env, tools containerTools, stateDir string, dryRun bool) error {
	record := filepath.Join(stateDir, containerimage.MountName)

	left, found, err := containerimage.PendingMount(stateDir)
	if err != nil && pullEUID() != 0 {
		return fmt.Errorf("could not tell whether a pull left its mount, which only root may judge: %w", err)
	}

	if err != nil {
		return fmt.Errorf("could not tell whether a pull left its mount: %w; once nothing a pull made is "+
			"mounted at the path it names, remove %s", err, record)
	}

	if !found {
		return nil
	}

	mnt := left.Point

	gone, err := mountGoneElsewhere(left, record)
	if err != nil {
		return fmt.Errorf("%s, which a pull that did not finish left, may still be mounted: %w", mnt, err)
	}

	if dryRun {
		if gone != "" {
			fmt.Fprintf(env.Stdout, "would forget %s, which a pull that did not finish left and which went "+
				"with %s\n", mnt, gone)
		} else {
			fmt.Fprintf(env.Stdout, "would unmount %s, which a pull that did not finish left\n", mnt)
		}

		return nil
	}

	if gone != "" {
		if err := containerimage.ClearMount(stateDir); err != nil {
			return err
		}

		fmt.Fprintf(env.Stdout, "%s, which a pull that did not finish left, went with %s; remove %s when "+
			"nothing else needs it\n", mnt, gone, filepath.Dir(mnt))

		return nil
	}

	if err := tools.ReclaimMount(mnt); errors.Is(err, errNotAPullsMount) {
		return fmt.Errorf("something no pull made is mounted at %s, where a pull that did not finish recorded "+
			"its own: %w; billet leaves it alone, so find out what it is, and remove %s once nothing a pull "+
			"made is mounted", mnt, err, record)
	} else if err != nil {
		return fmt.Errorf("%s, which a pull that did not finish left, may still be mounted: %w; unmount it, "+
			"then remove %s", mnt, err, record)
	}

	if err := containerimage.ClearMount(stateDir); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "unmounted %s, which a pull that did not finish left; remove %s when nothing "+
		"else needs it\n", mnt, filepath.Dir(mnt))

	return nil
}

// mountGoneElsewhere says whether a recorded mount was taken somewhere this process
// cannot reach and is proved gone, naming how; "" with no error says it was taken
// here, where ReclaimMount judges it. A REBOOT IS THE ONE PROOF: a mount lives in the
// namespace that took it, and in any copy another namespace made of it, until the
// host next boots. No process in its namespace proves nothing, since a descriptor or a
// bind mount holds a namespace too, a pid namespace hides processes, and a copy
// outlives it. So one taken in this boot in another namespace (a hand-run pull's on the
// host, seen from the refresh unit's PrivateTmp, or a killed refresh's, seen from the
// host) keeps its record, and an error says what the operator can do.
func mountGoneElsewhere(left containerimage.Mount, record string) (string, error) {
	boot, namespace, err := mountOrigin()
	if err != nil {
		return "", fmt.Errorf("cannot tell where this process is: %w", err)
	}

	if left.Boot != boot {
		return "the boot it was taken in", nil
	}

	if left.Namespace == namespace {
		return "", nil
	}

	return "", fmt.Errorf("it was taken in mount namespace %s, which this process is not in, so whether it is "+
		"still mounted cannot be told from here: if a pull run by hand took it, run `sudo billet images reap` "+
		"from a shell on the host; if the refresh timer took it, only a reboot proves it gone, and the "+
		"first pull or reap after it clears %s", left.Namespace, record)
}

// mountAndImport is importRootfs between its mount point and its unmount.
func mountAndImport(ctx context.Context, env cli.Env, tools containerTools, raw, mnt string,
	labels map[string]string, tag string,
) ([]string, string, error) {
	if err := tools.MountReadOnly(ctx, raw, mnt); err != nil {
		return nil, "", fmt.Errorf("billet images pull: could not mount the image read-only: %w", err)
	}

	imageEnv, err := readImageEnv(mnt)
	if err != nil {
		return nil, "", err
	}

	fmt.Fprintf(env.Stdout, "importing the image into docker as %s\n", tag)

	id, err := tools.Import(ctx, mnt, containerExcludes, imageChanges(imageEnv, labels), tag)
	if err != nil {
		return nil, "", fmt.Errorf("billet images pull: the image could not be imported into docker: %w", err)
	}

	return imageEnv, id, nil
}

// readImageEnv reads the environment the image's jobs get, from inside the mounted
// image and never through a link out of it.
func readImageEnv(mnt string) ([]string, error) {
	root, err := os.OpenRoot(mnt)
	if err != nil {
		return nil, fmt.Errorf("billet images pull: cannot open the mounted image: %w", err)
	}
	defer func() { _ = root.Close() }()

	// THE DIRECTORY AS A DIRECTORY, so a FIFO or a device in its place is refused rather
	// than opened, and THE FILE THROUGH regularfile, which opens nothing but a regular
	// file and follows no link at its name: a pull runs as root and must not wait on,
	// or open, whatever an image put there.
	etc, err := root.OpenFile(filepath.Dir(imageEnvPath), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("billet images pull: the image has no /%s directory billet can read: %w",
			filepath.Dir(imageEnvPath), err)
	}
	defer func() { _ = etc.Close() }()

	f, _, err := regularfile.OpenAt(etc, filepath.Base(imageEnvPath))
	if err != nil {
		return nil, fmt.Errorf("billet images pull: the image has no regular /%s, so it is not a billet "+
			"guest image a container can be made of: %w", imageEnvPath, err)
	}
	defer func() { _ = f.Close() }()

	body, err := regularfile.ReadAllLimited(f, "/"+imageEnvPath, maxImageEnvBytes)
	if err != nil {
		return nil, fmt.Errorf("billet images pull: %w", err)
	}

	return parseImageEnv(body)
}

// parseImageEnv reads the image's NAME=VALUE lines, and adds the account variables the
// guest's agent sets for a job, since a container's process is not a login either.
//
// NOTHING THE IMAGE WROTE IS QUOTED: a line is refused by its number.
func parseImageEnv(body []byte) ([]string, error) {
	var (
		out  []string
		seen = map[string]bool{}
	)

	lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
	if len(lines) > maxImageEnvLines {
		return nil, fmt.Errorf("billet images pull: the image's environment has %d lines, past the %d "+
			"it may", len(lines), maxImageEnvLines)
	}

	for i, line := range lines {
		if line == "" {
			continue
		}

		key, _, ok := strings.Cut(line, "=")
		if !ok || !envName.MatchString(key) || strings.ContainsAny(line, "\r\x00") {
			return nil, fmt.Errorf("billet images pull: line %d of the image's environment is not "+
				"NAME=VALUE", i+1)
		}

		if seen[key] {
			return nil, fmt.Errorf("billet images pull: line %d of the image's environment names a "+
				"variable twice", i+1)
		}

		seen[key] = true
		out = append(out, line)
	}

	if !seen["ImageOS"] {
		return nil, errors.New("billet images pull: the image's environment names no ImageOS, so its " +
			"jobs would not see what a hosted runner exports")
	}

	for _, kv := range []string{"HOME=/home/runner", "USER=runner", "LOGNAME=runner"} {
		key, _, _ := strings.Cut(kv, "=")
		if !seen[key] {
			out = append(out, kv)
		}
	}

	return out, nil
}

// imageChanges are the Dockerfile instructions an import gives the image: the
// environment, the runner's account and directory, the command a tier runs by
// default, and the labels, in a stable order.
func imageChanges(imageEnv []string, labels map[string]string) []string {
	changes := make([]string, 0, len(imageEnv)+len(labels)+3)

	for _, kv := range imageEnv {
		key, value, _ := strings.Cut(kv, "=")
		changes = append(changes, "ENV "+key+"="+dockerfileQuote(value))
	}

	changes = append(changes,
		"USER runner",
		"WORKDIR "+runnerDir,
		`CMD ["./run.sh"]`)

	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		changes = append(changes, "LABEL "+k+"="+dockerfileQuote(labels[k]))
	}

	return changes
}

// dockerfileQuote quotes a value as the Dockerfile parser reads a double-quoted word:
// a backslash escapes the next character, and `$` would otherwise expand.
func dockerfileQuote(v string) string {
	var b strings.Builder

	b.WriteByte('"')

	for _, r := range v {
		switch r {
		case '"', '\\', '$':
			b.WriteByte('\\')
		}

		b.WriteRune(r)
	}

	b.WriteByte('"')

	return b.String()
}

// checkImageConfig holds the imported image to what the pull asked of it, so a CLI or
// a parser that read a change differently is found here rather than in a job.
func checkImageConfig(ctx context.Context, tools containerTools, id string, imageEnv []string,
	labels map[string]string,
) error {
	got, err := tools.Inspect(ctx, id)
	if err != nil {
		return fmt.Errorf("billet images pull: could not read the imported image back: %w", err)
	}

	for _, kv := range imageEnv {
		if !slices.Contains(got.Env, kv) {
			key, _, _ := strings.Cut(kv, "=")

			return fmt.Errorf("billet images pull: the imported image does not carry %s as it was "+
				"asked to, so it was not recorded", key)
		}
	}

	for k, v := range labels {
		if got.Labels[k] != v {
			return fmt.Errorf("billet images pull: the imported image does not carry the label %s, so "+
				"it was not recorded", k)
		}
	}

	switch {
	case got.User != "runner":
		return errors.New("billet images pull: the imported image does not run as the runner account")
	case got.WorkingDir != runnerDir:
		return errors.New("billet images pull: the imported image does not start in the runner's directory")
	case !slices.Equal(got.Cmd, []string{"./run.sh"}):
		return errors.New("billet images pull: the imported image does not run the runner by default")
	}

	return nil
}

// probeContainerImage runs the image once, with no network, and requires its runner
// to be the one the manifest names, the runner account's sudo to work, and the hosted
// environment to be there: what a job on it depends on before its first step.
//
// NOTHING THE CONTAINER PRINTS IS QUOTED; its lines are compared.
func probeContainerImage(ctx context.Context, env cli.Env, tools containerTools, deployment, generation, id string,
	manifest *imagesource.Manifest,
) error {
	name := "billetprobe-" + deployment + "-" + generation

	fmt.Fprintf(env.Stdout, "proving the image runs its runner\n")

	// BOUNDED: a runner that never answers must not hold the record's lock until the
	// unit is killed.
	pctx, pcancel := context.WithTimeout(ctx, probeWait)
	defer pcancel()

	out, runErr := tools.Run(pctx, []string{
		"--name", name, "--label", labelProbe + "=" + deployment,
		"--pull", "never", "--network", "none",
		"--entrypoint", "/bin/bash", id, "-c", probeScript,
	}, 4<<10)

	rctx, cancel := cleanupContext(ctx)
	defer cancel()

	if gone, err := tools.RemoveContainer(rctx, name); err != nil || !gone {
		return fmt.Errorf("billet images pull: the probe container %s was not proved gone, so the "+
			"image was not recorded: %w", name, errors.Join(err, runErr))
	}

	if runErr != nil {
		return fmt.Errorf("billet images pull: the image's probe did not run, so it was not recorded: %w",
			runErr)
	}

	fields := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if m := runnerVersionLine.FindStringSubmatch(line); m != nil {
			fields["runner"] = m[1]

			continue
		}

		if key, value, ok := strings.Cut(line, "="); ok && (key == "sudo" || key == "imageos") {
			fields[key] = value
		}
	}

	switch {
	case fields["runner"] != manifest.RunnerVersion:
		return fmt.Errorf("billet images pull: the image's runner did not answer as %s, the version "+
			"its manifest names, so it was not recorded", manifest.RunnerVersion)
	case fields["sudo"] != "0":
		return errors.New("billet images pull: the runner account's sudo does not work in the image, " +
			"which hosted workflows use, so it was not recorded")
	case fields["imageos"] != "1":
		return errors.New("billet images pull: the image's process does not see ImageOS, so its jobs " +
			"would not see the hosted environment; it was not recorded")
	}

	return nil
}

// probeWait bounds the probe container: the runner answers its version in seconds.
const probeWait = 2 * time.Minute

// probeScript is what the probe runs, as the image's own user in its own directory.
const probeScript = `printf 'runner=%s\n' "$(./bin/Runner.Listener --version 2>/dev/null | head -n 1)"
if sudo -n true >/dev/null 2>&1; then echo sudo=0; else echo sudo=1; fi
if [ -n "${ImageOS:-}" ]; then echo imageos=1; else echo imageos=0; fi
`

// completeInContainer installs what this deployment accepts of what the image leaves
// out, with the image's own completer (completion contract 1), in a container of the
// base image, and flattens the result into the final image.
//
// IN A CONTAINER, NEVER A CHROOT ON THE HOST: an unprivileged container is the
// boundary every job on a Docker node already runs in, and a root chroot can mount,
// load modules and reach the host's devices. FLATTENED, NOT COMMITTED: overlay2 copies
// a file up on any change of its mode, and the completer's closing `chmod -R` of /opt
// and /usr/share would carry a second copy of each in a committed layer.
func completeInContainer(ctx context.Context, env cli.Env, cfg *config.Config, tools containerTools,
	deployment, generation, baseID string, plan completionPlan, labels map[string]string, tag string,
	wait time.Duration,
) (string, map[string]string, []string, error) {
	name := "billetcomplete-" + deployment + "-" + generation

	fmt.Fprintf(env.Stdout, "completing the image with %s, in a container\n",
		strings.Join(plan.names(), ", "))

	reportDir, err := os.MkdirTemp(cfg.Node.StateDir, ".completion-")
	if err != nil {
		return "", nil, nil, fmt.Errorf("billet images pull: cannot make the completion's report "+
			"directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(reportDir) }()

	args := make([]string, 0, 20+len(plan.Install))
	args = append(args,
		"--name", name, "--label", labelCompletion+"="+deployment,
		"--pull", "never", "--user", "0",
		"--cpus", strconv.Itoa(completionVCPU), "--memory", strconv.FormatInt(int64(completionMemory), 10),
		"-e", "BILLET_COMPLETION_REPORT=/run/billet-completion/report",
		"-v", reportDir+":/run/billet-completion",
		"--entrypoint", "/opt/billet/complete/run",
		baseID)
	args = append(args, plan.names()...)

	runCtx, cancel := context.WithTimeout(ctx, wait)
	if _, err := tools.Run(runCtx, args, 0); err != nil {
		fmt.Fprintln(env.Stdout, "the completer did not exit 0, which decides nothing; its report does")
	}

	// READ BEFORE THE CANCEL, which would otherwise be what it reports.
	cutOff := runCtx.Err() != nil

	cancel()

	// THE COMPLETER'S STATUS DECIDES NOTHING (completion contract 1); its report does.
	// A run cut off by its bound, though, left a container that may still be writing.
	removeCompletion := func() error {
		rctx, cancel := cleanupContext(ctx)
		defer cancel()

		gone, err := tools.RemoveContainer(rctx, name)
		if err != nil || !gone {
			return fmt.Errorf("billet images pull: %w; %s is left in place: %w",
				errCompletionLeftRunning, name, errors.Join(err, errors.New("not proved gone")))
		}

		return nil
	}

	if cutOff {
		return "", nil, nil, errors.Join(fmt.Errorf("billet images pull: the completion ran past its "+
			"%s, so nothing was recorded", wait), removeCompletion())
	}

	body, err := regularfile.ReadFile(filepath.Join(reportDir, "report"), maxGuestReportBytes,
		regularfile.Options{NoFollow: true})
	if err != nil {
		return "", nil, nil, errors.Join(fmt.Errorf("billet images pull: the completion wrote no report "+
			"billet could read, so nothing was recorded: %w", err), removeCompletion())
	}

	installed, err := checkContainerCompletionReport(string(body), plan)
	if err != nil {
		return "", nil, nil, errors.Join(err, removeCompletion())
	}

	// THE COMPLETER WROTE THE ENVIRONMENT AGAIN, with what its components added.
	envTar, err := tools.CopyOut(ctx, name, "/"+imageEnvPath, maxImageEnvBytes+(16<<10))
	if err != nil {
		return "", nil, nil, errors.Join(fmt.Errorf("billet images pull: could not read the completed "+
			"image's environment: %w", err), removeCompletion())
	}

	envBody, err := singleFileFromTar(envTar, filepath.Base(imageEnvPath), maxImageEnvBytes)
	if err != nil {
		return "", nil, nil, errors.Join(err, removeCompletion())
	}

	imageEnv, err := parseImageEnv(envBody)
	if err != nil {
		return "", nil, nil, errors.Join(err, removeCompletion())
	}

	fmt.Fprintf(env.Stdout, "flattening the completed image into %s\n", tag)

	id, err := tools.ExportImport(ctx, name, imageChanges(imageEnv, labels), tag)
	if err != nil {
		return "", nil, nil, errors.Join(fmt.Errorf("billet images pull: the completed image could not "+
			"be flattened: %w", err), removeCompletion())
	}

	if err := removeCompletion(); err != nil {
		// THE FLATTENED IMAGE IS WHOLE, and is removed by the caller with everything
		// this pull made; the container is what is left.
		return "", nil, nil, errors.Join(err, removeImageQuietly(ctx, tools, tag))
	}

	return id, installed, imageEnv, nil
}

func removeImageQuietly(ctx context.Context, tools containerTools, ref string) error {
	rctx, cancel := cleanupContext(ctx)
	defer cancel()

	if gone, err := tools.RemoveImage(rctx, ref); err != nil || !gone {
		return fmt.Errorf("%s was not removed: %w", ref, err)
	}

	return nil
}

// checkContainerCompletionReport judges what the completer wrote: its lines alone,
// since in a container there is no mount, unmount or filesystem check to report.
func checkContainerCompletionReport(body string, plan completionPlan) (map[string]string, error) {
	fields, err := completionReportFields(body, maxReportLines)
	if err != nil {
		return nil, err
	}

	return checkCompleterLines(fields, plan, []string{"installed", "failed"})
}

// singleFileFromTar reads the one regular file named name out of the tar stream
// `docker cp` wrote, refusing anything else in it.
func singleFileFromTar(body []byte, name string, limit int64) ([]byte, error) {
	tr := tar.NewReader(strings.NewReader(string(body)))

	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("billet images pull: the completed image's environment did not arrive "+
			"as an archive: %w", err)
	}

	if hdr.Typeflag != tar.TypeReg || hdr.Name != name || hdr.Size > limit {
		return nil, errors.New("billet images pull: the completed image's environment is not a " +
			"regular file of a size billet reads")
	}

	data, err := io.ReadAll(io.LimitReader(tr, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("billet images pull: the completed image's environment could not be "+
			"read: %w", errors.Join(err, fs.ErrInvalid))
	}

	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return nil, errors.New("billet images pull: the completed image's environment arrived with " +
			"more beside it")
	}

	return data, nil
}

// shortID is an image id as docker displays it.
func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}

	return id
}
