// Package guest is `billet guest`: the commands that run inside a job's or a
// workspace's VM. `billet guest monitor` is the in-VM agent the guest's own agent
// starts as root, and `billet guest flush` is the client the runner's job-completed
// hook runs to ask it for its final batch; neither ever makes the job fail: each
// exits 0 on every path the node's contract names, and the guest's agent ignores
// their status besides.
//
// `billet guest browser serve` is the browser engine (#1021), which a unit of its own
// runs on a guest its node asks for one; it fails like any server, since its node acts
// on whether it answers.
//
// `billet guest home unmount` drains and unmounts a workspace owner's credential home,
// which the secrets' receiver mounted (#513); `billet guest agent start` starts the
// workspace's coding agent and `billet guest agent report` records what its hooks say
// (#1151); and `billet guest repository-token` is git's credential helper for the
// workspace's repository (#512). Those do fail, because what calls them acts on the
// answer, except `agent report`, which a hook runs and which never stops the agent.
package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestagent"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/guestunique"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/version"
)

// The guest's view of the node's guest-facing service: the runner's environment
// carries both, and neither is ever an argument.
const (
	envEndpoint = "BILLET_CACHE_ENDPOINT"
	envToken    = "BILLET_CACHE_TOKEN"
)

// The places in a guest the agent reads and listens at.
const (
	defaultProc      = "/proc"
	defaultDiag      = "/home/runner/runner/_diag"
	defaultJUnitRoot = "/home/runner/work"
	defaultSocket    = "/run/billet/guest-monitor.sock"
	// A session is the job's own account, in the job's own directory.
	defaultAttachUser  = "runner"
	defaultAttachShell = "/bin/bash"
	defaultAttachDir   = "/home/runner/runner/_work"
	// The browser engine's: Google Chrome's own binary rather than its wrapper script,
	// the image's display server, the account the image makes for it, and a directory on
	// the guest's own disk rather than its small tmpfs, which an engine clears of an
	// earlier engine's launches when it starts.
	defaultBrowserChrome = "/opt/google/chrome/chrome"
	defaultBrowserXvfb   = "/usr/bin/Xvfb"
	defaultBrowserUser   = "billet-browser"
	defaultBrowserState  = "/var/lib/billet/browser"
	// defaultNice is low enough that a job's own threads win the CPU, and high
	// enough that the final flush still finishes inside its 3 s on a guest
	// whose every CPU is busy.
	defaultNice = 10
)

// Run is `billet guest`.
func Run(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "monitor":
			return monitor(ctx, env, args[1:])
		case "flush":
			return flush(ctx, env, args[1:])
		case "attach-serve":
			return attachServe(ctx, env, args[1:])
		case "checkout":
			return checkout(ctx, env, args[1:])
		case "clone":
			return clone(ctx, env, args[1:])
		case "browser":
			return browser(ctx, env, args[1:])
		case "golden":
			return golden(ctx, env, args[1:])
		case "hold":
			return hold(ctx, env, args[1:])
		case "hold-released":
			return holdReleased(ctx, env, args[1:])
		case "home":
			return home(env, args[1:])
		case "agent":
			return agent(ctx, env, args[1:])
		case "repository-token":
			return repositoryToken(ctx, env, args[1:])
		case "secrets":
			return secrets(ctx, env, args[1:])
		}
	}

	return errors.New("usage: billet guest <monitor|flush|attach-serve|browser|checkout|clone|golden|hold|home|agent|" +
		"repository-token|secrets> [flags] (run inside a job's or a workspace's VM)")
}

