package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"github.com/junioryono/billet/internal/webauth"
)

// AN APPLICATION'S EVENTS (#1028): what happened to its browser sessions and contexts, as a
// stream it reads after a place, for an application with no endpoint its webhook could
// reach. Each event is the body its webhook is sent, and nothing of another application's.

// Events is where the API reads an application's events: the ledger, in a deployment.
type Events interface {
	// After is at most limit of application applicationID's events after place after in
	// its stream, in order; any error is could-not-tell.
	After(ctx context.Context, applicationID string, after int64, limit int) ([]LoggedEvent, error)
}

// LoggedEvent is one event: its place in its application's stream, its id, and its body
// as its log keeps it.
type LoggedEvent struct {
	Seq     int64
	ID      string
	Payload []byte
}

// WithEvents serves an application's events from e.
func WithEvents(e Events) Option {
	return func(a *API) { a.events = e }
}

// The bounds of a page of events.
const (
	eventsListedDefault = 100
	eventsListedMost    = 200
)

// EventResponse is one event, as its webhook is sent it.
type EventResponse struct {
	// ID names the event; a receiver deduplicates a delivery made twice by it.
	ID string `json:"id"`
	// Type is session.started, session.ended, session.failed, session.idle_timeout,
	// context.saved, context.save_failed, context.deleted, context.needs_sign_in,
	// live_view.opened or webhook.test.
	Type string `json:"type"`
	// Timestamp is when it happened, RFC 3339 on billet's clock.
	Timestamp     string `json:"timestamp"`
	ApplicationID string `json:"application_id"`
	// Seq is its place in the application's stream, from 1, in the order billet recorded
	// them: the next page's after.
	Seq  int64     `json:"seq"`
	Data EventData `json:"data"`
}

// EventData is what an event says: ids, closed words and billet's times, each absent when
// the event has none. Never anything a browser's page or its guest wrote.
type EventData struct {
	SessionID string `json:"session_id,omitempty"`
	ContextID string `json:"context_id,omitempty"`
	// ExternalID is the context's external id, the application's own.
	ExternalID string `json:"external_id,omitempty"`
	VersionID  string `json:"version_id,omitempty"`
	ViewID     string `json:"view_id,omitempty"`
	// Mode is a live view's mode, view or input.
	Mode string `json:"mode,omitempty"`
	// State is the session's state when the event was told.
	State string `json:"state,omitempty"`
	// ReleaseReason is why the session's release was asked.
	ReleaseReason string `json:"release_reason,omitempty"`
	// ProbedAt is when a context's sign-in was probed, RFC 3339.
	ProbedAt string `json:"probed_at,omitempty"`
}

// EventList is a page of an application's events, in order.
type EventList struct {
	Events []EventResponse `json:"events" nullable:"false"`
	// Next is the after of the next page: the last event's place, or this page's after when
	// it held none, so a reader asks again with it and misses nothing.
	Next string `json:"next"`
}

func eventRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/events", OperationID: "listEvents",
			Summary:  "The application's events after a place in its stream, in order: what its webhook is sent",
			Response: EventList{}, Parameters: []Parameter{
				{Name: "after", Description: "the place to read after, the last page's next; absent, the start of " +
					"what is kept (a week)", Format: "int64"},
				{Name: "limit", Description: "at most this many, 1 to 200; absent, 100", Format: "int32"},
			}, Refusals: []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var (
	refuseEventsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge takes no applications' keys"}
	refuseEventsUnread = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the application's events could not be read just now; try again"}
)

func (a *API) listEvents(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// NOT OFFERED, TO EVERYONE ALIKE, where the edge takes no application's key.
	if a.events == nil {
		a.writeRefusal(w, refuseEventsNotOffered)

		return
	}

	if refused := RequireApplication(g, webauth.ScopeEventsRead); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	after, limit, refused := eventsPage(r)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	logged, err := a.events.After(r.Context(), g.Principal.ApplicationID, after, limit)
	if err != nil {
		a.writeRefusal(w, refuseEventsUnread)

		return
	}

	out := EventList{Events: make([]EventResponse, 0, len(logged)), Next: strconv.FormatInt(after, 10)}

	for _, e := range logged {
		event, ok := readEvent(e, g.Principal.ApplicationID)
		if !ok {
			// AN EVENT THAT DOES NOT READ ends the page before it: the events before it are
			// answered, with next at the last of them, and the stream is refused only at that
			// event itself, never answered past it.
			if len(out.Events) == 0 {
				a.writeRefusal(w, refuseEventsUnread)

				return
			}

			break
		}

		out.Events = append(out.Events, event)
		out.Next = strconv.FormatInt(e.Seq, 10)
	}

	WriteJSON(w, http.StatusOK, out)
}

// idShape is billet's ids: 32 lower-case hexadecimal digits.
var idShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// typeShape is an event type's: words of billet's, a full stop between two of them.
var typeShape = regexp.MustCompile(`^[a-z][a-z_]{0,31}\.[a-z][a-z_]{0,31}$`)

// readEvent is the body the webhook is sent, as the stream answers it: one JSON object and
// nothing after it, of the application's own at its place, with its row's id and a type of
// the event types' shape. NEITHER A FIELD NOR A TYPE THIS BILLET DOES NOT KNOW IS A
// REFUSAL: a type is answered as it reads, and a field is left out, so an older billet
// serving its stream after a rollback answers what it can rather than holding the stream
// at that event until its retention. Anything else is could-not-tell, never a partial
// event.
func readEvent(e LoggedEvent, applicationID string) (EventResponse, bool) {
	var event EventResponse

	dec := json.NewDecoder(bytes.NewReader(e.Payload))

	if err := dec.Decode(&event); err != nil {
		return EventResponse{}, false
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return EventResponse{}, false
	}

	if event.Seq != e.Seq || event.ApplicationID != applicationID || event.ID != e.ID ||
		!idShape.MatchString(event.ID) || !typeShape.MatchString(event.Type) {
		return EventResponse{}, false
	}

	return event, true
}

// eventsPage reads a page's place and size: after a non-negative place, absent the start;
// limit 1 to eventsListedMost, absent eventsListedDefault.
func eventsPage(r *http.Request) (int64, int, *Refusal) {
	q := r.URL.Query()

	var after int64

	if raw := q.Get("after"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"after is a place in the stream: a page's next, a whole number of 0 or more"}
		}

		after = n
	}

	limit := eventsListedDefault

	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > eventsListedMost {
			return 0, 0, &Refusal{http.StatusBadRequest, CodeBadRequest, "limit is 1 to 200"}
		}

		limit = n
	}

	return after, limit, nil
}
