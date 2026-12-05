package guest

import (
	"errors"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestagentstate"
)

const conversation = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

// served is a service's config over fresh directories, judging every directory cgroup2 and
// every file root's, as a guest's kernel and root would.
func served(t *testing.T) agentServeConfig {
	t.Helper()

	dir := t.TempDir()

	// THE AGENT'S STATE DIRECTORY, which its start makes before any attempt.
	if err := os.Mkdir(filepath.Join(dir, "agent"), 0o700); err != nil {
		t.Fatal(err)
	}

	c := agentServeConfig{state: filepath.Join(dir, "agent"), cgroup: filepath.Join(dir, "unit.service"),
		attempt: filepath.Join(dir, "agent-attempt"), supervision: filepath.Join(dir, "agent-supervision"),
		rootOnly: func(iofs.FileInfo) bool { return true }}

	// CGROUP2 FOR THE UNIT'S SLICE ALONE, which only an absent unit's judgement asks: a check
	// asked of any other path is one the service should not ask.
	c.isCgroup2 = func(p string) (bool, error) {
		if p == filepath.Dir(c.cgroup) {
			return true, nil
		}

		return false, errors.New("isCgroup2 asked of " + p)
	}

	// THE UNIT'S EVENTS AS THE KERNEL'S cgroup2 WOULD GIVE THEM: absent when the file is.
	c.readEvents = func(unit string, limit int) ([]byte, error) {
		if unit != c.cgroup {
			return nil, errors.New("readEvents asked of " + unit)
		}

		raw, err := os.ReadFile(filepath.Join(unit, "cgroup.events"))
		if errors.Is(err, os.ErrNotExist) {
			return nil, iofs.ErrNotExist
		}

		if len(raw) > limit+1 {
			raw = raw[:limit+1]
		}

		return raw, err
	}

	return c
}

