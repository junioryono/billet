package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"os/signal"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// The secrets' receiver (#1008, ADR-043): the unit the image ships it as, how long the
// hold waits for it to listen, and the workspace's account, which owns every value.
const (
	secretsUnit        = "billet-guest-secrets.service"
	secretsStartBound  = 20 * time.Second
	defaultSecretsUser = "runner"
	systemctlPath      = "/usr/bin/systemctl"
)

// startSecretsReceiver starts the receiver's unit, which the image ships and enables
// nowhere, and returns once the service manager says it listens (Type=notify): a unit
// of its own, outside the agent's, so it outlives the agent. A variable so a test of the
// hold steers it.
var startSecretsReceiver = func(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, secretsStartBound)
	defer cancel()

	cmd := exec.CommandContext(ctx, systemctlPath, "start", secretsUnit)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}

	if out, err := cmd.CombinedOutput(); err != nil {
		// NEVER QUOTED WHOLE: what systemctl says is the service manager's, bounded.
		return fmt.Errorf("systemctl start %s: %w: %s", secretsUnit, err, bounded(string(out), 200))
	}

	return nil
}

// bounded is s cut to at most n bytes.
func bounded(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}

	return s
}

// secrets is `billet guest secrets serve|place`.
func secrets(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			return secretsServe(ctx, env, args[1:])
		case "place":
			return secretsPlace(ctx, env, args[1:])
		}
	}

	return errors.New("usage: billet guest secrets <serve|place> [flags] (run inside a workspace's VM)")
}

// secretsServe is `billet guest secrets serve`, the receiver: root, on vsock
// guestsecrets.Port, answering the host alone, holding each set in a ramfs.
func secretsServe(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest secrets serve", env.Stdout)
	root := fs.String("root", guestsecrets.DefaultRoot, "the ramfs the set is held in")
	account := fs.String("user", defaultSecretsUser, "the workspace's account, which owns every value")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	store, err := secretsStore(*root, *account, log)
	if err != nil {
		return err
	}

	listener, err := guestsecrets.Listen()
	if err != nil {
		return fmt.Errorf("billet guest secrets serve: %w", err)
	}

	if err := guestsecrets.Notify(); err != nil {
		_ = listener.Close()

		return fmt.Errorf("billet guest secrets serve: %w", err)
	}

	return guestsecrets.Serve(ctx, listener, receiverHandlers(store, log), log)
}

// receiverHandlers are what the receiver does with each exchange: a set applied to
// store, a home mounted for its account (#513), and a repository token held for it
// (#1191).
func receiverHandlers(store *guestsecrets.Store, log *slog.Logger) guestsecrets.Handlers {
	return guestsecrets.Handlers{Set: store.Apply,
		Home:  mountHome(agentguest.HomeOwner{UID: store.UID, GID: store.GID}, heldHome{dir: defaultHeldHome}, log),
		Token: holdToken(store.HoldToken)}
}

// holdToken is the receiver's token handler: a document the helper would refuse is
// refused by the rules, never held, and one it would read is held by hold. Nothing of it
// is logged or quoted.
func holdToken(hold func([]byte) guestsecrets.TokenAnswer) func([]byte) guestsecrets.TokenAnswer {
	return func(document []byte) guestsecrets.TokenAnswer {
		if _, err := agentauth.ParseRepositoryToken(string(document)); err != nil {
			return guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused, Reason: guestsecrets.TokenReasonRules}
		}

		return hold(document)
	}
}

// secretsPlace is `billet guest secrets place`, which the agent runs once the checkout
// is mounted: it records where, and places every held file's link.
func secretsPlace(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest secrets place", env.Stdout)
	root := fs.String("root", guestsecrets.DefaultRoot, "the ramfs the set is held in")
	account := fs.String("user", defaultSecretsUser, "the workspace's account, which owns every value")
	checkout := fs.String("checkout", "", "where the workspace's checkout is mounted")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *checkout == "" {
		return errors.New("billet guest secrets place: --checkout names where the checkout is mounted")
	}

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	store, err := secretsStore(*root, *account, log)
	if err != nil {
		return err
	}

	unplaced, err := store.Place(*checkout)
	if err != nil {
		return fmt.Errorf("billet guest secrets place: %w", err)
	}

	if unplaced > 0 {
		log.Warn("some of the workspace's secret files have something else at their path, and are not placed",
			"unplaced", unplaced)
	}

	return nil
}

// secretsStore is the store at root, its values the account's.
func secretsStore(root, account string, log *slog.Logger) (*guestsecrets.Store, error) {
	u, err := user.Lookup(account)
	if err != nil {
		return nil, fmt.Errorf("find the workspace's account %s: %w", account, err)
	}

	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)

	if uerr != nil || gerr != nil || uid <= 0 || u.HomeDir == "" {
		return nil, fmt.Errorf("the workspace's account %s is not one a value may be given to", account)
	}

	return &guestsecrets.Store{Root: root, UID: uid, GID: gid, Home: u.HomeDir, Ramfs: true, Log: log}, nil
}
