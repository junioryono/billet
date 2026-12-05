package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// edgeBrowsers is where the API starts, reads and releases an application's browser
// sessions (#1022): the browser session controller's request side, of the edge's own,
// since the edge is served before scheduling, and the ledger, through the allocator.
type edgeBrowsers struct {
	requests *browserctl.Requests
	a        *alloc.Allocator
	// views is the ledger's live views: the allocator, but in a test.
	views liveViewLedger
}

// liveViewLedger is what a live view's mint and revoke write.
type liveViewLedger interface {
	MintBrowserLiveView(ctx context.Context, n alloc.NewBrowserLiveView) (browser.LiveView, error)
	RevokeBrowserLiveView(ctx context.Context, id, applicationID, keyID, by string) (browser.LiveView, error)
}

var _ liveViewLedger = (*alloc.Allocator)(nil)

var _ api.Browsers = (*edgeBrowsers)(nil)

// newEdgeBrowsers is the API's browser sessions as block configures them.
func newEdgeBrowsers(block *config.BrowsersConfig, a *alloc.Allocator, steering []browserctl.Option,
) (*edgeBrowsers, error) {
	requests, err := browserctl.NewRequests(a, block, steering...)
	if err != nil {
		return nil, err
	}

	return &edgeBrowsers{requests: requests, a: a, views: a}, nil
}

func (e *edgeBrowsers) Start(ctx context.Context, req api.BrowserStart) (api.BrowserSessionView, error) {
	s, err := e.requests.Start(ctx, browserctl.StartRequest{
		ApplicationID: req.ApplicationID, KeyID: req.KeyID, ContextID: req.ContextID, Persist: req.Persist,
		Interactive: req.Interactive, Identity: req.Identity,
		IdleTimeout: req.IdleTimeout, Lifetime: req.Lifetime,
	})

	if err != nil {
		return api.BrowserSessionView{}, startRefusal(err)
	}

	return sessionView(s), nil
}

// startRefusal is a start's refusal in the API's words.
func startRefusal(err error) error {
	switch {
	case errors.Is(err, browserctl.ErrNotConfigured):
		return api.ErrBrowsersNotOffered
	// AN APPLICATION GONE SINCE ITS KEY WAS READ is one that does not stand, before
	// anything else is said of what it asked.
	case errors.Is(err, alloc.ErrApplicationNotFound), errors.Is(err, alloc.ErrApplicationRemoved):
		return api.ErrNoApplication
	case errors.Is(err, browserctl.ErrContextsNotConfigured):
		return api.ErrContextsNotOffered
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		return api.ErrNoContext
	case errors.Is(err, alloc.ErrContextLocked):
		return api.ErrContextLocked
	case errors.Is(err, alloc.ErrContextNotReady):
		// ITS SAVE'S OWN WAIT, which the API answers as a Retry-After.
		if notReady, ok := errors.AsType[*alloc.ContextNotReady](err); ok {
			return &api.ContextNotReady{RetryAfter: notReady.RetryAfter}
		}

		return &api.ContextNotReady{}
	case errors.Is(err, browserctl.ErrNoGolden), errors.Is(err, alloc.ErrNoCapacity):
		return fmt.Errorf("%w: %w", api.ErrNoBrowserRoom, err)
	case errors.Is(err, alloc.ErrBrowserRefused):
		// BILLET'S OWN WORDS, after its sentinel's: what the refusal says of the request.
		return &api.BrowserRefusal{Reason: refusalWords(err)}
	}

	// A QUOTA'S REFUSAL is answered as it is, naming its quota.
	return err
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

func (e *edgeBrowsers) MintLiveView(ctx context.Context, req api.LiveViewMint) (api.LiveViewMinted, error) {
	secret, err := webauth.NewSecret()
	if err != nil {
		return api.LiveViewMinted{}, err
	}

	token := webauth.Secret(webauth.LiveViewTokenPrefix + secret.Reveal())

	v, err := e.views.MintBrowserLiveView(ctx, alloc.NewBrowserLiveView{SessionID: req.SessionID,
		ApplicationID: req.ApplicationID, KeyID: req.KeyID, Mode: req.Mode, Hash: token.Hash(), TTL: req.TTL,
		Contexts: req.Contexts})

	if err != nil {
		return api.LiveViewMinted{}, mintRefusal(err)
	}

	return api.LiveViewMinted{View: v, Token: token}, nil
}

// mintRefusal is a live view mint's refusal in the API's words.
func mintRefusal(err error) error {
	switch {
	case errors.Is(err, alloc.ErrBrowserSessionNotFound):
		return api.ErrNoBrowserSession
	case errors.Is(err, alloc.ErrBrowserSessionEnding):
		return api.ErrBrowserSessionEnding
	case errors.Is(err, alloc.ErrTooManyBrowserLiveViews):
		return api.ErrTooManyLiveViews
	case errors.Is(err, alloc.ErrBrowserLiveViewsHeld):
		return api.ErrLiveViewsHeld
	case errors.Is(err, alloc.ErrBrowserLiveViewOfContext):
		return api.ErrLiveViewOfContext
	case errors.Is(err, alloc.ErrBrowserKeepAliveSession):
		return api.ErrKeepAliveSession
	case errors.Is(err, alloc.ErrApplicationNotFound), errors.Is(err, alloc.ErrApplicationRemoved):
		return api.ErrNoApplication
	case errors.Is(err, alloc.ErrBrowserRefused):
		return &api.BrowserRefusal{Reason: refusalWords(err)}
	}

	return err
}

func (e *edgeBrowsers) RevokeLiveView(ctx context.Context, applicationID, keyID, id, by string,
) (browser.LiveView, error) {
	v, err := e.views.RevokeBrowserLiveView(ctx, id, applicationID, keyID, by)

	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, alloc.ErrBrowserLiveViewNotFound):
		return browser.LiveView{}, api.ErrNoLiveView
	case errors.Is(err, alloc.ErrApplicationNotFound):
		return browser.LiveView{}, api.ErrNoApplication
	}

	return browser.LiveView{}, err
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

