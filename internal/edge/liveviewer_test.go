package edge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/websocket"
	liveview "github.com/junioryono/billet/sdk/live-view"
)

// viewerSID is a session id of a session's shape, which the page reads origins for.
const viewerSID = "0123456789abcdef0123456789abcdef"

// page serves GET path on vr's edge and answers the recorder.
func (vr *viewRig) page(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	rec := httptest.NewRecorder()
	vr.h.ServeHTTP(rec, req)

	return rec
}

// frameAncestors is a page's policy's frame-ancestors directive's sources.
func frameAncestors(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()

	for d := range strings.SplitSeq(rec.Header().Get("Content-Security-Policy"), ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(d), "frame-ancestors "); ok {
			return v
		}
	}

	t.Fatalf("the page's policy names no frame-ancestors: %q", rec.Header().Get("Content-Security-Policy"))

	return ""
}

// THE PAGE MAY BE FRAMED BY ITS SESSION'S APPLICATION'S EMBED ORIGINS AND NOTHING ELSE
// (#1026, ADR-050): the same bytes for every session, its policy naming the origins
// the ledger keeps, X-Frame-Options dropped only then, and every script and style its
// own.
func TestThePageIsFramedByItsApplicationsOriginsAlone(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example", "https://b.example:8443"}}
	vr.views.mu.Unlock()

	rec := vr.page(t, "/browser/sessions/"+viewerSID+"/live")
	if rec.Code != http.StatusOK || rec.Body.String() != string(liveview.Page) {
		t.Fatalf("the page answered %d, %d bytes; want the embedded page", rec.Code, rec.Body.Len())
	}

	if got := frameAncestors(t, rec); got != "https://app.example https://b.example:8443" {
		t.Errorf("frame-ancestors %q, want the application's origins", got)
	}

	if xfo := rec.Header().Values("X-Frame-Options"); len(xfo) != 0 {
		t.Errorf("a page its application embeds carries X-Frame-Options %q, which refuses every frame", xfo)
	}

	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'",
		"connect-src 'self' wss://billet.example.com", "img-src 'none'", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(csp, want+";") {
			t.Errorf("the page's policy %q lacks %q", csp, want)
		}
	}

	if strings.Contains(csp, "unsafe") {
		t.Errorf("the page's policy allows something unsafe: %q", csp)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("the page is served as %q", ct)
	}

	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("the page is served with Cache-Control %q, want the edge's no-store", cc)
	}

	// A FRAME A CROSS-ORIGIN-ISOLATED PAGE MAY LOAD.
	if corp := rec.Header().Get("Cross-Origin-Resource-Policy"); corp != "cross-origin" {
		t.Errorf("the page is served with Cross-Origin-Resource-Policy %q, want cross-origin", corp)
	}

	if coep := rec.Header().Get("Cross-Origin-Embedder-Policy"); coep != "require-corp" {
		t.Errorf("the page is served with Cross-Origin-Embedder-Policy %q, want require-corp", coep)
	}
}

