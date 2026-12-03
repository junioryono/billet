package guestbrowser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// recordedCall is one command a hub sent.
type recordedCall struct {
	session string
	method  string
	params  any
}

// fakeCaller records every command and answers with what fail and results name; a
// command named in hold waits for its channel before answering.
type fakeCaller struct {
	mu      sync.Mutex
	calls   []recordedCall
	fail    map[string]error
	results map[string]func(session string) string
	hold    map[string]chan struct{}
	started chan string
}

func (f *fakeCaller) Call(_ context.Context, session, method string, params, result any) error {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{session: session, method: method, params: params})
	gate := f.hold[method]
	started := f.started
	err := f.fail[method]
	answer, answered := f.results[method]
	f.mu.Unlock()

	if gate != nil {
		if started != nil {
			started <- method
		}

		<-gate
	}

	if err != nil {
		return err
	}

	if answered && result != nil {
		return json.Unmarshal([]byte(answer(session)), result)
	}

	return nil
}

// CallIf is Call for a command sent only if still holds when it is written: a gate on
// its method stands for the wait for the writer's turn, and still is asked after it, as
// the real connection asks it.
func (f *fakeCaller) CallIf(ctx context.Context, still func() bool, session, method string, params, result any) error {
	f.mu.Lock()
	gate := f.hold[method]
	started := f.started
	f.mu.Unlock()

	if gate != nil {
		if started != nil {
			started <- method
		}

		<-gate
	}

	if still != nil && !still() {
		return errCDPNotSent
	}

	f.mu.Lock()
	delete(f.hold, method)
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		if gate != nil {
			f.hold[method] = gate
		}
		f.mu.Unlock()
	}()

	return f.Call(ctx, session, method, params, result)
}

// callsOf is the sessions method was called in.
func (f *fakeCaller) callsOf(method string) []string { return f.of(method) }

func (f *fakeCaller) answer(method string, a func(session string) string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.results == nil {
		f.results = map[string]func(string) string{}
	}

	f.results[method] = a
}

// of is the calls of method, by session.
func (f *fakeCaller) of(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var sessions []string

	for _, c := range f.calls {
		if c.method == method {
			sessions = append(sessions, c.session)
		}
	}

	return sessions
}

// texts is the text of every Input.insertText sent.
func (f *fakeCaller) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var texts []string

	for _, c := range f.calls {
		if c.method == "Input.insertText" {
			if p, ok := c.params.(map[string]any); ok {
				texts = append(texts, fmt.Sprint(p["text"]))
			}
		}
	}

	return texts
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// drained is what a viewer had waiting: its kinds in the order drained, and each
// payload.
type drained struct {
	kinds    []byte
	payloads [][]byte
}

func (d drained) last(kind byte) ([]byte, bool) {
	for i := len(d.kinds) - 1; i >= 0; i-- {
		if d.kinds[i] == kind {
			return d.payloads[i], true
		}
	}

	return nil, false
}

// drain takes everything waiting for v: what must arrive, then its latest pages and
// focus.
func drain(v *viewer) drained {
	var d drained

	take := func(ch chan []byte) bool {
		select {
		case m := <-ch:
			d.kinds = append(d.kinds, m[0])
			d.payloads = append(d.payloads, m[5:])

			return true
		default:
			return false
		}
	}

	for take(v.ctrl) {
	}

	take(v.pages)
	take(v.focus)

	return d
}

// show is a frame of session's page sent, as Chrome sends one once its document is
// drawn: from then its document takes input.
func show(t *testing.T, ctx context.Context, h *hub, session string) {
	t.Helper()

	h.onFrame(ctx, session, frameParams(t, []byte("drawn"), 99), h.docOf(session))

	h.mu.Lock()
	defer h.mu.Unlock()

	if p, ok := h.castingLocked(); !ok || p.session != session || !p.shown {
		t.Fatalf("a frame of %s was not shown: the cast is %q", session, h.casting)
	}
}

// frameOf is the frame waiting for v, if one is.
func frameOf(v *viewer) ([]byte, bool) {
	select {
	case m := <-v.frame:
		return m, true
	default:
		return nil, false
	}
}

// startedHub is a hub whose loop runs until the test ends.
func startedHub(t *testing.T, f *fakeCaller) (*hub, context.Context) {
	t.Helper()

	h := newHub(f, quiet())

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	go h.run(ctx)

	return h, ctx
}

