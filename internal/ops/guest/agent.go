package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// THE WORKSPACE'S CODING AGENT (#1151, ADR-017). The image carries it only where its
// deployment accepted the claude-code component, unmodified as Anthropic publishes it;
// billet starts it, once per guest, in the checkout, as the workspace's account, with its
// configuration in its owner's home, and reads nothing it writes there.
const (
	// agentSession is the tmux session the agent runs in, which its owner attaches to.
	agentSession = "billet-agent"
	// defaultClaude is where the claude-code component installs the agent.
	defaultClaude = "/usr/local/bin/claude"
	// defaultTmux is the image's tmux.
	defaultTmux = "/usr/bin/tmux"
	// defaultAgentState is where the agent's hooks record its state (agentReport).
	defaultAgentState = "/run/billet/agent"
	// agentStartBound bounds the tmux calls a start makes.
	agentStartBound = 30 * time.Second
	// agentPath is the agent's PATH, the terminal's (guestattach).
	agentPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

var (
	// agentNameRe is a workspace's name as the control plane accepts one
	// (workspace.CheckName): what the agent's Remote Control session is titled.
	agentNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	// conversationRe is a conversation's id as the agent prints one: a UUID, lower case.
	conversationRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// mountHome is the receiver's handler of a home (#513): the document parsed strictly,
// the home mounted at agentauth.HomeMount with the agents' directories in it, given to
// owner. Its answers are the guest's own word; nothing of the document is logged.
func mountHome(owner agentguest.HomeOwner, log *slog.Logger) func([]byte) guestsecrets.HomeAnswer {
	return func(document []byte) guestsecrets.HomeAnswer {
		home, err := agentauth.ParseGuestHome(document)
		if err != nil {
			log.Warn("the host handed a home this guest refuses", "error", err)

			return guestsecrets.HomeAnswer{Outcome: guestsecrets.HomeRefused, Reason: guestsecrets.HomeReasonRules}
		}

		if err := agentguest.MountHome(home, agentauth.HomeMount, owner); err != nil {
			log.Warn("the owner's home could not be mounted", "home", home, "error", err)

			return guestsecrets.HomeAnswer{Outcome: guestsecrets.HomeRefused, Reason: guestsecrets.HomeReasonMount}
		}

		log.Info("mounted the owner's home", "home", home, "at", agentauth.HomeMount)

		return guestsecrets.HomeAnswer{Outcome: guestsecrets.Mounted}
	}
}

// agent is `billet guest agent start|report`.
func agent(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "start":
			return agentStart(ctx, env, args[1:])
		case "report":
			return agentReport(env, args[1:])
		}
	}

	return errors.New("usage: billet guest agent <start|report> [flags] (run inside a workspace's VM)")
}

// agentStartConfig is what one start of the agent is.
type agentStartConfig struct {
	checkout, name, conversation, user, claude, tmux, secrets, state string
	home                                                             bool
}

// check refuses a start that is not one: a checkout that is no absolute directory, a
// name or a conversation the control plane would not have sent, or an agent that is
// not installed.
func (c agentStartConfig) check() error {
	switch {
	case !filepath.IsAbs(c.checkout) || filepath.Clean(c.checkout) != c.checkout:
		return errors.New("--checkout is the checkout's absolute, clean path")
	case !agentNameRe.MatchString(c.name):
		return errors.New("--name is the workspace's name as the control plane spells one")
	case c.conversation != "" && !conversationRe.MatchString(c.conversation):
		return errors.New("--conversation is a conversation's id, a lower-case UUID")
	}

	if st, err := os.Stat(c.checkout); err != nil || !st.IsDir() {
		return fmt.Errorf("the checkout %s is not a directory", c.checkout)
	}

	if st, err := os.Stat(c.claude); err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return fmt.Errorf("the agent is not installed at %s: its deployment accepts no claude-code component, so "+
			"this workspace runs no agent", c.claude)
	}

	return nil
}

// argv is the agent's own command line: in Remote Control under the workspace's name, on
// the conversation named, or a new one. NEVER --continue: a workspace starts on the
// conversation it was asked for, never whichever ran last in its directory.
func (c agentStartConfig) argv() []string {
	argv := []string{c.claude, "--remote-control", c.name}
	if c.conversation != "" {
		argv = append(argv, "--resume", c.conversation)
	}

	return argv
}