// THE ONE READ IS HELD BY ITS READ, NOT ITS PAGE: a source that never answers keeps the
// read past its page's answer; a page meanwhile waits for it at most its bound, reading
// nothing, and frames nowhere; a page past the line's places frames nowhere at once; and
// once the source returns the next page reads again.
func TestThePagesReadIsHeldByItsReadAndNeverWaitedFor(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.srv.viewerWait = 50 * time.Millisecond

	gate := make(chan struct{})

	var closeGate sync.Once

	release := func() { closeGate.Do(func() { close(gate) }) }

	// THE HELD READ IS LET GO AND JOINED HOWEVER THE TEST ENDS.
	t.Cleanup(func() {
		release()
		waitFor(t, func() bool {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			return vr.views.originsDone == vr.views.originsAsked
		})
	})

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.originsGate = gate
	vr.views.mu.Unlock()

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "'none'" {
		t.Fatalf("a page whose read never answered framed %q", got)
	}

	// THE READ STILL RUNS, holding the slot, after its page answered: every page beside it
	// answers within its bound without reading, while the read is still held (the gate is
	// closed only below, so each answer here came while it was).
	for range 3 {
		if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "'none'" {
			t.Errorf("a page beside a read in flight framed %q", got)
		}
	}

	// THE LINE FULL: a page answers at once, its bound however long.
	vr.srv.viewerWait = time.Hour

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "'none'" {
		t.Errorf("a page past the line framed %q", got)
	}

	for range viewerWaiters {
		<-vr.srv.viewerWaiting
	}

	vr.views.mu.Lock()
	asked, done := vr.views.originsAsked, vr.views.originsDone
	vr.views.mu.Unlock()

	if asked != 1 || done != 0 {
		t.Fatalf("the source was asked %d times and answered %d, want one read still running", asked, done)
	}

	release()

	waitFor(t, func() bool {
		vr.views.mu.Lock()
		defer vr.views.mu.Unlock()

		return vr.views.originsDone == 1 && len(vr.srv.viewerReading) == 0
	})

	vr.views.mu.Lock()
	vr.views.originsGate = nil
	vr.views.mu.Unlock()

	vr.srv.viewerWait = 2 * time.Second

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "https://app.example" {
		t.Errorf("once the read returned, a page framed %q, want the application's origin", got)
	}
}

// A SESSION'S ORIGINS ONCE READ ARE KEPT: a page of a real session is framed as its
// application says while the one read is taken by somebody else, until the keep runs
// out; an id naming no session keeps nothing.
func TestASessionsOriginsAreKeptAWhile(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.mu.Unlock()

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "https://app.example" {
		t.Fatalf("the first page framed %q", got)
	}

	// AN ID NAMING NO SESSION, read with the read free: it frames nowhere and keeps nothing.
	other := strings.Repeat("e", 32)
	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+other+"/live")); got != "'none'" {
		t.Errorf("an id naming no session framed %q", got)
	}

	if kept := vr.srv.viewerKept.get(other, time.Now()); kept != nil {
		t.Errorf("an id naming no session kept %q", kept)
	}

	// THE READ TAKEN BY ANOTHER, and the line full: the kept origins answer, at once.
	vr.srv.viewerReading <- struct{}{}

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "https://app.example" {
		t.Errorf("a page while the read was taken framed %q, want the kept origin", got)
	}

	for range viewerWaiters {
		<-vr.srv.viewerWaiting
	}

	<-vr.srv.viewerReading

	vr.views.mu.Lock()
	asked := vr.views.originsAsked
	vr.views.mu.Unlock()

	if asked != 2 {
		t.Errorf("the source was asked %d times, want twice (the session once, the id naming none once)", asked)
	}

	// THE KEEP RUNS OUT: read again.
	if got := vr.srv.viewerKept.get(viewerSID, time.Now().Add(viewerKeep)); got != nil {
		t.Errorf("origins kept past their keep: %q", got)
	}
}

