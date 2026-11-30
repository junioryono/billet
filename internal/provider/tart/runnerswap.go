package tart

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/runnerrelease"
)

// RunnerArchiveDir is where `billet images pull` keeps the actions/runner archives
// a tart node supplies to its guests, under node.state_dir.
func RunnerArchiveDir(stateDir string) string {
	return filepath.Join(stateDir, "runner-archives")
}

// RunnerArchiveName is the archive's own name in a release, and its name here.
func RunnerArchiveName(platform, version string) string {
	return "actions-runner-" + platform + "-" + version + ".tar.gz"
}

// RunnerPlatform is the actions/runner platform a tart guest of this OS runs:
// tart boots arm64 guests only.
func RunnerPlatform(guestOS config.GuestOS) (string, bool) {
	switch guestOS {
	case config.GuestLinux:
		return "linux-arm64", true
	case config.GuestMacOS:
		return "osx-arm64", true
	default:
		return "", false
	}
}

// pinnedRunner is the runner billet supplies for a platform: its version and the
// sha256 of its archive. A variable so a test supplies an archive of its own.
var pinnedRunner = func(platform string) (string, string, bool) {
	sha, ok := runnerrelease.PinnedSHA256For(platform)

	return runnerrelease.Pinned(), sha, ok
}

// stockRunnerCommand is a tier's default command, the only one whose runner billet
// replaces: a tier that names its own command runs what it names.
var stockRunnerCommand = []string{"./actions-runner/run.sh"}

// runnerSwapScript replaces the guest's runner in place with the archive on
// stdin, the files the runner's own updater replaces (its binaries, its
// dependencies and its top-level scripts), leaving the directory, its `_diag` and
// anything the image put beside them. The `sync` is load-bearing: measured on
// 2026-11-30 (tart 2.36.0, macOS 27.2), a guest stopped straight after the
// extraction lost `bin/`.
//
// A SWAP IN PROGRESS IS MARKED before anything is removed and unmarked only after
// the sync, so one cut short (a stream that ended, a full disk) is finished by the
// next launch of the lease even when what it extracted already answers --version.
const runnerSwapScript = `set -e; : > "$HOME/` + runnerSwapping + `"; sync; cd "$HOME/actions-runner"; ` +
	`rm -rf bin externals config.sh env.sh run.sh run-helper.sh.template run-helper.cmd.template safe_sleep.sh; ` +
	`tar -xzf -; sync; rm -f "$HOME/` + runnerSwapping + `"; sync`

// runnerSwapping marks a swap that has begun and not finished.
const runnerSwapping = ".billet-runner-swapping"

// runnerLaunched and runnerUnfinished are runnerVersionScript's two answers that
// are not a version: a runner already started, which is never replaced under it,
// and a swap begun and not finished, which is done again.
const (
	runnerLaunched   = "launched"
	runnerUnfinished = "unfinished"
)

// runnerVersionScript asks the guest's runner its version. A runner already
// started, by the launcher's claim or by the pid announcement a billet older than
// the claim wrote, answers runnerLaunched; an unfinished swap answers
// runnerUnfinished. It exits 0 whatever the guest holds, so a failed exec is the
// transport's and never a verdict on the runner. The answer is read only as a
// version (runnerVersion) or one of those two words, and never quoted.
const runnerVersionScript = `if [ -e "$HOME/` + launchClaim + `" ] || [ -s "$HOME/` + runnerPIDFile + `" ]; then ` +
	`echo ` + runnerLaunched + `; ` +
	`elif [ -e "$HOME/` + runnerSwapping + `" ]; then echo ` + runnerUnfinished + `; ` +
	`else cd "$HOME" 2>/dev/null && ./actions-runner/bin/Runner.Listener --version 2>/dev/null; fi; exit 0`

