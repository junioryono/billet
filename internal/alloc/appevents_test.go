package alloc

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspace"
)

// told is what an application's log says, in order: each event's type and data as its
// payload renders them.
type told struct {
	Seq  int64
	Type appevent.Type
	Data map[string]string
	Raw  string
}

func eventsOf(t *testing.T, a *Allocator, applicationID string) []told {
	t.Helper()

	logged, err := a.ApplicationEventsAfter(t.Context(), applicationID, 0, 1000)
	if err != nil {
		t.Fatalf("ApplicationEventsAfter: %v", err)
	}

	out := make([]told, 0, len(logged))

	for i, e := range logged {
		var body struct {
			ID            string            `json:"id"`
			Type          appevent.Type     `json:"type"`
			Seq           int64             `json:"seq"`
			ApplicationID string            `json:"application_id"`
			Data          map[string]string `json:"data"`
		}

		if err := json.Unmarshal([]byte(e.Payload), &body); err != nil {
			t.Fatalf("event %d's payload is no JSON: %v", e.Seq, err)
		}

		// THE LOG'S COLUMNS AND THE BODY ARE ONE EVENT, numbered densely from 1.
		if body.ID != e.ID || body.Type != e.Type || body.Seq != e.Seq || body.ApplicationID != applicationID ||
			e.Seq != int64(i+1) {
			t.Fatalf("event %d reads %+v beside its row %+v", i, body, e)
		}

		out = append(out, told{Seq: e.Seq, Type: e.Type, Data: body.Data, Raw: e.Payload})
	}

	return out
}

func typesOf(events []told) []appevent.Type {
	out := make([]appevent.Type, 0, len(events))
	for _, e := range events {
		out = append(out, e.Type)
	}

	return out
}

func sameTypes(got []told, want ...appevent.Type) bool {
	types := typesOf(got)
	if len(types) != len(want) {
		return false
	}

	for i := range want {
		if types[i] != want[i] {
			return false
		}
	}

	return true
}

// computeGone proves s's compute gone, from wherever it is, which ends s.
func computeGone(t *testing.T, a *Allocator, s browser.Session) {
	t.Helper()

	c, err := a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}
}

// A SESSION'S EVENTS ARE TOLD ONCE EACH, IN THE TRANSACTION OF ITS CHANGE (#1028): its
// start, its idle timeout's release (asked again, told nothing more), its end on its
// compute's proof with why it was released; and one that never ran fails, its node's
// words never told.
func TestASessionsEventsAreToldOnceEach(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newBrowserAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, _ := startedSession(t, a, app, g)

	if got := eventsOf(t, a, app.ID); !sameTypes(got, appevent.SessionStarted) ||
		got[0].Data["session_id"] != s.ID || got[0].Data["state"] != "running" {
		t.Fatalf("a started session told %+v", got)
	}

	// NOT YET IDLE, NOTHING TOLD.
	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseIdleTimeout, "controller"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := eventsOf(t, a, app.ID); len(got) != 1 {
		t.Fatalf("an idle timeout not yet due told %v", typesOf(got))
	}

	now = now.Add(6 * time.Minute)

	for range 2 {
		if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseIdleTimeout, "controller"); err != nil {
			t.Fatalf("RequestBrowserRelease: %v", err)
		}
	}

	got := eventsOf(t, a, app.ID)
	if !sameTypes(got, appevent.SessionStarted, appevent.SessionIdleTimeout) ||
		got[1].Data["release_reason"] != "idle_timeout" || got[1].Data["state"] != "releasing" {
		t.Fatalf("an idle timeout asked twice told %+v", got)
	}

	computeGone(t, a, sessionOf(t, a, s.ID))
	computeGone(t, a, sessionOf(t, a, s.ID))

	got = eventsOf(t, a, app.ID)
	if !sameTypes(got, appevent.SessionStarted, appevent.SessionIdleTimeout, appevent.SessionEnded) ||
		got[2].Data["state"] != "released" || got[2].Data["release_reason"] != "idle_timeout" {
		t.Fatalf("a session proved gone told %+v", got)
	}

	// ONE THAT NEVER RAN FAILED, and what its node answered is not told.
	failed, c, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.MarkComputeRefused(t.Context(), c.ID, c.Epoch, "guest said: the engine is too old", true); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	got = eventsOf(t, a, app.ID)
	if len(got) != 4 || got[3].Type != appevent.SessionFailed || got[3].Data["session_id"] != failed.ID ||
		got[3].Data["state"] != "failed" || strings.Contains(got[3].Raw, "guest said") {
		t.Fatalf("a session that never ran told %+v", got)
	}

	if sessionOf(t, a, failed.ID).Detail == "" {
		t.Fatal("the failed session records no detail, so the test proves nothing about it")
	}

	// NO WEBHOOK, NOTHING OWED.
	if counts, err := a.WebhookDeliveryCounts(t.Context(), app.ID); err != nil || len(counts) != 0 {
		t.Fatalf("an application with no webhook is owed %v, %v", counts, err)
	}
}