// THE KEEP COUNTS FROM THE READ'S START, and at its bound one entry goes, the expired
// first, never every one.
func TestTheKeepCountsFromTheReadAndEvictsOneAtItsBound(t *testing.T) {
	t.Parallel()

	var c viewerCache

	// A READ BEGUN 1.9 S AGO, its page still waiting: kept for the keep from its start.
	began := time.Now().Add(-1900 * time.Millisecond)
	c.put("a", []string{"https://a.example"}, began, time.Now().Add(time.Second))

	if got := c.get("a", began.Add(viewerKeep-time.Millisecond)); len(got) != 1 {
		t.Errorf("kept origins read %q just inside the keep from the read's start", got)
	}

	if got := c.get("a", began.Add(viewerKeep)); got != nil {
		t.Errorf("origins read %q at the keep's end from the read's start, after its 1.9 s", got)
	}

	// A READ WHOSE PAGE'S BOUND HAS PASSED keeps nothing.
	c.put("late", []string{"https://late.example"}, began, time.Now().Add(-time.Millisecond))

	if got := c.get("late", time.Now()); got != nil {
		t.Errorf("a read past its page's bound was kept: %q", got)
	}

	// AT THE BOUND: an expired entry goes first, and the warm ones stay.
	var d viewerCache

	now := time.Now()
	later := now.Add(time.Hour)

	d.put("old", []string{"https://old.example"}, now.Add(-time.Hour), later)

	for i := range viewerKeepMost - 1 {
		d.put(fmt.Sprintf("warm-%d", i), []string{"https://w.example"}, now, later)
	}

	d.put("new", []string{"https://new.example"}, now, later)

	if len(d.kept) != viewerKeepMost {
		t.Fatalf("the cache holds %d entries, want its bound of %d", len(d.kept), viewerKeepMost)
	}

	if _, has := d.kept["old"]; has {
		t.Error("the expired entry stayed while a warm one could have gone")
	}

	if d.get("warm-0", now) == nil || d.get("new", now) == nil {
		t.Error("a warm entry, or the new one, went at the bound")
	}

	// AT THE BOUND WITH EVERY ENTRY WARM: one goes, never the bound passed.
	var w viewerCache

	for i := range viewerKeepMost + 3 {
		w.put(fmt.Sprintf("warm-%d", i), []string{"https://w.example"}, now, later)
	}

	if len(w.kept) != viewerKeepMost {
		t.Errorf("an all-warm cache holds %d entries past its bound of %d", len(w.kept), viewerKeepMost)
	}

	if w.get(fmt.Sprintf("warm-%d", viewerKeepMost+2), now) == nil {
		t.Error("the newest entry was not kept at the bound")
	}
}

