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

// fakeCaller records every command and answers with what fail names.
type fakeCaller struct {
	mu      sync.Mutex
	calls   []recordedCall
	fail    map[string]error
	results map[string]func(session string) string
}

func (f *fakeCaller) Call(_ context.Context, session, method string, params, result any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, recordedCall{session: session, method: method, params: params})

	if err := f.fail[method]; err != nil {
		return err
	}

	if answer, ok := f.results[method]; ok && result != nil {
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

func (f *fakeCaller) last(method string) (recordedCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method {
			return f.calls[i], true
		}
	}

	return recordedCall{}, false
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// THE ONE SCREENCAST RUNS ON THE PAGE BEING WATCHED, AND ONLY WHILE ANYONE WATCHES: the
// newest page, or the one a viewer chose while it lasts.
func TestTheScreencastFollowsTheWatchedPage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h := newHub(f, quiet())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go h.run(ctx)

		h.addPage("S1", "T1", "https://a.example/", "A")
		synctest.Wait()

		if got := f.of("Page.startScreencast"); len(got) != 0 {
			t.Fatalf("a screencast started with nobody watching: %v", got)
		}

		v, ok := h.join(false)
		if !ok {
			t.Fatal("a viewer could not join")
		}

		synctest.Wait()

		h.addPage("S2", "T2", "https://b.example/", "B")
		synctest.Wait()

		h.choose("T1")
		synctest.Wait()

		h.choose("T9")
		synctest.Wait()

		h.leave(v)
		synctest.Wait()

		if got, want := f.of("Page.startScreencast"), []string{"S1", "S2", "S1"}; !slices.Equal(got, want) {
			t.Errorf("screencasts started on %v, want %v", got, want)
		}

		if got, want := f.of("Page.stopScreencast"), []string{"S1", "S2", "S1"}; !slices.Equal(got, want) {
			t.Errorf("screencasts stopped on %v, want %v", got, want)
		}
	})
}

// A WATCHED PAGE THAT GOES TAKES ITS SCREENCAST WITH IT, and the next is watched.
func TestAPageThatGoesHandsTheViewToTheNext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h := newHub(f, quiet())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go h.run(ctx)

		h.addPage("S1", "T1", "", "")
		h.addPage("S2", "T2", "", "")
		_, _ = h.join(false)
		synctest.Wait()

		h.removePage("", "T2")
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
func parseFrame(t *testing.T, msg []byte) (map[string]float64, []byte) {
	t.Helper()

	if len(msg) < 9 || msg[0] != kindFrame {
		t.Fatalf("not a frame: %q", msg)
	}

	payload := msg[5:]
	n := binary.BigEndian.Uint32(payload[:4])

	var meta map[string]float64
	if err := json.Unmarshal(payload[4:4+n], &meta); err != nil {
		t.Fatal(err)
	}

	return meta, payload[4+n:]
}

