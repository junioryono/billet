package guest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"math/big"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/regularfile"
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
	agentStartBound = time.Minute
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

// agent is `billet guest agent start|report|serve|exec|supervise|trust`.
func agent(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "start":
			return agentStart(ctx, env, args[1:])
		case "report":
			return agentReport(env, args[1:])
		case "serve":
			return agentServe(ctx, env, args[1:])
		case "exec":
			return agentExec(ctx, env, args[1:], runAgent(env), rootOnly)
		case "supervise":
			return agentSupervise(ctx, env, args[1:])
		case "trust":
			return agentTrust(env, args[1:])
		}
	}

	return errors.New("usage: billet guest agent <start|report|serve|exec|supervise|trust> [flags] (run inside a " +
		"workspace's VM)")
}

// agentStartConfig is what one start of the agent is.
type agentStartConfig struct {
	checkout, name, conversation, user, claude, tmux, secrets, state, attempt string
	home, resume                                                              bool
	// beganHere is a resume the guest's supervisor asked of a conversation this guest's own
	// start began (#1391): a resume of it that ends at once is begun once under its id.
	beganHere bool
	// prompt and permissionMode are what a scheduled run's agent is asked where its
	// conversation begins, and how it asks for permissions (#1321); promptFile is where the
	// start leaves the prompt, root's, for the agent's own command to read; billet is this
	// binary, which reads it.
	prompt, permissionMode, promptFile, billet string
	// scheduled is a start whose request is a scheduled run's (#1321), taken from the request
	// before a restart drops its prompt: nobody is at its terminal (unattended).
	scheduled bool
	// owner is a start its workspace's owner asked (#1462), each of whose attempts is named in
	// lineage, root's, before it is recorded, so the supervisor takes it up as a new lineage.
	owner                 bool
	lineage, ownerRequest string
	// task is a scheduled run's prompt as its request carries it, whatever this start asks of
	// the agent (#1464): a run whose request carries one is a scheduled run's. continued is a
	// resume that restarts a scheduled run's agent, which its command passes billet's own
	// continuation; replaced is an attempt that replaces an earlier one of this start, which
	// ended as it began.
	task                string
	continued, replaced bool
	// finished is where a scheduled run's finish is latched (#1464), and finishedRun says it is,
	// or may be, as the start read it under its lock: no run is told to go on over it.
	finished    string
	finishedRun bool
	// promptAsked is a scheduled run's prompt asked of an agent before, or that may have been, as
	// the record or the lineage of the attempt this one replaces says (#1464, agentLineage's
	// PromptAsked): no begin asks it again.
	promptAsked bool
}

// defaultAgentPrompt is where a start leaves its scheduled run's prompt, root's, for the
// agent's command to read: never in tmux's command, which its server must carry whole.
const defaultAgentPrompt = "/run/billet/agent-prompt"

// maxAgentPrompt bounds a scheduled run's prompt, as the wire bounds it.
const maxAgentPrompt = 8 << 10

// The permission modes a scheduled run may name, Claude Code's own words; none is its
// default, and is never passed.
var agentPermissionModes = []string{"acceptEdits", "bypassPermissions"}

// defaultAgentAttempt is where the agent's start records the attempt that runs now, root's
// alone, which the state service answers for.
const defaultAgentAttempt = "/run/billet/agent-attempt"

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
	case c.resume && c.conversation == "":
		return errors.New("--resume resumes the conversation --conversation names, and none is named")
	case c.beganHere && !c.resume:
		return errors.New("a conversation begun here is named only on its resume")
	case c.prompt != "" && (c.conversation == "" || c.resume):
		return errors.New("a prompt begins the conversation the start names, never a resumed one")
	case len(c.prompt) > maxAgentPrompt || !utf8.ValidString(c.prompt) || strings.ContainsRune(c.prompt, 0):
		return fmt.Errorf("a prompt is UTF-8 of at most %d bytes with no NUL", maxAgentPrompt)
	case c.permissionMode != "" && ((c.prompt == "" && !c.resume) ||
		!slices.Contains(agentPermissionModes, c.permissionMode)):
		// BESIDE A RESUME TOO: a scheduled run's agent its supervisor starts again keeps its mode,
		// and is never asked its prompt again (#1391).
		return errors.New("a permission mode is acceptEdits or bypassPermissions, beside a prompt or a resume")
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

// THE AGENTS' LAYOUT (ruled 2026-12-02 on l9-ab's measurements at 80 ms round trip,
// 1% loss, Claude Code 2.1.334, Codex 0.173.0). Claude's configuration directory is the
// shared home's claude/, whole: a split by links broke three ways (a linked
// settings.json is refused, a refresh renames over a linked .credentials.json, and the
// locks go per VM), and the whole directory costs 7-9 s once at start. Codex's is the
// workspace's own (~/.codex on the VM's disk), with auth.json and config.toml links into
// the shared home's codex/: its seven SQLite databases take a lock per transaction, a
// round trip to the MDS each (codex exec 101 s on the home, 4 s local), and it resolves a
// linked auth.json and writes beside the target (storage_file.rs resolve_auth_file,
// rust-v0.173.0, read), so a refresh keeps the link. Its sessions stay the VM's, and so
// does auth.lock, so a refresh relies on Codex's compare-and-save and reload on a 401
// (read from its source, not measured).

// agentPrelude runs as the workspace's account before the agent's tmux: umask 077, and,
// with a home ($1 the shared codex/, $2 the local CODEX_HOME), Codex's local home made
// and its two shared files linked into it. As the account, never root, so nothing the
// account made in its own home turns a link root's.
const agentPrelude = `umask 077 || exit 1
shared=$1 codex=$2
shift 2
if [ -n "$shared" ]; then
	mkdir -p -- "$codex" || exit 1
	for f in auth.json config.toml; do
		# A FILE OR DIRECTORY THE ACCOUNT MADE THERE IS KEPT, never replaced: a login made
		# in this workspace before the agent started stays this workspace's.
		if [ -L "$codex/$f" ]; then
			ln -sfn -- "$shared/$f" "$codex/$f" || exit 1
		elif [ ! -e "$codex/$f" ]; then
			# NEVER OVER WHAT APPEARED MEANWHILE: a login made in the terminal between the
			# test and the link wins, and is kept.
			ln -s -- "$shared/$f" "$codex/$f" 2>/dev/null || [ -e "$codex/$f" ] || [ -L "$codex/$f" ] || exit 1
		fi
	done
fi
exec "$@"`

// codexShared is the shared home's codex/ directory, empty without a home.
func (c agentStartConfig) codexShared() string {
	if !c.home {
		return ""
	}

	return filepath.Join(agentauth.HomeMount, agentauth.HomeCodexDir)
}

// codexHome is Codex's own home in the workspace, on the VM's disk.
func (c agentStartConfig) codexHome(account agentUser) string {
	return filepath.Join(account.home, ".codex")
}

// procSysKernel is where the kernel's pid settings are read and written; a variable so a
// test steers it.
var procSysKernel = "/proc/sys/kernel"

// The bounds of a scattered pid: above the kernel's reserved ones, and far enough below
// pid_max that what the start forks after it does not wrap.
const (
	scatterLow      = 300
	scatterHeadroom = 4096
)

// scatterForks bounds the throwaway processes a kernel with no ns_last_pid is scattered by.
const scatterForks = 4096

// scatterPID moves the guest's next pids to a place drawn from a strong random source, so
// the agent's is not the one every fork of its golden would start it at (2026-12-02: Claude
// Code names sessions/<pid>.json and <pid>.<hash>.key in its configuration directory,
// which every workspace of an owner shares). Where the kernel has ns_last_pid
// (CONFIG_CHECKPOINT_RESTORE), it is set to a pid between scatterLow and pid_max less
// scatterHeadroom; where it has none, which every guest kernel billet ships today, a count
// in [0, scatterForks) of throwaway processes is forked, about 0.4 s, which makes two
// agents of one golden sharing a pid about a 1-in-4096 event. It answers which it did.
func scatterPID(ctx context.Context, dir string) (string, error) {
	switch _, err := os.Stat(filepath.Join(dir, "ns_last_pid")); {
	case err == nil:
		return "ns_last_pid", setLastPID(dir)
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("read ns_last_pid: %w", err)
	}

	n, err := rand.Int(scatterSource, big.NewInt(scatterForks))
	if err != nil {
		return "", fmt.Errorf("draw a count: %w", err)
	}

	if err := forkThrowaways(ctx, int(n.Int64())); err != nil {
		return "", err
	}

	return n.String() + " throwaway processes (this kernel has no ns_last_pid)", nil
}

