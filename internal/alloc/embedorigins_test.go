package alloc

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
)

// AN APPLICATION'S EMBED ORIGINS ARE REPLACED WHOLE AND RECORDED (#1026): the list is
// kept in its one sorted form, read back with the application and as its sessions'
// frame-ancestors, each change an event in the transaction that made it; a list the
// parser refuses writes nothing, and none frames nowhere.
func TestAnApplicationsEmbedOriginsAreReplacedWholeAndRecorded(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); got.EmbedOrigins == nil ||
		len(got.EmbedOrigins) != 0 {
		t.Fatalf("a new application's embed origins read %#v, want an empty list", got.EmbedOrigins)
	}

	// EACH WRITE A SECOND LATER, so the newest event is told apart by its time.
	*r.now = r.now.Add(time.Second)

	set, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://b.example", "https://A.example:8443"},
		"operator ops")
	want := []string{"https://a.example:8443", "https://b.example"}

	if err != nil || !slices.Equal(set, want) {
		t.Fatalf("SetApplicationEmbedOrigins = %q, %v; want %q", set, err, want)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins, want) {
		t.Errorf("the application reads %q, want %q", got.EmbedOrigins, want)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); !slices.Equal(got, want) {
		t.Errorf("the session's embed origins read %q, want its application's %q", got, want)
	}

	events := mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventEmbedOrigins ||
		events[0].Detail != "https://a.example:8443 https://b.example" || events[0].Actor != "operator ops" {
		t.Errorf("the change recorded %+v", events)
	}

	// A REFUSED LIST WRITES NOTHING, and says which origin.
	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://c.example", "http://d.example"},
		"operator ops"); !errors.Is(err, ErrEmbedOrigins) {
		t.Errorf("a list holding an http origin answered %v, want ErrEmbedOrigins", err)
	}

	if got := mustRead[Application](t)(r.a.Application(ctx, r.app.ID)); !slices.Equal(got.EmbedOrigins, want) {
		t.Errorf("a refused list wrote %q", got.EmbedOrigins)
	}

	// NONE REPLACES THEM ALL, and is recorded as none.
	*r.now = r.now.Add(time.Second)

	if set, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, nil, "application "+r.app.ID); err != nil ||
		len(set) != 0 {
		t.Fatalf("clearing the embed origins answered %q, %v", set, err)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); len(got) != 0 {
		t.Errorf("a session of an application with none reads %q", got)
	}

	events = mustRead[[]ApplicationEvent](t)(r.a.ApplicationEvents(ctx, r.app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventEmbedOrigins || events[0].Detail != "none" {
		t.Errorf("the clearing recorded %+v", events)
	}
}

// A REMOVED APPLICATION'S SESSIONS FRAME NOWHERE, and its origins are written no more;
// a session that does not exist, or an id of no session's shape, frames nowhere and is
// never an error.
func TestARemovedApplicationsSessionsFrameNowhere(t *testing.T) {
	r := newViewRig(t)
	ctx := t.Context()

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://a.example"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.RemoveApplication(ctx, r.app.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if got := mustRead[[]string](t)(r.a.BrowserSessionEmbedOrigins(ctx, r.session.ID)); len(got) != 0 {
		t.Errorf("a removed application's session reads embed origins %q", got)
	}

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, r.app.ID, []string{"https://b.example"},
		"operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Errorf("a removed application's embed origins answered %v, want ErrApplicationRemoved", err)
	}

	if _, err := r.a.SetApplicationEmbedOrigins(ctx, "0123456789abcdef0123456789abcdef", nil,
		"operator ops"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("an application never registered answered %v, want ErrApplicationNotFound", err)
	}

	for _, id := range []string{"0123456789abcdef0123456789abcdef", "not a session", ""} {
		if got, err := r.a.BrowserSessionEmbedOrigins(ctx, id); err != nil || got == nil || len(got) != 0 {
			t.Errorf("session %q's embed origins read %#v, %v; want an empty list", id, got, err)
		}
	}
}
