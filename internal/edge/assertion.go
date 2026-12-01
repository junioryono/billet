package edge

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// An identity-aware proxy in front of the edge (Cloudflare Access is the one
// measured, ADR-036) signs people in itself and puts a token its issuer signed
// on every request it lets through. The token is never a credential on its own:
// it is read at its issuer's sign-in route, which mints an ordinary session with
// its cookie and CSRF token, and on each later request of a session that route
// made, where it can only refuse.

// errProxyTokenOver is the cause a context carries when the proxy's token its
// request came through expired.
var errProxyTokenOver = errors.New("edge: the proxy's token this request came through has expired")

// proxyOver says the proxy's token a request came through has expired by now,
// by ctx's cause or the clock: what ended a read was the token, not its answer.
func proxyOver(ctx context.Context, until, now time.Time) bool {
	return errors.Is(context.Cause(ctx), errProxyTokenOver) || (!until.IsZero() && !until.After(now))
}

var (
	refuseThroughProxy = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"this session was signed in through the proxy in front of this control plane, and this request did not " +
			"come through it with one token; reach the control plane through the proxy", false}
	refuseProxyToken = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the proxy's token on this request is not one its issuer vouches for; sign in through the proxy again",
		false}
	refuseAnotherPerson = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the proxy says this request is somebody other than the session's person; sign in again", true}
)

// assertionOf is the proxy's token on r for issuer.
//
// NEVER THE COOKIE FOR AN ISSUER WHOSE PEOPLE LINK GITHUB: the header is the
// proxy's to set, while a cookie is whatever the browser holds, one a sibling host
// planted included. A planted cookie naming the planter, on a request that did not
// come through the proxy, would sign the browser's person in as the planter, and
// a GitHub account they then linked would be the planter's to act as.
func assertionOf(r *http.Request, issuer Issuer) (string, webauth.AssertionFound) {
	cookie := issuer.Assertion.Cookie
	if issuer.LinkGitHub {
		cookie = ""
	}

	return webauth.Assertion(r, issuer.Assertion.Header, cookie)
}

// assertionSignIn signs a person in from the assertion the proxy put on the
// request: verified by the issuer's keys, for its audience, and scoped to its
// grant, in a session that ends no later than the token.
func (s *Server) assertionSignIn(w http.ResponseWriter, r *http.Request, issuer Issuer) {
	raw, found := assertionOf(r, issuer)
	switch found {
	case webauth.AssertionNone:
		api.WriteError(w, http.StatusUnauthorized, api.CodeUnauthenticated,
			"this issuer signs people in through the proxy in front of this control plane, and this request did "+
				"not come through it; reach the control plane through the proxy")

		return
	case webauth.AssertionUnreadable:
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"the request carries the proxy's token more than once, or empty; nothing was asked of anyone")

		return
	case webauth.AssertionOne:
	}

	ctx, cancel := context.WithTimeout(r.Context(), signInBudget)
	defer cancel()

	claims, err := issuer.Verifier.Verify(ctx, raw, s.opts.Now())
	switch {
	case errors.Is(err, oidc.ErrUnavailable):
		s.opts.Log.Warn("an issuer could not be asked about a proxy's token", "issuer", issuer.Route, "error", err)
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the issuer could not be reached just now; try again")

		return
	case err != nil:
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"the proxy's token is not one this issuer vouches for")

		return
	}

	scope := issuer.Grant.Within(s.opts.Served)
	if scope.Empty() {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"the issuer's grant covers nothing this deployment serves")

		return
	}

	// NO LONGER THAN THE TOKEN, read after the issuer was asked: the proxy's
	// token is its own session's (24 hours for the Access application measured),
	// so a session made from it ends when the proxy's does, if not before.
	now := s.opts.Now()
	expires := now.Add(s.opts.Lifetime)
	if claims.Expiry.Before(expires) {
		expires = claims.Expiry
	}
	if !expires.After(now) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the proxy's token has already expired")

		return
	}

	back := returnPath(r.URL.Query().Get("return"))

	// A BROWSER ALREADY SIGNED IN AS THIS PERSON THROUGH THIS PROXY is sent on, and
	// nothing is written: a sign-in from a proxy's token costs a request, and one
	// retried, or a page that sends people here, must not fill the ledger. A row
	// that cannot be read is could-not-tell: writing a session then would replace
	// one the browser may still hold, and spend one of the person's. ONLY WITH ITS
	// CSRF COOKIE: a browser that lost that one (a script may remove it) could read
	// and never act, sign-out included, so it is given a new session rather than
	// sent back to one.
	if token, ok := s.cookies.SessionToken(r); ok {
		csrf, _ := s.cookies.CSRFToken(r) // none is the empty secret, whose hash no row holds
		row, err := s.opts.Store.Read(ctx, token.Hash())
		if err != nil && !errors.Is(err, ErrNoSession) {
			s.opts.Log.Warn("a browser's session could not be read at a proxy's sign-in", "error", err)
			api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
				"your session could not be read just now; try again")

			return
		}
		// JUDGED BY A CLOCK READ AFTER THE ROW, which a slow read may have outlived:
		// the incoming token as well as the stored session.
		after := s.opts.Now()
		if !claims.Expiry.After(after) {
			api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the proxy's token has already expired")

			return
		}
		if err == nil && row.standsAt(after) && !s.isBarred(row.ID, after) && row.Kind == webauth.KindOIDC &&
			row.ByAssertion &&
			row.Issuer == issuer.Verifier.Name() && row.Subject == claims.Subject &&
			webauth.SameHash(csrf.Hash(), row.CSRFHash) {
			http.Redirect(w, r, s.opts.Origin+back, http.StatusSeeOther) //nolint:gosec // G710: the target is this origin, the path one returnPath admitted, never another host

			return
		}
	}

	// THE NEW SESSION'S EXPIRY FROM A CLOCK READ NOW, after whatever the reuse
	// read took, so it never ends before it begins.
	now = s.opts.Now()
	expires = now.Add(s.opts.Lifetime)
	if claims.Expiry.Before(expires) {
		expires = claims.Expiry
	}
	if !expires.After(now) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the proxy's token has already expired")

		return
	}

	p := webauth.Principal{Kind: webauth.KindOIDC, Issuer: issuer.Verifier.Name(), Subject: claims.Subject,
		DisplayName: claims.Name}

	s.startSession(w, r, p, scope, expires, github.UserToken{}, back, now,
		making{carryLink: issuer.LinkGitHub, byAssertion: true})
}