// forkThrowaways forks n processes that exit at once, each taking the next pid.
func forkThrowaways(ctx context.Context, n int) error {
	// EACH REAPED AS IT GOES, so the unit's task limit never holds more than one of them.
	//nolint:gosec // a fixed script and an absolute shell; its one argument is a decimal count.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `i=0
while [ "$i" -lt "$1" ]; do
	: &
	wait "$!"
	i=$((i + 1))
done`, "billet-scatter", strconv.Itoa(n))
	cmd.Env = []string{"PATH=/usr/bin:/bin"}

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("fork %d throwaway processes: %w", n, err)
	}

	return nil
}

// setLastPID sets the kernel's ns_last_pid in dir to a pid drawn between scatterLow and
// pid_max less scatterHeadroom.
func setLastPID(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "pid_max"))
	if err != nil {
		return fmt.Errorf("read pid_max: %w", err)
	}

	limit, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || limit < scatterLow+2*scatterHeadroom {
		return fmt.Errorf("pid_max is %q, too small to scatter in", bounded(strings.TrimSpace(string(raw)), 32))
	}

	n, err := rand.Int(scatterSource, big.NewInt(int64(limit-scatterHeadroom-scatterLow)))
	if err != nil {
		return fmt.Errorf("draw a pid: %w", err)
	}

	last := strconv.FormatInt(n.Int64()+scatterLow, 10)

	// THE KERNEL'S OWN FILE, NEVER ONE MADE HERE: a kernel without checkpoint and restore
	// (CONFIG_CHECKPOINT_RESTORE) has no ns_last_pid, and a file written in its place would
	// scatter nothing and say it had.
	f, err := os.OpenFile(filepath.Join(dir, "ns_last_pid"), os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("set ns_last_pid, which this kernel may not have (CONFIG_CHECKPOINT_RESTORE): %w", err)
	}

	_, werr := f.WriteString(last)
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("set ns_last_pid: %w", err)
	}

	return nil
}

// scatterSource is where a scattered pid is drawn from; a variable so a test draws known
// values.
var scatterSource = rand.Reader

// socket is the agent's own tmux server's socket, which its owner attaches with
// `tmux -S /run/billet/agent/tmux.sock attach -t billet-agent`.
func (c agentStartConfig) socket() string { return filepath.Join(c.state, "tmux.sock") }

// argv is the agent's own command line: in Remote Control under the workspace's name,
// resuming the conversation named, beginning one under the id named, or a new one the
// agent names. NEVER --continue: a workspace starts on the conversation it was asked for,
// never whichever ran last in its directory.
func (c agentStartConfig) argv() []string {
	argv := []string{c.claude, "--remote-control", c.name}

	switch {
	case c.conversation != "" && c.resume:
		argv = append(argv, "--resume", c.conversation)
	case c.conversation != "":
		// A NEW CONVERSATION UNDER THE ID BILLET CHOSE, which it records against the
		// workspace and resumes elsewhere by (#1037).
		argv = append(argv, "--session-id", c.conversation)
	}

	// A SCHEDULED RUN'S MODE ON EVERY ATTEMPT, a resume of its begin among them, so an
	// unattended run never waits for an approval nobody gives (#1321). Its default is
	// passed as nothing: Claude Code names no mode "default" (2.1.335's --help, 2026-12-03).
	if c.permissionMode != "" {
		argv = append(argv, "--permission-mode", c.permissionMode)
	}

	return argv
}

// command is the agent's command line for this attempt: this binary's exec of Claude Code's,
// which records how it ended for the guest's supervisor (#1391) and, where a scheduled run's
// conversation begins, gives it the prompt read from promptFile (#1321), so tmux's command
// stays small and no shell quotes the prompt. A resume carries none: its conversation was
// asked when it began.
func (c agentStartConfig) command() []string {
	cmd := []string{c.billet, "guest", "agent", "exec", "--state", c.state}

	switch {
	case c.prompt != "" && !c.resume:
		cmd = append(cmd, "--prompt", c.promptFile)
	case c.continued && c.resume:
		// A SCHEDULED RUN'S AGENT STARTED AGAIN IS TOLD TO GO ON, in billet's own words, never its
		// owner's prompt again (#1464): a resume with nothing to answer waits at its prompt.
		cmd = append(cmd, "--continuation")
	}

	return append(append(cmd, "--"), c.argv()...)
}

// agentRequest is what the guest's agent asks a start for, written by root to a file of
// root's (/run/billet/agent-start.json, the unit's --request) for the unit that runs the
// start: no secret is in it.
type agentRequest struct {
	Checkout     string `json:"checkout"`
	Name         string `json:"name"`
	Conversation string `json:"conversation,omitempty"`
	Resume       bool   `json:"resume,omitempty"`
	Home         bool   `json:"home,omitempty"`
	// Prompt and PermissionMode are a scheduled run's task (#1321), the owner's words.
	Prompt         string `json:"prompt,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
}

// maxAgentRequest bounds a request's file: a prompt as JSON writes it, and the rest.
const maxAgentRequest = 32 << 10

// defaultAgentRequest is where the workspace's start leaves the agent's request, root's.
const defaultAgentRequest = "/run/billet/agent-start.json"

// readAgentRequest reads a start's request into c, refusing a file that is not root's
// alone or not one request.
func readAgentRequest(path string, c *agentStartConfig) error {
	req, err := readRequestFile(path, rootOnly)
	if err != nil {
		return err
	}

	takeRequest(c, req)

	return nil
}

// takeRequest puts req's start in c, and whether req is a scheduled run's, which a restart that
// drops its prompt keeps.
func takeRequest(c *agentStartConfig, req agentRequest) {
	c.checkout, c.name, c.conversation, c.resume, c.home = req.Checkout, req.Name, req.Conversation, req.Resume, req.Home
	c.prompt, c.permissionMode, c.task = req.Prompt, req.PermissionMode, req.Prompt
	c.scheduled = req.Prompt != "" || req.PermissionMode != ""
}

// readRequestFile is the request at path, refusing a file roots does not judge root's alone,
// or not one request.
func readRequestFile(path string, roots func(iofs.FileInfo) bool) (agentRequest, error) {
	// A REGULAR FILE, NO LINK FOLLOWED, opened without waiting on a FIFO.
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return agentRequest{}, fmt.Errorf("read the agent's start request: %w", err)
	}
	defer f.Close()

	if !roots(st) {
		return agentRequest{}, fmt.Errorf("the agent's start request %s is not a file root alone may write", path)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxAgentRequest+1))
	if err != nil || len(raw) > maxAgentRequest {
		return agentRequest{}, fmt.Errorf("read the agent's start request: %w",
			errors.Join(err, errors.New("it is too large")))
	}

	return parseAgentRequest(raw)
}

// requestIsRoots reports whether a request file of uid and mode is root's alone to write.
func requestIsRoots(uid uint32, mode iofs.FileMode) bool {
	return uid == 0 && mode.IsRegular() && mode.Perm()&0o022 == 0
}

// parseAgentRequest is one request, of known fields, and nothing after it.
func parseAgentRequest(raw []byte) (agentRequest, error) {
	var req agentRequest

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&req); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return agentRequest{}, errors.New("the agent's start request is not one")
	}

	return req, nil
}

// agentStart is `billet guest agent start`, run as root once the workspace's checkout,
// secrets and home are in place, by the unit the guest's agent starts
// (billet-guest-coding-agent.service): it starts the agent in a tmux session as the
// workspace's account, in the checkout, and returns. Its tmux server outlives it in the
// unit's own cgroup, which a oneshot unit that remains keeps, never the guest's agent's,
// which systemd ends with the agent. A session already there is the agent already
// started, and is left as it is.
// settledMarker is the settle's marker the start refuses by, and startRoots who may have written
// what a start reads as root's; variables so a test names its own.
var (
	settledMarker = guestcheckout.SettledMarker
	startRoots    = rootOnly
)

// latchRoots judges what an attempt's begin reads as root's when it latches a finish (#1464); a
// variable so a test that is not root, and runs alone, names its own.
var latchRoots = rootOnly

