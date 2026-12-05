// Package appevent is the words an application's events are told in (#1028): the
// closed set of what happened, the closed fields an event carries, the one rendering a
// webhook and the pull stream both send, and the signature a webhook is signed with.
//
// NOTHING A GUEST OR A SITE WROTE REACHES AN EVENT. Data is a struct of ids, closed
// words and billet's own times; it has no field a session's detail, its product, a
// guest's report, a Chrome build or a version's failure reason could be put in, so a
// payload cannot quote what a browser's page or its guest said.
//
// A leaf of the standard library: the ledger's writers render an event in the
// transaction that records it, and they reach no network, so nothing here does.
package appevent

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Type is what happened. The words are a contract with every application's receiver:
// one is added, never renamed. The vocabulary is closed in Go, for the reason migration
// 35 gives.
type Type string

const (
	// SessionStarted is a browser session whose start was proved: it runs, and its CDP
	// endpoint may be reached.
	SessionStarted Type = "session.started"
	// SessionEnded is a session that ran, ended on its compute's proof.
	SessionEnded Type = "session.ended"
	// SessionFailed is a session that never ran, ended on its compute's proof.
	SessionFailed Type = "session.failed"
	// SessionIdleTimeout is a session whose release its idle timeout asked for.
	SessionIdleTimeout Type = "session.idle_timeout"
	// ContextSaved is a context whose persisting session's save was made READY.
	ContextSaved Type = "context.saved"
	// ContextSaveFailed is a persisting session that ran and was released without its
	// save: its context keeps the version it had.
	ContextSaveFailed Type = "context.save_failed"
	// ContextDeleted is a context its application deleted.
	ContextDeleted Type = "context.deleted"
	// ContextNeedsSignIn is a context whose sign-in a probe found ended (#1032).
	ContextNeedsSignIn Type = "context.needs_sign_in"
	// LiveViewOpened is a live view's token opening a view of its session.
	LiveViewOpened Type = "live_view.opened"
	// WebhookTest is an operator's test of an application's webhook: it says nothing
	// happened.
	WebhookTest Type = "webhook.test"
)

// Types is every type, in the order the documentation lists them.
var Types = []Type{
	SessionStarted, SessionEnded, SessionFailed, SessionIdleTimeout, ContextSaved, ContextSaveFailed,
	ContextDeleted, ContextNeedsSignIn, LiveViewOpened, WebhookTest,
}

// Valid reports whether t is one of the closed vocabulary.
func (t Type) Valid() bool { return slices.Contains(Types, t) }

// Data is what an event says about what happened: ids, closed words and billet's own
// times, each empty or zero when the event has none. A field is added, never renamed.
type Data struct {
	SessionID string
	ContextID string
	// ExternalID is the context's external id, the application's own value (#1032).
	ExternalID string
	VersionID  string
	ViewID     string
	// Mode is a live view's mode, State a session's state and ReleaseReason why its
	// release was asked, each a word of billet's closed vocabularies.
	Mode          string
	State         string
	ReleaseReason string
	// ProbedAt is when a context's sign-in was probed (#1032), on billet's clock.
	ProbedAt time.Time
}

// Event is one thing that happened to one application, as its log keeps it.
type Event struct {
	// ID names the event to its receivers, which deduplicate a delivery made twice by it:
	// 32 lower-case hexadecimal digits.
	ID string
	// Seq is the event's place in its application's stream, from 1, in the order the
	// ledger committed them.
	Seq           int64
	ApplicationID string
	Type          Type
	// At is when it happened, on billet's clock.
	At   time.Time
	Data Data
}

var (
	// idShape is billet's ids: 32 lower-case hexadecimal digits.
	idShape = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// wordShape is a word of a closed vocabulary: never a sentence a node or a guest
	// could have written.
	wordShape = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)
)

// ErrRefused is an event that cannot be told: a type, an id, a place or a time outside
// what an event is. It quotes nothing of the event.
var ErrRefused = errors.New("appevent: not an event billet tells")

