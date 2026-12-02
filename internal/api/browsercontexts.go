package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// AN APPLICATION'S BROWSER CONTEXTS (#1023): saved browser state, an application's own,
// keyed by an external id it chooses, from which its sessions start and to which a
// persisting session saves. Every route is an application's, scoped by the key's
// application alone: another application's context is one that does not exist. A
// context's contents are never answered; what is answered is its status, its identity and
// when its READY version was saved.

// Contexts is where the API creates, reads and deletes an application's browser
// contexts: the ledger, through the allocator, in a deployment that keeps them.
type Contexts interface {
	// Create records a context: a *ContextExists for an external id the application has,
	// a *BrowserRefusal for a request billet does not offer, ErrNoApplication, and an
	// *application.Exceeded for its contexts quota; any other error is could-not-tell.
	Create(ctx context.Context, req ContextCreate) (BrowserContextView, error)
	// Context reads one of an application's: ErrNoContext for none, and for another
	// application's, told before anything else of it is read.
	Context(ctx context.Context, applicationID, id string) (BrowserContextView, error)
	// ByExternalID reads an application's context by its external id: ErrNoContext for
	// none.
	ByExternalID(ctx context.Context, applicationID, externalID string) (BrowserContextView, error)
	// Delete deletes one of an application's, shredding its data key, and answers it as it
	// stood with its deletion's time: ErrNoContext for none and for another application's,
	// ErrContextLocked while a persisting session holds it.
	Delete(ctx context.Context, applicationID, id, by string) (BrowserContextView, error)
}

// ContextCreate is a context's creation as the API asks it.
type ContextCreate struct {
	ApplicationID, KeyID, ExternalID, EgressPool string
	// Identity is the identity its sessions choose, as one JSON object; nil is the
	// controller's default.
	Identity []byte
	Stealth  bool
}

// BrowserContextView is a context and what its status is read from.
type BrowserContextView struct {
	Context browser.Context
	Ready   *browser.Version
	Status  browser.Status
	// Identity is the identity its sessions run with, its chosen fields; GuestReport is
	// the guest's own fields its READY version's session reported: the guest's word.
	Identity, GuestReport map[string]any
}

// ContextExists is a context's external id the application has, naming the context that
// has it.
type ContextExists struct{ ID string }

func (e *ContextExists) Error() string {
	return "api: the application has a context of that external id"
}

// ContextNotReady is a start of a context whose save is in flight, answered with how long
// to wait before asking again.
type ContextNotReady struct{ RetryAfter time.Duration }

func (e *ContextNotReady) Error() string { return "api: the browser context's save is in flight" }

// The refusals of a context.
var (
	ErrContextsNotOffered = errors.New("api: this control plane keeps no browser contexts")
	ErrNoContext          = errors.New("api: no such browser context")
	ErrContextLocked      = errors.New("api: a persisting session holds the browser context")
)

// The codes a context's refusal carries.
const (
	CodeContextExists = "context_exists"
	CodeContextLocked = "context_locked"
)

// CreateBrowserContextRequest asks for a context.
type CreateBrowserContextRequest struct {
	// ExternalID is the application's own name for the context, one per standing context:
	// 1 to 256 bytes of printable UTF-8, no leading or trailing space.
	ExternalID string `json:"external_id"`
	// Identity is the browser's chosen fields its sessions run with, as a session's
	// start takes them; absent is the control plane's default. The guest's own fields are
	// learned at its first save and pinned with it.
	Identity map[string]any `json:"identity,omitempty" nullable:"false"`
	// EgressPool is the egress the context prefers, recorded and not acted on yet.
	EgressPool string `json:"egress_pool,omitempty"`
	// Stealth is refused: it is not offered.
	Stealth bool `json:"stealth,omitempty"`
}