// A CONTEXT'S EVENTS ARE TOLD ONCE EACH: its save made ready, a save lost by a session
// that ran (once, however many paths find the loss), never one by a session that never
// ran, and its deletion; each with the context's external id and never why a save failed.
func TestAContextsEventsAreToldOnceEach(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	first := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v1 := savedVersion(t, a, first, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v1.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v1.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady again: %v", err)
	}

	endedSession(t, a, first)

	got := eventsOf(t, a, app.ID)
	if !sameTypes(got, appevent.SessionStarted, appevent.ContextSaved, appevent.SessionEnded) {
		t.Fatalf("a save made ready twice told %v", typesOf(got))
	}

	if saved := got[1]; saved.Data["context_id"] != c.ID || saved.Data["version_id"] != v1.ID ||
		saved.Data["session_id"] != first.ID || saved.Data["external_id"] != "user-1" {
		t.Fatalf("a save made ready told %+v", saved)
	}

	before := len(got)

	// A SAVE LOST BY A SESSION THAT RAN, through the version's failure and then its
	// compute's proof: told once.
	second := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v2 := savedVersion(t, a, second, dk.ID)

	if err := a.FailContextVersion(t.Context(), v2.ID, "the store said: guest said no"); err != nil {
		t.Fatalf("FailContextVersion: %v", err)
	}

	if err := a.ReleasedWithoutSave(t.Context(), second.ID, "asked again"); err != nil {
		t.Fatalf("ReleasedWithoutSave: %v", err)
	}

	endedSession(t, a, second)

	got = eventsOf(t, a, app.ID)[before:]
	if !sameTypes(got, appevent.SessionStarted, appevent.ContextSaveFailed, appevent.SessionEnded) ||
		got[1].Data["version_id"] != v2.ID || got[1].Data["external_id"] != "user-1" ||
		strings.Contains(got[1].Raw, "guest said") {
		t.Fatalf("a lost save told %+v", got)
	}

	before += len(got)

	// A PERSISTING SESSION THAT NEVER RAN HAD NO PROFILE TO LOSE, and tells no lost save.
	third, cmp, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.MarkComputeRefused(t.Context(), cmp.ID, cmp.Epoch, "nothing", true); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if got := eventsOf(t, a, app.ID)[before:]; !sameTypes(got, appevent.SessionFailed) ||
		got[0].Data["session_id"] != third.ID {
		t.Fatalf("a persisting session that never ran told %+v", got)
	}

	before++

	if _, err := a.DeleteBrowserContextOf(t.Context(), app.ID, c.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContextOf: %v", err)
	}

	if got := eventsOf(t, a, app.ID)[before:]; !sameTypes(got, appevent.ContextDeleted) ||
		got[0].Data["context_id"] != c.ID || got[0].Data["external_id"] != "user-1" {
		t.Fatalf("a deletion told %+v", got)
	}
}

// A SESSION RELEASED WITHOUT A SAVE IT NEVER BEGAN, ONE THAT RAN, IS TOLD ITS LOSS once,
// with no version, and its end after it tells nothing more about the save.
func TestASaveNeverBegunIsToldLostOnce(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-2")

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	for range 2 {
		if err := a.ReleasedWithoutSave(t.Context(), s.ID, "contexts are not kept"); err != nil {
			t.Fatalf("ReleasedWithoutSave: %v", err)
		}
	}

	endedSession(t, a, s)

	got := eventsOf(t, a, app.ID)
	if !sameTypes(got, appevent.SessionStarted, appevent.ContextSaveFailed, appevent.SessionEnded) ||
		got[1].Data["version_id"] != "" || got[1].Data["context_id"] != c.ID {
		t.Fatalf("a save never begun told %+v", got)
	}
}

// A SESSION WHOSE COMPUTE ENDED BEFORE ITS SAVE WAS KEPT, one that ran, is told its loss
// once, from its compute's proof alone.
func TestASaveLostWithItsComputeIsToldOnce(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-3")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	endedSession(t, a, s)

	got := eventsOf(t, a, app.ID)
	if !sameTypes(got, appevent.SessionStarted, appevent.ContextSaveFailed, appevent.SessionEnded) ||
		got[1].Data["version_id"] != v.ID {
		t.Fatalf("a save lost with its compute told %+v", got)
	}
}