// edgeBrowserCDP is where the edge's CDP route opens a running browser session's CDP
// stream (#1022): the session read from the ledger, the stream opened on its node's
// relay channel, and the stream ended once the session no longer runs.
type edgeBrowserCDP struct {
	a     cdpLedger
	plane previewStreams
	// base is the edge's life, which every stream's watch runs under.
	base context.Context //nolint:containedctx // the edge's own life, which every stream's watch derives from
	// every is how often an open stream's session is read again, and its use recorded.
	every time.Duration
	// openWait is cdpOpenWait when zero, which a test shortens.
	openWait time.Duration
	// now is the allocator's clock, which a session's timeouts are judged against, and so
	// what its use is stamped with; nil is the wall clock.
	now func() time.Time
	log *slog.Logger
}

var _ edge.CDPSource = (*edgeBrowserCDP)(nil)

// cdpLedger is what a CDP stream reads and writes of the ledger.
type cdpLedger interface {
	BrowserSession(ctx context.Context, id string) (browser.Session, error)
	WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error)
	RecordBrowserActivity(ctx context.Context, id string, at time.Time) error
	// The live views' tokens, and the keys that minted them.
	BrowserLiveViewByHash(ctx context.Context, hash string) (browser.LiveView, error)
	BrowserLiveView(ctx context.Context, id string) (browser.LiveView, error)
	BrowserLiveViewsByID(ctx context.Context, ids []string) ([]browser.LiveView, error)
	BrowserLiveViewsRevokedSince(ctx context.Context, since time.Time, afterID string, limit int,
	) ([]alloc.EndedBrowserLiveView, error)
	ApplicationKey(ctx context.Context, id string) (alloc.ApplicationKey, error)
	BrowserViewAdmission(ctx context.Context, id string) (alloc.BrowserViewAdmission, error)
	// OpenBrowserView is a live view's last admission and the record of its open (#1028).
	OpenBrowserView(ctx context.Context, id, sessionID, computeID string) (browser.Session, error)
	// The embed origins a session's viewer page may be framed by (#1026).
	BrowserSessionEmbedOrigins(ctx context.Context, id string) ([]string, error)
}

var _ cdpLedger = (*alloc.Allocator)(nil)

// cdpRecheck is how often an open CDP stream's session is read again and its use
// recorded: a third of the shortest idle timeout a session may have, so a stream in use
// keeps it from ever being idle.
const cdpRecheck = 10 * time.Second

