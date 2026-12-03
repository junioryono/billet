package guestagentstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// record is the hooks' record as `billet guest agent report` writes it: its own words,
// read here only into the closed sets an answer is made of.
type record struct {
	State   string `json:"state"`
	Event   string `json:"event"`
	Message string `json:"message"`
	At      string `json:"at"`
}

// ReadRecord is what the hooks' record at path says, in an answer's words: StateNone when
// there is no record, StateUnknown when there is one this cannot read (not a regular file,
// a link, past MaxRecord, not the record's JSON, or a state outside the hooks' three).
// NO LINK IS FOLLOWED and no FIFO waited on: the record's directory is the agent's
// account's, which could put either in its place, and root reads it.
func ReadRecord(path string) (State, string, string) {
	raw, err := readRegular(path)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return StateNone, "", ""
	case err != nil:
		return StateUnknown, "", ""
	}

	var r record

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&r); err != nil {
		return StateUnknown, "", ""
	}

	state := State(r.State)
	if state != StateWorking && state != StateWaiting && state != StateFinished {
		return StateUnknown, "", ""
	}

	event := r.Event
	if event != "" && !events[event] {
		event = EventOther
	}

	at := ""
	if t, err := time.Parse(time.RFC3339Nano, r.At); err == nil && !t.IsZero() {
		at = t.UTC().Truncate(time.Second).Format(time.RFC3339)
	}

	return state, event, at
}

// readRegular reads path, a regular file reached without following a link at its last
// component, of at most MaxRecord bytes.
func readRegular(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}

		return nil, fmt.Errorf("guestagentstate: open the record: %w", err)
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("guestagentstate: stat the record: %w", err)
	}

	if !st.Mode().IsRegular() {
		return nil, errors.New("guestagentstate: the record is not a regular file")
	}

	raw, err := io.ReadAll(io.LimitReader(f, MaxRecord+1))
	if err != nil {
		return nil, fmt.Errorf("guestagentstate: read the record: %w", err)
	}

	if len(raw) > MaxRecord {
		return nil, errors.New("guestagentstate: the record is past its bound")
	}

	return raw, nil
}
