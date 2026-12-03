package guestbrowser

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// THE LIVE VIEW, ON ViewPort AND InputPort, IS FRAMES BOTH WAYS: a kind byte, a
// four-byte big-endian length, and the payload. The engine sends the watched page's
// screencast, the focused field, the pages there are and whether this viewer holds
// input. On ViewPort nothing a viewer sends is acted on. On InputPort the viewer that
// joined last holds input: it may choose the page to watch and send pointer, touch, key
// and text events, each naming the page and the document it was watching, as a frame
// names them, so an event meant for one document is dropped once its page has gone or
// committed another; and nothing is taken for a document until a frame of it was sent. One screencast runs, on the page being watched, and every viewer is
// sent its latest frame and its latest list of pages and focus: one that cannot keep up
// misses some rather than holding the others back. Input is dispatched and never
// recorded, and nothing a page shows or a person types reaches a log.

// The frame kinds.
const (
	// From the engine.
	kindFrame   byte = 'f' // a meta length (four bytes), the meta's JSON, and a JPEG
	kindFocus   byte = 'c' // Focus as JSON
	kindPages   byte = 't' // the pages as JSON
	kindInput   byte = 'i' // {"held": bool}
	kindEnded   byte = 'e' // no payload: there is no browser, or it has ended
	kindRefused byte = 'r' // no payload: too many viewers
	// From a viewer on InputPort holding input; dropped from any other.
	kindSelect  byte = 's' // {"id": page}
	kindPointer byte = 'p'
	kindTouch   byte = 'o'
	kindKey     byte = 'k'
	kindText    byte = 'x' // {"page": page, "text": "..."}
)

// The live view's bounds. A view and an input connection are counted apart, so views
// cannot take the input port's room.
const (
	maxViewerFrame   = 64 << 10
	maxEngineFrame   = 16 << 20
	maxViewers       = 8
	maxInputViewers  = 2
	maxPages         = 64
	maxPageText      = 2048
	maxInsertText    = 8192
	maxKeyText       = 32
	maxCoordinate    = 100_000
	viewerWriteBound = 10 * time.Second
	inputCallBound   = 5 * time.Second
	castCallBound    = 10 * time.Second
	viewerControl    = 8
	// pendingViewers is how many connections a port holds beyond its viewers, joined,
	// turned away or ended and still saying so; one more is closed at once. An ended
	// viewer is given endedWriteBound to be told, so its room comes back soon.
	pendingViewers  = 4
	endedWriteBound = time.Second
	// castRetry and castRetryMax are the backoff of a screencast that did not start, on
	// a page still being watched.
	castRetry    = time.Second
	castRetryMax = 30 * time.Second
	focusEvery   = 250 * time.Millisecond
	castQuality  = 70
	castMaxSide  = 1920
)

// errViewerFrame is a viewer's frame past the bound.
var errViewerFrame = errors.New("guestbrowser: a live-view frame over the bound")

// writeLiveFrame writes one frame.
func writeLiveFrame(w io.Writer, kind byte, payload []byte) error {
	_, err := w.Write(frameBytes(kind, payload))

	return err
}

// readLiveFrame reads one frame of at most limit bytes of payload.
func readLiveFrame(r io.Reader, limit int) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}

	n := binary.BigEndian.Uint32(hdr[1:])
	if int64(n) > int64(limit) {
		return 0, nil, errViewerFrame
	}

	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}

	return hdr[0], payload, nil
}

func frameBytes(kind byte, payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)

	return buf
}

// livePage is one page there is to watch. doc is its document's number, never reused
// in a browser and new at every commit of its main frame: a page's target outlives a
// navigation, so an event bound to the target alone would follow the tab to the next
// site. shown says a frame of that document was sent.
type livePage struct {
	session string
	target  string
	order   uint64
	doc     uint64
	shown   bool
	url     string
	title   string
}

// viewer is one connection watching. What changes often waits in a slot of one, the
// latest replacing what was not yet written; ctrl carries the few messages that must
// each arrive (whether it holds input, that the browser ended).
type viewer struct {
	input bool
	seq   uint64
	// endBy is when an ended viewer's last writes must be done, or zero while it lasts;
	// deadlineMu orders choosing a write's deadline with setting it, so an end's never
	// gives way to a write's longer one.
	deadlineMu sync.Mutex
	endBy      time.Time
	frame      chan []byte
	pages      chan []byte
	focus      chan []byte
	ctrl       chan []byte
	done       chan struct{}
	once       sync.Once
}

func newViewer(input bool) *viewer {
	return &viewer{input: input, frame: make(chan []byte, 1), pages: make(chan []byte, 1),
		focus: make(chan []byte, 1), ctrl: make(chan []byte, viewerControl), done: make(chan struct{})}
}