// hold is `billet guest hold`, which a golden build's agent runs before it reads
// anything per-lease (ADR-017): it waits on vsock for its capture, and a restored fork
// of it for its node's release, and exits 0 only on that release. Any other ending is
// an error, and the agent stops rather than run as the golden.
//
// THE RELEASE GOES ON BEING ANSWERED after this returns: the listener is handed to a
// `billet guest hold-released` of its own session, which answers every connection
// "released" for releasedLinger, so a node that lost the first answer hears it again
// rather than finding nothing listening.
func hold(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest hold", env.Stdout)
	application := fs.Bool("application", false,
		"this guest is an application's golden build, unfit until its build recorded it built (#518)")
	unrecorded := fs.Bool("unrecorded", false,
		"with --application: the build recorded nothing, so the guest is unfit whatever a record says")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *unrecorded && !*application {
		return errors.New("billet guest hold: --unrecorded says an application's build recorded nothing, " +
			"and is given only with --application")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	// THE BARRIER IS MADE WHEN THE HOLD BEGINS, in the golden, so it holds the kernel
	// log's point a fork's reseed must come after (#938). A guest that cannot make one
	// is never released: Prove refuses, and the fork stays held.
	barrier, err := guestunique.New(log)
	if err != nil {
		log.Warn("this guest cannot make a fork of it unique, so no fork of it will be released", "error", err)
	} else {
		// AN APPLICATION'S GOLDEN CARRIES ITS WARM STACK across a fork (#518): its barrier,
		// in the golden's memory and so in every fork's, reads what its build recorded, and
		// admits that and nothing else of Docker's, asking each warm service's declared check
		// again through the probe its build asked.
		if *application {
			barrier.CarryStack(guestgolden.StackPath, func(ctx context.Context, p guestunique.Probe) bool {
				return probeLoopback(ctx, goldenspec.Health{Kind: goldenspec.HealthKind(p.Kind), URL: p.URL, Port: p.Port})
			})
		}

		// JUDGED ONCE BOOTED: nothing is answered until the boot has finished, so a
		// golden is captured with what it runs, not with what had started by chance; one
		// whose boot cannot be proved finished is unfit (guesthold.RefusedUnsettled).
		barrier.Settle(ctx)
	}

	fork := &guesthold.Fork{
		Unfit: func() string {
			if barrier == nil {
				return guesthold.RefusedUnsupported
			}

			// BOUNDED BELOW THE GREETING'S OWN DEADLINE: the hold answers one connection at a
			// time, and an inventory that does not end would keep every other unanswered.
			unfit, cancel := context.WithTimeout(ctx, guestunique.UnfitBound)
			defer cancel()

			return barrier.Unfit(unfit)
		},
		Prove: func(host, received time.Time) (guesthold.Identity, string) {
			if barrier == nil {
				return guesthold.Identity{}, guesthold.RefusedUnsupported
			}

			id, refusal := barrier.Prove(ctx, host, received)
			if refusal != "" {
				return id, refusal
			}

			// THE SECRETS' RECEIVER, ONCE THE FORK IS ITS OWN AND BEFORE ITS PROOF IS ANSWERED
			// (#1008): the proof's revision tells the node this guest receives secrets, so a
			// fork whose receiver did not start is not proved, and is never released.
			if err := startSecretsReceiver(ctx); err != nil {
				log.Warn("the secrets' receiver did not start, so the fork is not released", "error", err)

				// NOT MARKED UNIQUE ANY MORE: the barrier marked it, and what reads the mark
				// reads a fork that was released.
				if rerr := os.Remove(guestunique.MarkerPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					log.Warn("could not remove the mark that this fork is unique", "error", rerr)
				}

				return guesthold.Identity{}, guesthold.RefusedServices
			}

			return id, ""
		},
		Stopping: func() bool { return ctx.Err() != nil },
	}

	// AN APPLICATION'S BUILD IS UNFIT UNTIL ITS OWN RECORD SAYS BUILT, its token's receiver
	// gone and its store dropped, whatever the barrier would say, and claims only that record
	// (#518); a plain build claims nothing.
	if *application {
		asApplicationBuild(fork, secretsReceiverListens, func() (bool, error) {
			return guestsecrets.Dropped(guestsecrets.DefaultRoot)
		}, guestgolden.OutcomePath, *unrecorded, func() error {
			if barrier == nil {
				return errors.New("this guest has no barrier to record its warm stack")
			}

			// THE DECLARATION ITS WORKSPACES START FROM, recorded whole, or nothing is claimed:
			// a claim says every workspace restored from this guest starts its stack.
			if _, err := guestgolden.ReadSpec(guestgolden.SpecPath); err != nil {
				log.Warn("the golden's declaration is not recorded, so nothing is claimed", "error", err)

				return err
			}

			keep, cancel := context.WithTimeout(ctx, guestunique.KeepBound)
			defer cancel()

			if err := barrier.KeepWarm(keep); err != nil {
				log.Warn("the warm stack's kept processes were not recorded, so nothing is claimed", "error", err)

				return err
			}

			return nil
		})
	}

	listener, err := guesthold.Serve(ctx, fork, log)
	if err != nil {
		return fmt.Errorf("billet guest hold: the guest was not released: %w", err)
	}
	defer listener.Close()

	// RELEASED WHATEVER HAPPENS NEXT: the node was told so, and the fork's own metadata
	// is in place. A hand-off that fails leaves a node that lost its answer to unwind
	// the fork, which is what it does for a fork it cannot tell was released.
	if err := handOffRelease(ctx, listener); err != nil {
		log.Warn("the release will not be answered again", "error", err)
	}

	return nil
}

// releasedLinger is how long a released guest goes on answering "released": far more
// than a node spends asking again (its release is bounded at a minute).
const releasedLinger = 2 * time.Minute

// handOffRelease starts `billet guest hold-released` with the listener as its fd 3, in
// a session of its own so it outlives this process, and does not wait for it.
func handOffRelease(ctx context.Context, listener *os.File) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find billet to hand the release to: %w", err)
	}

	return startReleased(ctx, listener, self, []string{"guest", "hold-released"}, nil)
}

