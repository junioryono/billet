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
	start := agentStartBody(t)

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

// AN OWNER'S START USES ITS CHECKED PIECES (#1462), where a unit test cannot reach the call: the
// unit's start takes up an owner's ticket only under the start's lock and before the settle's
// marker is read; an owner's restart ends the session before it asks whether one runs; the checkout
// service is given the guest's own starter, which judges with the kernel's, the filesystem's and
// systemd's answers; and the exec kills a hung agent past its time.
func TestAnOwnersStartUsesItsCheckedPieces(t *testing.T) {
	t.Parallel()

	start := agentStartBody(t)

	lock, owners, marker := strings.Index(start, "lockAgentStart(ctx, c.attempt)"),
		strings.Index(start, "ownersStart(c, ownerTicket, ownerStartRecord, startRoots)"), strings.Index(start, "guestcheckout.HoldStart(")
	if lock < 0 || owners < 0 || marker < 0 || lock > owners || owners > marker {
		t.Errorf("agentStart does not take up an owner's ticket under its lock and before the settle's marker "+
			"(lock %d, owner's %d, marker %d)", lock, owners, marker)
	}

	admitted := bodyOf(t, "agent.go", "func startAdmitted(")

	ends, running := strings.Index(admitted, "endSession(ctx, c, account, environment, ticket.Attempt)"),
		strings.Index(admitted, "running, err := agentRunning(ctx, c, account, environment)")
	if ends < 0 || running < 0 || ends > running || !strings.Contains(admitted, "if ticket.Owner && ticket.Stop {") {
		t.Errorf("startAdmitted does not end an owner's restart's session before it asks whether one runs:\n%s",
			admitted)
	}

	// A RESTART'S SESSION IS ENDED AS THE ACCOUNT, AND NOTHING STARTS UNTIL ITS AGENT'S END IS
	// RECORDED: two agents are never on one conversation; and a session with no attempt recorded is
	// judged before anything is ended. A behavioural test needs root, to run tmux as another account.
	session := bodyOf(t, "agentowner.go", "func endSession(")

	kill, await := strings.Index(session, `"kill-session", "-t", "="+agentSession`), strings.Index(session,
		"awaitAgentExit(ctx, c.state, attempt, agentStopWait); err != nil {")
	if kill < 0 || await < 0 || kill > await || !strings.Contains(session, "account.credential()") ||
		!strings.Contains(session, "return fmt.Errorf(\"the agent its owner restarts was not proved ended") ||
		strings.Contains(session, "kill-server") || !strings.Contains(session, "agentRunning(") ||
		strings.Index(session, "agentRunning(") > kill {
		t.Errorf("endSession does not end the agent's own session as the account and then wait for its agent's "+
			"end:\n%s", session)
	}

	// AN OWNER'S HELD START WRITES NO ANSWER BESIDE THE TICKET, which is another asker's to read, AND
	// FAILS, never leaving its unit active on an agent that ended.
	if !strings.Contains(start, "if !ticket.Owner {\n\t\t\tif err := writeRootRecord(heldPath(*restart), ticket)") {
		t.Error("agentStart answers an owner's held start beside the ticket, in another asker's place")
	}

	if !strings.Contains(start, `case held && (*restart != "" || ticket.Owner):`) {
		t.Error("agentStart answers an owner's held start done")
	}

	// AN OWNER'S TICKET ON A RELOAD IS ITS START'S ONLY WHILE THAT START IS UNDER WAY.
	if !strings.Contains(start, "if ticket.Owner {\n\t\t\tif err := ownerTicketHolds(ownerStartRecord, ticket, "+
		"startRoots, time.Now()); err != nil {") {
		t.Error("agentStart's reload takes up an owner's ticket whatever its start's record says")
	}

	// THE UNIT'S START READS THE TICKET AND THE RECORD WHERE AN OWNER'S START WRITES THEM.
	if ownerTicket != newAgentSettle("systemctl", "unit").ticket || ownerStartRecord != newAgentOwner("systemctl",
		"unit", nil).record {
		t.Errorf("the unit's start reads %s and %s, not where an owner's start writes them", ownerTicket,
			ownerStartRecord)
	}

	// THE IMAGE REMOVES A FORK'S SNAPSHOT OF WHAT BEGAN ITS ATTEMPTS, AND OF ITS OWNER'S LAST START, WHERE
	// THE GUEST WRITES THEM.
	image, err := os.ReadFile("../../../scripts/build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"agent_lineage=${BILLET_AGENT_LINEAGE_FILE:-" + defaultAgentLineage + "}",
		"agent_owner_start=${BILLET_AGENT_OWNER_START_FILE:-" + defaultAgentOwnerStart + "}",
		"agent_finished=${BILLET_AGENT_FINISHED_FILE:-" + defaultAgentFinished + "}",
		// REMOVED WITH THE ATTEMPT, one rm whose failure starts no agent.
		`! rm -f -- "$agent_supervision" "$agent_restart" "$agent_lineage" \` +
			"\n\t\t\t\"$agent_owner_start\" \"$agent_finished\" || ! clear_agent_records; then"} {
		if !strings.Contains(string(image), want) {
			t.Errorf("the image's workspace start does not remove %s", want)
		}
	}

	// A SCHEDULED RUN'S TASK IS ITS REQUEST'S PROMPT, AND ITS FILE IS LEFT AT EVERY START OF IT (#1464),
	// for a fallback that begins it after all; and the start reads whether its finish is latched
	// under its lock, before it judges any restart.
	// The request is taken through takeRequest (TestAStartRecordsTheTrustBeforeItsFirstAttempt).
	if read := bodyOf(t, "agent.go", "func takeRequest("); !strings.Contains(read,
		"c.prompt, c.permissionMode, c.task = req.Prompt, req.PermissionMode, req.Prompt") {
		t.Errorf("takeRequest does not give the start its scheduled run's task:\n%s", read)
	}

	if !strings.Contains(start, "if c.task != \"\" {\n\t\tif _, err := (durablefile.Installer{}).Install(") ||
		!strings.Contains(start, "_, err := io.WriteString(w, c.task)") {
		t.Error("agentStart does not leave a scheduled run's prompt at every start of it")
	}

	lock, latched, restarted := strings.Index(start, "lockAgentStart(ctx, c.attempt)"), strings.Index(start,
		"c.finishedRun = c.task != \"\" && runFinished(c.finished, startRoots)"), strings.Index(start,
		"if c, ticket, err = restartOf(c, *restart, startRoots)")
	if lock < 0 || latched < 0 || restarted < 0 || lock > latched || latched > restarted ||
		!strings.Contains(start, `fs.StringVar(&c.finished, "finished", defaultAgentFinished,`) {
		t.Errorf("agentStart does not read the latched finish under its lock before any restart (lock %d, latch %d, "+
			"restart %d)", lock, latched, restarted)
	}

	// THE CHECKOUT SERVICE ENDS ONLY ONCE EVERY START IT ADMITTED HAS ENDED.
	serveBody := bodyOf(t, "../../guestcheckout/serve_linux.go", "func Serve(")
	if waits, joins := strings.Index(serveBody, "defer srv.WaitStarts()"), strings.Index(serveBody,
		"defer wg.Wait()"); waits < 0 || joins < 0 || waits > joins {
		t.Errorf("Serve does not wait for its admitted starts after its connections:\n%s", serveBody)
	}

	// AN OWNER'S TICKET IS GIVEN THE RESTART'S WAIT IN ITS BOUND.
	if !strings.Contains(start, "if early.Owner {\n\t\tbound += agentStopWait") {
		t.Error("agentStart does not give an owner's ticket the restart's wait in its bound")
	}

	// WHAT BEGAN AN ATTEMPT IS NAMED BEFORE THE ATTEMPT IS RECORDED.
	begin := bodyOf(t, "agent.go", "func beginAttemptAs(")
	if named, recorded := strings.Index(begin, "writeRootRecord(c.lineage, agentLineage{"),
		strings.Index(begin, "(durablefile.Installer{}).Install(filepath.Dir(c.attempt)"); named < 0 || recorded < 0 ||
		named > recorded {
		t.Errorf("beginAttempt does not name what began an attempt before it records the attempt:\n%s", begin)
	}

	// THE OWNER'S START IS READ BEFORE THE SESSION IT IS ANSWERED BESIDE.
	answer := bodyOf(t, "agent.go", "func agentAnswer(")
	if read, session := strings.Index(answer, "ownerStartOf(c.ownerStart"), strings.Index(answer,
		"c.answerOnce()"); read < 0 || session < 0 || read > session {
		t.Errorf("agentAnswer does not read the owner's start before the session:\n%s", answer)
	}

	// THE START AND THE SUPERVISOR NAME AND READ WHAT BEGAN AN ATTEMPT WHERE THE STARTER LOOKS.
	for file, decl := range map[string]string{"agent.go": "func agentStart(", "agentsupervise.go": "func agentSupervise("} {
		if body := bodyOf(t, file, decl); !strings.Contains(body, `"lineage", defaultAgentLineage,`) {
			t.Errorf("%s does not name what began an attempt at defaultAgentLineage:\n%s", decl, body)
		}
	}

	serve := bodyOf(t, "checkout.go", "func checkoutServe(")
	if !strings.Contains(serve, "starter := newAgentOwner(*systemctl, *agentUnit, env.Stderr)") ||
		!strings.Contains(serve, "Starter: starter,") {
		t.Errorf("checkoutServe does not give its service the guest's starter:\n%s", serve)
	}

	owner := bodyOf(t, "agentowner.go", "func newAgentOwner(")
	for _, piece := range []string{"settle: newAgentSettle(systemctl, unit)", "isCgroup2: isCgroup2",
		"readEvents: readCgroupEvents", "rootOnly: rootOnly}", "startUnit: u.start", "unitJob: u.job", "now: time.Now",
		"cgroup: filepath.Join(filepath.Dir(defaultAgentCgroup), service)", `service += ".service"`,
		"request: defaultAgentRequest",
		"marker: guestcheckout.SettledMarker", "record: defaultAgentOwnerStart", "lineage: defaultAgentLineage"} {
		if !strings.Contains(owner, piece) {
			t.Errorf("newAgentOwner does not judge with %q:\n%s", piece, owner)
		}
	}

	if run := bodyOf(t, "agentexec.go", "func runAgent("); !strings.Contains(run, "stop, stopGrace, killGrace)") {
		t.Errorf("the exec does not kill a hung agent past its time:\n%s", run)
	}

	// THE STATE SERVICE ANSWERS THE OWNER'S START FROM ITS OWN RECORD.
	if serve := bodyOf(t, "agent.go", "func agentServe("); !strings.Contains(serve,
		`fs.StringVar(&c.ownerStart, "owner-start", defaultAgentOwnerStart,`) {
		t.Errorf("agentServe does not read the owner's start where it is recorded:\n%s", serve)
	}
}