func (v *viewer) end() { v.once.Do(func() { close(v.done) }) }

// latest leaves msg as the one waiting in slot, replacing any not yet written. Only
// the hub sends, under its lock, so nothing races it to the slot.
func latest(slot chan []byte, msg []byte) {
	select {
	case <-slot:
	default:
	}

	select {
	case slot <- msg:
	default:
	}
}

// sendCtrl queues a message that must arrive; a viewer that has let its queue fill is
// not reading, and is ended.
func (v *viewer) sendCtrl(msg []byte) {
	select {
	case v.ctrl <- msg:
	default:
		v.end()
	}
}

// hub is one browser's live view: its pages, the screencast on the one being watched,
// and its viewers.
//
// LOCK ORDER: input, then mu. input is held across a whole dispatch and across a change
// of who holds input, so an event a replaced holder sent can never be dispatched after
// the takeover.
type hub struct {
	cdp  cdpCaller
	log  *slog.Logger
	kick chan struct{}

	// input is a lock of one slot, a channel so that a wait on it is one a test's bubble
	// can see.
	input chan struct{}
	// acks are the screencast's frame acknowledgements under way, added only by the
	// events loop that hands the hub its frames and waited for by that loop when it ends:
	// a WaitGroup added to while it is waited on panics.
	acks sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	pages    []livePage
	docs     uint64
	joined   uint64
	selected string
	casting  string
	last     []byte
	world    int64
	// retry is the backoff of the screencast that did not start on retrySession, not to
	// be tried again before nextTry; retryTimer is the one timer that pokes then.
	retry        time.Duration
	retrySession string
	nextTry      time.Time
	retryTimer   *time.Timer
	// order is the next page's place, for pages added without one of their own.
	order   uint64
	viewers map[*viewer]struct{}
	inputs  int
	holder  *viewer
	focus   Focus
}

func newHub(cdp cdpCaller, log *slog.Logger) *hub {
	return &hub{cdp: cdp, log: log, kick: make(chan struct{}, 1), input: make(chan struct{}, 1),
		viewers: map[*viewer]struct{}{}}
}

func (h *hub) lockInput()   { h.input <- struct{}{} }
func (h *hub) unlockInput() { <-h.input }

func (h *hub) poke() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

// currentLocked is the page being watched: the one the input holder chose while it
// lasts, and otherwise the newest.
func (h *hub) currentLocked() (livePage, bool) {
	if h.selected != "" {
		if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.target == h.selected }); i >= 0 {
			return h.pages[i], true
		}
	}

	if len(h.pages) == 0 {
		return livePage{}, false
	}

	return h.pages[len(h.pages)-1], true
}

// castingLocked is the page being cast.
func (h *hub) castingLocked() (livePage, bool) {
	if h.casting == "" {
		return livePage{}, false
	}

	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == h.casting }); i >= 0 {
		return h.pages[i], true
	}

	return livePage{}, false
}

// castLocked makes session the one cast, with nothing yet of it: no world, no focus,
// no frame, and so no input until one is shown.
func (h *hub) castLocked(session string) {
	h.casting = session
	h.forgetDocumentLocked()

	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session }); i >= 0 {
		h.pages[i].shown = false
	}

	h.tellPagesLocked()
}

// forgetDocumentLocked drops everything of the cast page's document: its world, its
// focus, the frame kept and every frame still waiting for a viewer.
func (h *hub) forgetDocumentLocked() {
	h.world = 0
	h.last = nil

	for v := range h.viewers {
		select {
		case <-v.frame:
		default:
		}
	}

	h.focus = Focus{}
	h.tellFocusLocked()
}