// The refusals the CDP route answers with: billet's words, never the node's or the
// guest's.
var (
	refuseCDPNotFound = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
		Message: "no such browser session"}
	refuseCDPNotRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "the browser session is not running"}
	refuseCDPUnread = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the browser session could not be read just now; try again"}
	refuseCDPUnreached = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the browser session's node could not be reached just now; try again"}
	refuseCDPNoWire = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane serves no node wire, so it reaches no browser session"}
)

// refuseCDPOfContext is CDP to a session of a context by a key without browser:contexts.
var refuseCDPOfContext = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
	Message: "this key does not carry the scope " + webauth.ScopeBrowserContexts +
		", which CDP to a session of a context needs"}

// cdpOpenWait bounds how long a CDP stream may take to open on its node.
const cdpOpenWait = 30 * time.Second

// OpenCDP is the CDP stream of session id for g, once the session is g's application's
// and runs.
func (e *edgeBrowserCDP) OpenCDP(ctx context.Context, g *webauth.Grant, id string) (*edge.CDPStream,
	*api.Refusal,
) {
	o, refused := e.openStream(ctx, g.Principal.ApplicationID, id, nodeapi.StreamBrowserCDP,
		g.Permits(webauth.ScopeBrowserContexts), false, e.sessionNow(id))
	if refused != nil {
		return nil, refused
	}

	return &edge.CDPStream{Stream: o.stream, Life: o.life, Abort: o.abort, End: o.end}, nil
}

// refuseViewNotFound is every refusal of a live view's token, whatever was wrong with
// it: one never minted, another session's, expired, revoked, or minted by a key that no
// longer stands answer alike, so the answer tells a holder nothing of a token it may
// not use.
var refuseViewNotFound = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
	Message: "no such live view"}

// ResolveView is what the token whose SHA-256 is hash opens of session id: once it may
// open a view now, for that session, in a mode billet knows, minted by a key that stands.
// It opens nothing.
func (e *edgeBrowserCDP) ResolveView(ctx context.Context, id, hash string) (edge.ViewRef, *api.Refusal) {
	v, key, refused := e.liveView(ctx, hash, id)
	if refused != nil {
		return edge.ViewRef{}, refused
	}

	return edge.ViewRef{SessionID: v.SessionID, ApplicationID: v.ApplicationID, KeyID: v.KeyID, ViewID: v.ID,
		Input: v.Mode == browser.ViewInput, OpensUntil: v.ExpiresAt, KeyExpiresAt: key.ExpiresAt}, nil
}

// OpenView opens the view ref names: its stream (the engine's view port, or its input
// port for a token of input), checked again last, as a CDP stream is, the token read
// again by its id as liveView reads it, its expiry included, so a token that expired or
// was revoked while the stream opened admits none.
func (e *edgeBrowserCDP) OpenView(ctx context.Context, ref edge.ViewRef) (*edge.ViewStream, *api.Refusal) {
	kind := nodeapi.StreamBrowserView
	if ref.Input {
		kind = nodeapi.StreamBrowserInput
	}

	// THE LAST ADMISSION IS ONE TRANSACTION, the token, its session and its key read
	// together and judged by one sample of the allocator's clock, so a release, a revocation
	// or a removal committed while the stream opened is seen; and only once admitted is the
	// open recorded and told to the application (#1028), so a view refused has no event and
	// one opened has exactly one.
	// A VIEW OF A CONTEXT'S SESSION WAS ADMITTED AT ITS MINT, which the ledger refuses to a
	// key without browser:contexts.
	o, refused := e.openStream(ctx, ref.ApplicationID, ref.SessionID, kind, true, true,
		func(open context.Context, computeID string) (browser.Session, *api.Refusal) {
			s, err := e.a.OpenBrowserView(open, ref.ViewID, ref.SessionID, computeID)

			switch {
			case errors.Is(err, alloc.ErrBrowserLiveViewNotFound):
				return browser.Session{}, refuseViewNotFound
			case errors.Is(err, alloc.ErrBrowserViewNotRunning):
				return browser.Session{}, refuseCDPNotRunning
			case err != nil:
				return browser.Session{}, refuseCDPUnread
			}

			return s, nil
		})
	if refused != nil {
		return nil, refused
	}

	return &edge.ViewStream{Stream: o.stream, Life: o.life, Abort: o.abort, End: o.end}, nil
}

