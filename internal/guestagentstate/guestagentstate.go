// Package guestagentstate is how a workspace's node and control plane learn what its
// coding agent is doing, as its guest reports it (#1324): whether the agent's session is
// up, and what its hooks last recorded (working, waiting for the person, finished) and
// when. `billet guest agent serve` in the guest answers; the node writes the one request
// and the control plane, through a relay stream, reads the answer.
//
// THE PROTOCOL IS ONE REQUEST AND ONE ANSWER ON VSOCK Port. The asker writes one line,
// "state"; the guest answers one line, an Answer as JSON, and changes nothing.
//
// WHAT THE GUEST SAYS IS ITS GUEST'S WORD, from closed sets, labelled so wherever it is
// shown, and a ground for no decision but ending that guest's own scheduled run (#1321):
// the workspace's account may become root in its guest and answer anything. An answer the
// asker cannot read is could-not-tell, never an agent that is not running.
//
// A leaf: the standard library, x/sys/unix for the guest's listener, and regularfile for
// the record it opens without following a link.
package guestagentstate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

// Port is the service's vsock port: below 1024, so a process in the guest without
// CAP_NET_BIND_SERVICE cannot bind it (the secrets' receiver's measurement,
// guestsecrets.Port, holds here), beside the clone's status service's 1010. That keeps out
// a process of the account acting alone, not the account become root.
const Port = 1011

// RequestState is the one request the service answers.
const RequestState = "state"

// ExchangeBound is how long one exchange may take on either side: a line each way and two
// small files read.
const ExchangeBound = 5 * time.Second

// The bounds a line and the record are held to.
const (
	// maxLine bounds one line of the exchange's: an answer is a few short members, the longest
	// with an owner's start's identity and outcome (#1462), a replaced attempt and a finish
	// latched across a restart (#1464) among them 316 bytes.
	maxLine = 512
	// maxRequest bounds a request's line.
	maxRequest = 16
	// MaxRecord bounds the hooks' record as it is read: a state, an event, a message of at
	// most 512 bytes and a time, each escaped.
	MaxRecord = 4 << 10
)

// Session is whether the agent's session is up, as the guest's kernel says of the unit that
// started it.
type Session string

const (
	// SessionUp is the unit that started the agent holding a process: its tmux server, the
	// agent, or what they started and left running.
	SessionUp Session = "up"
	// SessionDown is that unit holding none, or no such unit: the agent never started, or it
	// and everything it started ended.
	SessionDown Session = "down"
	// SessionUnknown is a guest that could not tell.
	SessionUnknown Session = "unknown"
	// SessionRestarting is an agent that ended unexpectedly and that the guest's supervisor
	// (#1391) is starting again on its conversation, after a back-off and under a limit. Its
	// state is none, or the ended agent's finished: a run it finished before it ended is done.
	SessionRestarting Session = "restarting"
	// SessionExited is an agent that ended and that nothing starts again: by its own choice or
	// its stop, or after the supervisor's limit of restarts.
	SessionExited Session = "exited"
)

// How an agent the supervisor saw end ended (#1391), beside SessionRestarting and
// SessionExited alone: a closed set.
const (
	// ExitDeliberate is an agent that exited with status 0: its owner's /exit, a double
	// Ctrl-C or Ctrl-D, or an interrupt (Claude Code 2.1.331 exits 0 on each, 2026-12-04).
	ExitDeliberate = "deliberate"
	// ExitStopped is an agent told to stop: a terminate or a hang-up, to it or to the command
	// that runs it.
	ExitStopped = "stopped"
	// ExitCrashed is an agent that ended with another status or signal.
	ExitCrashed = "crashed"
	// ExitUnknown is an agent whose end the guest could not tell.
	ExitUnknown = "unknown"
)

// MaxRestarts is how many times in a row the supervisor starts an agent again before it
// leaves it exited (#1391).
const MaxRestarts = 5

// What became of the last start of the agent its owner asked (#1462): a closed set.
const (
	// StartStarting is a start still being carried out.
	StartStarting = "starting"
	// StartStarted is a start that recorded a new attempt whose agent stayed up.
	StartStarted = "started"
	// StartEnded is a start whose agent ended as it started.
	StartEnded = "ended"
	// StartNotStarted is a start that started nothing: held back by a settle, its attempt
	// replaced meanwhile, or a session that would not end for its restart.
	StartNotStarted = "not_started"
	// StartUnknown is a start whose end the guest could not tell, or one that outlived its
	// bound unrecorded.
	StartUnknown = "unknown"
)