// BrowserContextResponse is one context, never its contents.
type BrowserContextResponse struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	// Status is empty (no version saved yet), ready, saving (a persisting session's save
	// is in flight), failed (its newest save failed; any READY version is kept) or
	// locked (a persisting session holds it).
	Status string `json:"status"`
	// Identity is the identity its sessions run with; GuestReport is the guest's own
	// fields its READY version's session reported: the guest's word.
	Identity    map[string]any `json:"identity,omitempty"`
	GuestReport map[string]any `json:"guest_report,omitempty"`
	// Chrome is the Chrome build the browser that saved its READY version reported, the
	// guest's word, which the control plane pins: no later save is on an older build.
	Chrome     string `json:"chrome,omitempty"`
	EgressPool string `json:"egress_pool,omitempty"`
	Stealth    bool   `json:"stealth"`
	CreatedAt  string `json:"created_at"`
	// DeletedAt is when it was deleted, answered by its deletion alone.
	DeletedAt string `json:"deleted_at,omitempty"`
	// Ready is its READY version, absent before one is saved.
	Ready *BrowserContextVersionResponse `json:"ready,omitempty"`
}

// BrowserContextVersionResponse is a context's READY version: when it was saved and how
// large its profile is.
type BrowserContextVersionResponse struct {
	ID      string `json:"id"`
	SavedAt string `json:"saved_at"`
	// SizeBytes is its profile's size before it was sealed.
	SizeBytes int64 `json:"size_bytes"`
}

// BrowserContextList is the contexts a lookup found: none or one.
type BrowserContextList struct {
	Contexts []BrowserContextResponse `json:"contexts"`
}

// contextRoutes are the routes of an application's browser contexts.
func contextRoutes() []Route {
	return []Route{
		{Method: http.MethodPost, Pattern: "/api/v1/browser/contexts", OperationID: "createBrowserContext",
			Summary:  "Record a browser context for the application, keyed by its own external id",
			Response: BrowserContextResponse{}, Status: http.StatusCreated, Request: CreateBrowserContextRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusConflict, http.StatusTooManyRequests,
				http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts", OperationID: "findBrowserContext",
			Summary: "The application's browser context of an external id, if it has one", Response: BrowserContextList{},
			Parameters: []Parameter{{Name: "external_id", Description: "the application's own name for the context",
				Required: true}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts/{id}", OperationID: "getBrowserContext",
			Summary: "One of the application's browser contexts", Response: BrowserContextResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/browser/contexts/{id}", OperationID: "deleteBrowserContext",
			Summary:  "Delete one of the application's browser contexts; its saved state is unreadable from then on",
			Response: BrowserContextResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var (
	refuseContextsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane keeps no browser contexts"}
	refuseContextNotFound = &Refusal{http.StatusNotFound, CodeNotFound, "no such browser context"}
	refuseContextUnread   = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the browser context could not be read just now; try again"}
	refuseContextLocked = &Refusal{http.StatusConflict, CodeContextLocked,
		"a persisting session holds the browser context; release it first"}
)

// contextRoute is a context route: offered only where contexts are kept, to an
// application's key carrying browser:contexts.
func (a *API) contextRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		if a.contexts == nil {
			a.writeRefusal(w, refuseContextsNotOffered)

			return
		}

		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, g)
	}
}

func (a *API) createBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req CreateBrowserContextRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// A NULL BODY OR NO EXTERNAL ID names no context.
	if req.ExternalID == "" {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "external_id names the context"})

		return
	}

	create := ContextCreate{ApplicationID: g.Principal.ApplicationID, KeyID: g.Principal.KeyID,
		ExternalID: req.ExternalID, EgressPool: req.EgressPool, Stealth: req.Stealth}

	if req.Identity != nil {
		raw, err := json.Marshal(req.Identity)
		if err != nil {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "identity is one JSON object"})

			return
		}

		create.Identity = raw
	}

	v, err := a.contexts.Create(r.Context(), create)

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok {
		WriteQuotaRefusal(w, exceeded)

		return
	}

	if exists, ok := errors.AsType[*ContextExists](err); ok {
		// THE CONTEXT THAT HAS THE EXTERNAL ID IS NAMED, so a caller that lost its answer
		// finds what it made.
		WriteJSON(w, http.StatusConflict, ErrorResponse{Error: ErrorBody{Code: CodeContextExists,
			Message: "the application has a context of that external id", ContextID: exists.ID}})

		return
	}

	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	WriteJSON(w, http.StatusCreated, contextResponse(v))
}

