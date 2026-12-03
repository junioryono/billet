package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	liveview "github.com/junioryono/billet/sdk/live-view"
)

// THE LIVE VIEW'S PAGE (#1026, ADR-050): GET /browser/sessions/{id}/live, the page an
// application's end user is shown one session's view in, and the scripts it loads. It
// is anonymous and the same bytes for every id: its one credential, the session's
// live-view token, is handed to it afterwards by whoever framed or opened it, and goes
// only into the view's WebSocket. What differs is where it may be framed: its policy's
// frame-ancestors names the session's application's embed origins, read from the
// ledger, and nothing (frame-ancestors 'none', with X-Frame-Options kept) for a session
// that does not exist, an application removed or with none, an id of no session's
// shape, a read that failed or took too long, or the edge holding as many reads as it
// may. Anybody holding a session's id can so learn whether it exists and where its
// application embeds it, which ADR-050 accepts: the id is random and the origins are
// public on the pages that embed it. The page and its scripts are billet's own, run
// nothing inline, and put what a guest's page says (its titles) in text alone.

// The page's bounds: the one read of the ledger it holds at a time, so its pages, which
// anybody may ask for, hold at most one of the ledger's readers (a deployment may have
// one: the view's own route reads by token beside it, at up to its 512 views); the pages
// that may wait for that read at once, so an application that mounts several views
// together has each framed, while a flood beyond them frames nowhere at once and holds
// nothing; and how long a page waits, for the read and its answer together, before it
// frames nowhere.
const (
	viewerReads    = 1
	viewerWaiters  = 32
	viewerReadWait = 2 * time.Second
)

// A SESSION'S ORIGINS, ONCE READ, ARE KEPT A WHILE: a flood of pages for ids that name no
// session takes the one read from nobody whose application's origins were read in the
// last viewerKeep, so a page of a real session is framed as its application says through
// it. Only origins that frame somewhere are kept (an id naming no session keeps
// nothing), at most viewerKeepMost sessions; a change of an application's origins, or its
// removal, reaches a page within viewerKeep.
const (
	viewerKeep     = 30 * time.Second
	viewerKeepMost = 4096
)

// viewerCache is the origins kept by session id.
type viewerCache struct {
	mu   sync.Mutex
	kept map[string]viewerEntry
}

type viewerEntry struct {
	origins []string
	until   time.Time
}

func (c *viewerCache) get(id string, now time.Time) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lookupLocked(id, now)
}

// getNow is get with its keep judged at the moment the cache is held, so an answer that
// expired while its page waited for the lock is never given.
func (c *viewerCache) getNow(id string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lookupLocked(id, time.Now())
}

// lookupLocked is get's answer, c.mu held.
func (c *viewerCache) lookupLocked(id string, now time.Time) []string {
	k, ok := c.kept[id]
	if !ok || !now.Before(k.until) {
		delete(c.kept, id)

		return nil
	}

	return k.origins
}

// put keeps origins for id until viewerKeep after read, when the read that found them
// began, unless the read's page's bound has passed by the time the cache is held: a
// change committed while it ran reaches a page within viewerKeep of the change. At its
// bound the entries past their keep go first, and then any one, never the rest.
func (c *viewerCache) put(id string, origins []string, read, by time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if !now.Before(by) {
		return
	}

	if c.kept == nil {
		c.kept = map[string]viewerEntry{}
	}

	if _, has := c.kept[id]; !has && len(c.kept) >= viewerKeepMost {
		for k, e := range c.kept {
			if !now.Before(e.until) {
				delete(c.kept, k)
			}
		}

		for k := range c.kept {
			if len(c.kept) < viewerKeepMost {
				break
			}

			delete(c.kept, k)
		}
	}

	c.kept[id] = viewerEntry{origins: origins, until: read.Add(viewerKeep)}
}

// viewerSession is a browser session's id: what the page reads anything for.
var viewerSession = regexp.MustCompile(`^[0-9a-f]{32}$`)

// sdkEdgeLine is the line of the SDK the edge writes its own origin into.
const sdkEdgeLine = `  var EDGE = "";`

