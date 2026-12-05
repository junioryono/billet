package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeEvents is one application's stream, rendered as the ledger renders it, and what
// asked for it.
type fakeEvents struct {
	mu     sync.Mutex
	stream []api.LoggedEvent
	asked  []string
	err    error
}

func (f *fakeEvents) After(_ context.Context, applicationID string, after int64, limit int) ([]api.LoggedEvent,
	error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, applicationID+" after "+strconv.FormatInt(after, 10)+" limit "+strconv.Itoa(limit))
	if f.err != nil {
		return nil, f.err
	}

	var out []api.LoggedEvent

	for _, e := range f.stream {
		if e.Seq > after && len(out) < limit && applicationID == wsID(7) {
			out = append(out, e)
		}
	}

	return out, nil
}

// rendered is event seq of application wsID(7), as the ledger writes it.
func rendered(t *testing.T, seq int64, typ appevent.Type, data appevent.Data) api.LoggedEvent {
	t.Helper()

	e := appevent.Event{ID: strings.Repeat(strconv.FormatInt(seq%10, 10), 32), Seq: seq, ApplicationID: wsID(7),
		Type: typ, At: now.Add(time.Duration(seq) * time.Second), Data: data}

	body, err := appevent.Render(&e)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	return api.LoggedEvent{Seq: seq, Payload: body}
}

func eventsAPI(t *testing.T, events api.Events) *api.API {
	t.Helper()

	opts := []api.Option{}
	if events != nil {
		opts = append(opts, api.WithEvents(events))
	}

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

func eventList(t *testing.T, body []byte) api.EventList {
	t.Helper()

	var l api.EventList
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("not an event list: %v\n%s", err, body)
	}

	return l
}

// AN APPLICATION READS ITS OWN STREAM, IN ORDER, A PAGE AFTER A PLACE (#1028): by the
// application its key's grant carries and nothing the request says, each page's next the
// last event's place, and a page with nothing new answering its own place again.
func TestAnApplicationReadsItsOwnEventsInOrder(t *testing.T) {
	t.Parallel()

	events := &fakeEvents{}
	for seq := int64(1); seq <= 5; seq++ {
		events.stream = append(events.stream, rendered(t, seq, appevent.SessionStarted,
			appevent.Data{SessionID: wsID(1), State: "running"}))
	}

	a := eventsAPI(t, events)
	key := keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead)

	code, body := get(t, a, key, "/api/v1/events", "/api/v1/events?limit=2&application="+wsID(9))
	if code != http.StatusOK {
		t.Fatalf("the first page: %d %s", code, body)
	}

	page := eventList(t, body)
	if len(page.Events) != 2 || page.Events[0].Seq != 1 || page.Events[1].Seq != 2 || page.Next != "2" ||
		page.Events[0].Data.SessionID != wsID(1) || page.Events[0].Type != "session.started" {
		t.Fatalf("the first page is %+v", page)
	}

	code, body = get(t, a, key, "/api/v1/events", "/api/v1/events?after="+page.Next)
	if page = eventList(t, body); code != http.StatusOK || len(page.Events) != 3 || page.Events[0].Seq != 3 ||
		page.Next != "5" {
		t.Fatalf("the page after 2: %d %+v", code, page)
	}

	code, body = get(t, a, key, "/api/v1/events", "/api/v1/events?after=5")
	if page = eventList(t, body); code != http.StatusOK || len(page.Events) != 0 || page.Next != "5" ||
		!strings.Contains(string(body), `"events":[]`) {
		t.Fatalf("a page with nothing new: %d %s", code, body)
	}

	events.mu.Lock()
	asked := strings.Join(events.asked, "; ")
	events.mu.Unlock()

	if asked != wsID(7)+" after 0 limit 2; "+wsID(7)+" after 2 limit 100; "+wsID(7)+" after 5 limit 100" {
		t.Fatalf("the stream was asked %s", asked)
	}
}

