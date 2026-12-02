package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// defaultCheckoutLink is the link a workspace's agent points at its checkout once it is
// mounted, which the terminal's unit names too: no path the metadata says is written into
// a unit.
const defaultCheckoutLink = "/run/billet/checkout"

// checkout is `billet guest checkout`.
func checkout(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 && args[0] == "serve" {
		return checkoutServe(ctx, env, args[1:])
	}

	return errors.New("usage: billet guest checkout serve [flags] (run inside a workspace's VM)")
}

// checkoutServe is `billet guest checkout serve` (#1039): root, on vsock
// guestcheckout.Port, answering the host alone what the workspace's checkout holds that is
// nowhere else, and holding the checkout's writes for a removal while its node stops the
// VM. git runs as the checkout's owner, never root.
func checkoutServe(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest checkout serve", env.Stdout)
	dir := fs.String("checkout", defaultCheckoutLink, "the workspace's checkout, or the link to it")
	git := fs.String("git", "/usr/bin/git", "git, by an absolute path")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if !filepath.IsAbs(*git) {
		return fmt.Errorf("billet guest checkout serve: --git names git by an absolute path, not %q", *git)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	m := &guestcheckout.Mount{Git: guestcheckout.Git{Dir: *dir, Binary: *git}, Log: log}

	// A FREEZE AN EARLIER SERVICE LEFT, killed while it held one, is let go first: nothing
	// else ever would.
	if err := m.Thaw(); err != nil {
		log.Warn("could not let go of a freeze an earlier service may have left", "error", err)
	}

	listener, err := guestcheckout.Listen()
	if err != nil {
		return fmt.Errorf("billet guest checkout serve: %w", err)
	}

	return guestcheckout.Serve(ctx, listener, &guestcheckout.Server{Checkout: m}, log)
}
