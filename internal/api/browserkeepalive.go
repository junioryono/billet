package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// A CONTEXT'S KEEP-ALIVE (#1032): on a schedule the control plane starts a short session
// of the context, asks the application's probe whether it is still signed in, and saves it
// only on a proved sign-in; a sign-out is told once as context.needs_sign_in, and an
// answer it could not tell is tried again later and never told. Its session is billet's:
// listed with keep_alive, and refused to CDP, a live view and a release.

// KeepAlives is where the API sets, reads and clears a context's keep-alive: the browser
// session controller's request side, in a deployment that configures keep-alives.
type KeepAlives interface {
	// Set records a context's keep-alive: ErrNoContext for none and for another
	// application's, a *BrowserRefusal for one billet does not offer.
	Set(ctx context.Context, req KeepAliveSet) (KeepAliveView, error)
	// Get reads it: ErrNoKeepAlive for a context with none.
	Get(ctx context.Context, applicationID, contextID string) (KeepAliveView, error)
	// Clear removes it: ErrNoKeepAlive for a context with none.
	Clear(ctx context.Context, applicationID, contextID string) error
}

// KeepAliveSet is a keep-alive as the API sets it.
type KeepAliveSet struct {
	ApplicationID, ContextID, By string
	Every                        time.Duration
	Probe                        browser.KeepAliveProbe
}

// KeepAliveView is a keep-alive and its newest run.
type KeepAliveView struct {
	KeepAlive browser.KeepAlive
	Last      *browser.KeepAliveRun
}

// The refusals of a keep-alive.
var (
	ErrKeepAlivesNotOffered = errors.New("api: this control plane keeps no browser context alive")
	ErrNoKeepAlive          = errors.New("api: the browser context has no keep-alive")
	// ErrKeepAliveSession is a request of a keep-alive's session that only billet makes of
	// it: CDP, a live view, or its release.
	ErrKeepAliveSession = errors.New("api: a keep-alive's browser session is billet's")
)

// CodeKeepAliveSession is the code of a request of a keep-alive's session, answered 409.
const CodeKeepAliveSession = "keep_alive_session"

// RefuseKeepAliveSession is a keep-alive's session's refusal of CDP, a live view or a
// release: billet's own, which it releases when its probe has answered.
var RefuseKeepAliveSession = &Refusal{http.StatusConflict, CodeKeepAliveSession,
	"a keep-alive's browser session is billet's: it is probed and released by the control plane"}

// SetKeepAliveRequest sets a context's keep-alive.
type SetKeepAliveRequest struct {
	// EverySeconds is how often a session of the context is started, within the control
	// plane's server.browsers.contexts.keep_alive min_every and max_every.
	EverySeconds int64 `json:"every_s"`
	// Probe is how the application's site says whether the context is signed in.
	Probe KeepAliveProbeBody `json:"probe"`
}

// KeepAliveProbeBody is a signed-in probe: a page and two CSS selectors, each of which
// only one of the two states shows. An answer needs one of them present and the other
// absent; anything else is unknown, which is tried again and never told.
type KeepAliveProbeBody struct {
	// URL is an https page of the site, opened with the context's profile: at most 2048
	// bytes, with no user information.
	URL string `json:"url"`
	// SignedIn and SignedOut are CSS selectors of 1 to 1024 printable characters, different
	// from each other.
	SignedIn  string `json:"signed_in"`
	SignedOut string `json:"signed_out"`
}

// KeepAliveResponse is a context's keep-alive.
type KeepAliveResponse struct {
	ContextID    string             `json:"context_id"`
	EverySeconds int64              `json:"every_s"`
	Probe        KeepAliveProbeBody `json:"probe"`
	// NextRunAt is the slot its next session starts at, RFC 3339.
	NextRunAt string `json:"next_run_at"`
	// Paused is a reason no slot fires until the keep-alive is set again: not_offered (the
	// context's browser golden's engine does not probe; an operator retires that golden and
	// the context moves to the newest on its next persisting session) or invalid_selector
	// (the browser refused a selector).
	Paused string `json:"paused,omitempty"`
	// SignIn is what its newest definite probe found, signed_in or signed_out, and
	// ProbedAt when; NeedsSignIn is a sign-out no probe has since proved signed in, which
	// context.needs_sign_in told once for its version.
	SignIn      string `json:"sign_in,omitempty"`
	ProbedAt    string `json:"probed_at,omitempty"`
	NeedsSignIn bool   `json:"needs_sign_in"`
	// LastRun is its newest run.
	LastRun *KeepAliveRunResponse `json:"last_run,omitempty"`
}

// KeepAliveRunResponse is one slot of a keep-alive: the session it started, or why none
// was.
type KeepAliveRunResponse struct {
	Slot      string `json:"slot"`
	SessionID string `json:"session_id,omitempty"`
	// Answer is signed_in, signed_out or unknown once its probe answered or its session
	// ended; Reason is why an unknown, or why its slot was skipped (locked, empty, quota,
	// no_capacity, awaiting_sign_in).
	Answer  string `json:"answer,omitempty"`
	Reason  string `json:"reason,omitempty"`
	EndedAt string `json:"ended_at,omitempty"`
}