// A LIVE VIEW'S OPEN IS TOLD ONLY ONCE IT OPENED: its admission, of a token refused
// (another session's, revoked), a session not running where its stream opened, or one
// admitted, records and tells nothing; the edge's record of the open tells one event a
// token.
func TestALiveViewsOpenIsToldOnlyOnceItOpened(t *testing.T) {
	// EACH REFUSAL, against a real ledger: it answers its sentinel, records no use and tells
	// nothing.
	for name, c := range map[string]struct {
		turn func(r *viewRig, v browser.LiveView)
		open func(r *viewRig, v browser.LiveView) error
		want error
	}{
		"another application's stream": {open: func(r *viewRig, v browser.LiveView) error {
			_, err := r.a.AdmitBrowserView(t.Context(), strings.Repeat("6", 32), v.ID, r.session.ID, r.compute.ID)

			return err
		}, want: ErrBrowserLiveViewNotFound},
		"another session": {open: func(r *viewRig, v browser.LiveView) error {
			_, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, v.ID, strings.Repeat("9", 32), r.compute.ID)

			return err
		}, want: ErrBrowserLiveViewNotFound},
		"another compute": {open: func(r *viewRig, v browser.LiveView) error {
			_, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, v.ID, r.session.ID, strings.Repeat("8", 32))

			return err
		}, want: ErrBrowserViewNotRunning},
		"no such token": {open: func(r *viewRig, _ browser.LiveView) error {
			_, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, strings.Repeat("7", 32), r.session.ID, r.compute.ID)

			return err
		}, want: ErrBrowserLiveViewNotFound},
		"the token revoked": {turn: func(r *viewRig, v browser.LiveView) {
			if _, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, r.app.ID, r.key.ID, "application"); err != nil {
				t.Fatalf("RevokeBrowserLiveView: %v", err)
			}
		}, want: ErrBrowserLiveViewNotFound},
		"the token expired": {turn: func(r *viewRig, _ browser.LiveView) {
			*r.now = r.now.Add(browser.DefaultViewTTL)
		}, want: ErrBrowserLiveViewNotFound},
		"its key revoked": {turn: func(r *viewRig, _ browser.LiveView) {
			if _, err := r.a.RevokeApplicationKey(t.Context(), r.key.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
				t.Fatalf("RevokeApplicationKey: %v", err)
			}
		}, want: ErrBrowserLiveViewNotFound},
		"its application removed": {turn: func(r *viewRig, _ browser.LiveView) {
			if _, err := r.a.RemoveApplication(t.Context(), r.app.ID, "operator ops"); err != nil {
				t.Fatalf("RemoveApplication: %v", err)
			}
		}, want: ErrBrowserLiveViewNotFound},
		"its session asked to release": {turn: func(r *viewRig, _ browser.LiveView) {
			if err := r.a.RequestBrowserRelease(t.Context(), r.session.ID, browser.ReleaseExplicit,
				"application"); err != nil {
				t.Fatalf("RequestBrowserRelease: %v", err)
			}
		}, want: ErrBrowserViewNotRunning},
	} {
		r := newViewRig(t)

		v, err := r.mint(t, hashOf("view-1"), browser.ViewInput)
		if err != nil {
			t.Fatalf("%s: mint: %v", name, err)
		}

		if c.turn != nil {
			c.turn(r, v)
		}

		before := len(eventsOf(t, r.a, r.app.ID))
		lastUse := sessionOf(t, r.a, r.session.ID).LastActivity

		*r.now = r.now.Add(time.Second)

		open := c.open
		if open == nil {
			open = func(r *viewRig, v browser.LiveView) error {
				_, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, v.ID, r.session.ID, r.compute.ID)

				return err
			}
		}

		if err := wantErr(open(r, v), c.want); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		if got := eventsOf(t, r.a, r.app.ID); len(got) != before {
			t.Errorf("%s: a refused open told %v", name, typesOf(got[before:]))
		}

		if use := sessionOf(t, r.a, r.session.ID).LastActivity; !use.Equal(lastUse) {
			t.Errorf("%s: a refused open recorded a use at %v", name, use)
		}
	}

	// ADMITTED: nothing recorded and nothing told until the edge records the view open.
	r := newViewRig(t)

	v, err := r.mint(t, hashOf("view-1"), browser.ViewInput)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	before := len(eventsOf(t, r.a, r.app.ID))

	*r.now = r.now.Add(time.Second)

	s, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, v.ID, r.session.ID, r.compute.ID)
	if err != nil || s.ID != r.session.ID || s.State != browser.StateRunning {
		t.Fatalf("the open answered %+v, %v", s, err)
	}

	if got := eventsOf(t, r.a, r.app.ID)[before:]; len(got) != 0 {
		t.Fatalf("an admission the edge has not opened told %v", typesOf(got))
	}

	// ANOTHER APPLICATION'S RECORD OF IT IS REFUSED, and records nothing.
	if err := wantErr(r.a.MarkBrowserViewOpened(t.Context(), strings.Repeat("6", 32), v.ID),
		ErrBrowserLiveViewNotFound); err != nil {
		t.Errorf("another application's record: %v", err)
	}

	if got := eventsOf(t, r.a, r.app.ID)[before:]; len(got) != 0 {
		t.Fatalf("another application's record told %v", typesOf(got))
	}

	// OPENED: told once, however often its viewer reopens.
	for i := range 3 {
		if err := r.a.MarkBrowserViewOpened(t.Context(), r.app.ID, v.ID); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}

	got := eventsOf(t, r.a, r.app.ID)[before:]
	if !sameTypes(got, appevent.LiveViewOpened) || got[0].Data["view_id"] != v.ID ||
		got[0].Data["session_id"] != r.session.ID || got[0].Data["mode"] != "input" {
		t.Fatalf("a token opened three times told %+v", got)
	}

	// ANOTHER TOKEN'S FIRST OPEN IS TOLD ON ITS OWN.
	other, err := r.mint(t, hashOf("view-2"), browser.ViewWatch)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	if err := r.a.MarkBrowserViewOpened(t.Context(), r.app.ID, other.ID); err != nil {
		t.Fatalf("the second token's record: %v", err)
	}

	if got := eventsOf(t, r.a, r.app.ID)[before:]; len(got) != 2 || got[1].Data["view_id"] != other.ID ||
		got[1].Data["mode"] != "view" {
		t.Fatalf("a second token's open told %+v", got)
	}
}

