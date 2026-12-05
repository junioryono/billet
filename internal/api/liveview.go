package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// A BROWSER SESSION'S LIVE VIEW (#1022's backend; #1026 builds the page a person sees):
// a short-lived token an application mints for one of its sessions and hands its end
// user, who opens the session's view with it through the edge. The token is answered
// once, at its mint, and kept only as its hash; it names one session and one mode, and
// travels in the WebSocket's subprotocols, never in a URL a log could keep.

// LiveViewSubprotocol is the subprotocol a live view's WebSocket speaks, and
// LiveViewTokenProtocol the prefix of the one that carries its token: a client offers
// both, the second followed by the token, and the edge answers with the first.
const (
	LiveViewSubprotocol   = "billet.live-view.v1"
	LiveViewTokenProtocol = "billet.token."
)

// ViewerPath is where the edge serves a session's viewer page (#1026): outside /api/v1,
// since it is a page anybody may load, whose one credential, the token, is handed to it
// afterwards.
func ViewerPath(sessionID string) string {
	return "/browser/sessions/" + sessionID + "/live"
}

// LiveViewMint is a live view's token to mint for a session of an application, by the
// key that asked.
type LiveViewMint struct {
	ApplicationID, KeyID, SessionID string
	Mode                            browser.ViewMode
	TTL                             time.Duration
	// Contexts says the key carries browser:contexts, which a view of a session of a
	// context needs (#1023).
	Contexts bool
}

// LiveViewMinted is a minted token: its record, and the token itself, answered once.
type LiveViewMinted struct {
	View  browser.LiveView
	Token webauth.Secret
}

// The refusals of a live view's mint and revoke.
var (
	ErrBrowserSessionEnding = errors.New("api: the browser session is ending")
	ErrTooManyLiveViews     = errors.New("api: the browser session holds as many live views as it may")
	ErrLiveViewsHeld        = errors.New("api: the browser session holds as many live view tokens as it may keep")
	ErrNoLiveView           = errors.New("api: no such live view")
	// ErrLiveViewOfContext is a view of a session of a context asked by a key without
	// browser:contexts.
	ErrLiveViewOfContext = errors.New("api: a live view of a context's session needs browser:contexts")
)

// StartLiveViewRequest asks for a live view's token.
type StartLiveViewRequest struct {
	// Mode is view (the session's frames alone) or input (its frames, and the pointer,
	// keys and text of the viewer holding input).
	Mode string `json:"mode"`
	// TTLSeconds is how long the token may open views for: zero is ten minutes, and it
	// is at least 30 seconds and at most an hour. A view already open ends with the
	// token's revocation, its key's, or the session's end, never with this.
	TTLSeconds int64 `json:"ttl_s,omitempty"`
}

// LiveViewResponse is one live view's token as it is kept: never the token itself.
type LiveViewResponse struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Mode      string `json:"mode"`
	// URL is the session's view, a WebSocket. The token goes in its subprotocols, never
	// in the URL: offer Subprotocol and "billet.token." followed by the token.
	URL         string `json:"url,omitempty"`
	Subprotocol string `json:"subprotocol"`
	// ViewerURL is the page an end user is shown the view in (#1026, ADR-050): framed by
	// one of the application's embed origins through billet's SDK, or opened in a mobile
	// app's WebView, and handed the token afterwards, never in its URL.
	ViewerURL string `json:"viewer_url,omitempty"`
	CreatedAt string `json:"created_at"`
	// ExpiresAt is when the token stops opening views, to the nanosecond the ledger
	// keeps.
	ExpiresAt string `json:"expires_at"`
}

// RevokedLiveViewResponse is a token revoked: its record, and when it was revoked, its
// first revocation's on a repeat.
type RevokedLiveViewResponse struct {
	LiveViewResponse

	RevokedAt string `json:"revoked_at"`
}

// MintedLiveViewResponse is a token minted: its record, and the token itself, answered
// this once; billet keeps only its hash.
type MintedLiveViewResponse struct {
	LiveViewResponse

	Token string `json:"token"`
}