func agentStart(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent start", env.Stdout)

	var c agentStartConfig

	request := fs.String("request", "", "read the checkout, name, conversation and home from this file of root's")
	fs.StringVar(&c.checkout, "checkout", "", "the workspace's checkout, where the agent starts (required)")
	fs.StringVar(&c.name, "name", "", "the workspace's name, the agent's Remote Control session's (required)")
	fs.StringVar(&c.conversation, "conversation", "", "the conversation the agent starts on; empty lets it choose")
	fs.BoolVar(&c.resume, "resume", false, "resume the conversation rather than begin it")
	fs.BoolVar(&c.home, "home", false, "the owner's home is mounted, and the agent's configuration is in it")
	fs.StringVar(&c.user, "user", defaultSecretsUser, "the workspace's account, which the agent runs as")
	fs.StringVar(&c.claude, "claude", defaultClaude, "the agent's executable")
	fs.StringVar(&c.tmux, "tmux", defaultTmux, "tmux's executable")
	fs.StringVar(&c.secrets, "secrets", guestsecrets.DefaultRoot, "the store of the workspace's secrets")
	fs.StringVar(&c.state, "state", defaultAgentState, "where the agent's hooks record its state, and its tmux socket")
	fs.StringVar(&c.attempt, "attempt", defaultAgentAttempt, "where the attempt that runs now is recorded, root's")
	fs.StringVar(&c.promptFile, "prompt-file", defaultAgentPrompt,
		"where a scheduled run's prompt is left for the agent's command, root's")
	restart := fs.String("restart", "", "the restart the agent's supervisor asks, root's: a resume of its "+
		"conversation, only while the attempt it names is the one recorded")
	fs.StringVar(&c.lineage, "lineage", defaultAgentLineage,
		"where an owner's start names each attempt it begins, root's, for the supervisor")
	fs.StringVar(&c.finished, "finished", defaultAgentFinished,
		"where a scheduled run's finish is latched before its agent is started again, root's")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if !filepath.IsAbs(c.attempt) || !filepath.IsAbs(c.promptFile) || !filepath.IsAbs(c.lineage) ||
		!filepath.IsAbs(c.finished) {
		return errors.New("--attempt, --prompt-file, --lineage and --finished are absolute paths")
	}

	// THIS BINARY, which reads a scheduled run's prompt for the agent's command (#1321).
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this binary, which starts a scheduled run's agent: %w", err)
	}

	c.billet = exe

	if *request != "" {
		if err := readAgentRequest(*request, &c); err != nil {
			return err
		}
	}

	if err := c.check(); err != nil {
		return err
	}

	// A RESTART ITS ASKER NO LONGER OWNS (#1391) starts nothing: judged before anything else, and
	// again under the start's lock.
	var early agentRestart

	if *restart != "" {
		if _, early, err = restartOf(c, *restart, startRoots); err != nil {
			return err
		}
	}

	// THE PARENTS ROOT'S AND PASSABLE, made so where a guest has none yet: a parent made 0700
	// by the state directory's own make would keep the account from its tmux socket, and the
	// attempt's record from its place.
	for _, dir := range []string{filepath.Dir(c.state), filepath.Dir(c.attempt)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("make %s: %w", dir, err)
		}
	}

	// THE ATTEMPT'S RECORD AND ITS LOCK OUTSIDE THE ACCOUNT'S DIRECTORY, which the account
	// could replace them in: judged on the directories as the kernel resolves them, a link's
	// alias included, and by whole components.
	if inside, err := within(c.attempt, c.state); err != nil || inside {
		return errors.New("--attempt must name a place outside --state, which the workspace's account owns")
	}

	// ONE BOUND FOR THE WHOLE START, the wait for another's lock and every attempt alike.
	// A SETTLE'S RESTART HAS ITS WAIT FOR AN EXIT STILL BEING RECORDED BESIDE IT (#1463), so that
	// wait never spends what its start would have had.
	bound := agentStartBound
	if early.Settle {
		bound += agentEndWait
	}

	// AN OWNER'S RESTART WAITS FOR THE SESSION IT ENDS (#1462), the agent's own escalation and all,
	// beside its start's bound: given to any owner's ticket, which the one read under the lock may
	// turn out to be.
	if early.Owner {
		bound += agentStopWait
	}

	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	// ONE START AT A TIME, from the running check through every attempt: two would each
	// record an attempt, and the one whose session lost would leave its identity standing for
	// the one that runs.
	unlock, err := lockAgentStart(ctx, c.attempt)
	if err != nil {
		return err
	}
	defer unlock()

	// A SCHEDULED RUN WHOSE FINISH IS LATCHED, OR MAY BE, IS NEVER TOLD TO GO ON (#1464), read once
	// under the lock: neither by a restart nor by a fallback of this start.
	c.finishedRun = c.task != "" && runFinished(c.finished, startRoots)

	// A SUPERVISOR'S RESTART (#1391), its unit's reload: only of the attempt it judged ended,
	// still the one recorded under this lock, so a start that replaced it meanwhile is never
	// undone; and a resume of its conversation, never asked its prompt again.
	var ticket agentRestart

	if *restart != "" {
		if c, ticket, err = restartOf(c, *restart, startRoots); err != nil {
			return err
		}

		// AN OWNER'S TICKET ON A RELOAD IS ITS OWNER'S START'S ONLY WHILE THAT START IS UNDER WAY: one
		// whose start was refused or carried out is no later reload's, a person's by hand among them.
		if ticket.Owner {
			if err := ownerTicketHolds(ownerStartRecord, ticket, startRoots, time.Now()); err != nil {
				return fmt.Errorf("billet guest agent start: %w", err)
			}
		}
	} else {
		// THE UNIT'S START AN OWNER ASKED (#1462), of a unit that was not running: taken up as the
		// owner's ticket says, a resume of its conversation, only while the attempt it names is the
		// one recorded. Any other ticket is a reload's alone, a spent one names an attempt no longer
		// recorded, and one that cannot be read starts nothing.
		owned, taken, ok, err := ownersStart(c, ownerTicket, ownerStartRecord, startRoots)
		if err != nil {
			return fmt.Errorf("billet guest agent start: %w", err)
		}

		if ok {
			c, ticket = owned, taken
		}
	}

	// NOT WHILE ITS HOME IS SETTLED FOR A STOP (#1316): a start queued at boot that runs after
	// the settle answered would start the writer again before the VMM is stopped. Past its
	// deadline, no stop is under way for that settle, and the agent starts: a refused removal
	// whose start again never reached the guest leaves the marker behind. One reading under the
	// marker's lock, AND UNDER THE START'S OWN (#1463): a settle that reads the agent's attempt
	// while this start holds its lock takes the agent as starting, so no attempt this start
	// records is ever one a settle took for ended.
	// ONLY A START QUEUED AT THE GUEST'S BOOT OWES WHAT IT IS HELD BACK FROM: an owner's start held
	// back is answered not started, and an idle settle's marker is never made to owe it.
	until, held, err := guestcheckout.HoldStart(settledMarker, time.Now, *restart == "" && !ticket.Owner)
	if err != nil {
		return fmt.Errorf("billet guest agent start: whether the home was settled for a stop: %w", err)
	}

	switch {
	case held && (*restart != "" || ticket.Owner):
		// A RESTART IS HELD BACK WITHOUT A WORD TO THE MARKER, and answers its asker's request
		// beside it, so its asker asks again once the settle lets go. An owner's asks nothing again,
		// and its answer would only take the place of another asker's; AN OWNER'S START OF A UNIT
		// THAT WAS NOT RUNNING FAILS, so the unit is never left active on an agent that ended, for a
		// refused removal's reload to start once its owner was told it was not started.
		ticket.Held = true
		if !ticket.Owner {
			if err := writeRootRecord(heldPath(*restart), ticket); err != nil {
				return fmt.Errorf("billet guest agent start: answer that a settle held the restart back: %w", err)
			}
		}

		return fmt.Errorf("billet guest agent start: this workspace's home was settled for its VM's stop, so its "+
			"agent is not started again before %s; its asker asks again", until.UTC().Format(time.RFC3339))
	case held:
		// HELD, THE START IT REFUSES IS OWED, and the start answers done: its unit stays active,
		// so a refused removal's reload starts the agent, which a failed unit could never be.
		_, _ = fmt.Fprintf(env.Stdout, "this workspace's home was settled for its VM's stop, so its agent is not "+
			"started before %s; a refused removal starts it\n", until.UTC().Format(time.RFC3339))

		return nil
	}

	// A START A SETTLE ENDS AS IT RUNS (#1463), wherever it ends once admitted, answers done, its
	// unit active: the settle took it for an agent starting and owes its start, which a refused
	// removal's reload gives, and a failed unit never could be given.
	if err := startAdmitted(ctx, env, c, ticket, *restart != ""); err != nil {
		if endedBySettle(ctx, settledMarker) {
			_, _ = fmt.Fprintf(env.Stdout, "this start was ended by a settle for its VM's stop (%v); a refused "+
				"removal starts the agent\n", err)

			return nil
		}

		return err
	}

	return nil
}

// startAdmitted is the start the settle's marker let go on, under the start's lock: the account
// and its directory, the running check, and every attempt.
func startAdmitted(ctx context.Context, env cli.Env, c agentStartConfig, ticket agentRestart, restarting bool) error {
	account, err := agentAccount(c.user)
	if err != nil {
		return err
	}

	environment, err := agentEnvironment(c, account)
	if err != nil {
		return err
	}

	// THE HOOKS' DIRECTORY IS THE ACCOUNT'S ALONE, so what they write (a notification's
	// text among it) is the guest's word in a place nothing of billet's decides from, and
	// its tmux socket is reached by that account and root.
	if err := os.MkdirAll(c.state, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", c.state, err)
	}

	if err := os.Chown(c.state, account.uid, account.gid); err != nil {
		return fmt.Errorf("give %s to %s: %w", c.state, c.user, err)
	}

	if err := os.Chmod(c.state, 0o700); err != nil {
		return fmt.Errorf("hold %s to 0700: %w", c.state, err)
	}

	// AN OWNER'S RESTART ENDS THE SESSION THAT RUNS FIRST (#1462), and starts nothing until its
	// agent is proved ended: two agents are never on one conversation.
	if ticket.Owner && ticket.Stop {
		if err := endSession(ctx, c, account, environment, ticket.Attempt); err != nil {
			return err
		}
	}

	// A SETTLE'S RESTART WAITS OUT THE AGENT ITS SETTLE ENDED (#1463), whose end its own bound may
	// not have seen: a session still ending is no agent that runs, and a restart that gave up on it
	// would leave it ended with nothing to start it again. Bounded, past the agent's command's own
	// grace.
	running, err := agentRunning(ctx, c, account, environment)
	if ticket.Settle {
		running, err = settleWaits(ctx, running, err, func(ctx context.Context) (bool, error) {
			return agentRunning(ctx, c, account, environment)
		})

		// AN EXIT ITS OWNER CHOSE AS IT WAITED stands: its session gone, its end is recorded.
		if err == nil && !running && ticket.Attempt != "" {
			if err := ownerChose(ctx, c.state, ticket.Attempt); err != nil {
				return err
			}
		}
	}

	if err != nil || running {
		if running {
			_, _ = fmt.Fprintln(env.Stdout, "the agent's session is already running")

			// A RESTART THAT FOUND A SESSION started nothing: its supervisor is told so.
			if restarting {
				return errors.New("the agent's session is still there, so its restart started nothing")
			}
		}

		return err
	}

	// A PID OF ITS OWN: Claude Code names a live session's files in the shared home by its
	// pid, and forks of one golden would otherwise start their agents at the same one and
	// share those files. Bounded on its own, and a failure is said and the agent still
	// starts.
	scatterCtx, cancelScatter := context.WithTimeout(ctx, scatterBound)
	how, err := scatterPID(scatterCtx, procSysKernel)

	cancelScatter()

	if err != nil {
		_, _ = fmt.Fprintf(env.Stderr, "the agent's pid is not scattered, so it may share a session file with "+
			"another workspace's: %v\n", err)
	} else {
		_, _ = fmt.Fprintf(env.Stdout, "scattered the agent's pid by %s\n", how)
	}

	// A SCHEDULED RUN'S PROMPT, LEFT ROOT'S FOR THE AGENT'S OWN COMMAND TO READ (#1321): in
	// /run/billet, which only root writes, installed whole, read by a begin's command alone; at
	// every start of a scheduled run, so a fallback that begins it after all may ask it (#1464).
	if c.task != "" {
		if _, err := (durablefile.Installer{}).Install(filepath.Dir(c.promptFile), filepath.Base(c.promptFile),
			0o644, func(w io.Writer) error {
				_, err := io.WriteString(w, c.task)

				return err
			}); err != nil {
			return fmt.Errorf("leave the scheduled run's prompt for the agent: %w", err)
		}
	}

	// THE CHECKOUT'S FOLDER TRUST (#1520), recorded as the account once, before the start's
	// attempts, in the owner's home or, with none, the account's own, so the agent never asks its
	// owner to trust the checkout billet chose; an unattended start that could not record it begins
	// nothing, and an attended one says why and starts its agent.
	if err := trustBefore(ctx, c, account, env.Stderr, trustAsAccount); err != nil {
		return err
	}

	// EVERY ATTEMPT AN IDENTITY OF ITS OWN, the resume startAndWatch makes of a begin that
	// ended as well as the first: its hooks record only under it, and the state service
	// answers only a record of the attempt that runs now.
	if err := startAndWatch(c, func(c agentStartConfig) (agentStartConfig, string, error) {
		c, attempt, err := beginAttemptAs(ctx, c, env.Stderr)
		if err != nil {
			return c, "", err
		}

		return c, attempt.id, startAgentSession(ctx, c, account, environment, attempt)
	}, func(c agentStartConfig) (bool, error) {
		return agentStaysUp(ctx, c, account, environment)
	}, func(attempt string) (agentExit, error) {
		return awaitAgentExit(ctx, c.state, attempt, agentEndWait)
	}, env.Stderr); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(env.Stdout, "started the agent in tmux session %s, in %s\n", agentSession, c.checkout)

	return nil
}