// A FRAME FROM THE WATCHED PAGE REACHES EVERY VIEWER, AS ITS LATEST, and every frame is
// acknowledged whatever becomes of it.
func TestAFrameReachesEveryViewerAsItsLatest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h := newHub(f, quiet())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go h.run(ctx)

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
				if string(img) != "second" || meta["width"] != 390 || meta["height"] != 700 {
					t.Errorf("%s was sent %q with %v, want the latest frame", name, img, meta)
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

// ctrlKinds drains v's queued messages, as their kinds and payloads.
func ctrlKinds(v *viewer) ([]byte, [][]byte) {
	var (
		kinds    []byte
		payloads [][]byte
	)

	for {
		select {
		case m := <-v.ctrl:
			kinds = append(kinds, m[0])
			payloads = append(payloads, m[5:])
		default:
			return kinds, payloads
		}
	}
}

// ONLY THE VIEWER HOLDING INPUT, ON THE INPUT PORT, REACHES THE PAGE, and the newest to
// join there takes input from the one before.
func TestOnlyTheInputHolderReachesThePage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h := newHub(f, quiet())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go h.run(ctx)

		h.addPage("S1", "T1", "", "")

		view, _ := h.join(false)
		first, _ := h.join(true)
		synctest.Wait()

		text := map[string]any{"text": "typed"}

		h.dispatch(ctx, view, "Input.insertText", text)
		h.dispatch(ctx, first, "Input.insertText", text)

		second, _ := h.join(true)
		synctest.Wait()

		h.dispatch(ctx, first, "Input.insertText", text)
		h.dispatch(ctx, second, "Input.insertText", text)

		if got := f.of("Input.insertText"); !slices.Equal(got, []string{"S1", "S1"}) {
			t.Errorf("input reached the page %d times (%v), want twice: the first holder's, then the second's", len(got), got)
		}

		kinds, payloads := ctrlKinds(first)

		lost := false

		for i, k := range kinds {
			if k == kindInput && string(payloads[i]) == `{"held":false}` {
				lost = true
			}
		}

		if !lost {
			t.Error("the first holder was not told it lost input")
		}

		_, viewPayloads := ctrlKinds(view)
		if !slices.ContainsFunc(viewPayloads, func(p []byte) bool { return string(p) == `{"held":false}` }) {
			t.Error("the view was not told it holds no input")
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

		h := newHub(f, quiet())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go h.run(ctx)

		h.addPage("S1", "T1", "", "")

		time.Sleep(time.Second)
		synctest.Wait()

		if got := f.of("Runtime.evaluate"); len(got) != 0 {
			t.Fatalf("the focus was read with nobody watching: %v", got)
		}

		v, _ := h.join(false)
		synctest.Wait()
		ctrlKinds(v)

		time.Sleep(focusEvery)
		synctest.Wait()

		kinds, payloads := ctrlKinds(v)
		if !slices.Equal(kinds, []byte{kindFocus}) {
			t.Fatalf("the viewer was told %q, want one focus", kinds)
		}

		var got Focus
		if err := json.Unmarshal(payloads[0], &got); err != nil {
			t.Fatal(err)
		}

		if want := (Focus{Tag: "input", Type: "email", InputMode: "email", Autocomplete: "username"}); got != want {
			t.Errorf("focus %+v, want %+v", got, want)
		}

		// THE SAME FOCUS AGAIN IS NOT TOLD AGAIN.
		time.Sleep(focusEvery)
		synctest.Wait()

		if kinds, _ := ctrlKinds(v); len(kinds) != 0 {
			t.Errorf("an unchanged focus was told again: %q", kinds)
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

		kinds, payloads = ctrlKinds(v)
		if len(kinds) != 1 || string(payloads[0]) != string(mustMarshal(t, Focus{})) {
			t.Errorf("after focus left the field the viewer was told %q %q", kinds, payloads)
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
	ctrlKinds(v)

	h.close()

	select {
	case <-v.done:
	default:
		t.Error("a viewer outlived its browser")
	}

	if kinds, _ := ctrlKinds(v); !slices.Contains(kinds, kindEnded) {
		t.Errorf("the viewer was told %q, and not that the browser ended", kinds)
	}

	if _, ok := h.join(true); ok {
		t.Error("a viewer joined an ended browser")
	}
}

// A VIEWER ON THE CONNECTION SPEAKS FRAMES: it hears whether it holds input, and on the
// input port what it types reaches the page; on the view port nothing it sends but a
// choice of page is acted on.
func TestAViewerSpeaksFramesOverItsConnection(t *testing.T) {
	t.Parallel()

	for _, input := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeCaller{}
			h := newHub(f, quiet())

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			go h.run(ctx)

			h.addPage("S1", "T1", "", "")

			node, guest := net.Pipe()
			served := make(chan struct{})

			go func() {
				defer close(served)

				serveViewer(ctx, guest, h, input, quiet())
			}()

			kind, payload, err := readLiveFrame(node, maxEngineFrame)
			if err != nil || kind != kindInput {
				t.Fatalf("first frame %q %q, %v", kind, payload, err)
			}

			if want := map[bool]string{false: `{"held":false}`, true: `{"held":true}`}[input]; string(payload) != want {
				t.Errorf("told %s, want %s", payload, want)
			}

			go func() {
				for {
					if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
						return
					}
				}
			}()

			synctest.Wait()

			if err := writeLiveFrame(node, kindText, []byte(`{"text":"hello"}`)); err != nil {
				t.Fatal(err)
			}

			if err := writeLiveFrame(node, kindPointer, []byte(`{"type":"down","x":10,"y":20,"button":"left","clicks":1}`)); err != nil {
				t.Fatal(err)
			}

			synctest.Wait()

			got := len(f.of("Input.insertText")) + len(f.of("Input.dispatchMouseEvent"))
			if input && got != 2 {
				t.Errorf("the input port's typing reached the page %d times, want 2", got)
			}

			if !input && got != 0 {
				t.Errorf("the view port's typing reached the page %d times", got)
			}

			_ = node.Close()
			<-served
		})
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

	method, params, ok := inputEvent(kindText, []byte(`{"text":"hunter2-secret"}`))
	if !ok {
		t.Fatal("a text event was refused")
	}

	h.dispatch(t.Context(), v, method, params)

	if !strings.Contains(logged.String(), "not delivered") {
		t.Fatalf("the failure was not logged at all: %q", logged.String())
	}

	if strings.Contains(logged.String(), "hunter2") {
		t.Errorf("the log carries what was typed: %q", logged.String())
	}
}

