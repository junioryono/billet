package guestagentstate

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// AN ANSWER IS FROM CLOSED SETS, AND A TIME ONLY BESIDE A RECORD: every shape the service
// writes passes, and every other is refused without quoting it.
func TestCheckAcceptsOnlyWhatTheServiceWrites(t *testing.T) {
	t.Parallel()

	good := []Answer{
		{Session: SessionUp, State: StateNone},
		{Session: SessionDown, State: StateUnknown},
		{Session: SessionUnknown, State: StateNone},
		{Session: SessionUp, State: StateWorking, Event: EventUserPromptSubmit, At: "2026-12-02T09:00:00Z"},
		{Session: SessionUp, State: StateWaiting, Event: EventNotification},
		{Session: SessionDown, State: StateFinished, Event: EventStop, At: "2026-12-02T09:30:00Z"},
		{Session: SessionUp, State: StateFinished, Event: EventOther},
		// #1391: an agent its supervisor saw end, how it ended beside it; and one it started again,
		// so counted whatever its session.
		{Session: SessionDown, State: StateNone, Restarts: 1},
		{Session: SessionUp, State: StateWorking, Event: EventUserPromptSubmit, Restarts: 2},
		{Session: SessionRestarting, State: StateNone, Exit: ExitCrashed, Restarts: 1},
		{Session: SessionRestarting, State: StateNone, Exit: ExitUnknown, Restarts: MaxRestarts},
		// THE ENDED AGENT'S FINISHED, its own: a run it finished before it ended is done.
		{Session: SessionRestarting, State: StateFinished, Event: EventStop, At: "2026-12-04T09:00:00Z",
			Exit: ExitCrashed, Restarts: 1},
		{Session: SessionExited, State: StateFinished, Event: EventStop, Exit: ExitDeliberate},
		{Session: SessionExited, State: StateNone, Exit: ExitStopped},
		{Session: SessionExited, State: StateWorking, Exit: ExitCrashed, Restarts: MaxRestarts},
	}
	for _, a := range good {
		if err := a.Check(); err != nil {
			t.Errorf("Check(%+v) = %v, want nil", a, err)
		}
	}

	bad := []Answer{
		{Session: "", State: StateNone},
		{Session: "running", State: StateNone},
		{Session: SessionUp, State: ""},
		{Session: SessionUp, State: "idle"},
		{Session: SessionUp, State: StateWorking, Event: "PreToolUse"},
		{Session: SessionUp, State: StateNone, Event: EventStop},
		{Session: SessionUp, State: StateUnknown, At: "2026-12-02T09:00:00Z"},
		{Session: SessionUp, State: StateWorking, At: "2026-12-02T09:00:00.5Z"},
		{Session: SessionUp, State: StateWorking, At: "2026-12-02T09:00:00+01:00"},
		{Session: SessionUp, State: StateWorking, At: "yesterday"},
		{Session: SessionUp, State: StateNone, Exit: ExitCrashed},
		{Session: SessionExited, State: StateNone},
		{Session: SessionExited, State: StateNone, Exit: "eaten"},
		{Session: SessionRestarting, State: StateNone, Exit: ExitDeliberate, Restarts: 1},
		{Session: SessionRestarting, State: StateNone, Exit: ExitStopped, Restarts: 1},
		{Session: SessionRestarting, State: StateNone, Exit: ExitCrashed, Restarts: MaxRestarts + 1},
		{Session: SessionExited, State: StateNone, Exit: ExitCrashed, Restarts: -1},
		// A RESTART IS ONE: counted, and never with the ended agent's record other than its finished.
		{Session: SessionRestarting, State: StateNone, Exit: ExitCrashed},
		{Session: SessionRestarting, State: StateWorking, Event: EventUserPromptSubmit, Exit: ExitCrashed, Restarts: 1},
	}
	for _, a := range bad {
		if err := a.Check(); !errors.Is(err, ErrMalformed) {
			t.Errorf("Check(%+v) = %v, want ErrMalformed", a, err)
		}
	}
}