// holdsAssertion refuses a request of a session an issuer with an assertion
// made unless the request carries one token the issuer verifies, for the
// session's subject, and not yet expired. Nothing here ends the session or its
// grant: one request's token says nothing of the person, and another request may
// come through the proxy as it should.
//
// A SESSION AN ASSERTION MADE IS HELD BY WHAT ITS ROW SAYS, not only by the
// configuration: once its issuer names no assertion, or is gone, it is asked to
// sign in again, never released from the proxy it was signed in behind.
func (s *Server) holdsAssertion(r *http.Request, row *Session) (time.Time, *refusal) {
	if row.Kind != webauth.KindOIDC {
		return time.Time{}, nil
	}

	issuer, ok := s.issuerNamed(row.Issuer)
	switch {
	case !ok:
		return time.Time{}, refuseSignInAgain
	case issuer.Assertion == nil && row.ByAssertion:
		return time.Time{}, refuseSignInAgain
	case issuer.Assertion == nil:
		return time.Time{}, nil
	}

	raw, found := assertionOf(r, issuer)
	if found != webauth.AssertionOne {
		return time.Time{}, refuseThroughProxy
	}

	claims, err := issuer.Verifier.Verify(r.Context(), raw, s.opts.Now())
	switch {
	case errors.Is(err, oidc.ErrUnavailable):
		s.opts.Log.Warn("an issuer could not be asked about a session's proxy token", "issuer", issuer.Route,
			"error", err)

		return time.Time{}, refuseUnavailable
	case err != nil:
		return time.Time{}, refuseProxyToken
	case !claims.Expiry.After(s.opts.Now()):
		// PAST ITS EXPIRY, whatever leeway the verifier gives a clock, read after the
		// issuer was asked, as a sign-in reads it; and judged BEFORE ITS SUBJECT, so
		// a token no longer good says nothing of whose the cookie is.
		return time.Time{}, refuseProxyToken
	case claims.Subject != row.Subject:
		// THE COOKIE IS SOMEBODY ELSE'S, as far as the proxy can tell: a browser the
		// proxy now says is another person holds this session, which is cleared.
		return time.Time{}, refuseAnotherPerson
	}

	return claims.Expiry, nil
}
