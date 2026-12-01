package edge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// ErrNoToken is a token no grant names: never minted, replaced by a rotation, or
// forgotten past retention.
var ErrNoToken = errors.New("edge: no such token")

// Token is one grant as the store holds it: a person's approval of one client for
// one resource and scope (#517). EndedAt is zero while it stands.
type Token struct {
	ID              string
	AccessExpiresAt time.Time
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	EndedAt         time.Time
}

// standsAt says the grant authorises anything at now.
func (t *Token) standsAt(now time.Time) bool {
	return t.EndedAt.IsZero() && !t.ExpiresAt.IsZero() && now.Before(t.ExpiresAt)
}

// NewToken is a grant to write.
type NewToken struct {
	ID              string
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

// Rotation is one refresh's new tokens, as their hashes.
type Rotation struct {
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
}

// Why a grant ended early, as the store records it.
const (
	EndTokenRevoked = "revoked"
	EndTokenReused  = "refresh_reused"
	EndTokenLost    = "access_lost"
)

// TokenStore is where grants are kept: the ledger, in a deployment.
type TokenStore interface {
	// Create writes a grant.
	Create(ctx context.Context, t NewToken) error
	// ByAccess is the grant an access token's hash names: ErrNoToken for none, any
	// other error could-not-tell.
	ByAccess(ctx context.Context, accessHash string) (Token, error)
	// ByRefresh is the grant a refresh token's hash names, and whether it is the
	// grant's current one rather than one a rotation replaced.
	ByRefresh(ctx context.Context, refreshHash string) (Token, bool, error)
	// ByID is one grant by its id.
	ByID(ctx context.Context, id string) (Token, error)
	// Rotate replaces a standing grant's tokens, fenced on the refresh token
	// presented; false is a grant another rotation took first, or one over.
	Rotate(ctx context.Context, id, presentedHash string, r Rotation, now time.Time) (bool, error)
	// End ends one grant once.
	End(ctx context.Context, id, why, by string) (bool, error)
	// StandingOf is how many grants one person holds standing at now.
	StandingOf(ctx context.Context, subjectID string, now time.Time) (int64, error)
	// EndOfPerson ends every standing grant of one person, by GitHub's id.
	EndOfPerson(ctx context.Context, subjectID, why, by string) (int64, error)
	// EndedSince is the grants ended after the cursor, as SessionStore's.
	EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error)
	// Forget deletes the grants that expired or ended before before.
	Forget(ctx context.Context, before time.Time) (int64, error)
}

// TokenOptions turns on the edge's authorisation server and, with MCP, its MCP
// endpoint (#517).
type TokenOptions struct {
	Store TokenStore
	// RefreshLifetime is how long an approval lasts before its person approves it
	// again.
	RefreshLifetime time.Duration
	// MCP, when set, is served at /mcp to a token approved for it.
	MCP http.Handler
}

// anyOrigin is a cookieless route any origin may call: it answers a preflight,
// allows the one method each route takes (GET for a document, POST for the rest),
// and refuses any other.
func anyOrigin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := http.MethodPost
		if strings.HasPrefix(r.URL.Path, "/.well-known/") {
			method = http.MethodGet
		}

		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", "*")
		hd.Set("Access-Control-Allow-Methods", method)
		hd.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		hd.Set("Access-Control-Max-Age", "600")

		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
		case method:
			h.ServeHTTP(w, r)
		default:
			hd.Set("Allow", method)
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "this route takes "+method)
		}
	})
}

// accessLifetime is how long an access token lives. Short, because what a
// token's grant is checked against at each request is its row, and a client
// refreshes it without its person.
const accessLifetime = time.Hour

// The resources a token is approved for, below the public origin.
const (
	resourceMCP = "/mcp"
	resourceAPI = "/api/v1"
)

// resource is a resource's whole identifier.
func (s *Server) resource(path string) string { return s.opts.Origin + path }

// knownResource says r names one of the edge's resources.
func (s *Server) knownResource(r string) bool {
	return r == s.resource(resourceMCP) || r == s.resource(resourceAPI)
}

// tokensOn says the authorisation server is served.
func (s *Server) tokensOn() bool { return s.opts.Tokens != nil && s.opts.Tokens.Store != nil }

// refuseWrongResource is a token approved for another of the edge's resources.
var (
	refuseWrongResource = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the bearer token was approved for another resource of this control plane", false}
	refuseTokenExpired = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the access token has expired; refresh it", false}
	refuseCookieAtMCP = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"MCP takes a bearer token this control plane minted, never a session cookie", false}
	refuseNotBilletToken = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"MCP takes a bearer token this control plane minted", false}
)

// tokenBearer is a billet-minted access token's grant, bound to the resource it
// was approved for. The grant's row is read at every request, so a revocation is
// refused on the next one.
func (s *Server) tokenBearer(ctx context.Context, raw, resource string) (*webauth.Grant, *refusal) {
	if !s.tokensOn() {
		return nil, refuseBearer
	}

	t, err := s.opts.Tokens.Store.ByAccess(ctx, webauth.HashOf(raw))
	switch {
	case errors.Is(err, ErrNoToken):
		return nil, refuseBearer
	case err != nil:
		s.opts.Log.Warn("a token could not be read", "error", err)

		return nil, refuseUnavailable
	}

	now := s.opts.Now()

	switch {
	case !t.standsAt(now), s.lostSince(t.SubjectID, t.CreatedAt):
		return nil, refuseBearer
	case !now.Before(t.AccessExpiresAt):
		return nil, refuseTokenExpired
	case t.Resource != resource:
		return nil, refuseWrongResource
	}

	expires := t.AccessExpiresAt
	if t.ExpiresAt.Before(expires) {
		expires = t.ExpiresAt
	}

	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: t.Subject, SubjectID: t.SubjectID,
		DisplayName: t.DisplayName, TokenID: t.ID}

	g := webauth.NewTokenGrant(s.base, p, t.Resource, strings.Fields(t.Scope), expires) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
	s.inflight.add(t.ID, g)

	return g, nil
}

