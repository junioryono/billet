package edge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// live is a standing session this process holds the grant of, and for a GitHub
// person their token, which lives nowhere else (ADR-035): a session whose live
// entry this process does not hold, as after a restart, is asked to sign in
// again rather than trusted on its row alone.
type live struct {
	mu        sync.Mutex
	grant     *webauth.Grant
	token     github.UserToken
	checkedAt time.Time
}

// refusal is why a request was not authenticated: its status, code and words.
type refusal struct {
	status        int
	code, message string
	// clear says the browser's session cookies name nothing worth keeping.
	clear bool
}

func (r *refusal) write(w http.ResponseWriter, c webauth.Cookies) {
	if r.clear {
		http.SetCookie(w, c.ClearSession())
		http.SetCookie(w, c.ClearCSRF())
	}
	api.WriteError(w, r.status, r.code, r.message)
}

var (
	refuseNoCredential = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"sign in, or present a bearer token from an issuer this control plane trusts", false}
	refuseBoth = &refusal{http.StatusBadRequest, api.CodeBadRequest,
		"a request carries a session or a bearer token, never both", false}
	refuseBearer = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the bearer token is not one an issuer this control plane trusts vouches for", false}
	refuseNoSession = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the session has ended or expired; sign in again", true}
	refuseSignInAgain = &refusal{http.StatusUnauthorized, api.CodeSignInAgain,
		"this control plane no longer holds what the session was signed in with; sign in again", true}
	refuseNoAccess = &refusal{http.StatusForbidden, api.CodeForbidden,
		"GitHub says you can see none of the repositories this deployment serves", true}
	refuseUnavailable = &refusal{http.StatusServiceUnavailable, api.CodeUnavailable,
		"who you are or what you may see could not be checked just now; try again", false}
)

// authenticated is next behind authentication: the request's grant in its
// context, and the request's context ending when the grant stops holding.
func (s *Server) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant, perRequest, refused := s.authenticate(r)
		if refused != nil {
			refused.write(w, s.cookies)

			return
		}
		if perRequest {
			defer grant.End()
		}

		ctx, cancel := grant.Bind(r.Context())
		defer cancel()

		next.ServeHTTP(w, r.WithContext(webauth.WithGrant(ctx, grant)))
	})
}

// authenticate is the request's grant, whether it is the request's own (a
// bearer token's, ended when the request is), or why there is none.
func (s *Server) authenticate(r *http.Request) (*webauth.Grant, bool, *refusal) {
	token, hasSession := s.cookies.SessionToken(r)
	bearer := r.Header.Values("Authorization")

	switch {
	case hasSession && len(bearer) > 0:
		return nil, false, refuseBoth
	case len(bearer) > 0:
		g, refused := s.bearer(r.Context(), bearer)

		return g, true, refused
	case hasSession:
		g, refused := s.session(r.Context(), token)

		return g, false, refused
	}

	return nil, false, refuseNoCredential
}

// bearer is a bearer token's grant. A token naming an issuer this edge does not
// trust is refused before anything is asked of anyone.
func (s *Server) bearer(ctx context.Context, header []string) (*webauth.Grant, *refusal) {
	raw, ok := strings.CutPrefix(header[0], "Bearer ")
	if len(header) != 1 || !ok || raw == "" {
		return nil, refuseBearer
	}

	iss, ok := oidc.IssuerOf(raw)
	if !ok {
		return nil, refuseBearer
	}

	issuer, ok := s.issuerNamed(iss)
	if !ok {
		return nil, refuseBearer
	}

	now := s.opts.Now()

	claims, err := issuer.Verifier.Verify(ctx, raw, now)
	switch {
	case errors.Is(err, oidc.ErrUnavailable):
		s.opts.Log.Warn("an issuer could not be asked about a bearer token", "issuer", iss, "error", err)

		return nil, refuseUnavailable
	case err != nil:
		return nil, refuseBearer
	}

	scope := issuer.Grant.Within(s.opts.Served)
	if scope.Empty() {
		return nil, refuseNoAccess
	}

	expires := now.Add(s.opts.Lifetime)
	if claims.Expiry.Before(expires) {
		expires = claims.Expiry
	}

	p := webauth.Principal{Kind: webauth.KindOIDC, Issuer: iss, Subject: claims.Subject, DisplayName: claims.Name}

	return webauth.NewGrant(s.base, p, scope, expires), nil
}