// THE ONE SCREENCAST RUNS ON THE PAGE BEING WATCHED, AND ONLY WHILE ANYONE WATCHES: the
// newest page, or the one the input holder chose while it lasts; a view's choice
// changes nothing, and an ended browser casts nothing.
func TestTheScreencastFollowsTheWatchedPage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, _ := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "A")
		synctest.Wait()

		if got := f.of("Page.startScreencast"); len(got) != 0 {
			t.Fatalf("a screencast started with nobody watching: %v", got)
		}

		view, _ := h.join(false)
		holder, _ := h.join(true)
		synctest.Wait()

		h.addPage("S2", "T2", "https://b.example/", "B")
		synctest.Wait()

		h.choose(view, "T1")
		synctest.Wait()

		if got := f.of("Page.startScreencast"); !slices.Equal(got, []string{"S1", "S2"}) {
			t.Fatalf("a view's choice of page moved the screencast: starts %v", got)
		}

		h.choose(holder, "T1")
		synctest.Wait()

		h.choose(holder, "T9")
		synctest.Wait()

		h.leave(view)
		h.leave(holder)
		synctest.Wait()

		if got, want := f.of("Page.startScreencast"), []string{"S1", "S2", "S1"}; !slices.Equal(got, want) {
			t.Errorf("screencasts started on %v, want %v", got, want)
		}

		if got, want := f.of("Page.stopScreencast"), []string{"S1", "S2", "S1"}; !slices.Equal(got, want) {
			t.Errorf("screencasts stopped on %v, want %v", got, want)
		}

		if got := f.of("Page.bringToFront"); !slices.Equal(got, []string{"S1", "S2", "S1"}) {
			t.Errorf("the pages brought to the front were %v", got)
		}

		// AN ENDED BROWSER CASTS NOTHING, though a viewer is still counted until it leaves.
		_, _ = h.join(false)
		synctest.Wait()

		h.close()
		synctest.Wait()

		if got := f.of("Page.stopScreencast"); len(got) != 4 {
			t.Errorf("the screencast ran on after the browser ended: stops %v", got)
		}
	})
}

// A WATCHED PAGE THAT GOES TAKES ITS SCREENCAST AND ITS FOCUS WITH IT, and the next is
// watched.
func TestAPageThatGoesHandsTheViewToTheNext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, _ := startedHub(t, f)

		h.addPage("S1", "T1", "", "")
		h.addPage("S2", "T2", "", "")
		v, _ := h.join(false)
		synctest.Wait()

		h.mu.Lock()
		h.focus = Focus{Tag: "input", Type: "password"}
		h.mu.Unlock()

		drain(v)

		h.removePage("", "T2")

		focus, ok := drain(v).last(kindFocus)
		if !ok || !bytes.Equal(focus, mustMarshal(t, Focus{})) {
			t.Errorf("after the watched page went the viewer was told the focus %q, %v", focus, ok)
		}

		synctest.Wait()

		if got := f.of("Page.startScreencast"); !slices.Equal(got, []string{"S2", "S1"}) {
			t.Errorf("screencasts started on %v, want S2 then S1", got)
		}

		if got := f.of("Page.stopScreencast"); len(got) != 0 {
			t.Errorf("a gone page's screencast was stopped: %v", got)
		}
	})
}

func frameParams(t *testing.T, jpeg []byte, id int64) json.RawMessage {
	t.Helper()

	return mustMarshal(t, map[string]any{
		"data":      base64.StdEncoding.EncodeToString(jpeg),
		"sessionId": id,
		"metadata":  map[string]any{"deviceWidth": 390, "deviceHeight": 700, "pageScaleFactor": 1},
	})
}

// parseFrame splits a frame message into its meta and its image.
func parseFrame(t *testing.T, msg []byte) (frameMeta, []byte) {
	t.Helper()

	if len(msg) < 9 || msg[0] != kindFrame {
		t.Fatalf("not a frame: %q", msg)
	}

	payload := msg[5:]
	n := binary.BigEndian.Uint32(payload[:4])

	var meta frameMeta
	if err := json.Unmarshal(payload[4:4+n], &meta); err != nil {
		t.Fatal(err)
	}

	return meta, payload[4+n:]
}

// A FRAME FROM THE WATCHED PAGE REACHES EVERY VIEWER, AS ITS LATEST, NAMING ITS PAGE,
// and every frame is acknowledged whatever becomes of it.
func TestAFrameReachesEveryViewerAsItsLatest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")
		h.addPage("S2", "T2", "", "")

		a, _ := h.join(false)
		b, _ := h.join(true)
		synctest.Wait()

		h.onFrame(ctx, "S2", frameParams(t, []byte("first"), 1), h.docOf("S2"))
		h.onFrame(ctx, "S2", frameParams(t, []byte("second"), 2), h.docOf("S2"))
		h.onFrame(ctx, "S1", frameParams(t, []byte("not watched"), 3), h.docOf("S1"))
		synctest.Wait()

		for name, v := range map[string]*viewer{"the view": a, "the input": b} {
			select {
			case msg := <-v.frame:
				meta, img := parseFrame(t, msg)
				if string(img) != "second" || meta.Page != "T2" || meta.Width != 390 || meta.Height != 700 {
					t.Errorf("%s was sent %q with %+v, want the latest frame of T2", name, img, meta)
				}
			default:
				t.Errorf("%s was sent no frame", name)
			}
		}

		if got := f.of("Page.screencastFrameAck"); len(got) != 3 {
			t.Errorf("%d frames acknowledged, want all 3", len(got))
		}
	})
}

// ONLY THE VIEWER HOLDING INPUT, ON THE INPUT PORT, REACHES THE PAGE IT NAMES, and the
// newest to join there takes input from the one before.
func TestOnlyTheInputHolderReachesThePage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		view, _ := h.join(false)
		first, _ := h.join(true)
		synctest.Wait()

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		// NOTHING BEFORE A FRAME: no one could have seen the page.
		h.dispatch(ctx, first, inputTarget{"T1", 1}, "Input.insertText", text("unseen"))

		show(t, ctx, h, "S1")

		h.dispatch(ctx, view, inputTarget{"T1", 1}, "Input.insertText", text("from-the-view"))
		h.dispatch(ctx, first, inputTarget{"T9", 9}, "Input.insertText", text("to-another-page"))
		h.dispatch(ctx, first, inputTarget{"T1", 1}, "Input.insertText", text("one"))

		second, _ := h.join(true)
		synctest.Wait()

		h.dispatch(ctx, first, inputTarget{"T1", 1}, "Input.insertText", text("stale"))
		h.dispatch(ctx, second, inputTarget{"T1", 1}, "Input.insertText", text("two"))

		if got := f.texts(); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("the page was typed %q, want the first holder's then the second's", got)
		}

		held, _ := drain(first).last(kindInput)
		if string(held) != `{"held":false}` {
			t.Errorf("the first holder was last told %q, not that it lost input", held)
		}

		viewHeld, _ := drain(view).last(kindInput)
		if string(viewHeld) != `{"held":false}` {
			t.Errorf("the view was told %q, not that it holds no input", viewHeld)
		}
	})
}