// sdkFor is the SDK with origin written into it, as a JSON string, which escapes anything
// a script element could end at. It refuses, and the edge serves no views, unless origin
// is exactly an origin (a scheme, a host, nothing else) and the SDK holds its line once:
// an SDK that names no edge would hand a token to any viewer of the right shape.
func sdkFor(origin string) ([]byte, error) {
	// AS A BROWSER WRITES IT: a scheme, a lower-case host, and a port only where it is
	// written and not empty, so the SDK's edge is the origin its viewer's URL has.
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Scheme+"://"+u.Host != origin ||
		strings.HasSuffix(u.Host, ":") || u.Host != strings.ToLower(u.Host) || !ascii(u.Host) ||
		!browserHost(u.Hostname()) {
		return nil, errors.New("edge: the live view's SDK cannot name the edge: its origin is not one as a browser " +
			"writes it")
	}

	if n := sdkEdgeLines(liveview.SDK); n != 1 {
		return nil, fmt.Errorf("edge: the live view's SDK holds the line its edge is written into %d times, want once", n)
	}

	quoted, err := json.Marshal(origin)
	if err != nil {
		return nil, fmt.Errorf("edge: the live view's SDK: %w", err)
	}

	// THE LINE ITSELF IS REPLACED, never the same words elsewhere (in a comment).
	lines := bytes.Split(liveview.SDK, []byte("\n"))
	for i, line := range lines {
		if string(line) == sdkEdgeLine {
			lines[i] = []byte(`  var EDGE = ` + string(quoted) + `;`)
		}
	}

	return bytes.Join(lines, []byte("\n")), nil
}

// browserHost says host is written as a browser writes it: an address in its own form
// (IPv4 in four parts, IPv6 as net writes it), or a name of letters, digits, dots and
// hyphens alone that does not end in a number (which a browser would read as an address).
func browserHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String() == host
	}

	for i := range len(host) {
		c := host[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}

	return !numericEnd(host)
}

// numericEnd says host's last label is empty or a number (decimal, or hex with 0x),
// which a browser reads as an IPv4 address and writes in its own form: the rule the
// configuration holds public_url to (config's numericEnd), held here again.
func numericEnd(host string) bool {
	last := strings.ToLower(host[strings.LastIndex(host, ".")+1:])
	if last == "" {
		return true
	}

	if strings.HasPrefix(last, "0x") {
		return strings.Trim(last[2:], "0123456789abcdef") == ""
	}

	return strings.Trim(last, "0123456789") == ""
}

// ascii says s is printable ASCII alone: a browser writes a host otherwise (an
// internationalised name) in another form than the one given.
func ascii(s string) bool {
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}

	return true
}

// sdkEdgeLines is how many whole lines of sdk are the line its edge is written into.
func sdkEdgeLines(sdk []byte) int {
	n := 0

	for line := range bytes.SplitSeq(sdk, []byte("\n")) {
		if string(line) == sdkEdgeLine {
			n++
		}
	}

	return n
}

// viewerAsset is one file the page loads, and how it is served.
type viewerAsset struct {
	body        []byte
	contentType string
	// crossOrigin is a script another site's page loads (the SDK), which it may read.
	crossOrigin bool
}

// viewerAssets are the page's files by the name they are served under.
var viewerAssets = map[string]viewerAsset{
	"live.css": {body: liveview.Style, contentType: "text/css; charset=utf-8"},
	"boot.js":  {body: liveview.Boot, contentType: "text/javascript; charset=utf-8"},
	"view.js":  {body: liveview.View, contentType: "text/javascript; charset=utf-8"},
	"core.js":  {body: liveview.Core, contentType: "text/javascript; charset=utf-8"},
	"sdk.js":   {body: liveview.SDK, contentType: "text/javascript; charset=utf-8", crossOrigin: true},
}

// viewerPage serves a session's live-view page.
func (s *Server) viewerPage(w http.ResponseWriter, r *http.Request) {
	ancestors := "'none'"

	if origins := s.viewerAncestors(r.Context(), r.PathValue("id")); len(origins) > 0 {
		ancestors = strings.Join(origins, " ")

		// FRAMED BY ITS OWN POLICY ALONE: X-Frame-Options would refuse every frame, and a
		// browser that reads both obeys the stricter.
		w.Header().Del("X-Frame-Options")
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// A FRAME ANOTHER SITE EMBEDS: a page that isolates itself (COEP require-corp) loads
	// a frame only of a resource that says it may be.
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	// AND FRAMED BENEATH SUCH A PAGE: its own subresources are all its origin's.
	h.Set("Cross-Origin-Embedder-Policy", "require-corp")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self' "+
		s.viewSocketOrigin()+"; img-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors "+ancestors)
	api.WriteBody(w, liveview.Page)
}

// viewSocketOrigin is the edge's own origin as its view's WebSocket is reached on,
// named beside 'self' for a browser that does not read 'self' as the same host's ws:
// and wss:.
func (s *Server) viewSocketOrigin() string {
	return strings.Replace(strings.Replace(s.opts.Origin, "https://", "wss://", 1), "http://", "ws://", 1)
}