func wantErr(err, want error) error {
	if errors.Is(err, want) {
		return nil
	}

	return errors.New("answered " + errText(err) + ", not " + want.Error())
}

func errText(err error) string {
	if err == nil {
		return "nil"
	}

	return err.Error()
}

// webhookKey records app's webhook data key under the ledger's current key, as the control
// plane does.
func webhookKey(t *testing.T, a *Allocator, ring sealing.Ring, keyID, applicationID string) (DataKey, error) {
	t.Helper()

	id, err := sealing.NewID()
	if err != nil {
		t.Fatal(err)
	}

	p := DataKey{ID: id, Domain: applicationWebhooksDomain, Owner: applicationID, KeyID: keyID}

	if p.Wrapped, err = ring.WrapNewDataKey(t.Context(), sealing.DataKeyPlace{
		Domain: sealing.DomainApplicationWebhooks, Owner: applicationID, DataKeyID: id, KeyID: keyID}); err != nil {
		t.Fatalf("wrap: %v", err)
	}

	return a.RecordApplicationWebhookDataKey(t.Context(), applicationID, p)
}

// THE DOMAIN ALLOC SPELLS IS SEALING'S.
func TestTheWebhooksDomainIsSealingsOwn(t *testing.T) {
	if applicationWebhooksDomain != string(sealing.DomainApplicationWebhooks) ||
		!sealing.DomainApplicationWebhooks.Valid() {
		t.Fatalf("alloc spells the webhooks' domain %q, and sealing %q", applicationWebhooksDomain,
			sealing.DomainApplicationWebhooks)
	}
}