// clearRecords removes every hooks' record in the agent's state directory: those earlier
// attempts of this guest left, or a fork's source's in the /run its snapshot held. Each name
// is removed, never followed, and a record that cannot be removed begins no attempt.
func clearRecords(state string) error {
	dir, err := os.Open(state)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read the agent's state directory: %w", err)
	}
	defer dir.Close()

	// IN BATCHES, AND SO MANY AT MOST: the directory is the account's, which could fill it.
	// A RECORD THAT CANNOT BE REMOVED STOPS NOTHING AFTER IT: the rest are still removed, and
	// the first failure is said once the walk ends.
	var stuck error

	for seen := 0; ; {
		names, err := dir.Readdirnames(recordBatch)

		for _, name := range names {
			if !isRecordName(name) {
				continue
			}

			if err := os.Remove(filepath.Join(state, name)); err != nil && !errors.Is(err, iofs.ErrNotExist) &&
				stuck == nil {
				stuck = fmt.Errorf("clear an earlier attempt's record of the agent's state: %w", err)
			}
		}

		switch seen += len(names); {
		case errors.Is(err, io.EOF):
			return stuck
		case err != nil:
			return fmt.Errorf("read the agent's state directory: %w", err)
		case seen > maxStateEntries:
			return fmt.Errorf("the agent's state directory holds more than %d entries", maxStateEntries)
		}
	}
}

// The bounds clearRecords reads the agent's state directory to.
const (
	recordBatch     = 256
	maxStateEntries = 16 << 10
)

// recordName is the name an attempt's hooks keep their record under: one file an attempt,
// so a late hook of an earlier attempt never writes over the current attempt's record.
func recordName(attempt string) string { return "state." + attempt + ".json" }

// isRecordName says name is an attempt's record, how an attempt's agent ended, or the one
// record of a billet from before attempts, which every attempt clears too.
func isRecordName(name string) bool {
	id, ok := strings.CutPrefix(name, "state.")
	id, ok2 := strings.CutSuffix(id, ".json")

	if ok && ok2 && attemptRe.MatchString(id) {
		return true
	}

	// HOW AN ATTEMPT'S AGENT ENDED (#1391), cleared with its hooks' records.
	id, ok = strings.CutPrefix(name, "exit.")
	id, ok2 = strings.CutSuffix(id, ".json")

	return name == agentRecord || (ok && ok2 && attemptRe.MatchString(id))
}

// The environment an attempt gives its agent, which its hooks record under, and which no
// workspace secret may set.
const (
	envAgentAttempt      = "BILLET_AGENT_ATTEMPT"
	envAgentConversation = "BILLET_AGENT_CONVERSATION"
)

// agentAttempt is one attempt of the agent's start: the identity its hooks record under,
// and the conversation they record for.
type agentAttempt struct {
	id, conversation string
}

// attemptRe is an attempt's identity: 32 lower-case hexadecimal digits.
var attemptRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// beginAttempt makes an attempt of c's start: a fresh identity, recorded root's alone at
// c.attempt for the state service, which answers only the record made under it; then every
// record an earlier attempt left is removed, as housekeeping only, so one that cannot be is
// said on warn and stops nothing. A late hook of an earlier attempt, a Claude Code
// the owner runs in the terminal, and one the agent runs itself under another session each
// record under another identity, or none, and are never answered as this one.
func beginAttempt(ctx context.Context, c agentStartConfig, warn io.Writer) (agentAttempt, error) {
	_, a, err := beginAttemptAs(ctx, c, warn)

	return a, err
}

// beginAttemptAs is beginAttempt, answering c as this attempt asks the agent: a scheduled run's
// continuation and prompt judged again once the attempt it replaces is read and its finish latched
// (#1464), so a finish recorded since its start decided (a settle's wait, a fallback) is never
// followed by either.
func beginAttemptAs(ctx context.Context, c agentStartConfig, warn io.Writer) (agentStartConfig, agentAttempt,
	error,
) {
	// NOTHING OF A START PAST ITS BOUND: an expired start neither clears the records nor
	// replaces the identity that runs now.
	if err := ctx.Err(); err != nil {
		return c, agentAttempt{}, fmt.Errorf("begin the agent's attempt: %w", err)
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return c, agentAttempt{}, fmt.Errorf("draw the agent's attempt: %w", err)
	}

	a := agentAttempt{id: fmt.Sprintf("%x", raw), conversation: c.conversation}

	// A SCHEDULED RUN'S FINISH IS LATCHED BEFORE ANOTHER ATTEMPT REPLACES THE ONE THAT RECORDED IT
	// (#1464), whatever began this one (its supervisor's restart, a settle's, its owner's, a
	// fallback): that attempt's record goes with it. A finish that cannot be latched, or an attempt
	// that cannot be read, starts nothing; a record that cannot be read latches nothing, and tells
	// the run nothing.
	if c.task != "" && c.finished != "" {
		wanted := c.prompt

		prev, err := readAttempt(c.attempt, latchRoots)

		switch {
		case errors.Is(err, iofs.ErrNotExist):
			prev = ""
		case err != nil:
			return c, agentAttempt{}, fmt.Errorf("read the attempt this one replaces, whose finish is latched "+
				"first: %w", err)
		}

		// THE REPLACED ATTEMPT'S RECORD READ ONCE, for all that is decided of it: none where there is no
		// attempt, and a record that cannot be read, or of another attempt, may say anything.
		rec := guestagentstate.Record{State: guestagentstate.StateNone}
		if prev != "" {
			rec = guestagentstate.ReadRecord(filepath.Join(c.state, recordName(prev)))
		}

		if rec.State == guestagentstate.StateFinished && rec.Attempt == prev {
			if err := latchFinish(c.finished, prev, latchRoots, time.Now()); err != nil {
				return c, agentAttempt{}, fmt.Errorf("latch the scheduled run's finish before its agent is "+
					"started again: %w", err)
			}
		}

		// JUDGED AGAIN NOW, after whatever waited since the start decided: a run whose finish is latched,
		// or may be, is told neither to go on nor its prompt; and a begin whose agent its prompt was to be
		// asked again, never asked as its start judged, is never asked it once a hook of that agent's
		// recorded anything. A resume of a conversation Claude Code never kept fires no hook at all, so
		// its record is never there (2.1.331, measured 2026-12-05).
		mayHave := rec.State == guestagentstate.StateUnknown || rec.State == guestagentstate.StateFinished
		if c.finishedRun = c.finishedRun || mayHave || runFinished(c.finished, latchRoots); c.finishedRun {
			c.continued = false
			if !c.resume {
				c.prompt = ""
			}
		}

		// ASKED ONCE OVER THE WHOLE RUN: a hook of the replaced agent recorded, or its lineage says an
		// agent before it was asked, or may.
		c.promptAsked = c.promptAsked || rec.State != guestagentstate.StateNone ||
			promptAskedBefore(c.lineage, prev, latchRoots)
		if c.promptAsked && !c.resume {
			c.prompt = ""
		}

		if wanted != "" && c.prompt == "" {
			_, _ = fmt.Fprintf(warn, "the scheduled run's prompt is not asked of this attempt: its agent was "+
				"asked it before, or its run finished, or either may have (finished %t, asked %t)\n",
				c.finishedRun, c.promptAsked)
		}
	}

	// WHAT BEGAN THE ATTEMPT IS NAMED BEFORE IT IS RECORDED (#1462): an owner's start, by its
	// request, so the supervisor never sees its attempt without knowing it began a new lineage and
	// its start knows the attempt its own; and whether it begins its conversation with a scheduled
	// run's prompt, the one attempt that may have been asked it, and whether an agent before it was
	// asked it (#1464). A name that cannot be written costs the agent nothing but those: its
	// supervisor counts on, its owner's start is told nothing, no later start takes its prompt as
	// never asked, and the next begin reads the lineage it does not find as one that may say its
	// prompt was asked.
	if c.lineage != "" {
		if err := writeRootRecord(c.lineage, agentLineage{Attempt: a.id, Owner: c.owner, Request: c.ownerRequest,
			Prompt: c.prompt != "" && !c.resume, Replaced: c.replaced, PromptAsked: c.promptAsked}); err != nil {
			_, _ = fmt.Fprintf(warn, "what began the agent's attempt was not named: %v\n", err)
		}
	}

	// ROOT'S ALONE, in /run/billet, which only root may write: the account the agent runs as
	// cannot name the attempt the service answers for.
	if _, err := (durablefile.Installer{}).Install(filepath.Dir(c.attempt), filepath.Base(c.attempt), 0o644,
		func(w io.Writer) error {
			_, err := io.WriteString(w, a.id+"\n")

			return err
		}); err != nil {
		return c, agentAttempt{}, fmt.Errorf("record the agent's attempt: %w", err)
	}

	// AFTER THE IDENTITY IS THE NEW ONE, never before: a read between the two would find the
	// old attempt standing without its record. A record left behind is no attempt's now, and
	// one the account made impossible to remove must not keep its agent from starting.
	if err := clearRecords(c.state); err != nil {
		_, _ = fmt.Fprintf(warn, "an earlier attempt's records were not all removed, which the agent's state "+
			"never answers: %v\n", err)
	}

	return c, a, nil
}

