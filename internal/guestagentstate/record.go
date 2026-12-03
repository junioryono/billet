package guestagentstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/regularfile"
)

// record is the hooks' record as `billet guest agent report` writes it: its own words,
// read here only into the closed sets an answer is made of.
type record struct {
	State   string `json:"state"`
	Event   string `json:"event"`
	Message string `json:"message"`
	Session string `json:"session"`
	Attempt string `json:"attempt"`
	At      string `json:"at"`
}

// recordMembers are the record's members, as the hooks' writer spells them.
var recordMembers = map[string]bool{"state": true, "event": true, "message": true, "session": true,
	"attempt": true, "at": true}

// Record is the hooks' record in an answer's words, and the attempt of the agent's start it
// was made under, which the service answers it only for.
type Record struct {
	State   State
	Event   string
	At      string
	Attempt string
}

// ReadRecord is what the hooks' record at path says, in an answer's words: StateNone when
// there is no record, StateUnknown when there is one this cannot read (not a regular file
// on an ordinary filesystem, a link, past MaxRecord, anything but exactly one object of the
// record's members each once, or a state outside the hooks' three).
//
// THROUGH THE ONE OPEN THAT OPENS NO DEVICE AND WAITS ON NO FIFO (regularfile), with no
// link followed at the record's name: its directory is the agent's account's, which could
// put any of those in its place, and root reads it.
func ReadRecord(path string) Record {
	raw, err := readRegular(path)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return Record{State: StateNone}
	case err != nil:
		return Record{State: StateUnknown}
	}

	r, ok := decodeRecord(raw)
	if !ok {
		return Record{State: StateUnknown}
	}

	state := State(r.State)
	if state != StateWorking && state != StateWaiting && state != StateFinished {
		return Record{State: StateUnknown}
	}

	event := r.Event
	if event != "" && !events[event] {
		event = EventOther
	}

	// A TIME AN ANSWER CAN CARRY, OR NONE: one outside years 0 to 9999 once in UTC would make
	// an answer Check refuses, and lose the session's answer with it.
	at := ""
	if t, err := time.Parse(time.RFC3339Nano, r.At); err == nil && !t.IsZero() {
		at = t.UTC().Truncate(time.Second).Format(time.RFC3339)
		if (Answer{Session: SessionUnknown, State: state, At: at}).Check() != nil {
			at = ""
		}
	}

	return Record{State: state, Event: event, At: at, Attempt: r.Attempt}
}

// decodeRecord is raw as exactly one record: one object naming only a record's members,
// each once and exactly as spelled, none null, and nothing after it but white space.
func decodeRecord(raw []byte) (record, bool) {
	// UTF-8 THROUGHOUT: the decoder would read an invalid byte as a replacement character,
	// and a record written whole by the hooks' writer holds none.
	if !utf8.Valid(raw) {
		return record{}, false
	}

	dec := json.NewDecoder(bytes.NewReader(raw))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return record{}, false
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || !recordMembers[key] {
			return record{}, false
		}

		seen[key] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return record{}, false
		}
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return record{}, false
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return record{}, false
	}

	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()

	var r record
	if err := strict.Decode(&r); err != nil {
		return record{}, false
	}

	return r, true
}

// readRegular reads path, a regular file on an ordinary filesystem reached without
// following a link at its last component, of at most MaxRecord bytes.
func readRegular(path string) ([]byte, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, err
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, MaxRecord+1))
	if err != nil {
		return nil, err
	}

	if len(raw) > MaxRecord {
		return nil, errors.New("guestagentstate: the record is past its bound")
	}

	return raw, nil
}