// AN APPLICATION'S WEBHOOK IS OWED EVERY EVENT TOLD WHILE IT IS SET, AND ONLY THOSE: its
// data key is recorded only while the application stands, its values only under that key
// and at the version they were prepared from, and its removal shreds the key, gives up on
// what it was owed and owes nothing after.
func TestAWebhookIsOwedTheEventsToldWhileItIsSet(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	startedSession(t, a, app, g)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatalf("RecordApplicationWebhookDataKey: %v", err)
	}

	set := SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID, SealedURL: "sealed-url", SealedSecret: "sealed-1"}

	// SEALED UNDER ANOTHER KEY, or prepared from a version that is not the webhook's, it is
	// not recorded.
	for name, c := range map[string]struct {
		w    SealedWebhook
		want error
	}{
		"another key": {SealedWebhook{ApplicationID: app.ID, DataKeyID: strings.Repeat("ab", 16), SealedURL: "u",
			SealedSecret: "s"}, ErrWebhookMoved},
		"not yet at one": {SealedWebhook{ApplicationID: app.ID, PriorVersion: 1, DataKeyID: dk.ID, SealedURL: "u",
			SealedSecret: "s"}, ErrWebhookMoved},
		"prior unbounded": {SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID, SealedURL: "u", SealedSecret: "s",
			SealedPriorSecret: "p"}, ErrWebhookRefused},
	} {
		if _, err := a.PutApplicationWebhook(t.Context(), c.w, WebhookSet, "operator ops"); !errors.Is(err, c.want) {
			t.Errorf("%s: answered %v, want %v", name, err, c.want)
		}
	}

	// THE GENERIC DATA KEY PATH NEVER MAKES A WEBHOOK'S, which only its own path makes while
	// the application stands.
	if _, err := a.RecordDataKey(t.Context(), DataKey{ID: strings.Repeat("cd", 16), Domain: applicationWebhooksDomain,
		Owner: app.ID, KeyID: keyID, Wrapped: "w"}); !errors.Is(err, ErrSealingKeyRefused) {
		t.Errorf("RecordDataKey of a webhook's data key = %v", err)
	}

	version, err := a.PutApplicationWebhook(t.Context(), set, WebhookSet, "operator ops")
	if err != nil || version != 1 {
		t.Fatalf("PutApplicationWebhook: %d, %v", version, err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), set, WebhookSet, "operator ops"); !errors.Is(err, ErrWebhookMoved) {
		t.Fatalf("a set prepared from no webhook, beside one, = %v", err)
	}

	rotated := set
	rotated.PriorVersion, rotated.SealedSecret, rotated.SealedPriorSecret = 1, "sealed-2", "sealed-1"
	rotated.PriorUntil = time.Now().Add(time.Hour)

	if version, err := a.PutApplicationWebhook(t.Context(), rotated, WebhookRotate, "operator ops"); err != nil ||
		version != 2 {
		t.Fatalf("a rotation: %d, %v", version, err)
	}

	w, err := a.ReadApplicationWebhook(t.Context(), app.ID)
	if err != nil || w.Version != 2 || w.SealedSecret != "sealed-2" || w.SealedPriorSecret != "sealed-1" ||
		w.PriorUntil.IsZero() {
		t.Fatalf("the webhook reads %+v, %v", w, err)
	}

	// THE START BEFORE THE WEBHOOK IS OWED NOTHING; THE ONE AFTER IS.
	s, _ := startedSession(t, a, app, g)

	due, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(time.Minute), 10)
	if err != nil || len(due) != 1 || due[0].Seq != 2 || !strings.Contains(due[0].Payload, s.ID) {
		t.Fatalf("owed %+v, %v; want the second start alone", due, err)
	}

	owed, err := a.ApplicationsOwedDeliveries(t.Context(), time.Now().Add(time.Minute), 10)
	if err != nil || len(owed) != 1 || owed[0] != app.ID {
		t.Fatalf("applications owed %v, %v", owed, err)
	}

	// A TRY OF A WEBHOOK REPLACED SINCE CHANGES NOTHING: its answer is not the standing one's.
	stale := WebhookTry{ApplicationID: app.ID, Version: 1, DataKeyID: dk.ID}
	try := WebhookTry{ApplicationID: app.ID, Version: 2, DataKeyID: dk.ID}

	if n, err := a.RetryWebhookDeliveries(t.Context(), stale, time.Now().Add(time.Minute), time.Now().Add(time.Hour),
		"it timed out", 10); err != nil || n != 0 {
		t.Fatalf("a stale try: %d, %v", n, err)
	}

	if ended, err := a.SettleWebhookDelivery(t.Context(), stale, due[0].EventID, true, ""); err != nil || ended {
		t.Fatalf("a stale try's answer settled it: %v, %v", ended, err)
	}

	if again, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(time.Minute), 10); err != nil ||
		len(again) != 1 || again[0].Attempts != 0 {
		t.Fatalf("after a stale try: %+v, %v", again, err)
	}

	// A FAILED TRY IS OWED AGAIN AT ITS WAIT, and a settled one never again.
	if _, err := a.RetryWebhookDeliveries(t.Context(), try, time.Now().Add(time.Minute), time.Now().Add(time.Hour),
		"it timed out", 10); err != nil {
		t.Fatalf("RetryWebhookDeliveries: %v", err)
	}

	if again, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(time.Minute), 10); err != nil ||
		len(again) != 0 {
		t.Fatalf("a delivery waiting is owed now: %+v, %v", again, err)
	}

	later, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(2*time.Hour), 10)
	if err != nil || len(later) != 1 || later[0].Attempts != 1 {
		t.Fatalf("after its wait: %+v, %v", later, err)
	}

	if ended, err := a.SettleWebhookDelivery(t.Context(), try, later[0].EventID, true, ""); err != nil || !ended {
		t.Fatalf("SettleWebhookDelivery: %v, %v", ended, err)
	}

	// SETTLED ONCE: a retry, a failure or a give-up recorded after it changes nothing.
	if _, err := a.RetryWebhookDeliveries(t.Context(), try, time.Now().Add(3*time.Hour), time.Now(), "late",
		10); err != nil {
		t.Fatalf("RetryWebhookDeliveries: %v", err)
	}

	if ended, err := a.SettleWebhookDelivery(t.Context(), try, later[0].EventID, false, "late"); err != nil || ended {
		t.Fatalf("SettleWebhookDelivery: %v, %v", ended, err)
	}

	if err := a.GiveUpWebhookDelivery(t.Context(), later[0].EventID, "late"); err != nil {
		t.Fatalf("GiveUpWebhookDelivery: %v", err)
	}

	d, err := a.WebhookDeliveryOf(t.Context(), later[0].EventID)
	if err != nil || d.State != DeliveryDelivered || d.Attempts != 2 || d.LastError != "" {
		t.Fatalf("a delivered delivery reads %+v, %v", d, err)
	}

	// REMOVED: the key shredded, what is owed given up on, and nothing owed after.
	if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("QueueWebhookTest: %v", err)
	}

	removed, err := a.RemoveApplicationWebhook(t.Context(), app.ID, "operator ops")
	if err != nil || !removed {
		t.Fatalf("RemoveApplicationWebhook: %v, %v", removed, err)
	}

	if _, err := a.ExistingDataKey(t.Context(), applicationWebhooksDomain, app.ID); !errors.Is(err, ErrNoDataKey) {
		t.Fatalf("a removed webhook's data key reads %v", err)
	}

	counts, err := a.WebhookDeliveryCounts(t.Context(), app.ID)
	if err != nil || counts[DeliveryPending] != 0 || counts[DeliveryFailed] != 1 || counts[DeliveryDelivered] != 1 {
		t.Fatalf("after the removal the deliveries are %v, %v", counts, err)
	}

	failed, err := a.FailedWebhookDeliveries(t.Context(), app.ID, 10)
	if err != nil || len(failed) != 1 || failed[0].EventType != appevent.WebhookTest ||
		failed[0].LastError != "its webhook was removed" {
		t.Fatalf("the failed deliveries are %+v, %v", failed, err)
	}

	if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); !errors.Is(err,
		ErrApplicationWebhookNotFound) {
		t.Fatalf("a test with no webhook = %v", err)
	}

	startedSession(t, a, app, g)

	if counts, err := a.WebhookDeliveryCounts(t.Context(), app.ID); err != nil || counts[DeliveryPending] != 0 {
		t.Fatalf("an event after the removal is owed: %v, %v", counts, err)
	}
}