// AN INPUT FRAME IS HELD TO WHAT A PERSON'S POINTER, FINGER OR KEYBOARD SENDS.
func TestInputEventsAreHeldToTheirBounds(t *testing.T) {
	t.Parallel()

	good := map[string]struct {
		kind   byte
		body   string
		method string
	}{
		"a click":       {kindPointer, `{"type":"down","x":1.5,"y":2,"button":"left","buttons":1,"clicks":1}`, "Input.dispatchMouseEvent"},
		"a wheel":       {kindPointer, `{"type":"wheel","x":1,"y":2,"dy":-120}`, "Input.dispatchMouseEvent"},
		"a touch":       {kindTouch, `{"type":"start","points":[{"x":1,"y":2,"id":0}]}`, "Input.dispatchTouchEvent"},
		"a touch's end": {kindTouch, `{"type":"end","points":[]}`, "Input.dispatchTouchEvent"},
		"a key":         {kindKey, `{"type":"down","key":"Enter","code":"Enter","key_code":13}`, "Input.dispatchKeyEvent"},
		"text":          {kindText, `{"text":"héllo"}`, "Input.insertText"},
	}

	for name, c := range good {
		if method, _, ok := inputEvent(c.kind, []byte(c.body)); !ok || method != c.method {
			t.Errorf("%s: %q, %v; want %s", name, method, ok, c.method)
		}
	}

	bad := map[string]struct {
		kind byte
		body string
	}{
		"a pointer type there is not": {kindPointer, `{"type":"teleport","x":1,"y":2}`},
		"a coordinate past the bound": {kindPointer, `{"type":"move","x":1e9,"y":2}`},
		"a negative coordinate":       {kindPointer, `{"type":"move","x":-1,"y":2}`},
		"a button there is not":       {kindPointer, `{"type":"down","x":1,"y":2,"button":"thumb"}`},
		"an unknown field":            {kindPointer, `{"type":"move","x":1,"y":2,"script":"x"}`},
		"a touch start with no point": {kindTouch, `{"type":"start","points":[]}`},
		"a touch end with a point":    {kindTouch, `{"type":"end","points":[{"x":1,"y":1,"id":0}]}`},
		"eleven fingers":              {kindTouch, `{"type":"move","points":[` + strings.Repeat(`{"x":1,"y":1,"id":0},`, 10) + `{"x":1,"y":1,"id":0}]}`},
		"a key name past the bound":   {kindKey, `{"type":"down","key":"` + strings.Repeat("a", maxKeyText+1) + `"}`},
		"a key type there is not":     {kindKey, `{"type":"press","key":"a"}`},
		"no text":                     {kindText, `{"text":""}`},
		"text past the bound":         {kindText, `{"text":"` + strings.Repeat("a", maxInsertText+1) + `"}`},
		"a kind there is not":         {'z', `{}`},
	}

	for name, c := range bad {
		if method, _, ok := inputEvent(c.kind, []byte(c.body)); ok {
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
