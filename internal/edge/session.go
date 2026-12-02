package edge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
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
	mu    sync.Mutex
	grant *webauth.Grant
	// version is the link version of the row the grant was built from.
	version   int64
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
		if a.release != nil {
			defer a.release()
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

		// NO LONGER THAN THE PROXY'S TOKEN IT CAME THROUGH: a later token can expire
		// sooner than the one that made the session, and the request it admitted ends
		// with it, while the session and other requests go on.
		if !a.until.IsZero() {
			var cancelUntil context.CancelFunc
			ctx, cancelUntil = context.WithDeadlineCause(ctx, a.until, errProxyTokenOver)
			defer cancelUntil()

			// A TOKEN THAT LAPSED SINCE IT WAS VERIFIED admits nothing: the handler is
			// never started on a context already over, which one that answers without
			// reading it would not notice. Told by the token's own deadline and the
			// clock, never by the request's: the cookies stay, and the next request
			// through the proxy carries a token that holds.
			if errors.Is(context.Cause(ctx), errProxyTokenOver) || !a.until.After(s.opts.Now()) {
				refuseProxyToken.write(w, s.cookies)

				return
			}
		}
		// A REQUEST ITS CLIENT ALREADY GAVE UP is not dispatched.
		if r.Context().Err() != nil {
			return
		}

		// NO HANDLER RUNS UNDER A GRANT ALREADY OVER. A bearer token's is over when
		// the token expired; a session's, asked about twice, is over only when it
		// ended again in between, which says nothing of whether the session stands,
		// so its cookies are left alone and the request may be made again.
		if !a.grant.Holds() {
			over := refuseUnavailable
			if a.perRequest {
				over = refuseExpired
			}
			s.challenge(w, authentication{refused: over, bearer: a.bearer, applicationKey: a.applicationKey}, resource)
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
	// until, when set, is when the proxy's token this request came through
	// expires: the request ends then, though its session goes on.
	until time.Time
	// bearer says a bearer token was presented, which a refusal's challenge
	// names as invalid.
	bearer bool
	// release gives back the hold a bearer token's grant was given under its
	// token or key, which the watch ends on a revocation; nil for none.
	release func()
	// applicationKey says the bearer token was an application's key, which no
	// OAuth challenge is answered to: an application does not ask a person.
	applicationKey bool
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
		g, release, refused := s.bearer(r.Context(), bearer, resource)

		return authentication{grant: g, perRequest: true, refused: refused, bearer: true, release: release,
			applicationKey: isApplicationKey(bearer)}
	case hasSession:
		g, csrf, until, refused := s.session(r, token)

		return authentication{grant: g, csrfHash: csrf, refused: refused, until: until}
	}

	return authentication{refused: refuseNoCredential}
}

