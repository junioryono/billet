package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// AN APPLICATION'S BROWSER SESSIONS (#1022): a session started for an application's
// run, from a fresh profile, reached over CDP through the edge, and destroyed when it
// is released. Every route is an application's, scoped by the key's application alone:
// another application's session is one that does not exist.

// Browsers is where the API starts, reads and releases an application's browser
// sessions: the control plane's browser session controller, in a deployment.
type Browsers interface {
	// Start records a session for the controller to start. Its refusals are
	// ErrBrowsersNotOffered, ErrBrowserRefused (the request is not one billet offers),
	// ErrNoBrowserRoom (no golden, or no host with room, now), ErrNoApplication, and an
	// *application.Exceeded; any other error is could-not-tell.
	Start(ctx context.Context, req BrowserStart) (BrowserSessionView, error)
	// Session reads one session: ErrNoBrowserSession for none.
	Session(ctx context.Context, id string) (BrowserSessionView, error)
	// Sessions is an application's newest sessions, at most limit, the ended ones only
	// when asked for.
	Sessions(ctx context.Context, applicationID string, includeEnded bool, limit int) ([]BrowserSessionView, error)
	// Release records that a session's release was asked by by; it ends nothing itself.
	Release(ctx context.Context, id, by string) error
	// MintLiveView mints a token that opens a session's live view: ErrNoBrowserSession
	// for a session not the application's, ErrBrowserSessionEnding, ErrTooManyLiveViews,
	// ErrNoApplication for a key that no longer stands; any other error is
	// could-not-tell.
	MintLiveView(ctx context.Context, req LiveViewMint) (LiveViewMinted, error)
	// RevokeLiveView revokes the application's token id, by its key keyID, which must
	// still stand, and answers it: ErrNoLiveView for one not the application's, and
	// ErrNoApplication for a key that no longer stands.
	RevokeLiveView(ctx context.Context, applicationID, keyID, id, by string) (browser.LiveView, error)
}

// BrowserStart is a session's start as the API asks it.
type BrowserStart struct {
	ApplicationID, KeyID string
	Interactive          bool
	// ContextID starts from, and Persist keeps, a context (#1023).
	ContextID string
	Persist   bool
	// Identity is the identity the session's browser chooses, as one JSON object; nil
	// is the controller's default.
	Identity              []byte
	IdleTimeout, Lifetime time.Duration
}

// BrowserSessionView is a session and its identity, split into what was chosen and
// what its guest reported of its own fields.
type BrowserSessionView struct {
	Session browser.Session
	// Identity is the identity the browser runs with, its chosen fields; GuestReport is
	// the guest's own fields as its engine read them from its page: the guest's word,
	// never billet's.
	Identity, GuestReport map[string]any
}

// The refusals a Browsers answers with.
var (
	ErrBrowsersNotOffered = errors.New("api: this control plane runs no browser sessions")
	ErrBrowserRefused     = errors.New("api: the browser session request is refused")
	ErrNoBrowserRoom      = errors.New("api: no browser session can be started now")
	ErrNoBrowserSession   = errors.New("api: no such browser session")
)

// CodeContextNotReady is a session asked of a context whose save is in flight (#1023),
// answered 409 with a Retry-After.
const CodeContextNotReady = "context_not_ready"

// browserSessionsListed bounds a list of one application's sessions.
const browserSessionsListed = 200

// StartBrowserSessionRequest asks for a session.
type StartBrowserSessionRequest struct {
	// ContextID starts the session from a context's READY version, with its identity, and
	// Persist saves the session's profile to it at its release (#1023): one persisting
	// session a context at a time, refused 409 context_locked while another holds it and 409
	// context_not_ready, with a Retry-After, while one's save is in flight. A session that
	// does not persist starts from the READY version beside a writer. Persist names a
	// context.
	ContextID string `json:"context_id,omitempty"`
	Persist   bool   `json:"persist,omitempty"`
	// Interactive is a session a person will watch or drive through its live view.
	Interactive bool `json:"interactive,omitempty"`
	// IdleTimeoutSeconds and LifetimeSeconds bound the session; zero is the control
	// plane's default, and more than its maximum is refused.
	IdleTimeoutSeconds int64 `json:"idle_timeout_s,omitempty"`
	LifetimeSeconds    int64 `json:"lifetime_s,omitempty"`
	// Identity is the browser's chosen fields (locale, languages, timezone, screen,
	// window, scale, device, viewport, touch_points, mode, rendering); absent is the
	// control plane's default. The guest's own fields are read from the guest, never
	// given.
	Identity map[string]any `json:"identity,omitempty" nullable:"false"`
}