// run keeps the one screencast on the page being watched while anyone watches, and
// reads its focused field on a loop of its own, until ctx ends. It is the only caller
// of start and stop, so they never interleave.
func (h *hub) run(ctx context.Context) {
	var focus sync.WaitGroup
	defer focus.Wait()

	focus.Go(func() { h.watchFocus(ctx) })

	defer func() {
		h.mu.Lock()
		if h.retryTimer != nil {
			h.retryTimer.Stop()
		}
		h.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.kick:
		}

		h.mu.Lock()

		want := ""
		if len(h.viewers) > 0 && !h.closed {
			if p, ok := h.currentLocked(); ok {
				want = p.session
			}
		}

		have := h.casting

		// A PAGE WHOSE SCREENCAST DID NOT START IS NOT TRIED AGAIN BEFORE ITS TIME, however
		// often the loop is woken; another page wanted starts the backoff over.
		if want != h.retrySession {
			h.retry, h.retrySession = 0, ""
		} else if want != "" && time.Now().Before(h.nextTry) {
			want = have
		}

		// CAST BEFORE IT IS STARTED: Chrome's first frame can arrive before the start's
		// answer, and a static page sends no second.
		if want != have {
			h.castLocked(want)
		}
		h.mu.Unlock()

		if want == have {
			continue
		}

		if have != "" {
			callBounded(ctx, h.cdp, have, "Page.stopScreencast", nil)
		}

		if want == "" {
			continue
		}

		// IN FRONT, since a tab behind another draws nothing to cast.
		callBounded(ctx, h.cdp, want, "Page.bringToFront", nil)

		params := map[string]any{"format": "jpeg", "quality": castQuality, "maxWidth": castMaxSide,
			"maxHeight": castMaxSide, "everyNthFrame": 1}

		err := callBoundedErr(ctx, h.cdp, want, "Page.startScreencast", params, castCallBound)

		h.mu.Lock()

		if err == nil {
			h.retry, h.retrySession = 0, ""
		} else if h.casting == want {
			// TRIED AGAIN, later each time, while the page is still watched: a page that
			// does not change gives no other reason to.
			h.log.Info("could not start the screencast of the watched page")
			h.castLocked("")

			h.retry = min(max(2*h.retry, castRetry), castRetryMax)
			h.retrySession, h.nextTry = want, time.Now().Add(h.retry)

			if h.retryTimer == nil {
				h.retryTimer = time.AfterFunc(h.retry, h.poke)
			} else {
				h.retryTimer.Reset(h.retry)
			}
		}
		h.mu.Unlock()
	}
}

// watchFocus reads the watched page's focused field every focusEvery until ctx ends,
// apart from the screencast's loop, so a slow page never delays a change of page.
func (h *hub) watchFocus(ctx context.Context) {
	look := time.NewTicker(focusEvery)
	defer look.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
			h.pollFocus(ctx)
		}
	}
}

// callBounded sends a command whose refusal changes nothing: a stop, a bring to front
// or an acknowledgement of a page already gone.
func callBounded(ctx context.Context, c cdpCaller, session, method string, params any) {
	_ = callBoundedErr(ctx, c, session, method, params, castCallBound) //nolint:errcheck // see above
}

func callBoundedErr(ctx context.Context, c cdpCaller, session, method string, params any, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	return c.Call(ctx, session, method, params, nil)
}

func callResult(ctx context.Context, c cdpCaller, session, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, castCallBound)
	defer cancel()

	return c.Call(ctx, session, method, params, result)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}

	return b
}

// clip is s cut to at most maxPageText bytes, on a rune boundary.
func clip(s string) string {
	n := maxPageText

	if len(s) <= n {
		return s
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	// A COPY, so the page's whole string is not kept alive by its first 2 KiB.
	return strings.Clone(s[:n])
}

func (h *hub) pagesJSONLocked() []byte {
	type entry struct {
		ID      string `json:"id"`
		URL     string `json:"url"`
		Title   string `json:"title"`
		Watched bool   `json:"watched"`
	}

	out := struct {
		Pages []entry `json:"pages"`
	}{Pages: []entry{}}

	// THE NEWEST maxPages ARE LISTED, and every page is kept: one left off the list
	// comes onto it when another goes.
	for _, p := range h.pages[max(0, len(h.pages)-maxPages):] {
		out.Pages = append(out.Pages, entry{ID: p.target, URL: clip(p.url),
			Title: clip(p.title), Watched: h.casting != "" && p.session == h.casting})
	}

	return mustJSON(out)
}

func (h *hub) tellPagesLocked() {
	msg := frameBytes(kindPages, h.pagesJSONLocked())

	for v := range h.viewers {
		latest(v.pages, msg)
	}
}

func (h *hub) tellFocusLocked() {
	msg := frameBytes(kindFocus, mustJSON(h.focus))

	for v := range h.viewers {
		latest(v.focus, msg)
	}
}

// addPage is a page attached and prepared, after every page added before it.
func (h *hub) addPage(session, target, address, title string) {
	h.mu.Lock()
	order := h.order + 1
	h.mu.Unlock()

	h.addPageAt(order, session, target, address, title)
}

// addPageAt is a page attached and prepared, in its place among the pages by order,
// which is when it attached: a page prepared sooner than one that attached before it is
// still the newer.
func (h *hub) addPageAt(order uint64, session, target, address, title string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed || slices.ContainsFunc(h.pages, func(p livePage) bool { return p.session == session }) {
		return
	}

	h.order = max(h.order, order)
	h.docs++

	at, _ := slices.BinarySearchFunc(h.pages, order, func(p livePage, o uint64) int { return cmp.Compare(p.order, o) })
	h.pages = slices.Insert(h.pages, at, livePage{session: session, target: target, doc: h.docs, order: order,
		url: clip(address), title: clip(title)})
	h.tellPagesLocked()
	h.poke()
}

// removePage is a page detached or destroyed, by its session or its target. The page
// being watched takes its screencast, its world and its focus with it.
func (h *hub) removePage(session, target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.pages = slices.DeleteFunc(h.pages, func(p livePage) bool {
		return (session != "" && p.session == session) || (target != "" && p.target == target)
	})

	if h.casting != "" && !slices.ContainsFunc(h.pages, func(p livePage) bool { return p.session == h.casting }) {
		// GONE WITH ITS PAGE, its waiting frames among it: nothing to stop.
		h.casting = ""
		h.forgetDocumentLocked()
	}

	h.tellPagesLocked()
	h.poke()
}

// updatePage is a page's new address or title, as it is shown; what its document is,
// navigated says.
func (h *hub) updatePage(target, address, title string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	address, title = clip(address), clip(title)

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.target == target })
	if i < 0 || (h.pages[i].url == address && h.pages[i].title == title) {
		return
	}

	h.pages[i].url, h.pages[i].title = address, title
	h.tellPagesLocked()
}

