package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/guestbrowser"
)

// edgeContexts is where the API creates, reads and deletes an application's browser
// contexts (#1023): the ledger, through the allocator. A context's saved state is the
// controller's to carry; the edge records and reads what the ledger holds of it.
type edgeContexts struct {
	a contextLedger
}

// contextLedger is what a context's routes read and write of the ledger.
type contextLedger interface {
	CreateBrowserContext(ctx context.Context, req alloc.BrowserContextRequest) (browser.Context, error)
	BrowserContext(ctx context.Context, id string) (alloc.BrowserContextView, error)
	BrowserContextByExternalID(ctx context.Context, applicationID, externalID string) (alloc.BrowserContextView,
		error)
	DeleteBrowserContext(ctx context.Context, id, by string) error
}

var (
	_ contextLedger = (*alloc.Allocator)(nil)
	_ api.Contexts  = (*edgeContexts)(nil)
)

func (e *edgeContexts) Create(ctx context.Context, req api.ContextCreate) (api.BrowserContextView, error) {
	// THE IDENTITY ITS SESSIONS CHOOSE, checked and given its defaults as a session's
	// start does, so what is recorded is what a session will ask.
	chosen, err := browserctl.ContextIdentity(req.Identity)
	if err != nil {
		return api.BrowserContextView{}, &api.BrowserRefusal{Reason: refusalWords(err)}
	}

	c, err := e.a.CreateBrowserContext(ctx, alloc.BrowserContextRequest{ApplicationID: req.ApplicationID,
		KeyID: req.KeyID, ExternalID: req.ExternalID, Chosen: chosen, EgressPool: req.EgressPool,
		Stealth: req.Stealth})
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(alloc.BrowserContextView{Context: c, Status: browser.StatusEmpty}), nil
}

func (e *edgeContexts) Context(ctx context.Context, id string) (api.BrowserContextView, error) {
	v, err := e.a.BrowserContext(ctx, id)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v), nil
}

func (e *edgeContexts) ByExternalID(ctx context.Context, applicationID, externalID string,
) (api.BrowserContextView, error) {
	v, err := e.a.BrowserContextByExternalID(ctx, applicationID, externalID)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v), nil
}

func (e *edgeContexts) Delete(ctx context.Context, id, by string) error {
	if err := e.a.DeleteBrowserContext(ctx, id, by); err != nil {
		return contextRefusal(err)
	}

	return nil
}

// contextRefusal is a context's refusal in the API's words.
func contextRefusal(err error) error {
	if exists, ok := errors.AsType[*alloc.ContextExists](err); ok {
		return &api.ContextExists{ID: exists.ID}
	}

	switch {
	// AN APPLICATION GONE SINCE ITS KEY WAS READ is one that does not stand.
	case errors.Is(err, alloc.ErrApplicationNotFound), errors.Is(err, alloc.ErrApplicationRemoved):
		return api.ErrNoApplication
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		return api.ErrNoContext
	case errors.Is(err, alloc.ErrContextLocked):
		return api.ErrContextLocked
	case errors.Is(err, alloc.ErrBrowserContextRefused):
		return &api.BrowserRefusal{Reason: contextRefusalWords(err)}
	}

	// A QUOTA'S REFUSAL is answered as it is, naming its quota.
	return err
}

// contextRefusalWords is a context's refusal in billet's own words, without the sentinel
// before them.
func contextRefusalWords(err error) string {
	msg, prefix := err.Error(), alloc.ErrBrowserContextRefused.Error()+": "
	if i := len(prefix); len(msg) > i && msg[:i] == prefix {
		return msg[i:]
	}

	return "the browser context request is not one this control plane offers"
}

// contextView is v with its identity split, as a session's is: the fields its sessions
// choose, and the guest's own its READY version's session reported.
func contextView(v alloc.BrowserContextView) api.BrowserContextView {
	out := api.BrowserContextView{Context: v.Context, Ready: v.Ready, Status: v.Status}

	raw := v.Context.Pinned
	if raw == "" {
		raw = v.Context.Chosen
	}

	var fields map[string]any
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return out
	}

	out.Identity = map[string]any{}

	for name, value := range fields {
		if slices.Contains(guestbrowser.GuestFields, name) {
			// A GUEST FIELD IS THE GUEST'S WORD, only once a READY version pinned it.
			if v.Context.Pinned != "" && !emptyValue(value) {
				if out.GuestReport == nil {
					out.GuestReport = map[string]any{}
				}

				out.GuestReport[name] = value
			}

			continue
		}

		out.Identity[name] = value
	}

	return out
}