// startReleased starts name with args and env, the listener as its fd 3, in a session
// of its own, and lets it go.
func startReleased(ctx context.Context, listener *os.File, name string, args, env []string) error {
	// NEVER ENDED BY THIS PROCESS'S CONTEXT: the child outlives it by design.
	//nolint:gosec,nolintlint // linux only: name is this process's own executable, or in a test the test's binary
	cmd := exec.CommandContext(context.WithoutCancel(ctx), name, args...)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{listener}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start billet guest hold-released: %w", err)
	}

	return cmd.Process.Release()
}

// holdReleased is `billet guest hold-released`, which hold starts on a release with
// its listener as fd 3: it answers every connection "released" for releasedLinger, and
// exits 0.
func holdReleased(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest hold-released", env.Stdout)
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return serveReleased(ctx, env, 3, releasedLinger)
}

// serveReleased answers "released" on the listener at fd for linger.
//
// NON-BLOCKING AGAIN FIRST: the parent handed the descriptor over through exec, which
// leaves it blocking, and an accept that blocked past a connection aborted after the
// poll would hold this process beyond its linger.
func serveReleased(ctx context.Context, env cli.Env, fd int, linger time.Duration) error {
	if err := unix.SetNonblock(fd, true); err != nil {
		return fmt.Errorf("billet guest hold-released: the listener it was handed: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, linger)
	defer cancel()

	return guesthold.ServeReleased(ctx, os.NewFile(uintptr(fd), "vsock-hold"),
		slog.New(slog.NewTextHandler(env.Stderr, nil)))
}

// home is `billet guest home unmount|persist`. A home is mounted by the secrets' receiver,
// which is handed it (mountHome), never by a command that reads it from anywhere.
func home(env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "unmount":
			return homeUnmount(env, args[1:])
		case "persist":
			return homePersist(env, args[1:])
		}
	}

	return errors.New("usage: billet guest home unmount [--target DIR] | persist --entries JSON [--home DIR] " +
		"[--account-home DIR]")
}

// homeUnmount is `billet guest home unmount`, the step a suspension's barrier takes.
func homeUnmount(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest home unmount", env.Stdout)
	target := fs.String("target", agentauth.HomeMount, "the directory the home is mounted at")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return agentguest.Unmount(*target)
}

// The two shapes `billet guest repository-token` prints in.
const (
	formatGitCredential = "git-credential"
	formatToken         = "token"
)

// errNoRepositoryToken is a guest its node gave no repository token: a workspace
// launched before its token is delivered (#1001), which pushes nothing.
var errNoRepositoryToken = errors.New("this guest was given no repository token, so nothing is offered for " +
	"the repository")

// maxHeldToken bounds the token's document as the helper reads it: what the receiver
// takes, and no more.
const maxHeldToken = guestsecrets.MaxTokenDocument

