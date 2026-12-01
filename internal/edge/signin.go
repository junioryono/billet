package edge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// signInLife is how long a sign-in begun may take to come back, and
// signInBudget bounds a callback's reads of GitHub or an issuer.
const (
	signInLife   = 10 * time.Minute
	signInBudget = 30 * time.Second
)

// signInState is what a sign-in carries from its start to its callback, in a
// cookie this process sealed: the state the callback must echo, the PKCE
// verifier, the OIDC nonce, where to go afterwards and which flow it is.
type signInState struct {
	Flow     string `json:"flow"`
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	Nonce    string `json:"nonce,omitempty"`
	Return   string `json:"return"`
	Expires  int64  `json:"expires"`
}

// seal is a sign-in state as its cookie holds it: the state and its HMAC under
// this process's key.
func (s *Server) seal(st signInState) (string, error) {
	payload, err := json.Marshal(st)
	if err != nil {
		return "", err
	}

	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write(payload)

	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// unseal is the sign-in state a request's cookie holds, false for none, one
// this process did not seal, or one past its life.
func (s *Server) unseal(r *http.Request, flow string) (signInState, bool) {
	raw, ok := s.cookies.SignInState(r)
	if !ok {
		return signInState{}, false
	}

	body, sum, ok := strings.Cut(raw, ".")
	if !ok {
		return signInState{}, false
	}

	payload, err1 := base64.RawURLEncoding.DecodeString(body)
	got, err2 := base64.RawURLEncoding.DecodeString(sum)
	if err1 != nil || err2 != nil {
		return signInState{}, false
	}

	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), got) {
		return signInState{}, false
	}

	var st signInState
	if json.Unmarshal(payload, &st) != nil || st.Flow != flow || s.opts.Now().Unix() > st.Expires {
		return signInState{}, false
	}

	return st, true
}

// returnPath is where a sign-in sends its person afterwards: a path on this
// origin and nothing else, so the start of sign-in cannot be used to send
// anyone elsewhere.
func returnPath(v string) string {
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.ContainsAny(v, "\\\r\n\t") {
		return "/"
	}

	return v
}

// begin starts a sign-in: a fresh state, verifier and nonce, sealed into the
// sign-in cookie. It answers them for the redirect.
func (s *Server) begin(w http.ResponseWriter, r *http.Request, flow string) (signInState, bool) {
	state, err1 := webauth.NewSecret()
	verifier, err2 := webauth.NewSecret()
	nonce, err3 := webauth.NewSecret()
	if err1 != nil || err2 != nil || err3 != nil {
		api.WriteError(w, http.StatusInternalServerError, api.CodeUnavailable, "a sign-in could not be begun")

		return signInState{}, false
	}

	st := signInState{Flow: flow, State: state.Reveal(), Verifier: verifier.Reveal(), Nonce: nonce.Reveal(),
		Return: returnPath(r.URL.Query().Get("return")), Expires: s.opts.Now().Add(signInLife).Unix()}

	sealed, err := s.seal(st)
	if err != nil {
		api.WriteError(w, http.StatusInternalServerError, api.CodeUnavailable, "a sign-in could not be begun")

		return signInState{}, false
	}

	http.SetCookie(w, s.cookies.SignIn(sealed, signInLife))

	return st, true
}

// returned is the sign-in a callback finishes, checked before anything is asked
// of anyone: the sealed state this process issued, echoed by the provider, and a
// code. The sign-in cookie is cleared whatever the outcome.
func (s *Server) returned(w http.ResponseWriter, r *http.Request, flow string) (signInState, string, bool) {
	http.SetCookie(w, s.cookies.ClearSignIn())

	st, ok := s.unseal(r, flow)
	// A QUERY THAT DOES NOT PARSE is read as none: nothing is decided from the part
	// of it that did.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		q = url.Values{}
	}

	switch {
	case !ok:
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this sign-in was not begun here, or took too long; begin it again")
	case len(q["state"]) != 1 || !webauth.SameHash(webauth.HashOf(q.Get("state")), webauth.HashOf(st.State)):
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest, "the sign-in's state does not match; begin it again")
	case len(q["error"]) > 1 || (q.Has("error") && q.Has("code")):
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the sign-in could not be finished just now; try again")
	case q.Get("error") == "access_denied":
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the sign-in was declined")
	case q.Get("error") != "":
		// ANY OTHER ERROR IS THE PROVIDER'S, not the person's answer: could-not-tell,
		// and nothing it wrote is quoted.
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the sign-in could not be finished just now; try again")
	case len(q["code"]) != 1 || q.Get("code") == "":
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest, "the sign-in came back with no code")
	default:
		return st, q.Get("code"), true
	}

	return signInState{}, "", false
}