// agentStart is `billet guest agent start`, run as root by the guest's agent once the
// workspace's checkout, secrets and home are in place: it starts the agent in a tmux
// session as the workspace's account, in the checkout, and returns. A session already
// there is the agent already started, and is left as it is.
func agentStart(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent start", env.Stdout)

	var c agentStartConfig

	fs.StringVar(&c.checkout, "checkout", "", "the workspace's checkout, where the agent starts (required)")
	fs.StringVar(&c.name, "name", "", "the workspace's name, the agent's Remote Control session's (required)")
	fs.StringVar(&c.conversation, "conversation", "", "the conversation to resume; empty starts a new one")
	fs.BoolVar(&c.home, "home", false, "the owner's home is mounted, and the agent's configuration is in it")
	fs.StringVar(&c.user, "user", defaultSecretsUser, "the workspace's account, which the agent runs as")
	fs.StringVar(&c.claude, "claude", defaultClaude, "the agent's executable")
	fs.StringVar(&c.tmux, "tmux", defaultTmux, "tmux's executable")
	fs.StringVar(&c.secrets, "secrets", guestsecrets.DefaultRoot, "the store of the workspace's secrets")
	fs.StringVar(&c.state, "state", defaultAgentState, "where the agent's hooks record its state")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if err := c.check(); err != nil {
		return err
	}

	account, err := agentAccount(c.user)
	if err != nil {
		return err
	}

	environment, err := agentEnvironment(c, account)
	if err != nil {
		return err
	}

	// THE HOOKS' DIRECTORY IS THE ACCOUNT'S, so what they write is the guest's word in a
	// place nothing of billet's decides from.
	if err := os.MkdirAll(c.state, 0o755); err != nil {
		return fmt.Errorf("make %s: %w", c.state, err)
	}

	if err := os.Chown(c.state, account.uid, account.gid); err != nil {
		return fmt.Errorf("give %s to %s: %w", c.state, c.user, err)
	}

	ctx, cancel := context.WithTimeout(ctx, agentStartBound)
	defer cancel()

	if running, err := agentRunning(ctx, c, account, environment); err != nil || running {
		if running {
			_, _ = fmt.Fprintln(env.Stdout, "the agent's session is already running")
		}

		return err
	}

	// UMASK 077, so whatever the agent writes, into its home or anywhere, is its account's
	// alone: on a home whose server forces one owner for every file, that ownership and
	// the mode are all that keep it the owner's (#1176).
	shellArgs := append([]string{"-c", `umask 077 && exec "$@"`, "billet-agent", c.tmux, "new-session", "-d",
		"-s", agentSession, "-c", c.checkout, "--"}, c.argv()...)

	//nolint:gosec // G204: the image's own shell and tmux, and the agent's argv validated above.
	cmd := exec.CommandContext(ctx, "/bin/sh", shellArgs...)
	cmd.Dir = c.checkout
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential(), Setsid: true}

	// WHAT TMUX SAYS IS ITS OWN, bounded, and carries nothing of the environment.
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("start the agent's tmux session: %w: %s", err, bounded(strings.TrimSpace(string(out)), 200))
	}

	_, _ = fmt.Fprintf(env.Stdout, "started the agent in tmux session %s, in %s\n", agentSession, c.checkout)

	return nil
}

// agentRunning reports whether the agent's tmux session is there, asked as the account
// whose tmux server it is: 0 is yes, 1 is no, anything else could not tell.
func agentRunning(ctx context.Context, c agentStartConfig, account agentUser, environment []string) (bool, error) {
	//nolint:gosec // G204: the image's own tmux and a fixed session name.
	cmd := exec.CommandContext(ctx, c.tmux, "has-session", "-t", agentSession)
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}

	err := cmd.Run()

	var exit *exec.ExitError

	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	default:
		return false, fmt.Errorf("could not tell whether the agent's session is running: %w", err)
	}
}

// agentUser is the account the agent runs as.
type agentUser struct {
	name, home string
	uid, gid   int
	groups     []uint32
}

func (u agentUser) credential() *syscall.Credential {
	return &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid), Groups: u.groups} //nolint:gosec // G115: ids read back as positive and below 2^31.
}

// agentAccount reads the account the agent runs as, refusing root's.
func agentAccount(name string) (agentUser, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return agentUser{}, fmt.Errorf("find the workspace's account %s: %w", name, err)
	}

	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)

	if uerr != nil || gerr != nil || uid <= 0 || gid <= 0 || uid > 1<<31-1 || gid > 1<<31-1 || u.HomeDir == "" {
		return agentUser{}, fmt.Errorf("the workspace's account %s is not one the agent may run as", name)
	}

	ids, err := u.GroupIds()
	if err != nil {
		return agentUser{}, fmt.Errorf("read the groups of %s: %w", name, err)
	}

	groups := make([]uint32, 0, len(ids))

	for _, id := range ids {
		g, err := strconv.ParseUint(id, 10, 31)
		if err != nil {
			return agentUser{}, fmt.Errorf("read the groups of %s: %w", name, err)
		}

		groups = append(groups, uint32(g))
	}

	return agentUser{name: u.Username, home: u.HomeDir, uid: uid, gid: gid, groups: groups}, nil
}