// liveView is the token whose SHA-256 is hash, and the key that minted it, when it may
// open session id's view now.
func (e *edgeBrowserCDP) liveView(ctx context.Context, hash, id string) (browser.LiveView, alloc.ApplicationKey,
	*api.Refusal,
) {
	v, err := e.a.BrowserLiveViewByHash(ctx, hash)

	switch {
	case errors.Is(err, alloc.ErrBrowserLiveViewNotFound):
		return browser.LiveView{}, alloc.ApplicationKey{}, refuseViewNotFound
	case err != nil:
		return browser.LiveView{}, alloc.ApplicationKey{}, refuseCDPUnread
	}

	key, refused := e.mayOpen(ctx, &v, id)
	if refused != nil {
		return browser.LiveView{}, alloc.ApplicationKey{}, refused
	}

	return v, key, nil
}

// mayOpen refuses, as one that does not exist, a token that may not open session id's
// view now: another session's, of a mode billet does not know, revoked, expired, or
// minted by a key that is not its application's or no longer stands. THE CLOCK IS READ
// ONCE, AFTER THE LAST READ OF THE LEDGER: a token or a key that expired while the key
// was read is judged expired.
func (e *edgeBrowserCDP) mayOpen(ctx context.Context, v *browser.LiveView, id string) (alloc.ApplicationKey,
	*api.Refusal,
) {
	// A TOKEN ALREADY EXPIRED IS REFUSED BEFORE ITS KEY IS READ, as another session's is,
	// so how long its refusal takes says nothing of the session it names.
	if v.SessionID != id || !v.Mode.Valid() || !v.RevokedAt.IsZero() || !v.OpensAt(e.clock()) {
		return alloc.ApplicationKey{}, refuseViewNotFound
	}

	k, err := e.a.ApplicationKey(ctx, v.KeyID)
	now := e.clock()

	// A TOKEN PROVED EXPIRED IS NONE, whatever the key's read answered: a read that failed
	// says nothing a holder may learn from.
	switch {
	case !v.OpensAt(now), errors.Is(err, alloc.ErrApplicationKeyNotFound):
		return alloc.ApplicationKey{}, refuseViewNotFound
	case err != nil:
		return alloc.ApplicationKey{}, refuseCDPUnread
	}

	if k.ApplicationID != v.ApplicationID || !k.StandsAt(now) {
		return alloc.ApplicationKey{}, refuseViewNotFound
	}

	return k, nil
}

// ViewsRevokedSince is the live views' tokens revoked after the cursor, as the edge's
// watch reads them.
func (e *edgeBrowserCDP) ViewsRevokedSince(ctx context.Context, since time.Time, after string, limit int,
) ([]edge.EndedSession, error) {
	ended, err := e.a.BrowserLiveViewsRevokedSince(ctx, since, after, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(ended))
	for _, v := range ended {
		out = append(out, edge.EndedSession{ID: v.ID, EndedAt: v.RevokedAt})
	}

	return out, nil
}

// EmbedOrigins is the embed origins of session id's application, which its viewer page
// names as its frame-ancestors (#1026).
func (e *edgeBrowserCDP) EmbedOrigins(ctx context.Context, id string) ([]string, error) {
	return e.a.BrowserSessionEmbedOrigins(ctx, id)
}

// ViewsStanding says, of each token in ids, whether a view it opened may stay open: not
// revoked, and not forgotten. Its expiry ends nothing already open.
func (e *edgeBrowserCDP) ViewsStanding(ctx context.Context, ids []string, _ time.Time) (map[string]bool, error) {
	views, err := e.a.BrowserLiveViewsByID(ctx, ids)
	if err != nil {
		return nil, err
	}

	out := make(map[string]bool, len(views))
	for i := range views {
		out[views[i].ID] = views[i].RevokedAt.IsZero()
	}

	return out, nil
}

// openedStream is a session's relay stream once opened and checked last, its life, and
// what ends it: let go, or reset as lost.
type openedStream struct {
	stream     io.ReadWriteCloser
	life       context.Context //nolint:containedctx // the stream's life, which its watch ends
	end, abort func()
}

// Now is the allocator's clock, which a view's credentials are judged against.
func (e *edgeBrowserCDP) Now() time.Time { return e.clock() }