// githubStart sends a browser to GitHub to sign in with the sign-in App.
func (s *Server) githubStart(w http.ResponseWriter, r *http.Request) {
	if s.opts.GitHub == nil {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "GitHub sign-in is not configured here")

		return
	}

	st, ok := s.begin(w, r, "github")
	if !ok {
		return
	}

	target := s.opts.GitHub.AuthorizeURL(s.opts.Origin+"/auth/github/callback", st.State,
		webauth.Challenge(webauth.Secret(st.Verifier)))
	http.Redirect(w, r, target, http.StatusFound)
}

// githubCallback finishes a GitHub sign-in: the code exchanged, the person read,
// and what they may see read in full, all before the session is written; a
// person who sees nothing the deployment serves is refused, and nothing is
// written for them.
func (s *Server) githubCallback(w http.ResponseWriter, r *http.Request) {
	gh := s.opts.GitHub
	if gh == nil {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "GitHub sign-in is not configured here")

		return
	}

	st, code, ok := s.returned(w, r, "github")
	if !ok {
		return
	}

	// BOUNDED, as a recheck is: the server's own timeouts do not end a handler's
	// reads, and a GitHub that never answers must not hold the request open.
	ctx, cancel := context.WithTimeout(r.Context(), signInBudget)
	defer cancel()

	now := s.opts.Now()

	token, err := gh.Exchange(ctx, code, s.opts.Origin+"/auth/github/callback", st.Verifier, now)
	if err != nil {
		s.refuseSignIn(w, "the GitHub sign-in could not be finished", err, github.ErrSignInRefused)

		return
	}

	user, err := gh.User(ctx, token)
	if err != nil {
		s.refuseSignIn(w, "who signed in could not be read from GitHub", err, github.ErrSignInAgain)

		return
	}

	repos, err := gh.VisibleRepositories(ctx, token)
	if err != nil {
		// GITHUB REFUSING THE PERSON, once it has named them, is what a recheck ends
		// their grants on; could-not-tell, or too many repositories, is not.
		if errors.Is(err, github.ErrSignInAgain) {
			id := strconv.FormatInt(user.ID, 10)
			s.endTokensOf(ctx, id, s.fenceTokensOf(id), "github: the person's token was refused")
		}
		s.refuseSignIn(w, "what you may see could not be read from GitHub", err, github.ErrSignInAgain,
			github.ErrTooManyRepositories)

		return
	}

	scope := webauth.NewScope(nil, repos).Within(s.opts.Served)
	if scope.Empty() {
		// WHAT A RECHECK WOULD HAVE FOUND, found at a sign-in: a person whose grants
		// are all they hold has no session to be asked again.
		id := strconv.FormatInt(user.ID, 10)
		s.endTokensOf(ctx, id, s.fenceTokensOf(id), "github: the person sees no served repository")
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub says you can see none of the repositories this deployment serves")

		return
	}

	// THE LOGIN LOWER-CASED: GitHub compares logins without case, and an operator
	// revoking `--subject Octocat` or `octocat` means one person.
	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: strings.ToLower(user.Login),
		SubjectID: strconv.FormatInt(user.ID, 10), DisplayName: user.Name}

	// PROVED AS OF BEFORE GITHUB WAS ASKED: an end another session learnt of while
	// this one was being read must not be outrun by a later stamp.
	s.startSession(w, r, p, scope, now.Add(s.opts.Lifetime), token, st.Return, now)
}

