package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
)

// edgeBrowsers is where the API starts, reads and releases an application's browser
// sessions (#1022): the browser session controller's request side, of the edge's own,
// since the edge is served before scheduling, and the ledger, through the allocator.
type edgeBrowsers struct {
	requests *browserctl.Requests
	a        *alloc.Allocator
}

var _ api.Browsers = (*edgeBrowsers)(nil)

// newEdgeBrowsers is the API's browser sessions as block configures them.
func newEdgeBrowsers(block *config.BrowsersConfig, a *alloc.Allocator, steering []browserctl.Option,
) (*edgeBrowsers, error) {
	requests, err := browserctl.NewRequests(a, block, steering...)
	if err != nil {
		return nil, err
	}

	return &edgeBrowsers{requests: requests, a: a}, nil
}

func (e *edgeBrowsers) Start(ctx context.Context, req api.BrowserStart) (api.BrowserSessionView, error) {
	s, err := e.requests.Start(ctx, browserctl.StartRequest{
		ApplicationID: req.ApplicationID, KeyID: req.KeyID, Interactive: req.Interactive, Identity: req.Identity,
		IdleTimeout: req.IdleTimeout, Lifetime: req.Lifetime,
	})

	switch {
	case err == nil:
		return sessionView(s), nil
	case errors.Is(err, browserctl.ErrNotConfigured):
		return api.BrowserSessionView{}, api.ErrBrowsersNotOffered
	case errors.Is(err, browserctl.ErrNoGolden), errors.Is(err, alloc.ErrNoCapacity):
		return api.BrowserSessionView{}, fmt.Errorf("%w: %w", api.ErrNoBrowserRoom, err)
	case errors.Is(err, alloc.ErrApplicationNotFound):
		return api.BrowserSessionView{}, api.ErrNoApplication
	case errors.Is(err, alloc.ErrBrowserRefused):
		// BILLET'S OWN WORDS, after its sentinel's: what the refusal says of the request.
		return api.BrowserSessionView{}, fmt.Errorf("%w: %s", api.ErrBrowserRefused, refusalWords(err))
	}

	// A QUOTA'S REFUSAL is answered as it is, naming its quota.
	return api.BrowserSessionView{}, err
}

// refusalWords is a browser refusal's own words, without the sentinels before them.
func refusalWords(err error) string {
	msg := err.Error()

	for _, prefix := range []string{alloc.ErrBrowserRefused.Error() + ": "} {
		if i := strings.LastIndex(msg, prefix); i >= 0 {
			return msg[i+len(prefix):]
		}
	}

	return "the browser session request is not one this control plane offers"
}

func (e *edgeBrowsers) Session(ctx context.Context, id string) (api.BrowserSessionView, error) {
	s, err := e.a.BrowserSession(ctx, id)
	if errors.Is(err, alloc.ErrBrowserSessionNotFound) {
		return api.BrowserSessionView{}, api.ErrNoBrowserSession
	}

	if err != nil {
		return api.BrowserSessionView{}, err
	}

	return sessionView(s), nil
}

func (e *edgeBrowsers) Sessions(ctx context.Context, applicationID string, includeEnded bool, limit int,
) ([]api.BrowserSessionView, error) {
	list, err := e.a.BrowserSessionsOf(ctx, applicationID, includeEnded, limit)
	if err != nil {
		return nil, err
	}

	out := make([]api.BrowserSessionView, 0, len(list))
	for i := range list {
		out = append(out, sessionView(list[i]))
	}

	return out, nil
}

func (e *edgeBrowsers) Release(ctx context.Context, id, by string) error {
	err := e.requests.Release(ctx, id, browser.ReleaseExplicit, by)
	if errors.Is(err, alloc.ErrBrowserSessionNotFound) {
		return api.ErrNoBrowserSession
	}

	return err
}

// sessionView is s with its identity split: the fields chosen for its browser, and the
// guest's own (guestbrowser.GuestFields), which only the guest's report fills. Before its
// browser started, the identity is the one its start asks.
func sessionView(s browser.Session) api.BrowserSessionView {
	raw := s.Identity
	if raw == "" {
		raw = s.Asked
	}

	v := api.BrowserSessionView{Session: s}

	var fields map[string]any
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return v
	}

	v.Identity = map[string]any{}

	for name, value := range fields {
		if slices.Contains(guestbrowser.GuestFields, name) {
			// A GUEST FIELD IS THE GUEST'S WORD, and one left empty by a start that learns
			// is no word at all.
			if s.Identity != "" && !emptyValue(value) {
				if v.GuestReport == nil {
					v.GuestReport = map[string]any{}
				}

				v.GuestReport[name] = value
			}

			continue
		}

		v.Identity[name] = value
	}

	return v
}

// emptyValue is a JSON value's zero: "", 0 or null.
func emptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case float64:
		return x == 0
	}

	return false
}