// noDoc is a frame read for a page the hub did not then have, which matches none.
const noDoc uint64 = math.MaxUint64

// docOf is the document session's page is now, or noDoc.
func (h *hub) docOf(session string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()

	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session }); i >= 0 {
		return h.pages[i].doc
	}

	return noDoc
}

// navigated is a commit of the main frame of session's page: a new document, whatever
// its address. What was sent for the last one is dropped, no input is taken until a
// frame of the new one is shown, and nothing of the last is shown or kept.
func (h *hub) navigated(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 {
		return
	}

	h.docs++
	h.pages[i].doc = h.docs
	h.pages[i].shown = false

	if session == h.casting {
		h.forgetDocumentLocked()
	}
}

// screencastFrame is the event's parameters the hub reads.
type screencastFrame struct {
	Data     string `json:"data"`
	Session  int64  `json:"sessionId"`
	Metadata struct {
		OffsetTop       float64 `json:"offsetTop"`
		PageScaleFactor float64 `json:"pageScaleFactor"`
		DeviceWidth     float64 `json:"deviceWidth"`
		DeviceHeight    float64 `json:"deviceHeight"`
		ScrollOffsetX   float64 `json:"scrollOffsetX"`
		ScrollOffsetY   float64 `json:"scrollOffsetY"`
		Timestamp       float64 `json:"timestamp"`
	} `json:"metadata"`
}

// frameMeta is what a viewer is told of a frame: the page and the document it shows,
// which an input event names back, and how it maps onto the page.
type frameMeta struct {
	Page      string  `json:"page"`
	Doc       uint64  `json:"doc"`
	OffsetTop float64 `json:"offset_top"`
	PageScale float64 `json:"page_scale"`
	Width     float64 `json:"width"`
	Height    float64 `json:"height"`
	ScrollX   float64 `json:"scroll_x"`
	ScrollY   float64 `json:"scroll_y"`
	Timestamp float64 `json:"timestamp"`
}

// onFrame acknowledges a screencast frame and, from the page being watched, gives it to
// every viewer.
//
// doc is the document the frame was stamped with as it was read: a frame of a document
// the page has since left, or one nothing stamped, is acknowledged and dropped, never
// labelled the new one's.
func (h *hub) onFrame(ctx context.Context, session string, params json.RawMessage, doc uint64) {
	var f screencastFrame
	if json.Unmarshal(params, &f) != nil {
		return
	}

	// ACKED WHATEVER BECOMES OF IT: Chrome sends nothing more until it is. The ack is the
	// hub's own work, joined when its loop ends.
	h.acks.Go(func() {
		callBounded(ctx, h.cdp, session, "Page.screencastFrameAck", map[string]any{"sessionId": f.Session})
	})

	jpeg, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 || session != h.casting || doc != h.pages[i].doc {
		return
	}

	page := h.pages[i]

	meta := mustJSON(frameMeta{Page: page.target, Doc: page.doc, OffsetTop: f.Metadata.OffsetTop,
		PageScale: f.Metadata.PageScaleFactor, Width: f.Metadata.DeviceWidth, Height: f.Metadata.DeviceHeight,
		ScrollX: f.Metadata.ScrollOffsetX, ScrollY: f.Metadata.ScrollOffsetY, Timestamp: f.Metadata.Timestamp})

	if 4+len(meta)+len(jpeg) > maxEngineFrame {
		return
	}

	payload := make([]byte, 4, 4+len(meta)+len(jpeg))
	binary.BigEndian.PutUint32(payload, uint32(len(meta)))
	payload = append(payload, meta...)
	payload = append(payload, jpeg...)
	frame := frameBytes(kindFrame, payload)

	// KEPT FOR WHOEVER JOINS NEXT: a page that does not change sends no other. And from
	// now its document takes input: someone could have seen it.
	h.last = frame
	h.pages[i].shown = true

	for v := range h.viewers {
		latest(v.frame, frame)
	}
}