// sessionNow is the last read of a stream's session alone: its row, as a CDP stream
// judges it.
func (e *edgeBrowserCDP) sessionNow(id string) func(context.Context, string) (browser.Session, *api.Refusal) {
	return func(open context.Context, _ string) (browser.Session, *api.Refusal) {
		s, err := e.a.BrowserSession(open, id)

		switch {
		case errors.Is(err, alloc.ErrBrowserSessionNotFound):
			return browser.Session{}, refuseCDPNotFound
		case err != nil:
			return browser.Session{}, refuseCDPUnread
		}

		return s, nil
	}
}

// openStream opens a stream of kind to session id of application applicationID, once
// the session is that application's and runs, and, when it is a context's, only for a
// caller that may reach a context (contexts): its use recorded, and then last the session
// read again through last, which may read more beside it, so a release committed while it
// opened admits none. The stream's life ends when its session stops running.
//
// A last that writes (lastWrites) records what it admits, a live view's open (#1028), so
// THE OPEN'S BOUND IS ASKED BEFORE IT, NEVER AFTER: a write committed is never followed by
// a refusal of what it recorded. Its own transaction runs within the bound, so one that
// overran it committed nothing.
func (e *edgeBrowserCDP) openStream(ctx context.Context, applicationID, id string, kind nodeapi.StreamKind,
	contexts, lastWrites bool, last func(open context.Context, computeID string) (browser.Session, *api.Refusal),
) (*openedStream, *api.Refusal) {
	s, err := e.a.BrowserSession(ctx, id)

	switch {
	case errors.Is(err, alloc.ErrBrowserSessionNotFound):
		return nil, refuseCDPNotFound
	case err != nil:
		return nil, refuseCDPUnread
	case s.ApplicationID != applicationID:
		// ANOTHER APPLICATION'S IS ONE THAT DOES NOT EXIST.
		return nil, refuseCDPNotFound
	case s.KeepAliveRun != "":
		// A KEEP-ALIVE'S SESSION IS BILLET'S (#1032): no stream of it is anyone's.
		return nil, api.RefuseKeepAliveSession
	case s.ContextID != "" && !contexts:
		// A SESSION OF A CONTEXT HOLDS ITS SIGN-IN, which CDP reads and writes whole.
		return nil, refuseCDPOfContext
	case s.State != browser.StateRunning:
		return nil, refuseCDPNotRunning
	case e.plane == nil:
		return nil, refuseCDPNoWire
	}

	cmp, err := e.a.WorkspaceCompute(ctx, s.ComputeID)
	if err != nil {
		return nil, refuseCDPUnread
	}

	wait := e.openWait
	if wait == 0 {
		wait = cdpOpenWait
	}

	openBy := time.Now().Add(wait)

	open, cancel := context.WithDeadline(ctx, openBy)
	defer cancel()

	stream, err := e.plane.OpenNodeStream(open, cmp.Node, nodeapi.StreamOpen{Kind: kind, Compute: cmp.ID,
		Session: s.ID})
	if err != nil {
		return nil, cdpStreamRefusal(err)
	}

	abort := abortOf(stream)

	// IN USE FROM ITS OPENING, and while it stays open: an open stream is the session's
	// activity, which its idle timeout runs from.
	e.used(open, id)

	// A LAST THAT WRITES IS NOT BEGUN PAST THE OPEN'S BOUND.
	if lastWrites && (open.Err() != nil || !time.Now().Before(openBy)) {
		abort()

		return nil, refuseCDPUnread
	}

	// READ AGAIN ONCE IT OPENED AND ITS USE IS RECORDED, the last thing before it is handed
	// over: a release committed while the stream opened, which may take its whole bound,
	// or while its use was recorded, admits no stream.
	again, refused := last(open, cmp.ID)

	switch {
	case refused != nil:
	// A LAST READ THAT ANSWERED PAST THE OPEN'S BOUND ADMITS NOTHING, however it answered:
	// asked of the time itself, since the context's own timer may not have run yet. A last
	// that wrote was asked its bound before it, and its transaction held it.
	case !lastWrites && (open.Err() != nil || !time.Now().Before(openBy)):
		refused = refuseCDPUnread
	case again.ApplicationID != applicationID:
		refused = refuseCDPNotFound
	case again.ComputeID != cmp.ID || again.State != browser.StateRunning:
		refused = refuseCDPNotRunning
	}

	if refused != nil {
		abort()

		return nil, refused
	}

	life, end := context.WithCancel(e.base)

	go e.watch(life, end, id) //nolint:contextcheck // the watch lives as long as the stream, under the edge's life, not the request's

	return &openedStream{stream: stream, life: life, abort: abort, end: func() {
		end()

		// AND AT ITS CLOSE, so the idle timeout runs from the last use, at the moment it
		// closed: within the edge's life, since the request that opened it is ending, and
		// beside the handler's release, which waits for nothing the ledger does.
		closed := e.clock()

		go e.usedAt(e.base, id, closed)
	}}, nil
}

