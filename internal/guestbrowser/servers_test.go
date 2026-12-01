package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return l
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// A VIEWER WITH NO BROWSER TO WATCH IS TOLD SO, and the live server ends with its context.
func TestTheLiveServerTurnsAwayAViewerOfNoBrowser(t *testing.T) {
	t.Parallel()

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- serveLive(ctx, l, func() *hub { return nil }, true, quiet()) }()

	conn := dial(t, l.Addr().String())

	kind, payload, err := readLiveFrame(conn, maxEngineFrame)
	if err != nil || kind != kindEnded || len(payload) != 0 {
		t.Errorf("a viewer of no browser was told %q %q, %v; want that it ended", kind, payload, err)
	}

	cancel()

	if err := <-served; err != nil {
		t.Errorf("serveLive = %v after its context ended", err)
	}
}

// THE PROXY SERVES UNTIL ITS CONTEXT ENDS, refusing all while no browser runs.
func TestTheCDPServerEndsWithItsContext(t *testing.T) {
	t.Parallel()

	l := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() {
		served <- serveCDP(ctx, l, func() (endpoint, bool) { return endpoint{}, false }, quiet())
	}()

	if code, _, _ := request(t, l.Addr().String(), upgrade("/devtools/browser", "")); code != 503 {
		t.Errorf("with no browser: %d, want 503", code)
	}

	cancel()

	if err := <-served; err != nil {
		t.Errorf("serveCDP = %v after its context ended", err)
	}
}

func TestOnlyABrowserTargetsPathIsOne(t *testing.T) {
	t.Parallel()

	if !validBrowserPath(testBrowserPath) {
		t.Errorf("%s was refused", testBrowserPath)
	}

	for _, p := range []string{"/devtools/browser", "/devtools/page/0123456789ABCDEF0123456789ABCDEF",
		testBrowserPath + "/x", "/devtools/browser/294A507A-4842-4196-9536-7C06AD20D1DC"} {
		if validBrowserPath(p) {
			t.Errorf("%s was taken as a browser target's path", p)
		}
	}
}

