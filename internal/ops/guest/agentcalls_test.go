package guest

import (
	"os"
	"strings"
	"testing"
)

// bodyOf is the body of the function whose declaration begins with decl in file, up to the
// first closing brace at the start of a line.
func bodyOf(t *testing.T, file, decl string) string {
	t.Helper()

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\n"+decl)
	if !found {
		t.Fatalf("%s has no %q", file, decl)
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	return body
}

// THE CHECKED PIECES ARE THE ONES THE COMMANDS USE: each is tested on its own, so its caller
// is held to calling it, in the order its rule needs, where a unit test cannot reach.
func TestTheAgentsCommandsUseTheirCheckedPieces(t *testing.T) {
	t.Parallel()

	// THE START REFUSES AN ATTEMPT INSIDE THE ACCOUNT'S DIRECTORY AND TAKES THE ONE LOCK,
	// both before any attempt begins.
	start := bodyOf(t, "agent.go", "func agentStart(")

	inside, lock := strings.Index(start, "within(c.attempt, c.state)"), strings.Index(start,
		"lockAgentStart(ctx, c.attempt)")
	attempts := strings.Index(start, "startAndWatch(")

	if inside < 0 || lock < 0 || attempts < 0 || inside > lock || lock > attempts ||
		!strings.Contains(start[lock:attempts], "defer unlock()") {
		t.Errorf("agentStart does not refuse an attempt inside --state, then hold the start lock until it "+
			"returns, before its attempts (within %d, lock %d, attempts %d)", inside, lock, attempts)
	}

	// THE END A FALLBACK IS CHOSEN ON IS ONE ITS COMMAND HAD TIME TO RECORD (#1391): the start waits
	// for it rather than reading once as its pane closes.
	if !strings.Contains(start, "return awaitAgentExit(ctx, c.state, attempt, agentEndWait)") {
		t.Errorf("agentStart reads an attempt's end without waiting for it to be recorded:\n%s", start)
	}

	// TMUX IS RUN IN THE START'S ENVIRONMENT ALONE: the attempt rides the agent's command.
	session := bodyOf(t, "agent.go", "func startAgentSession(")
	if !strings.Contains(session, "cmd.Env = environment\n") || strings.Contains(session, "envAgentAttempt") {
		t.Errorf("startAgentSession gives tmux more than the start's environment:\n%s", session)
	}

	// THE SERVICE JUDGES WITH THE KERNEL'S AND THE FILESYSTEM'S OWN ANSWERS, never a test's.
	serve := bodyOf(t, "agent.go", "func agentServe(")
	if !strings.Contains(serve, "agentServeConfig{isCgroup2: isCgroup2, readEvents: readCgroupEvents, "+
		"rootOnly: rootOnly}") {
		t.Errorf("agentServe does not judge with isCgroup2, readCgroupEvents and rootOnly:\n%s", serve)
	}

	// THE SUPERVISOR JUDGES WITH THE SAME, and asks systemd itself (#1391).
	supervise := bodyOf(t, "agentsupervise.go", "func agentSupervise(")
	if !strings.Contains(supervise, "agentServeConfig{isCgroup2: isCgroup2, readEvents: readCgroupEvents, "+
		"rootOnly: rootOnly}") || !strings.Contains(supervise, "s.unitState, s.reload = unit.state, unit.reload") ||
		!strings.Contains(supervise, "s.run(ctx)") {
		t.Errorf("agentSupervise does not judge with the kernel's, the filesystem's and systemd's answers:\n%s",
			supervise)
	}

	// THE EXEC THE PANE RUNS IS THE ONE THAT RECORDS HOW ITS AGENT ENDED, on this process's own
	// streams, so the agent keeps its terminal.
	dispatch := bodyOf(t, "agent.go", "func agent(")
	if !strings.Contains(dispatch, "agentExec(ctx, env, args[1:], runAgent(env), rootOnly)") ||
		!strings.Contains(dispatch, "agentSupervise(ctx, env, args[1:])") {
		t.Errorf("billet guest agent does not run its exec as the wrapper, or has no supervise:\n%s", dispatch)
	}
}