// oidcStart sends a browser to a configured issuer to sign in.
func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	issuer, ok := s.issuerRoute(r.PathValue("name"))
	if !ok || !issuer.Verifier.CanSignIn() {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no issuer signs people in by that name here")

		return
	}

	st, ok := s.begin(w, r, "oidc:"+issuer.Route)
	if !ok {
		return
	}

	target, err := issuer.Verifier.AuthorizeURL(r.Context(), s.oidcCallbackURL(issuer), st.State, st.Nonce,
		webauth.Challenge(webauth.Secret(st.Verifier)), s.opts.Now())
	if err != nil {
		http.SetCookie(w, s.cookies.ClearSignIn())
		s.opts.Log.Warn("an issuer could not be asked to sign somebody in", "issuer", issuer.Route, "error", err)
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the issuer could not be reached just now; try again")

		return
	}

	http.Redirect(w, r, target, http.StatusFound)
}

// oidcCallback finishes a sign-in through an issuer: the code exchanged for an
// ID token the issuer signed, with this sign-in's nonce, and a session that ends
// no later than that token.
func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	issuer, ok := s.issuerRoute(r.PathValue("name"))
	if !ok || !issuer.Verifier.CanSignIn() {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no issuer signs people in by that name here")

		return
	}

	st, code, ok := s.returned(w, r, "oidc:"+issuer.Route)
	if !ok {
		return
	}

	now := s.opts.Now()

	ctx, cancel := context.WithTimeout(r.Context(), signInBudget)
	defer cancel()

	claims, err := issuer.Verifier.Exchange(ctx, code, s.oidcCallbackURL(issuer), st.Verifier, st.Nonce, now)
	switch {
	case errors.Is(err, oidc.ErrUnavailable):
		s.opts.Log.Warn("an issuer could not be asked to finish a sign-in", "issuer", issuer.Route, "error", err)
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the issuer could not be reached just now; try again")

		return
	case err != nil:
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the issuer did not vouch for this sign-in")

		return
	}

	scope := issuer.Grant.Within(s.opts.Served)
	if scope.Empty() {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"the issuer's grant covers nothing this deployment serves")

		return
	}

	expires := now.Add(s.opts.Lifetime)
	if claims.Expiry.Before(expires) {
		expires = claims.Expiry
	}
	if !expires.After(now) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, "the issuer's token has already expired")

		return
	}

	p := webauth.Principal{Kind: webauth.KindOIDC, Issuer: issuer.Verifier.Name(), Subject: claims.Subject,
		DisplayName: claims.Name}

	s.startSession(w, r, p, scope, expires, github.UserToken{}, st.Return, now)
}

// oidcCallbackURL is where an issuer sends a browser back to.
func (s *Server) oidcCallbackURL(i Issuer) string {
	return s.opts.Origin + "/auth/oidc/" + i.Route + "/callback"
}

// issuerRoute is the configured issuer whose routes go by name.
func (s *Server) issuerRoute(name string) (Issuer, bool) {
	for _, i := range s.opts.Issuers {
		if i.Route == name {
			return i, true
		}
	}

	return Issuer{}, false
}

