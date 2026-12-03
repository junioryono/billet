package guest

import (
	"errors"
	iofs "io/fs"
	"os"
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
		attempt: filepath.Join(dir, "agent-attempt"), rootOnly: func(iofs.FileInfo) bool { return true }}

	// CGROUP2 FOR THE UNIT'S DIRECTORY AND ITS SLICE ALONE: a check asked of any other path is
	// one the service should not ask.
	c.isCgroup2 = func(p string) (bool, error) {
		if p == c.cgroup || p == filepath.Dir(c.cgroup) {
			return true, nil
		}

		return false, errors.New("isCgroup2 asked of " + p)
	}

	return c
}

// started is an attempt begun for c on conversation: its identity, recorded where c's
// service reads it.
func started(t *testing.T, c agentServeConfig) agentAttempt {
	t.Helper()

	a, err := beginAttempt(agentStartConfig{state: c.state, attempt: c.attempt, conversation: conversation})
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

	if got := c.record(); got.State != guestagentstate.StateNone {
		t.Errorf("an earlier attempt's late record is answered %+v, want none", got)
	}

	if err := writeAgentState(c.state, "working", second, hook("UserPromptSubmit", conversation),
		time.Now()); err != nil {
		t.Fatal(err)
	}

	if got := c.record(); got.State != guestagentstate.StateWorking {
		t.Errorf("the attempt that runs now is answered %+v, want working", got)
	}

	notRoots := c
	notRoots.rootOnly = func(iofs.FileInfo) bool { return false }

	if got := notRoots.record(); got.State != guestagentstate.StateUnknown {
		t.Errorf("an attempt not root's alone is answered %+v, want unknown", got)
	}

	if err := os.WriteFile(c.attempt, []byte("not one\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := c.record(); got.State != guestagentstate.StateUnknown {
		t.Errorf("an attempt that is not one is answered %+v, want unknown", got)
	}
}

// A HOOK RECORDS ONLY UNDER A STARTED ATTEMPT AND FOR ITS CONVERSATION'S SESSION: one with
// no attempt in its environment (a Claude Code its start did not begin, the owner's in the
// terminal among them), one of another session, or one naming none records nothing, and
// what was recorded before stays as it was. An attempt naming no conversation records any
// session of its own.
func TestAHookRecordsOnlyUnderAStartedAttempt(t *testing.T) {
	t.Parallel()

	other := "11111111-2222-4333-8444-555555555555"
	id := strings.Repeat("ab", 16)

	for name, c := range map[string]struct {
		env      map[string]string
		session  string
		recorded bool
	}{
		"the agent's own": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation},
			conversation, true},
		"another session of its attempt": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation},
			other, false},
		"one naming no session": {map[string]string{envAgentAttempt: id, envAgentConversation: conversation}, "",
			false},
		"no attempt (the terminal's)": {map[string]string{envAgentConversation: conversation}, conversation, false},
		"no environment at all":       {nil, conversation, false},
		"an attempt that is not one": {map[string]string{envAgentAttempt: "x", envAgentConversation: conversation},
			conversation, false},
		"an attempt naming no conversation": {map[string]string{envAgentAttempt: id}, other, true},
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
		case c.recorded && rec.State != guestagentstate.StateFinished:
			t.Errorf("%s: not recorded (%s; %s)", name, rec.State, stderr)
		case !c.recorded && (rec.State != guestagentstate.StateWorking || rec.Attempt != id):
			t.Errorf("%s: recorded over what was there (%+v)", name, rec)
		case !c.recorded && stderr.Len() == 0:
			t.Errorf("%s: said nothing of recording nothing", name)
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

	first := started(t, c)

	if _, err := os.Lstat(filepath.Join(c.state, agentRecord)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the earlier record is still there: %v", err)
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

	stuck := served(t)
	if err := os.MkdirAll(filepath.Join(stuck.state, agentRecord, "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := beginAttempt(agentStartConfig{state: stuck.state, attempt: stuck.attempt}); err == nil {
		t.Error("an attempt began beside a record that could not be removed")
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

	_, body, found := strings.Cut(string(raw), "\nfunc agentStart(")
	if !found {
		t.Fatal("agent.go has no agentStart")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	_, attempt, found := strings.Cut(body, "startAndWatch(c, func(c agentStartConfig) error {")
	if !found {
		t.Fatal("agentStart passes startAndWatch no start function")
	}

	attempt, _, _ = strings.Cut(attempt, "}, func(c agentStartConfig) (bool, error) {")

	begun, started := strings.Index(attempt, "beginAttempt(c)"),
		strings.Index(attempt, "startAgentSession(ctx, c, account, environment, attempt)")
	if begun < 0 || started < 0 || begun > started {
		t.Errorf("the start function begins the attempt at %d, want before the session's start (%d)", begun, started)
	}

	if strings.Count(body, "beginAttempt(") != 1 || strings.Contains(body, "clearRecord(") {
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
			s.isCgroup2 = func(string) (bool, error) { return false, errors.New("statfs failed") }
		case noEvents:
			if err := os.MkdirAll(s.cgroup, 0o755); err != nil {
				t.Fatal(err)
			}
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

	raw, err := os.ReadFile("agent.go")
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\nfunc startAgentSession(")
	if !found {
		t.Fatal("agent.go has no startAgentSession")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	if strings.Contains(body, `"-e"`) || !strings.Contains(body, "attempt.command(c.argv())") {
		t.Errorf("startAgentSession does not give the identity to the agent's command alone:\n%s", body)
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

	if got := c.record(); got.State != guestagentstate.StateFinished || got.Attempt != second.id {
		t.Errorf("the current attempt's record is answered %+v, want its finished", got)
	}
}

// A READ THAT SPANS A NEW ATTEMPT ANSWERS NOTHING OF THE ONE BEFORE IT: the attempt is read
// again after its record, and a record of an attempt no longer recorded is nobody's. Here the
// new attempt begins, and the old one's late finished lands, while the old attempt is read.
func TestAReadThatSpansANewAttemptAnswersNothingOfTheOldOne(t *testing.T) {
	t.Parallel()

	c := served(t)
	old := started(t, c)

	rotated := false
	c.rootOnly = func(iofs.FileInfo) bool {
		if !rotated {
			rotated = true

			// THE NEW ATTEMPT, AND THE OLD ONE'S LATE HOOK, after the old was read.
			if _, err := beginAttempt(agentStartConfig{state: c.state, attempt: c.attempt,
				conversation: conversation}); err != nil {
				t.Error(err)
			}

			if err := writeAgentState(c.state, "finished", old, hook("Stop", conversation), time.Now()); err != nil {
				t.Error(err)
			}
		}

		return true
	}

	if got := c.record(); got.State != guestagentstate.StateNone {
		t.Errorf("a read spanning a new attempt answered %+v, want none (the new attempt has recorded nothing)",
			got)
	}
}
