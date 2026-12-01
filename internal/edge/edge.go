// Package edge is the control plane's one listener for browsers and programs
// (ADR-035): sign-in through the deployment's sign-in GitHub App or a configured
// OpenID Connect issuer (ADR-036), sessions and their revocation, and the API it
// mounts behind them.
//
// EVERY REQUEST BUT THE START OF SIGN-IN CARRIES ITS AUTHENTICATION, and every
// authenticated request is authorised for what it names by the API, from the
// grant this package puts in its context. Missing, unknown or unreadable
// authentication refuses; could-not-tell is reported as such (503) and is never
// yes.
//
// It reaches the ledger only through the SessionStore it is handed, GitHub only
// through the GitHub client it is handed, and an issuer only through the
// Issuers it is handed, so a test drives every refusal with a stand-in for each.
package edge

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// ErrNoSession is a token no standing row names: never handed out, or forgotten
// past retention.
var ErrNoSession = errors.New("edge: no such session")

// Session is one session as the store holds it. EndedAt is zero while it stands.
type Session struct {
	ID          string
	CSRFHash    string
	Kind        webauth.Kind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	EndedAt     time.Time
}

// standsAt says the session authorises requests at now.
func (s *Session) standsAt(now time.Time) bool {
	return s.EndedAt.IsZero() && !s.ExpiresAt.IsZero() && now.Before(s.ExpiresAt)
}

// NewSession is a session to write: its id, the hashes of its tokens, who it is
// for and until when.
type NewSession struct {
	ID          string
	TokenHash   string
	CSRFHash    string
	Kind        webauth.Kind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// EndedSession is a session that ended, and when.
type EndedSession struct {
	ID      string
	EndedAt time.Time
}

// Why a session ended early, as the store records it.
const (
	EndSignedOut = "signed_out"
	EndRevoked   = "revoked"
)

// SessionStore is where sessions are kept: the ledger, in a deployment.
type SessionStore interface {
	// Create writes a session.
	Create(ctx context.Context, s NewSession) error
	// Read is the session a token's hash names: ErrNoSession for none, and any
	// other error could-not-tell.
	Read(ctx context.Context, tokenHash string) (Session, error)
	// End ends a standing session once, answering whether this call ended it.
	End(ctx context.Context, id, why, by string) (bool, error)
	// EndedSince is the sessions ended after the cursor (since, afterID), oldest
	// first by time and then id, at most limit; an empty afterID takes every
	// session ended at since.
	EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error)
	// Standing is the ids of the sessions standing at now after afterID, in id
	// order, at most limit.
	Standing(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error)
	// Forget deletes the sessions that expired or ended before before.
	Forget(ctx context.Context, before time.Time) (int64, error)
}

// GitHub is the sign-in App's user authorisation (*github.UserAuth).
type GitHub interface {
	AuthorizeURL(redirect, state, challenge string) string
	Exchange(ctx context.Context, code, redirect, verifier string, now time.Time) (github.UserToken, error)
	Refresh(ctx context.Context, t github.UserToken, now time.Time) (github.UserToken, error)
	User(ctx context.Context, t github.UserToken) (github.SignInUser, error)
	VisibleRepositories(ctx context.Context, t github.UserToken) ([]string, error)
}

// Verifier is one OpenID Connect issuer (*oidc.Issuer).
type Verifier interface {
	Name() string
	CanSignIn() bool
	Verify(ctx context.Context, raw string, now time.Time) (oidc.Claims, error)
	AuthorizeURL(ctx context.Context, redirect, state, nonce, challenge string, now time.Time) (string, error)
	Exchange(ctx context.Context, code, redirect, verifier, nonce string, now time.Time) (oidc.Claims, error)
}

// Issuer is one configured issuer: the name its routes go by, the issuer, and
// what every subject it vouches for may see.
type Issuer struct {
	Route    string
	Verifier Verifier
	Grant    webauth.Scope
}