// A LINE IS READ STRICTLY: a member it does not have, one twice, one in another case, a
// null, a second value, an answer Check refuses or a line past its bound is malformed.
func TestReadAnswerIsStrict(t *testing.T) {
	t.Parallel()

	ok := `{"session":"up","state":"finished","event":"Stop","at":"2026-12-02T09:30:00Z"}` + "\n"

	got, err := ReadAnswer(strings.NewReader(ok))
	if err != nil {
		t.Fatalf("ReadAnswer(a good line) = %v", err)
	}

	want := Answer{Session: SessionUp, State: StateFinished, Event: EventStop, At: "2026-12-02T09:30:00Z"}
	if got != want {
		t.Fatalf("ReadAnswer = %+v, want %+v", got, want)
	}

	if !got.Time().Equal(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("Time() = %v", got.Time())
	}

	// AN AGENT STARTED AGAIN, ITS COUNT BESIDE AN ORDINARY SESSION (#1391), reads back whole.
	again := Answer{Session: SessionUp, State: StateNone, Restarts: 1}
	if line, err := again.encode(); err != nil {
		t.Errorf("an agent started again is not written: %v", err)
	} else if got, err := ReadAnswer(strings.NewReader(string(line))); err != nil || got != again {
		t.Errorf("an agent started again read back as %+v (%v)", got, err)
	}

	// THE LONGEST ANSWER THE SERVICE WRITES (#1391) IS READ WHOLE, within the line's bound.
	longest := Answer{Session: SessionRestarting, State: StateNone, Exit: ExitUnknown, Restarts: MaxRestarts}
	if line, err := longest.encode(); err != nil {
		t.Errorf("the longest answer is not written: %v", err)
	} else if got, err := ReadAnswer(strings.NewReader(string(line))); err != nil || got != longest {
		t.Errorf("the longest answer read back as %+v (%v)", got, err)
	}

	exited := Answer{Session: SessionExited, State: StateFinished, Event: EventStop, At: "2026-12-02T09:30:00Z",
		Exit: ExitDeliberate, Restarts: 1}
	if line, err := exited.encode(); err != nil {
		t.Errorf("an exited answer is not written: %v", err)
	} else if got, err := ReadAnswer(strings.NewReader(string(line))); err != nil || got != exited {
		t.Errorf("an exited answer read back as %+v (%v)", got, err)
	}

	for name, line := range map[string]string{
		"unknown member": `{"session":"up","state":"none","message":"hi"}`,
		"twice":          `{"session":"up","session":"down","state":"none"}`,
		"another case":   `{"Session":"up","state":"none"}`,
		"null":           `{"session":"up","state":"none","event":null}`,
		"second value":   `{"session":"up","state":"none"}{}`,
		"not an object":  `["up"]`,
		"refused":        `{"session":"up","state":"none","event":"Stop"}`,
		"a second line":  `{"session":"up","state":"none"}` + "\n" + `{"session":"down","state":"none"}`,
		"missing state":  `{"session":"up"}`,
		// #1391: an exit and its count only beside an ended session, a count only a number.
		"an exit beside up":       `{"session":"up","state":"none","exit":"crashed"}`,
		"restarts a string":       `{"session":"restarting","state":"none","exit":"crashed","restarts":"1"}`,
		"restarts a fraction":     `{"session":"restarting","state":"none","exit":"crashed","restarts":1.5}`,
		"restarts twice":          `{"session":"exited","state":"none","exit":"crashed","restarts":1,"restarts":2}`,
		"an empty exit beside up": `{"session":"up","state":"none","exit":""}`,
		"no restarts beside down": `{"session":"down","state":"none","restarts":0}`,
		// A VALID ANSWER PADDED PAST THE BOUND: only the bound refuses it.
		"past its bound": `{"session":"up","state":"none"}` + strings.Repeat(" ", maxLine),
	} {
		_, err := ReadAnswer(strings.NewReader(line + "\n"))
		if !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: ReadAnswer = %v, want ErrMalformed", name, err)
		}
	}

	// A LINE THAT NEVER ENDS is the stream's error, never an answer.
	if _, err := ReadAnswer(strings.NewReader(`{"session":"up","state":"none"}`)); !errors.Is(err, io.EOF) {
		t.Errorf("ReadAnswer(a line with no end) = %v, want the stream's end", err)
	}
}

