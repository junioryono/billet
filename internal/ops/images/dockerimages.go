package images

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/containerimage"
	"github.com/junioryono/billet/internal/imagesource"
	"github.com/junioryono/billet/internal/provider/firecracker"
)

// defaultDockerKeep is how many images of each name a Docker node's refresh leaves: the
// one its tiers run and one to fall back to. Each is the whole toolset, about 70 GB of
// containerd's store (measured 2026-11-30, ADR-037's record).
const defaultDockerKeep = 2

// refreshDockerPull is the pull a refresh runs on a Docker node, a seam so a test sees
// what it decided without making an image.
var refreshDockerPull = func(ctx context.Context, env cli.Env, cfgPath, image string) error {
	return cmdImagesPull(ctx, env, []string{"--config", cfgPath, image})
}

// dockerRecord is this node's record and the deployment it is read for. No identity
// yet is no record.
func dockerRecord(cfg *config.Config) (containerimage.Record, string, bool, error) {
	deployment, known, err := app.PeekNodeDeploymentID(cfg)
	if err != nil {
		return containerimage.Record{}, "", false, fmt.Errorf("could not read this node's deployment "+
			"identity: %w", err)
	}

	if !known {
		return containerimage.Record{}, "", false, nil
	}

	rec, ok, err := containerimage.Read(cfg.Node.StateDir)
	if err != nil || !ok || rec.Deployment != deployment {
		return containerimage.Record{}, deployment, false, err
	}

	return rec, deployment, true, nil
}