// issuerNamed is the configured issuer whose identifier is iss.
func (s *Server) issuerNamed(iss string) (Issuer, bool) {
	for _, i := range s.opts.Issuers {
		if i.Verifier.Name() == iss {
			return i, true
		}
	}

	return Issuer{}, false
}

// session is a session token's grant: the row read at every request, so a
// session ended anywhere is refused on its next request, and the grant this
// process holds for it, read again from GitHub once it is older than the
// recheck.
func (s *Server) session(ctx context.Context, token webauth.Secret) (*webauth.Grant, *refusal) {
	row, err := s.opts.Store.Read(ctx, token.Hash())
	switch {
	case errors.Is(err, ErrNoSession):
		return nil, refuseNoSession
	case err != nil:
		s.opts.Log.Warn("a session could not be read", "error", err)

		return nil, refuseUnavailable
	}

	now := s.opts.Now()
	if !row.standsAt(now) {
		s.drop(row.ID)

		return nil, refuseNoSession
	}

	l, ok := s.liveFor(&row)
	if !ok {
		return nil, refuseSignInAgain
	}

	if row.Kind == webauth.KindGitHub {
		if refused := s.recheck(ctx, &row, l, now); refused != nil {
			return nil, refused
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.grant.Holds() {
		return nil, refuseNoSession
	}

	return l.grant, nil
}

// liveFor is the live entry for a standing session. An issuer's session is
// rebuilt from the issuer's grant, which the configuration holds; a GitHub
// person's cannot be, since only this process held their token.
func (s *Server) liveFor(row *Session) (*live, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if l, ok := s.live[row.ID]; ok {
		l.mu.Lock()
		holds := l.grant.Holds()
		l.mu.Unlock()

		if holds {
			return l, true
		}

		delete(s.live, row.ID)
		if row.Kind == webauth.KindGitHub {
			return nil, false
		}
	}

	if row.Kind != webauth.KindOIDC {
		return nil, false
	}

	issuer, ok := s.issuerNamed(row.Issuer)
	if !ok {
		return nil, false
	}

	scope := issuer.Grant.Within(s.opts.Served)
	if scope.Empty() {
		return nil, false
	}

	l := &live{grant: webauth.NewGrant(s.base, principalOf(row), scope, row.ExpiresAt), checkedAt: s.opts.Now()}
	s.live[row.ID] = l

	return l, true
}

// principalOf is who a session row is for.
func principalOf(row *Session) webauth.Principal {
	return webauth.Principal{Kind: row.Kind, Issuer: row.Issuer, Subject: row.Subject, SubjectID: row.SubjectID,
		DisplayName: row.DisplayName, SessionID: row.ID}
}

// recheckBudget bounds one recheck, which may refresh a token and read every
// page of what the person may see.
const recheckBudget = 30 * time.Second

// recheck reads again from GitHub what a person may see, once their grant is
// older than the recheck; concurrent requests of one session share one read.
// GitHub refusing the person's token ends the session; GitHub not answering
// refuses this request and keeps the session, since could-not-tell says nothing
// of the person.
func (s *Server) recheck(ctx context.Context, row *Session, l *live, now time.Time) *refusal {
	l.mu.Lock()
	due := now.Sub(l.checkedAt) >= s.opts.Recheck
	l.mu.Unlock()

	if !due {
		return nil
	}

	// NOT THE REQUEST'S CONTEXT ALONE: the read is shared, and one caller going
	// away must not fail the others waiting on it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckBudget)
	defer cancel()

	result, _, _ := s.sf.Do(row.ID, func() (any, error) {
		return s.reread(ctx, row, l, now), nil
	})

	refused, _ := result.(*refusal)

	return refused
}

// reread is one recheck's work.
func (s *Server) reread(ctx context.Context, row *Session, l *live, now time.Time) *refusal {
	l.mu.Lock()
	token, checked := l.token, l.checkedAt
	l.mu.Unlock()

	if now.Sub(checked) < s.opts.Recheck {
		return nil
	}

	gh := s.opts.GitHub
	if gh == nil {
		return refuseSignInAgain
	}

	if !token.ExpiresAt.IsZero() && !now.Before(token.ExpiresAt.Add(-time.Minute)) {
		fresh, err := gh.Refresh(ctx, token, now)
		switch {
		case errors.Is(err, github.ErrSignInAgain):
			s.end(row, EndRevoked, "github: the person's token was refused")

			return refuseSignInAgain
		case err != nil:
			s.opts.Log.Warn("a person's GitHub token could not be refreshed", "session", row.ID, "error", err)

			return refuseUnavailable
		}
		token = fresh
	}

	repos, err := gh.VisibleRepositories(ctx, token)
	switch {
	case errors.Is(err, github.ErrSignInAgain):
		s.end(row, EndRevoked, "github: the person's token was refused")

		return refuseSignInAgain
	case err != nil:
		s.opts.Log.Warn("what a person may see could not be read from GitHub", "session", row.ID, "error", err)

		return refuseUnavailable
	}

	scope := webauth.NewScope(nil, repos).Within(s.opts.Served)
	if scope.Empty() {
		s.end(row, EndRevoked, "github: the person sees no served repository")

		return refuseNoAccess
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.token, l.checkedAt = token, now
	// A NARROWER SCOPE ENDS WHAT THE OLD ONE AUTHORISED, and a new grant carries
	// the session on: a request running for a repository the person can no longer
	// see must not keep running.
	if !l.grant.Rescope(scope) {
		l.grant = webauth.NewGrant(s.base, principalOf(row), scope, row.ExpiresAt)
	}

	return nil
}

// end ends a session in the store and drops its grant. A store that cannot be
// written is logged: the grant is dropped regardless, so this process stops
// honouring it, and the next request reads the row again.
func (s *Server) end(row *Session, why, by string) {
	ctx, cancel := context.WithTimeout(s.base, 10*time.Second)
	defer cancel()

	if _, err := s.opts.Store.End(ctx, row.ID, why, by); err != nil {
		s.opts.Log.Warn("a session could not be ended in the ledger", "session", row.ID, "error", err)
	}
	s.drop(row.ID)
}

// drop ends the grant this process holds for a session and forgets it.
func (s *Server) drop(id string) {
	s.mu.Lock()
	l, ok := s.live[id]
	delete(s.live, id)
	s.mu.Unlock()

	if ok {
		l.mu.Lock()
		l.grant.End()
		l.mu.Unlock()
	}
}

// hold keeps a new session's grant.
func (s *Server) hold(id string, l *live) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.live[id] = l
}

// The watch's cadence and bound.
const (
	watchEvery   = 2 * time.Second
	watchBatch   = 500
	sweepEvery   = time.Hour
	sessionsKept = 30 * 24 * time.Hour
)

// Watch ends the grant of every session the store says ended, so the requests
// and streams it authorised end too, until ctx ends. It reads the store only
// while this process holds a grant: an idle edge reads nothing.
func (s *Server) Watch(ctx context.Context) {
	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()

	since := s.opts.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		now := s.opts.Now()

		if !s.prune() {
			since = now

			continue
		}

		ended, err := s.opts.Store.EndedSince(ctx, since, watchBatch)
		if err != nil {
			s.opts.Log.Warn("the sessions ended since the last look could not be read", "error", err)

			continue
		}

		for _, e := range ended {
			s.drop(e.ID)
			if e.EndedAt.After(since) {
				since = e.EndedAt
			}
		}
		if len(ended) < watchBatch {
			since = now.Add(-watchEvery)
		}
	}
}

// prune forgets every grant that stopped holding, and answers whether any is
// still held.
func (s *Server) prune() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id, l := range s.live {
		l.mu.Lock()
		holds := l.grant.Holds()
		l.mu.Unlock()

		if !holds {
			delete(s.live, id)
		}
	}

	return len(s.live) > 0
}

// Sweep forgets sessions that expired or ended more than thirty days ago, every
// hour until ctx ends.
func (s *Server) Sweep(ctx context.Context) {
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if n, err := s.opts.Store.Forget(ctx, s.opts.Now().Add(-sessionsKept)); err != nil {
			s.opts.Log.Warn("old sessions could not be forgotten", "error", err)
		} else if n > 0 {
			s.opts.Log.Info("forgot old sessions", "count", n)
		}
	}
}