// A HOLDER REPLACED WHILE ITS EVENT IS BEING DISPATCHED IS REPLACED ONLY AFTER: the
// takeover waits for the event in flight, and nothing the old holder sends lands after.
func TestATakeoverWaitsForTheEventInFlight(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		f := &fakeCaller{hold: map[string]chan struct{}{"Input.insertText": gate}, started: make(chan string, 1)}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		first, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		dispatched := make(chan struct{})

		go func() {
			defer close(dispatched)

			h.dispatch(ctx, first, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "one"})
		}()

		<-f.started

		joined := make(chan *viewer, 1)

		go func() {
			v, _ := h.join(true)
			joined <- v
		}()

		// EVERYTHING THAT CAN RUN HAS RUN: the event is held in its call, and the takeover
		// is waiting for it, or has wrongly finished.
		synctest.Wait()

		select {
		case <-joined:
			t.Fatal("the takeover came while the event in flight was still being dispatched")
		default:
		}

		close(gate)
		synctest.Wait()

		select {
		case v := <-joined:
			if v == nil {
				t.Fatal("the takeover was refused")
			}
		default:
			t.Fatal("the takeover never happened once the event was dispatched")
		}

		<-dispatched

		f.mu.Lock()
		f.hold = nil
		f.mu.Unlock()

		h.dispatch(ctx, first, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "stale"})

		if got := f.texts(); !slices.Equal(got, []string{"one"}) {
			t.Errorf("the page was typed %q, want the event in flight alone", got)
		}
	})
}

// THE WATCHED PAGE'S FOCUSED FIELD IS READ IN THE ENGINE'S OWN WORLD AND TOLD TO EVERY
// VIEWER when it changes, held to its vocabulary; a page that navigated is given a new
// world; nobody watching, nothing is read.
func TestTheWatchedPagesFocusIsToldToViewers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}

		var (
			mu      sync.Mutex
			focused = `{"tag":"input","type":"email","inputmode":"email","autocomplete":"username <evil>"}`
			worlds  int
		)

		f.answer("Page.getFrameTree", func(string) string { return `{"frameTree":{"frame":{"id":"F1"}}}` })
		f.answer("Page.createIsolatedWorld", func(string) string {
			mu.Lock()
			defer mu.Unlock()

			worlds++

			return fmt.Sprintf(`{"executionContextId":%d}`, 40+worlds)
		})
		f.answer("Runtime.evaluate", func(string) string {
			mu.Lock()
			defer mu.Unlock()

			return string(mustMarshal(t, map[string]any{"result": map[string]any{"value": focused}}))
		})

		h, _ := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		time.Sleep(time.Second)
		synctest.Wait()

		if got := f.of("Runtime.evaluate"); len(got) != 0 {
			t.Fatalf("the focus was read with nobody watching: %v", got)
		}

		v, _ := h.join(false)
		synctest.Wait()
		drain(v)

		time.Sleep(focusEvery)
		synctest.Wait()

		got, ok := drain(v).last(kindFocus)
		if !ok {
			t.Fatal("the viewer was told no focus")
		}

		var focus Focus
		if err := json.Unmarshal(got, &focus); err != nil {
			t.Fatal(err)
		}

		if want := (Focus{Tag: "input", Type: "email", InputMode: "email", Autocomplete: "username", Page: "T1",
			Doc: 1}); focus != want {
			t.Errorf("focus %+v, want %+v", focus, want)
		}

		// THE SAME FOCUS AGAIN IS NOT TOLD AGAIN.
		time.Sleep(focusEvery)
		synctest.Wait()

		if _, ok := drain(v).last(kindFocus); ok {
			t.Error("an unchanged focus was told again")
		}

		// A NAVIGATION TAKES THE WORLD: the next look makes another.
		f.mu.Lock()
		f.fail = map[string]error{"Runtime.evaluate": errors.New("context destroyed")}
		f.mu.Unlock()

		time.Sleep(focusEvery)
		synctest.Wait()

		f.mu.Lock()
		f.fail = nil
		f.mu.Unlock()

		mu.Lock()
		focused = `{}`
		mu.Unlock()

		time.Sleep(focusEvery)
		synctest.Wait()

		mu.Lock()
		made := worlds
		mu.Unlock()

		if made != 2 {
			t.Errorf("%d worlds were made, want a second after the first went", made)
		}

		if got, ok := drain(v).last(kindFocus); !ok || !bytes.Equal(got, mustMarshal(t, Focus{})) {
			t.Errorf("after focus left the field the viewer was told %q", got)
		}

		// A NEW DOCUMENT'S FIELD OF THE SAME KIND IS TOLD, naming the new document: a viewer
		// never takes it for the last one's.
		mu.Lock()
		focused = `{"tag":"input","type":"email","inputmode":"email","autocomplete":"username"}`
		mu.Unlock()

		time.Sleep(focusEvery)
		synctest.Wait()
		drain(v)

		h.navigated("S1")

		time.Sleep(focusEvery)
		synctest.Wait()

		got, ok = drain(v).last(kindFocus)

		var next Focus
		if !ok || json.Unmarshal(got, &next) != nil || next.Tag != "input" || next.Page != "T1" || next.Doc != 2 {
			t.Errorf("after a navigation the viewer was told the focus %q, want the same field named document 2", got)
		}

		for _, c := range f.calls {
			if c.method == "Runtime.enable" {
				t.Error("the hub enabled the Runtime domain")
			}
		}
	})
}

