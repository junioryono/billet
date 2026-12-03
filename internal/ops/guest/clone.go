package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestclone"
)

// clone is `billet guest clone run|fork|serve`: a new workspace's clone of its repository
// into its checkout, a fork's copy of its source's view into its own (#1150), and the
// service that tells its node what became of either.
func clone(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "run":
			return cloneRun(ctx, env, args[1:])
		case "fork":
			return cloneFork(ctx, env, args[1:])
		case "outcome":
			return cloneOutcome(env, args[1:])
		case "serve":
			return cloneServe(ctx, env, args[1:])
		}
	}

	return errors.New("usage: billet guest clone <run|fork|outcome|serve> [flags] (run inside a workspace's VM)")
}

// cloneOutcome is `billet guest clone outcome`: the state of the outcome recorded, as the
// status service would answer it (pending for none recorded), on stdout, and an error for a
// record that cannot be read, which is never pending. A fork's agent asks it before it mounts
// its view, so a copy that already ended in this boot never has its view mounted again.
func cloneOutcome(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest clone outcome", env.Stdout)
	dir := fs.String("dir", guestclone.DefaultDir, "where the clone's outcome is recorded")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	o, err := guestclone.ReadOutcome(*dir)
	if err != nil {
		return fmt.Errorf("billet guest clone outcome: %w", err)
	}

	_, err = fmt.Fprintln(env.Stdout, o.State)

	return err
}

// cloneFork is `billet guest clone fork`, which a fork's agent runs once its checkout is
// mounted and its view mounted read-only: the request on stdin, as the node wrote it into
// the metadata. It records the outcome as a clone's is, says it on stderr, and exits 0
// whatever became of the copy; it fails only when it could not record one.
func cloneFork(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest clone fork", env.Stdout)
	view := fs.String("view", "", "where the source's view is mounted, read-only")
	checkout := fs.String("checkout", "", "where the fork's checkout is mounted")
	dir := fs.String("dir", guestclone.DefaultDir, "where the copy's outcome is recorded")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *view == "" || *checkout == "" {
		return errors.New("billet guest clone fork: --view and --checkout name where each is mounted")
	}

	if env.Stdin == nil {
		return errors.New("billet guest clone fork: the request arrives on stdin, and there is none")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	raw, err := io.ReadAll(io.LimitReader(env.Stdin, 4096))
	if err != nil {
		return fmt.Errorf("billet guest clone fork: read the request: %w", err)
	}

	// EVERY OUTCOME IS SAID ONLY ONCE THE VIEW IS LET GO OF: the host takes the view's device
	// away as soon as it reads one, which must never be from under a filesystem still
	// mounted. One that will not let go leaves the copy pending, which its host asks about
	// again, rather than an outcome that would have its device taken from under the mount.
	finish := func(out guestclone.Outcome) error {
		if err := releaseView(ctx, *view); err != nil {
			log.Warn("the fork's view could not be unmounted, so what became of the copy is not said", "error", err)

			return fmt.Errorf("billet guest clone fork: let go of the view: %w", err)
		}

		return record(*dir, out, log)
	}

	req, err := guestclone.ParseForkRequest(raw)
	if err != nil {
		log.Warn("the host's request to fork is not one this guest reads, so nothing is copied", "error", err)

		return finish(guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.Failed})
	}

	if err := guestclone.WriteOutcome(*dir, guestclone.Outcome{State: guestclone.Pending}); err != nil {
		return fmt.Errorf("billet guest clone fork: %w", err)
	}

	log.Info("copying the source's checkout into the fork's, on its branch "+req.Branch, "checkout", *checkout)

	return finish(guestclone.Fork(ctx, req, *view, *checkout, guestclone.Options{}))
}

// releaseView unmounts the view mounted at dir, if one is, asking again for a while
// whatever holds it busy.
func releaseView(ctx context.Context, dir string) error {
	var err error

	for range viewReleaseAttempts {
		if err = guestclone.ReleaseView(dir); err == nil {
			return nil
		}

		pause := time.NewTimer(viewReleasePause)

		select {
		case <-ctx.Done():
			pause.Stop()

			return errors.Join(err, ctx.Err())
		case <-pause.C:
		}
	}

	return err
}

// viewReleaseAttempts and viewReleasePause bound how long a view held busy is asked to let
// go before the copy is left pending.
const (
	viewReleaseAttempts = 10
	viewReleasePause    = time.Second
)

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
		log.Warn("the checkout was given no repository", "reason", string(o.Reason))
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