// pollFocus reads the watched page's focused field in the engine's own world, making
// the world first when the page has none (a navigation takes it), and tells viewers
// when it changed.
func (h *hub) pollFocus(ctx context.Context) {
	h.mu.Lock()
	session, world := h.casting, h.world
	watched := len(h.viewers) > 0 && !h.closed
	page, _ := h.castingLocked()
	h.mu.Unlock()

	if session == "" || !watched {
		return
	}

	if world == 0 {
		var tree struct {
			FrameTree struct {
				Frame struct {
					ID string `json:"id"`
				} `json:"frame"`
			} `json:"frameTree"`
		}

		if callResult(ctx, h.cdp, session, "Page.getFrameTree", nil, &tree) != nil || tree.FrameTree.Frame.ID == "" {
			return
		}

		var made struct {
			ExecutionContextID int64 `json:"executionContextId"`
		}

		if callResult(ctx, h.cdp, session, "Page.createIsolatedWorld",
			map[string]any{"frameId": tree.FrameTree.Frame.ID, "worldName": liveWorld}, &made) != nil ||
			made.ExecutionContextID == 0 {
			return
		}

		world = made.ExecutionContextID
	}

	var answer struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	err := callResult(ctx, h.cdp, session, "Runtime.evaluate",
		map[string]any{"expression": focusExpression, "contextId": world, "returnByValue": true}, &answer)

	h.mu.Lock()
	defer h.mu.Unlock()

	// THE SAME DOCUMENT OR NOTHING: a page that committed another while this was read
	// is not told what the last one had in focus.
	if now, ok := h.castingLocked(); session != h.casting || !ok || now.doc != page.doc {
		return
	}

	if err != nil {
		// THE WORLD WENT WITH A NAVIGATION: made again on the next look.
		h.world = 0

		return
	}

	h.world = world

	// THE FIELD NAMES ITS DOCUMENT: a new document's field is told even when it is of the
	// same kind as the last one's.
	f := parseFocus(answer.Result.Value)
	if f.Tag != "" {
		f.Page, f.Doc = page.target, page.doc
	}

	if f != h.focus {
		h.focus = f
		h.tellFocusLocked()
	}
}

// join adds a viewer in room of its own port's, answering it or why it was turned away
// (kindEnded, kindRefused). On InputPort it takes input from whoever held it: the
// newest joiner holds input, so where the port is full the oldest input viewer that
// does not hold it is ended to make room. A view never waits on input.
func (h *hub) join(input bool) (*viewer, byte) {
	if input {
		h.lockInput()
		defer h.unlockInput()
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return nil, kindEnded
	}

	if !input && len(h.viewers)-h.inputs >= maxViewers {
		return nil, kindRefused
	}

	if input && h.inputs >= maxInputViewers {
		var oldest *viewer

		for v := range h.viewers {
			if v.input && v != h.holder && (oldest == nil || v.seq < oldest.seq) {
				oldest = v
			}
		}

		if oldest == nil {
			return nil, kindRefused
		}

		oldest.sendCtrl(frameBytes(kindEnded, nil))
		h.removeLocked(oldest)
	}

	h.joined++

	v := newViewer(input)
	v.seq = h.joined
	h.viewers[v] = struct{}{}

	if input {
		h.inputs++

		if h.holder != nil {
			h.holder.sendCtrl(frameBytes(kindInput, []byte(`{"held":false}`)))
		}

		h.holder = v
	}

	v.sendCtrl(frameBytes(kindInput, mustJSON(map[string]bool{"held": input})))
	latest(v.pages, frameBytes(kindPages, h.pagesJSONLocked()))
	latest(v.focus, frameBytes(kindFocus, mustJSON(h.focus)))

	if h.last != nil {
		latest(v.frame, h.last)
	}

	h.poke()

	return v, 0
}

