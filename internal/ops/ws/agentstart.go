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
// a start takes up to two minutes in its guest, and a start its guest still records as under way a
// minute past that is answered could-not-tell, which the default follows long enough to read.
const (
	agentFollowEvery = 2 * time.Second
	agentFollowFor   = 3*time.Minute + 30*time.Second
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

	// THE ANSWER'S RESTART IS READ AS SAID OR NOT, so one that says nothing is never taken for false.
	var answer struct {
		apiwire.StartAgentResponse

		Said *bool `json:"restart"`
	}

	if err := cl.do(ctx, http.MethodPost, "/api/v1/workspaces/"+id+"/agent/start",
		apiwire.StartAgentRequest{Restart: *restart}, &answer); err != nil {
		return err
	}

	started := answer.StartAgentResponse

	// AN ANSWER FOR ANOTHER WORKSPACE, ANOTHER ASK, OR WITHOUT ITS START'S IDENTITY, is not this one's.
	if started.Workspace != id || answer.Said == nil || *answer.Said != *restart ||
		!startRequestRe.MatchString(started.Request) {
		return fmt.Errorf("the control plane's answer to the start names %q, not this ask; whether it was asked "+
			"is not known", started.Workspace)
	}

	started.Restart = *answer.Said

	if !*c.asJSON {
		_, _ = fmt.Fprintf(env.Stdout, "%s's guest accepted the %s of its agent; following it.\n", id,
			map[bool]string{true: "restart", false: "start"}[*restart])
	}

	// A READ THAT FAILS IS ASKED AGAIN WITHIN THE BOUND, and nothing it saw before is said beside an
	// outcome it did not settle; ONE REFUSED AS NOT SIGNED IN, OR AS NO LONGER THE PERSON'S, ends the
	// follow and is answered as the edge said it.
	var stopped error

	outcome, agent, err := apiwire.FollowStart(ctx, started.Request, func(ctx context.Context) (*apiwire.AgentState,
		error,
	) {
		ws, err := cl.get(ctx, id)

		// A PROXY IN FRONT OF THE EDGE REFUSING IT IS ONE TOO, in its own words.
		if refused, ok := errors.AsType[*apiError](err); ok && (refused.status == http.StatusUnauthorized ||
			refused.status == http.StatusForbidden || refused.status == http.StatusNotFound) ||
			errors.Is(err, errBehindAccess) {
			stopped = err

			return nil, apiwire.ErrStopFollowing
		}

		return ws.Agent, err
	}, *timeout, agentFollowEvery)

	switch {
	case stopped != nil:
		return fmt.Errorf("%s's guest accepted the start of its agent, and it can no longer be followed: %w", id,
			stopped)
	case err != nil:
		return err
	}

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
		return "This start began no agent, as its guest reports it: a settle for its VM's stop held it back, the " +
			"unit was stopped or started another way meanwhile, or the session its restart ended would not end."
	case apiwire.AgentStartUnknown:
		return "Whether this start started its agent could not be told: its guest could not tell, or another " +
			"start of its agent was asked since and this one can no longer be read."
	case apiwire.AgentStartStarting:
		return "Nothing was said of what became of the start in time; it may still be under way."
	default:
		return "Its guest says the start " + fmt.Sprintf("%q", outcome) + "."
	}
}