// listDockerImages prints what this Docker node made, newest first per name.
func listDockerImages(env cli.Env, cfg *config.Config, only string) error {
	rec, _, ok, err := dockerRecord(cfg)
	if err != nil {
		return fmt.Errorf("billet images list: %w", err)
	}

	names := DockerTierImages(cfg)
	if only != "" {
		names = []string{only}
	}

	if ok {
		for i := range rec.Images {
			if name := rec.Images[i].Name; only == "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}

	if len(names) == 0 {
		fmt.Fprintln(env.Stdout, "no docker tier names <name>@verified, and this node has made no image")

		return nil
	}

	withdrawn := rec.Withdrawn()
	for i := range withdrawn {
		if img := &withdrawn[i]; only == "" || img.Name == only {
			fmt.Fprintf(env.Stdout, "%s@%s (withdrawn, kept while a container uses it)  image %s\n", img.Name,
				img.Generation, shortID(img.ID))
		}
	}

	for _, name := range names {
		images := rec.Of(name)
		if len(images) == 0 {
			fmt.Fprintf(env.Stdout, "%s: none made on this node; `sudo billet images pull` makes one\n", name)

			continue
		}

		for i := range images {
			img := &images[i]
			mark := ""
			if i == 0 {
				mark = " (@verified)"
			}

			installed := "nothing left out installed"
			if len(img.Installed) > 0 {
				var parts []string
				for c, v := range img.Installed {
					parts = append(parts, c+" "+v)
				}

				slices.Sort(parts)
				installed = strings.Join(parts, ", ")
			}

			fmt.Fprintf(env.Stdout, "%s@%s%s  image %s  runner %s  built %s  %s\n", name, img.Generation, mark,
				shortID(img.ID), img.RunnerVersion, img.BuiltAt.Format(time.DateOnly), installed)
		}
	}

	return nil
}

// reapDockerImages removes all but the keep newest images of each name, never the
// newest, under the record's lock: the image first, through docker, which refuses one
// a container still uses, and its entry only once it is proved gone.
func reapDockerImages(ctx context.Context, env cli.Env, cfg *config.Config, only string, keep int, dryRun bool) error {
	if keep < 1 {
		keep = 1
	}

	_, deployment, _, err := dockerRecord(cfg)
	if err != nil {
		return fmt.Errorf("billet images reap: %w", err)
	}

	if deployment == "" {
		fmt.Fprintln(env.Stdout, "this node has no deployment identity yet, so it has made no image; nothing to reap")

		return nil
	}

	release, err := containerimage.Lock(ctx, cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet images reap: %w", err)
	}

	defer func() {
		if err := release(); err != nil {
			fmt.Fprintf(env.Stdout, "warning: the container image lock was not released: %v\n", err)
		}
	}()

	// READ AGAIN UNDER THE LOCK, which a pull may have held while the first read ran.
	rec, _, _, err := dockerRecord(cfg)
	if err != nil {
		return fmt.Errorf("billet images reap: %w", err)
	}

	tools := newContainerTools()

	// WHAT A PULL MADE AND NEVER RECORDED goes too: nothing names it, so nothing else
	// would ever find it.
	// A PULL KILLED IN ITS PROBE OR COMPLETION LEFT A CONTAINER, which pins its image
	// against the sweep below: the containers go first.
	// A REAP GOES ON: it takes no mount, so it loses nothing the record names.
	if err := reclaimMount(env, tools, cfg.Node.StateDir, dryRun); err != nil {
		fmt.Fprintf(env.Stdout, "warning: %v\n", err)
	}

	if err := sweepPullContainers(ctx, env, tools, deployment, dryRun); err != nil {
		return fmt.Errorf("billet images reap: %w", err)
	}

	sweepUnrecordedImages(ctx, env, tools, cfg, deployment, dryRun)

	var names []string

	for i := range rec.Images {
		if name := rec.Images[i].Name; (only == "" || name == only) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	var errs []error

	// WHAT AN OPERATOR WITHDREW GOES FIRST, once docker will remove it.
	withdrawn := rec.Withdrawn()
	for i := range withdrawn {
		img := &withdrawn[i]

		// A REAP OF ONE NAME is of that name's images only.
		if only != "" && img.Name != only {
			continue
		}

		if dryRun {
			fmt.Fprintf(env.Stdout, "would remove %s@%s, withdrawn\n", img.Name, img.Generation)

			continue
		}

		if err := removeWithdrawn(ctx, env, tools, cfg, deployment, img); err != nil {
			errs = append(errs, err)
		}
	}

	for _, name := range names {
		images := rec.Of(name)
		if len(images) <= keep {
			continue
		}

		for i := range images[keep:] {
			img := &images[keep+i]

			if dryRun {
				fmt.Fprintf(env.Stdout, "would remove %s@%s (image %s)\n", name, img.Generation, shortID(img.ID))

				continue
			}

			gone, err := tools.RemoveImage(ctx, img.ID)
			if err != nil || !gone {
				errs = append(errs, fmt.Errorf("%s@%s was kept: %w", name, img.Generation,
					errors.Join(err, errors.New("not proved gone"))))

				continue
			}

			if err := containerimage.Remove(cfg.Node.StateDir, deployment, name, img.Generation); err != nil {
				errs = append(errs, err)

				continue
			}

			fmt.Fprintf(env.Stdout, "removed %s@%s\n", name, img.Generation)
		}
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("billet images reap: %w", err)
	}

	return nil
}

// unpromoteDockerImage withdraws name@generation from what `<name>@verified` resolves
// to, so the next launch runs the one before it, and then removes its image. The only
// image of its name is refused: a withdrawal that left a tier nothing to run is a
// pull's to replace, not this command's.
//
// THE ENTRY IS WITHDRAWN FIRST: a bad image is withdrawn while jobs still run on it,
// which is when withdrawing matters, and docker refuses to remove an image a container
// uses. It stays recorded, as withdrawn, until docker has removed it: every reap asks
// again, and only then is the entry removed.
func unpromoteDockerImage(ctx context.Context, env cli.Env, cfg *config.Config, spec string) error {
	name, generation, found := strings.Cut(spec, "@")
	if !found || name == "" || generation == "" {
		return errors.New("usage: billet images unpromote <image@generation>")
	}

	release, err := containerimage.Lock(ctx, cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet images unpromote: %w", err)
	}

	defer func() {
		if err := release(); err != nil {
			fmt.Fprintf(env.Stdout, "warning: the container image lock was not released: %v\n", err)
		}
	}()

	rec, deployment, ok, err := dockerRecord(cfg)
	if err != nil {
		return fmt.Errorf("billet images unpromote: %w", err)
	}

	images := rec.Of(name)

	i := slices.IndexFunc(images, func(img containerimage.Image) bool { return img.Generation == generation })
	if !ok || i < 0 {
		return fmt.Errorf("billet images unpromote: this node has made no %s", spec)
	}

	if len(images) == 1 {
		return fmt.Errorf("billet images unpromote: %s is the only %s this node has, so a tier naming "+
			"%s@verified would have nothing to run; pull another first", spec, name, name)
	}

	if err := containerimage.Withdraw(cfg.Node.StateDir, deployment, name, generation); err != nil {
		return fmt.Errorf("billet images unpromote: %w", err)
	}

	next := images[0]
	if i == 0 {
		next = images[1]
	}

	fmt.Fprintf(env.Stdout, "withdrew %s; %s@verified runs %s@%s\n", spec, name, name, next.Generation)

	if err := removeWithdrawn(ctx, env, newContainerTools(), cfg, deployment, &images[i]); err != nil {
		return fmt.Errorf("billet images unpromote: %w", err)
	}

	return nil
}

// removeWithdrawn asks docker to remove a withdrawn image and removes its entry once
// docker has. One a container still uses is kept, recorded as withdrawn, and said.
func removeWithdrawn(ctx context.Context, env cli.Env, tools containerTools, cfg *config.Config, deployment string,
	img *containerimage.Image,
) error {
	gone, err := tools.RemoveImage(ctx, img.ID)
	if err != nil || !gone {
		fmt.Fprintf(env.Stdout, "%s@%s's image %s was kept, which a container may still use: a reap removes "+
			"it once nothing does (%v)\n", img.Name, img.Generation, shortID(img.ID), err)

		return nil
	}

	if err := containerimage.Remove(cfg.Node.StateDir, deployment, img.Name, img.Generation); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "removed %s@%s, withdrawn\n", img.Name, img.Generation)

	return nil
}

// refreshDockerImages takes up a newer published image on a Docker node: for each name
// its tiers run, a pull when the channel's image was built after the newest this node
// made, or when what this deployment accepts changed since, then a reap.
func refreshDockerImages(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string, keep int,
	dryRun bool,
) error {
	names := DockerTierImages(cfg)
	if len(names) == 0 {
		fmt.Fprintln(env.Stdout, "no docker tier on this node names <name>@verified; nothing to do.")

		return nil
	}

	manifest, err := fetchImageManifest(ctx, env, cfg)
	if err != nil {
		return err
	}

	if err := manifest.Usable(firecracker.GuestContract, hostArch()); err != nil {
		return fmt.Errorf("billet images refresh: the channel's image cannot be made into a container "+
			"by this billet: %w", err)
	}

	rec, _, _, err := dockerRecord(cfg)
	if err != nil {
		return fmt.Errorf("billet images refresh: %w", err)
	}

	accepted, err := acceptedComponents(cfg)
	if err != nil {
		return fmt.Errorf("billet images refresh: %w", err)
	}

	tools := newContainerTools()

	var errs []error

	for _, name := range names {
		why := dockerRefreshDue(rec, name, manifest, accepted)

		// AN IMAGE THE RECORD NAMES AND DOCKER NO LONGER HAS is one every launch now
		// refuses (a prune took it), and only a pull puts it back. One docker could not
		// say anything about is not current either.
		if newest, ok := rec.Newest(name); why == "" && ok {
			present, err := imagePresent(ctx, tools, newest.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("billet images refresh: could not tell whether docker still "+
					"has %s@%s: %w", name, newest.Generation, err))

				continue
			}

			if !present {
				why = fmt.Sprintf("docker no longer has %s@%s, the newest this node made", name, newest.Generation)
			}
		}

		if why == "" {
			fmt.Fprintf(env.Stdout, "%s is current with the channel's image of %s; nothing to pull\n", name,
				manifest.BuiltAt.Format(time.DateOnly))

			continue
		}

		if dryRun {
			fmt.Fprintf(env.Stdout, "would pull %s: %s\n", name, why)

			continue
		}

		fmt.Fprintf(env.Stdout, "pulling %s: %s\n", name, why)

		if err := refreshDockerPull(ctx, env, cfgPath, name); err != nil {
			errs = append(errs, err)

			continue
		}

		if keep > 0 {
			if err := reapDockerImages(ctx, env, cfg, name, keep, false); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

// imagePresent says whether docker has the image id, from its own answer: "no such
// image" is absence, and any other failure could not tell.
func imagePresent(ctx context.Context, tools containerTools, id string) (bool, error) {
	_, err := tools.Inspect(ctx, id)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNoSuchImage):
		return false, nil
	default:
		return false, err
	}
}

// dockerRefreshDue says why name needs a pull, or nothing when it does not.
func dockerRefreshDue(rec containerimage.Record, name string, manifest *imagesource.Manifest,
	accepted []config.ImageComponent,
) string {
	newest, ok := rec.Newest(name)
	if !ok {
		return "this node has made none"
	}

	if newest.BuiltAt.Before(manifest.BuiltAt) {
		return fmt.Sprintf("the channel's image was built %s, after %s's %s", manifest.BuiltAt.Format(time.DateOnly),
			newest.Generation, newest.BuiltAt.Format(time.DateOnly))
	}

	if missing, unaccepted := componentsGap(newest.LeftOut, newest.Installed, accepted); len(missing) > 0 ||
		len(unaccepted) > 0 {
		return fmt.Sprintf("what this deployment accepts changed (lacks %v, carries %v no longer accepted)",
			missing, unaccepted)
	}

	return ""
}

// ReportDockerImages says, for `billet check` on a Docker node, what each image its
// tiers name as `@verified` resolves to: none (and the command that makes one), or
// the image, its age and what it lacks of what this deployment accepts. A report: a
// tier with nothing to run refuses its own launches, naming the command.
func ReportDockerImages(ctx context.Context, env cli.Env, cfg *config.Config) {
	names := DockerTierImages(cfg)
	if len(names) == 0 {
		return
	}

	rec, _, _, err := dockerRecord(cfg)
	if err != nil {
		fmt.Fprintf(env.Stdout, "image    UNKNOWN: this node's container images could not be read: %v\n", err)

		return
	}

	accepted, accErr := acceptedComponents(cfg)
	tools := newContainerTools()

	for _, name := range names {
		newest, ok := rec.Newest(name)
		if !ok {
			fmt.Fprintf(env.Stdout, "image    %s@verified: none made on this node, so its tiers refuse "+
				"every job; run `sudo billet images pull` once the node has registered\n", name)

			continue
		}

		switch present, err := imagePresent(ctx, tools, newest.ID); {
		case err != nil:
			fmt.Fprintf(env.Stdout, "image    %s@%s: UNKNOWN whether docker still has it: %v\n", name,
				newest.Generation, err)
		case !present:
			fmt.Fprintf(env.Stdout, "image    %s@%s is recorded and docker no longer has it, so its tiers "+
				"refuse every job; run `sudo billet images pull`\n", name, newest.Generation)

			continue
		}

		fmt.Fprintf(env.Stdout, "image    %s@verified is %s (runner %s, built %s, %d days ago)\n", name,
			newest.Generation, newest.RunnerVersion, newest.BuiltAt.Format(time.DateOnly),
			int(time.Since(newest.BuiltAt).Hours()/24))

		if accErr != nil {
			continue
		}

		if missing, _ := componentsGap(newest.LeftOut, newest.Installed, accepted); len(missing) > 0 {
			fmt.Fprintf(env.Stdout, "image    %s@%s lacks %s, which this deployment accepts; the next "+
				"refresh, or `sudo billet images pull`, makes one with it\n", name, newest.Generation,
				strings.Join(missing, ", "))
		}
	}
}