// A REMOVED APPLICATION NEVER HAS A WEBHOOK DATA KEY AGAIN, nor a webhook, and its removal
// shreds the key it had and gives up on what its webhook was owed.
func TestARemovedApplicationKeepsNoWebhook(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatalf("RecordApplicationWebhookDataKey: %v", err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "u", SealedSecret: "s"}, WebhookSet, "operator ops"); err != nil {
		t.Fatalf("PutApplicationWebhook: %v", err)
	}

	if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("QueueWebhookTest: %v", err)
	}

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	if _, err := a.ReadApplicationWebhook(t.Context(), app.ID); !errors.Is(err, ErrApplicationWebhookNotFound) {
		t.Fatalf("a removed application's webhook reads %v", err)
	}

	if counts, err := a.WebhookDeliveryCounts(t.Context(), app.ID); err != nil || counts[DeliveryPending] != 0 ||
		counts[DeliveryFailed] != 1 {
		t.Fatalf("a removed application's deliveries are %v, %v", counts, err)
	}

	if _, err := webhookKey(t, a, ring, keyID, app.ID); !errors.Is(err, ErrApplicationRemoved) {
		t.Fatalf("a data key for a removed application = %v", err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "u", SealedSecret: "s"}, WebhookSet, "operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Fatalf("a webhook for a removed application = %v", err)
	}

	// TOLD NOTHING ONCE REMOVED.
	if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Fatalf("a test of a removed application = %v", err)
	}
}

