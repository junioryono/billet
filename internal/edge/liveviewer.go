package edge

import (
	"context"
	"net/http"
	"regexp"
	"strings"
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

// The page's bounds: the reads of the ledger it holds at once and how long one may
// take.
const (
	viewerReads    = 32
	viewerReadWait = 2 * time.Second
)

// viewerSession is a browser session's id: what the page reads anything for.
var viewerSession = regexp.MustCompile(`^[0-9a-f]{32}$`)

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
// an id of no session's shape, a read the edge holds no room for, one that failed or
// took past its bound, and any origin the parser does not take whole.
func (s *Server) viewerAncestors(ctx context.Context, id string) []string {
	if !viewerSession.MatchString(id) {
		return nil
	}

	select {
	case s.viewerReading <- struct{}{}:
		defer func() { <-s.viewerReading }()
	default:
		return nil
	}

	read, cancel := context.WithTimeout(ctx, s.viewerWait)
	defer cancel()

	origins, err := s.opts.Views.EmbedOrigins(read, id)

	// AN ANSWER PAST ITS BOUND FRAMES NOTHING, asked of the time itself.
	if err != nil || read.Err() != nil {
		return nil
	}

	// A ROW BILLET DID NOT WRITE NAMES NOTHING: every origin is held to the parser again
	// before it reaches a header, and one it refuses frames nowhere.
	held, err := application.ParseEmbedOrigins(origins)
	if err != nil {
		return nil
	}

	return held
}

// viewerFile serves one of the page's files.
func (s *Server) viewerFile(w http.ResponseWriter, r *http.Request) {
	asset, ok := viewerAssets[r.PathValue("file")]
	if !ok {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no such file")

		return
	}

	h := w.Header()
	h.Set("Content-Type", asset.contentType)

	if asset.crossOrigin {
		// THE SDK IS LOADED BY AN APPLICATION'S OWN PAGE, as a script or a module: it
		// carries nothing of anyone's, and no credential is sent for it.
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		h.Set("Access-Control-Allow-Origin", "*")
	}

	api.WriteBody(w, asset.body)
}