// inflight is the grants of token-authenticated requests still being served,
// by token id, so the watch can end what a revoked token is running: an attach
// stream, a long MCP call. A grant is dropped when its request ends.
type inflight struct {
	mu     sync.Mutex
	grants map[string]map[*webauth.Grant]struct{}
}

func (f *inflight) add(id string, g *webauth.Grant) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.grants == nil {
		f.grants = map[string]map[*webauth.Grant]struct{}{}
	}
	if f.grants[id] == nil {
		f.grants[id] = map[*webauth.Grant]struct{}{}
	}
	f.grants[id][g] = struct{}{}
}

func (f *inflight) remove(id string, g *webauth.Grant) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.grants[id], g)
	if len(f.grants[id]) == 0 {
		delete(f.grants, id)
	}
}

// endPerson ends every in-flight grant of one person's tokens.
func (f *inflight) endPerson(subjectID string) {
	f.mu.Lock()
	var held []*webauth.Grant
	for id, grants := range f.grants {
		for g := range grants {
			if g.Principal.SubjectID == subjectID {
				held = append(held, g)
				delete(grants, g)
			}
		}
		if len(grants) == 0 {
			delete(f.grants, id)
		}
	}
	f.mu.Unlock()

	for _, g := range held {
		g.End()
	}
}

// end ends every in-flight grant of a token.
func (f *inflight) end(id string) {
	f.mu.Lock()
	held := f.grants[id]
	delete(f.grants, id)
	f.mu.Unlock()

	for g := range held {
		g.End()
	}
}

// ids is the tokens with a request in flight.
func (f *inflight) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, 0, len(f.grants))
	for id := range f.grants {
		out = append(out, id)
	}

	return out
}

// lookTokens reads the grants ended after the cursor, a page at a time, ending
// each one's in-flight requests, and answers where the next look starts, as look
// does for sessions.
func (s *Server) lookTokens(ctx context.Context, since time.Time, after string, now time.Time) (time.Time, string) {
	for range watchPages {
		ended, err := s.opts.Tokens.Store.EndedSince(ctx, since, after, watchBatch)
		if err != nil {
			s.opts.Log.Warn("the tokens ended since the last look could not be read", "error", err)

			return since, after
		}

		for _, e := range ended {
			s.inflight.end(e.ID)
			since, after = e.EndedAt, e.ID
		}

		if len(ended) < watchBatch {
			return now.Add(-watchOverlap), ""
		}
	}

	return since, after
}

// reconcileTokens reads the row of every token with a request in flight and ends
// those that no longer stand: an end committed later than the watch's overlap, or
// stamped by a clock further behind, is still seen. A read that fails ends nothing.
func (s *Server) reconcileTokens(ctx context.Context, now time.Time) {
	for _, id := range s.inflight.ids() {
		t, err := s.opts.Tokens.Store.ByID(ctx, id)
		switch {
		case errors.Is(err, ErrNoToken):
			s.inflight.end(id)
		case err != nil:
			s.opts.Log.Warn("a token in use could not be read", "token", id, "error", err)
		case !t.standsAt(now):
			s.inflight.end(id)
		}
	}
}

// endTokensOf ends every token of a person GitHub no longer signs in, and what
// they are running.
//
// THE FENCE FIRST, THEN THE LEDGER: from the moment it is recorded, this process
// refuses every grant of theirs made before it and every approval of theirs given
// before it, so an approval still waiting to be exchanged, and a ledger write that
// fails, leave nothing the person's lost access could still use here.
func (s *Server) endTokensOf(ctx context.Context, subjectID, by string) {
	if !s.tokensOn() || subjectID == "" {
		return
	}

	s.loseAccess(subjectID, s.opts.Now())
	s.inflight.endPerson(subjectID)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if _, err := s.opts.Tokens.Store.EndOfPerson(ctx, subjectID, EndTokenLost, by); err != nil {
		s.opts.Log.Warn("a person's tokens could not be ended in the ledger; this process refuses them",
			"subject_id", subjectID, "error", err)
	}
}

// loseAccess records that GitHub ended a person's access at at, forgetting what
// is older than any grant's life.
func (s *Server) loseAccess(subjectID string, at time.Time) {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()

	if s.lost == nil {
		s.lost = map[string]time.Time{}
	}
	for id, when := range s.lost {
		if at.Sub(when) > s.opts.Tokens.RefreshLifetime {
			delete(s.lost, id)
		}
	}
	s.lost[subjectID] = at
}

// lostSince says GitHub ended a person's access at or after since: whatever they
// were granted, or approved, at since no longer holds.
func (s *Server) lostSince(subjectID string, since time.Time) bool {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()

	when, ok := s.lost[subjectID]

	return ok && !when.Before(since)
}