// WHAT CANNOT BE PROVED FRAMES NOWHERE: a session that does not exist or whose
// application names none, an id of no session's shape (never read), a read that failed
// or took past its bound, a full set of reads, and an origin the ledger holds that the
// parser does not take; each answers the same page with frame-ancestors 'none' and
// X-Frame-Options kept.
func TestAPageWhoseOriginsCannotBeProvedIsFramedNowhere(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set   func(*viewRig)
		id    string
		reads int
		// within, when set, is how soon the page must answer, its source still reading.
		within time.Duration
	}{
		"no such session":             {set: func(*viewRig) {}, id: viewerSID, reads: 1},
		"an id of no session's shape": {set: func(*viewRig) {}, id: "s1", reads: 0},
		"an upper-case id":            {set: func(*viewRig) {}, id: strings.ToUpper("abcdef") + viewerSID[6:], reads: 0},
		"a read that failed": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.views.originsErr = errors.New("ledger busy")
		}, id: viewerSID, reads: 1},
		// A SOURCE THAT IGNORES ITS CONTEXT, held until the test lets it go and then
		// answering whole: the page answers at its bound regardless, and frames nowhere.
		"a read past its bound": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.views.originsGate = make(chan struct{})
			vr.srv.viewerWait = 50 * time.Millisecond
		}, id: viewerSID, reads: 1, within: 30 * time.Second},
		"every read slot taken": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.srv.viewerWait = 50 * time.Millisecond
			for range viewerReads {
				vr.srv.viewerReading <- struct{}{}
			}
		}, id: viewerSID, reads: 0, within: time.Second},
		// THE READ HELD AND EVERY PLACE IN THE LINE TAKEN: nothing at once (a page takes a
		// free read without a place, so the read is held here too).
		"every place in the line taken": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.srv.viewerWait = time.Hour
			for range viewerReads {
				vr.srv.viewerReading <- struct{}{}
			}
			for range viewerWaiters {
				vr.srv.viewerWaiting <- struct{}{}
			}
		}, id: viewerSID, reads: 0, within: time.Second},
		"an origin the parser refuses": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example; script-src *"}}
		}, id: viewerSID, reads: 1},
		"a wildcard the ledger holds": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://*.example"}}
		}, id: viewerSID, reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, true)
			vr.views.mu.Lock()
			tc.set(vr)
			gate := vr.views.originsGate
			vr.views.mu.Unlock()

			// THE HELD READ LET GO once the page has answered without it, or at the page's
			// own bound of 30 s, so a page that waited for it fails here by name rather
			// than at the suite's timeout.
			var once sync.Once

			release := func() {
				if gate != nil {
					once.Do(func() { close(gate) })
				}
			}

			guard := time.AfterFunc(30*time.Second, release)
			t.Cleanup(func() {
				guard.Stop()
				release()
			})

			began := time.Now()
			rec := vr.page(t, "/browser/sessions/"+tc.id+"/live")

			release()

			if took := time.Since(began); tc.within > 0 && took > tc.within {
				t.Errorf("the page took %s to answer, its source still reading; want it within %s", took, tc.within)
			}

			if rec.Code != http.StatusOK || rec.Body.String() != string(liveview.Page) {
				t.Fatalf("answered %d, %d bytes; want the page", rec.Code, rec.Body.Len())
			}

			if got := frameAncestors(t, rec); got != "'none'" {
				t.Errorf("frame-ancestors %q, want 'none'", got)
			}

			if xfo := rec.Header().Get("X-Frame-Options"); xfo != "DENY" {
				t.Errorf("X-Frame-Options %q, want DENY", xfo)
			}

			vr.views.mu.Lock()
			asked := vr.views.originsAsked
			vr.views.mu.Unlock()

			if asked != tc.reads {
				t.Errorf("the ledger was read %d times, want %d", asked, tc.reads)
			}

			// EVERY READ JOINED before the test ends, a late one among them.
			waitFor(t, func() bool {
				vr.views.mu.Lock()
				defer vr.views.mu.Unlock()

				return vr.views.originsDone == vr.views.originsAsked
			})
		})
	}
}

// A PAGE TAKES A FREE READ WITHOUT A PLACE IN THE LINE: with every place taken and the
// read free, a burst one larger than the line is still framed by its origins.
func TestAPageTakesAFreeReadWithEveryPlaceInTheLineTaken(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.mu.Unlock()

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	rec := vr.page(t, "/browser/sessions/"+viewerSID+"/live")

	if got := frameAncestors(t, rec); got != "https://app.example" {
		t.Errorf("frame-ancestors %q with the read free, want the session's origins", got)
	}

	// THE PAGE TOOK NO PLACE AND KEPT NO READ: the line is as the test filled it, and the
	// read is free again once its answer is kept (the rig goes with the test).
	if n := len(vr.srv.viewerWaiting); n != viewerWaiters {
		t.Errorf("%d places in the line are taken after the page, want the %d the test took", n, viewerWaiters)
	}

	waitFor(t, func() bool { return len(vr.srv.viewerReading) == 0 })
}