func TestTheBrowsersEndEndsEveryViewer(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	v, _ := h.join(false)
	drain(v)

	h.close()

	select {
	case <-v.done:
	default:
		t.Error("a viewer outlived its browser")
	}

	if !slices.Contains(drain(v).kinds, kindEnded) {
		t.Error("the viewer was not told that the browser ended")
	}

	if v, why := h.join(true); v != nil || why != kindEnded {
		t.Errorf("a viewer joining an ended browser was answered %q, not that it ended", why)
	}
}

// A PAGE THAT CHANGES ITS TITLE WITHOUT END CANNOT PUSH A VIEWER OFF: each viewer keeps
// only the latest list of pages.
func TestAPageCannotFloodAViewerOff(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	h.addPage("S1", "T1", "https://a.example/", "0")

	v, _ := h.join(false)

	for i := range 10 * viewerControl {
		h.updatePage("T1", "https://a.example/", fmt.Sprint(i+1))
	}

	select {
	case <-v.done:
		t.Fatal("a viewer was ended by a page's changes")
	default:
	}

	pages, ok := drain(v).last(kindPages)
	if !ok || !strings.Contains(string(pages), fmt.Sprintf(`"title":"%d"`, 10*viewerControl)) {
		t.Errorf("the viewer was told the pages %q, want the latest", pages)
	}
}

// VIEWS CANNOT TAKE THE INPUT PORT'S ROOM, nor inputs the views'; and the newest to
// join the input port always takes input, the oldest that does not hold it ended to
// make room.
func TestViewsAndInputsAreCountedApart(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())

	for range maxViewers {
		if v, _ := h.join(false); v == nil {
			t.Fatal("a view within the bound was refused")
		}
	}

	if v, why := h.join(false); v != nil || why != kindRefused {
		t.Errorf("a view past the bound was answered %q, not refused", why)
	}

	var inputs []*viewer

	for range maxInputViewers {
		v, _ := h.join(true)
		if v == nil {
			t.Fatal("views took the input port's room")
		}

		inputs = append(inputs, v)
	}

	third, _ := h.join(true)
	if third == nil {
		t.Fatal("a third person was kept from taking input")
	}

	select {
	case <-inputs[0].done:
	default:
		t.Error("the oldest input viewer, which no longer held input, was not ended to make room")
	}

	if !slices.Contains(drain(inputs[0]).kinds, kindEnded) {
		t.Error("the input viewer ended to make room was not told")
	}

	select {
	case <-inputs[1].done:
		t.Error("the input viewer that held input until now was ended")
	default:
	}

	h.mu.Lock()
	holder, inputCount := h.holder, h.inputs
	h.mu.Unlock()

	if holder != third || inputCount != maxInputViewers {
		t.Errorf("holder is the newest: %v, inputs %d; want true and %d", holder == third, inputCount, maxInputViewers)
	}
}

// A VIEW NEVER WAITS ON INPUT: an event in flight holds the input port, not the view's.
func TestAViewJoinsWhileInputIsDispatched(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())

	h.lockInput()
	defer h.unlockInput()

	joined := make(chan *viewer, 1)

	go func() {
		v, _ := h.join(false)
		joined <- v
	}()

	select {
	case v := <-joined:
		if v == nil {
			t.Error("a view was refused")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a view waited on the input lock")
	}
}

// A NEW VIEWER OF A PAGE THAT DOES NOT CHANGE IS SHOWN IT: the latest frame is kept for
// whoever joins, until the page goes to another site.
func TestAViewerJoiningLateIsShownTheLatestFrame(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		first, _ := h.join(false)
		synctest.Wait()

		h.onFrame(ctx, "S1", frameParams(t, []byte("still"), 1), h.docOf("S1"))
		synctest.Wait()

		if _, ok := frameOf(first); !ok {
			t.Fatal("the first viewer was shown no frame")
		}

		late, _ := h.join(false)

		frame, ok := frameOf(late)
		if !ok {
			t.Fatal("a viewer joining a page that did not change was shown nothing")
		}

		if meta, img := parseFrame(t, frame); string(img) != "still" || meta.Page != "T1" || meta.Doc != 1 {
			t.Errorf("the late viewer was shown %q of %+v", img, meta)
		}

		h.onFrame(ctx, "S1", frameParams(t, []byte("still"), 2), h.docOf("S1"))
		h.navigated("S1")

		if _, ok := frameOf(first); ok {
			t.Error("a frame of the last document was left waiting for a viewer")
		}

		gone, _ := h.join(false)
		if _, ok := frameOf(gone); ok {
			t.Error("a frame of the last document was kept for a viewer of the next")
		}
	})
}

