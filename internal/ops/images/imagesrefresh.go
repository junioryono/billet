package images

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/imagesource"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// refreshStore is what a refresh asks the cluster: which generation of an image
// is newest.
//
// AN INTERFACE SO THE DECISION IS TESTABLE. What matters here is not what
// NewestGeneration does but what the refresh does with the answer — pull, or not
// — and that is observable only if a test can supply the answer.
type refreshStore interface {
	NewestGeneration(ctx context.Context, image string) (ceph.Generation, bool, error)
	componentsReader
}

// The seams a refresh runs through, so a test can see what it decided without a
// cluster, a signed channel or a two-gigabyte download.
var (
	openRefreshStore = func(cfg *config.Config) (refreshStore, error) {
		return ceph.New(*cfg.Node.Ceph)
	}
	fetchImageManifest = func(ctx context.Context, env cli.Env, cfg *config.Config) (*imagesource.Manifest, error) {
		manifest, _, err := resolveImageManifest(ctx, env, cfg, stageOptions{})

		return manifest, err
	}
	refreshPull = func(ctx context.Context, env cli.Env, cfgPath, image string) error {
		return cmdImagesPull(ctx, env, []string{"--config", cfgPath, "--verify", image})
	}
	refreshReap = func(ctx context.Context, env cli.Env, cfgPath, image string, keep int) error {
		return cmdImagesReap(ctx, env, []string{"--config", cfgPath, "--keep", strconv.Itoa(keep),
			image})
	}
)

// cmdImagesRefresh takes up a newer published guest image, when there is one.
//
// THE OTHER HALF OF AN AUTOMATIC UPDATE. A release is a binary; the runner a job
// runs in is a guest image billet publishes weekly, and GitHub stops queueing
// work to a runner about thirty days after a newer one ships. This is what
// billet-images-refresh.timer runs daily so a node that updates its binary also updates
// what it boots.
//
// NEWER THAN WHAT IS IMPORTED, NOT MERELY OLD. A generation is named for the
// moment it was imported, which is always after the build it came from, so a
// newest generation older than the channel's build time proves a newer image
// exists and one at or after it proves there is nothing to do. No new cluster
// metadata is needed for that, and the same image is never imported twice.
//
// PULL, VERIFY, PROMOTE, THEN REAP — through the same commands an operator runs,
// so a refresh cannot do anything a person could not. The reap keeps the three
// newest verified generations per guest contract, which is what the
// documentation has always used as its example; it never removes what a tier
// pins or a job is booting.
func cmdImagesRefresh(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet images refresh", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	keep := fs.Int("keep", 3, "how many verified generations to leave per guest contract "+
		"after a pull, or on a docker node how many images of each name (default 2 there); 0 reaps nothing")
	dryRun := fs.Bool("dry-run", false, "say what would be pulled and pull nothing")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// A CONTROL-PLANE-ONLY HOST IS NOTHING TO DO, NOT A FAULT. The package enables
	// the timer on every host and the Mac installs the agent beside every server,
	// so this runs daily where nothing boots a guest; a red unit there would be a
	// standing false alarm.
	if cfg.Node == nil {
		fmt.Fprintf(env.Stdout, "this host has no node section, so nothing here boots a guest image; "+
			"nothing to do.\n")

		return nil
	}

	// WHATEVER release.automatic SAYS: where a recorded runner sits in GitHub's window
	// changes without the image changing, and asking updates nothing (ADR-021).
	if cfg.Node.Provider == config.ProviderTart && !*dryRun {
		if err := refreshTartVerified(ctx, env, cfg); err != nil {
			return err
		}
	}

	if !cfg.Release.AutomaticUpdates() {
		fmt.Fprintf(env.Stdout, "release.automatic is false, so guest images are left to an operator; "+
			"nothing to do.\n")

		return nil
	}

	switch cfg.Node.Provider {
	case config.ProviderTart:
		// PULLED IF ABSENT, AND NOTHING MORE. A tart tier names an OCI image by
		// tag, and this does not re-pull a tag that moved underneath one already
		// in the store — tens of gigabytes on a schedule for an image that may not
		// have changed is a decision a person makes. What it does is make sure
		// every configured image is present.
		//
		// A `@verified` REFERENCE IS THE EXCEPTION: a tag that moved is verified, since
		// a tier names the newest billet proved to boot, and it is never pulled here.
		if *dryRun {
			fmt.Fprintf(env.Stdout, "a tart node pulls only images that are absent; nothing is "+
				"compared against a channel\n")

			return verifyDueTartImages(ctx, env, cfg, true)
		}

		return errors.Join(tartPullAbsent(ctx, env, cfg), verifyDueTartImages(ctx, env, cfg, false))

	case config.ProviderFirecracker:
		return refreshFirecrackerImages(ctx, env, cfg, *cfgPath, *keep, *dryRun)

	case config.ProviderDocker:
		// EACH IMAGE IS THE WHOLE TOOLSET, so a docker node keeps two unless told.
		dockerKeep := defaultDockerKeep

		fs.Visit(func(f *flag.Flag) {
			if f.Name == "keep" {
				dockerKeep = *keep
			}
		})

		return refreshDockerImages(ctx, env, cfg, *cfgPath, dockerKeep, *dryRun)

	default:
		fmt.Fprintf(env.Stdout, "a %s node boots no image billet publishes; nothing to do.\n",
			cfg.Node.Provider)

		return nil
	}
}