// BrowserSessionResponse is one session.
type BrowserSessionResponse struct {
	ID string `json:"id"`
	// State is starting, running, releasing, released or failed.
	State       string `json:"state"`
	Interactive bool   `json:"interactive"`
	// CDPURL is the session's CDP endpoint, a WebSocket reached with one of the
	// application's keys as a bearer token, while it runs; for a session of a context, a key
	// that carries browser:contexts.
	CDPURL string `json:"cdp_url,omitempty"`
	// CreatedAt, StartedAt, EndedAt and ExpiresAt are RFC 3339; ExpiresAt is when the
	// session's release is asked whatever its activity.
	CreatedAt string `json:"created_at"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
	ExpiresAt string `json:"expires_at"`
	// IdleTimeoutSeconds is how long it may go without activity.
	IdleTimeoutSeconds int64 `json:"idle_timeout_s"`
	// ReleaseReason is why its release was asked: explicit, idle_timeout,
	// absolute_timeout, application_removed, failed_start, operator, context_deleted (its
	// context was deleted before its start restored it), context_unavailable (its context's
	// version is kept where this control plane cannot read it), site_not_offered (its start
	// was not yet recorded when its site left server.browsers.sites) or keep_alive (a
	// keep-alive's session whose probe answered, or could not).
	ReleaseReason string `json:"release_reason,omitempty"`
	// ContextID is the context it starts from, Persist whether it saves to it at its
	// release, and FromVersion the context's version it starts from, chosen when it was
	// recorded, empty for a fresh profile: its start restores it, and a start that cannot ends
	// the session.
	ContextID   string `json:"context_id,omitempty"`
	Persist     bool   `json:"persist,omitempty"`
	FromVersion string `json:"from_version,omitempty"`
	// SaveLost says the session was released without the save it was to make, which ends its
	// persisting: Persist is false from then on, and its context keeps the version it had. A
	// persisting session that never started ends its persisting too, with no save to lose.
	SaveLost bool `json:"save_lost,omitempty"`
	// Product is the browser's own report of itself, as Chrome/<build>.
	Product string `json:"product,omitempty"`
	// Identity is the identity the browser was given; GuestReport is what the guest
	// reported of its own fields (chrome, user_agent, cpus, device_memory,
	// webgl_renderer, fonts): the guest's word, as its engine read it.
	Identity    map[string]any `json:"identity,omitempty"`
	GuestReport map[string]any `json:"guest_report,omitempty"`
	// KeepAlive is a session the control plane started to keep its context signed in
	// (#1032): billet's own, with no CDP endpoint, no live view and no release but its own.
	KeepAlive bool `json:"keep_alive,omitempty"`
	// RestoreMillis and StartMillis are its start's measured times.
	RestoreMillis int64 `json:"restore_ms,omitempty"`
	StartMillis   int64 `json:"start_ms,omitempty"`
}

// BrowserSessionList is an application's sessions, newest first.
type BrowserSessionList struct {
	Sessions []BrowserSessionResponse `json:"sessions"`
}

// browserRoutes are the routes of an application's browser sessions.
func browserRoutes() []Route {
	refusals := []int{http.StatusNotFound, http.StatusNotImplemented}

	return append([]Route{
		{Method: http.MethodPost, Pattern: "/api/v1/browser/sessions", OperationID: "startBrowserSession",
			Summary:  "Record a browser session for the application; the control plane starts it",
			Response: BrowserSessionResponse{}, Status: http.StatusCreated, Request: StartBrowserSessionRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests,
				http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/sessions", OperationID: "listBrowserSessions",
			Summary: "The application's browser sessions, newest first", Response: BrowserSessionList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes released and failed sessions"}},
			Refusals:   []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/sessions/{id}", OperationID: "getBrowserSession",
			Summary: "One of the application's browser sessions", Response: BrowserSessionResponse{},
			PathParameter: "id", Refusals: refusals, ApplicationKey: true},
		{Method: http.MethodPost, Pattern: "/api/v1/browser/sessions/{id}/release",
			OperationID: "releaseBrowserSession",
			Summary:     "Record a request to release one of the application's browser sessions; its browser is destroyed",
			Response:    BrowserSessionResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals:       []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented},
			ApplicationKey: true},
	}, liveViewRoutes()...)
}

var (
	refuseBrowsersNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane runs no browser sessions"}
	refuseBrowserNotFound = &Refusal{http.StatusNotFound, CodeNotFound, "no such browser session"}
	refuseBrowserUnread   = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the browser session could not be read just now; try again"}
	refuseNoBrowserRoom = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"no browser session can be started now: no host has room, or no browser golden is published; try again"}
)

// browserRoute is a browser session route: offered only where sessions run, to an
// application's key carrying browser:sessions.
func (a *API) browserRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		// NOT OFFERED, TO EVERYONE ALIKE, where no session runs.
		if a.browsers == nil {
			a.writeRefusal(w, refuseBrowsersNotOffered)

			return
		}

		if refused := RequireApplication(g, webauth.ScopeBrowserSessions); refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, g)
	}
}

// BrowserRefusal is a start refused for what it asked, in billet's own words: its
// Reason is the whole of what the API answers, and it is ErrBrowserRefused.
type BrowserRefusal struct{ Reason string }

func (r *BrowserRefusal) Error() string { return ErrBrowserRefused.Error() + ": " + r.Reason }

// Is makes a refusal ErrBrowserRefused.
func (r *BrowserRefusal) Is(target error) bool { return target == ErrBrowserRefused }

func (a *API) startBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// AN OBJECT, as the document says: a null body would start a session of every default.
	body, err := io.ReadAll(r.Body)
	if err != nil || !startsAnObject(body) {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "the body is one JSON object"})

		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))

	var req StartBrowserSessionRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// THE CONTROL PLANE'S OWN BOUNDS ARE ITS CONFIGURATION'S, judged by the controller;
	// here only what a duration can hold.
	if req.IdleTimeoutSeconds < 0 || req.LifetimeSeconds < 0 ||
		req.IdleTimeoutSeconds > maxBrowserSeconds || req.LifetimeSeconds > maxBrowserSeconds {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"idle_timeout_s and lifetime_s are whole seconds, zero for the control plane's default"})

		return
	}

	// A SESSION OF A CONTEXT READS ITS SAVED STATE, and one that persists writes it: the key
	// carries browser:contexts as well.
	if req.ContextID != "" || req.Persist {
		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	start := BrowserStart{ApplicationID: g.Principal.ApplicationID, KeyID: g.Principal.KeyID,
		ContextID: req.ContextID, Persist: req.Persist, Interactive: req.Interactive,
		IdleTimeout: time.Duration(req.IdleTimeoutSeconds) * time.Second,
		Lifetime:    time.Duration(req.LifetimeSeconds) * time.Second}

	if req.Identity != nil {
		raw, err := json.Marshal(req.Identity)
		if err != nil {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "identity is one JSON object"})

			return
		}

		start.Identity = raw
	}

	v, err := a.browsers.Start(r.Context(), start)

	if notReady, ok := errors.AsType[*ContextNotReady](err); ok {
		writeContextNotReady(w, notReady)

		return
	}

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok {
		WriteQuotaRefusal(w, exceeded)

		return
	}

	switch {
	case errors.Is(err, ErrBrowserRefused):
		reason := "the browser session request is not one this control plane offers"
		if refusal, ok := errors.AsType[*BrowserRefusal](err); ok && refusal.Reason != "" {
			reason = refusal.Reason
		}

		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, reason})

		return
	case errors.Is(err, ErrContextLocked), errors.Is(err, ErrNoContext), errors.Is(err, ErrContextsNotOffered):
		a.writeRefusal(w, contextRefusal(err))

		return
	case err != nil:
		a.writeRefusal(w, browserRefusal(err))

		return
	}

	WriteJSON(w, http.StatusCreated, a.browserResponse(v))
}

// maxBrowserSeconds is the most seconds a duration holds.
const maxBrowserSeconds = int64(math.MaxInt64 / time.Second)

// startsAnObject is whether body's first JSON token opens an object.
func startsAnObject(body []byte) bool {
	tok, err := json.NewDecoder(bytes.NewReader(body)).Token()
	d, ok := tok.(json.Delim)

	return err == nil && ok && d == '{'
}

func (a *API) listBrowserSessions(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	all := r.URL.Query().Get("all")
	if all != "" && all != "true" && all != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "all is true or false")

		return
	}

	views, err := a.browsers.Sessions(r.Context(), g.Principal.ApplicationID, all == "true", browserSessionsListed)
	if err != nil {
		a.writeRefusal(w, browserRefusal(err))

		return
	}

	out := BrowserSessionList{Sessions: make([]BrowserSessionResponse, 0, len(views))}
	for i := range views {
		out.Sessions = append(out.Sessions, a.browserResponse(views[i]))
	}

	WriteJSON(w, http.StatusOK, out)
}

func (a *API) getBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, refused := a.ownBrowserSession(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, a.browserResponse(v))
}

func (a *API) releaseBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	id := r.PathValue("id")

	current, refused := a.ownBrowserSession(r.Context(), g, id)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// A KEEP-ALIVE'S SESSION IS BILLET'S (#1032), released when its probe has answered.
	if current.Session.KeepAliveRun != "" {
		a.writeRefusal(w, RefuseKeepAliveSession)

		return
	}

	// A PERSISTING SESSION'S RELEASE SAVES ITS PROFILE INTO ITS CONTEXT, when its key says:
	// a write of the context's sign-in, which a key without browser:contexts makes none of.
	// One that never started, or has ended, saves nothing, and any of its keys releases it.
	if s := current.Session; s.Persist && !s.StartedAt.IsZero() && !s.State.Terminal() {
		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	if err := a.browsers.Release(r.Context(), id, "application "+g.Principal.ApplicationID+" key "+
		g.Principal.KeyID); err != nil {
		a.writeRefusal(w, browserRefusal(err))

		return
	}

	v, refused := a.ownBrowserSession(r.Context(), g, id)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, a.browserResponse(v))
}

// ownBrowserSession is session id when it is g's application's: another application's
// is one that does not exist.
func (a *API) ownBrowserSession(ctx context.Context, g *webauth.Grant, id string) (BrowserSessionView, *Refusal) {
	v, err := a.browsers.Session(ctx, id)

	switch {
	case errors.Is(err, ErrNoBrowserSession):
		return BrowserSessionView{}, refuseBrowserNotFound
	case err != nil:
		return BrowserSessionView{}, refuseBrowserUnread
	case v.Session.ApplicationID != g.Principal.ApplicationID:
		return BrowserSessionView{}, refuseBrowserNotFound
	}

	return v, nil
}

// browserRefusal is a Browsers error in billet's words.
func browserRefusal(err error) *Refusal {
	switch {
	case errors.Is(err, ErrBrowsersNotOffered):
		return refuseBrowsersNotOffered
	case errors.Is(err, ErrNoBrowserSession):
		return refuseBrowserNotFound
	case errors.Is(err, ErrNoBrowserRoom):
		return refuseNoBrowserRoom
	case errors.Is(err, ErrNoApplication):
		return refuseApplicationGone
	default:
		return refuseBrowserUnread
	}
}

// browserResponse is v as the API answers it.
func (a *API) browserResponse(v BrowserSessionView) BrowserSessionResponse {
	s := v.Session

	out := BrowserSessionResponse{ID: s.ID, State: string(s.State), Interactive: s.Interactive,
		CreatedAt: timeStamp(s.CreatedAt), StartedAt: timeStamp(s.StartedAt), EndedAt: timeStamp(s.EndedAt),
		ExpiresAt: timeStamp(s.Deadline), IdleTimeoutSeconds: int64(s.IdleTimeout / time.Second),
		ReleaseReason: string(s.Reason), Product: s.Product, Identity: v.Identity, GuestReport: v.GuestReport,
		ContextID: s.ContextID, Persist: s.Persist, FromVersion: s.FromVersion, SaveLost: s.SaveLost(),
		RestoreMillis: s.RestoreMillis, StartMillis: s.StartMillis, KeepAlive: s.KeepAliveRun != ""}

	if s.State == browser.StateRunning && a.cdpOrigin != "" && s.KeepAliveRun == "" {
		out.CDPURL = a.cdpOrigin + "/api/v1/browser/sessions/" + s.ID + "/cdp"
	}

	return out
}

// timeStamp is t in RFC 3339, empty for the zero time.
func timeStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}