// removeLocked takes v out of the hub and ends it.
func (h *hub) removeLocked(v *viewer) {
	if _, ok := h.viewers[v]; ok {
		delete(h.viewers, v)

		if v.input {
			h.inputs--
		}
	}

	if h.holder == v {
		h.holder = nil
	}

	v.end()
}

// leave removes a viewer. An input viewer's leaving waits for an event in flight, as a
// change of holder does.
func (h *hub) leave(v *viewer) {
	if v.input {
		h.lockInput()
		defer h.unlockInput()
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.removeLocked(v)
	h.poke()
}

// close ends every viewer: the browser is gone.
func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return
	}

	h.closed = true

	for v := range h.viewers {
		v.sendCtrl(frameBytes(kindEnded, nil))
		v.end()
	}

	h.poke()
}

// choose watches the page target, if there is one and v holds input.
func (h *hub) choose(v *viewer, target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !v.input || h.holder != v {
		return
	}

	if slices.ContainsFunc(h.pages, func(p livePage) bool { return p.target == target }) {
		h.selected = target
		h.poke()
	}
}

// dispatch sends one input event from v to the page and document it names, if v holds
// input and that document is the one being watched. The input lock is held throughout,
// so no change of holder can come between the check and the event.
func (h *hub) dispatch(ctx context.Context, v *viewer, ev inputTarget, method string, params any) {
	h.lockInput()
	defer h.unlockInput()

	h.mu.Lock()
	session := h.casting
	h.mu.Unlock()

	// ONE CHECK UNDER ONE LOCK, of the session the event goes to as well as its page and
	// document: two would let a change of cast come between them.
	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, ok := h.castingLocked()

		return ok && p.session == session && p.shown && v.input && h.holder == v && ev.page == p.target &&
			ev.doc == p.doc
	}

	if !still() {
		return
	}

	// CHECKED AGAIN WHEN IT IS WRITTEN: a commit the engine read while the event waited
	// for the pipe has made it the last document's.
	cctx, cancel := context.WithTimeout(ctx, inputCallBound)
	defer cancel()

	err := h.cdp.CallIf(cctx, still, session, method, params, nil)
	if errors.Is(err, errCDPNotSent) {
		return
	}

	if err != nil {
		// THE EVENT IS NOT NAMED: it is what someone typed.
		h.log.Info("an input event was not delivered")
	}
}

// serveLive answers viewers on l until ctx ends: on InputPort with input true, on
// ViewPort with it false. source is the running browser's hub, or nil. When ctx ends it
// closes l and every viewer's connection, and returns once each has ended.
func serveLive(ctx context.Context, l net.Listener, source func() *hub, input bool, log *slog.Logger) error {
	conns := newConnSet(ctx, l)
	defer conns.wait()

	limit := maxViewers + pendingViewers
	if input {
		limit = maxInputViewers + pendingViewers
	}

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if errors.Is(err, net.ErrClosed) {
				return err
			}

			log.Warn("could not accept a viewer; trying again", "error", err)
			sleepCtx(ctx, time.Second)

			continue
		}

		// THE BROWSER IS THE ONE THERE WHEN THE CONNECTION WAS ACCEPTED, or none: a
		// connection never joins a browser started after it came.
		h := source()

		conns.serveUpTo(conn, limit, func() { serveViewer(ctx, conn, h, input, log) })
	}
}

// serveViewer is one viewer's connection, until either end goes.
func serveViewer(ctx context.Context, conn net.Conn, h *hub, input bool, log *slog.Logger) {
	if h == nil {
		turnAway(conn, kindEnded, log)

		return
	}

	v, why := h.join(input)
	if v == nil {
		turnAway(conn, why, log)

		return
	}
	defer h.leave(v)

	written := make(chan struct{})

	// THE WRITER CLOSES THE CONNECTION, once what must arrive (the ended frame among it)
	// has gone, so nothing closes it under that last write.
	go func() {
		defer close(written)
		defer conn.Close()

		writeViewer(conn, v)
	}()

	readViewer(ctx, conn, h, v)
	v.end()
	<-written
}

// turnAway tells a viewer there is nothing to watch, or no room, and nothing more.
func turnAway(conn net.Conn, kind byte, log *slog.Logger) {
	if err := conn.SetWriteDeadline(time.Now().Add(viewerWriteBound)); err != nil {
		return
	}

	if err := writeLiveFrame(conn, kind, nil); err != nil {
		log.Info("a viewer was not told why it was turned away", "error", err)
	}
}