// A COMMIT OF THE PAGE'S MAIN FRAME IS ANOTHER DOCUMENT: what was typed for the last one
// is dropped, nothing is taken for the new one until a frame of it is shown, and then
// what names it lands. A change of address within the document keeps it.
func TestInputForADocumentThePageLeftIsDropped(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/login", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", text("a"))

		h.updatePage("T1", "https://a.example/login#step-2", "")
		h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", text("same-document"))

		// A COMMIT OF A PAGE THE HUB DOES NOT HAVE CHANGES NOTHING OF ITS OWN.
		h.navigated("S9")
		h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", text("after-another-session"))

		h.navigated("S1")
		h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", text("for-the-last-document"))
		h.dispatch(ctx, holder, inputTarget{"T1", 2}, "Input.insertText", text("before-a-frame"))

		show(t, ctx, h, "S1")
		h.dispatch(ctx, holder, inputTarget{"T1", 2}, "Input.insertText", text("b"))

		if got := f.texts(); !slices.Equal(got, []string{"a", "same-document", "after-another-session", "b"}) {
			t.Errorf("the page was typed %q, want nothing for the last document or before a frame", got)
		}
	})
}

// untilHeld reads frames from conn until it is told whether it holds input, and answers
// what it was told.
func untilHeld(t *testing.T, conn net.Conn) []byte {
	t.Helper()

	for {
		k, payload, err := readLiveFrame(conn, maxEngineFrame)
		if err != nil {
			t.Fatalf("waiting to be told whether it holds input: %v", err)
		}

		if k == kindInput {
			return payload
		}
	}
}

// A VIEWER ON THE CONNECTION SPEAKS FRAMES: it hears whether it holds input and the
// pages there are; on the input port what it types for the page it watches reaches that
// page and its choice of page is the hub's; on the view port nothing it sends is acted
// on, a choice of page among it.
func TestAViewerSpeaksFramesOverItsConnection(t *testing.T) {
	t.Parallel()

	for _, input := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeCaller{}
			h, ctx := startedHub(t, f)

			h.addPage("S1", "T1", "", "")
			h.addPage("S2", "T2", "", "")

			node, guest := net.Pipe()
			served := make(chan struct{})

			go func() {
				defer close(served)

				serveViewer(ctx, guest, h, input, quiet())
			}()

			// BOTH, IN WHATEVER ORDER THE WRITER CHOSE: what must arrive and the latest pages
			// are written as each is ready.
			want := map[bool]string{false: `{"held":false}`, true: `{"held":true}`}[input]

			for held, watched := false, false; !held || !watched; {
				kind, payload, err := readLiveFrame(node, maxEngineFrame)
				if err != nil {
					t.Fatalf("the viewer's frames: %v", err)
				}

				held = held || (kind == kindInput && string(payload) == want)
				watched = watched || (kind == kindPages &&
					strings.Contains(string(payload), `"id":"T2","url":"","title":"","watched":true`))
			}

			go func() {
				for {
					if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
						return
					}
				}
			}()

			show(t, ctx, h, "S2")

			for _, frame := range []struct {
				kind byte
				body string
			}{
				{kindText, `{"page":"T2","doc":2,"text":"hello"}`},
				{kindPointer, `{"page":"T2","doc":2,"type":"down","x":10,"y":20,"button":"left","clicks":1}`},
				{kindText, `{"page":"T1","doc":7,"text":"to a page not watched"}`},
				{kindSelect, `{"id":"T1"}`},
			} {
				if err := writeLiveFrame(node, frame.kind, []byte(frame.body)); err != nil {
					t.Fatal(err)
				}
			}

			synctest.Wait()

			texts := f.texts()
			mice := len(f.of("Input.dispatchMouseEvent"))

			h.mu.Lock()
			selected := h.selected
			h.mu.Unlock()

			switch {
			case input && (!slices.Equal(texts, []string{"hello"}) || mice != 1 || selected != "T1"):
				t.Errorf("the input port typed %q, clicked %d times and chose %q; want hello, once and T1",
					texts, mice, selected)
			case !input && (len(texts) != 0 || mice != 0 || selected != ""):
				t.Errorf("the view port typed %q, clicked %d times and chose %q", texts, mice, selected)
			}

			_ = node.Close()
			<-served
		})
	}
}

// A LIVE SERVER ENDS WITH ITS CONTEXT, though a viewer is still connected and idle.
func TestTheLiveServerEndsWithAViewerConnected(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	h.addPage("S1", "T1", "", "")

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- serveLive(ctx, l, func() *hub { return h }, false, quiet()) }()

	conn := dial(t, l.Addr().String())
	untilHeld(t, conn)

	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serveLive = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an idle viewer held the live server past its end")
	}
}

// NOTHING A PERSON TYPES REACHES A LOG, even when its delivery fails.
func TestTypedTextNeverReachesTheLog(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f := &fakeCaller{fail: map[string]error{"Input.insertText": errors.New("the page refused hunter2-secret")}}
	h := newHub(f, log)
	h.addPage("S1", "T1", "", "")

	h.mu.Lock()
	h.casting = "S1"
	h.mu.Unlock()

	show(t, t.Context(), h, "S1")

	v, _ := h.join(true)

	page, method, params, ok := inputEvent(kindText, []byte(`{"page":"T1","doc":1,"text":"hunter2-secret"}`))
	if !ok {
		t.Fatal("a text event was refused")
	}

	h.dispatch(t.Context(), v, page, method, params)

	if !strings.Contains(logged.String(), "not delivered") {
		t.Fatalf("the failure was not logged at all: %q", logged.String())
	}

	if strings.Contains(logged.String(), "hunter2") {
		t.Errorf("the log carries what was typed: %q", logged.String())
	}
}

