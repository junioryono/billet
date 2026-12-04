package guest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestgolden"
)

// goldenStart is `billet guest golden start`, which a workspace restored from an
// application's golden runs as a unit of its own once its checkout, its secrets and its
// previews' URLs are in place (#518): it starts the checkout services from the golden's own
// declaration, waits for the stack to be healthy within start.timeout, and writes what became
// of it, the guest's word, which decides nothing. It exits 0 whatever became of the stack: a
// stack that failed leaves the workspace as it is, its terminal and its agent included.
func goldenStart(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest golden start", env.Stdout)
	link := fs.String("checkout", defaultCheckoutLink, "the workspace's checkout, or the link to it")
	specPath := fs.String("spec", guestgolden.SpecPath, "the declaration the golden was built from")
	statusPath := fs.String("status", guestgolden.StatusPath, "where what became of the stack is written")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	write := func(s guestgolden.StackStatus) error { return guestgolden.WriteStatus(*statusPath, s) }

	spec, err := guestgolden.ReadSpec(*specPath)
	if err != nil {
		log.Warn("the golden's declaration could not be read, so its stack is not started", "error", err)

		return write(guestgolden.StackStatus{State: guestgolden.StackFailed})
	}

	checkout, err := resolveCheckout(*link)
	if err != nil {
		log.Warn("the workspace's checkout could not be found, so its stack is not started", "error", err)

		return write(guestgolden.StackStatus{State: guestgolden.StackFailed})
	}

	status := guestgolden.Start(ctx, spec, checkout, guestgolden.StartSteps{
		Docker: func(compose goldenspec.Compose, checkout string) guestgolden.StartDocker {
			return &dockerCLI{bin: "/usr/bin/docker", compose: compose, checkout: checkout, daemonJSON: dockerDaemonJSON}
		},
		Run: func(ctx context.Context, argv []string, checkout string) error {
			return startArgv(ctx, systemctlRun, argv, checkout, defaultSecretsUser)
		},
		Probe: probeLoopback,
		Write: write,
	})

	log.Info("the application's stack is started", "state", status.State, "seconds", status.Seconds)

	return nil
}

// resolveCheckout is the checkout link names: an absolute, clean path under the workspaces'
// root, which the guest's start pointed the link at.
func resolveCheckout(link string) (string, error) {
	dir, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", err
	}

	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !strings.HasPrefix(dir, "/work/") {
		return "", errors.New("the checkout link names no workspace's checkout")
	}

	return dir, nil
}

// UpServices starts the named services, none they depend on, nothing built and nothing
// pulled: in a workspace, what they depend on is the golden's warm stack, and their images
// are the golden's bytes, whatever pull policy the checkout's compose file names.
func (d *dockerCLI) UpServices(ctx context.Context, services []string) error {
	_, err := d.run(ctx, d.composeArgs(append([]string{"up", "--detach", "--no-deps", "--no-build", "--pull", "never"},
		services...)...)...)

	return err
}

// startArgv starts argv in checkout as account, as a transient systemd service of its own,
// and does not wait for it: what a workspace's start runs (a host process its application
// needs) runs on once it is started. Its words are never expanded by systemd.
func startArgv(ctx context.Context, run commandRun, argv []string, checkout, account string) error {
	if len(argv) == 0 || argv[0] == "" || strings.Contains(argv[0], "=") || strings.HasPrefix(argv[0], "-") {
		return errors.New("the start names no program to run")
	}

	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}

	args := []string{"--unit=billet-golden-start-" + hex.EncodeToString(suffix) + ".service", "--collect", "--quiet",
		"--service-type=exec", "--expand-environment=no", "--uid=" + account, "--working-directory=" + checkout,
		"--setenv=PATH=" + stackPath, "--setenv=BILLET_CHECKOUT=" + checkout, "--", "/usr/bin/env", "--"}

	_, err := run(ctx, "/usr/bin/systemd-run", append(args, argv...)...)

	return err
}