// cdpLedgerWait bounds each of a stream's reads and writes of the ledger: well inside a
// recheck, so a ledger that does not answer is a pass unread, never a pass that waits.
const cdpLedgerWait = 4 * time.Second

// cdpUnreadPasses is how many of the watch's rechecks may pass without a read that found
// the session running before the stream ends: a session nobody can read is one nobody
// can say still runs.
const cdpUnreadPasses = 3

// watch reads an open stream's session every e.every, recording its use, and ends the
// stream's life once the session no longer runs or cannot be found, or once no read has
// found it running for cdpUnreadPasses rechecks and a read's bound.
func (e *edgeBrowserCDP) watch(life context.Context, end func(), id string) {
	// ENDED UNLESS RENEWED: only a read that found the session running renews it, so a
	// ledger that never answers, whatever it waits on, ends the stream all the same.
	expiry := time.Duration(cdpUnreadPasses)*e.every + cdpLedgerWait

	expire := time.AfterFunc(expiry, func() {
		end()

		e.log.Warn("a browser session with a CDP stream open could not be read in time; the stream ended",
			"session", id)
	})
	defer expire.Stop()

	tick := time.NewTicker(e.every)
	defer tick.Stop()

	for {
		select {
		case <-life.Done():
			return
		case <-tick.C:
		}

		read, cancel := context.WithTimeout(life, cdpLedgerWait)
		deadline, _ := read.Deadline()
		s, err := e.a.BrowserSession(read, id)

		// AN ANSWER PAST ITS BOUND RENEWS NOTHING: the session may have been released while
		// it was read. One that says it no longer runs is believed however late.
		timely := read.Err() == nil && time.Now().Before(deadline)

		cancel()

		if life.Err() != nil {
			return
		}

		switch {
		case errors.Is(err, alloc.ErrBrowserSessionNotFound), err == nil && s.State != browser.StateRunning:
			end()

			return
		case err == nil && timely:
			// A RENEWAL AFTER THE EXPIRY RENEWS NOTHING: the stream has ended.
			if !expire.Reset(expiry) {
				return
			}

			e.used(life, id)
		}
	}
}

// used records that session id was used now, within cdpLedgerWait; a record that fails
// is logged, and the next one is a moment away.
func (e *edgeBrowserCDP) used(ctx context.Context, id string) {
	e.usedAt(ctx, id, e.clock())
}

// clock is the allocator's time, or the wall clock's where none was given.
func (e *edgeBrowserCDP) clock() time.Time {
	if e.now == nil {
		return time.Now()
	}

	return e.now()
}

// usedAt records that session id was used at at, within cdpLedgerWait.
func (e *edgeBrowserCDP) usedAt(ctx context.Context, id string, at time.Time) {
	write, cancel := context.WithTimeout(ctx, cdpLedgerWait)
	defer cancel()

	if err := e.a.RecordBrowserActivity(write, id, at); err != nil && ctx.Err() == nil {
		e.log.Warn("a browser session's use could not be recorded", "session", id, "error", err)
	}
}

// cdpStreamRefusal is the node's answer to a CDP stream's open, in billet's words: a
// session the node holds no running instance of is not running, and anything else is
// could-not-tell.
func cdpStreamRefusal(err error) *api.Refusal {
	// A NODE THAT CANNOT YET PROVE THE GUEST RUNS is could-not-tell, asked again; only one
	// that holds no such instance is a session not running.
	switch {
	case errors.Is(err, nodeplane.ErrStreamNotFound):
		return refuseCDPNotRunning
	default:
		return refuseCDPUnreached
	}
}