// AN APPLICATION'S STREAM IS NUMBERED DENSELY IN THE ORDER ITS EVENTS COMMITTED, however
// many tell at once, and its counter outlives the log's retention: a quiet week that
// emptied the log does not start it again at 1. An event whose delivery is owed is kept.
func TestTheStreamIsDenseAndOutlivesItsLog(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatalf("RecordApplicationWebhookDataKey: %v", err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "u", SealedSecret: "s"}, WebhookSet, "operator ops"); err != nil {
		t.Fatalf("PutApplicationWebhook: %v", err)
	}

	const told = 20

	var wg sync.WaitGroup

	for range told {
		wg.Go(func() {
			if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
				t.Errorf("QueueWebhookTest: %v", err)
			}
		})
	}

	wg.Wait()

	// eventsOf FAILS ON ANY GAP OR REPEAT.
	if got := eventsOf(t, a, app.ID); len(got) != told {
		t.Fatalf("%d told, %d in the log", told, len(got))
	}

	page, err := a.ApplicationEventsAfter(t.Context(), app.ID, 15, 3)
	if err != nil || len(page) != 3 || page[0].Seq != 16 || page[2].Seq != 18 {
		t.Fatalf("the page after 15 is %+v, %v", page, err)
	}

	// SETTLE ALL BUT ONE, THEN FORGET EVERYTHING OLDER THAN AN HOUR AHEAD.
	due, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(time.Minute), told)
	if err != nil || len(due) != told {
		t.Fatalf("owed %d, %v", len(due), err)
	}

	for _, d := range due[1:] {
		if err := a.GiveUpWebhookDelivery(t.Context(), d.EventID, "test"); err != nil {
			t.Fatal(err)
		}
	}

	// NOTHING NEWER THAN THE CUTOFF IS FORGOTTEN.
	if n, err := a.ForgetApplicationEventsBefore(t.Context(), time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("a cutoff an hour ago forgot %d events, %v", n, err)
	}

	if n, err := a.ForgetWebhookDeliveriesBefore(t.Context(), time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("a cutoff an hour ago forgot %d deliveries, %v", n, err)
	}

	forgot, err := a.ForgetApplicationEventsBefore(t.Context(), time.Now().Add(time.Hour))
	if err != nil || forgot != told-1 {
		t.Fatalf("forgot %d events, %v; want every one but the one still owed", forgot, err)
	}

	if n, err := a.ForgetWebhookDeliveriesBefore(t.Context(), time.Now().Add(time.Hour)); err != nil || n != told-1 {
		t.Fatalf("forgot %d deliveries, %v", n, err)
	}

	left, err := a.ApplicationEventsAfter(t.Context(), app.ID, 0, 100)
	if err != nil || len(left) != 1 || left[0].ID != due[0].EventID {
		t.Fatalf("the log keeps %+v, %v; want the event still owed", left, err)
	}

	if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	after, err := a.ApplicationEventsAfter(t.Context(), app.ID, told, 10)
	if err != nil || len(after) != 1 || after[0].Seq != told+1 {
		t.Fatalf("the event after the retention is %+v, %v; want place %d", after, err, told+1)
	}
}

// WHAT A WEBHOOK IS OWED COMES DUE IN ITS STREAM'S ORDER, whatever its events' ids.
func TestDeliveriesComeDueInTheStreamsOrder(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatalf("RecordApplicationWebhookDataKey: %v", err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "u", SealedSecret: "s"}, WebhookSet, "operator ops"); err != nil {
		t.Fatalf("PutApplicationWebhook: %v", err)
	}

	for range 12 {
		if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
			t.Fatal(err)
		}
	}

	due, err := a.DueWebhookDeliveries(t.Context(), app.ID, time.Now().Add(time.Minute), 100)
	if err != nil || len(due) != 12 {
		t.Fatalf("owed %d, %v", len(due), err)
	}

	for i := range due {
		if due[i].Seq != int64(i+1) {
			t.Fatalf("delivery %d is the event at %d; want the stream's order", i, due[i].Seq)
		}
	}
}

// A REMOVED APPLICATION IS TOLD NOTHING: its session's end, proved after its removal,
// writes no event, by the application's own guard on its stream's counter.
func TestARemovedApplicationIsToldNothing(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, _ := startedSession(t, a, app, g)
	before := len(eventsOf(t, a, app.ID))

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	computeGone(t, a, sessionOf(t, a, s.ID))

	if got := sessionOf(t, a, s.ID); got.State != browser.StateReleased {
		t.Fatalf("the session reads %s, not released, so the test proves nothing", got.State)
	}

	if got := eventsOf(t, a, app.ID); len(got) != before {
		t.Fatalf("a removed application was told %v", typesOf(got[before:]))
	}
}

