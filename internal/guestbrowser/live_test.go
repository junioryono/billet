package guestbrowser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

		h.onFrame(ctx, "S2", frameParams(t, []byte("first"), 1))
		h.onFrame(ctx, "S2", frameParams(t, []byte("second"), 2))
		h.onFrame(ctx, "S1", frameParams(t, []byte("not watched"), 3))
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

		h.dispatch(ctx, view, "T1", "Input.insertText", text("from-the-view"))
		h.dispatch(ctx, first, "T9", "Input.insertText", text("to-another-page"))
		h.dispatch(ctx, first, "T1", "Input.insertText", text("one"))

		second, _ := h.join(true)
		synctest.Wait()

		h.dispatch(ctx, first, "T1", "Input.insertText", text("stale"))
		h.dispatch(ctx, second, "T1", "Input.insertText", text("two"))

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

	gate := make(chan struct{})
	f := &fakeCaller{hold: map[string]chan struct{}{"Input.insertText": gate}, started: make(chan string, 1)}
	h, ctx := startedHub(t, f)

	h.addPage("S1", "T1", "", "")

	h.mu.Lock()
	h.casting = "S1"
	h.mu.Unlock()

	first, _ := h.join(true)

	go h.dispatch(ctx, first, "T1", "Input.insertText", map[string]any{"text": "one"})

	<-f.started

	var released atomic.Bool

	joined := make(chan bool, 1)

	go func() {
		_, _ = h.join(true)
		joined <- released.Load()
	}()

	// THE EVENT IS HELD IN ITS CALL A WHILE: a takeover that did not wait for it would
	// finish in that while, before the release.
	time.Sleep(50 * time.Millisecond)
	released.Store(true)
	close(gate)

	select {
	case afterRelease := <-joined:
		if !afterRelease {
			t.Fatal("the takeover came while the event in flight was still being dispatched")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the takeover never happened")
	}

	f.mu.Lock()
	f.hold = nil
	f.mu.Unlock()

	h.dispatch(ctx, first, "T1", "Input.insertText", map[string]any{"text": "stale"})

	if got := f.texts(); !slices.Equal(got, []string{"one"}) {
		t.Errorf("the page was typed %q, want the event in flight alone", got)
	}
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

		if want := (Focus{Tag: "input", Type: "email", InputMode: "email", Autocomplete: "username"}); focus != want {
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

	if _, ok := h.join(true); ok {
		t.Error("a viewer joined an ended browser")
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

// VIEWS CANNOT TAKE THE INPUT PORT'S ROOM, nor inputs the views'.
func TestViewsAndInputsAreCountedApart(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())

	for range maxViewers {
		if _, ok := h.join(false); !ok {
			t.Fatal("a view within the bound was refused")
		}
	}

	if _, ok := h.join(false); ok {
		t.Error("a view past the bound joined")
	}

	var inputs []*viewer

	for range maxInputViewers {
		v, ok := h.join(true)
		if !ok {
			t.Fatal("views took the input port's room")
		}

		inputs = append(inputs, v)
	}

	if _, ok := h.join(true); ok {
		t.Error("an input past its bound joined")
	}

	h.leave(inputs[0])

	if _, ok := h.join(true); !ok {
		t.Error("an input's room was not given back when it left")
	}
}

// readUntil reads frames from conn until one of kind whose payload satisfies ok.
func readUntil(t *testing.T, conn net.Conn, kind byte, ok func([]byte) bool) []byte {
	t.Helper()

	for {
		k, payload, err := readLiveFrame(conn, maxEngineFrame)
		if err != nil {
			t.Fatalf("waiting for %q: %v", kind, err)
		}

		if k == kind && ok(payload) {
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

			for _, frame := range []struct {
				kind byte
				body string
			}{
				{kindText, `{"page":"T2","text":"hello"}`},
				{kindPointer, `{"page":"T2","type":"down","x":10,"y":20,"button":"left","clicks":1}`},
				{kindText, `{"page":"T1","text":"to a page not watched"}`},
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
	readUntil(t, conn, kindInput, func([]byte) bool { return true })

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

	v, _ := h.join(true)

	page, method, params, ok := inputEvent(kindText, []byte(`{"page":"T1","text":"hunter2-secret"}`))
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
		"a click": {kindPointer, `{"page":"T1","type":"down","x":1.5,"y":2,"button":"left","buttons":1,"clicks":1,"modifiers":8}`,
			"Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 1.5, "y": 2.0, "button": "left",
				"buttons": 1, "clickCount": 1, "deltaX": 0.0, "deltaY": 0.0, "modifiers": 8}},
		"a wheel": {kindPointer, `{"page":"T1","type":"wheel","x":1,"y":2,"dy":-120}`, "Input.dispatchMouseEvent",
			map[string]any{"type": "mouseWheel", "x": 1.0, "y": 2.0, "button": "none", "buttons": 0,
				"clickCount": 0, "deltaX": 0.0, "deltaY": -120.0, "modifiers": 0}},
		"a touch": {kindTouch, `{"page":"T1","type":"start","points":[{"x":1,"y":2,"id":3}]}`, "Input.dispatchTouchEvent",
			map[string]any{"type": "touchStart", "touchPoints": []map[string]any{{"x": 1.0, "y": 2.0, "id": 3}},
				"modifiers": 0}},
		"a touch's end": {kindTouch, `{"page":"T1","type":"end","points":[]}`, "Input.dispatchTouchEvent",
			map[string]any{"type": "touchEnd", "touchPoints": []map[string]any{}, "modifiers": 0}},
		"a key": {kindKey, `{"page":"T1","type":"down","key":"Enter","code":"Enter","key_code":13,"location":0,"text":"\r"}`,
			"Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter",
				"windowsVirtualKeyCode": 13, "location": 0, "modifiers": 0, "text": "\r"}},
		"text": {kindText, `{"page":"T1","text":"héllo"}`, "Input.insertText", map[string]any{"text": "héllo"}},
	}

	for name, c := range good {
		page, method, params, ok := inputEvent(c.kind, []byte(c.body))
		if !ok || page != "T1" || method != c.method || fmt.Sprint(params) != fmt.Sprint(c.params) {
			t.Errorf("%s: %q %q %v, %v; want T1, %s and %v", name, page, method, params, ok, c.method, c.params)
		}
	}

	bad := map[string]struct {
		kind byte
		body string
	}{
		"a pointer for no page":         {kindPointer, `{"type":"move","x":1,"y":2}`},
		"text for no page":              {kindText, `{"text":"a"}`},
		"a pointer type there is not":   {kindPointer, `{"page":"T1","type":"teleport","x":1,"y":2}`},
		"a coordinate past the bound":   {kindPointer, `{"page":"T1","type":"move","x":1e9,"y":2}`},
		"a negative coordinate":         {kindPointer, `{"page":"T1","type":"move","x":-1,"y":2}`},
		"a button there is not":         {kindPointer, `{"page":"T1","type":"down","x":1,"y":2,"button":"thumb"}`},
		"buttons past the bound":        {kindPointer, `{"page":"T1","type":"down","x":1,"y":2,"buttons":32}`},
		"clicks past the bound":         {kindPointer, `{"page":"T1","type":"down","x":1,"y":2,"clicks":4}`},
		"modifiers past the bound":      {kindPointer, `{"page":"T1","type":"down","x":1,"y":2,"modifiers":16}`},
		"an unknown field":              {kindPointer, `{"page":"T1","type":"move","x":1,"y":2,"script":"x"}`},
		"a touch start with no point":   {kindTouch, `{"page":"T1","type":"start","points":[]}`},
		"a touch end with a point":      {kindTouch, `{"page":"T1","type":"end","points":[{"x":1,"y":1,"id":0}]}`},
		"eleven fingers":                {kindTouch, `{"page":"T1","type":"move","points":[` + strings.Repeat(`{"x":1,"y":1,"id":0},`, 10) + `{"x":1,"y":1,"id":0}]}`},
		"a key name past the bound":     {kindKey, `{"page":"T1","type":"down","key":"` + strings.Repeat("a", maxKeyText+1) + `"}`},
		"a key type there is not":       {kindKey, `{"page":"T1","type":"press","key":"a"}`},
		"a key code past the bound":     {kindKey, `{"page":"T1","type":"down","key":"a","key_code":256}`},
		"a key location past the bound": {kindKey, `{"page":"T1","type":"down","key":"a","location":4}`},
		"no text":                       {kindText, `{"page":"T1","text":""}`},
		"text past the bound":           {kindText, `{"page":"T1","text":"` + strings.Repeat("a", maxInsertText+1) + `"}`},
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