// liveViewRoutes are the routes of a session's live views.
func liveViewRoutes() []Route {
	return []Route{
		{Method: http.MethodPost, Pattern: "/api/v1/browser/sessions/{id}/live-view", OperationID: "mintLiveView",
			Summary:  "Mint a short-lived token that opens one of the application's browser sessions' live view",
			Response: MintedLiveViewResponse{}, Status: http.StatusCreated, Request: StartLiveViewRequest{},
			PathParameter: "id", Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/browser/live-views/{id}", OperationID: "revokeLiveView",
			Summary: "Revoke a live view's token; a view it opened ends", Response: RevokedLiveViewResponse{},
			PathParameter: "id",
			Refusals:      []int{http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var (
	refuseLiveViewNotFound = &Refusal{http.StatusNotFound, CodeNotFound, "no such live view"}
	refuseSessionEnding    = &Refusal{http.StatusConflict, CodeConflict,
		"the browser session is ending, so nothing opens its view"}
	refuseTooManyLiveViews = &Refusal{http.StatusConflict, CodeConflict,
		"the browser session holds as many live views as it may; revoke one first"}
	refuseLiveViewsHeld = &Refusal{http.StatusConflict, CodeConflict,
		"the browser session holds as many live view tokens as it may keep; a revoked one is kept an hour " +
			"after its revocation, and every one until the session ends"}
)

// liveViewRoute is a live view route: offered only where sessions run, to an
// application's key carrying browser:live-view.
func (a *API) liveViewRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		if a.browsers == nil {
			a.writeRefusal(w, refuseBrowsersNotOffered)

			return
		}

		if refused := RequireApplication(g, webauth.ScopeBrowserLiveView); refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, g)
	}
}

func (a *API) mintLiveView(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// A NULL BODY names no mode, which the mode's check refuses.
	var req StartLiveViewRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	mode := browser.ViewMode(req.Mode)

	ttl := browser.DefaultViewTTL
	if req.TTLSeconds != 0 {
		ttl = time.Duration(min(max(req.TTLSeconds, -1), maxBrowserSeconds)) * time.Second
	}

	switch {
	case !mode.Valid():
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "mode is view or input"})

		return
	case ttl < browser.MinViewTTL || ttl > browser.MaxViewTTL:
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"ttl_s is whole seconds from 30 to 3600, zero for ten minutes"})

		return
	}

	minted, err := a.browsers.MintLiveView(r.Context(), LiveViewMint{ApplicationID: g.Principal.ApplicationID,
		KeyID: g.Principal.KeyID, SessionID: r.PathValue("id"), Mode: mode, TTL: ttl,
		Contexts: g.Permits(webauth.ScopeBrowserContexts)})
	if err != nil {
		a.writeRefusal(w, liveViewRefusal(err))

		return
	}

	WriteJSON(w, http.StatusCreated, MintedLiveViewResponse{LiveViewResponse: a.liveViewResponse(minted.View),
		Token: minted.Token.Reveal()})
}

func (a *API) revokeLiveView(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, err := a.browsers.RevokeLiveView(r.Context(), g.Principal.ApplicationID, g.Principal.KeyID, r.PathValue("id"),
		"application "+g.Principal.ApplicationID+" key "+g.Principal.KeyID)
	if err != nil {
		a.writeRefusal(w, liveViewRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, RevokedLiveViewResponse{LiveViewResponse: a.liveViewResponse(v),
		RevokedAt: v.RevokedAt.UTC().Format(time.RFC3339Nano)})
}

// liveViewRefusal is a live view's error in billet's words.
func liveViewRefusal(err error) *Refusal {
	switch {
	case errors.Is(err, ErrNoLiveView):
		return refuseLiveViewNotFound
	case errors.Is(err, ErrBrowserSessionEnding):
		return refuseSessionEnding
	case errors.Is(err, ErrTooManyLiveViews):
		return refuseTooManyLiveViews
	case errors.Is(err, ErrLiveViewsHeld):
		return refuseLiveViewsHeld
	case errors.Is(err, ErrLiveViewOfContext):
		return &Refusal{http.StatusForbidden, CodeForbidden, "this key does not carry the scope " +
			webauth.ScopeBrowserContexts + ", which a view of a session of a context needs"}
	case errors.Is(err, ErrKeepAliveSession):
		return RefuseKeepAliveSession
	case errors.Is(err, ErrBrowserRefused):
		reason := "the live view request is not one this control plane offers"
		if refusal, ok := errors.AsType[*BrowserRefusal](err); ok && refusal.Reason != "" {
			reason = refusal.Reason
		}

		return &Refusal{http.StatusBadRequest, CodeBadRequest, reason}
	default:
		return browserRefusal(err)
	}
}

// liveViewResponse is v as the API answers it, without its token.
func (a *API) liveViewResponse(v browser.LiveView) LiveViewResponse {
	out := LiveViewResponse{ID: v.ID, SessionID: v.SessionID, Mode: string(v.Mode), Subprotocol: LiveViewSubprotocol,
		CreatedAt: timeStamp(v.CreatedAt), ExpiresAt: v.ExpiresAt.UTC().Format(time.RFC3339Nano)}

	if a.cdpOrigin != "" {
		out.URL = a.cdpOrigin + "/api/v1/browser/sessions/" + v.SessionID + "/view"
	}

	if a.edgeOrigin != "" {
		out.ViewerURL = a.edgeOrigin + ViewerPath(v.SessionID)
	}

	return out
}
