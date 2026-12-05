// Package ws is `billet ws`: a person's own workspaces (ADR-017, #517), from their
// own terminal, through the control plane's edge. It signs the person in through
// the edge's authorisation server (a browser on this machine, or a code entered in
// one anywhere), keeps the token it is given in the person's configuration
// directory, and lists, creates, forks, suspends, resumes, removes and attaches to
// the workspaces the control plane says are theirs.
//
// IT OPENS NO LEDGER AND HOLDS NO CREDENTIAL BUT THE PERSON'S OWN. Everything it
// does is a request the edge authorises for the person who signed in; the
// operator's view and requests are `billet workspaces`, on the controller's host.
package ws

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// Run is `billet ws`.
func Run(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet ws login|logout|ls|show|new|fork|suspend|resume|rm|attach|share|unshare|" +
			"schedule|agent; `billet ws <command> -h` says more")
	}

	switch args[0] {
	case "login":
		return login(ctx, env, args[1:])
	case "logout":
		return logout(ctx, env, args[1:])
	case "ls", "list":
		return list(ctx, env, args[1:])
	case "show":
		return show(ctx, env, args[1:])
	case "new", "create":
		return create(ctx, env, args[1:])
	case "fork":
		return fork(ctx, env, args[1:])
	case "suspend":
		return suspend(ctx, env, args[1:])
	case "resume":
		return resume(ctx, env, args[1:])
	case "rm", "remove":
		return remove(ctx, env, args[1:])
	case "attach":
		return attach(ctx, env, args[1:])
	case "share":
		return share(ctx, env, args[1:])
	case "unshare":
		return unshare(ctx, env, args[1:])
	case "schedule", "schedules":
		return schedule(ctx, env, args[1:])
	case "agent":
		return agentCmd(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown ws command %q; try login, logout, ls, show, new, fork, suspend, resume, rm, attach, "+
		"share, unshare, schedule or agent", args[0])
}

// common is the flags every command after login takes.
type common struct {
	server  *string
	asJSON  *bool
	wait    *bool
	timeout *time.Duration
}

func addCommon(fs *flag.FlagSet) common {
	return common{
		server: fs.String("server", "", "the control plane, when it must be the one signed in to"),
		asJSON: fs.Bool("json", false, "print the workspace as JSON"),
	}
}

// addWait is the flags of a command that records a request: --wait and its bound.
func addWait(fs *flag.FlagSet, c *common) {
	c.wait = fs.Bool("wait", false, "wait until the control plane has carried the request out")
	c.timeout = fs.Duration("timeout", 10*time.Minute, "with --wait, how long to wait")
}

func list(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws ls", env.Stdout)
	c := addCommon(fs)
	all := fs.Bool("all", false, "include destroyed and failed workspaces")
	shared := fs.Bool("shared", false, "list the workspaces others shared with you instead of your own")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	q := url.Values{}
	if *all {
		q.Set("all", "true")
	}

	if *shared {
		q.Set("shared", "true")
	}

	path := "/api/v1/workspaces"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	var out apiwire.WorkspaceList
	if err := cl.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return err
	}
	// A LIST WITHOUT ITS ARRAY is not an empty one.
	if out.Workspaces == nil {
		return errors.New("the control plane's list of your workspaces is not one; try again")
	}

	// A SHARED LIST NAMES EACH ROW'S ROLE: an edge from before shares answers the person's
	// own list to the same query, which is not this one.
	if *shared {
		for i := range out.Workspaces {
			if r := out.Workspaces[i].Role; r != "viewer" && r != "collaborator" {
				return errors.New("the control plane did not answer a list of the workspaces shared with you; it may " +
					"be older than sharing")
			}
		}
	}

	if *c.asJSON {
		return printJSON(env.Stdout, out)
	}

	if len(out.Workspaces) == 0 {
		if *shared {
			fmt.Fprintln(env.Stdout, "No workspaces are shared with you.")
		} else {
			fmt.Fprintln(env.Stdout, "No workspaces.")
		}

		return nil
	}

	w := tabwriter.NewWriter(env.Stdout, 0, 0, 3, ' ', 0)

	if *shared {
		fmt.Fprintln(w, "WORKSPACE\tNAME\tREPOSITORY\tOWNER\tROLE\tSTATE\tCREATED")

		for i := range out.Workspaces {
			ws := &out.Workspaces[i]
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", ws.ID, ws.Name, ws.Repository, ws.Owner, dash(ws.Role),
				ws.State, dash(ws.CreatedAt))
		}

		return w.Flush()
	}

	fmt.Fprintln(w, "WORKSPACE\tNAME\tREPOSITORY\tSTATE\tREQUEST\tCREATED")

	for i := range out.Workspaces {
		ws := &out.Workspaces[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", ws.ID, ws.Name, ws.Repository, ws.State, dash(ws.Request),
			dash(ws.CreatedAt))
	}

	return w.Flush()
}

