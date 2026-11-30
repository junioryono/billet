package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/provider/tart"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/runnerrelease"
)

// runnerArchiveURL is where actions/runner publishes a release's archive. A
// variable so a test serves it.
var runnerArchiveURL = func(version, name string) string {
	return "https://github.com/actions/runner/releases/download/v" + version + "/" + name
}

// runnerArchiveClient fetches the archive: bounded, since a pull is the
// operator's command and an archive is about 200 MB.
var runnerArchiveClient = &http.Client{Timeout: 15 * time.Minute}

// fetchTartRunnerArchives keeps, under node.state_dir, the archive of the runner
// billet pins for each guest OS this node's tart tiers boot, so a launch can give a
// guest whose image carries an older runner the pinned one without reaching the
// network (#972). An archive is installed only once its bytes are the pin's, and one
// already there whose bytes are is not fetched again.
func fetchTartRunnerArchives(ctx context.Context, env cli.Env, cfg *config.Config) error {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderTart || cfg.Node.StateDir == "" {
		return nil
	}

	tiers, err := tartLocalTiers(cfg)
	if err != nil {
		return err
	}

	var platforms []string

	for _, t := range tiers {
		// A VERIFIED TIER'S RUNNER WAS JUDGED AT VERIFICATION, and a launch gives it none.
		if _, verified := config.TartVerifiedImage(t.ImageFor(config.ProviderTart)); verified {
			continue
		}

		if platform, ok := tart.RunnerPlatform(t.GuestOS); ok && !slices.Contains(platforms, platform) {
			platforms = append(platforms, platform)
		}
	}

	version := runnerrelease.Pinned()
	dir := tart.RunnerArchiveDir(cfg.Node.StateDir)

	for _, platform := range platforms {
		want, ok := runnerrelease.PinnedSHA256For(platform)
		if !ok {
			continue
		}

		name := tart.RunnerArchiveName(platform, version)

		if got, err := fileSHA256(filepath.Join(dir, name)); err == nil && got == want {
			fmt.Fprintf(env.Stdout, "runner   %-56s already fetched\n", name)

			continue
		}

		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("billet images pull: %w", err)
		}

		fmt.Fprintf(env.Stdout, "runner   %-56s fetching\n", name)

		if err := fetchRunnerArchive(ctx, runnerArchiveURL(version, name), dir, name, want); err != nil {
			return fmt.Errorf("billet images pull: the runner archive %s: %w", name, err)
		}

		fmt.Fprintf(env.Stdout, "runner   %-56s fetched\n", name)
	}

	return nil
}

// fetchRunnerArchive installs url's body as dir/name only if its sha256 is want;
// otherwise nothing is installed.
func fetchRunnerArchive(ctx context.Context, url, dir, name, want string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}

	resp, err := runnerArchiveClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub answered %s for %s", resp.Status, url)
	}

	_, err = durablefile.Installer{}.Install(dir, name, 0o600, func(w io.Writer) error {
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h), resp.Body); err != nil {
			return err
		}

		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return fmt.Errorf("its sha256 is %s and billet pins %s", got, want)
		}

		return nil
	})

	return err
}

// fileSHA256 is a regular file's digest, or why it has none: a FIFO at the name
// does not wait for a writer, and a device is never hashed.
func fileSHA256(path string) (string, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}