// AN INPUT FRAME BECOMES THE CDP COMMAND IT SAYS, held to what a person's pointer,
// finger or keyboard sends, for the page it names.
func TestInputEventsAreHeldToTheirBounds(t *testing.T) {
	t.Parallel()

	good := map[string]struct {
		kind   byte
		body   string
		method string
		params map[string]any
	}{
		"a click": {kindPointer, `{"page":"T1","doc":7,"type":"down","x":1.5,"y":2,"button":"left","buttons":1,"clicks":1,"modifiers":8}`,
			"Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 1.5, "y": 2.0, "button": "left",
				"buttons": 1, "clickCount": 1, "deltaX": 0.0, "deltaY": 0.0, "modifiers": 8}},
		"a wheel": {kindPointer, `{"page":"T1","doc":7,"type":"wheel","x":1,"y":2,"dy":-120}`, "Input.dispatchMouseEvent",
			map[string]any{"type": "mouseWheel", "x": 1.0, "y": 2.0, "button": "none", "buttons": 0,
				"clickCount": 0, "deltaX": 0.0, "deltaY": -120.0, "modifiers": 0}},
		"a touch": {kindTouch, `{"page":"T1","doc":7,"type":"start","points":[{"x":1,"y":2,"id":3}]}`, "Input.dispatchTouchEvent",
			map[string]any{"type": "touchStart", "touchPoints": []map[string]any{{"x": 1.0, "y": 2.0, "id": 3}},
				"modifiers": 0}},
		"a touch's end": {kindTouch, `{"page":"T1","doc":7,"type":"end","points":[]}`, "Input.dispatchTouchEvent",
			map[string]any{"type": "touchEnd", "touchPoints": []map[string]any{}, "modifiers": 0}},
		"a key": {kindKey, `{"page":"T1","doc":7,"type":"down","key":"Enter","code":"Enter","key_code":13,"location":0,"text":"\r"}`,
			"Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter",
				"windowsVirtualKeyCode": 13, "location": 0, "modifiers": 0, "text": "\r"}},
		"text": {kindText, `{"page":"T1","doc":7,"text":"héllo"}`, "Input.insertText", map[string]any{"text": "héllo"}},
	}

	for name, c := range good {
		target, method, params, ok := inputEvent(c.kind, []byte(c.body))
		if !ok || target != (inputTarget{"T1", 7}) || method != c.method || fmt.Sprint(params) != fmt.Sprint(c.params) {
			t.Errorf("%s: %+v %q %v, %v; want T1 of 7, %s and %v", name, target, method, params, ok, c.method, c.params)
		}
	}

	bad := map[string]struct {
		kind byte
		body string
	}{
		"a pointer for no page":         {kindPointer, `{"type":"move","x":1,"y":2}`},
		"a pointer for no document":     {kindPointer, `{"page":"T1","type":"move","x":1,"y":2}`},
		"text for no document":          {kindText, `{"page":"T1","text":"a"}`},
		"text for no page":              {kindText, `{"text":"a"}`},
		"a pointer type there is not":   {kindPointer, `{"page":"T1","doc":7,"type":"teleport","x":1,"y":2}`},
		"a coordinate past the bound":   {kindPointer, `{"page":"T1","doc":7,"type":"move","x":1e9,"y":2}`},
		"a negative coordinate":         {kindPointer, `{"page":"T1","doc":7,"type":"move","x":-1,"y":2}`},
		"a button there is not":         {kindPointer, `{"page":"T1","doc":7,"type":"down","x":1,"y":2,"button":"thumb"}`},
		"buttons past the bound":        {kindPointer, `{"page":"T1","doc":7,"type":"down","x":1,"y":2,"buttons":32}`},
		"clicks past the bound":         {kindPointer, `{"page":"T1","doc":7,"type":"down","x":1,"y":2,"clicks":4}`},
		"modifiers past the bound":      {kindPointer, `{"page":"T1","doc":7,"type":"down","x":1,"y":2,"modifiers":16}`},
		"an unknown field":              {kindPointer, `{"page":"T1","doc":7,"type":"move","x":1,"y":2,"script":"x"}`},
		"a touch start with no point":   {kindTouch, `{"page":"T1","doc":7,"type":"start","points":[]}`},
		"a touch end with a point":      {kindTouch, `{"page":"T1","doc":7,"type":"end","points":[{"x":1,"y":1,"id":0}]}`},
		"eleven fingers":                {kindTouch, `{"page":"T1","doc":7,"type":"move","points":[` + strings.Repeat(`{"x":1,"y":1,"id":0},`, 10) + `{"x":1,"y":1,"id":0}]}`},
		"a key name past the bound":     {kindKey, `{"page":"T1","doc":7,"type":"down","key":"` + strings.Repeat("a", maxKeyText+1) + `"}`},
		"a key type there is not":       {kindKey, `{"page":"T1","doc":7,"type":"press","key":"a"}`},
		"a key code past the bound":     {kindKey, `{"page":"T1","doc":7,"type":"down","key":"a","key_code":256}`},
		"a key location past the bound": {kindKey, `{"page":"T1","doc":7,"type":"down","key":"a","location":4}`},
		"no text":                       {kindText, `{"page":"T1","doc":7,"text":""}`},
		"text past the bound":           {kindText, `{"page":"T1","doc":7,"text":"` + strings.Repeat("a", maxInsertText+1) + `"}`},
		"a kind there is not":           {'z', `{"page":"T1"}`},
	}

	for name, c := range bad {
		if _, method, _, ok := inputEvent(c.kind, []byte(c.body)); ok {
			t.Errorf("%s was accepted as %s", name, method)
		}
	}
}

