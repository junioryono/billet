package app

import (
	"context"
	"errors"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browserctl"
)

// edgeKeepAlives is where the API sets, reads and clears a context's keep-alive (#1032):
// the browser session controller's request side, which holds an application's interval
// and probe to the configuration before the ledger records them.
type edgeKeepAlives struct {
	requests *browserctl.Requests
}

var _ api.KeepAlives = (*edgeKeepAlives)(nil)

func (e *edgeKeepAlives) Set(ctx context.Context, req api.KeepAliveSet) (api.KeepAliveView, error) {
	if _, err := e.requests.SetKeepAlive(ctx, browserctl.KeepAliveRequest{ApplicationID: req.ApplicationID,
		ContextID: req.ContextID, Every: req.Every, Probe: req.Probe, By: req.By}); err != nil {
		return api.KeepAliveView{}, keepAliveRefusal(err)
	}

	return e.Get(ctx, req.ApplicationID, req.ContextID)
}

func (e *edgeKeepAlives) Get(ctx context.Context, applicationID, contextID string) (api.KeepAliveView, error) {
	k, last, err := e.requests.KeepAliveOf(ctx, applicationID, contextID)
	if err != nil {
		return api.KeepAliveView{}, keepAliveRefusal(err)
	}

	return api.KeepAliveView{KeepAlive: k, Last: last}, nil
}

func (e *edgeKeepAlives) Clear(ctx context.Context, applicationID, contextID string) error {
	return keepAliveRefusal(e.requests.ClearKeepAlive(ctx, applicationID, contextID))
}

// keepAliveRefusal is a keep-alive's refusal in the API's words; a refusal's words name
// the part refused and never quote it.
func keepAliveRefusal(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, browserctl.ErrKeepAliveNotConfigured):
		return api.ErrKeepAlivesNotOffered
	case errors.Is(err, alloc.ErrKeepAliveNotFound):
		return api.ErrNoKeepAlive
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		return api.ErrNoContext
	case errors.Is(err, alloc.ErrKeepAliveRefused):
		// THE WORDS AFTER THE LAST REFUSAL'S, which name the part refused and quote nothing.
		msg, prefix := err.Error(), alloc.ErrKeepAliveRefused.Error()+": "
		if i := strings.LastIndex(msg, prefix); i >= 0 {
			return &api.BrowserRefusal{Reason: msg[i+len(prefix):]}
		}

		return &api.BrowserRefusal{Reason: "the keep-alive is not one this control plane offers"}
	}

	return err
}