// startSession writes a session for a proved sign-in, holds its grant, sets its
// cookies and sends the browser on. A session that cannot be written is refused
// as could-not-tell; nobody is signed in without a row.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, p webauth.Principal, scope webauth.Scope,
	expires time.Time, token github.UserToken, back string, proved time.Time,
) {
	now := s.opts.Now()

	id, err1 := webauth.NewSessionID()
	secret, err2 := webauth.NewSecret()
	csrf, err3 := webauth.NewSecret()
	if err1 != nil || err2 != nil || err3 != nil {
		api.WriteError(w, http.StatusInternalServerError, api.CodeUnavailable, "a session could not be begun")

		return
	}

	if p.Kind == webauth.KindGitHub && s.lostSince(p.SubjectID, proved) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub ended your access while you were signing in; sign in again")

		return
	}
	if err := s.opts.Store.Create(r.Context(), NewSession{ID: id, TokenHash: secret.Hash(), CSRFHash: csrf.Hash(),
		Kind: p.Kind, Issuer: p.Issuer, Subject: p.Subject, SubjectID: p.SubjectID, DisplayName: p.DisplayName,
		CreatedAt: now, ExpiresAt: expires}); err != nil {
		s.opts.Log.Warn("a session could not be written", "error", err)
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the session could not be kept just now; sign in again")

		return
	}

	p.SessionID = id
	s.hold(id, &live{grant: webauth.NewGrant(s.base, p, scope, expires), token: token, checkedAt: proved}) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it

	// PROVED BEFORE GITHUB ENDED THE PERSON'S ACCESS, which another session learnt
	// while this one was being read: asked once held, so a fence set at any time
	// before now is seen, the session is ended, and no cookie is sent.
	if p.Kind == webauth.KindGitHub && s.lostSince(p.SubjectID, proved) {
		s.revoke(r.Context(), &Session{ID: id}, "github: the person's access ended as they signed in")
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub ended your access while you were signing in; sign in again")

		return
	}

	http.SetCookie(w, s.cookies.Session(secret, now, expires))
	http.SetCookie(w, s.cookies.CSRF(csrf, now, expires))
	s.opts.Log.Info("signed in", "kind", p.Kind, "subject", p.Subject, "session", id)

	http.Redirect(w, r, s.opts.Origin+back, http.StatusSeeOther)
}

// refuseSignIn answers a sign-in that failed at a read: a refusal the provider
// made (one of refused) is the person's, 403; anything else is could-not-tell,
// 503. Nothing the provider wrote is repeated to the browser.
func (s *Server) refuseSignIn(w http.ResponseWriter, what string, err error, refused ...error) {
	for _, r := range refused {
		if errors.Is(err, r) {
			api.WriteError(w, http.StatusForbidden, api.CodeForbidden, what)

			return
		}
	}

	s.opts.Log.Warn("a sign-in failed at a read GitHub did not answer", "error", err)
	api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable, what+"; try again")
}

// signOut ends the session a request presents. It is a mutation, so it needs
// the public Origin and the session's CSRF token; a request with no standing
// session has nothing to end, and has its cookies cleared.
func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	// THIS ORIGIN BEFORE ANYTHING IS CHANGED, with a session or without one: a
	// sign-out another site's page posts, its Lax cookie left behind, must not get
	// a browser's cookies cleared either.
	switch {
	case len(r.Header.Values("Authorization")) > 0:
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"signing out ends a browser's session; a bearer token has none to end")

		return
	case !webauth.OriginIs(r, s.opts.Origin):
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

		return
	}

	token, ok := s.cookies.SessionToken(r)
	switch {
	case !ok && s.cookies.SessionPresented(r):
		// TWO SESSION COOKIES, OR ONE UNREADABLE, END NOTHING: clearing them and
		// answering 204 would tell the browser a session ended that still stands.
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"the request carries more than one session cookie, or one that is not a session; nothing was signed out")

		return
	case !ok:
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		w.WriteHeader(http.StatusNoContent)

		return
	}

	row, err := s.opts.Store.Read(r.Context(), token.Hash())
	switch {
	case errors.Is(err, ErrNoSession):
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		w.WriteHeader(http.StatusNoContent)

		return
	case err != nil:
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable, "the session could not be read; try again")

		return
	}

	if err := webauth.CheckMutation(r, s.opts.Origin, row.CSRFHash); err != nil {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if _, err := s.opts.Store.End(ctx, row.ID, EndSignedOut, row.Subject); err != nil {
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable, "the session could not be ended; try again")

		return
	}
	s.drop(row.ID)

	http.SetCookie(w, s.cookies.ClearSession())
	http.SetCookie(w, s.cookies.ClearCSRF())
	w.WriteHeader(http.StatusNoContent)
}
