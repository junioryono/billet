package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// defaultCheckoutLink is the link a workspace's agent points at its checkout once it is
// mounted, which the terminal's unit names too: no path the metadata says is written into
// a unit.
const defaultCheckoutLink = "/run/billet/checkout"

// defaultCheckoutDevice is the block device a workspace's agent mounts its checkout from:
// a checkout mounted from any other is never frozen.
const defaultCheckoutDevice = "/dev/vdb"

// defaultHomeDir is where a workspace's guest mounts its owner's home, and
// defaultAgentUnit the unit its coding agent runs in (#1151).
const (
	defaultHomeDir   = "/var/lib/billet/home"
	defaultAgentUnit = "billet-guest-coding-agent.service"
)

// freezeRecord is where the service keeps a held freeze's deadline, on the guest's tmpfs,
// which a reboot, which ends every freeze, clears too.
const freezeRecord = "/run/billet/checkout-freeze"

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
	device := fs.String("device", defaultCheckoutDevice, "the block device the checkout is mounted from")
	git := fs.String("git", "/usr/bin/git", "git, by an absolute path")
	home := fs.String("home", defaultHomeDir, "where the owner's home is mounted, synced before the VM is stopped")
	agentUnit := fs.String("agent-unit", defaultAgentUnit, "the coding agent's unit, ended before the VM is stopped")
	systemctl := fs.String("systemctl", "/usr/bin/systemctl", "systemctl, by an absolute path")
	account := fs.String("user", defaultSecretsUser, "the workspace's account, whose home an aborted suspend mounts again")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	for _, flag := range []struct{ name, path string }{{"--git", *git}, {"--systemctl", *systemctl}, {"--home", *home}} {
		if !filepath.IsAbs(flag.path) {
			return fmt.Errorf("billet guest checkout serve: %s names an absolute path, not %q", flag.name, flag.path)
		}
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// A FREEZE THAT COULD NOT BE LET GO ENDS THE SERVICE, whose next start lets go of it.
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	m := &guestcheckout.Mount{Git: guestcheckout.Git{Dir: *dir, Binary: *git}, Device: *device, Log: log,
		Failed: fail, Record: freezeRecord}

	// THE PORT FIRST: a second service that cannot take it never lets go of the first's
	// freeze.
	listener, err := guestcheckout.Listen()
	if err != nil {
		return fmt.Errorf("billet guest checkout serve: %w", err)
	}

	// A FREEZE AN EARLIER SERVICE LEFT, killed while it held one, is let go before anything
	// is answered, and no sooner than its bound: nothing else ever would let it go, and its
	// node may be stopping the VM on its answer until then. A checkout not mounted yet has
	// none.
	if err := m.Thaw(ctx); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = listener.Close()

		return fmt.Errorf("billet guest checkout serve: let go of an earlier freeze: %w", err)
	}

	// THE OWNER'S HOME IS SETTLED BEFORE THE VM IS STOPPED (#1316), whatever its backend: the
	// agent ended, then whatever home is mounted and the checkout synced, so nothing the
	// guest wrote is lost with it.
	agent := guestcheckout.SystemdAgent{Systemctl: *systemctl, Unit: *agentUnit, Home: *home, Checkout: *dir}

	// A SUSPENSION'S BARRIER (#514) freezes this guest's applications, unmounts the same
	// home, and sets its clock on the way back; an aborted one mounts the home again, for
	// the workspace's account, from the document its receiver kept.
	owner, err := agentAccount(*account)
	if err != nil {
		_ = listener.Close()

		return fmt.Errorf("billet guest checkout serve: %w", err)
	}

	workloads := suspendWorkloads{home: *home, owner: agentguest.HomeOwner{UID: owner.uid, GID: owner.gid},
		held: heldHome{dir: defaultHeldHome}}

	if err := guestcheckout.Serve(ctx, listener,
		&guestcheckout.Server{Checkout: m, Agent: agent, Workloads: workloads, Log: log}, log); err != nil {
		return fmt.Errorf("billet guest checkout serve: %w", err)
	}

	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("billet guest checkout serve: %w", cause)
	}

	return nil
}