// THE PAGE'S FILES ARE ITS OWN, BY THEIR NAMES ALONE: each served as what it is, the SDK
// alone readable by another site's page, and any other name refused.
func TestThePagesFilesAreServedByName(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)

	for name, want := range map[string]struct {
		body        []byte
		contentType string
		corp        string
		acao        string
	}{
		"boot.js":  {liveview.Boot, "text/javascript; charset=utf-8", "same-origin", ""},
		"view.js":  {liveview.View, "text/javascript; charset=utf-8", "same-origin", ""},
		"core.js":  {liveview.Core, "text/javascript; charset=utf-8", "same-origin", ""},
		"live.css": {liveview.Style, "text/css; charset=utf-8", "same-origin", ""},
		// THE SDK WITH THIS EDGE'S ORIGIN WRITTEN INTO IT, and nothing else of it changed.
		"sdk.js": {withEdgeLine(liveview.SDK, `  var EDGE = "`+origin+`";`), "text/javascript; charset=utf-8",
			"cross-origin", "*"},
	} {
		rec := vr.page(t, "/browser/live-view/"+name)

		if rec.Code != http.StatusOK || rec.Body.String() != string(want.body) || len(want.body) == 0 {
			t.Errorf("%s answered %d, %d bytes; want its embedded %d", name, rec.Code, rec.Body.Len(), len(want.body))
		}

		h := rec.Header()
		if h.Get("Content-Type") != want.contentType || h.Get("Cross-Origin-Resource-Policy") != want.corp ||
			h.Get("Access-Control-Allow-Origin") != want.acao || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s is served with %v", name, h)
		}
	}

	for _, path := range []string{"/browser/live-view/live.html", "/browser/live-view/embed.go",
		"/browser/live-view/..%2fembed.go", "/browser/live-view/"} {
		if rec := vr.page(t, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", path, rec.Code)
		}
	}
}

// withEdgeLine is sdk with its whole edge line replaced by line, as the test expects the
// edge to serve it; the same words elsewhere (a comment) stay.
func withEdgeLine(sdk []byte, line string) []byte {
	lines := bytes.Split(sdk, []byte("\n"))
	for i, l := range lines {
		if string(l) == sdkEdgeLine {
			lines[i] = []byte(line)
		}
	}

	return bytes.Join(lines, []byte("\n"))
}

// THE SDK'S LINE FOR ITS EDGE IS THERE ONCE, so every edge writes its origin into it; and
// what is written is a JSON string, which no origin's characters end early.
func TestTheSDKNamesTheEdgeThatServesIt(t *testing.T) {
	t.Parallel()

	if n := sdkEdgeLines(liveview.SDK); n != 1 {
		t.Fatalf("the SDK holds its edge's line %d times, want once", n)
	}

	// A LINE THAT IS ONLY MENTIONED (in a comment) IS NOT THE LINE.
	if n := sdkEdgeLines([]byte("// " + sdkEdgeLine + "\n")); n != 0 {
		t.Errorf("a comment naming the line counted %d times", n)
	}

	got, err := sdkFor("https://edge.example:8443")
	if err != nil || !bytes.Contains(got, []byte(`  var EDGE = "https://edge.example:8443";`)) || sdkEdgeLines(got) != 0 {
		t.Errorf("an edge's origin was not written into the SDK: %v", err)
	}

	// WHAT IS NOT EXACTLY AN ORIGIN NAMES NO EDGE, and the edge serves no views.
	for _, bad := range []string{"", "https://edge.example/", "https://edge.example/path", "edge.example",
		`https://edge.example"</script>`, "ftp://edge.example", "https://user@edge.example", "https://edge.example:",
		"https://Edge.example", "https://bücher.example", "https://127.1", "https://a;b.example",
		`https://a"b.example`, "https://edge.0x10"} {
		if _, err := sdkFor(bad); err == nil {
			t.Errorf("the SDK was written to name %q", bad)
		}
	}

	// A LAST LABEL THAT ONLY BEGINS LIKE A NUMBER IS A NAME, as the configuration takes it.
	for _, good := range []string{"https://billet.0xgo", "https://edge.example", "https://127.0.0.1:7718"} {
		if _, err := sdkFor(good); err != nil {
			t.Errorf("the SDK refused %q: %v", good, err)
		}
	}

	for _, bad := range []string{"https://edge."} {
		if _, err := sdkFor(bad); err == nil {
			t.Errorf("the SDK was written to name %q", bad)
		}
	}
}