// started is an attempt begun for c on conversation: its identity, recorded where c's
// service reads it.
func started(t *testing.T, c agentServeConfig) agentAttempt {
	t.Helper()

	a, err := beginAttempt(t.Context(), agentStartConfig{state: c.state, attempt: c.attempt, conversation: conversation},
		io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// withEvents gives c's unit a cgroup whose events say events.
func withEvents(t *testing.T, c agentServeConfig, events string) {
	t.Helper()

	if err := os.MkdirAll(c.cgroup, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(c.cgroup, "cgroup.events"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
}

// hook is the input a Claude Code hook of session gives `billet guest agent report`.
func hook(event, session string) *strings.Reader {
	return strings.NewReader(`{"hook_event_name":"` + event + `","message":"m","session_id":"` + session + `"}`)
}

// THE SERVICE ANSWERS WHAT THE STARTED ATTEMPT'S HOOKS RECORDED, in its state, event and
// time, beside the session its unit's cgroup proves.
func TestTheAgentsStateServiceReadsWhatItsHooksWrite(t *testing.T) {
	t.Parallel()

	c := served(t)
	withEvents(t, c, "populated 1\nfrozen 0\n")

	a := started(t, c)
	at := time.Date(2026, 12, 2, 9, 30, 15, 250, time.UTC)

	if err := writeAgentState(c.state, "finished", a, hook("Stop", conversation), at); err != nil {
		t.Fatal(err)
	}

	got := agentAnswer(c)(t.Context())

	want := guestagentstate.Answer{Session: guestagentstate.SessionUp, State: guestagentstate.StateFinished,
		Event: guestagentstate.EventStop, At: "2026-12-02T09:30:15Z"}
	if got != want {
		t.Errorf("the service answered %+v, want %+v", got, want)
	}

	if err := got.Check(); err != nil {
		t.Errorf("the service's answer is one Check refuses: %v", err)
	}

	// NO ATTEMPT RECORDED, AND NO UNIT: none, and down.
	empty := served(t)
	if got := agentAnswer(empty)(t.Context()); got != (guestagentstate.Answer{Session: guestagentstate.SessionDown,
		State: guestagentstate.StateNone}) {
		t.Errorf("no attempt and no unit answered %+v, want down and none", got)
	}
}

// A RECORD OF ANOTHER ATTEMPT IS NONE, a late hook of an earlier attempt's included: the
// service answers only the attempt that runs now. An attempt it cannot read, or one not
// root's alone, is unknown.
func TestOnlyTheAttemptThatRunsNowIsAnswered(t *testing.T) {
	t.Parallel()

	c := served(t)
	first := started(t, c)
	second := started(t, c)

	// THE FIRST ATTEMPT'S HOOK, LATE, after the second began.
	if err := writeAgentState(c.state, "finished", first, hook("Stop", conversation), time.Now()); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(c)(t.Context()); got.State != guestagentstate.StateNone {
		t.Errorf("an earlier attempt's late record is answered %+v, want none", got)
	}

	if err := writeAgentState(c.state, "working", second, hook("UserPromptSubmit", conversation),
		time.Now()); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(c)(t.Context()); got.State != guestagentstate.StateWorking {
		t.Errorf("the attempt that runs now is answered %+v, want working", got)
	}

	notRoots := c
	notRoots.rootOnly = func(iofs.FileInfo) bool { return false }

	if got := agentAnswer(notRoots)(t.Context()); got.State != guestagentstate.StateUnknown {
		t.Errorf("an attempt not root's alone is answered %+v, want unknown", got)
	}

	if err := os.WriteFile(c.attempt, []byte("not one\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(c)(t.Context()); got.State != guestagentstate.StateUnknown {
		t.Errorf("an attempt that is not one is answered %+v, want unknown", got)
	}
}

// A HOOK RECORDS ONLY UNDER A STARTED ATTEMPT AND FOR ITS CONVERSATION'S SESSION: one with
// no attempt in its environment (a Claude Code its start did not begin, the owner's in the
// terminal among them), one of another session, or one naming none records nothing, and
// what was recorded before stays as it was. A hook whose session cannot be told (an attempt
// naming no conversation, or an input naming no session) takes the record to unknown.
func TestAHookRecordsOnlyUnderAStartedAttempt(t *testing.T) {
	t.Parallel()

	other := "11111111-2222-4333-8444-555555555555"
	id := strings.Repeat("ab", 16)

	const (
		recorded = iota
		kept
		unknown
	)

	for name, c := range map[string]struct {
		env     map[string]string
		session string
		want    int
	}{
		"the agent's own": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation},
			conversation, recorded},
		"another session of its attempt": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation},
			other, kept},
		"one naming no session": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation}, "",
			unknown},
		"no attempt (the terminal's)": {map[string]string{envAgentConversation: conversation}, conversation, kept},
		"no environment at all":       {nil, conversation, kept},
		"an attempt that is not one": {map[string]string{envAgentAttempt: "x", envAgentConversation: conversation},
			conversation, kept},
		"an attempt naming no conversation": {map[string]string{envAgentAttempt: id}, conversation, unknown},
	} {
		dir := t.TempDir()

		// WHAT WAS RECORDED BEFORE, which a hook that records nothing leaves as it was.
		before := agentAttempt{id: id, conversation: conversation}
		if err := writeAgentState(dir, "working", before, hook("UserPromptSubmit", conversation),
			time.Now()); err != nil {
			t.Fatal(err)
		}

		env, _, stderr := testEnv()
		env.Getenv = func(k string) string { return c.env[k] }
		env.Stdin = hook("Stop", c.session)

		if err := agentReport(env, []string{"finished", "--state", dir}); err != nil {
			t.Errorf("%s: the report failed the hook: %v", name, err)
		}

		rec := guestagentstate.ReadRecord(filepath.Join(dir, recordName(id)))

		switch {
		case c.want == recorded && rec.State != guestagentstate.StateFinished:
			t.Errorf("%s: not recorded (%s; %s)", name, rec.State, stderr)
		case c.want == kept && (rec.State != guestagentstate.StateWorking || rec.Attempt != id):
			t.Errorf("%s: recorded over what was there (%+v)", name, rec)
		case c.want == kept && stderr.Len() == 0:
			t.Errorf("%s: said nothing of recording nothing", name)
		case c.want == unknown && rec.State != guestagentstate.StateUnknown:
			t.Errorf("%s: a hook whose session cannot be told left %+v, want unknown", name, rec)
		}
	}
}