// A PAGE'S NEW ADDRESS AND TITLE REACH ITS VIEWERS; ONE THAT IS NOT A PAGE CHANGES NOTHING.
func TestAPagesNewAddressIsToldToViewers(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	h.addPage("S1", "T1", "https://a.example/", "A")

	v, _ := h.join(false)
	drain(v)

	h.updatePage("T1", "https://a.example/next", "Next")

	d := drain(v)
	if !slices.Equal(d.kinds, []byte{kindPages}) {
		t.Fatalf("told %q, want the pages", d.kinds)
	}

	payloads := d.payloads

	// THE SAME AGAIN, OR A PAGE THERE IS NOT, TELLS NOTHING.
	h.updatePage("T1", "https://a.example/next", "Next")
	h.updatePage("T9", "https://b.example/", "B")

	if again := drain(v); len(again.kinds) != 0 {
		t.Errorf("an unchanged page, or one there is not, told %q", again.kinds)
	}

	var pages struct {
		Pages []struct {
			ID    string `json:"id"`
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"pages"`
	}

	if err := json.Unmarshal(payloads[0], &pages); err != nil {
		t.Fatal(err)
	}

	if len(pages.Pages) != 1 || pages.Pages[0].URL != "https://a.example/next" || pages.Pages[0].Title != "Next" {
		t.Errorf("the pages are %+v", pages.Pages)
	}
}

// THE VERIFICATION PAGE READS EVERY VALUE THE ENGINE COMPARES.
func TestTheVerificationReadsEveryObservedValue(t *testing.T) {
	t.Parallel()

	ty := reflect.TypeFor[observed]()

	for i := range ty.NumField() {
		tag := ty.Field(i).Tag.Get("json")
		if !strings.Contains(observeScript, tag+":") {
			t.Errorf("the verification page does not read %s", tag)
		}
	}
}

// AN EVALUATION THAT THREW, OR ANSWERED PAST ITS BOUND, IS NO ANSWER; A PAGE IS READY
// ONLY ONCE IT HAS LOADED THE ADDRESS ASKED FOR.
func TestEvaluationsAreHeldToWhatThePageAnswered(t *testing.T) {
	t.Parallel()

	f := &fakeCaller{}
	f.answer("Runtime.evaluate", func(string) string { return `{"exceptionDetails":{},"result":{"value":1}}` })

	var n int
	if err := evaluate(t.Context(), f, "S", "1", &n); err == nil {
		t.Error("an evaluation that threw was believed")
	}

	f.answer("Runtime.evaluate", func(string) string {
		return `{"result":{"value":"` + strings.Repeat("a", maxEvalResult) + `"}}`
	})

	var s string
	if err := evaluate(t.Context(), f, "S", "1", &s); err == nil {
		t.Error("an answer past the bound was believed")
	}

	synctest.Test(t, func(t *testing.T) {
		g := &fakeCaller{}

		href := `"about:blank"`
		g.answer("Runtime.evaluate", func(string) string { return `{"result":{"value":` + href + `}}` })

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := awaitReady(ctx, g, "S", "http://127.0.0.1:1/"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a page that never loaded: %v", err)
		}

		g.answer("Runtime.evaluate", func(string) string { return `{"result":{"value":"http://127.0.0.1:1/"}}` })

		if err := awaitReady(t.Context(), g, "S", "http://127.0.0.1:1/"); err != nil {
			t.Errorf("a loaded page: %v", err)
		}
	})
}

// THE FOUR PORTS ARE WIRED AS THEY SAY: control answers on the control listener, and on
// the view listener nothing is typed while on the input listener it is. All four end
// with their context, and then the engine is ended.
func TestTheFourPortsAreWiredAsTheySay(t *testing.T) {
	t.Parallel()

	f := &fakeCaller{}
	h := newHub(f, quiet())
	h.addPage("S1", "T1", "", "")

	h.mu.Lock()
	h.casting = "S1"
	h.mu.Unlock()

	show(t, t.Context(), h, "S1")

	ls := Listeners{Control: listen(t), CDP: listen(t), View: listen(t), Input: listen(t)}
	b := &fakeBrowsers{report: Report{State: StateIdle}}

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	served := make(chan error, 1)

	go func() {
		served <- serveAll(ctx, b, func() (endpoint, bool) { return endpoint{}, false }, func() *hub { return h },
			ls, quiet(), func(context.Context) { close(ended) })
	}()

	if report, err := Status(t.Context(), dial(t, ls.Control.Addr().String())); err != nil || report.State != StateIdle {
		t.Errorf("the control listener answered %+v, %v", report, err)
	}

	viewers := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()

		return len(h.viewers)
	}

	// THE VIEW FIRST, AND TO ITS END: it is told it does not hold input, sends text, and
	// hangs up its side, and its leaving the hub proves every frame it sent was read,
	// since its frames are read in order. Only then does anyone hold input.
	view := dial(t, ls.View.Addr().String())
	if held := untilHeld(t, view); string(held) != `{"held":false}` {
		t.Fatalf("the view port told its viewer %s", held)
	}

	if err := writeLiveFrame(view, kindText, []byte(`{"page":"T1","doc":1,"text":"from-the-view"}`)); err != nil {
		t.Fatal(err)
	}

	if err := closeWrite(t, view); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(10 * time.Second); viewers() != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the view did not leave once it hung up")
		}

		time.Sleep(10 * time.Millisecond)
	}

	input := dial(t, ls.Input.Addr().String())
	if held := untilHeld(t, input); string(held) != `{"held":true}` {
		t.Fatalf("the input port told its viewer %s", held)
	}

	if err := writeLiveFrame(input, kindText, []byte(`{"page":"T1","doc":1,"text":"from-the-input"}`)); err != nil {
		t.Fatal(err)
	}

	if err := closeWrite(t, input); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(10 * time.Second); viewers() != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the input viewer did not leave once it hung up")
		}

		time.Sleep(10 * time.Millisecond)
	}

	if got := f.texts(); !slices.Equal(got, []string{"from-the-input"}) {
		t.Errorf("the page was typed %q, want what the input listener sent alone", got)
	}

	if code, _, _ := request(t, ls.CDP.Addr().String(), upgrade("/devtools/browser", "")); code != 503 {
		t.Errorf("the CDP listener answered %d with no browser, want 503", code)
	}

	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serveAll = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serveAll waited on its connections past its end")
	}

	select {
	case <-ended:
	default:
		t.Error("the engine was not ended")
	}
}

// A LISTENER THAT FAILS ENDS ITS SERVER, and with it every viewer it was serving: none
// is left waiting on a client that says nothing.
func TestALiveServerWhoseListenerFailsLeavesNoViewer(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	l := listen(t)
	served := make(chan error, 1)

	go func() { served <- serveLive(t.Context(), l, func() *hub { return h }, false, quiet()) }()

	viewer := dial(t, l.Addr().String())
	untilHeld(t, viewer)

	_ = l.Close()

	select {
	case <-served:
	case <-time.After(30 * time.Second):
		t.Fatal("a live server whose listener failed waited on an idle viewer")
	}

	if err := viewer.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	for {
		if _, _, err := readLiveFrame(viewer, maxEngineFrame); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Error("the idle viewer's connection was left open")
			}

			break
		}
	}
}

// closeWrite hangs up conn's sending side.
func closeWrite(t *testing.T, conn net.Conn) error {
	t.Helper()

	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("%T is not a TCP connection", conn)
	}

	return tcp.CloseWrite()
}
