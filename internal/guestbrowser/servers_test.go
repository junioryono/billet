package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
		served <- serveCDP(ctx, l, func() (int, string, bool) { return 0, "", false }, quiet())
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
	ctrlKinds(v)

	h.updatePage("T1", "https://a.example/next", "Next")
	h.updatePage("T1", "https://a.example/next", "Next")
	h.updatePage("T9", "https://b.example/", "B")

	kinds, payloads := ctrlKinds(v)
	if !slices.Equal(kinds, []byte{kindPages}) {
		t.Fatalf("told %q, want the pages once", kinds)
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