// command is the agent's command line under the attempt: its identity and conversation set
// by env on the agent's own process alone, never in its tmux session's environment, which
// every pane opened in the session after it would inherit.
func (a agentAttempt) command(argv []string) []string {
	cmd := make([]string, 0, 3+len(argv))
	cmd = append(cmd, "/usr/bin/env", envAgentAttempt+"="+a.id, envAgentConversation+"="+a.conversation)

	return append(cmd, argv...)
}

// lockAgentStart holds the one start of the agent at a time, on a lock beside its attempt's
// record, until the answer is called.
func lockAgentStart(ctx context.Context, attempt string) (func(), error) {
	f, err := os.OpenFile(attempt+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the agent's start lock: %w", err)
	}

	tick := time.NewTicker(agentLockPoll)
	defer tick.Stop()

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()

			return nil, fmt.Errorf("hold the agent's start lock: %w", err)
		}

		select {
		case <-ctx.Done():
			_ = f.Close()

			return nil, fmt.Errorf("another start of the agent held its lock past this start's bound: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// within says path lies within dir, by whole components, once each is resolved as the
// kernel resolves it: dir's parent and path's parent exist, which the start made.
func within(path, dir string) (bool, error) {
	// THE WHOLE PATH WHERE IT EXISTS, a link at its end included (the start's MkdirAll and
	// Chown follow one), and its parent's resolution beside its name where it does not.
	resolve := func(p string) (string, error) {
		p = filepath.Clean(p)

		whole, err := filepath.EvalSymlinks(p)

		switch {
		case err == nil:
			return whole, nil
		case !errors.Is(err, iofs.ErrNotExist):
			return "", err
		}

		parent, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			return "", err
		}

		return filepath.Join(parent, filepath.Base(p)), nil
	}

	p, err := resolve(path)
	if err != nil {
		return false, err
	}

	d, err := resolve(dir)
	if err != nil {
		return false, err
	}

	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false, err
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}

// agentLockPoll is how often a start held back by another asks for the lock again.
const agentLockPoll = 100 * time.Millisecond

// agentEndWait bounds how long a start waits for the end of an attempt whose session it saw go:
// a pane closed under the agent ends the session before its command has recorded how the agent
// ended, and a fallback is never chosen on an end not yet recorded. Past the command's own grace
// before it passes a stop on, so a stop it holds is recorded first.
const agentEndWait = stopGrace + 2*time.Second

// awaitAgentExit is the record of how attempt's agent ended, read again while it is not there
// yet, for at most wait and within ctx: os.ErrNotExist only once wait has passed.
func awaitAgentExit(ctx context.Context, dir, attempt string, wait time.Duration) (agentExit, error) {
	deadline := time.Now().Add(wait)

	tick := time.NewTicker(agentWatchEvery / 5)
	defer tick.Stop()

	for {
		e, err := readAgentExit(dir, attempt)
		if !errors.Is(err, iofs.ErrNotExist) || !time.Now().Before(deadline) {
			return e, err
		}

		select {
		case <-ctx.Done():
			// COULD NOT TELL, never an end that is not there.
			return agentExit{}, fmt.Errorf("wait for the agent's end: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// errRestartSpent is a restart whose attempt is no longer the one recorded: spent, or replaced
// meanwhile by another start, never undone.
var errRestartSpent = errors.New("the attempt the restart would start again is no longer the one recorded, so " +
	"nothing is started")

// restartOf is c as the restart asked at path (#1391): refused unless the attempt it names is
// the one recorded now, which the caller's start lock holds (errRestartSpent where it is not); a
// resume of c's conversation, its prompt dropped and its permission mode kept, said to be begun
// here where c began it. A settle's restart of a start that names no conversation (#1463) starts
// as its request says, a conversation of its own as before; the supervisor's and an owner's
// (#1462) start nothing then.
func restartOf(c agentStartConfig, path string, roots func(iofs.FileInfo) bool) (agentStartConfig, agentRestart,
	error,
) {
	r, err := readRestart(path, roots)
	if err != nil {
		return c, r, fmt.Errorf("read the agent's restart: %w", err)
	}

	// AN OWNER'S START IS THE OWNER'S, its attempts a lineage of their own (#1462), under its request.
	c.owner = r.Owner
	if r.Owner {
		c.ownerRequest = r.Request
	}

	// THE ATTEMPT IT NAMES, or none where it names none and none is recorded: a settle's restart of
	// a start the settle held back before it recorded one.
	now, err := readAttempt(c.attempt, roots)

	switch {
	case r.Attempt == "" && errors.Is(err, os.ErrNotExist):
		// A START A SETTLE HELD BACK BEFORE IT RECORDED ANY: started as its request says, a
		// scheduled run's prompt and all, which it was never asked; but an owner's start never asks
		// the prompt (#1462).
		if r.Owner {
			c.prompt = ""
		}

		return c, r, nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return c, r, fmt.Errorf("read the attempt the restart would start again: %w", err)
	case err != nil || now != r.Attempt:
		return c, r, errRestartSpent
	}

	// AN EXIT ITS OWNER CHOSE STANDS (#1463): a settle's restart of an agent its owner exited as the
	// settle came starts nothing, and an end that cannot be read may be one.
	if r.Settle && r.Attempt != "" {
		if end, err := readAgentExit(c.state, r.Attempt); err == nil && end.how() == guestagentstate.ExitDeliberate ||
			err != nil && !errors.Is(err, os.ErrNotExist) {
			return c, r, errors.New("the agent's owner exited it, or how it ended could not be read, so it is not " +
				"started again")
		}
	}

	// A SETTLE'S RESTART OF A BEGIN WHOSE AGENT NEVER RAN (#1463), the start having ended before
	// any hook of the agent's recorded anything, begins as its request says, a scheduled run's prompt
	// and all: the agent was never asked it. A record that cannot be looked up may be one, and a
	// prompt is never asked twice. AN OWNER'S START NEVER ASKS THE PROMPT AGAIN (#1462): its exec may
	// have handed the prompt over before any hook wrote.
	// ONLY OF THE ATTEMPT THAT BEGAN IT WITH ITS PROMPT, as its lineage says: a resume that sat idle
	// records no hook either, and was never the one asked.
	if r.Settle && r.Attempt != "" && c.conversation != "" && c.prompt != "" && !c.resume {
		_, err := os.Lstat(filepath.Join(c.state, recordName(r.Attempt)))
		if l, ok := lineageOf(c.lineage, r.Attempt, roots); ok && l.Prompt && errors.Is(err, os.ErrNotExist) {
			return c, r, nil
		}
	}

	switch {
	case c.conversation == "" && r.Settle:
		c.prompt = ""

		return c, r, nil
	case c.conversation == "":
		return c, r, errors.New("the agent's start names no conversation to resume, so it is not started again")
	}

	// A RESTART OF A SCHEDULED RUN'S AGENT GOES ON WITH ITS TASK (#1464): the supervisor's and a
	// settle's, never an owner's, who may want to talk to it; and never where the agent that ended
	// recorded it finished, which no run is told to undo, nor where its record cannot be read or the
	// run's finish is latched, or may be. Judged again as its attempt begins.
	c.continued = c.task != "" && !r.Owner && !c.finishedRun && !mayHaveFinished(c.state, r.Attempt) &&
		!runFinished(c.finished, roots)
	c.beganHere, c.resume, c.prompt = !c.resume, true, ""

	return c, r, nil
}

// startAndWatch starts the agent and holds the start to its staying up.
//
// STILL RUNNING A MOMENT LATER, OR A BEGIN ASKED AS A RESUME ONCE: a conversation begun
// under an id an earlier start of this workspace already began ends the agent at once, and
// the same id is resumed instead. NEVER THE OTHER WAY, but for a resume the guest's
// supervisor asked of a conversation this guest's own start began (beganHere, #1391): a
// resume of it that ends at once with Claude Code's refusal of a conversation it does not keep
// (status 1; it keeps one only once a prompt is sent) is begun under its id once. A begin
// under an id Claude Code already keeps ends at once with status 1 and leaves it as it was
// (2.1.331, measured 2026-12-04), so neither way ever replaces a conversation. NEVER AFTER AN
// END ITS AGENT'S COMMAND RECORDED AS ITS OWN CHOICE OR A STOP: an owner who exited at once is
// not started again. A resume its owner asked for that ends is said, never turned into a new,
// empty conversation under the id they asked to go on with; and a session that ends again is
// said, not reported started.
func startAndWatch(c agentStartConfig, start func(agentStartConfig) (agentStartConfig, string, error),
	staysUp func(agentStartConfig) (bool, error), endOf func(attempt string) (agentExit, error), stderr io.Writer,
) error {
	// WHAT THE FIRST ATTEMPT BEGAN AS IS KEPT (#1464): a run its begin found finished, or may be, is
	// told neither to go on nor its prompt by the fallback after it.
	began, attempt, err := start(c)
	c.finishedRun, c.promptAsked = c.finishedRun || began.finishedRun, c.promptAsked || began.promptAsked

	if err != nil {
		return err
	}

	alive, err := staysUp(c)

	// HOW THE ATTEMPT THAT ENDED ENDED, as its command recorded it.
	// A RECORD THAT CANNOT BE READ may say its owner chose the end: no fallback follows it.
	e, recorded, untold := agentExit{}, false, false
	if err == nil && !alive {
		got, rerr := endOf(attempt)
		e, recorded, untold = got, rerr == nil, rerr != nil && !errors.Is(rerr, iofs.ErrNotExist)
	}

	// ONLY AFTER A RECORDED CRASH: an end not recorded yet may be a stop its command still waits on.
	crashed := recorded && e.how() == guestagentstate.ExitCrashed

	// A CRASH BY A SIGNAL ALONE IS HANDED TO THE SUPERVISOR (#1463): an exit status of the agent's
	// own as it starts (Claude Code's refusal of a conversation it does not keep, one that cannot
	// sign in) ends it every time, and is said, never answered started.
	signalled := func() bool { return crashed && e.Signal != 0 }

	// THE ONE ATTEMPT AFTER A FALLBACK, which no fallback follows.
	again := func() {
		if _, attempt, err = start(c); err == nil {
			alive, err = staysUp(c)
		}

		e, recorded, crashed = agentExit{}, false, false
		if err == nil && !alive {
			got, rerr := endOf(attempt)
			e, recorded = got, rerr == nil
			crashed = recorded && e.how() == guestagentstate.ExitCrashed
		}
	}

	switch {
	case err != nil || alive || c.conversation == "" || untold || !crashed:
	case !c.resume && e.Code == 1 && e.Signal == 0:
		// A BEGIN REFUSED, ITS CONVERSATION KEPT ALREADY, IS RESUMED, and a scheduled run's resumed
		// so goes on with its task: a guest's reboot begins its run again this way (#1464), but an
		// owner's start never does.
		c.resume, c.replaced, c.prompt = true, true, ""
		c.continued = c.task != "" && !c.owner && !c.finishedRun
		_, _ = fmt.Fprintf(stderr, "the agent ended as it began conversation %s; resuming it instead\n", c.conversation)

		again()
	case c.beganHere && recorded && e.Code == 1 && e.Signal == 0:
		// A CONVERSATION CLAUDE CODE NEVER KEPT WAS NEVER ASKED ITS PROMPT, which it keeps as soon
		// as one is sent: a scheduled run's is begun with it now, its first asking (#1464), but never
		// an owner's start's, whose words promise it never asks the prompt again (#1462).
		c.resume, c.beganHere, c.continued, c.replaced, c.prompt = false, false, false, true, ""
		if c.task != "" && !c.owner && !c.finishedRun && !c.promptAsked {
			c.prompt = c.task
		}

		if c.task != "" && !c.owner && c.prompt == "" {
			_, _ = fmt.Fprintf(stderr, "the scheduled run's prompt is not asked again (finished %t, asked %t)\n",
				c.finishedRun, c.promptAsked)
		}
		_, _ = fmt.Fprintf(stderr, "the agent ended as it resumed conversation %s, which this guest began and "+
			"Claude Code did not keep; beginning it under its id instead\n", c.conversation)

		again()
	}

	switch {
	case err != nil:
		return err
	case !alive && signalled() && c.conversation != "":
		// A CRASH ITS COMMAND RECORDED IS THE SUPERVISOR'S (#1463): the start answers done, so its
		// unit stays active for the reload the supervisor restarts it by, backed off and counted.
		_, _ = fmt.Fprintf(stderr, "the agent crashed as it started on conversation %s; its supervisor starts it "+
			"again\n", c.conversation)

		return nil
	case !alive:
		return errors.New("the agent's session ended as it started")
	}

	return nil
}

// endedBySettle says a start whose ctx ended was ended by a settle that holds its marker at marker:
// the settle took it for an agent starting, and owes its start.
func endedBySettle(ctx context.Context, marker string) bool {
	if ctx.Err() == nil {
		return false
	}

	held, _, err := guestcheckout.SettleOf(marker, time.Now())

	return err == nil && held
}

// ownerChose refuses a settle's restart of attempt whose agent its owner exited, as its command
// recorded in state, or whose end cannot be read, which may say so: waited for, bounded, since a
// pane goes before its command has recorded how its agent ended.
func ownerChose(ctx context.Context, state, attempt string) error {
	end, err := awaitAgentExit(ctx, state, attempt, agentEndWait)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil || end.how() == guestagentstate.ExitDeliberate:
		return errors.New("the agent's owner exited it as its settle's restart waited, or how it ended could " +
			"not be read, so it is not started again")
	}

	return nil
}

// settleWaits asks running again, every agentWatchEvery, while it answers a session that runs,
// for at most agentEndWait and within ctx, from what was first answered: a settle's restart waits
// out the session its settle ended, past the agent's command's own grace.
func settleWaits(ctx context.Context, running bool, err error, ask func(context.Context) (bool, error)) (bool,
	error,
) {
	// ITS BOUND HOLDS EVERY QUESTION ASKED IN IT, never one begun just before it ends.
	ctx, cancel := context.WithTimeout(ctx, agentEndWait)
	defer cancel()

	tick := time.NewTicker(agentWatchEvery)
	defer tick.Stop()

	for err == nil && running {
		select {
		case <-ctx.Done():
			return running, nil
		case <-tick.C:
		}

		running, err = ask(ctx)
		if err != nil && ctx.Err() != nil {
			return true, nil
		}
	}

	return running, err
}

// agentWatch is how long a started agent must stay up to be reported started, and how
// often its session is asked.
const (
	agentWatch      = 10 * time.Second
	agentWatchEvery = 500 * time.Millisecond
	// scatterBound bounds the pid's scatter inside the start's own bound.
	scatterBound = 15 * time.Second
)

// startAgentSession starts the agent's tmux session, through the prelude, as the account,
// under attempt.
// sessionArgs is /bin/sh's arguments for the agent's session: the prelude, then tmux with the
// agent's command after its "--".
//
// UMASK 077, so whatever the agent writes, into its home or anywhere, is its account's
// alone: on a home whose server forces one owner for every file, that ownership and the mode
// are all that keep it the owner's (#1176). A TMUX SERVER OF ITS OWN, on a socket in the
// agent's state directory: a server the owner started from the terminal on the account's
// default socket would otherwise take the session, and give the agent that server's
// environment and umask, not this one's. THE ATTEMPT ON THE AGENT'S COMMAND ALONE, never on
// tmux's: a session's environment reaches every pane it opens later.
func sessionArgs(c agentStartConfig, account agentUser, attempt agentAttempt) []string {
	return append([]string{"-c", agentPrelude, "billet-agent", c.codexShared(), c.codexHome(account), c.tmux,
		"-S", c.socket(), "new-session", "-d", "-s", agentSession, "-c", c.checkout, "--"},
		attempt.command(c.command())...)
}

func startAgentSession(ctx context.Context, c agentStartConfig, account agentUser, environment []string,
	attempt agentAttempt,
) error {
	shellArgs := sessionArgs(c, account, attempt)

	cmd := exec.CommandContext(ctx, "/bin/sh", shellArgs...)
	cmd.Dir = c.checkout
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential(), Setsid: true}

	// NOTHING TMUX SAYS IS READ: it runs with the workspace's secrets in its environment,
	// so its status alone is reported.
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("start the agent's tmux session: %w", err)
	}

	return nil
}

// agentStaysUp reports whether the agent's session is still there after agentWatch,
// asked every agentWatchEvery: false as soon as it is gone, an error when it cannot tell.
func agentStaysUp(ctx context.Context, c agentStartConfig, account agentUser, environment []string) (bool, error) {
	deadline := time.Now().Add(agentWatch)

	tick := time.NewTicker(agentWatchEvery)
	defer tick.Stop()

	for {
		running, err := agentRunning(ctx, c, account, environment)
		if err != nil || !running {
			return false, err
		}

		if !time.Now().Before(deadline) {
			return true, nil
		}

		select {
		case <-ctx.Done():
			return false, fmt.Errorf("could not tell whether the agent stayed up: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// agentRunning reports whether the agent's tmux session is there, asked as the account
// whose tmux server it is: 0 is yes, 1 is no, anything else could not tell.
func agentRunning(ctx context.Context, c agentStartConfig, account agentUser, environment []string) (bool, error) {
	// AN EXACT NAME (=), never tmux's prefix or pattern match, which would read a session
	// the owner named billet-agent-x as this one.
	//nolint:gosec // G204: the image's own tmux, its socket and a fixed session name.
	cmd := exec.CommandContext(ctx, c.tmux, "-S", c.socket(), "has-session", "-t", "="+agentSession)
	cmd.Env = environment
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: account.credential()}

	err := cmd.Run()

	exit, isExit := errors.AsType[*exec.ExitError](err)

	switch {
	case err == nil:
		return true, nil
	case isExit && exit.ExitCode() == 1:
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
	return &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid), Groups: u.groups}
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
// agentOwnNames are the environment's names the agent's start sets, or leaves unset,
// itself: never a workspace secret's.
var agentOwnNames = map[string]bool{
	"HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TERM": true, "LANG": true, "PATH": true,
	"DISABLE_AUTOUPDATER": true, "CLAUDE_CONFIG_DIR": true, "CODEX_HOME": true,
	envAgentAttempt: true, envAgentConversation: true,
}

// secretsForAgent is the workspace's secrets without the names the start sets itself: a
// secret never says where the agent's configuration is (which would send its sign-in off
// the owner's home, or onto the guest's disk where none is mounted), nor anything else
// the start sets.
func secretsForAgent(secrets []string) []string {
	var kept []string

	for _, kv := range secrets {
		if name, _, _ := strings.Cut(kv, "="); !agentOwnNames[name] {
			kept = append(kept, kv)
		}
	}

	return kept
}

func agentEnvironment(c agentStartConfig, account agentUser) ([]string, error) {
	var environment []string

	if c.secrets != "" {
		secrets, err := guestsecrets.ReadEnvironment(c.secrets)
		if err != nil {
			return nil, fmt.Errorf("read the workspace's secrets: %w", err)
		}

		environment = secretsForAgent(secrets)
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
			"CODEX_HOME="+c.codexHome(account))
	}

	return environment, nil
}

// agentServe is `billet guest agent serve` (#1324): root, on vsock guestagentstate.Port,
// answering the host alone whether the agent's session is up and what its hooks last
// recorded under the attempt that runs now, in closed sets, and writing nothing. The
// session is the kernel's word, read from the cgroup of the unit that started the agent;
// the hooks' record is read without following a link.
func agentServe(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent serve", env.Stdout)

	c := agentServeConfig{isCgroup2: isCgroup2, readEvents: readCgroupEvents, rootOnly: rootOnly}

	fs.StringVar(&c.state, "state", defaultAgentState, "where the agent's hooks record its state")
	fs.StringVar(&c.cgroup, "cgroup", defaultAgentCgroup, "the cgroup of the unit that starts the agent")
	fs.StringVar(&c.attempt, "attempt", defaultAgentAttempt, "where the agent's start records its attempt, root's")
	fs.StringVar(&c.supervision, "supervision", defaultAgentSupervision,
		"where the agent's supervisor records what it decided, root's")
	fs.StringVar(&c.ownerStart, "owner-start", defaultAgentOwnerStart,
		"where the last start its owner asked, and what became of it, is recorded, root's")
	fs.StringVar(&c.lineage, "lineage", defaultAgentLineage, "where what began each attempt is named, root's")
	fs.StringVar(&c.finished, "finished", defaultAgentFinished,
		"where a scheduled run's finish is latched before its agent is started again, root's")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if !filepath.IsAbs(c.state) || !filepath.IsAbs(c.cgroup) || !filepath.IsAbs(c.attempt) ||
		!filepath.IsAbs(c.supervision) || !filepath.IsAbs(c.ownerStart) || !filepath.IsAbs(c.lineage) ||
		!filepath.IsAbs(c.finished) {
		return errors.New("billet guest agent serve: --state, --cgroup, --attempt, --supervision, --owner-start, " +
			"--lineage and --finished are absolute paths")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	listener, err := guestagentstate.Listen()
	if err != nil {
		return fmt.Errorf("billet guest agent serve: %w", err)
	}

	return guestagentstate.Serve(ctx, listener, agentAnswer(c), slog.New(slog.NewTextHandler(env.Stderr, nil)))
}

// agentServeConfig is where the service reads what it answers, and how it judges a cgroup
// directory and a file that must be root's alone; a test gives its own judges.
type agentServeConfig struct {
	state, cgroup, attempt string
	// supervision is the supervisor's record (#1391), root's: what it decided of an attempt
	// whose agent ended; ownerStart the last start its owner asked (#1462), root's, and what
	// became of it, none when empty.
	supervision, ownerStart string
	// lineage is what began each attempt (#1462), finished a scheduled run's finish its supervisor
	// latched before a restart (#1464), both root's.
	lineage, finished string
	// isCgroup2 judges the slice of an absent unit, and readEvents reads a present unit's
	// events once its descriptor is held to cgroup2 (readCgroupEvents).
	isCgroup2  func(dir string) (bool, error)
	readEvents func(unit string, limit int) ([]byte, error)
	rootOnly   func(iofs.FileInfo) bool
}

// rootOnly says a file is root's alone to write.
func rootOnly(st iofs.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)

	return ok && requestIsRoots(sys.Uid, st.Mode())
}

// defaultAgentCgroup is the cgroup systemd gives the unit that starts the agent
// (billet-guest-coding-agent.service, a oneshot that remains), which holds the agent's tmux
// server, the agent and everything they start, and nothing the workspace's account starts
// anywhere else (measured, docs/reference/records/credential-homes.md).
const defaultAgentCgroup = "/sys/fs/cgroup/system.slice/billet-guest-coding-agent.service"

// agentAnswer is what the service answers for the agent c describes: its session as its
// unit's cgroup says, and the hooks' record made under the attempt that runs now, both read
// while that attempt ran.
func agentAnswer(c agentServeConfig) func(context.Context) guestagentstate.Answer {
	return func(context.Context) guestagentstate.Answer {
		// THE LAST START ITS OWNER ASKED, beside whatever else is answered (#1462), READ BEFORE THE
		// SESSION: an outcome is never answered beside a session read before it was recorded.
		request, outcome := ownerStartOf(c.ownerStart, c.rootOnly, time.Now())

		// ONCE AGAIN AT MOST: a new attempt recorded while its predecessor was read leaves
		// that read nobody's, and it is made again of the new one.
		a, held := c.answerOnce()
		if !held {
			if a, held = c.answerOnce(); !held {
				a = guestagentstate.Answer{Session: guestagentstate.SessionUnknown,
					State: guestagentstate.StateUnknown}
			}
		}

		a.StartRequest, a.StartOutcome = request, outcome

		// A FINISH LATCHED BEFORE ITS AGENT WAS STARTED AGAIN (#1464), whatever attempt runs now. ONE THAT
		// CANNOT BE READ MAY SAY THE RUN FINISHED: nothing is told of the session or the record then, but a
		// finished the attempt that runs recorded itself; its restarts and its owner's start are kept.
		if c.finished != "" {
			switch attempt, at, err := latchedFinishAt(c.finished, c.rootOnly); {
			case err != nil && a.State != guestagentstate.StateFinished:
				a.Session, a.State, a.Event, a.At, a.Exit, a.Replaced = guestagentstate.SessionUnknown,
					guestagentstate.StateUnknown, "", "", "", false
			case err == nil:
				a.FinishedAttempt, a.FinishedAt = attempt, at
			}
		}

		return a
	}
}

// answerOnce is the answer for the attempt recorded now, and whether that attempt was still
// the one recorded once its record and its session were read: an answer only of an attempt
// that ran throughout its read.
func (c agentServeConfig) answerOnce() (guestagentstate.Answer, bool) {
	attempt, err := readAttempt(c.attempt, c.rootOnly)

	switch {
	case errors.Is(err, iofs.ErrNotExist):
		// NONE ONLY IF STILL NONE once the session is read: a first attempt recorded
		// meanwhile makes the read one of no attempt's, and it is asked again.
		session := agentSessionOf(c)

		switch _, now := readAttempt(c.attempt, c.rootOnly); {
		case errors.Is(now, iofs.ErrNotExist):
			return guestagentstate.Answer{Session: session, State: guestagentstate.StateNone}, true
		case now == nil:
			return guestagentstate.Answer{}, false
		default:
			return guestagentstate.Answer{Session: session, State: guestagentstate.StateUnknown}, true
		}
	case err != nil:
		return guestagentstate.Answer{Session: agentSessionOf(c), State: guestagentstate.StateUnknown}, true
	}

	rec := guestagentstate.ReadRecord(filepath.Join(c.state, recordName(attempt)))

	switch {
	case rec.State == guestagentstate.StateUnknown || rec.State == guestagentstate.StateNone:
		rec = guestagentstate.Record{State: rec.State}
	case rec.Attempt != attempt:
		// ITS NAME IS ITS ATTEMPT'S, AND SO IS WHAT IT SAYS: a file whose own attempt says
		// otherwise is not this attempt's record.
		rec = guestagentstate.Record{State: guestagentstate.StateUnknown}
	}

	session := agentSessionOf(c)

	// WHAT THE SUPERVISOR DECIDED OF THIS ATTEMPT (#1391), read while it is still the one
	// recorded, and answered only of it.
	sup, supErr := readSupervision(c.supervision, c.rootOnly)

	// WHETHER IT REPLACED AN EARLIER ATTEMPT OF ITS START (#1464), read while it is still the one
	// recorded: a new attempt names its lineage before it is recorded.
	lineage, lineaged := lineageOf(c.lineage, attempt, c.rootOnly)

	if now, err := readAttempt(c.attempt, c.rootOnly); err != nil || now != attempt {
		return guestagentstate.Answer{}, false
	}

	answer := guestagentstate.Answer{Session: session, State: rec.State, Event: rec.Event, At: rec.At}

	// NOTHING OF THE ATTEMPT'S RECORD WHERE THE SUPERVISOR'S CANNOT BE TOLD: it may say the
	// record is an ended agent's.
	untold := guestagentstate.Answer{Session: guestagentstate.SessionUnknown, State: guestagentstate.StateUnknown}

	switch {
	case supErr != nil && !errors.Is(supErr, iofs.ErrNotExist):
		answer = untold
	case supErr != nil:
	case sup.Attempt != attempt:
		// ANOTHER ATTEMPT'S RECORD, the one a restart under way replaced, or the one before a start
		// by hand: what the supervisor decided of it says nothing of this one, but its count of
		// restarts in a row still runs, so an attempt its restart began is said to be one from the
		// moment it is recorded.
		answer.Restarts = sup.Restarts
	case sup.Phase == phaseRunning:
		// AN AGENT STARTED AGAIN IS SAID TO BE SO, whenever it is asked: a scheduled run that never
		// saw it restarting is never failed as one whose agent did not start.
		answer.Restarts = sup.Restarts
	case sup.Phase == phaseRestarting && session != guestagentstate.SessionUnknown:
		// THE ENDED AGENT'S FINISHED ALONE, as the ended agent's, while it is the attempt recorded:
		// a run it finished before it ended is done. Never what else it last did, which a restarted
		// one does not. The new attempt is never credited with it: its record is read by its own
		// name and held to its own attempt, and this record is honoured only for the attempt it
		// names.
		answer = guestagentstate.Answer{Session: guestagentstate.SessionRestarting, State: guestagentstate.StateNone,
			Exit: sup.Exit, Restarts: sup.Restarts}

		switch rec.State {
		case guestagentstate.StateFinished:
			answer.State, answer.Event, answer.At = rec.State, rec.Event, rec.At
		case guestagentstate.StateUnknown:
			// A RECORD IT COULD NOT READ MAY SAY THE ENDED AGENT FINISHED: nothing is told of the
			// session or the record, its count kept.
			answer = guestagentstate.Answer{Session: guestagentstate.SessionUnknown,
				State: guestagentstate.StateUnknown, Restarts: sup.Restarts}
		}
	case sup.Phase == phaseRestarting:
		answer = untold
	case sup.Phase == phaseExited:
		// ITS LAST WORD KEPT, the record of the attempt that exited.
		answer.Session, answer.Exit, answer.Restarts = guestagentstate.SessionExited, sup.Exit, sup.Restarts
	}

	// AN ATTEMPT THAT REPLACED AN EARLIER ONE OF ITS START IS SAID TO (#1464), as its lineage says,
	// beside anything but an answer that could tell nothing: one that cannot be read says nothing.
	if lineaged && lineage.Replaced && (answer.Session != guestagentstate.SessionUnknown ||
		answer.State != guestagentstate.StateUnknown) {
		answer.Replaced = true
	}

	return answer, true
}

// readAttempt is the attempt recorded at path, which must be root's alone and one identity.
func readAttempt(path string, rootOnly func(iofs.FileInfo) bool) (string, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			return "", iofs.ErrNotExist
		}

		return "", err
	}
	defer f.Close()

	if !rootOnly(st) {
		return "", errors.New("the agent's attempt is not a file root alone may write")
	}

	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return "", err
	}

	attempt := strings.TrimSuffix(string(raw), "\n")
	if !attemptRe.MatchString(attempt) {
		return "", errors.New("the agent's attempt is not one")
	}

	return attempt, nil
}

// agentRecord is the hooks' record's name in the agent's state directory.
const agentRecord = "state.json"

// maxCgroupEvents bounds what a cgroup's events file is read to.
const maxCgroupEvents = 4 << 10

// agentSessionOf is whether the agent's session is up, AS THE GUEST'S KERNEL SAYS: up while
// the cgroup of the unit that started it holds a process (its tmux server, the agent, or
// what they started and left running), down when it holds none or there is no such cgroup
// beneath a slice that is a cgroup2 directory (the unit never started, or systemd removed
// its emptied cgroup), and unknown when its events cannot be read or the slice is not a
// cgroup2 directory, which says nothing of the unit. It asks no tmux, which the account's
// processes could stall. It is still the guest's word: the workspace's account may become
// root.
func agentSessionOf(c agentServeConfig) guestagentstate.Session {
	// THE EVENTS THE KERNEL'S cgroup2 HOLDS, by the descriptor they are read through: a file
	// of another filesystem, a FIFO or a link in their place is nobody's word of the unit.
	raw, err := c.readEvents(c.cgroup, maxCgroupEvents)
	if errors.Is(err, iofs.ErrNotExist) {
		// THE CGROUP ITSELF ABSENT, never its events file in a cgroup that is there, and
		// absent beneath a slice the kernel says is cgroup2: a hierarchy not mounted, or
		// another version's, would leave the unit's path absent while the unit runs.
		if _, derr := os.Lstat(c.cgroup); !errors.Is(derr, iofs.ErrNotExist) {
			return guestagentstate.SessionUnknown
		}

		if v2, err := c.isCgroup2(filepath.Dir(c.cgroup)); err != nil || !v2 {
			return guestagentstate.SessionUnknown
		}

		return guestagentstate.SessionDown
	}

	if err != nil || len(raw) > maxCgroupEvents {
		return guestagentstate.SessionUnknown
	}

	return sessionFromEvents(raw)
}

// sessionFromEvents is what a cgroup's events say of the processes it holds: its
// "populated" line, exactly once, 1 or 0; anything else is unknown.
func sessionFromEvents(raw []byte) guestagentstate.Session {
	session, seen := guestagentstate.SessionUnknown, false

	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "populated" {
			continue
		}

		// ONE "populated" LINE, OF ONE VALUE: a second, or one malformed, is unknown.
		if seen || len(fields) != 2 {
			return guestagentstate.SessionUnknown
		}

		seen = true

		switch fields[1] {
		case "1":
			session = guestagentstate.SessionUp
		case "0":
			session = guestagentstate.SessionDown
		default:
			return guestagentstate.SessionUnknown
		}
	}

	return session
}