// repositoryToken is `billet guest repository-token`: git's credential helper for
// the workspace's repository, configured as
//
//	git config --global credential.https://github.com.helper '!billet guest repository-token'
//
// git runs it with `get`, `store` or `erase` and its description of the credential
// on stdin; only `get` answers, and only for https://github.com and the token's
// repository. --format token prints the bare token instead, for GH_TOKEN. The token
// is read fresh on every call from where the guest's secrets' receiver holds it, the
// workspace user's alone (#1191), so one its node replaced is the one printed; never from
// the guest's metadata, which every process in the guest reads.
func repositoryToken(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest repository-token", env.Stdout)
	format := fs.String("format", formatGitCredential, "how to answer: "+formatGitCredential+
		" (git's credential helper protocol, the operation as the argument) or "+formatToken+
		" (the bare token on one line)")
	secretsRoot := fs.String("secrets", guestsecrets.DefaultRoot, "the store the guest's secrets' receiver holds "+
		"the token in")

	if err := cli.ParseWithArgs(fs, args, 1); err != nil {
		return err
	}

	var req agentguest.CredentialRequest

	switch *format {
	case formatToken:
		if fs.NArg() != 0 {
			return errors.New("--format token takes no operation")
		}
	case formatGitCredential:
		if fs.NArg() != 1 {
			return errors.New("git's credential helper is run with one operation: get, store or erase")
		}

		switch fs.Arg(0) {
		case "store", "erase":
			// NOTHING TO KEEP OR FORGET: the node is the token's one source.
			return nil
		case "get":
		default:
			return errors.New("git's credential helper is run with get, store or erase")
		}

		if env.Stdin == nil {
			return errors.New("git's description of the credential arrives on stdin, and there is none")
		}

		var err error
		if req, err = agentguest.ReadCredentialRequest(env.Stdin); err != nil {
			return err
		}

		// A REQUEST FOR ANYWHERE ELSE IS ANSWERED WITH NOTHING, before the token is
		// read, so git asks its next helper; and one that names no repository is told how
		// to configure git, without reading it either.
		if !req.ForGitHub() {
			return nil
		}

		if req.Path == "" {
			return agentguest.ErrNoPath
		}
	default:
		return fmt.Errorf("--format is %s or %s", formatGitCredential, formatToken)
	}

	tok, err := heldToken(guestsecrets.TokenPath(*secretsRoot), readHeldToken)

	switch {
	case errors.Is(err, os.ErrNotExist):
		// A GUEST GIVEN NO TOKEN IS REFUSED, NEVER PASSED ON: git skips a helper that
		// fails and asks its next one or the terminal, so it is told to quit, and no
		// other credential answers for this repository (#976, #1001).
		if *format == formatGitCredential {
			if _, werr := io.WriteString(env.Stdout, "quit=1\n"); werr != nil {
				return werr
			}
		}

		return errNoRepositoryToken
	case err != nil:
		return err
	}

	if *format == formatToken {
		return agentguest.PrintRepositoryToken(env.Stdout, tok, time.Now())
	}

	return agentguest.AnswerGitCredential(env.Stdout, req, tok, time.Now())
}

// heldToken reads the token the receiver holds at path: os.ErrNotExist for a guest given
// none, and otherwise the token or an error that quotes nothing of the file.
//
// READ AGAIN ONCE on any failure: the receiver replaces the token by exchanging its
// directory and then closing, overwriting and removing the old one, so a read that reached
// the old directory just before the exchange can be refused it, find its file gone, or
// read its zeros. An absence read twice is the answer that none is held. read is
// readHeldToken, or a test's.
func heldToken(path string, read func(string) ([]byte, error)) (agentauth.RepositoryToken, error) {
	var err error

	absent := 0

	for range 2 {
		var raw []byte

		if raw, err = read(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				absent++
			}

			continue
		}

		var tok agentauth.RepositoryToken

		tok, err = agentauth.ParseRepositoryToken(string(raw))
		clear(raw)

		if err == nil {
			return tok, nil
		}
	}

	// AN ABSENCE ONLY WHEN BOTH READS SAID SO: one read that could not tell, before or after
	// an absence, is could-not-tell, never the answer that none is held.
	if errors.Is(err, os.ErrNotExist) && absent < 2 {
		return agentauth.RepositoryToken{}, errors.New("this guest's repository token could not be read twice " +
			"as the same answer")
	}

	return agentauth.RepositoryToken{}, err
}

// readHeldToken reads the file at path through regularfile, refusing a link, a FIFO, a
// device and anything past maxHeldToken before anything of it is read: the receiver
// writes a regular file, and the helper never waits on, or opens, one that is something
// else. An absence is os.ErrNotExist; nothing else it answers quotes the file.
func readHeldToken(path string) ([]byte, error) {
	raw, err := regularfile.ReadFile(path, maxHeldToken, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, err
	case err != nil:
		clear(raw)

		return nil, errors.New("this guest's repository token could not be read as the file its receiver wrote")
	}

	return raw, nil
}

// attachServe is `billet guest attach-serve`, the terminal server the image's unit starts on a tier
// that may be attached to. It never reaches the job: it is a unit of its own, so it outlives the
// runner, which is what makes a held VM worth attaching to.
func attachServe(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest attach-serve", env.Stdout)
	user := fs.String("user", defaultAttachUser, "the account a session's shell runs as")
	shell := fs.String("shell", defaultAttachShell, "the shell a session runs")
	dir := fs.String("dir", defaultAttachDir, "where a session's shell starts")
	secretsRoot := fs.String("secrets", "", "the store of a workspace's secrets, whose environment a session starts with")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return guestattach.Serve(ctx, guestattach.Config{User: *user, Shell: *shell, Dir: *dir, Secrets: *secretsRoot},
		slog.New(slog.NewTextHandler(env.Stderr, nil)))
}