// refreshFirecrackerImages compares each configured image against the channel
// and takes up the ones the channel has moved past.
func refreshFirecrackerImages(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string,
	keep int, dryRun bool,
) error {
	if cfg.Node.Ceph == nil {
		return errors.New("billet images refresh: this config names no ceph cluster, so " +
			"there is nowhere to import an image to")
	}

	configured, err := FirecrackerTierImages(cfg)
	if err != nil {
		return err
	}

	if len(configured) == 0 {
		fmt.Fprintf(env.Stdout, "no firecracker tier on this node names an image; nothing to do.\n")

		return nil
	}

	manifest, err := fetchImageManifest(ctx, env, cfg)
	if errors.Is(err, imagesource.ErrNoImageForMachine) {
		// FINAL UNTIL THE CHANNEL MOVES, and no fault of this host's: the signed
		// channel says its release carries no image for this machine.
		fmt.Fprintf(env.Stdout, "the channel's current release carries no guest image for %s; "+
			"nothing to do: %v\n", hostArch(), err)

		return nil
	}

	if err != nil {
		return err
	}

	// AN IMAGE THIS BUILD CANNOT IMPORT IS SAID SO HERE, once, rather than by a
	// pull per configured image that each fail the same way.
	if err := manifest.Usable(firecracker.GuestContract, hostArch()); err != nil {
		return fmt.Errorf("billet images refresh: the channel's image cannot be imported "+
			"by this billet: %w", err)
	}

	store, err := openRefreshStore(cfg)
	if err != nil {
		return err
	}

	accepted, err := acceptedComponents(cfg)
	if err != nil {
		return fmt.Errorf("billet images refresh: %w", err)
	}

	var problems []error

	for _, configured := range configured {
		// THE BARE NAME. A tier says `@verified` or an exact generation; a pull
		// publishes a new generation of the image and verification advances the
		// alias, exactly as `images pull` with no argument already does.
		image, _, _ := strings.Cut(configured, "@")

		due, why, err := refreshDue(ctx, store, image, manifest, accepted)
		if err != nil {
			problems = append(problems, err)

			continue
		}

		if !due {
			fmt.Fprintf(env.Stdout, "%-24s up to date: %s\n", image, why)

			continue
		}

		if dryRun {
			fmt.Fprintf(env.Stdout, "%-24s would pull: %s\n", image, why)

			continue
		}

		fmt.Fprintf(env.Stdout, "%-24s pulling: %s\n", image, why)

		if err := refreshPull(ctx, env, cfgPath, image); err != nil {
			// NO REAP AFTER A FAILED PULL. Reaping is bounded by what exists, and
			// a pull that failed partway left nothing new; running it anyway would
			// be a cleanup nobody asked for on a day something else went wrong.
			problems = append(problems, fmt.Errorf("refresh %s: %w", image, err))

			continue
		}

		if keep > 0 {
			if err := refreshReap(ctx, env, cfgPath, image, keep); err != nil {
				problems = append(problems, fmt.Errorf("reap %s after its refresh: %w", image, err))
			}
		}
	}

	return errors.Join(problems...)
}

// refreshDue decides whether the channel's image is newer than the newest
// imported generation, or the newest generation is not what this deployment
// accepts, and says why in a sentence.
func refreshDue(ctx context.Context, store refreshStore, image string,
	manifest *imagesource.Manifest, accepted []config.ImageComponent,
) (bool, string, error) {
	newest, found, err := store.NewestGeneration(ctx, image)
	if err != nil {
		return false, "", fmt.Errorf("refresh %s: %w", image, err)
	}

	built := manifest.BuiltAt.UTC().Format(time.RFC3339)

	if !found {
		return true, "no generation has been imported and the channel publishes one built " +
			built, nil
	}

	if newest.Built.Before(manifest.BuiltAt) {
		return true, fmt.Sprintf("the newest generation %s was imported %s, and the channel "+
			"publishes an image built %s", newest.Name, newest.Built.UTC().Format(time.RFC3339),
			built), nil
	}

	// THE SAME IMAGE IS IMPORTED AGAIN WHEN WHAT IT WAS COMPLETED WITH IS NOT WHAT
	// THIS DEPLOYMENT ACCEPTS: a component accepted since, a completion that failed
	// and left the image as published newest, or an acceptance withdrawn.
	record, recorded, err := store.Components(ctx, image, newest.Name)
	if err != nil {
		return false, "", fmt.Errorf("refresh %s: %w", image, err)
	}

	if missing, unaccepted := completionGap(record, recorded, accepted); len(missing) > 0 || len(unaccepted) > 0 {
		var differs []string
		if len(missing) > 0 {
			differs = append(differs, "lacks "+strings.Join(missing, ", ")+", which this deployment accepts")
		}
		if len(unaccepted) > 0 {
			differs = append(differs, "carries "+strings.Join(unaccepted, ", ")+
				", which this deployment no longer accepts")
		}

		return true, fmt.Sprintf("the newest generation %s %s", newest.Name,
			strings.Join(differs, ", and ")), nil
	}

	return false, fmt.Sprintf("the newest generation %s was imported %s, after the channel's "+
		"image was built (%s)", newest.Name, newest.Built.UTC().Format(time.RFC3339), built), nil
}