// The states an agent's hooks report (#519): what the dashboard shows of it, labelled
// as the guest's report.
var agentStates = map[string]bool{"working": true, "waiting": true, "finished": true}

const (
	// maxHookInput bounds what a hook's stdin is read to: a prompt's hook carries the whole
	// prompt, and one cut short would leave its state unrecorded.
	maxHookInput = 32 << 20
	// maxAgentMessage bounds the message a report keeps.
	maxAgentMessage = 512
)

// agentReport is `billet guest agent report <state>`, which the image's managed
// settings run on the agent's hooks: it records the state and the event's short message
// in <state>/state.json, the guest's own word, which decides nothing in billet. IT NEVER
// FAILS THE HOOK: whatever goes wrong is said on stderr and the command exits 0, so a
// report never stops the agent.
//
// ONLY THE STARTED AGENT'S OWN ATTEMPT AND SESSION ARE RECORDED: the managed settings run
// this hook for every Claude Code in the guest, the owner's own in the terminal and any the
// agent runs itself among them. A hook records only under the attempt its start gave the
// agent's environment (none, for a Claude Code it did not start), and only for the
// conversation that attempt named, by the session the hook's input names.
func agentReport(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest agent report", env.Stdout)
	dir := fs.String("state", defaultAgentState, "where the state is recorded")

	// A FLAG FIRST IS A PERSON ASKING, never a hook, which names its state first: -h is
	// answered as every command answers it.
	if len(args) > 0 && strings.HasPrefix(args[0], "-") {
		return cli.Parse(fs, args)
	}

	if len(args) == 0 || !agentStates[args[0]] {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report: the state is working, waiting or finished")

		return nil
	}

	state := args[0]

	if err := cli.Parse(fs, args[1:]); err != nil {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report:", err)

		return nil
	}

	getenv := env.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	attempt := agentAttempt{id: getenv(envAgentAttempt), conversation: getenv(envAgentConversation)}

	if err := writeAgentState(*dir, state, attempt, env.Stdin, time.Now()); err != nil {
		_, _ = fmt.Fprintln(env.Stderr, "billet guest agent report:", err)
	}

	return nil
}