func TestALiveFrameIsHeldToItsBound(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	if err := writeLiveFrame(&buf, kindText, bytes.Repeat([]byte("a"), 100)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := readLiveFrame(bytes.NewReader(buf.Bytes()), 99); !errors.Is(err, errViewerFrame) {
		t.Errorf("a frame past the bound: %v", err)
	}

	kind, payload, err := readLiveFrame(bytes.NewReader(buf.Bytes()), 100)
	if err != nil || kind != kindText || len(payload) != 100 {
		t.Errorf("a frame at the bound: %q, %d bytes, %v", kind, len(payload), err)
	}
}

// THE ENDED FRAME REACHES A CONNECTED VIEWER BEFORE ITS CONNECTION CLOSES.
func TestAViewerIsToldTheBrowserEndedBeforeItsConnectionCloses(t *testing.T) {
	t.Parallel()

	for range 20 {
		h := newHub(&fakeCaller{}, quiet())
		node, guest := net.Pipe()
		served := make(chan struct{})

		go func() {
			defer close(served)

			serveViewer(t.Context(), guest, h, false, quiet())
		}()

		untilHeld(t, node)
		h.close()

		ended := false

		for {
			kind, _, err := readLiveFrame(node, maxEngineFrame)
			if err != nil {
				break
			}

			ended = ended || kind == kindEnded
		}

		<-served

		if !ended {
			t.Fatal("the connection closed before the viewer was told the browser ended")
		}
	}
}

// A FOCUS READ ACROSS A COMMIT IS NOT TOLD: the page committed another document while it
// was read, and the last one's field is not the new one's.
func TestAFocusReadAcrossACommitIsNotTold(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		f := &fakeCaller{hold: map[string]chan struct{}{"Runtime.evaluate": gate}, started: make(chan string, 1)}
		f.answer("Page.getFrameTree", func(string) string { return `{"frameTree":{"frame":{"id":"F"}}}` })
		f.answer("Page.createIsolatedWorld", func(string) string { return `{"executionContextId":7}` })
		f.answer("Runtime.evaluate", func(string) string {
			return `{"result":{"value":"{\"tag\":\"input\",\"type\":\"password\"}"}}`
		})

		h, _ := startedHub(t, f)
		h.addPage("S1", "T1", "", "")

		v, _ := h.join(false)
		synctest.Wait()
		drain(v)

		<-f.started
		h.navigated("S1")
		drain(v)

		f.mu.Lock()
		f.hold = nil
		f.mu.Unlock()
		close(gate)
		synctest.Wait()

		h.mu.Lock()
		focus := h.focus
		h.mu.Unlock()

		if focus != (Focus{}) {
			t.Errorf("the focus read across a commit was kept: %+v", focus)
		}

		if got, ok := drain(v).last(kindFocus); ok && !strings.Contains(string(got), `"tag":""`) {
			t.Errorf("a viewer was told the last document's field: %s", got)
		}
	})
}

// A SCREENCAST THAT DID NOT START IS TRIED AGAIN while its page is watched: a page that
// does not change gives no other reason to.
func TestAScreencastThatDidNotStartIsTriedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{fail: map[string]error{"Page.startScreencast": errors.New("not yet")}}
		h, _ := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		_, _ = h.join(false)
		synctest.Wait()

		f.mu.Lock()
		delete(f.fail, "Page.startScreencast")
		f.mu.Unlock()

		time.Sleep(castRetryMax)
		synctest.Wait()

		h.mu.Lock()
		casting := h.casting
		h.mu.Unlock()

		if starts := f.of("Page.startScreencast"); len(starts) < 2 || casting != "S1" {
			t.Errorf("after a failed start the screencast was started %d times and casts %q; want it again on S1",
				len(starts), casting)
		}
	})
}

// A PAGE LEFT OFF A FULL LIST COMES ONTO IT WHEN ANOTHER GOES.
func TestAPageLeftOffTheListComesOntoItWhenAnotherGoes(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())

	for i := range maxPages + 1 {
		h.addPage(fmt.Sprintf("S%d", i), fmt.Sprintf("T%d", i), "", "")
	}

	h.mu.Lock()
	listed := string(h.pagesJSONLocked())
	h.mu.Unlock()

	if strings.Contains(listed, `"id":"T0"`) || !strings.Contains(listed, fmt.Sprintf(`"id":"T%d"`, maxPages)) {
		t.Fatalf("a full list is not the newest pages: %s", listed)
	}

	h.removePage(fmt.Sprintf("S%d", maxPages), "")

	h.mu.Lock()
	listed = string(h.pagesJSONLocked())
	h.mu.Unlock()

	if !strings.Contains(listed, `"id":"T0"`) {
		t.Errorf("the page left off the list did not come onto it when another went: %s", listed)
	}
}