// startRequestRe is a start's identity: 32 lower-case hexadecimal digits.
var startRequestRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// State is what the agent's hooks last recorded.
type State string

const (
	// StateNone is no record: no hook of the agent's has run.
	StateNone State = "none"
	// StateWorking is the agent working on a prompt (UserPromptSubmit).
	StateWorking State = "working"
	// StateWaiting is the agent waiting for the person (Notification).
	StateWaiting State = "waiting"
	// StateFinished is the agent having finished responding (Stop).
	StateFinished State = "finished"
	// StateUnknown is a record the guest could not read.
	StateUnknown State = "unknown"
)

// The hook events a record names, as Claude Code's hooks name them, and EventOther for
// any it does not: a closed set, so nothing the agent wrote reaches an asker.
const (
	EventUserPromptSubmit = "UserPromptSubmit"
	EventNotification     = "Notification"
	EventStop             = "Stop"
	EventOther            = "other"
)

var (
	sessions = map[Session]bool{SessionUp: true, SessionDown: true, SessionUnknown: true,
		SessionRestarting: true, SessionExited: true}
	exits  = map[string]bool{ExitDeliberate: true, ExitStopped: true, ExitCrashed: true, ExitUnknown: true}
	states = map[State]bool{StateNone: true, StateWorking: true, StateWaiting: true, StateFinished: true,
		StateUnknown: true}
	events = map[string]bool{EventUserPromptSubmit: true, EventNotification: true, EventStop: true,
		EventOther: true}
	startOutcomes = map[string]bool{StartStarting: true, StartStarted: true, StartEnded: true,
		StartNotStarted: true, StartUnknown: true}
)