// THE EXCHANGE: the asker writes "state" and reads the service's one line; any other
// request is answered with nothing, which the asker reads as could-not-tell.
func TestTheExchangeAnswersStateAndNothingElse(t *testing.T) {
	t.Parallel()

	want := Answer{Session: SessionUp, State: StateWorking, Event: EventUserPromptSubmit, At: "2026-12-02T09:00:00Z"}

	asker, service := net.Pipe()

	served := make(chan error, 1)

	go func() {
		defer service.Close()

		served <- Reply(t.Context(), service, func(context.Context) Answer { return want })
	}()

	if err := asker.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := Ask(asker); err != nil {
		t.Fatalf("Ask = %v", err)
	}

	got, err := ReadAnswer(asker)
	if err != nil {
		t.Fatalf("ReadAnswer = %v", err)
	}

	if got != want {
		t.Errorf("answered %+v, want %+v", got, want)
	}

	if err := <-served; err != nil {
		t.Errorf("Reply = %v", err)
	}

	asker, service = net.Pipe()

	go func() {
		defer service.Close()

		served <- Reply(t.Context(), service, func(context.Context) Answer {
			t.Error("a request that is not state was answered")

			return want
		})
	}()

	if err := asker.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(asker, "freeze\n"); err != nil {
		t.Fatal(err)
	}

	// NOTHING AT ALL IS WRITTEN: the asker reads the end of the stream and no byte.
	if got, err := io.ReadAll(asker); err != nil || len(got) != 0 {
		t.Errorf("a request that is not state was answered %q (%v)", got, err)
	}

	if err := <-served; err == nil {
		t.Error("Reply answered a request that is not state without an error")
	}
}

// AN ANSWER THE SERVICE WOULD NOT WRITE IS NEVER WRITTEN: a read that made one ends the
// exchange with nothing on the line.
func TestReplyWritesNothingCheckRefuses(t *testing.T) {
	t.Parallel()

	asker, service := net.Pipe()

	served := make(chan error, 1)

	go func() {
		defer service.Close()

		served <- Reply(t.Context(), service, func(context.Context) Answer { return Answer{Session: "maybe"} })
	}()

	if err := asker.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := Ask(asker); err != nil {
		t.Fatal(err)
	}

	if got, err := io.ReadAll(asker); err != nil || len(got) != 0 {
		t.Errorf("an answer Check refuses reached the asker as %q (%v)", got, err)
	}

	if err := <-served; !errors.Is(err, ErrMalformed) {
		t.Errorf("Reply = %v, want ErrMalformed", err)
	}
}