// agentEnvironment is the agent's environment, built from nothing: the workspace's
// secrets first (an owner's ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN or OPENAI_API_KEY
// among them), then what billet sets, which wins over a secret of the same name. A store
// that cannot be read starts no agent, rather than one missing what its owner declared.
func agentEnvironment(c agentStartConfig, account agentUser) ([]string, error) {
	var environment []string

	if c.secrets != "" {
		secrets, err := guestsecrets.ReadEnvironment(c.secrets)
		if err != nil {
			return nil, fmt.Errorf("read the workspace's secrets: %w", err)
		}

		environment = secrets
	}

	environment = append(environment, "HOME="+account.home, "USER="+account.name, "LOGNAME="+account.name,
		"SHELL=/bin/bash", "TERM=xterm-256color", "LANG=C.UTF-8", agentPath,
		// THE BINARY STAYS AS PUBLISHED AND PINNED: an update would replace what the
		// component's checksum proved with what nothing did.
		"DISABLE_AUTOUPDATER=1")

	// THE AGENTS' CONFIGURATION IS THE OWNER'S HOME'S, where one is mounted (#513), so a
	// sign-in, a conversation and memory follow the owner into every workspace.
	if c.home {
		environment = append(environment,
			"CLAUDE_CONFIG_DIR="+filepath.Join(agentauth.HomeMount, agentauth.HomeClaudeDir),
			"CODEX_HOME="+filepath.Join(agentauth.HomeMount, agentauth.HomeCodexDir))
	}

	return environment, nil
}

// The states an agent's hooks report (#519): what the dashboard shows of it, labelled
// as the guest's report.
var agentStates = map[string]bool{"working": true, "waiting": true, "finished": true}

const (
	// maxHookInput bounds what a hook's stdin is read to.
	maxHookInput = 64 << 10
	// maxAgentMessage bounds the message a report keeps.
	maxAgentMessage = 512
)

// agentReport is `billet guest agent report <state>`, which the image's managed
// settings run on the agent's hooks: it records the state and the event's short message
// in <state>/state.json, the guest's own word, which decides nothing in billet. IT NEVER
// FAILS THE HOOK: whatever goes wrong is said on stderr and the command exits 0, so a
// report never stops the agent.
func agentReport(env cli.Env, args []string) error {
	if len(args) == 0 || !agentStates[args[0]] {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report: the state is working, waiting or finished")

		return nil
	}

	state := args[0]

	fs := cli.NewFlagSet("billet guest agent report", env.Stderr)
	dir := fs.String("state", defaultAgentState, "where the state is recorded")

	if err := cli.Parse(fs, args[1:]); err != nil {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report:", err)

		return nil
	}

	if err := writeAgentState(*dir, state, env.Stdin, time.Now()); err != nil {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report:", err)
	}

	return nil
}

// agentState is what a report records.
type agentState struct {
	State   string    `json:"state"`
	Event   string    `json:"event,omitempty"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// writeAgentState records state, with the event and message the hook's input names,
// replacing the last record whole.
func writeAgentState(dir, state string, stdin io.Reader, now time.Time) error {
	record := agentState{State: state, At: now.UTC()}

	if stdin != nil {
		raw, err := io.ReadAll(io.LimitReader(stdin, maxHookInput+1))
		if err == nil && len(raw) <= maxHookInput {
			var input struct {
				Event   string `json:"hook_event_name"`
				Message string `json:"message"`
			}

			if json.Unmarshal(raw, &input) == nil {
				record.Event = boundedText(input.Event, 64)
				record.Message = boundedText(input.Message, maxAgentMessage)
			}
		}
	}

	out, err := json.Marshal(record)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(dir, "state.json", 0o644, func(w io.Writer) error {
		_, err := w.Write(append(out, '\n'))

		return err
	})

	return err
}

// boundedText is s cut to at most n bytes on a rune's boundary, with its control
// characters dropped.
func boundedText(s string, n int) string {
	var b strings.Builder

	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			continue
		}

		if b.Len()+utf8.RuneLen(r) > n {
			break
		}

		b.WriteRune(r)
	}

	return b.String()
}