// agentState is what a report records: the attempt it was made under and the hook's
// session among it.
type agentState struct {
	State   string    `json:"state"`
	Event   string    `json:"event,omitempty"`
	Message string    `json:"message,omitempty"`
	Session string    `json:"session,omitempty"`
	Attempt string    `json:"attempt"`
	At      time.Time `json:"at"`
}

// errOtherSession is a hook of a Claude Code other than the started agent's attempt and
// session, whose state is recorded nowhere.
var errOtherSession = errors.New("the hook is not the started agent's, so nothing is recorded")

// writeAgentState records state, with the event, message and session the hook's input
// names, under attempt, replacing the last record whole: only for a hook of a started
// attempt, and, where it named a conversation, only for that conversation's session.
func writeAgentState(dir, state string, attempt agentAttempt, stdin io.Reader, now time.Time) error {
	if !attemptRe.MatchString(attempt.id) {
		return errOtherSession
	}

	record := agentState{State: state, Attempt: attempt.id, At: now.UTC()}

	if stdin != nil {
		raw, err := io.ReadAll(io.LimitReader(stdin, maxHookInput+1))
		if err == nil && len(raw) <= maxHookInput {
			if input, ok := readHook(raw); ok {
				record.Event = boundedText(input["hook_event_name"], 64)
				record.Message = boundedText(input["message"], maxAgentMessage)

				if conversationRe.MatchString(input["session_id"]) {
					record.Session = input["session_id"]
				}
			}
		}
	}

	switch {
	case attempt.conversation == "" || record.Session == "":
		// WHOSE HOOK THIS IS CANNOT BE TOLD: no conversation to judge it by (an older plane
		// names none, and the attempt reaches every Claude Code the agent runs), or an input
		// that could not be read. It takes the record to unknown, never a state another
		// session's hook may have left, and never its own claim.
		record = agentState{State: string(guestagentstate.StateUnknown), Attempt: attempt.id, At: now.UTC()}
	case record.Session != attempt.conversation:
		return errOtherSession
	}

	out, err := json.Marshal(record)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(dir, recordName(attempt.id), 0o600, func(w io.Writer) error {
		_, err := w.Write(append(out, '\n'))

		return err
	})

	return err
}

// hookMembers are the members of a hook's input a record reads, each a string when it is
// one: the session judges whose hook it is, and the event and message are words only.
var hookMembers = map[string]bool{"hook_event_name": true, "message": true, "session_id": true}

// readHook is a hook's input as one JSON object: its string members of hookMembers, spelled
// exactly, and false when the input is not one object or names any of them twice. A member
// of another type is left out, never the whole input, so an optional field the hook's
// author changes cannot make a readable session unknown; one named twice cannot be told
// which, so nothing of the input is read.
func readHook(raw []byte) (map[string]string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}

	members, seen := map[string]string{}, map[string]bool{}

	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}

		name, ok := t.(string)
		if !ok {
			return nil, false
		}

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}

		if !hookMembers[name] {
			continue
		}

		if seen[name] {
			return nil, false
		}

		seen[name] = true

		var text string
		if json.Unmarshal(value, &text) == nil {
			members[name] = text
		}
	}

	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}

	return members, true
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
