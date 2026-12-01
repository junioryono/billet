package edge

import (
	"context"
	"errors"
	"fmt"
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
// person their token, which lives nowhere else (ADR-036): a session whose live
// entry this process does not hold, as after a restart, is asked to sign in
// again rather than trusted on its row alone.
type live struct {
	mu        sync.Mutex
	grant     *webauth.Grant
	token     github.UserToken
	checkedAt time.Time
	// failedAt is when the last recheck GitHub did not answer was, zero once one
	// succeeds.
	failedAt time.Time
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
	refuseTooMany = &refusal{http.StatusForbidden, api.CodeForbidden,
		"you see more repositories through the sign-in App than this control plane reads at once", true}
	refuseExpired = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the bearer token has expired", false}
)

// authenticated is next behind authentication for one of the edge's resources
// (its path below the origin): the request's grant in its context, and the
// request's context ending when the grant stops holding.
func (s *Server) authenticated(next http.Handler, resource string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// MCP IS NEVER A BROWSER'S TO CALL: a request a page made carries its origin,
		// and one that is not this control plane's is refused before anything is
		// read (DNS rebinding, and a page borrowing a token it should not hold).
		if resource == resourceMCP && len(r.Header.Values("Origin")) > 0 && !webauth.OriginIs(r, s.opts.Origin) {
			api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

			return
		}

		a := s.authenticate(r, resource)
		s.afterAuthenticating()
		// A SESSION'S GRANT ENDED WHILE IT WAS AUTHENTICATED is asked about once more:
		// a recheck that narrowed the session's scope ends the grant this request
		// held and installs another, and the session itself still stands. What the
		// second asking finds decides, an ended session's refusal included.
		if a.refused == nil && !a.perRequest && !a.grant.Holds() {
			a = s.authenticate(r, resource)
			s.afterAuthenticating()
		}
		if a.refused != nil {
			s.challenge(w, a, resource)
			a.refused.write(w, s.cookies)

			return
		}
		if a.perRequest {
			defer a.grant.End()
		}
		if a.grant.IsToken() {
			defer s.inflight.remove(a.grant.Principal.TokenID, a.grant)
		}

		// A BROWSER CANNOT BE MADE TO SEND A COMMAND (ADR-017): any request a
		// session cookie authenticates that is not a read carries this origin and
		// the session's CSRF token, whatever route it is for, so a mutation added
		// to the API later is held to it without remembering to be.
		if a.csrfHash != "" && !safeMethod(r.Method) {
			if err := webauth.CheckMutation(r, s.opts.Origin, a.csrfHash); err != nil {
				api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

				return
			}
		}

		ctx, cancel := a.grant.Bind(r.Context())
		defer cancel()

		// NO HANDLER RUNS UNDER A GRANT ALREADY OVER. A bearer token's is over when
		// the token expired; a session's, asked about twice, is over only when it
		// ended again in between, which says nothing of whether the session stands,
		// so its cookies are left alone and the request may be made again.
		if !a.grant.Holds() {
			over := refuseUnavailable
			if a.perRequest {
				over = refuseExpired
			}
			s.challenge(w, authentication{refused: over, bearer: a.bearer}, resource)
			over.write(w, s.cookies)

			return
		}

		next.ServeHTTP(w, r.WithContext(webauth.WithGrant(ctx, a.grant)))
	})
}

// afterAuthenticating runs the test's hook, if one is set.
func (s *Server) afterAuthenticating() {
	if s.authenticatedHook != nil {
		s.authenticatedHook()
	}
}

// safeMethod says a method only reads.
func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// authentication is what authenticate found: the grant, whether it is the
// request's own (a bearer token's, ended when the request is), the session's
// CSRF hash for a cookie, or why there is none.
type authentication struct {
	grant      *webauth.Grant
	perRequest bool
	csrfHash   string
	refused    *refusal
	// bearer says a bearer token was presented, which a refusal's challenge
	// names as invalid.
	bearer bool
}