func show(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws show", env.Stdout)
	c := addCommon(fs)

	id, err := oneID(fs, args, "billet ws show <workspace>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	ws, err := cl.get(ctx, id)
	if err != nil {
		return err
	}

	return printWorkspace(env.Stdout, ws, *c.asJSON)
}

func create(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws new", env.Stdout)
	c := addCommon(fs)
	addWait(fs, &c)
	repository := fs.String("repository", "", "the repository, owner/name (required, but with --resume, where "+
		"absent is the conversation's own workspace's)")
	name := fs.String("name", "", "the workspace's name, a lowercase DNS label (required)")
	golden := fs.String("golden", "", "the golden to start from; absent, the newest of the repository")
	ref := fs.String("ref", "", "the branch, tag or whole commit the checkout is cloned at; absent, the "+
		"repository's default branch, or with --resume the branch the conversation's workspace said it was on")
	resume := fs.String("resume", "", "a conversation of yours, by its id, that the new workspace's agent "+
		"resumes: one a removed workspace of yours held (billet ws show names it)")
	acceptUnsettled := fs.Bool("accept-unsettled", false, "with --resume, go on from what your home holds of a "+
		"conversation whose workspace was stopped before its home was written back (its latest turns may be missing)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// A --resume GIVEN EMPTY, as an unset variable gives it, is a mistake, never a new
	// conversation.
	resumeGiven := false

	fs.Visit(func(f *flag.Flag) { resumeGiven = resumeGiven || f.Name == "resume" })

	if resumeGiven && *resume == "" {
		return errors.New("--resume names a conversation, and it was given empty")
	}

	if *acceptUnsettled && *resume == "" {
		return errors.New("--accept-unsettled goes with --resume")
	}

	if (*repository == "" && *resume == "") || *name == "" {
		return errors.New("usage: billet ws new --repository OWNER/NAME --name NAME [--golden ID] [--ref REF] " +
			"[--wait], or billet ws new --resume CONVERSATION --name NAME [--repository OWNER/NAME] [--ref REF] " +
			"[--wait]")
	}

	if *resume != "" && workspace.CheckConversation(*resume) != nil {
		return errors.New("--resume is a conversation's id, a UUID in lower case")
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var ws apiwire.WorkspaceResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/workspaces",
		apiwire.CreateWorkspaceRequest{Repository: *repository, Name: *name, Golden: *golden, Ref: *ref,
			Resume: optional(*resume), AcceptUnsettled: *acceptUnsettled},
		&ws); err != nil {
		return err
	}
	if workspace.CheckID(ws.ID) != nil || ws.Name != *name ||
		(*repository != "" && !strings.EqualFold(ws.Repository, *repository)) ||
		(*resume != "" && (ws.Conversation != *resume || !ws.ConversationResumed)) {
		return errors.New("the control plane's answer is not the workspace asked for; whether it was recorded is " +
			"not known")
	}

	return cl.settle(ctx, env, c, ws, workspace.StateRunning, "Recorded workspace %s (%s); the control plane "+
		"starts it.")
}

// optional is s as a field a request leaves out when it is empty.
func optional(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}

func fork(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws fork", env.Stdout)
	c := addCommon(fs)
	addWait(fs, &c)
	name := fs.String("name", "", "the fork's name, a lowercase DNS label (required)")
	branch := fs.String("branch", "", "the fork's new branch; absent, billet/<name>")

	id, err := oneID(fs, args, "billet ws fork <workspace> --name NAME [--branch BRANCH] [--wait]")
	if err != nil {
		return err
	}

	if *name == "" {
		return errors.New("usage: billet ws fork <workspace> --name NAME [--branch BRANCH] [--wait]")
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var ws apiwire.WorkspaceResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/workspaces/"+id+"/fork",
		apiwire.ForkWorkspaceRequest{Name: *name, Branch: *branch}, &ws); err != nil {
		return err
	}
	if workspace.CheckID(ws.ID) != nil || ws.ID == id || ws.Name != *name || ws.ForkedFrom != id {
		return errors.New("the control plane's answer is not the fork asked for; whether it was recorded is not " +
			"known")
	}

	return cl.settle(ctx, env, c, ws, workspace.StateRunning, "Recorded fork %s (%s); the control plane "+
		"starts it.")
}

func suspend(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws suspend", env.Stdout)

	return request(ctx, env, fs, args, "suspend", workspace.StateSuspended, nil)
}

func resume(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws resume", env.Stdout)

	return request(ctx, env, fs, args, "resume", workspace.StateRunning, nil)
}

func remove(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws rm", env.Stdout)
	discard := fs.Bool("discard", false, "remove it whatever its checkout holds that is nowhere else: uncommitted "+
		"changes, commits not on the remote, or a checkout that cannot be read")

	return request(ctx, env, fs, args, "rm", workspace.StateDestroyed, discard)
}

// request is suspend, resume or rm: one explicit request for a workspace, and with
// --wait the state it leads to.
func request(ctx context.Context, env cli.Env, fs *flag.FlagSet, args []string, verb string,
	want workspace.State, discard *bool,
) error {
	c := addCommon(fs)
	addWait(fs, &c)

	id, err := oneID(fs, args, "billet ws "+verb+" <workspace> [--wait]")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	method, path := http.MethodPost, "/api/v1/workspaces/"+id+"/"+verb
	if verb == "rm" {
		method, path = http.MethodDelete, "/api/v1/workspaces/"+id
		if discard != nil && *discard {
			path += "?discard=true"
		}
	}

	var ws apiwire.WorkspaceResponse
	if err := cl.do(ctx, method, path, nil, &ws); err != nil {
		return err
	}
	// AN ANSWER FOR ANOTHER WORKSPACE, OR NONE, is not this request's.
	if ws.ID != id {
		return fmt.Errorf("the control plane's answer to %s names %q; whether it was recorded is not known", verb, ws.ID)
	}

	// A REMOVAL REFUSED BEFORE ITS ANSWER WAS WRITTEN: the controller carried it out, and
	// its checkout refused it, before the control plane read the workspace back.
	if verb == "rm" && ws.Request == "" && ws.RemovalRefusal != "" && ws.State != string(workspace.StateDestroyed) {
		return fmt.Errorf("workspace %s was not removed: %s", id, ws.RemovalRefusal)
	}

	words := map[string]string{"suspend": "Recorded a suspend of %s (%s); the control plane carries it out.",
		"resume": "Recorded a resume of %s (%s); the control plane carries it out.",
		"rm":     "Recorded the removal of %s (%s); the control plane destroys it."}[verb]
	if verb == "rm" && ws.RemovalGuarded {
		// THE READ IS ASKED AGAIN WHEN IT IS CARRIED OUT, its writes held (#1039): what the
		// control plane recorded says so, never the flag this command was given.
		words = "Recorded the removal of %s (%s); the control plane destroys it once its guest, its checkout " +
			"frozen, still reports nothing unsaved, and refuses it otherwise."
	}

	return cl.settle(ctx, env, c, ws, want, words)
}

// settle says what was recorded, and with --wait waits for the state it leads to.
func (c *client) settle(ctx context.Context, env cli.Env, flags common, ws apiwire.WorkspaceResponse,
	want workspace.State, recorded string,
) error {
	if !*flags.wait {
		if *flags.asJSON {
			return printJSON(env.Stdout, ws)
		}

		fmt.Fprintf(env.Stdout, recorded+" `billet ws show %s` says where it got.\n", ws.ID, ws.Name, ws.ID)

		return nil
	}

	settled, err := c.await(ctx, ws.ID, want, *flags.timeout)
	if err != nil {
		return err
	}

	return printWorkspace(env.Stdout, settled, *flags.asJSON)
}

// waitEvery is how often --wait reads the workspace.
const waitEvery = 2 * time.Second

// await reads a workspace until it is in want, or in a state it cannot leave for
// want, or the timeout passes.
func (c *client) await(ctx context.Context, id string, want workspace.State, timeout time.Duration,
) (apiwire.WorkspaceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		ws, err := c.get(ctx, id)
		if err != nil {
			return apiwire.WorkspaceResponse{}, err
		}

		state := workspace.State(ws.State)

		switch {
		case state == want:
			return ws, nil
		case ws.State == workspace.StoreLostState && want == workspace.StateDestroyed:
			// REMOVED WITHOUT ITS DISCARD, its store acknowledged lost (#1085): the removal
			// is over, and is shown as what it is, never as destroyed.
			return ws, nil
		case ws.State == workspace.StoreLostState:
			return ws, fmt.Errorf("workspace %s is %s (%s), not %s", id, ws.State, ws.Storage, want)
		case want == workspace.StateDestroyed && ws.Request == "" && ws.RemovalRefusal != "":
			// REFUSED WHEN IT WAS CARRIED OUT (#1039): the checkout changed, or could not be
			// read, after the removal was accepted, and the workspace goes on.
			return ws, fmt.Errorf("workspace %s was not removed: %s", id, ws.RemovalRefusal)
		case state == workspace.StateNeedsRecovery && want == workspace.StateDestroyed &&
			workspace.Request(ws.Request) == workspace.RequestDestroy:
			// A REMOVAL OF ONE THAT NEEDS RECOVERY, recorded and not yet carried out: the
			// controller ends it, and the wait goes on.
		case state == workspace.StateNeedsRecovery:
			return ws, fmt.Errorf("workspace %s needs recovery (%s); an operator recovers it", id, dash(ws.Recovery))
		case want == workspace.StateRunning && state == workspace.StateDestroying && ws.Recovery != "":
			// ENDED BEFORE IT RAN, said as soon as its end is recorded: its storage may take
			// longer to go than the wait lasts, and it will never run (#1037).
			return ws, fmt.Errorf("workspace %s will not run: %s", id, ws.Recovery)
		case state.Terminal() && ws.Recovery != "":
			// ENDED BEFORE IT RAN, and why, as a resume a host could not be told of (#1037).
			return ws, fmt.Errorf("workspace %s is %s, not %s: %s", id, state, want, ws.Recovery)
		case state.Terminal():
			return ws, fmt.Errorf("workspace %s is %s, not %s", id, state, want)
		}

		timer := time.NewTimer(waitEvery)
		select {
		case <-ctx.Done():
			timer.Stop()

			return ws, fmt.Errorf("workspace %s is still %s; `billet ws show %s` says where it gets", id, state, id)
		case <-timer.C:
		}
	}
}

func (c *client) get(ctx context.Context, id string) (apiwire.WorkspaceResponse, error) {
	var ws apiwire.WorkspaceResponse
	if err := c.do(ctx, http.MethodGet, "/api/v1/workspaces/"+id, nil, &ws); err != nil {
		return apiwire.WorkspaceResponse{}, err
	}
	// AN ANSWER FOR ANOTHER WORKSPACE is not this one's state.
	if ws.ID != id {
		return apiwire.WorkspaceResponse{}, fmt.Errorf("the control plane's answer about %s names %q; try again", id,
			ws.ID)
	}

	return ws, nil
}

func printWorkspace(out io.Writer, ws apiwire.WorkspaceResponse, asJSON bool) error {
	if asJSON {
		return printJSON(out, ws)
	}

	fmt.Fprintf(out, "Workspace %s (%s)\n", ws.ID, ws.Name)
	fmt.Fprintf(out, "  repository:  %s\n", ws.Repository)
	fmt.Fprintf(out, "  state:       %s\n", ws.State)

	if ws.Storage != "" {
		fmt.Fprintf(out, "  storage:     %s\n", ws.Storage)
	}

	if ws.Request != "" {
		fmt.Fprintf(out, "  request:     %s, by %s at %s\n", ws.Request, ws.RequestedBy, ws.RequestedAt)
	}
	if ws.Recovery != "" {
		fmt.Fprintf(out, "  recovery:    %s\n", ws.Recovery)
	}
	if ws.TokenRefusal != "" {
		fmt.Fprintf(out, "  repository token: none: %s\n", ws.TokenRefusal)
	}
	if ws.SecretsRefusal != "" {
		fmt.Fprintf(out, "  secrets:     %s\n", ws.SecretsRefusal)
	}
	if ws.HomePersistRefusal != "" {
		fmt.Fprintf(out, "  persisted:   %s\n", ws.HomePersistRefusal)
	}
	if line := workspace.DescribeClone(ws.Repository, ws.Ref, workspace.CloneState(ws.Clone),
		ws.CloneRefusal); line != "" {
		fmt.Fprintf(out, "  checkout:    %s\n", line)
	}

	if ws.RemovalRefusal != "" {
		fmt.Fprintf(out, "  removal:     %s\n", ws.RemovalRefusal)
	}
	if ws.Conversation != "" {
		verb := "a new one"
		if ws.ConversationResumed {
			verb = "resumed from an earlier workspace"
		}

		kept := "not proved in your home, so it may be on this workspace's own disk, which its removal destroys"
		if ws.ConversationInHome {
			kept = "in your home; billet ws new --resume takes this id once this workspace is removed"
		}

		fmt.Fprintf(out, "  conversation: %s (recorded for its agent, %s; kept %s)\n", ws.Conversation, verb, kept)
	}
	if ws.Agent != nil {
		fmt.Fprintf(out, "  agent:       %s\n", describeAgent(*ws.Agent))
	}
	if ws.CheckoutBranch != "" {
		fmt.Fprintf(out, "  branch:      %q, as its guest last said\n", ws.CheckoutBranch)
	}
	if ws.HomeUnsettled != "" {
		fmt.Fprintf(out, "  home:        not written back at its last stop (%s), so it may lack its latest "+
			"writes; billet ws new --resume of its conversation needs --accept-unsettled\n", ws.HomeUnsettled)
	}
	if ws.ForkedFrom != "" {
		fmt.Fprintf(out, "  forked from: %s, on branch %s\n", ws.ForkedFrom, ws.Branch)
	}
	if ws.IdleWarnedAt != "" {
		fmt.Fprintf(out, "  idle warned: %s (a suspension is recommended; nothing is stopped)\n", ws.IdleWarnedAt)
	}

	printSharing(out, ws)

	fmt.Fprintf(out, "  golden:      %s\n", ws.Golden)
	fmt.Fprintf(out, "  created:     %s\n", ws.CreatedAt)

	return nil
}

func printJSON(out io.Writer, v any) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(out, string(body))

	return err
}

// oneID parses the flags and the one workspace a command names, which may come
// before or after them.
func oneID(fs *flag.FlagSet, args []string, usage string) (string, error) {
	id, err := cli.ParseWithName(fs, args)
	if err != nil {
		return "", err
	}

	if err := workspace.CheckID(id); err != nil {
		return "", fmt.Errorf("usage: %s: a workspace is named by its id, 32 lowercase hexadecimal digits "+
			"(`billet ws ls` lists them)", usage)
	}

	return id, nil
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}

	return s
}