// Options is what the edge is built from.
type Options struct {
	// Origin is the public origin, as a browser writes it in an Origin header;
	// Secure says it is https.
	Origin string
	Secure bool
	// Lifetime is a session's longest life, and Recheck how long what a GitHub
	// person may see is trusted before it is read again.
	Lifetime time.Duration
	Recheck  time.Duration
	// Served is what the deployment serves; no grant reaches past it.
	Served webauth.Scope
	Store  SessionStore
	// GitHub is nil when GitHub sign-in is not configured.
	GitHub  GitHub
	Issuers []Issuer
	// API is mounted at /api/v1/ behind authentication, and Schema served at
	// /api/v1/openapi.json without it.
	API    http.Handler
	Schema []byte
	// Previews serves workspaces' previews on a domain of their own (ADR-040); nil
	// serves none.
	Previews *PreviewOptions
	// Attach opens a terminal in a person's own running workspace over the edge
	// (ADR-040); nil serves no attach, which the API answers as a route it has not.
	Attach AttachSource
	// Tokens, when set, is the edge's authorisation server and MCP endpoint
	// (#517); nil serves neither.
	Tokens *TokenOptions
	// Now is the clock; Log where the edge says what it did.
	Now func() time.Time
	Log *slog.Logger
}

// Server is the edge: its handler, and the loops that end what revocation and
// expiry take back and forget what retention allows.
type Server struct {
	opts    Options
	cookies webauth.Cookies
	// base is the edge's own life: every grant derives from it, so stopping the
	// edge ends every request it authorised.
	base context.Context //nolint:containedctx // the edge's own life, which every grant derives from (ADR-017)
	// sealKey authenticates the sign-in cookie. Drawn per process, so a sign-in
	// begun before a restart is begun again, which costs one redirect.
	sealKey []byte

	mu   sync.Mutex
	live map[string]*live
	sf   singleflight.Group

	previews previews
	attaches attaches
	// codes and devices are the authorisation server's approvals waiting to be
	// exchanged, and inflight the token grants of requests being served.
	codes    codeBook
	devices  deviceBook
	inflight inflight
	// lost is when GitHub last ended each person's access, by GitHub's id: a grant
	// made, or an approval given, before it is refused, whether or not the ledger
	// could be written then.
	lostMu    sync.Mutex
	lost      map[string]time.Time
	endedHere map[string]time.Time

	pendMu        sync.Mutex
	pendingPeople map[string]pendingEnd
	pendingGrants map[string]pendingEnd
	grantsFirst   bool

	// authenticatedHook, nil outside a test, runs after each authentication of a
	// request, where a test stages a grant ending before the request is served.
	authenticatedHook func()
}

// New builds the edge. base is the edge's own life.
func New(base context.Context, o Options) (*Server, error) {
	switch {
	case o.Origin == "" || o.Store == nil || o.API == nil || o.Now == nil || o.Log == nil:
		return nil, errors.New("edge: an origin, a session store, an API, a clock and a log are required")
	case o.Lifetime <= 0 || o.Recheck <= 0:
		return nil, errors.New("edge: a session lifetime and a recheck are required")
	case o.GitHub == nil && len(o.Issuers) == 0:
		return nil, errors.New("edge: nothing to sign anybody in with")
	case o.Previews != nil && (o.Previews.Domain == "" || o.Previews.Parse == nil || o.Previews.Origin == nil ||
		o.Previews.Source == nil):
		return nil, errors.New("edge: previews need a domain, a parse, an origin and a source")
	case o.Tokens != nil && (o.Tokens.Store == nil || o.Tokens.RefreshLifetime <= 0 || o.GitHub == nil):
		return nil, errors.New("edge: tokens need a store, a refresh lifetime and GitHub sign-in")
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("edge: draw the sign-in key: %w", err)
	}

	return &Server{opts: o, cookies: webauth.Cookies{Secure: o.Secure}, base: base, sealKey: key,
		live: map[string]*live{}, previews: previews{codes: map[string]*previewCode{},
			sessions: map[string]*previewSession{}, slots: make(chan struct{}, previewStreamsAll),
			authorizing: make(chan struct{}, previewAuthorizing), inflight: map[string]int{}},
		attaches: attaches{byOwner: map[string]int{}, slots: make(chan struct{}, attachAll),
			recheckWait: attachRecheckWait}}, nil
}