// keepAliveRoutes are the routes of a context's keep-alive.
func keepAliveRoutes() []Route {
	refusals := []int{http.StatusNotFound, http.StatusNotImplemented}

	return []Route{
		{Method: http.MethodPut, Pattern: "/api/v1/browser/contexts/{id}/keep-alive", OperationID: "setKeepAlive",
			Summary:  "Keep one of the application's browser contexts signed in, on a schedule",
			Response: KeepAliveResponse{}, Request: SetKeepAliveRequest{}, PathParameter: "id",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts/{id}/keep-alive", OperationID: "getKeepAlive",
			Summary: "A browser context's keep-alive and its newest run", Response: KeepAliveResponse{},
			PathParameter: "id", Refusals: refusals, ApplicationKey: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/browser/contexts/{id}/keep-alive", OperationID: "clearKeepAlive",
			Summary:  "Stop keeping a browser context signed in; a session already started finishes",
			Response: KeepAliveResponse{}, PathParameter: "id", Refusals: refusals, ApplicationKey: true},
	}
}

var (
	refuseKeepAlivesNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane keeps no browser context alive"}
	refuseNoKeepAlive = &Refusal{http.StatusNotFound, CodeNotFound, "the browser context has no keep-alive"}
)

// keepAliveRoute is a keep-alive's route: a context's, offered only where keep-alives are
// configured.
func (a *API) keepAliveRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return a.contextRoute(func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		if a.keepAlives == nil {
			a.writeRefusal(w, refuseKeepAlivesNotOffered)

			return
		}

		h(w, r, g)
	})
}

func (a *API) setKeepAlive(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req SetKeepAliveRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	if req.EverySeconds <= 0 || req.EverySeconds > maxBrowserSeconds {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "every_s is a whole number of seconds"})

		return
	}

	v, err := a.keepAlives.Set(r.Context(), KeepAliveSet{ApplicationID: g.Principal.ApplicationID,
		ContextID: r.PathValue("id"), By: "application " + g.Principal.ApplicationID + " key " + g.Principal.KeyID,
		Every: time.Duration(req.EverySeconds) * time.Second,
		Probe: browser.KeepAliveProbe{URL: req.Probe.URL, SignedIn: req.Probe.SignedIn, SignedOut: req.Probe.SignedOut}})
	if err != nil {
		a.writeRefusal(w, keepAliveRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, keepAliveResponse(v))
}

func (a *API) getKeepAlive(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, err := a.keepAlives.Get(r.Context(), g.Principal.ApplicationID, r.PathValue("id"))
	if err != nil {
		a.writeRefusal(w, keepAliveRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, keepAliveResponse(v))
}

func (a *API) clearKeepAlive(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// THE KEEP-ALIVE AS IT STOOD BEFORE IT WAS CLEARED: what a caller that lost its answer
	// reads of what it removed.
	v, err := a.keepAlives.Get(r.Context(), g.Principal.ApplicationID, r.PathValue("id"))
	if err == nil {
		err = a.keepAlives.Clear(r.Context(), g.Principal.ApplicationID, r.PathValue("id"))
	}

	if err != nil {
		a.writeRefusal(w, keepAliveRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, keepAliveResponse(v))
}

// keepAliveRefusal is a KeepAlives error in billet's words.
func keepAliveRefusal(err error) *Refusal {
	if refusal, ok := errors.AsType[*BrowserRefusal](err); ok {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, refusal.Reason}
	}

	switch {
	case errors.Is(err, ErrKeepAlivesNotOffered):
		return refuseKeepAlivesNotOffered
	case errors.Is(err, ErrNoKeepAlive):
		return refuseNoKeepAlive
	case errors.Is(err, ErrNoContext):
		return refuseContextNotFound
	}

	return contextRefusal(err)
}

// keepAliveResponse is v as the API answers it.
func keepAliveResponse(v KeepAliveView) KeepAliveResponse {
	k := v.KeepAlive

	out := KeepAliveResponse{ContextID: k.ContextID, EverySeconds: int64(k.Every / time.Second),
		Probe:     KeepAliveProbeBody{URL: k.Probe.URL, SignedIn: k.Probe.SignedIn, SignedOut: k.Probe.SignedOut},
		NextRunAt: timeStamp(k.NextAt), Paused: string(k.Paused), ProbedAt: timeStamp(k.ProbedAt),
		NeedsSignIn: !k.NeedsSignInAt.IsZero()}

	if k.SignIn == browser.SignInSignedIn || k.SignIn == browser.SignInSignedOut {
		out.SignIn = string(k.SignIn)
	}

	if r := v.Last; r != nil {
		out.LastRun = &KeepAliveRunResponse{Slot: timeStamp(r.Slot), SessionID: r.SessionID, Answer: string(r.Answer),
			Reason: string(r.Reason), EndedAt: timeStamp(r.EndedAt)}
	}

	return out
}