// authenticate is the request's authentication for one of the edge's resources.
// MCP takes only a token this control plane minted for it; the API takes a
// session, an issuer's token or a token minted for the API.
func (s *Server) authenticate(r *http.Request, resource string) authentication {
	token, hasSession := s.cookies.SessionToken(r)
	presented := s.cookies.SessionPresented(r)
	bearer := r.Header.Values("Authorization")

	switch {
	case presented && len(bearer) > 0:
		return authentication{refused: refuseBoth}
	case presented && resource == resourceMCP:
		return authentication{refused: refuseCookieAtMCP}
	case presented && !hasSession:
		// TWO SESSION COOKIES, OR AN EMPTY ONE, is what one planted beside the real
		// one looks like: nothing is read for it.
		return authentication{refused: refuseNoSession}
	case len(bearer) > 0:
		g, refused := s.bearer(r.Context(), bearer, resource)

		return authentication{grant: g, perRequest: true, refused: refused, bearer: true}
	case hasSession:
		g, csrf, refused := s.session(r.Context(), token)

		return authentication{grant: g, csrfHash: csrf, refused: refused}
	}

	return authentication{refused: refuseNoCredential}
}

// challenge names, on a refusal that asks for authentication, where a client
// learns how to get a token for this resource (RFC 9728 5.1), when the edge
// mints them.
func (s *Server) challenge(w http.ResponseWriter, a authentication, resource string) {
	if !s.tokensOn() || a.refused == nil || a.refused.status != http.StatusUnauthorized {
		return
	}
	if resource == resourceMCP && s.opts.Tokens.MCP == nil {
		return
	}

	v := `Bearer resource_metadata="` + s.metadataURL(resource) + `", scope="` + webauth.ScopeWorkspaces + `"`
	if a.bearer {
		v += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", v)
}

// bearer is a bearer token's grant. A token naming an issuer this edge does not
// trust is refused before anything is asked of anyone.
func (s *Server) bearer(ctx context.Context, header []string, resource string) (*webauth.Grant, *refusal) {
	raw, ok := strings.CutPrefix(header[0], "Bearer ")
	if len(header) != 1 || !ok || raw == "" {
		return nil, refuseBearer
	}

	// A TOKEN THIS CONTROL PLANE MINTED is read from the ledger by its hash, never
	// parsed as an issuer's; and MCP takes nothing else.
	if strings.HasPrefix(raw, webauth.AccessTokenPrefix) {
		return s.tokenBearer(ctx, raw, s.resource(resource))
	}
	if resource == resourceMCP {
		return nil, refuseNotBilletToken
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

	// NO LONGER THAN THE TOKEN, AND NEVER ALREADY OVER: a token within the
	// verifier's leeway past its expiry is refused here as expired, rather than
	// granted a context that is cancelled before the request begins. The clock is
	// read again, since asking the issuer for its keys can take a while, and a
	// token can expire while it does.
	now = s.opts.Now()
	expires := now.Add(s.opts.Lifetime)
	if claims.Expiry.Before(expires) {
		expires = claims.Expiry
	}
	if !expires.After(now) {
		return nil, refuseExpired
	}

	p := webauth.Principal{Kind: webauth.KindOIDC, Issuer: iss, Subject: claims.Subject, DisplayName: claims.Name}

	return webauth.NewGrant(s.base, p, scope, expires), nil //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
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
func (s *Server) session(ctx context.Context, token webauth.Secret) (*webauth.Grant, string, *refusal) {
	return s.sessionByHash(ctx, token.Hash())
}

// sessionByHash is session for the hash of a session's token: what a preview session
// holds of its parent's, never the token itself.
func (s *Server) sessionByHash(ctx context.Context, tokenHash string) (*webauth.Grant, string, *refusal) {
	row, err := s.opts.Store.Read(ctx, tokenHash)
	switch {
	case errors.Is(err, ErrNoSession):
		return nil, "", refuseNoSession
	case err != nil:
		s.opts.Log.Warn("a session could not be read", "error", err)

		return nil, "", refuseUnavailable
	}

	now := s.opts.Now()
	if !row.standsAt(now) {
		s.drop(row.ID)

		return nil, "", refuseNoSession
	}

	l, ok := s.liveFor(&row)
	if !ok {
		return nil, "", refuseSignInAgain
	}

	if row.Kind == webauth.KindGitHub {
		if refused := s.recheck(ctx, &row, l, now); refused != nil {
			return nil, "", refused
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.grant.Holds() {
		return nil, "", refuseNoSession
	}

	return l.grant, row.CSRFHash, nil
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
// page of what the person may see; recheckBackoff is how long a recheck GitHub
// did not answer is not asked again.
const (
	recheckBudget  = 30 * time.Second
	recheckBackoff = 30 * time.Second
)

// recheck reads again from GitHub what a person may see, once their grant is
// older than the recheck; concurrent requests of one session share one read.
// GitHub refusing the person's token ends the session; GitHub not answering
// refuses this request and keeps the session, since could-not-tell says nothing
// of the person, and the next requests for a while are refused the same way
// without asking again, so an outage does not spend the person's rate limit on
// every request.
func (s *Server) recheck(ctx context.Context, row *Session, l *live, now time.Time) *refusal {
	l.mu.Lock()
	due := now.Sub(l.checkedAt) >= s.opts.Recheck
	backingOff := !l.failedAt.IsZero() && now.Sub(l.failedAt) < recheckBackoff
	l.mu.Unlock()

	switch {
	case !due:
		return nil
	case backingOff:
		return refuseUnavailable
	}

	// NOT THE REQUEST'S CONTEXT ALONE: the read is shared, and one caller going
	// away must not fail the others waiting on it. Each caller still waits only
	// as long as its own context lets it.
	shared := s.sf.DoChan(row.ID, func() (any, error) {
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckBudget)
		defer cancel()

		return s.safeReread(read, row, l, now), nil
	})

	select {
	case got := <-shared:
		refused, ok := got.Val.(*refusal)
		if !ok {
			return refuseUnavailable
		}

		return refused
	case <-ctx.Done():
		return refuseUnavailable
	}
}

// safeReread is reread, with a panic in it answered as a recheck GitHub did not
// answer and backed off from as one.
//
// A PANIC HERE IS RECOVERED HERE: singleflight raises a panic from a read with
// waiters on a goroutine of its own, which nothing recovers, so one bad answer
// from GitHub would end the control plane.
func (s *Server) safeReread(ctx context.Context, row *Session, l *live, now time.Time) *refusal {
	refused := refuseUnavailable
	func() {
		defer func() {
			if p := recover(); p != nil {
				s.opts.Log.Error("a recheck panicked", "session", row.ID, "panic", fmt.Sprint(p))
				s.failed(l)
			}
		}()
		refused = s.reread(ctx, row, l, now)
	}()

	return refused
}

// reread is one recheck's work.
func (s *Server) reread(ctx context.Context, row *Session, l *live, now time.Time) *refusal {
	l.mu.Lock()
	token, checked, failedAt := l.token, l.checkedAt, l.failedAt
	l.mu.Unlock()

	// JUDGED AGAIN HERE, by the one read that runs: a caller that passed the check
	// before another's read finished must not start a second read GitHub will not
	// answer, nor one already made.
	switch {
	case now.Sub(checked) < s.opts.Recheck:
		return nil
	case !failedAt.IsZero() && s.opts.Now().Sub(failedAt) < recheckBackoff:
		return refuseUnavailable
	}

	gh := s.opts.GitHub
	if gh == nil {
		return refuseSignInAgain
	}

	if !token.ExpiresAt.IsZero() && !now.Before(token.ExpiresAt.Add(-time.Minute)) {
		fresh, err := gh.Refresh(ctx, token, now)
		switch {
		case errors.Is(err, github.ErrNoRefreshToken):
			// THIS SESSION CANNOT GO ON, and GitHub said nothing of the person: the
			// session alone ends, and nothing of theirs is fenced.
			s.revoke(ctx, row, "edge: the session holds no refresh token")

			return refuseSignInAgain
		case errors.Is(err, github.ErrSignInAgain):
			s.lose(ctx, row, "github: the person's token was refused")

			return refuseSignInAgain
		case err != nil:
			s.opts.Log.Warn("a person's GitHub token could not be refreshed", "session", row.ID, "error", err)
			s.failed(l)

			return refuseUnavailable
		}

		// KEPT AT ONCE, whatever the read after it does: a refresh token is good
		// for one refresh, and losing the new one to a read GitHub did not answer
		// would turn a short outage into a session that must sign in again.
		token = fresh
		l.mu.Lock()
		l.token = fresh
		l.mu.Unlock()
	}

	repos, err := gh.VisibleRepositories(ctx, token)
	switch {
	case errors.Is(err, github.ErrSignInAgain):
		s.lose(ctx, row, "github: the person's token was refused")

		return refuseSignInAgain
	case errors.Is(err, github.ErrTooManyRepositories):
		s.revoke(ctx, row, "github: the person sees more repositories than billet reads at once")

		return refuseTooMany
	case err != nil:
		s.opts.Log.Warn("what a person may see could not be read from GitHub", "session", row.ID, "error", err)
		s.failed(l)

		return refuseUnavailable
	}

	scope := webauth.NewScope(nil, repos).Within(s.opts.Served)
	if scope.Empty() {
		s.lose(ctx, row, "github: the person sees no served repository")

		return refuseNoAccess
	}

	// ONLY ONTO THE GRANT THIS PROCESS STILL HOLDS FOR THE SESSION: a revocation
	// the watch applied while GitHub was being read dropped it, and a new grant
	// put on the dropped entry would serve the revoked session and be ended by
	// nobody. In the order liveFor takes the two locks.
	s.mu.Lock()
	current := s.live[row.ID] == l
	l.mu.Lock()
	s.mu.Unlock()
	defer l.mu.Unlock()

	if !current || !l.grant.Holds() {
		return refuseNoSession
	}

	l.checkedAt, l.failedAt = now, time.Time{}
	// A NARROWER SCOPE ENDS WHAT THE OLD ONE AUTHORISED, and a new grant carries
	// the session on: a request running for a repository the person can no longer
	// see must not keep running.
	if !l.grant.Rescope(scope) {
		l.grant = webauth.NewGrant(s.base, principalOf(row), scope, row.ExpiresAt) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
	}

	return nil
}

// lose ends a session GitHub no longer signs in, and every grant of its person.
//
// NOTHING IS WRITTEN UNTIL EVERYTHING IS REFUSED HERE: the fence on the person's
// grants and approvals and the session's own grant are ended first, so a write
// that waits, or fails, leaves nothing of theirs served by this process meanwhile.
func (s *Server) lose(ctx context.Context, row *Session, by string) {
	madeBy := s.fenceTokensOf(row.SubjectID)
	s.revoke(ctx, row, by)
	s.endTokensOf(ctx, row.SubjectID, madeBy, by)
}

// dropPerson drops every GitHub session of a person this process holds: GitHub
// ended their access, which no session of theirs outlives here, each signing in
// again to be proved afresh.
func (s *Server) dropPerson(subjectID string) {
	s.mu.Lock()
	var ids []string
	for id, l := range s.live {
		l.mu.Lock()
		if l.grant != nil && l.grant.Principal.Kind == webauth.KindGitHub && l.grant.Principal.SubjectID == subjectID {
			ids = append(ids, id)
		}
		l.mu.Unlock()
	}
	s.mu.Unlock()

	for _, id := range ids {
		s.drop(id)
	}
}

// provedAt is when GitHub last said a session's person may see what they see:
// its sign-in, or its last recheck that GitHub answered.
func (s *Server) provedAt(id string) (time.Time, bool) {
	s.mu.Lock()
	l, ok := s.live[id]
	s.mu.Unlock()
	if !ok {
		return time.Time{}, false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// A SESSION PAST ITS END PROVES NOTHING, though the sweep has not forgotten it.
	if l.grant == nil || !l.grant.Holds() {
		return time.Time{}, false
	}

	return l.checkedAt, true
}

// failed records a recheck GitHub did not answer, which the next requests back
// off from.
//
// STAMPED WHEN IT FAILED, not when the read began: a read that ran out its
// budget would otherwise have spent the whole backoff before it returned.
func (s *Server) failed(l *live) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.failedAt = s.opts.Now()
}

// revoke ends a session in the store as revoked and drops its grant. A store that cannot be
// written is logged: the grant is dropped regardless, so this process stops
// honouring it, and the next request reads the row again.
func (s *Server) revoke(ctx context.Context, row *Session, by string) {
	// NOT CANCELLED WITH THE REQUEST THAT FOUND IT: an end GitHub decided is
	// written even when the person's request has gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	// DROPPED BEFORE THE WRITE, which can wait: nothing the session authorised, an
	// approval waiting to be exchanged included, outlives this call's start.
	s.drop(row.ID)
	if _, err := s.opts.Store.End(ctx, row.ID, EndRevoked, by); err != nil {
		s.opts.Log.Warn("a session could not be ended in the ledger", "session", row.ID, "error", err)
	}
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

// The watch's cadence and bounds.
const (
	watchEvery = 2 * time.Second
	watchBatch = 500
	// watchPages bounds the pages one look reads; the next look goes on.
	watchPages = 20
	// watchOverlap is how far back a caught-up watch reads again each look, for
	// an end stamped by another process's clock or made visible by a commit later
	// than its stamp. Ending a grant twice is harmless; the session's own row,
	// read at every request, is what refuses it whatever the watch saw.
	watchOverlap = 30 * time.Second
	// reconcileEvery is how often the watch reads which sessions stand and ends
	// every grant it holds whose session does not: the one check that an end
	// committed later than the overlap, or stamped by a clock further behind, is
	// not missed until the grant's own expiry.
	reconcileEvery = 30 * time.Second
	// reconcilePages bounds what one look reads of a reconciliation; a pass with
	// more to read goes on at the next look.
	reconcilePages = 20
	sweepEvery     = time.Hour
	sessionsKept   = 30 * 24 * time.Hour
)

// watchPhaseBudget bounds one phase of a watch pass, the sessions' or the
// tokens', every read in it together.
const watchPhaseBudget = 10 * time.Second

// Watch ends the grant of every session the store says ended, so the requests
// and streams it authorised end too, until ctx ends. It reads the store only
// while this process holds a grant: an idle edge reads nothing.
func (s *Server) Watch(ctx context.Context) {
	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()

	since, after := s.opts.Now().Add(-watchOverlap), ""
	reconciled := s.opts.Now()
	var pass *reconciliation

	// THE TOKENS' OWN CURSOR AND RECONCILIATION, never the sessions': a token's
	// grant is no session, and the sessions' reconciliation ends every held id
	// that is not a standing session.
	tSince, tAfter := since, ""
	tReconciled := reconciled
	var tPass tokenPass

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		now := s.opts.Now()

		if s.opts.Previews != nil {
			s.reapPreviews(now)
		}

		// ONE PASS'S READS ARE BOUNDED TOGETHER: a ledger that stalls one read makes
		// the pass end and the next one try, the cursors kept, rather than hold every
		// revocation behind it.
		// EACH PHASE ITS OWN BUDGET, the tokens' and then the sessions': a ledger that
		// stalls one read ends that phase, its cursors kept, and holds the other back
		// by no more than its own budget.
		if s.tokensOn() {
			tick, endTick := context.WithTimeout(ctx, watchPhaseBudget)
			s.retryEnds(tick)

			if len(s.inflight.ids()) == 0 {
				tSince, tAfter, tPass = now.Add(-watchOverlap), "", tokenPass{}
			} else {
				tSince, tAfter = s.lookTokens(tick, tSince, tAfter, now)
				if tPass.underway() || now.Sub(tReconciled) >= reconcileEvery {
					if tPass.after(s.reconcileTokens(tick, now, tPass.next(s.inflight.ids()))) {
						tReconciled = s.opts.Now()
					}
				}
			}
			endTick()
		}

		tick, endTick := context.WithTimeout(ctx, watchPhaseBudget)

		if !s.prune() {
			// NOTHING HELD, NOTHING TO RECONCILE: a pass begun over grants that have
			// all gone is dropped, and the next begins over what is held then.
			since, after, pass = now.Add(-watchOverlap), "", nil
			endTick()

			continue
		}

		since, after = s.look(tick, since, after, now)

		if pass == nil && now.Sub(reconciled) >= reconcileEvery {
			pass = s.newReconciliation()
		}
		if pass != nil {
			switch s.reconcile(tick, now, pass) {
			case reconcileDone, reconcileFailed:
				// STAMPED WHEN IT ENDED, not when the look began: a pass whose reads
				// were slow to fail would otherwise have spent the interval before
				// it returned.
				pass, reconciled = nil, s.opts.Now()
			case reconcileGoesOn:
			}
		}
		endTick()
	}
}

// reconciliation is one pass of reconcile: how far through the standing
// sessions, in id order, it has read, and the highest id held when it began,
// past which it reads nothing.
type reconciliation struct {
	after, last string
	// cuts is how many passes in a row the phase's budget ended at this page: at
	// maxCuts the pass is begun again, so a page that keeps running long never
	// keeps the ranges before it from being read again.
	cuts int
}

// maxCuts is how many times in a row a reconciliation's page may be cut short by
// its phase's budget before the pass starts over.
const maxCuts = 3

// newReconciliation is a pass over the range of ids this process holds grants
// for: from just below the lowest, since a prefix of an id sorts before it, to
// the highest. Nil when it holds none.
func (s *Server) newReconciliation() *reconciliation {
	s.mu.Lock()
	defer s.mu.Unlock()

	var low, high string
	for id := range s.live {
		if low == "" || id < low {
			low = id
		}
		if id > high {
			high = id
		}
	}
	if high == "" {
		return nil
	}
	after := ""
	if low != "" {
		after = low[:len(low)-1]
	}

	return &reconciliation{after: after, last: high}
}

// The ways a look at a reconciliation ends.
type reconcileStep int

const (
	// reconcileDone is a pass that read through its range.
	reconcileDone reconcileStep = iota
	// reconcileGoesOn is a pass that read all a look may and goes on at the next.
	reconcileGoesOn
	// reconcileFailed is a pass a read failed in: it is dropped, and a new one
	// begins after reconcileEvery, from the start of its range, so a page that
	// keeps failing never keeps the ranges before it from being read again.
	reconcileFailed
)

// reconcile reads on through the sessions standing at now, in id order, a page
// at a time, and ends every grant this process holds whose session falls in an
// id range a page read in full and is not in it. A read that fails ends nothing
// more: a session in a range it did not read is not one it saw ended.
func (s *Server) reconcile(ctx context.Context, now time.Time, pass *reconciliation) reconcileStep {
	for range reconcilePages {
		// ONLY GRANTS HELD BEFORE THE READ ARE JUDGED BY IT: a session signed in
		// after the page was read is not on it, and is not one that ended.
		s.mu.Lock()
		held := make([]string, 0, len(s.live))
		for id := range s.live {
			held = append(held, id)
		}
		s.mu.Unlock()

		ids, err := s.opts.Store.Standing(ctx, now, pass.after, watchBatch)
		if err != nil {
			// THE PHASE'S BUDGET, NOT THE LEDGER: the pages already read stand, and
			// the next pass goes on from the last of them, a few times; a page that
			// keeps running long fails the pass, which then starts over.
			if ctx.Err() != nil {
				pass.cuts++
				if pass.cuts >= maxCuts {
					return reconcileFailed
				}

				return reconcileGoesOn
			}
			s.opts.Log.Warn("which sessions stand could not be read", "error", err)

			return reconcileFailed
		}

		// WHAT THIS PAGE COVERS: every id after the last page's, up to its own last
		// one, or every id after the last page's when it came back short, so the
		// standing sessions ran out within it.
		full := len(ids) == watchBatch
		upTo := ""
		if full {
			upTo = ids[len(ids)-1]
		}
		standing := make(map[string]bool, len(ids))
		for _, id := range ids {
			standing[id] = true
		}

		for _, id := range held {
			if id > pass.after && (!full || id <= upTo) && !standing[id] {
				s.drop(id)
			}
		}

		pass.cuts = 0
		if !full || upTo >= pass.last {
			return reconcileDone
		}
		pass.after = upTo
	}

	return reconcileGoesOn
}

// look reads the sessions ended after the cursor (since, after), a page at a
// time, ending each one's grant, and answers where the next look starts: on from
// the last row while pages come back full, else the overlap behind now.
func (s *Server) look(ctx context.Context, since time.Time, after string, now time.Time) (time.Time, string) {
	for range watchPages {
		ended, err := s.opts.Store.EndedSince(ctx, since, after, watchBatch)
		if err != nil {
			s.opts.Log.Warn("the sessions ended since the last look could not be read", "error", err)

			return since, after
		}

		for _, e := range ended {
			s.drop(e.ID)
			since, after = e.EndedAt, e.ID
		}

		if len(ended) < watchBatch {
			return now.Add(-watchOverlap), ""
		}
	}

	return since, after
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

		if s.tokensOn() {
			if n, err := s.opts.Tokens.Store.Forget(ctx, s.opts.Now().Add(-sessionsKept)); err != nil {
				s.opts.Log.Warn("old tokens could not be forgotten", "error", err)
			} else if n > 0 {
				s.opts.Log.Info("forgot old tokens", "count", n)
			}
		}
	}
}

// passOf is what a token reconciliation reads next: what the pass left unread, then
// whatever in flight the pass has not taken up, which it now has. A pass with
// nothing left, or told to begin again (it was cut short too often), begins again
// with everything in flight.
func passOf(left []string, pass map[string]bool, again bool, inflight []string) ([]string, map[string]bool) {
	// BEGUN AGAIN, what it left unread still goes first: only what it read is taken
	// up once more, after.
	if left == nil || again {
		live := make(map[string]bool, len(inflight))
		for _, id := range inflight {
			live[id] = true
		}
		pass = map[string]bool{}
		var still []string
		for _, id := range left {
			if live[id] {
				pass[id] = true
				still = append(still, id)
			}
		}
		left = still
	}

	ids := left
	for _, id := range inflight {
		if !pass[id] {
			pass[id] = true
			ids = append(ids, id)
		}
	}

	return ids, pass
}

// tokenPass is a token reconciliation across the watch's ticks: what its budget
// left unread, read first on the next tick; every row it took up, read or not, so
// it goes on with only what came into flight since; and how many times in a row it
// was cut short, at maxCuts beginning again with everything in flight, so rows that
// keep running long never keep a row it read once from being read again.
type tokenPass struct {
	left []string
	read map[string]bool
	cuts int
}

// underway says a pass was cut short and goes on.
func (p *tokenPass) underway() bool { return p.left != nil }

// next is what the pass reads on this tick.
func (p *tokenPass) next(inflight []string) []string {
	again := p.cuts >= maxCuts
	if again {
		p.cuts = 0
	}

	var ids []string
	ids, p.read = passOf(p.left, p.read, again, inflight)

	return ids
}

// after takes what this tick left unread, and says the pass ended.
func (p *tokenPass) after(left []string) bool {
	if left == nil {
		*p = tokenPass{}

		return true
	}
	p.left = left
	p.cuts++

	return false
}