// AN EDGE THAT SERVES NO VIEWS SERVES NO PAGE.
func TestAnEdgeWithoutViewsServesNoPage(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	for _, path := range []string{"/browser/sessions/" + viewerSID + "/live", "/browser/live-view/sdk.js"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s answered %d on an edge serving no views", path, rec.Code)
		}
	}

	if _, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: time.Hour, Recheck: time.Minute,
		Store: r.store, GitHub: r.gh, API: r.api, Now: time.Now, Log: slog.New(slog.DiscardHandler),
		Views: newFakeViews(t.Context(), false)}); err == nil {
		t.Error("an edge serving views with no bandwidth was built")
	}
}

// A VIEW'S BUDGET IS HELD BETWEEN FRAMES (#1026): within a second's burst nothing waits;
// past it each frame waits what it is past by, never longer than the cap, and nothing is
// owed past the cap, so a large frame holds back none of the small ones after it; a long
// quiet spell earns no more than the burst.
func TestAViewsBudgetIsHeldBetweenFrames(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	p := pace{rate: 1000, cap: 300 * time.Millisecond}

	for i, want := range []time.Duration{0, 0, 300 * time.Millisecond} {
		if got := p.after(500, start); got != want {
			t.Errorf("frame %d of 500 bytes at 1000 a second waits %s, want %s", i+1, got, want)
		}
	}

	// A FRAME AFTER A CUT WAIT is owed its own half second, cut to the cap again.
	if got := p.after(500, start.Add(300*time.Millisecond)); got != 300*time.Millisecond {
		t.Errorf("a frame after a cut wait waits %s, want the cap", got)
	}

	// A FRAME A MINUTE'S WORTH OF THE BUDGET waits the cap and leaves nothing owed past it:
	// a small frame after it waits its own share.
	big := start.Add(10 * time.Second)
	if got := p.after(60_000, big); got != 300*time.Millisecond {
		t.Errorf("a minute's worth waits %s, want the cap", got)
	}

	if got := p.after(10, big.Add(300*time.Millisecond)); got != 10*time.Millisecond {
		t.Errorf("10 bytes after a minute's worth wait %s, want their own 10ms", got)
	}

	// A QUIET MINUTE EARNS A SECOND'S BURST, no more.
	later := start.Add(time.Minute)
	if got := p.after(1000, later); got != 0 {
		t.Errorf("a second's worth after a quiet minute waits %s", got)
	}

	if got := p.after(100, later); got != 100*time.Millisecond {
		t.Errorf("past the burst, 100 bytes wait %s, want 100ms", got)
	}

	if got := (&pace{}).after(1<<30, start); got != 0 {
		t.Errorf("no budget waits %s", got)
	}
}