// viewerAncestors is the embed origins session id's page may be framed by: none for
// an id of no session's shape, a read the edge found no room for within its bound, one
// that failed or did not answer within it, and any origin the parser does not take
// whole. THE PAGE ANSWERS AT ITS BOUND whatever the source does: the read runs apart,
// keeping its slot until it returns, so a source that ignores its context holds a slot
// and never the page.
func (s *Server) viewerAncestors(ctx context.Context, id string) []string {
	if !viewerSession.MatchString(id) {
		return nil
	}

	by := time.Now().Add(s.viewerWait)

	// A KEPT ANSWER, judged under the cache's own lock and within this page's bound.
	if kept := s.viewerKept.getNow(id); kept != nil {
		if !time.Now().Before(by) {
			return nil
		}

		return kept
	}

	read, cancel := context.WithDeadline(ctx, by)
	defer cancel()

	// THE READ AT ONCE IF IT IS FREE; else a place in the line, or nothing at once. A page
	// that holds the read holds no place, so the line is all waiting pages and a burst of
	// one more than it is never refused while the read is free.
	select {
	case s.viewerReading <- struct{}{}:
	default:
		select {
		case s.viewerWaiting <- struct{}{}:
		default:
			return nil
		}

		select {
		case s.viewerReading <- struct{}{}:
			<-s.viewerWaiting
		case <-read.Done():
			<-s.viewerWaiting

			return nil
		}
	}

	// A READ TAKEN PAST ITS BOUND STARTS NOTHING, asked of the time itself: the read and
	// the bound may have been ready together.
	if read.Err() != nil || !time.Now().Before(by) {
		<-s.viewerReading

		return nil
	}

	// WHAT THE READ BEFORE THIS ONE KEPT, while this page waited for it, answers, still
	// within this page's bound; past it, kept or not, the page frames nowhere and starts
	// no read.
	kept := s.viewerKept.getNow(id)
	if kept != nil || !time.Now().Before(by) {
		<-s.viewerReading

		if !time.Now().Before(by) {
			return nil
		}

		return kept
	}

	began := time.Now()

	answered := make(chan []string, 1)

	// THE READ, ITS JUDGEMENT AND ITS KEEPING, ALL BEFORE ITS SLOT IS GIVEN BACK: no later
	// read of the same session can be kept before it, and an answer past its bound (asked
	// of the time itself, since the context's timer may not have run yet), a failed read
	// or origins the parser refuses (a row billet did not write names nothing) frame
	// nowhere and are kept nowhere.
	go func() {
		defer func() { <-s.viewerReading }()

		// A READ ITS PAGE NO LONGER WAITS FOR IS NOT STARTED: a source that ignores its
		// context would hold the one read for nobody.
		if read.Err() != nil || !time.Now().Before(by) {
			answered <- nil

			return
		}

		origins, err := s.opts.Views.EmbedOrigins(read, id)
		if err != nil || read.Err() != nil || !time.Now().Before(by) {
			answered <- nil

			return
		}

		held, err := application.ParseEmbedOrigins(origins)
		if err != nil {
			answered <- nil

			return
		}

		// KEPT ONLY WHILE ITS PAGE STILL WAITS: a page that has framed nowhere by its bound
		// keeps nothing for others, the bound asked again under the cache's own lock.
		if len(held) > 0 {
			s.viewerKept.put(id, held, began, by)
		}

		answered <- held
	}()

	select {
	case held := <-answered:
		if read.Err() != nil || !time.Now().Before(by) {
			return nil
		}

		return held
	case <-read.Done():
		return nil
	}
}

// viewerFile serves one of the page's files.
func (s *Server) viewerFile(w http.ResponseWriter, r *http.Request) {
	asset, ok := viewerAssets[r.PathValue("file")]
	if ok && asset.crossOrigin {
		// THE SDK AS THIS EDGE SERVES IT, its own origin written in.
		asset.body = s.viewerSDK
	}
	if !ok {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no such file")

		return
	}

	h := w.Header()
	h.Set("Content-Type", asset.contentType)

	if asset.crossOrigin {
		// THE SDK IS LOADED BY AN APPLICATION'S OWN PAGE: it carries nothing of anyone's
		// but this edge's origin, written into it, and no credential is sent for it.
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("Access-Control-Allow-Origin", "*")
	}

	api.WriteBody(w, asset.body)
}