// challenge names, on a refusal that asks for authentication, where a client
// learns how to get a token for this resource (RFC 9728 5.1), when the edge
// mints them.
func (s *Server) challenge(w http.ResponseWriter, a authentication, resource string) {
	if !s.tokensOn() || a.refused == nil || a.refused.status != http.StatusUnauthorized || a.applicationKey {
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

// isApplicationKey says a request's one bearer token is an application's key.
func isApplicationKey(header []string) bool {
	raw, ok := bearerToken(header)

	return ok && strings.HasPrefix(raw, webauth.ApplicationKeyPrefix)
}

// bearerToken is the token of a request's one Authorization field under the
// Bearer scheme, read as RFC 9110 and RFC 6750 write it: the scheme in any case,
// then one or more spaces. False for none, several fields, another scheme or no
// token.
func bearerToken(header []string) (string, bool) {
	if len(header) != 1 {
		return "", false
	}

	scheme, rest, ok := strings.Cut(header[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}

	raw := strings.TrimLeft(rest, " ")

	return raw, raw != ""
}

// bearer is a bearer token's grant, and how the hold it was given under its
// token or key is given back (nil for none). A token naming an issuer this edge
// does not trust is refused before anything is asked of anyone.
func (s *Server) bearer(ctx context.Context, header []string, resource string,
) (*webauth.Grant, func(), *refusal) {
	raw, ok := bearerToken(header)
	if !ok {
		return nil, nil, refuseBearer
	}

	// A TOKEN THIS CONTROL PLANE MINTED is read from the ledger by its hash, never
	// parsed as an issuer's; and MCP takes nothing else.
	if strings.HasPrefix(raw, webauth.AccessTokenPrefix) {
		return s.tokenBearer(ctx, raw, s.resource(resource))
	}
	// AN APPLICATION'S KEY is read by its hash too, and is the API's alone.
	if strings.HasPrefix(raw, webauth.ApplicationKeyPrefix) {
		if resource != resourceAPI {
			return nil, nil, refuseApplicationKeyAtMCP
		}

		return s.applicationBearer(ctx, raw)
	}
	if resource == resourceMCP {
		return nil, nil, refuseNotBilletToken
	}

	g, refused := s.issuerBearer(ctx, raw)

	return g, nil, refused
}

// issuerBearer is an issuer's bearer token's grant.
func (s *Server) issuerBearer(ctx context.Context, raw string) (*webauth.Grant, *refusal) {
	iss, ok := oidc.IssuerOf(raw)
	if !ok {
		return nil, refuseBearer
	}

	// A PROXY'S TOKEN IS A BROWSER'S, AND NEVER A BEARER TOKEN: it rides every
	// request the proxy lets through, where an origin, a log or a hop can see it,
	// and a session made from it is held to it and revocable, which a bearer token
	// is neither. The rule is the configuration's client_id-is-not-audience one.
	issuer, ok := s.issuerNamed(iss)
	if !ok || issuer.Assertion != nil {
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

// sessionReads bounds how many times one request reads its session's row: a
// grant that ended while the request was being authenticated, or a link that
// moved on after the row was read, is read again, and a session that keeps
// changing under its request is answered could-not-tell.
const sessionReads = 3

// session is a session token's grant: the row read at every request, so a
// session ended anywhere is refused on its next request, and the grant this
// process holds for it, read again from GitHub once it is older than the
// recheck. A session an issuer with an assertion made is held to a matching
// assertion on the request, whose expiry it also answers, zero for none.
func (s *Server) session(r *http.Request, token webauth.Secret) (*webauth.Grant, string, time.Time, *refusal) {
	return s.sessionRead(r.Context(), r, token.Hash())
}

// sessionByHash is session for the hash of a session's token: what a preview
// session holds of its parent's, never the token itself. It holds no session to a
// proxy's assertion, having no request to the control plane's origin to read one
// from; a preview is never a session's that is held to one (mayPreview), so none it
// reads needs one.
func (s *Server) sessionByHash(ctx context.Context, tokenHash string) (*webauth.Grant, string, *refusal) {
	g, csrf, _, refused := s.sessionRead(ctx, nil, tokenHash)

	return g, csrf, refused
}

// sessionRead reads a session by its token's hash until a reading holds, at most
// sessionReads times; r, when given, is the request it is held to an assertion
// on.
func (s *Server) sessionRead(ctx context.Context, r *http.Request, tokenHash string,
) (*webauth.Grant, string, time.Time, *refusal) {
	for range sessionReads {
		g, csrf, until, refused, again := s.sessionOnce(ctx, r, tokenHash)
		if !again {
			return g, csrf, until, refused
		}
	}

	return nil, "", time.Time{}, refuseUnavailable
}

// sessionOnce is one reading of a session for a request; again says the reading
// went stale before it was done and the row is to be read again.
func (s *Server) sessionOnce(ctx context.Context, r *http.Request, tokenHash string,
) (*webauth.Grant, string, time.Time, *refusal, bool) {
	// THE GENERATION BEFORE THE ROW IS READ: a link, an unlink or an end this
	// process sees through after this read moves it, and liveFor then builds
	// nothing from the older row.
	gen := s.generation()

	row, err := s.opts.Store.Read(ctx, tokenHash)
	switch {
	case errors.Is(err, ErrNoSession):
		return nil, "", time.Time{}, refuseNoSession, false
	case err != nil:
		s.opts.Log.Warn("a session could not be read", "error", err)

		return nil, "", time.Time{}, refuseUnavailable, false
	}

	now := s.opts.Now()
	if !row.standsAt(now) {
		s.drop(row.ID)

		return nil, "", time.Time{}, refuseNoSession, false
	}
	if refused := s.heldBack(&row); refused != nil {
		return nil, "", time.Time{}, refused, false
	}

	l, ok, stale := s.liveFor(&row, gen)
	switch {
	case stale:
		return nil, "", time.Time{}, nil, true
	case !ok:
		return nil, "", time.Time{}, refuseSignInAgain, false
	}

	var until time.Time
	if r != nil {
		var refused *refusal
		if until, refused = s.holdsAssertion(r, &row); refused != nil {
			return nil, "", time.Time{}, refused, false
		}
	}

	if row.Kind == webauth.KindGitHub {
		if refused := s.recheck(ctx, &row, l, now); refused != nil {
			return nil, "", time.Time{}, refused, false
		}
	}

	// ADMITTED UNDER THE EDGE'S LOCK, LAST, after the proxy's token was verified,
	// which takes time: an issuer's session is not served once its person was
	// marked unsettled or the session barred meanwhile, nor on a grant this
	// process no longer holds for it (one unknownOutcome took, and ends just after
	// the lock is released).
	if refused, again := s.admitted(&row, l); refused != nil || again {
		return nil, "", time.Time{}, refused, again
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// A GRANT THAT ENDED WHILE THE REQUEST WAS AUTHENTICATED says nothing of the
	// session by itself (a link, or a narrower recheck, replaces it): the row is
	// read again, and only a row that no longer stands refuses the session.
	if !l.grant.Holds() {
		return nil, "", time.Time{}, nil, true
	}

	return l.grant, row.CSRFHash, until, nil, false
}

// heldBack is heldBackLocked under s.mu.
func (s *Server) heldBack(row *Session) *refusal {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.heldBackLocked(row)
}

// heldBackLocked is the one decision both of a request's admissions make, read
// under s.mu at once: THE BAR FIRST, so the session whose link's outcome is
// unknown signs in again while its person's other sessions wait (503).
func (s *Server) heldBackLocked(row *Session) *refusal {
	if until, barred := s.barred[row.ID]; barred && until.After(s.opts.Now()) {
		return refuseSignInAgain
	}
	if row.Kind == webauth.KindOIDC {
		if _, unsettled := s.unsettled[subjectKey(row.Issuer, row.Subject)]; unsettled {
			return refuseUnavailable
		}
	}

	return nil
}

// admitted is a request's last admission for an issuer's session, under s.mu: a
// refusal for a person unsettled or a session barred, and again for a grant no
// longer the one held, which the request reads its row to rebuild.
func (s *Server) admitted(row *Session, l *live) (*refusal, bool) {
	if row.Kind != webauth.KindOIDC {
		return nil, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if refused := s.heldBackLocked(row); refused != nil {
		return refused, false
	}

	return nil, s.live[row.ID] != l
}

// generation is how many invalidations this process has recorded.
func (s *Server) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.gen
}

// invalidation is when this process last ended something for a session's sake,
// or for a person's: a request that read a row of that session, or of that
// person, before it builds no grant from the row.
type invalidation struct {
	gen uint64
	at  time.Time
}

// How long an invalidation is kept, and past how many they are pruned: far past
// any one request's reading of its row, which is all an invalidation is for. A
// request whose reading began before the newest one pruned is treated as
// concerned, which only reads its row again; time, never a count, decides what is
// pruned, so a burst of ends cannot push out what a reading needs.
const (
	invalidationsFor  = time.Minute
	invalidationsKept = 4096
)

// subjectKey names one subject of one issuer among the invalidations.
func subjectKey(issuer, subject string) string {
	return issuer + "\x00" + subject
}

// invalidate records an invalidation of session id or of subject (a subjectKey),
// under s.mu.
//
// ONLY WHAT ENDED SOMETHING IS RECORDED, never a request's own cleanup of a row
// that already ended, and each names what it concerns: the generation is shared,
// and a cookie of an ended session replayed at request rate would otherwise keep
// every other session's grant from being built.
func (s *Server) invalidate(id, subject string) {
	s.gen++
	now := s.opts.Now()
	if s.invalidated == nil {
		s.invalidated = make(map[string]invalidation)
	}
	// PRUNED ONLY ONCE THE MAP HAS DOUBLED since it last was, so a burst of ends
	// younger than the window costs each one its insert, never a walk of the map.
	if len(s.invalidated) >= max(invalidationsKept, s.invalidatedPruneAt) {
		for k, v := range s.invalidated {
			if now.Sub(v.at) > invalidationsFor {
				s.prunedThrough = max(s.prunedThrough, v.gen)
				delete(s.invalidated, k)
			}
		}
		s.invalidatedPruneAt = 2 * len(s.invalidated)
	}

	if id != "" {
		s.invalidated["session\x00"+id] = invalidation{gen: s.gen, at: now}
	}
	if subject != "" {
		s.invalidated["subject\x00"+subject] = invalidation{gen: s.gen, at: now}
	}
}

// invalidatedSince says, under s.mu, whether an invalidation recorded after gen
// concerns the session of row or its subject.
func (s *Server) invalidatedSince(gen uint64, row *Session) bool {
	switch {
	case s.gen == gen:
		return false
	case gen < s.prunedThrough:
		return true
	}

	return s.invalidated["session\x00"+row.ID].gen > gen ||
		s.invalidated["subject\x00"+subjectKey(row.Issuer, row.Subject)].gen > gen
}

// barLocked keeps this process from serving session id again before until, under
// s.mu; pruneRecords forgets the bars that have run out.
func (s *Server) barLocked(id string, until time.Time) {
	if s.barred == nil {
		s.barred = make(map[string]time.Time)
	}
	s.barred[id] = until
}

// admitsLink says, under s.mu, whether a link may still be written for grant g:
// it holds, its session is not barred, and its person is not unsettled. The bar
// and the unsettled mark cover the moment after unknownOutcome marks them and
// before the grants it took are ended, which happens outside the lock.
func (s *Server) admitsLink(g *webauth.Grant) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	p := g.Principal
	until, barred := s.barred[p.SessionID]
	_, unsettled := s.unsettled[subjectKey(p.Issuer, p.Subject)]
	// THE GRANT THIS PROCESS HOLDS FOR THE SESSION NOW, not one a link or an unlink
	// took under this lock and ends just after releasing it.
	l, held := s.live[p.SessionID]

	return g.Holds() && held && l.grant == g && (!barred || !until.After(s.opts.Now())) && !unsettled
}

// pruneRecords forgets, under s.mu, the invalidations and observed ends older than
// their windows, whatever the maps' sizes, and rebuilds a map left far smaller
// than it was, so a burst's storage is given back; the watch runs it now and
// then.
func (s *Server) pruneRecords() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.opts.Now()
	before := len(s.invalidated)
	kept := make(map[string]invalidation)
	for k, v := range s.invalidated {
		if now.Sub(v.at) > invalidationsFor {
			s.prunedThrough = max(s.prunedThrough, v.gen)

			continue
		}
		kept[k] = v
	}
	// REBUILT, never trimmed in place, so a map a burst grew gives its storage back.
	if len(kept) < before {
		s.invalidated = kept
	}
	s.invalidatedPruneAt = 2 * len(s.invalidated)

	for k, t := range s.barred {
		if !t.After(now) {
			delete(s.barred, k)
		}
	}

	seen := make(map[string]time.Time)
	for k, t := range s.seen {
		if now.Sub(t) <= endsSeenFor {
			seen[k] = t
		}
	}
	if len(seen) < len(s.seen) {
		s.seen = seen
	}
	s.seenPruneAt = 2 * len(s.seen)
}

// isUnsettled says whether a link of unknown outcome left a person unsettled.
func (s *Server) isUnsettled(issuer, subject string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.unsettled[subjectKey(issuer, subject)]

	return ok
}

// unknownOutcome answers a write of a person's link (made or removed) whose
// outcome is not known: it may have committed with its answer lost, and a read
// beside the writer could still see the rows before it, then the commit land.
//
// AT ONCE AND UNDER ONE LOCK, BEFORE ANY WRITE IS TRIED: session id is barred for
// as long as its row could stand (until), the person is unsettled with id
// pending, so none of their sessions is served, and every grant of theirs is
// invalidated and ended. Then id's end, a write the ledger orders behind the
// unknown one, is tried now and, until it succeeds, every settleEvery on the
// edge's own life; the person is settled, under the lock that invalidates them
// again, only once every session pending for them is ended, so every row of
// theirs read after says how each write went.
func (s *Server) unknownOutcome(id, issuer, subject string, until time.Time) {
	key := subjectKey(issuer, subject)

	s.mu.Lock()
	s.barLocked(id, until)
	if s.unsettled == nil {
		s.unsettled = make(map[string]map[string]bool)
	}
	pending, running := s.unsettled[key]
	if !running {
		pending = make(map[string]bool)
		s.unsettled[key] = pending
	}
	pending[id] = true
	// THE PERSON, NOT ONLY THE SESSION: a sibling's request that passed the
	// unsettled check just before this lock, its row already read, finds the
	// generation moved for its subject and reads again, meeting the check.
	s.invalidate(id, key)
	ending := s.heldFor(issuer, subject, func(webauth.Principal) bool { return false })
	every := s.settleEvery
	s.mu.Unlock()
	endGrants(ending)

	if running {
		return
	}
	if s.settleOnce(key) && s.settled(key, issuer, subject) {
		return
	}

	go func() {
		t := time.NewTicker(every)
		defer t.Stop()

		for {
			select {
			case <-s.base.Done():
				return
			case <-t.C:
			}

			if s.settleOnce(key) && s.settled(key, issuer, subject) {
				return
			}
		}
	}()
}

// settled clears a person no session of whose is pending, under the lock that
// invalidates them and ends what their grants run, and says whether it did.
func (s *Server) settled(key, issuer, subject string) bool {
	s.mu.Lock()
	if len(s.unsettled[key]) != 0 {
		s.mu.Unlock()

		return false
	}
	s.invalidate("", key)
	ending := s.heldFor(issuer, subject, func(webauth.Principal) bool { return false })
	delete(s.unsettled, key)
	s.mu.Unlock()
	endGrants(ending)

	return true
}

// settleOnce tries to end each session pending for a person once, and says
// whether none is left pending.
func (s *Server) settleOnce(key string) bool {
	s.mu.Lock()
	ids := make([]string, 0, len(s.unsettled[key]))
	for id := range s.unsettled[key] {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	for _, id := range ids {
		ctx, cancel := context.WithTimeout(s.base, 10*time.Second)
		_, err := s.opts.Store.End(ctx, id, EndLinkUnconfirmed, "")
		cancel()
		if err != nil {
			s.opts.Log.Warn("a session whose link could not be confirmed could not be ended", "session", id,
				"error", err)

			continue
		}

		s.mu.Lock()
		delete(s.unsettled[key], id)
		s.mu.Unlock()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.unsettled[key]) == 0
}

// sawEnd records, under s.mu, that this process observed session id's end, and
// says whether it had already; each is kept for endsSeenFor, pruned by time once
// there are many, never forgotten whole, so the watch seeing a large revocation
// again within its overlap records none of it twice.
func (s *Server) sawEnd(id string) bool {
	if _, ok := s.seen[id]; ok {
		return true
	}

	now := s.opts.Now()
	if s.seen == nil {
		s.seen = make(map[string]time.Time)
	}
	if len(s.seen) >= max(endsSeenKept, s.seenPruneAt) {
		for k, t := range s.seen {
			if now.Sub(t) > endsSeenFor {
				delete(s.seen, k)
			}
		}
		s.seenPruneAt = 2 * len(s.seen)
	}
	s.seen[id] = now

	return false
}

// Past how many observed ends they are pruned, and how long each is kept: well
// past the watch's overlap, which sees an end again for 30 s after it.
const (
	endsSeenKept = 4096
	endsSeenFor  = 10 * time.Minute
)

// isBarred says whether session id is barred at now.
func (s *Server) isBarred(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.barred[id]

	return ok && t.After(now)
}

// endGrants ends, outside s.mu, the grants taken from the live map under it.
func endGrants(ending []*live) {
	for _, l := range ending {
		l.mu.Lock()
		l.grant.End()
		l.mu.Unlock()
	}
}

// heldFor takes from the live map, under s.mu, every grant of an issuer's
// subject that keep does not keep, each read under its own lock.
func (s *Server) heldFor(issuer, subject string, keep func(webauth.Principal) bool) []*live {
	var ending []*live
	for id, l := range s.live {
		l.mu.Lock()
		p := l.grant.Principal
		l.mu.Unlock()
		if p.Kind == webauth.KindOIDC && p.Issuer == issuer && p.Subject == subject && !keep(p) {
			ending = append(ending, l)
			delete(s.live, id)
		}
	}

	return ending
}

// relinked ends every grant this process holds for one subject of one issuer
// that does not count as the GitHub account a link just committed, on every
// session of theirs (a link can rename the account on each, or end them), and
// moves the generation, so a request that read a row of theirs before the link
// builds nothing from it. A grant that already counts as the account, one a
// request built from the committed row, goes on.
func (s *Server) relinked(issuer, subject string, now GitHubLink) {
	want := webauth.Principal{LinkedID: strconv.FormatInt(now.ID, 10), LinkedLogin: now.Login}

	s.mu.Lock()
	s.invalidate("", subjectKey(issuer, subject))
	ending := s.heldFor(issuer, subject, func(p webauth.Principal) bool { return sameGitHub(p, want) })
	s.mu.Unlock()

	endGrants(ending)
}

// unlinked ends every grant this process holds for one subject of one issuer,
// whose link was removed and every session with it, and records it, so a request
// that read a row of theirs before builds nothing from it.
func (s *Server) unlinked(issuer, subject string) {
	s.mu.Lock()
	s.invalidate("", subjectKey(issuer, subject))
	ending := s.heldFor(issuer, subject, func(webauth.Principal) bool { return false })
	s.mu.Unlock()

	endGrants(ending)
}

// liveFor is the live entry for a standing session. An issuer's session is
// rebuilt from the issuer's grant, which the configuration holds; a GitHub
// person's cannot be, since only this process held their token. stale says the
// row was read before a link this process saw through, and nothing was built.
//
// AN ISSUER'S SESSION'S GRANT FOLLOWS ITS ROW, under s.mu: a held grant naming
// another GitHub person than a NEWER row and the configuration give (a link made
// or renamed, or linking turned off) is ended, with whatever it authorised, and
// rebuilt from the row. A held grant built from a newer row than this one, by its
// link version, is the one served: a request that read the row before a link
// never ends the grant built after it. A ROW READ BEFORE THE GENERATION MOVED IS
// NOT ONE TO BUILD FROM: once it has moved since gen, taken before the row was
// read, an issuer's grant is neither built nor replaced from it, so a request
// that read the row before a link, an unlink or an end cannot install what the
// row said then; it reads the row again.
func (s *Server) liveFor(row *Session, gen uint64) (*live, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	issuer, known := s.issuerNamed(row.Issuer)
	movedOn := row.Kind == webauth.KindOIDC && s.invalidatedSince(gen, row)

	if l, ok := s.live[row.ID]; ok {
		l.mu.Lock()
		holds := l.grant.Holds()
		older := row.Kind == webauth.KindOIDC && row.LinkVersion < l.version
		same := row.Kind != webauth.KindOIDC || sameGitHub(l.grant.Principal, principalOf(row, issuer.LinkGitHub))
		switch {
		case holds && (older || same):
			l.version = max(l.version, row.LinkVersion)
			l.mu.Unlock()

			return l, true, false
		case holds && movedOn:
			l.mu.Unlock()

			return nil, false, true
		case holds:
			l.grant.End()
		}
		l.mu.Unlock()

		delete(s.live, row.ID)
		if row.Kind == webauth.KindGitHub {
			return nil, false, false
		}
	}

	switch {
	case row.Kind != webauth.KindOIDC || !known:
		return nil, false, false
	case movedOn:
		return nil, false, true
	}

	scope := issuer.Grant.Within(s.opts.Served)
	if scope.Empty() {
		return nil, false, false
	}

	l := &live{grant: webauth.NewGrant(s.base, principalOf(row, issuer.LinkGitHub), scope, row.ExpiresAt),
		version: row.LinkVersion, checkedAt: s.opts.Now()}
	s.live[row.ID] = l

	return l, true, false
}

// sameGitHub says two principals count as the same GitHub person, or both as
// none.
func sameGitHub(a, b webauth.Principal) bool {
	return a.LinkedID == b.LinkedID && a.LinkedLogin == b.LinkedLogin
}

// principalOf is who a session row is for. linking says the row's issuer lets
// its people link GitHub: a link is read only then, so turning linking off ends
// every link's authority at the session's next request.
func principalOf(row *Session, linking bool) webauth.Principal {
	p := webauth.Principal{Kind: row.Kind, Issuer: row.Issuer, Subject: row.Subject, SubjectID: row.SubjectID,
		DisplayName: row.DisplayName, SessionID: row.ID}
	// A LINK IS AN ISSUER'S SUBJECT'S ALONE: a GitHub person's row never carries
	// one, and one that somehow did is not read.
	if linking && row.Kind == webauth.KindOIDC && row.Linked.ID > 0 && row.Linked.Login != "" {
		p.LinkedID, p.LinkedLogin = strconv.FormatInt(row.Linked.ID, 10), row.Linked.Login
	}

	return p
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
		l.grant = webauth.NewGrant(s.base, principalOf(row, false), scope, row.ExpiresAt) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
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
	s.ended(row.ID)
}

// drop ends the grant this process holds for a session that ended and forgets
// it, recording an invalidation when there was a grant to end or this is the
// first time this process sees the end (a request that read the row before it
// then builds nothing from it): a request's cleanup of a row it found ended, and
// the watch seeing again an end it already saw, invalidate nothing more.
func (s *Server) drop(id string) {
	s.mu.Lock()
	l, ok := s.live[id]
	if first := !s.sawEnd(id); ok || first {
		s.invalidate(id, "")
	}
	delete(s.live, id)
	s.mu.Unlock()

	if ok {
		endGrants([]*live{l})
	}
}

// ended is drop for an end this process wrote itself (a sign-out, a revocation,
// a link it could not confirm), recorded whether or not a grant was held, so a
// request that read the session's row before the end builds nothing from it.
func (s *Server) ended(id string) {
	s.mu.Lock()
	s.sawEnd(id)
	s.invalidate(id, "")
	l, ok := s.live[id]
	delete(s.live, id)
	s.mu.Unlock()

	if ok {
		endGrants([]*live{l})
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
	// pruneEvery is how often the watch forgets what is past its window in the
	// records of invalidations and observed ends.
	pruneEvery = time.Minute
	// reconcilePages bounds what one look reads of a reconciliation; a pass with
	// more to read goes on at the next look.
	reconcilePages = 20
	// heldBatch is how many ids in use one read of a reconciliation of tokens or
	// keys takes, at most what the ledger's batched read takes (alloc.EdgeReadBatch).
	heldBatch = 256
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
	pruned := reconciled
	var pass *reconciliation

	// THE TOKENS' OWN CURSOR AND RECONCILIATION, never the sessions': a token's
	// grant is no session, and the sessions' reconciliation ends every held id
	// that is not a standing session.
	tokens := newHeldPhase(reconciled)
	// AN APPLICATION'S KEYS' OWN, beside the tokens' and gated on applications
	// alone, so an edge that mints no tokens still ends what a revoked key runs.
	keys := newHeldPhase(reconciled)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		now := s.opts.Now()

		// THE RECORDS ARE PRUNED WHETHER OR NOT A GRANT IS HELD: an edge left idle
		// after a burst of ends gives back what the burst took.
		if now.Sub(pruned) >= pruneEvery {
			s.pruneRecords()
			s.pruneTouches(now)
			pruned = now
		}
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
			s.tick(tick, s.tokenSource(), &tokens, now)
			endTick()
		}
		if s.applicationsOn() {
			tick, endTick := context.WithTimeout(ctx, watchPhaseBudget)
			s.tick(tick, s.keySource(), &keys, now)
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
	// began is when the pass began, which it is reconciled as of; batch is the
	// size it reads in, halved each time a batch failed, zero for the edge's own.
	began time.Time
	batch int
}

// underway says a pass was cut short and goes on.
func (p *tokenPass) underway() bool { return p.left != nil }

// next is what the pass reads on this tick, at now: a pass that begins, or
// begins again, begins at now.
func (p *tokenPass) next(inflight []string, now time.Time) []string {
	again := p.cuts >= maxCuts
	if again {
		// BEGUN AGAIN AT THE WIDTH IT HAS: a ledger that refused wider reads is not
		// asked for one again until a tick's reads all succeed.
		p.cuts = 0
	}
	if p.left == nil || again {
		p.began = now
	}

	var ids []string
	ids, p.read = passOf(p.left, p.read, again, inflight)

	return ids
}

// batchOr is the size the pass reads in: its own once a batch failed, else full.
func (p *tokenPass) batchOr(full int) int {
	if p.batch > 0 {
		return p.batch
	}

	return full
}

// after takes what this tick left unread and how many ids the batch that failed
// held, zero for none, and says the pass ended. A tick whose batch failed has the
// rest read in batches half that batch's size, down to one id, kept across the
// pass beginning again, so a pair that failed is read one at a time next and a
// ledger that refuses wide reads is narrowed until it answers; a tick whose reads
// all succeeded, cut short only by its budget, has the rest read at full width
// again, so a ledger that recovered is never read one id at a time for the rest
// of the pass.
func (p *tokenPass) after(left []string, failed int) bool {
	if left == nil {
		*p = tokenPass{}

		return true
	}
	p.batch = 0
	if failed > 0 {
		p.batch = max(1, failed/2)
	}
	p.left = left
	p.cuts++

	return false
}