// Answer is what the agent is doing, as the guest says.
type Answer struct {
	Session Session `json:"session"`
	State   State   `json:"state"`
	// Event is the hook event the record names, empty without a record.
	Event string `json:"event,omitempty"`
	// At is when the record was written, by the guest's clock, in UTC to the second, empty
	// without a record.
	At string `json:"at,omitempty"`
	// Exit is how the agent ended, beside SessionRestarting and SessionExited alone (#1391),
	// and Restarts how many times in a row its supervisor has started it again, at most
	// MaxRestarts: beside a restart or an exit, and beside any other session only once it is
	// one or more, so an agent started again is said to be so whenever it is asked. NEITHER IS
	// WRITTEN OTHERWISE, so a plane that predates them reads every answer of an agent never
	// started again.
	Exit     string `json:"exit,omitempty"`
	Restarts int    `json:"restarts,omitempty"`
	// StartRequest is the last start of the agent its owner asked (#1462), by the identity its
	// guest accepted it under, and StartOutcome what became of it, from its closed set: both or
	// neither, beside any session, and written only once an owner has started the agent, so a
	// plane that predates them reads every answer before that.
	StartRequest string `json:"start_request,omitempty"`
	StartOutcome string `json:"start_outcome,omitempty"`
	// Replaced says the attempt that runs replaced an earlier one of the same start, which ended
	// as it began (#1464): an agent started again, whatever its supervisor counted. Written only
	// where it is so.
	Replaced bool `json:"replaced,omitempty"`
	// FinishedAttempt is an attempt of a scheduled run whose agent recorded it finished before it
	// ended and was started again, and FinishedAt when its supervisor saw so (#1464): both or
	// neither, written only once there is one, so a finish between two reads is never lost.
	FinishedAttempt string `json:"finished_attempt,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
}

// ErrMalformed is an answer that is not one this package writes.
var ErrMalformed = errors.New("guestagentstate: the guest's answer is not an agent's state")

// Check refuses an answer this package would not write: a session or a state outside its
// set, an event outside its set, a time that is not RFC 3339 in UTC to the second, or an
// event or a time without a record, an exit beside a session that did not end, an ended
// session whose exit is outside its set, a count outside 0 to MaxRestarts, or a restart that is
// not one: of an agent that did not end unexpectedly, with a record of its hooks other than the
// ended agent's finished, or counted as none. Its words quote nothing of the answer.
func (a Answer) Check() error {
	switch {
	case !sessions[a.Session]:
		return fmt.Errorf("%w: a session outside the set", ErrMalformed)
	case !states[a.State]:
		return fmt.Errorf("%w: a state outside the set", ErrMalformed)
	case a.Event != "" && !events[a.Event]:
		return fmt.Errorf("%w: an event outside the set", ErrMalformed)
	case (a.StartRequest == "") != (a.StartOutcome == ""):
		return fmt.Errorf("%w: an owner's start without its identity or its outcome", ErrMalformed)
	case a.StartRequest != "" && (!startRequestRe.MatchString(a.StartRequest) || !startOutcomes[a.StartOutcome]):
		return fmt.Errorf("%w: an owner's start whose identity or outcome is not one", ErrMalformed)
	case (a.FinishedAttempt == "") != (a.FinishedAt == ""):
		return fmt.Errorf("%w: a finish without its attempt or its time", ErrMalformed)
	case a.FinishedAttempt != "" && !startRequestRe.MatchString(a.FinishedAttempt):
		return fmt.Errorf("%w: a finish whose attempt is not one", ErrMalformed)
	}

	if a.FinishedAt != "" {
		t, err := time.Parse(time.RFC3339, a.FinishedAt)
		if err != nil || t.Location() != time.UTC || t.Format(time.RFC3339) != a.FinishedAt {
			return fmt.Errorf("%w: a finish's time that is not RFC 3339 in UTC to the second", ErrMalformed)
		}
	}

	switch ended := a.Session == SessionRestarting || a.Session == SessionExited; {
	case !ended && a.Exit != "":
		return fmt.Errorf("%w: an exit beside a session that did not end", ErrMalformed)
	case ended && !exits[a.Exit]:
		return fmt.Errorf("%w: an ended session without an exit in the set", ErrMalformed)
	case a.Restarts < 0 || a.Restarts > MaxRestarts:
		return fmt.Errorf("%w: restarts outside 0 to %d", ErrMalformed, MaxRestarts)
	case a.Session == SessionRestarting && (a.Exit != ExitCrashed && a.Exit != ExitUnknown ||
		a.State != StateNone && a.State != StateFinished || a.Restarts == 0):
		return fmt.Errorf("%w: a restart that is not one", ErrMalformed)
	}

	recorded := a.State == StateWorking || a.State == StateWaiting || a.State == StateFinished
	if !recorded && (a.Event != "" || a.At != "") {
		return fmt.Errorf("%w: an event or a time without a record", ErrMalformed)
	}

	if a.At != "" {
		t, err := time.Parse(time.RFC3339, a.At)
		if err != nil || t.Location() != time.UTC || t.Format(time.RFC3339) != a.At {
			return fmt.Errorf("%w: a time that is not RFC 3339 in UTC to the second", ErrMalformed)
		}
	}

	return nil
}

// Time is the answer's At, zero when it names none.
func (a Answer) Time() time.Time {
	t, err := time.Parse(time.RFC3339, a.At)
	if err != nil {
		return time.Time{}
	}

	return t
}

// encode is a as one line of the protocol, its newline included.
func (a Answer) encode() ([]byte, error) {
	if err := a.Check(); err != nil {
		return nil, err
	}

	line, err := json.Marshal(a)
	if err != nil {
		return nil, fmt.Errorf("guestagentstate: encode an answer: %w", err)
	}

	if len(line) > maxLine {
		return nil, fmt.Errorf("guestagentstate: an answer of %d bytes, more than %d", len(line), maxLine)
	}

	return append(line, '\n'), nil
}

// answerMembers are an answer's members, as its JSON names them.
var answerMembers = map[string]bool{"session": true, "state": true, "event": true, "at": true, "exit": true,
	"restarts": true, "start_request": true, "start_outcome": true, "replaced": true, "finished_attempt": true,
	"finished_at": true}

// decode reads one answer's line strictly: one JSON object naming only an answer's
// members, each once, exactly as spelled and none null, that Check accepts, an exit named only
// beside a session that ended, even empty, and a count of restarts named only once it is one or
// more.
func decode(line []byte) (Answer, error) {
	named, ok := exactMembers(line)
	if !ok {
		return Answer{}, fmt.Errorf("%w: it names a member it does not have, or one twice", ErrMalformed)
	}

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()

	var a Answer
	if err := dec.Decode(&a); err != nil {
		return Answer{}, fmt.Errorf("%w: it is not one JSON answer", ErrMalformed)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Answer{}, fmt.Errorf("%w: it holds more than one JSON value", ErrMalformed)
	}

	if err := a.Check(); err != nil {
		return Answer{}, err
	}

	// NAMED ONLY WHERE IT SAYS SOMETHING: an exit beside a session that ended, and a count once it
	// is one or more.
	if ended := a.Session == SessionRestarting || a.Session == SessionExited; !ended && named["exit"] ||
		named["restarts"] && a.Restarts == 0 {
		return Answer{}, fmt.Errorf("%w: an exit beside a session that did not end, or restarts of none",
			ErrMalformed)
	}

	// AN OWNER'S START NAMED ONLY WHERE THERE IS ONE (#1462): named empty is none named.
	if named["start_request"] && a.StartRequest == "" || named["start_outcome"] && a.StartOutcome == "" {
		return Answer{}, fmt.Errorf("%w: an owner's start named empty", ErrMalformed)
	}

	// A REPLACED ATTEMPT AND A FINISH NAMED ONLY WHERE THERE IS ONE (#1464).
	if named["replaced"] && !a.Replaced || named["finished_attempt"] && a.FinishedAttempt == "" ||
		named["finished_at"] && a.FinishedAt == "" {
		return Answer{}, fmt.Errorf("%w: a replaced attempt or a finish named as none", ErrMalformed)
	}

	return a, nil
}

// exactMembers reports whether line is a JSON object whose members are each one of an
// answer's, spelled exactly, once, and none of them null, and which it names.
func exactMembers(line []byte) (map[string]bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(line))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || !answerMembers[key] {
			return nil, false
		}

		seen[key] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, false
		}
	}

	return seen, true
}

// ReadAnswer reads one answer from r: one line of at most maxLine bytes that decode
// accepts, and then the end of the stream, since the service answers once and closes.
// Anything else is ErrMalformed or the stream's own error, could-not-tell either way, and
// its words quote nothing the guest wrote. The caller bounds the time.
func ReadAnswer(r io.Reader) (Answer, error) {
	br := bufio.NewReaderSize(r, maxLine+1)

	line, err := readLine(br, maxLine)
	if err != nil {
		return Answer{}, err
	}

	a, err := decode(line)
	if err != nil {
		return Answer{}, err
	}

	switch _, err := br.ReadByte(); {
	case err == nil:
		return Answer{}, fmt.Errorf("%w: it is followed by more", ErrMalformed)
	case !errors.Is(err, io.EOF):
		return Answer{}, fmt.Errorf("guestagentstate: read the answer's end: %w", err)
	}

	return a, nil
}

// readLine reads one line of at most limit bytes, without its newline.
func readLine(r io.ByteReader, limit int) ([]byte, error) {
	var line []byte

	for {
		b, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("guestagentstate: read a line: %w", err)
		}

		if b == '\n' {
			return line, nil
		}

		if len(line) >= limit {
			return nil, fmt.Errorf("%w: a line longer than %d bytes", ErrMalformed, limit)
		}

		line = append(line, b)
	}
}

// Ask writes the request to stream: the node's half, which the asker then reads the
// answer of with ReadAnswer.
func Ask(stream io.Writer) error {
	if _, err := io.WriteString(stream, RequestState+"\n"); err != nil {
		return fmt.Errorf("guestagentstate: ask: %w", err)
	}

	return nil
}

// deadliner is a stream whose reads and writes can be bounded.
type deadliner interface{ SetDeadline(t time.Time) error }

// Reply reads one request from stream and answers it with what read says: the service's
// half of one exchange. ONE DEADLINE FOR ALL OF IT, ExchangeBound from its start, on the
// stream where it can be bounded and on read's context, so a late request and a slow read
// never hold the service past it. A request that is not "state" is answered with nothing,
// which the asker reads as could-not-tell.
func Reply(ctx context.Context, stream io.ReadWriter, read func(context.Context) Answer) error {
	deadline := time.Now().Add(ExchangeBound)

	if d, ok := stream.(deadliner); ok {
		if err := d.SetDeadline(deadline); err != nil {
			return fmt.Errorf("guestagentstate: bound the exchange: %w", err)
		}
	}

	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	line, err := readLine(bufio.NewReaderSize(stream, maxRequest+1), maxRequest)
	if err != nil {
		return err
	}

	if string(line) != RequestState {
		return errors.New("guestagentstate: a request that is not one the service answers")
	}

	out, err := read(ctx).encode()
	if err != nil {
		return err
	}

	if _, err := stream.Write(out); err != nil {
		return fmt.Errorf("guestagentstate: answer: %w", err)
	}

	return nil
}