// ensureCurrentRunner gives a guest booted from a third party's image the runner
// billet pins when its own is older (#972): GitHub stops queueing jobs to a
// runner 30 days after a newer release, and the runners billet starts cannot
// update themselves, so an image rebuilt less often than that registers and is
// never sent a job. Before the registration, which is single-use.
//
// THE ARCHIVE IS THE NODE'S, fetched by `billet images pull` and checked against
// the pin here, at every use, so a launch never reaches the network for it. With
// no archive the launch goes on as before, saying so: a runner older than the pin
// is not yet one GitHub refuses, and `billet check` and the runner's deadline
// say when it is.
//
// ONLY THE STOCK COMMAND, because a tier that names its own runs what it names,
// and ONLY A REFERENCE WITHOUT `@verified`, whose verification judged the runner
// it boots. A guest whose runner answers no version is given the pinned one, since
// nothing about it says it would have run a job; a guest whose agent cannot be
// reached refuses the launch, which is not the same answer.
//
// ON EVERY LAUNCH OF THE LEASE, adoption included: a swap that failed leaves the VM
// running, and a retry that adopted it would otherwise deliver the registration to
// a runner billet never finished. A runner already started (its claim exists) is
// left alone.
func (p *Provider) ensureCurrentRunner(ctx context.Context, spec provider.Spec) error {
	if p.stateDir == "" || !slices.Equal(spec.Command, stockRunnerCommand) {
		return nil
	}

	if _, verified := config.TartVerifiedImage(spec.Image); verified {
		return nil
	}

	platform, ok := RunnerPlatform(spec.GuestOS)
	if !ok {
		return nil
	}

	pinned, digest, ok := pinnedRunner(platform)
	if !ok {
		return nil
	}

	if err := p.awaitAgent(ctx, spec.Name); err != nil {
		return fmt.Errorf("ask the guest's runner its version: %w", err)
	}

	answer, err := p.guestAnswer(ctx, spec.Name, runnerVersionScript)
	if err != nil {
		return fmt.Errorf("ask the guest's runner its version: %w", err)
	}

	installed := strings.TrimSpace(answer)

	if installed == runnerLaunched ||
		(runnerVersion.MatchString(installed) && !runnerrelease.Older(installed, pinned)) {
		return nil
	}

	archive, err := openPinnedArchive(p.stateDir, platform, pinned, digest)

	// AN UNFINISHED SWAP HAS NO RUNNER TO FALL BACK ON: its files were removed and
	// only part of the pinned one arrived, so with no archive to finish it the
	// registration is withheld, unlike an untouched image's own runner.
	if errors.Is(err, os.ErrNotExist) && installed == runnerUnfinished {
		return fmt.Errorf("the guest's runner was left part-replaced and this node has no archive of "+
			"%s to finish it (run `billet images pull` on this node)", pinned)
	}

	if errors.Is(err, os.ErrNotExist) {
		p.log.Warn("this image's runner is older than the one billet pins, and this node has no "+
			"archive of that one to supply; GitHub stops sending jobs to a runner 30 days after a newer "+
			"release (run `billet images pull` on this node)",
			"runner", spec.Name, "pinned", pinned)

		return nil
	}

	if err != nil {
		return fmt.Errorf("supply the pinned runner %s: %w", pinned, err)
	}
	defer archive.Close()

	if err := p.execStream(ctx, spec.Name, archive, "/bin/sh", "-c", runnerSwapScript); err != nil {
		return fmt.Errorf("supply the pinned runner %s to the guest: %w", pinned, err)
	}

	after, err := p.guestAnswer(ctx, spec.Name, runnerVersionScript)
	if err != nil || strings.TrimSpace(after) != pinned {
		return fmt.Errorf("the guest's runner does not answer %s after billet supplied it", pinned)
	}

	p.log.Info("supplied the pinned runner", "runner", spec.Name, "version", pinned)

	return nil
}

// openPinnedArchive opens the node's archive of the pinned runner for platform,
// positioned at its start, only once its bytes are the pin's.
func openPinnedArchive(stateDir, platform, version, want string) (*os.File, error) {
	path := filepath.Join(RunnerArchiveDir(stateDir), RunnerArchiveName(platform, version))

	// A REGULAR FILE ONLY, opened without waiting: a FIFO at this name would block a
	// launch before any check, and a device would make the hash unbounded.
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, err
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		_ = f.Close()

		return nil, fmt.Errorf("%s is not the pinned runner (sha256 %s, want %s); run `billet images pull` "+
			"to fetch it again", path, got, want)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()

		return nil, err
	}

	return f, nil
}

// execStream runs `tart exec -i` with r as stdin. The guest's output is discarded and
// a failure quotes none of it.
func (p *Provider) execStream(ctx context.Context, name string, r io.Reader, argv ...string) error {
	args := append([]string{"exec", "-i", name}, argv...)

	// #nosec G204 -- operator-configured binary, billet-built arguments, no shell
	// on the host side.
	cmd := exec.CommandContext(ctx, p.tart, args...)
	cmd.WaitDelay = commandWaitDelay
	cmd.Env = append(os.Environ(), "TART_HOME="+p.home)
	cmd.Stdin = r
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s exec in %s failed: %w", p.tart, name, err)
	}

	return nil
}