// browser is `billet guest browser serve`: the browser engine, on vsock, until it is
// stopped, when it ends any browser without saving it. Its account is billet-browser and
// no other: the engine ends every process of that account when a launch is over, so it
// is the image's account made for it alone, which the image gate holds to that, never
// one an operator names.
func browser(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 && args[0] == "harden" {
		return browserHarden(env, args[1:])
	}

	if len(args) == 0 || args[0] != "serve" {
		return errors.New("usage: billet guest browser serve [--chrome PATH] [--xvfb PATH] [--state DIR]\n" +
			"       billet guest browser harden [--chrome PATH]")
	}

	fs := cli.NewFlagSet("billet guest browser serve", env.Stdout)
	chrome := fs.String("chrome", defaultBrowserChrome, "the Chrome binary")
	xvfb := fs.String("xvfb", defaultBrowserXvfb, "the virtual display a headful browser draws on")
	state := fs.String("state", defaultBrowserState, "where each launch's profile is made, root's")

	if err := cli.Parse(fs, args[1:]); err != nil {
		return err
	}

	if *chrome == "" || *xvfb == "" || *state == "" {
		return errors.New("--chrome, --xvfb and --state each name something")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	return guestbrowser.Serve(ctx, guestbrowser.Config{
		Chrome: *chrome,
		Xvfb:   *xvfb,
		User:   defaultBrowserUser,
		State:  *state,
		Log:    slog.New(slog.NewTextHandler(env.Stderr, nil)),
	})
}

// browserHarden is `billet guest browser harden`: Chrome's path taken for the engine, as
// root, in a fork that starts a browser and before anything of its owner's runs (#1022): a
// billet image keeps GitHub's modes, which leave Chrome's directory writable by every
// account, and the engine runs no Chrome there. The agent runs it before it starts the
// engine, and starts the engine either way: on a path not taken the engine refuses Chrome
// and says there is none, which ends the fork.
func browserHarden(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest browser harden", env.Stdout)
	chrome := fs.String("chrome", defaultBrowserChrome, "the Chrome binary")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return guestbrowser.Harden(*chrome)
}

// monitor is `billet guest monitor`.
func monitor(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest monitor", env.Stdout)
	proc := fs.String("proc", defaultProc, "the /proc tree the guest's totals and processes are read from")
	diag := fs.String("diag", defaultDiag, "the runner's diagnostics directory, whose Worker log marks each step")

	var roots []string

	fs.Func("junit-root", "a directory searched for JUnit XML at the final flush; repeat for more (default "+
		defaultJUnitRoot+")", func(v string) error {
		if v == "" {
			return errors.New("a JUnit root is a directory")
		}

		roots = append(roots, v)

		return nil
	})

	socket := fs.String("socket", defaultSocket, "the unix socket a connection to asks for the final flush")
	nice := fs.Int("nice", defaultNice, "the nice value the agent runs at; 0 leaves it as started")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *nice < -20 || *nice > 19 {
		return fmt.Errorf("--nice %d is not a nice value from -20 to 19", *nice)
	}

	if err := guestagent.Supported(); err != nil {
		return err
	}

	// A Go process that does not handle SIGPIPE is killed by it on a write to a
	// closed pipe at stderr, so a log whose reader went away would end the agent
	// by a signal, not with the 0 every stop owes. Ignored, the write just fails.
	signal.Ignore(syscall.SIGPIPE)

	return guestagent.Run(ctx, monitorConfig(env, *proc, *diag, roots, *socket, *nice))
}

// monitorConfig is the agent the flags and the environment describe. /proc is
// read through guestagent.ProcFS, which never waits on what the job put there.
func monitorConfig(env cli.Env, proc, diag string, roots []string, socket string, nice int) guestagent.Config {
	if len(roots) == 0 {
		roots = []string{defaultJUnitRoot}
	}

	return guestagent.Config{
		Endpoint:   strings.TrimSpace(env.Getenv(envEndpoint)),
		Token:      env.Getenv(envToken),
		Proc:       guestagent.ProcFS(proc),
		DiagDir:    diag,
		JUnitRoots: roots,
		Socket:     socket,
		Nice:       nice,
		Log:        env.Stderr,
		Version:    version.Version(),
	}
}

// flush is `billet guest flush`: it exits 0 whether or not a monitor answered.
func flush(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest flush", env.Stdout)
	socket := fs.String("socket", defaultSocket, "the monitor's unix socket")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// A job without a monitor is the usual case where monitoring is off, and the
	// hook's output lands in the job's log: say nothing.
	_ = guestagent.Flush(ctx, *socket, guestagent.FlushWait)

	return nil
}