// A PAGE'S PLACE IS WHEN IT ATTACHED, NOT WHEN ITS PREPARATION ENDED: one prepared
// sooner than an older one is still the newer, and the one watched.
func TestPagesAreKeptInTheOrderTheyAttached(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())

	h.addPageAt(2, "S2", "T2", "", "")
	h.addPageAt(1, "S1", "T1", "", "")

	h.mu.Lock()
	defer h.mu.Unlock()

	if p, ok := h.currentLocked(); !ok || p.target != "T2" {
		t.Errorf("the page watched is %q, want T2, which attached last", p.target)
	}
}

// A SCREENCAST THAT DID NOT START IS NOT TRIED AGAIN BEFORE ITS TIME, however often the
// loop is woken meanwhile.
func TestAFailedScreencastWaitsOutItsBackoff(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{fail: map[string]error{"Page.startScreencast": errors.New("not yet")}}
		h, _ := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		_, _ = h.join(false)
		synctest.Wait()

		for range 5 {
			_, _ = h.join(false)
			synctest.Wait()
		}

		if got := len(f.of("Page.startScreencast")); got != 1 {
			t.Errorf("the screencast was started %d times before its backoff, want once", got)
		}

		time.Sleep(castRetry)
		synctest.Wait()

		if got := len(f.of("Page.startScreencast")); got != 2 {
			t.Errorf("the screencast was started %d times once its backoff passed, want twice", got)
		}
	})
}

// A PAGE GONE TAKES ITS FRAMES WITH IT: none still waiting is sent after it.
func TestAPageGoneLeavesNoFrameWaiting(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		v, _ := h.join(false)
		synctest.Wait()

		h.onFrame(ctx, "S1", frameParams(t, []byte("gone"), 1), h.docOf("S1"))
		h.removePage("S1", "")

		if _, ok := frameOf(v); ok {
			t.Error("a frame of a page gone was left waiting for its viewer")
		}
	})
}

// INPUT WAITING FOR THE PIPE WHILE ITS PAGE COMMITS ANOTHER DOCUMENT IS NEVER WRITTEN:
// it is checked again in the writer's turn.
func TestInputHeldForThePipeAcrossACommitIsNotWritten(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		f := &fakeCaller{hold: map[string]chan struct{}{"Input.insertText": gate}, started: make(chan string, 1)}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		dispatched := make(chan struct{})

		go func() {
			defer close(dispatched)

			h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "for-the-last-document"})
		}()

		<-f.started
		h.navigated("S1")
		close(gate)
		<-dispatched

		if got := f.texts(); len(got) != 0 {
			t.Errorf("the page was typed %q after it committed another document", got)
		}
	})
}

// NOTHING FOLLOWS THE ENDED FRAME, whatever was still waiting to be sent.
func TestNothingFollowsTheEndedFrame(t *testing.T) {
	t.Parallel()

	for range 50 {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeCaller{}
			h, ctx := startedHub(t, f)

			h.addPage("S1", "T1", "", "")

			node, guest := net.Pipe()
			served := make(chan struct{})

			go func() {
				defer close(served)

				serveViewer(ctx, guest, h, false, quiet())
			}()

			if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
				t.Fatal(err)
			}

			synctest.Wait()
			h.onFrame(ctx, "S1", frameParams(t, []byte("still"), 1), h.docOf("S1"))
			h.updatePage("T1", "https://a.example/", "a title")
			h.close()

			ended := 0

			for {
				kind, _, err := readLiveFrame(node, maxEngineFrame)
				if err != nil {
					if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("the viewer's connection ended with %v, not its close", err)
					}

					break
				}

				if ended > 0 {
					t.Fatalf("a frame of kind %q followed the ended frame", kind)
				}

				if kind == kindEnded {
					ended++
				}
			}

			if ended != 1 {
				t.Fatalf("the viewer was told the browser ended %d times, want once", ended)
			}

			_ = node.Close()
			<-served
		})
	}
}

// AN EVENT WAITING FOR THE PIPE WHILE THE CAST MOVES TO ANOTHER PAGE IS NOT SENT: it is
// checked again, session and all, when it is written.
func TestInputHeldForThePipeAcrossAChangeOfPageIsNotWritten(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		f := &fakeCaller{hold: map[string]chan struct{}{"Input.insertText": gate}, started: make(chan string, 1)}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")
		h.addPage("S2", "T2", "", "")

		holder, _ := h.join(true)
		h.choose(holder, "T1")
		synctest.Wait()
		show(t, ctx, h, "S1")

		dispatched := make(chan struct{})

		go func() {
			defer close(dispatched)

			h.dispatch(ctx, holder, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "for-T1"})
		}()

		<-f.started

		h.choose(holder, "T2")
		synctest.Wait()
		show(t, ctx, h, "S2")

		close(gate)
		<-dispatched

		for _, c := range f.callsOf("Input.insertText") {
			t.Errorf("an event for T1 was written to %s after the cast moved", c)
		}
	})
}

// A FRAME NOTHING STAMPED WITH ITS DOCUMENT IS NEVER SHOWN: only the reader's stamp
// lets a frame count for a document.
func TestAFrameNothingStampedIsNeverShown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		_, _ = h.join(false)
		synctest.Wait()

		h.onFrame(ctx, "S1", frameParams(t, []byte("pixels"), 100), 0)

		h.mu.Lock()
		defer h.mu.Unlock()

		if p, ok := h.castingLocked(); !ok || p.shown {
			t.Error("a frame nothing stamped showed its page")
		}
	})
}