// AN ATTEMPT BEGINS FROM NO RECORD AND AN IDENTITY OF ITS OWN, recorded where the service
// reads it; the record's name is removed and never followed, and one that cannot be removed
// begins no attempt.
func TestAnAttemptBeginsFromNoRecordAndAnIdentityOfItsOwn(t *testing.T) {
	t.Parallel()

	c := served(t)

	if err := os.MkdirAll(c.state, 0o700); err != nil {
		t.Fatal(err)
	}

	kept := filepath.Join(t.TempDir(), "kept.json")
	if err := os.WriteFile(kept, []byte(`{"state":"finished"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(kept, filepath.Join(c.state, agentRecord)); err != nil {
		t.Fatal(err)
	}

	// AN EARLIER ATTEMPT'S RECORD AND HOW ITS AGENT ENDED (#1391), AND FILES OF THE ACCOUNT'S
	// THAT ARE NO RECORD, which stay.
	earlier := filepath.Join(c.state, recordName(strings.Repeat("ef", 16)))
	ended := filepath.Join(c.state, exitName(strings.Repeat("ef", 16)))
	strays := []string{filepath.Join(c.state, "state.backup.json"), filepath.Join(c.state, "tmux.sock"),
		filepath.Join(c.state, "exit.backup.json")}

	for _, f := range append([]string{earlier, ended}, strays...) {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	first := started(t, c)

	for _, f := range []string{filepath.Join(c.state, agentRecord), earlier, ended} {
		if _, err := os.Lstat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the earlier record %s is still there: %v", filepath.Base(f), err)
		}
	}

	for _, f := range strays {
		if _, err := os.Lstat(f); err != nil {
			t.Errorf("%s, which is no record, was removed: %v", filepath.Base(f), err)
		}
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("what a link in the record's place named was touched: %v", err)
	}

	recorded, err := readAttempt(c.attempt, c.rootOnly)
	if err != nil || recorded != first.id || !attemptRe.MatchString(first.id) {
		t.Errorf("the attempt recorded is %q (%v), want %q", recorded, err, first.id)
	}

	if second := started(t, c); second.id == first.id {
		t.Error("two attempts drew one identity")
	}

	// ITS IDENTITY ON THE AGENT'S OWN COMMAND, by env, never in its tmux session.
	if got := first.command([]string{"/usr/local/bin/claude", "--remote-control", "w"}); !slices.Equal(got,
		[]string{"/usr/bin/env", envAgentAttempt + "=" + first.id, envAgentConversation + "=" + conversation,
			"/usr/local/bin/claude", "--remote-control", "w"}) {
		t.Errorf("the attempt's command is %q", got)
	}

	// AN IDENTITY THAT CANNOT BE INSTALLED CLEARS NOTHING: the records are cleared only once
	// the identity is the new one, so an earlier attempt's record survives as it was.
	unborn := served(t)
	prior := filepath.Join(unborn.state, recordName(strings.Repeat("cd", 16)))

	if err := os.WriteFile(prior, []byte(`{"state":"working"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := beginAttempt(t.Context(), agentStartConfig{state: unborn.state,
		attempt: filepath.Join(t.TempDir(), "missing", "agent-attempt")}, io.Discard); err == nil {
		t.Error("an attempt whose identity could not be installed began")
	}

	if raw, err := os.ReadFile(prior); err != nil || string(raw) != `{"state":"working"}` {
		t.Errorf("an attempt that never began cleared an earlier record: %q, %v", raw, err)
	}

	stuck := served(t)
	if err := os.MkdirAll(filepath.Join(stuck.state, agentRecord, "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	// RECORDS BESIDE THE STUCK ONE, which its failure must not keep.
	beside := []string{filepath.Join(stuck.state, recordName(strings.Repeat("01", 16))),
		filepath.Join(stuck.state, recordName(strings.Repeat("23", 16)))}
	for _, f := range beside {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A RECORD THAT CANNOT BE REMOVED KEEPS NO AGENT FROM STARTING: the attempt begins, its
	// identity the new one, and the leftover is said.
	var warned strings.Builder

	again, err := beginAttempt(t.Context(), agentStartConfig{state: stuck.state, attempt: stuck.attempt}, &warned)
	if err != nil {
		t.Fatalf("an attempt beside a record that could not be removed did not begin: %v", err)
	}

	if recorded, err := readAttempt(stuck.attempt, stuck.rootOnly); err != nil || recorded != again.id {
		t.Errorf("the attempt recorded beside a stuck record is %q (%v), want %q", recorded, err, again.id)
	}

	if !strings.Contains(warned.String(), "were not all removed") {
		t.Errorf("a record that could not be removed was not said: %q", warned.String())
	}

	for _, f := range beside {
		if _, err := os.Lstat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a record beside a stuck one was kept: %s (%v)", filepath.Base(f), err)
		}
	}
}

// EVERY ATTEMPT OF A START BEGINS ITS OWN ATTEMPT FIRST: the resume startAndWatch makes of a
// begin that ended goes through the same start function, which begins the attempt before
// the session and hands it to it.
func TestEveryAttemptOfAStartBeginsItsOwnAttemptFirst(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("agent.go")
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\nfunc startAdmitted(")
	if !found {
		t.Fatal("agent.go has no startAdmitted")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	_, attempt, found := strings.Cut(body, "startAndWatch(c, func(c agentStartConfig) (agentStartConfig, string, error) {")
	if !found {
		t.Fatal("agentStart passes startAndWatch no start function")
	}

	attempt, _, _ = strings.Cut(attempt, "}, func(c agentStartConfig) (bool, error) {")

	// THE SESSION STARTS WHAT THE BEGIN DECIDED (#1464), its continuation and prompt judged again.
	begun, started := strings.Index(attempt, "c, attempt, err := beginAttemptAs(ctx, c, env.Stderr)"),
		strings.Index(attempt, "startAgentSession(ctx, c, account, environment, attempt)")
	// THE ATTEMPT ITS SESSION RAN UNDER IS THE ONE WHOSE END IS READ (#1391).
	if !strings.Contains(attempt, "return c, attempt.id, startAgentSession(") {
		t.Errorf("the start function does not answer the attempt it began:\n%s", attempt)
	}

	if begun < 0 || started < 0 || begun > started {
		t.Errorf("the start function begins the attempt at %d, want before the session's start (%d)", begun, started)
	}

	if strings.Count(body, "beginAttemptAs(") != 1 || strings.Contains(body, "beginAttempt(") ||
		strings.Contains(body, "clearRecords(") {
		t.Error("agentStart begins an attempt or clears the record outside the start function, which its retry " +
			"would skip")
	}
}

// A SESSION IS UP OR DOWN ONLY AS THE KERNEL SAYS: its unit's cgroup populated or not, or no
// such cgroup beneath a slice the kernel says is cgroup2; a cgroup whose events cannot be
// read or say anything else, or a unit absent beneath anything else, is unknown, never down.
func TestAnAgentsSessionIsWhatItsUnitsCgroupSays(t *testing.T) {
	t.Parallel()

	const (
		hasEvents = iota
		absent
		absentNotCgroup2
		absentUnjudged
		noEvents
		eventsNotCgroup2
	)

	for name, c := range map[string]struct {
		kind   int
		events string
		want   guestagentstate.Session
	}{
		"populated":                         {hasEvents, "populated 1\nfrozen 0\n", guestagentstate.SessionUp},
		"emptied":                           {hasEvents, "populated 0\nfrozen 0\n", guestagentstate.SessionDown},
		"absent beneath a cgroup2 slice":    {absent, "", guestagentstate.SessionDown},
		"absent beneath another filesystem": {absentNotCgroup2, "", guestagentstate.SessionUnknown},
		"absent where the kernel cannot say": {absentUnjudged, "",
			guestagentstate.SessionUnknown},
		"a cgroup without its events":  {noEvents, "", guestagentstate.SessionUnknown},
		"events on another filesystem": {eventsNotCgroup2, "", guestagentstate.SessionUnknown},
		"no populated line":            {hasEvents, "frozen 0\n", guestagentstate.SessionUnknown},
		"populated twice":              {hasEvents, "populated 0\npopulated 1\n", guestagentstate.SessionUnknown},
		"a malformed second populated": {hasEvents, "populated 1\npopulated\n", guestagentstate.SessionUnknown},
		"a value outside 0 and 1":      {hasEvents, "populated yes\n", guestagentstate.SessionUnknown},
		"past its bound": {hasEvents, "populated 1\n" + strings.Repeat("x", maxCgroupEvents),
			guestagentstate.SessionUnknown},
	} {
		s := served(t)

		switch c.kind {
		case hasEvents:
			withEvents(t, s, c.events)
		case absentNotCgroup2:
			s.isCgroup2 = func(string) (bool, error) { return false, nil }
		case absentUnjudged:
			// AN ERROR BESIDE A YES, so only the error can make it unknown.
			s.isCgroup2 = func(string) (bool, error) { return true, errors.New("statfs failed") }
		case noEvents:
			if err := os.MkdirAll(s.cgroup, 0o755); err != nil {
				t.Fatal(err)
			}
		case eventsNotCgroup2:
			// EVENTS THE KERNEL SAYS ARE NOT ON cgroup2, whatever they say.
			withEvents(t, s, "populated 0\n")
			s.readEvents = func(string, int) ([]byte, error) { return nil, errors.New("not on cgroup2") }
		}

		if got := agentSessionOf(s); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// THE REPORT'S ENVIRONMENT IS ITS PROCESS'S: an Env with no Getenv is no attempt, never a
// failure of the hook.
func TestAReportWithNoEnvironmentRecordsNothingAndNeverFails(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	env := cli.Env{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Stdin: hook("Stop", conversation)}

	if err := agentReport(env, []string{"finished", "--state", dir}); err != nil {
		t.Errorf("the report failed the hook: %v", err)
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("a report with no attempt recorded %v (%v)", entries, err)
	}
}

// THE AGENT'S SESSION CARRIES NO IDENTITY: tmux is given none (-e would set it for every
// pane the session opens later), and the agent's own command sets it by env.
func TestTheAgentsIdentityIsItsCommandsAlone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")

	// TMUX'S STAND-IN, which records the environment it was run in and its arguments.
	tmux := filepath.Join(dir, "tmux")
	if err := forkSafeWriteFile(tmux, []byte("#!/bin/sh\n{ env; echo ARGS; for a in \"$@\"; do echo \"$a\"; done; } >\""+
		seen+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	c := agentStartConfig{checkout: dir, name: "w", conversation: conversation, claude: "/usr/local/bin/claude",
		tmux: tmux, state: dir, billet: "/usr/libexec/billet/billet"}
	attempt := agentAttempt{id: strings.Repeat("cd", 16), conversation: conversation}

	// THE SESSION AS THE START RUNS IT, through the real prelude, in the environment the
	// start gives tmux, and without the account's credential, which a test cannot take.
	environment, err := agentEnvironment(agentStartConfig{}, agentUser{name: "runner", home: dir})
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", sessionArgs(c, agentUser{home: dir}, attempt)...)
	cmd.Env = environment

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the session's command failed: %v\n%s", err, out)
	}

	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}

	env, args, _ := strings.Cut(string(raw), "ARGS\n")

	if strings.Contains(env, envAgentAttempt) || strings.Contains(env, envAgentConversation) {
		t.Errorf("tmux was run with the attempt in its environment, which every later pane inherits:\n%s", env)
	}

	got := strings.Split(strings.TrimSuffix(args, "\n"), "\n")

	i := slices.Index(got, "--")
	if i < 0 || slices.Contains(got[:i], "-e") {
		t.Fatalf("tmux was given an environment of its own, or no command: %q", got)
	}

	// THE IDENTITY ON THE EXEC THAT RUNS THE AGENT, which records how it ended under it (#1391)
	// and hands its environment on to the agent.
	want := []string{"/usr/bin/env", envAgentAttempt + "=" + attempt.id, envAgentConversation + "=" + conversation,
		"/usr/libexec/billet/billet", "guest", "agent", "exec", "--state", dir, "--",
		"/usr/local/bin/claude", "--remote-control", "w", "--session-id", conversation}
	if !slices.Equal(got[i+1:], want) {
		t.Errorf("the agent's command is %q, want %q", got[i+1:], want)
	}
}

// A LATE HOOK OF AN EARLIER ATTEMPT NEVER TAKES THE CURRENT ONE'S RECORD: each attempt keeps
// its own, so the current attempt's finished survives a hook of the one before it written
// after.
func TestALateHookNeverTakesTheCurrentAttemptsRecord(t *testing.T) {
	t.Parallel()

	c := served(t)
	first := started(t, c)
	second := started(t, c)

	if err := writeAgentState(c.state, "finished", second, hook("Stop", conversation), time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentState(c.state, "working", first, hook("UserPromptSubmit", conversation),
		time.Now()); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(c)(t.Context()); got.State != guestagentstate.StateFinished {
		t.Errorf("the current attempt's record is answered %+v, want its finished", got)
	}
}

// A READ THAT SPANS A NEW ATTEMPT ANSWERS NOTHING OF THE ONE BEFORE IT, its record nor its
// session: the attempt is read again after both, and a read of an attempt no longer recorded
// is asked again of the new one. Here the new attempt begins, working, and the old one's late
// finished lands, while the old one's session is read; the session reads up, then down.
func TestAReadThatSpansANewAttemptAnswersNothingOfTheOldOne(t *testing.T) {
	t.Parallel()

	for name, oldExists := range map[string]bool{"an attempt was recorded": true, "none was yet": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := served(t)
			withEvents(t, c, "populated 1\n")

			var old agentAttempt
			if oldExists {
				old = started(t, c)
			}

			reads := 0
			read := c.readEvents
			c.readEvents = func(unit string, limit int) ([]byte, error) {
				reads++

				if reads == 1 {
					// THE NEW ATTEMPT, WORKING, AND THE OLD ONE'S LATE HOOK, while the old one's
					// session is read; the session reads down from now on.
					current, err := beginAttempt(t.Context(), agentStartConfig{state: c.state, attempt: c.attempt,
						conversation: conversation}, io.Discard)
					if err != nil {
						t.Error(err)
					}

					if err := writeAgentState(c.state, "working", current, hook("UserPromptSubmit", conversation),
						time.Now()); err != nil {
						t.Error(err)
					}

					if oldExists {
						if err := writeAgentState(c.state, "finished", old, hook("Stop", conversation),
							time.Now()); err != nil {
							t.Error(err)
						}
					}

					withEvents(t, c, "populated 0\n")

					return []byte("populated 1\n"), nil
				}

				return read(unit, limit)
			}

			got := agentAnswer(c)(t.Context())

			want := guestagentstate.Answer{Session: guestagentstate.SessionDown, State: guestagentstate.StateWorking,
				Event: guestagentstate.EventUserPromptSubmit}
			if got.Session != want.Session || got.State != want.State || got.Event != want.Event {
				t.Errorf("a read spanning a new attempt answered %+v, want the new attempt's whole answer %+v", got,
					want)
			}

			if reads != 2 {
				t.Errorf("the session was read %d times, want once for each attempt", reads)
			}
		})
	}
}

// A RECORD WHOSE OWN ATTEMPT IS NOT ITS NAME'S IS NOBODY'S: an earlier attempt's record put
// under the current attempt's name is unknown, never its state.
func TestARecordWhoseAttemptIsNotItsNamesIsUnknown(t *testing.T) {
	t.Parallel()

	c := served(t)
	old := started(t, c)
	current := started(t, c)

	if err := writeAgentState(c.state, "finished", old, hook("Stop", conversation), time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(c.state, recordName(old.id)),
		filepath.Join(c.state, recordName(current.id))); err != nil {
		t.Fatal(err)
	}

	if got := agentAnswer(c)(t.Context()); got.State != guestagentstate.StateUnknown {
		t.Errorf("a record of another attempt under the current one's name answered %+v, want unknown", got)
	}
}