// THE BUDGET HOLDS THE ENGINE'S FRAMES BACK, EVERY WAIT WITHIN ITS CAP: frames past the
// budget reach the viewer whole and each about the cap after the last, never seconds later
// however small the budget.
func TestTheBudgetHoldsFramesBackWithinItsCap(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget, vr.srv.views.pauseCap = 1, 200*time.Millisecond

	// EACH WAIT AS IT BEGINS, and each read of the engine's stream as it begins: the read
	// after a wait must begin no sooner than the wait's end.
	var waits struct {
		mu    sync.Mutex
		d     []time.Duration
		began []time.Time
		reads []time.Time
	}

	vr.srv.views.waiting = func(d time.Duration) {
		waits.mu.Lock()
		defer waits.mu.Unlock()

		waits.d = append(waits.d, d)
		waits.began = append(waits.began, time.Now())
	}

	vr.views.mu.Lock()
	vr.views.readEntered = func(int) {
		waits.mu.Lock()
		defer waits.mu.Unlock()

		waits.reads = append(waits.reads, time.Now())
	}
	vr.views.mu.Unlock()

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	engine := vr.engineEnd(t)
	sent := frame('f', strings.Repeat("j", 100))

	go func() {
		for range 4 {
			if _, err := engine.Write(sent); err != nil {
				return
			}
		}
	}()

	for i := range 4 {
		got, err := readWithin(s, len(sent), 5*time.Second)
		if err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("frame %d: the viewer read %q (%v)", i+1, got, err)
		}
	}

	// ONE BYTE A SECOND: the relay waited the cap after each frame, exactly, every wait
	// within it, the edge's own record of each wait and not the reader's clock.
	waits.mu.Lock()
	defer waits.mu.Unlock()

	if len(waits.d) < 3 {
		t.Fatalf("the relay waited %d times for four frames past the budget, want at least 3", len(waits.d))
	}

	for i, d := range waits.d {
		if d != 200*time.Millisecond {
			t.Errorf("wait %d was %s, want the cap of 200ms", i+1, d)
		}

		// THE NEXT READ OF THE ENGINE BEGAN ONLY ONCE THE WAIT HAD RUN ITS COURSE.
		next := -1
		for j, at := range waits.reads {
			if at.After(waits.began[i]) {
				next = j

				break
			}
		}

		// THE LAST WAIT MAY HAVE NO READ AFTER IT (no fifth frame); every other must.
		switch {
		case next < 0 && i < len(waits.d)-1:
			t.Errorf("after wait %d the engine was never read again", i+1)
		case next >= 0 && waits.reads[next].Sub(waits.began[i]) < d-10*time.Millisecond:
			t.Errorf("after wait %d the engine was read %s later, before the wait's %s ran out", i+1,
				waits.reads[next].Sub(waits.began[i]), d)
		}
	}
}

// readWithin reads n bytes from r, or fails once d has passed.
func readWithin(r io.Reader, n int, d time.Duration) ([]byte, error) {
	type read struct {
		b   []byte
		err error
	}

	done := make(chan read, 1)

	go func() {
		b := make([]byte, n)
		_, err := io.ReadFull(r, b)
		done <- read{b, err}
	}()

	select {
	case got := <-done:
		return got.b, got.err
	case <-time.After(d):
		return nil, errors.New("nothing read in time")
	}
}

// A VIEW'S END ENDS ITS BUDGET'S WAIT: a revocation while the edge holds the engine's
// next frame back closes the view at once with its code.
func TestAViewsEndEndsItsBudgetsWait(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget, vr.srv.views.pauseCap = 1, time.Minute

	waiting := make(chan time.Duration, 1)
	vr.srv.views.waiting = func(d time.Duration) {
		select {
		case waiting <- d:
		default:
		}
	}

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	engine := vr.engineEnd(t)
	sent := frame('f', strings.Repeat("j", 100))

	go func() {
		for range 2 {
			if _, err := engine.Write(sent); err != nil {
				return
			}
		}
	}()

	if _, err := readWithin(s, len(sent), 10*time.Second); err != nil {
		t.Fatal(err)
	}

	// THE EDGE NOW WAITS, a minute's cap, before it reads the second frame: revoked once
	// the wait has begun.
	select {
	case d := <-waiting:
		if d < 30*time.Second {
			t.Fatalf("the budget's wait is %s, want about the minute's cap", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the budget's wait never began")
	}

	ended := time.Now()

	vr.srv.views.held.end("v1")

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if code := websocket.CloseCode(err); code != websocket.CloseAuthorisationEnded {
			t.Errorf("the view closed with %d (%v), want %d", code, err, websocket.CloseAuthorisationEnded)
		}

		if took := time.Since(ended); took > 5*time.Second {
			t.Errorf("the view took %s to end after its revocation", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a view revoked during its budget's wait never ended")
	}

	// AND THE VIEW LETS EVERYTHING GO, its wait among it: its stream ended and its place
	// given back well within the minute its wait could have taken.
	waitFor(t, func() bool {
		_, ended, _, _ := vr.views.counts()

		vr.srv.views.mu.Lock()
		defer vr.srv.views.mu.Unlock()

		return ended == 1 && vr.srv.views.byApp[appID] == 0
	})
}
