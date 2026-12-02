package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestclone"
)

// clone is `billet guest clone run|serve`: a new workspace's clone of its repository
// into its checkout (#1150), and the service that tells its node what became of it.
func clone(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "run":
			return cloneRun(ctx, env, args[1:])
		case "serve":
			return cloneServe(ctx, env, args[1:])
		}
	}

	return errors.New("usage: billet guest clone <run|serve> [flags] (run inside a workspace's VM)")
}

// cloneRun is `billet guest clone run`, which the workspace's agent runs once the
// checkout is mounted: the request on stdin, as the node wrote it into the metadata,
// never on the command line. It records the outcome first as pending and then as what
// became of the clone, says both on stderr, and exits 0 whatever became of the clone;
// it fails only when it could not record one.
func cloneRun(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest clone run", env.Stdout)
	checkout := fs.String("checkout", "", "where the workspace's checkout is mounted")
	dir := fs.String("dir", guestclone.DefaultDir, "where the clone's outcome is recorded")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *checkout == "" {
		return errors.New("billet guest clone run: --checkout names where the checkout is mounted")
	}

	if env.Stdin == nil {
		return errors.New("billet guest clone run: the request arrives on stdin, and there is none")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	raw, err := io.ReadAll(io.LimitReader(env.Stdin, 4096))
	if err != nil {
		return fmt.Errorf("billet guest clone run: read the request: %w", err)
	}

	req, err := guestclone.ParseRequest(raw)
	if err != nil {
		log.Warn("the host's request to clone is not one this guest reads, so nothing is cloned", "error", err)

		return record(*dir, guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.Failed}, log)
	}

	if err := guestclone.WriteOutcome(*dir, guestclone.Outcome{State: guestclone.Pending}); err != nil {
		return fmt.Errorf("billet guest clone run: %w", err)
	}

	ref := req.Ref
	if ref == "" {
		ref = "its default branch"
	}

	log.Info("cloning "+req.Repository+"@"+ref+" into the checkout", "checkout", *checkout)

	return record(*dir, guestclone.Clone(ctx, req, *checkout, guestclone.Options{}), log)
}

// record records o and says it.
func record(dir string, o guestclone.Outcome, log *slog.Logger) error {
	if err := guestclone.WriteOutcome(dir, o); err != nil {
		return fmt.Errorf("billet guest clone run: %w", err)
	}

	switch o.State {
	case guestclone.Cloned:
		log.Info("the checkout holds the repository", "commit", o.Commit)
	case guestclone.Refused:
		log.Warn("the repository was not cloned into the checkout", "reason", string(o.Reason))
	case guestclone.Pending:
	}

	return nil
}

// cloneServe is `billet guest clone serve`, the status service: root, on vsock
// guestclone.Port, answering the host alone with the outcome recorded, and writing
// nothing.
func cloneServe(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest clone serve", env.Stdout)
	dir := fs.String("dir", guestclone.DefaultDir, "where the clone's outcome is recorded")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	listener, err := guestclone.Listen()
	if err != nil {
		return fmt.Errorf("billet guest clone serve: %w", err)
	}

	return guestclone.Serve(ctx, listener, *dir, slog.New(slog.NewTextHandler(env.Stderr, nil)))
}