// writeViewer writes what v is sent until it ends or a write fails.
func writeViewer(conn net.Conn, v *viewer) {
	write := func(b []byte, bound time.Duration) bool {
		v.deadlineMu.Lock()

		deadline := time.Now().Add(bound)
		if !v.endBy.IsZero() && v.endBy.Before(deadline) {
			deadline = v.endBy
		}

		_ = conn.SetWriteDeadline(deadline) //nolint:errcheck // a failed write ends it
		v.deadlineMu.Unlock()

		_, err := conn.Write(b)

		return err == nil
	}

	for {
		select {
		case <-v.done:
			// WHAT MUST ARRIVE AND WAS QUEUED BEFORE THE END, the ended frame among it,
			// still goes, within a short bound: an ended viewer's room is wanted back.
			for {
				select {
				case b := <-v.ctrl:
					if !write(b, endedWriteBound) {
						return
					}
				default:
					return
				}
			}
		case b := <-v.ctrl:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}

			// THE END IS THE LAST THING SENT: nothing of the page follows it.
			if b[0] == kindEnded {
				return
			}
		case b := <-v.pages:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		case b := <-v.focus:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		case b := <-v.frame:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		}
	}
}

// readViewer reads v's frames until the connection ends or v does, acting on what v may
// send. An ended v's reader is woken by a deadline, never a close, so its writer can
// still send what must arrive.
func readViewer(ctx context.Context, conn net.Conn, h *hub, v *viewer) {
	go func() {
		<-v.done

		// ONE END FOR WHAT IS LEFT TO WRITE, the write under way among it, so an ended
		// viewer's room comes back within endedWriteBound.
		v.deadlineMu.Lock()
		v.endBy = time.Now().Add(endedWriteBound)
		_ = conn.SetWriteDeadline(v.endBy) //nolint:errcheck // a connection that takes none is closed by its writer
		v.deadlineMu.Unlock()

		_ = conn.SetReadDeadline(time.Now()) //nolint:errcheck // as above
	}()

	for {
		kind, payload, err := readLiveFrame(conn, maxViewerFrame)
		if err != nil {
			return
		}

		// A VIEW THAT MAY NOT TYPE IS ONE ON ViewPort: what it sends is read, so the
		// stream goes on, and dropped, a choice of page with the rest.
		if !v.input {
			continue
		}

		if kind == kindSelect {
			var s struct {
				ID string `json:"id"`
			}

			if decodeStrict(payload, &s) == nil {
				h.choose(v, s.ID)
			}

			continue
		}

		target, method, params, ok := inputEvent(kind, payload)
		if !ok {
			continue
		}

		h.dispatch(ctx, v, target, method, params)
	}
}

// connSet is a server's accepted connections: closed with its listener when its
// context ends, and waited for.
type connSet struct {
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
	stop   func() bool
	l      net.Listener
}

// newConnSet ties l and every connection it is given to ctx.
func newConnSet(ctx context.Context, l net.Listener) *connSet {
	s := &connSet{conns: map[net.Conn]struct{}{}, l: l}
	s.stop = context.AfterFunc(ctx, s.closeAll)

	return s
}

func (s *connSet) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	_ = s.l.Close()

	for c := range s.conns {
		_ = c.Close()
	}
}

// serve runs f for conn in a goroutine of its own, closing conn when f returns; a
// connection accepted after the end is closed at once.
func (s *connSet) serve(conn net.Conn, f func()) { s.serveUpTo(conn, math.MaxInt, f) }

// serveUpTo is serve while the set holds fewer than limit connections; one past it is
// closed at once, before anything is spent on it.
func (s *connSet) serveUpTo(conn net.Conn, limit int, f func()) {
	s.mu.Lock()
	if s.closed || len(s.conns) >= limit {
		s.mu.Unlock()

		_ = conn.Close()

		return
	}

	s.conns[conn] = struct{}{}
	s.mu.Unlock()

	s.wg.Go(func() {
		defer func() {
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()

			_ = conn.Close()
		}()

		f()
	})
}

// wait closes the listener and every connection, whatever ended the server, and waits
// for every connection's work to end: a server that failed leaves no client waiting.
func (s *connSet) wait() {
	s.stop()
	s.closeAll()
	s.wg.Wait()
}

// finite says x is a number within the coordinate bound.
func finite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Abs(x) <= maxCoordinate
}

var (
	mouseTypes = map[string]string{"down": "mousePressed", "up": "mouseReleased", "move": "mouseMoved",
		"wheel": "mouseWheel"}
	mouseButtons = []string{"none", "left", "middle", "right", "back", "forward"}
	touchTypes   = map[string]string{"start": "touchStart", "move": "touchMove", "end": "touchEnd",
		"cancel": "touchCancel"}
	keyTypes = map[string]string{"down": "keyDown", "up": "keyUp", "raw": "rawKeyDown", "char": "char"}
)