// writeRecord writes a record into a fresh directory and answers its path.
func writeRecord(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// THE RECORD IS READ INTO THE CLOSED SETS ALONE, and anything this cannot read is
// unknown, never a state the agent did not record.
func TestReadRecordSaysOnlyWhatItCanRead(t *testing.T) {
	t.Parallel()

	type read struct {
		state     State
		event, at string
	}

	cases := map[string]struct {
		body string
		want read
	}{
		"working": {`{"state":"working","event":"UserPromptSubmit","at":"2026-12-02T09:00:00.123456789Z"}` + "\n",
			read{StateWorking, EventUserPromptSubmit, "2026-12-02T09:00:00Z"}},
		"finished in another zone": {`{"state":"finished","event":"Stop","at":"2026-12-02T10:00:00+01:00"}`,
			read{StateFinished, EventStop, "2026-12-02T09:00:00Z"}},
		"a message is never answered": {`{"state":"waiting","event":"Notification","message":"needs you",` +
			`"at":"2026-12-02T09:00:00Z"}`, read{StateWaiting, EventNotification, "2026-12-02T09:00:00Z"}},
		"an event outside the set": {`{"state":"working","event":"PreToolUse","at":"2026-12-02T09:00:00Z"}`,
			read{StateWorking, EventOther, "2026-12-02T09:00:00Z"}},
		"no time":                    {`{"state":"working"}`, read{StateWorking, "", ""}},
		"a time that does not parse": {`{"state":"working","at":"soon"}`, read{StateWorking, "", ""}},
		"a state outside the set":    {`{"state":"idle","at":"2026-12-02T09:00:00Z"}`, read{StateUnknown, "", ""}},
		"an unknown member":          {`{"state":"working","pid":7}`, read{StateUnknown, "", ""}},
		"a second object after it":   {`{"state":"working"}{"state":"finished"}`, read{StateUnknown, "", ""}},
		"bytes after it":             {`{"state":"finished"}garbage`, read{StateUnknown, "", ""}},
		"a member twice":             {`{"state":"working","state":"finished"}`, read{StateUnknown, "", ""}},
		"a member in another case":   {`{"State":"finished"}`, read{StateUnknown, "", ""}},
		"a null member":              {`{"state":"finished","event":null}`, read{StateUnknown, "", ""}},
		"bytes that are not UTF-8": {`{"state":"finished","message":"` + "\xff\xfe" + `"}`,
			read{StateUnknown, "", ""}},
		"a year past 9999 in UTC": {`{"state":"finished","event":"Stop","at":"9999-12-31T23:59:59-01:00"}`,
			read{StateFinished, EventStop, ""}},
		"a year before 0 in UTC": {`{"state":"finished","at":"0000-01-01T00:00:00+01:00"}`,
			read{StateFinished, "", ""}},
		"not JSON": {`working`, read{StateUnknown, "", ""}},
		"past its bound": {`{"state":"working","message":"` + strings.Repeat("x", MaxRecord) + `"}`,
			read{StateUnknown, "", ""}},
	}

	for name, c := range cases {
		rec := ReadRecord(writeRecord(t, c.body))
		if got := (read{rec.State, rec.Event, rec.At}); got != c.want {
			t.Errorf("%s: ReadRecord = %+v, want %+v", name, got, c.want)
		}

		// WHATEVER IT READ IS AN ANSWER Check TAKES.
		if err := (Answer{Session: SessionUp, State: rec.State, Event: rec.Event, At: rec.At}).Check(); err != nil {
			t.Errorf("%s: the record read makes an answer Check refuses: %v", name, err)
		}
	}

	if rec := ReadRecord(filepath.Join(t.TempDir(), "state.json")); rec.State != StateNone {
		t.Errorf("no record: ReadRecord = %s, want %s", rec.State, StateNone)
	}

	// ITS ATTEMPT IS READ BESIDE IT, which the service answers it only for.
	attempt := strings.Repeat("ab", 16)
	if rec := ReadRecord(writeRecord(t, `{"state":"finished","attempt":"`+attempt+`"}`)); rec.Attempt != attempt ||
		rec.State != StateFinished {
		t.Errorf("a record's attempt read as %+v", rec)
	}
}

// NO LINK IS FOLLOWED AND NO FIFO WAITED ON: the record's directory is the agent's
// account's, and either in the record's place is unknown, read at once.
func TestReadRecordFollowsNoLinkAndWaitsOnNoFIFO(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	target := filepath.Join(dir, "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"state":"finished"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if rec := ReadRecord(link); rec.State != StateUnknown {
		t.Errorf("a link in the record's place: ReadRecord = %s, want %s", rec.State, StateUnknown)
	}

	fifo := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan State, 1)

	go func() {
		done <- ReadRecord(fifo).State
	}()

	select {
	case state := <-done:
		if state != StateUnknown {
			t.Errorf("a FIFO in the record's place: ReadRecord = %s, want %s", state, StateUnknown)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ReadRecord waited on a FIFO")
	}

	if rec := ReadRecord(dir); rec.State != StateUnknown {
		t.Errorf("a directory in the record's place: ReadRecord = %s, want %s", rec.State, StateUnknown)
	}
}

// AN OWNER'S START IS NAMED WITH ITS OUTCOME, OR NOT AT ALL (#1462): both members, beside any
// session, its identity 32 lower-case hexadecimal digits and its outcome from the closed set;
// and the longest answer the service writes, both among it, fits one line and reads back.
func TestAnOwnersStartIsHeldToItsShape(t *testing.T) {
	t.Parallel()

	request := strings.Repeat("9c", 16)

	for _, outcome := range []string{StartStarting, StartStarted, StartEnded, StartNotStarted, StartUnknown} {
		for _, session := range []Session{SessionUp, SessionDown, SessionUnknown, SessionExited} {
			a := Answer{Session: session, State: StateNone, StartRequest: request, StartOutcome: outcome}
			if session == SessionExited {
				a.Exit = ExitStopped
			}

			if err := a.Check(); err != nil {
				t.Errorf("Check(%+v) = %v, want nil", a, err)
			}
		}
	}

	for _, bad := range []Answer{
		{Session: SessionUp, State: StateNone, StartRequest: request},
		{Session: SessionUp, State: StateNone, StartOutcome: StartStarted},
		{Session: SessionUp, State: StateNone, StartRequest: request, StartOutcome: "done"},
		{Session: SessionUp, State: StateNone, StartRequest: strings.ToUpper(request), StartOutcome: StartStarted},
		{Session: SessionUp, State: StateNone, StartRequest: request[:31], StartOutcome: StartStarted},
	} {
		if err := bad.Check(); !errors.Is(err, ErrMalformed) {
			t.Errorf("Check(%+v) = %v, want ErrMalformed", bad, err)
		}
	}

	longest := Answer{Session: SessionRestarting, State: StateFinished, Event: EventUserPromptSubmit,
		At: "2026-12-04T09:00:00Z", Exit: ExitUnknown, Restarts: MaxRestarts, StartRequest: request,
		StartOutcome: StartNotStarted}

	line, err := longest.encode()
	if err != nil {
		t.Fatalf("the longest answer was not written: %v", err)
	}

	got, err := ReadAnswer(strings.NewReader(string(line)))
	if err != nil || got != longest {
		t.Fatalf("the longest answer read back as %+v (%v)", got, err)
	}

	// NAMED EMPTY IS NONE NAMED, and is refused.
	for _, raw := range []string{`{"session":"up","state":"none","start_request":""}`,
		`{"session":"up","state":"none","start_request":"","start_outcome":""}`,
		`{"session":"up","state":"none","start_outcome":""}`} {
		if _, err := ReadAnswer(strings.NewReader(raw + "\n")); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s was read (%v)", raw, err)
		}
	}
}