// THE STREAM IS AN APPLICATION'S, read with events:read: a person, a key without the
// scope, a place or a size that is no number in bounds, and an edge that takes no key are
// refused, each before anything is read; a stream that cannot be read is 503.
func TestTheEventsRouteRefusesWhatItMust(t *testing.T) {
	t.Parallel()

	events := &fakeEvents{}
	a := eventsAPI(t, events)
	key := keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead)

	for name, c := range map[string]struct {
		g      *webauth.Grant
		target string
		want   int
	}{
		"a person":                  {person(t, ""), "/api/v1/events", http.StatusForbidden},
		"no scope":                  {keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), "/api/v1/events", http.StatusForbidden},
		"a negative place":          {key, "/api/v1/events?after=-1", http.StatusBadRequest},
		"a place that is no number": {key, "/api/v1/events?after=abc", http.StatusBadRequest},
		"a place too large":         {key, "/api/v1/events?after=99999999999999999999", http.StatusBadRequest},
		"a size of nothing":         {key, "/api/v1/events?limit=0", http.StatusBadRequest},
		"a size too large":          {key, "/api/v1/events?limit=201", http.StatusBadRequest},
	} {
		if code, body := get(t, a, c.g, "/api/v1/events", c.target); code != c.want {
			t.Errorf("%s: %d %s, want %d", name, code, body, c.want)
		}
	}

	events.mu.Lock()
	asked := len(events.asked)
	events.mu.Unlock()

	if asked != 0 {
		t.Fatalf("a refused request read the stream %d times", asked)
	}

	if code, _ := get(t, eventsAPI(t, nil), key, "/api/v1/events", "/api/v1/events"); code != http.StatusNotImplemented {
		t.Errorf("an edge that takes no key: %d", code)
	}

	events.err = errors.New("ledger busy")
	if code, body := get(t, a, key, "/api/v1/events", "/api/v1/events"); code != http.StatusServiceUnavailable ||
		strings.Contains(string(body), "ledger busy") {
		t.Errorf("a stream that could not be read: %d %s", code, body)
	}
}

// AN EVENT THE LOG HOLDS THAT IS NOT ONE BILLET RENDERED, OR ANOTHER APPLICATION'S, IS
// COULD-NOT-TELL, never a partial event or another's.
func TestAnEventBilletDidNotRenderIsNeverAnswered(t *testing.T) {
	t.Parallel()

	for name, stored := range map[string]api.LoggedEvent{
		"a field billet never wrote": {Seq: 1, Payload: []byte(`{"id":"x","type":"session.started","seq":1,` +
			`"application_id":"` + wsID(7) + `","data":{},"guest":"said this"}`)},
		"another place": {Seq: 2, Payload: rendered(t, 1, appevent.SessionStarted, appevent.Data{}).Payload},
		"no JSON":       {Seq: 1, Payload: []byte("guest said this")},
	} {
		a := eventsAPI(t, &fakeEvents{stream: []api.LoggedEvent{stored}})

		code, body := get(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead), "/api/v1/events",
			"/api/v1/events")
		if code != http.StatusServiceUnavailable || strings.Contains(string(body), "said this") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// THE STREAM ANSWERS EACH EVENT AS ITS WEBHOOK IS SENT IT: every field the rendering
// carries is the response's, so the two never say different things.
func TestAnEventIsAnsweredAsItsWebhookIsSentIt(t *testing.T) {
	t.Parallel()

	stored := rendered(t, 3, appevent.ContextNeedsSignIn, appevent.Data{SessionID: wsID(1), ContextID: wsID(2),
		ExternalID: "user-1", VersionID: wsID(3), ViewID: wsID(4), Mode: "input", State: "running",
		ReleaseReason: "explicit", ProbedAt: now})

	a := eventsAPI(t, &fakeEvents{stream: []api.LoggedEvent{stored}})

	code, body := get(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead), "/api/v1/events",
		"/api/v1/events")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}

	page := eventList(t, body)
	if len(page.Events) != 1 {
		t.Fatalf("answered %+v", page)
	}

	again, err := json.Marshal(page.Events[0])
	if err != nil {
		t.Fatal(err)
	}

	if string(again) != string(stored.Payload) {
		t.Fatalf("the stream answered\n%s\nand the webhook is sent\n%s", again, stored.Payload)
	}
}