// A FAILED TRY IS COUNTED AGAINST EVERYTHING ITS WEBHOOK IS OWED NOW, moving each to its
// wait, and what reaches its last try is given up on together, what is short of it kept.
func TestAFailedTryCountsAgainstEverythingItsWebhookIsOwed(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatalf("RecordApplicationWebhookDataKey: %v", err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "u", SealedSecret: "s"}, WebhookSet, "operator ops"); err != nil {
		t.Fatalf("PutApplicationWebhook: %v", err)
	}

	for range 3 {
		if _, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops"); err != nil {
			t.Fatal(err)
		}
	}

	try := WebhookTry{ApplicationID: app.ID, Version: 1, DataKeyID: dk.ID}
	now := time.Now().Add(time.Minute)

	if n, err := a.RetryWebhookDeliveries(t.Context(), try, now, now.Add(time.Hour), "it timed out", 2); err != nil ||
		n != 0 {
		t.Fatalf("the first failed try gave up on %d, %v", n, err)
	}

	if due, err := a.DueWebhookDeliveries(t.Context(), app.ID, now, 10); err != nil || len(due) != 0 {
		t.Fatalf("after a failed try, owed now: %+v, %v", due, err)
	}

	later, err := a.DueWebhookDeliveries(t.Context(), app.ID, now.Add(time.Hour), 10)
	if err != nil || len(later) != 3 {
		t.Fatalf("after its wait: %+v, %v", later, err)
	}

	for _, d := range later {
		if d.Attempts != 1 {
			t.Fatalf("a delivery owed when its webhook failed reads %d tries", d.Attempts)
		}
	}

	// ONE TOLD SINCE IS OWED TOO, and the try counts against it, short of its last.
	fresh, err := a.QueueWebhookTest(t.Context(), app.ID, "operator ops")
	if err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Hour)

	if n, err := a.RetryWebhookDeliveries(t.Context(), try, now, now.Add(time.Hour), "it timed out", 2); err != nil ||
		n != 3 {
		t.Fatalf("the last try gave up on %d, %v; want the three it was the last of", n, err)
	}

	for _, d := range later {
		got, err := a.WebhookDeliveryOf(t.Context(), d.EventID)
		if err != nil || got.State != DeliveryFailed || got.Attempts != 2 || got.LastError != "it timed out" {
			t.Errorf("a spent delivery reads %+v, %v", got, err)
		}
	}

	if got, err := a.WebhookDeliveryOf(t.Context(), fresh); err != nil || got.State != DeliveryPending ||
		got.Attempts != 1 {
		t.Errorf("a delivery told before the last try reads %+v, %v", got, err)
	}
}

// A RELEASE FOR ANY TIMEOUT BUT IDLENESS TELLS NO IDLE TIMEOUT: a session past both its
// idle bound and its deadline, released for its deadline, is recorded releasing for that
// and told nothing until its end.
func TestOnlyAnIdleReleaseIsToldAsOne(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newBrowserAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	s, _ := startedSession(t, a, app, g)
	if s.Deadline.IsZero() {
		t.Fatal("the session has no deadline, so the test proves nothing")
	}

	now = s.Deadline.Add(time.Hour)

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseAbsoluteTimeout, "controller"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.State != browser.StateReleasing ||
		got.Reason != browser.ReleaseAbsoluteTimeout {
		t.Fatalf("the session reads %s for %s, so the test proves nothing", got.State, got.Reason)
	}

	if got := eventsOf(t, a, app.ID); !sameTypes(got, appevent.SessionStarted) {
		t.Fatalf("a release for its deadline told %v", typesOf(got))
	}
}

// A PERSISTING SESSION RELEASED WITHOUT ITS SAVE BEFORE IT EVER STARTED HAD NO PROFILE TO
// LOSE, and tells no lost save.
func TestASaveLostBeforeItsSessionStartedIsNotTold(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-4")

	s, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.ReleasedWithoutSave(t.Context(), s.ID, "contexts are not kept"); err != nil {
		t.Fatalf("ReleasedWithoutSave: %v", err)
	}

	if got := sessionOf(t, a, s.ID); got.Persist {
		t.Fatalf("the session still persists, so the test proves nothing: %+v", got)
	}

	if got := eventsOf(t, a, app.ID); len(got) != 0 {
		t.Fatalf("a session that never started told %v", typesOf(got))
	}
}