type pointerEvent struct {
	Page      string  `json:"page"`
	Doc       uint64  `json:"doc"`
	Type      string  `json:"type"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Button    string  `json:"button"`
	Buttons   int     `json:"buttons"`
	Clicks    int     `json:"clicks"`
	DeltaX    float64 `json:"dx"`
	DeltaY    float64 `json:"dy"`
	Modifiers int     `json:"modifiers"`
}

type touchPoint struct {
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	ID int     `json:"id"`
}

type touchEvent struct {
	Page      string       `json:"page"`
	Doc       uint64       `json:"doc"`
	Type      string       `json:"type"`
	Points    []touchPoint `json:"points"`
	Modifiers int          `json:"modifiers"`
}

type keyEvent struct {
	Page      string `json:"page"`
	Doc       uint64 `json:"doc"`
	Type      string `json:"type"`
	Key       string `json:"key"`
	Code      string `json:"code"`
	Text      string `json:"text"`
	KeyCode   int    `json:"key_code"`
	Location  int    `json:"location"`
	Modifiers int    `json:"modifiers"`
}

type textEvent struct {
	Page string `json:"page"`
	Doc  uint64 `json:"doc"`
	Text string `json:"text"`
}

// inputTarget is the page and document an input event names.
type inputTarget struct {
	page string
	doc  uint64
}

func (t inputTarget) named() bool { return t.page != "" && t.doc != 0 }

// inputEvent is a viewer's input frame as the page and document it names and the CDP
// command it becomes, held to bounds a person's pointer, finger or keyboard keeps to.
// Anything else, an event that names no page or document among it, is dropped.
func inputEvent(kind byte, payload []byte) (inputTarget, string, any, bool) {
	switch kind {
	case kindPointer:
		var e pointerEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := mouseTypes[e.Type]
		if e.Button == "" {
			e.Button = "none"
		}

		if !ok || !(inputTarget{e.Page, e.Doc}).named() || !finite(e.X) || !finite(e.Y) || !finite(e.DeltaX) || !finite(e.DeltaY) ||
			e.X < 0 || e.Y < 0 || !slices.Contains(mouseButtons, e.Button) || e.Buttons < 0 || e.Buttons > 31 ||
			e.Clicks < 0 || e.Clicks > 3 || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchMouseEvent", map[string]any{"type": t, "x": e.X, "y": e.Y,
			"button": e.Button, "buttons": e.Buttons, "clickCount": e.Clicks, "deltaX": e.DeltaX,
			"deltaY": e.DeltaY, "modifiers": e.Modifiers}, true
	case kindTouch:
		var e touchEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := touchTypes[e.Type]
		ending := e.Type == "end" || e.Type == "cancel"

		if !ok || !(inputTarget{e.Page, e.Doc}).named() || len(e.Points) > maxTouchPoints || (ending && len(e.Points) != 0) ||
			(!ending && len(e.Points) == 0) || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		points := make([]map[string]any, 0, len(e.Points))

		for _, p := range e.Points {
			if !finite(p.X) || !finite(p.Y) || p.X < 0 || p.Y < 0 || p.ID < 0 || p.ID > 1<<20 {
				return inputTarget{}, "", nil, false
			}

			points = append(points, map[string]any{"x": p.X, "y": p.Y, "id": p.ID})
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchTouchEvent", map[string]any{"type": t, "touchPoints": points,
			"modifiers": e.Modifiers}, true
	case kindKey:
		var e keyEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := keyTypes[e.Type]
		if !ok || !(inputTarget{e.Page, e.Doc}).named() || len(e.Key) > maxKeyText || len(e.Code) > maxKeyText || len(e.Text) > maxKeyText ||
			!utf8.ValidString(e.Key+e.Code+e.Text) || e.KeyCode < 0 || e.KeyCode > 255 || e.Location < 0 ||
			e.Location > 3 || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		params := map[string]any{"type": t, "key": e.Key, "code": e.Code, "windowsVirtualKeyCode": e.KeyCode,
			"location": e.Location, "modifiers": e.Modifiers}
		if e.Text != "" {
			params["text"] = e.Text
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchKeyEvent", params, true
	case kindText:
		var e textEvent
		if decodeStrict(payload, &e) != nil || !(inputTarget{e.Page, e.Doc}).named() || e.Text == "" || len(e.Text) > maxInsertText ||
			!utf8.ValidString(e.Text) {
			return inputTarget{}, "", nil, false
		}

		return inputTarget{e.Page, e.Doc}, "Input.insertText", map[string]any{"text": e.Text}, true
	}

	return inputTarget{}, "", nil, false
}
