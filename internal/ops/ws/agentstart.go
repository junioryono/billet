package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
)

// `billet ws agent start` (#1462): its workspace's owner, or a collaborator, starts its coding
// agent again on its conversation, or with --restart ends a running one's session first. Its guest
// carries the start out after it accepts it, so the command follows the workspace's agent until
// its guest says what became of that start, bounded.

// How often the command reads the workspace while it follows a start, and how long by default:
// a start takes up to two minutes in its guest.
const (
	agentFollowEvery = 2 * time.Second
	agentFollowFor   = 3 * time.Minute
)

// startRequestRe is a start's identity as the control plane answers it.
var startRequestRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// agentCmd is `billet ws agent start`.
func agentCmd(ctx context.Context, env cli.Env, args []string) error {
	const usage = "billet ws agent start <workspace> [--restart]"

	if len(args) == 0 || args[0] != "start" {
		return errors.New("usage: " + usage)
	}

	fs := cli.NewFlagSet("billet ws agent start", env.Stdout)
	c := addCommon(fs)
	restart := fs.Bool("restart", false, "end the agent's session first, a hung agent's among them, and start it "+
		"again on the same conversation; what it left running in the background goes on")
	timeout := fs.Duration("timeout", agentFollowFor, "how long to follow the start before saying it is still "+
		"under way")

	id, err := oneID(fs, args[1:], usage)
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var started apiwire.StartAgentResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/workspaces/"+id+"/agent/start",
		apiwire.StartAgentRequest{Restart: *restart}, &started); err != nil {
		return err
	}

	// AN ANSWER FOR ANOTHER WORKSPACE, ANOTHER ASK, OR WITHOUT ITS START'S IDENTITY, is not this one's.
	if started.Workspace != id || started.Restart != *restart || !startRequestRe.MatchString(started.Request) {
		return fmt.Errorf("the control plane's answer to the start names %q (restart %t); whether it was asked "+
			"is not known", started.Workspace, started.Restart)
	}

	if !*c.asJSON {
		_, _ = fmt.Fprintf(env.Stdout, "%s's guest accepted the %s of its agent; following it.\n", id,
			map[bool]string{true: "restart", false: "start"}[*restart])
	}

	// A READ THAT FAILS IS ASKED AGAIN WITHIN THE BOUND, and nothing it saw before is said beside an
	// outcome it did not settle.
	outcome, agent, _ := apiwire.FollowStart(ctx, started.Request, func(ctx context.Context) (*apiwire.AgentState,
		error,
	) {
		ws, err := cl.get(ctx, id)

		return ws.Agent, err
	}, *timeout, agentFollowEvery)

	return startEnded(env.Stdout, id, started, outcome, agent, *c.asJSON)
}

// startEnded says what became of the start, as JSON or in words, and fails for anything but a
// start that stayed up.
func startEnded(out io.Writer, id string, started apiwire.StartAgentResponse, outcome string,
	agent *apiwire.AgentState, asJSON bool,
) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")

		if err := enc.Encode(struct {
			apiwire.StartAgentResponse
			Outcome string              `json:"outcome"`
			Agent   *apiwire.AgentState `json:"agent,omitempty"`
		}{started, outcome, agent}); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintln(out, startWords(outcome))

		if agent != nil {
			_, _ = fmt.Fprintln(out, "Its agent: "+describeAgent(*agent))
		}
	}

	switch outcome {
	case apiwire.AgentStartStarted:
		return nil
	case apiwire.AgentStartStarting:
		return fmt.Errorf("whether workspace %s's agent started was not said in time; `billet ws show %s` says "+
			"what becomes of it", id, id)
	case apiwire.AgentStartUnknown:
		return fmt.Errorf("whether workspace %s's agent started could not be told", id)
	default:
		return fmt.Errorf("workspace %s's agent was not started: %s", id, startWords(outcome))
	}
}

// startWords is what became of an owner's start, in words, as its guest reports it.
func startWords(outcome string) string {
	switch outcome {
	case apiwire.AgentStartStarted:
		return "Its agent started, and stayed up, as its guest reports it."
	case apiwire.AgentStartEnded:
		return "Its agent ended as it started, as its guest reports it (it may not be signed in)."
	case apiwire.AgentStartNotStarted:
		return "Nothing was started, as its guest reports it: a settle for its VM's stop held it back, the " +
			"agent was started another way meanwhile, or the session its restart ended would not end."
	case apiwire.AgentStartUnknown:
		return "Its guest could not tell whether its agent started."
	case apiwire.AgentStartStarting:
		return "Nothing was said of what became of the start in time; it may still be under way."
	default:
		return "Its guest says the start " + fmt.Sprintf("%q", outcome) + "."
	}
}