// A REPLACED ATTEMPT AND A LATCHED FINISH ARE NAMED ONLY WHERE THERE IS ONE (#1464): replaced only
// true, a finish by its attempt and its time together, the time RFC 3339 in UTC to the second;
// and the longest answer the service writes, every member among it, fits one line, at the length
// maxLine's comment names, and reads back.
func TestAReplacedAttemptAndALatchedFinishAreHeldToTheirShape(t *testing.T) {
	t.Parallel()

	attempt := strings.Repeat("4b", 16)

	for _, good := range []Answer{
		{Session: SessionUp, State: StateNone, Replaced: true},
		{Session: SessionUp, State: StateWorking, Event: EventUserPromptSubmit, At: "2026-12-05T09:00:00Z",
			FinishedAttempt: attempt, FinishedAt: "2026-12-05T08:59:00Z"},
	} {
		if err := good.Check(); err != nil {
			t.Errorf("Check(%+v) = %v, want nil", good, err)
		}
	}

	for _, bad := range []Answer{
		{Session: SessionUp, State: StateNone, FinishedAttempt: attempt},
		{Session: SessionUp, State: StateNone, FinishedAt: "2026-12-05T08:59:00Z"},
		{Session: SessionUp, State: StateNone, FinishedAttempt: attempt[:31], FinishedAt: "2026-12-05T08:59:00Z"},
		{Session: SessionUp, State: StateNone, FinishedAttempt: attempt, FinishedAt: "2026-12-05T08:59:00.5Z"},
		{Session: SessionUp, State: StateNone, FinishedAttempt: attempt, FinishedAt: "2026-12-05T08:59:00+01:00"},
	} {
		if err := bad.Check(); !errors.Is(err, ErrMalformed) {
			t.Errorf("Check(%+v) = %v, want ErrMalformed", bad, err)
		}
	}

	for _, raw := range []string{`{"session":"up","state":"none","replaced":false}`,
		`{"session":"up","state":"none","finished_attempt":""}`,
		`{"session":"up","state":"none","finished_at":""}`} {
		if _, err := ReadAnswer(strings.NewReader(raw + "\n")); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s was read (%v)", raw, err)
		}
	}

	longest := Answer{Session: SessionRestarting, State: StateFinished, Event: EventUserPromptSubmit,
		At: "2026-12-05T09:00:00Z", Exit: ExitUnknown, Restarts: MaxRestarts, StartRequest: strings.Repeat("9c", 16),
		StartOutcome: StartNotStarted, Replaced: true, FinishedAttempt: attempt, FinishedAt: "2026-12-05T08:59:00Z"}

	line, err := longest.encode()
	if err != nil {
		t.Fatalf("the longest answer was not written: %v", err)
	}

	if len(line) != 317 {
		t.Errorf("the longest answer is %d bytes with its newline, not the 316 and one maxLine's comment names",
			len(line))
	}

	if got, err := ReadAnswer(strings.NewReader(string(line))); err != nil || got != longest {
		t.Fatalf("the longest answer read back as %+v (%v)", got, err)
	}
}