// maxExternalID bounds a context's external id, as the API bounds it.
const maxExternalID = 256

// Check refuses an event whose type is not one of the vocabulary, whose id or
// application is not billet's id, whose place is not counted from 1, or that says no
// time: what the ledger's writer itself makes. ITS DATA IS NEVER REFUSED, so an event is
// never what holds back the change it tells; a field outside its shape is left out of
// the rendering instead (kept). Its refusals quote nothing of the event.
func (e *Event) Check() error {
	switch {
	case !e.Type.Valid():
		return fmt.Errorf("%w: its type is not one billet tells", ErrRefused)
	case !idShape.MatchString(e.ID), !idShape.MatchString(e.ApplicationID):
		return fmt.Errorf("%w: an event and its application are named by billet's ids", ErrRefused)
	case e.Seq < 1:
		return fmt.Errorf("%w: an event's place in its stream is counted from 1", ErrRefused)
	case e.At.IsZero():
		return fmt.Errorf("%w: an event says when it happened", ErrRefused)
	}

	return nil
}

// kept is the data with every field outside its shape left out: an id that is not
// billet's, a word that is not of billet's closed vocabularies' shape, and an external
// id that is not at most 256 bytes of UTF-8 without a control character. A ledger billet
// did not write could hold anything, and NOTHING BUT AN ID, A WORD, A TIME OR THE
// APPLICATION'S OWN VALUE IS EVER SENT.
func (d Data) kept() Data {
	for _, id := range []*string{&d.SessionID, &d.ContextID, &d.VersionID, &d.ViewID} {
		if !idShape.MatchString(*id) {
			*id = ""
		}
	}

	for _, word := range []*string{&d.Mode, &d.State, &d.ReleaseReason} {
		if !wordShape.MatchString(*word) {
			*word = ""
		}
	}

	if len(d.ExternalID) > maxExternalID || !utf8.ValidString(d.ExternalID) ||
		strings.ContainsFunc(d.ExternalID, unicode.IsControl) {
		d.ExternalID = ""
	}

	return d
}

// payload is the one rendering of an event, the Standard Webhooks shape: what it is,
// when, and its data, with billet's id and its place in its application's stream.
type payload struct {
	ID            string      `json:"id"`
	Type          Type        `json:"type"`
	Timestamp     string      `json:"timestamp"`
	ApplicationID string      `json:"application_id"`
	Seq           int64       `json:"seq"`
	Data          payloadData `json:"data"`
}

type payloadData struct {
	SessionID     string `json:"session_id,omitempty"`
	ContextID     string `json:"context_id,omitempty"`
	ExternalID    string `json:"external_id,omitempty"`
	VersionID     string `json:"version_id,omitempty"`
	ViewID        string `json:"view_id,omitempty"`
	Mode          string `json:"mode,omitempty"`
	State         string `json:"state,omitempty"`
	ReleaseReason string `json:"release_reason,omitempty"`
	ProbedAt      string `json:"probed_at,omitempty"`
}

// Render is the body a webhook is sent and the pull stream answers, for an event Check
// admits: JSON, a time in RFC 3339 on billet's clock in UTC, and a field with nothing to
// say, or outside its shape, left out.
func Render(e *Event) ([]byte, error) {
	if err := e.Check(); err != nil {
		return nil, err
	}

	kept := e.Data.kept()
	d := &kept

	out := payload{ID: e.ID, Type: e.Type, Timestamp: stamp(e.At), ApplicationID: e.ApplicationID, Seq: e.Seq,
		Data: payloadData{SessionID: d.SessionID, ContextID: d.ContextID, ExternalID: d.ExternalID,
			VersionID: d.VersionID, ViewID: d.ViewID, Mode: d.Mode, State: d.State, ReleaseReason: d.ReleaseReason}}
	if !d.ProbedAt.IsZero() {
		out.Data.ProbedAt = stamp(d.ProbedAt)
	}

	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("appevent: render an event: %w", err)
	}

	return body, nil
}

// stamp is t as an event says it: RFC 3339 in UTC, to the second.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