func (a *API) findBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	externalID := r.URL.Query().Get("external_id")
	if externalID == "" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "external_id names the context")

		return
	}

	v, err := a.contexts.ByExternalID(r.Context(), g.Principal.ApplicationID, externalID)

	switch {
	case errors.Is(err, ErrNoContext):
		WriteJSON(w, http.StatusOK, BrowserContextList{Contexts: []BrowserContextResponse{}})
	case err != nil:
		a.writeRefusal(w, contextRefusal(err))
	default:
		WriteJSON(w, http.StatusOK, BrowserContextList{Contexts: []BrowserContextResponse{contextResponse(v)}})
	}
}

func (a *API) getBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, refused := a.ownContext(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, contextResponse(v))
}

func (a *API) deleteBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// THE CONTEXT AS IT STOOD WHERE IT WAS DELETED, and when: what a caller that lost its
	// answer reads of what it removed. Another application's is none, told by the deletion.
	v, err := a.contexts.Delete(r.Context(), g.Principal.ApplicationID, r.PathValue("id"),
		"application "+g.Principal.ApplicationID+" key "+g.Principal.KeyID)
	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	if v.Context.ApplicationID != g.Principal.ApplicationID {
		// NEVER ANSWERED: the deletion refuses another application's first.
		a.writeRefusal(w, refuseContextUnread)

		return
	}

	out := contextResponse(v)
	out.DeletedAt = timeStamp(v.Context.DeletedAt)

	WriteJSON(w, http.StatusOK, out)
}

// ownContext is context id when it is g's application's: another application's is one
// that does not exist.
func (a *API) ownContext(ctx context.Context, g *webauth.Grant, id string) (BrowserContextView, *Refusal) {
	v, err := a.contexts.Context(ctx, g.Principal.ApplicationID, id)

	switch {
	case errors.Is(err, ErrNoContext):
		return BrowserContextView{}, refuseContextNotFound
	case err != nil:
		return BrowserContextView{}, refuseContextUnread
	case v.Context.ApplicationID != g.Principal.ApplicationID:
		return BrowserContextView{}, refuseContextNotFound
	}

	return v, nil
}

// contextRefusal is a Contexts error in billet's words.
func contextRefusal(err error) *Refusal {
	if refusal, ok := errors.AsType[*BrowserRefusal](err); ok {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, refusal.Reason}
	}

	switch {
	case errors.Is(err, ErrContextsNotOffered):
		return refuseContextsNotOffered
	case errors.Is(err, ErrNoContext):
		return refuseContextNotFound
	case errors.Is(err, ErrContextLocked):
		return refuseContextLocked
	case errors.Is(err, ErrNoApplication):
		return refuseApplicationGone
	default:
		return refuseContextUnread
	}
}

// writeContextNotReady answers a start of a context whose save is in flight: 409
// context_not_ready, and a Retry-After in whole seconds, rounded up.
func writeContextNotReady(w http.ResponseWriter, e *ContextNotReady) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	WriteError(w, http.StatusConflict, CodeContextNotReady,
		"the browser context's save is in flight; ask again once it settles")
}

// contextResponse is v as the API answers it.
func contextResponse(v BrowserContextView) BrowserContextResponse {
	c := v.Context

	out := BrowserContextResponse{ID: c.ID, ExternalID: c.ExternalID, Status: string(v.Status),
		Identity: v.Identity, GuestReport: v.GuestReport, Chrome: c.PinnedChrome, EgressPool: c.EgressPool,
		Stealth: c.Stealth, CreatedAt: timeStamp(c.CreatedAt)}

	if r := v.Ready; r != nil {
		out.Ready = &BrowserContextVersionResponse{ID: r.ID, SavedAt: timeStamp(r.SettledAt), SizeBytes: r.PlainSize}
	}

	return out
}