// Handler is the edge's routes, each behind the edge's headers and limits.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		api.WriteBody(w, []byte("ok\n"))
	})
	mux.HandleFunc("GET /api/v1/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		api.WriteBody(w, s.opts.Schema)
	})
	mux.Handle("/api/v1/", s.authenticated(s.opts.API, resourceAPI))

	// ATTACH, AHEAD OF THE API, behind its authentication: an upgrade the API's
	// document cannot describe, decided by the API's own rule (ADR-040).
	if s.opts.Attach != nil {
		mux.Handle("/api/v1/workspaces/{id}/attach",
			s.attachGate(s.authenticated(http.HandlerFunc(s.attach), resourceAPI)))
	}

	mux.Handle("GET /auth/github/start", approval(s.githubStart))
	mux.Handle("GET /auth/github/callback", approval(s.githubCallback))
	mux.Handle("GET /auth/oidc/{name}/start", approval(s.oidcStart))
	mux.Handle("GET /auth/oidc/{name}/callback", approval(s.oidcCallback))
	mux.HandleFunc("POST /auth/sign-out", s.signOut)

	// THE AUTHORISATION SERVER AND MCP ONLY WHEN ASKED FOR (server.edge.tokens):
	// their anonymous routes never appear on an edge that did not configure them.
	if s.tokensOn() {
		// THE ROUTES A CLIENT CALLS WITHOUT A COOKIE answer any origin, for a client
		// that runs in a browser: none reads a cookie or acts on one.
		for pattern, h := range map[string]http.HandlerFunc{
			"/.well-known/oauth-authorization-server": s.authServerMetadata,
			"/.well-known/oauth-protected-resource/api/v1": s.resourceMetadata(resourceAPI,
				"billet control plane API"),
			"/oauth/register": s.register,
			"/oauth/token":    s.tokenEndpoint,
			"/oauth/revoke":   s.revokeToken,
		} {
			mux.Handle(pattern, anyOrigin(h))
		}
		mux.Handle("GET /oauth/authorize", approval(s.authorizeGet))
		mux.Handle("POST /oauth/authorize", approval(s.authorizePost))
		mux.HandleFunc("POST /oauth/device_authorization", s.deviceAuthorization)
		mux.Handle("GET /oauth/device", approval(s.deviceGet))
		mux.Handle("POST /oauth/device", approval(s.devicePost))

		if s.opts.Tokens.MCP != nil {
			mux.Handle("/.well-known/oauth-protected-resource/mcp",
				anyOrigin(s.resourceMetadata(resourceMCP, "billet workspaces (MCP)")))
			mux.Handle("/mcp", s.authenticated(s.opts.Tokens.MCP, resourceMCP))
		}
	}

	if s.opts.Previews == nil {
		return s.guarded(mux)
	}

	mux.HandleFunc("GET /previews/authorize", s.previewAuthorize)

	guarded := s.guarded(mux)

	// A PREVIEW'S HOST IS THE ONE PLACE A HOST DECIDES ANYTHING: a request naming a
	// preview goes to its guest and never to the control plane's routes, outside their
	// headers and bounds, which are the control plane's own. Every other request is the
	// control plane's whatever its Host says.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.routePreview(w, r) {
			return
		}

		guarded.ServeHTTP(w, r)
	})
}

// maxRequestBody bounds what the edge reads of a request: none of its routes
// takes more than a small form.
const maxRequestBody = 64 << 10

// guarded is every response's headers and every request's bound.
func (s *Server) guarded(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if s.opts.Secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)

		next.ServeHTTP(w, r)
	})
}

// approval is a page a person approves on, or the sign-in they pass through on
// the way: it keeps its opener and sends its own origin, and every other route
// keeps the edge's stricter headers.
//
// A browser posting a form under no-referrer writes Origin: null (the Fetch
// standard's Origin header for a request not in cors mode), which the Origin
// check refuses, so no approval could ever be posted; same-origin still sends
// nothing to another site. And a client that opened the approval in a popup
// keeps its handle on it.
func approval(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "unsafe-none")

		next(w, r)
	})
}
