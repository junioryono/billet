package edge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
)

// A person an issuer signed in may prove their GitHub account once, through the
// sign-in App, and then counts as that GitHub person (ADR-036): the identity
// alone, since what they see stays the issuer's grant. A link is written only
// after GitHub proved the account in a flow begun, as a mutation, from the very
// session it links, and coming back to it.

// flowLink is a link's sign-in flow, sealed into its state.
const flowLink = "link"

// linkFormField is the field a link's or an unlink's form carries its token in.
const linkFormField = "form_token"

// linkAccountField is the removal form's field naming the GitHub id the page
// showed linked, which the removal's form token is bound to and the ledger
// compares with the link it removes.
const linkAccountField = "account"

// removePurpose is what a removal form's token is bound to: the session, and the
// account the page showed it linked.
func removePurpose(session, linkedID string) string {
	return session + "\x00remove\x00" + linkedID
}

// linksOn says the edge can link anybody: GitHub sign-in is configured, which
// proves the account, and some issuer allows it.
func (s *Server) linksOn() bool {
	if s.opts.GitHub == nil {
		return false
	}
	for _, i := range s.opts.Issuers {
		if i.LinkGitHub {
			return true
		}
	}

	return false
}

// linkSession is the session a link request presents, its grant and CSRF hash,
// and when the proxy's token the request came through stops vouching for it
// (zero for none): a browser's session, of a person an issuer that allows
// linking signed in.
func (s *Server) linkSession(r *http.Request) (*webauth.Grant, string, time.Time, *refusal) {
	if len(r.Header.Values("Authorization")) > 0 {
		return nil, "", time.Time{}, &refusal{http.StatusBadRequest, api.CodeBadRequest,
			"a GitHub account is linked from a browser's session, never with a bearer token", false}
	}

	token, ok := s.cookies.SessionToken(r)
	switch {
	case !ok && s.cookies.SessionPresented(r):
		return nil, "", time.Time{}, refuseNoSession
	case !ok:
		return nil, "", time.Time{}, refuseNoCredential
	}

	g, csrf, until, refused := s.session(r, token)
	if refused != nil {
		return nil, "", time.Time{}, refused
	}

	p := g.Principal
	if p.Kind != webauth.KindOIDC {
		return nil, "", time.Time{}, &refusal{http.StatusForbidden, api.CodeForbidden,
			"a GitHub person is already themselves; only a person an issuer signed in links a GitHub account", false}
	}
	if issuer, ok := s.issuerNamed(p.Issuer); !ok || !issuer.LinkGitHub {
		return nil, "", time.Time{}, &refusal{http.StatusForbidden, api.CodeForbidden,
			"the issuer that signed you in does not let its people link a GitHub account here", false}
	}

	return g, csrf, until, nil
}

// linkFormToken is the token a link page's form carries for one session: an HMAC
// under this process's key, so a form only this process showed that session
// posts, and a restart, which forgets the key, asks for the page again.
func (s *Server) linkFormToken(session string) string {
	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write([]byte("billet link form\x00" + session))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// checkLinkMutation is the browser rule a link or an unlink passes: the exact
// public origin, and either the session's CSRF token in its header (the app) or
// the form token this process gave the session's page (a form, which cannot set
// a header).
func (s *Server) checkLinkMutation(r *http.Request, session, csrfHash string) error {
	if len(r.Header.Values(webauth.CSRFHeader)) > 0 {
		return webauth.CheckMutation(r, s.opts.Origin, csrfHash)
	}
	if !webauth.OriginIs(r, s.opts.Origin) {
		return webauth.ErrWrongOrigin
	}

	if err := r.ParseForm(); err != nil {
		return webauth.ErrNoCSRF
	}
	got := r.PostForm[linkFormField]
	if len(got) != 1 || !hmac.Equal([]byte(got[0]), []byte(s.linkFormToken(session))) {
		return webauth.ErrWrongCSRF
	}

	return nil
}

// linkPageHTML is the page a person confirms a link or an unlink on. Every value
// in it is escaped by the template; the edge's policy allows no script or style.
var linkPageHTML = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Link a GitHub account</title></head>
<body>
<h1>Link a GitHub account</h1>
<p>You are signed in to this billet control plane as <strong>{{.Name}}</strong> by <strong>{{.Issuer}}</strong>.</p>
{{if .Linked}}<p>Your GitHub account <strong>{{.Linked}}</strong> is linked. Linking another replaces it, and signs out your other sessions.</p>{{end}}
<p>Linking sends you to GitHub to prove an account is yours. You then count as that GitHub person where this control plane decides by GitHub identity; what you see here stays what {{.Issuer}} grants.</p>
<form method="post" action="/auth/link/github{{.Return}}">
<input type="hidden" name="` + linkFormField + `" value="{{.Token}}">
<button type="submit">Link a GitHub account</button>
</form>
{{if .Linked}}<form method="post" action="/auth/link/github/remove">
<input type="hidden" name="` + linkFormField + `" value="{{.RemoveToken}}">
<input type="hidden" name="` + linkAccountField + `" value="{{.LinkedID}}">
<button type="submit">Remove the link and sign out</button>
</form>{{end}}
</body></html>
`))

// linkPage shows a signed-in issuer's person the form that starts a link.
func (s *Server) linkPage(w http.ResponseWriter, r *http.Request) {
	g, _, _, refused := s.linkSession(r)
	if refused != nil {
		refused.write(w, s.cookies)

		return
	}

	p := g.Principal

	back := ""
	if v := r.URL.Query().Get("return"); v != "" {
		back = "?return=" + url.QueryEscape(returnPath(v))
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := linkPageHTML.Execute(w, map[string]any{"Name": p.DisplayName, "Issuer": p.Issuer,
		"Linked": p.LinkedLogin, "LinkedID": p.LinkedID, "Token": s.linkFormToken(p.SessionID),
		"RemoveToken": s.linkFormToken(removePurpose(p.SessionID, p.LinkedID)),
		"Return":      template.URL(back)}); err != nil {
		s.opts.Log.Warn("the link page could not be written", "error", err)
	}
}

// linkStart begins a link from the session the request presents: a mutation,
// held to the origin and the session's CSRF or form token, whose sealed state
// names the session, so its callback must come back to that session.
func (s *Server) linkStart(w http.ResponseWriter, r *http.Request) {
	// THE ORIGIN BEFORE ANYTHING IS READ OF THE SESSION, as signing out checks it.
	if !webauth.OriginIs(r, s.opts.Origin) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

		return
	}

	g, csrf, until, refused := s.linkSession(r)
	if refused != nil {
		refused.write(w, s.cookies)

		return
	}
	if err := s.checkLinkMutation(r, g.Principal.SessionID, csrf); err != nil {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

		return
	}

	// AGAIN AFTER THE FORM WAS READ, which a slow body can stretch, and under the
	// edge's lock as the callback's write is: no flow is begun for a proxy token
	// that expired, a grant that ended, a session barred or a person unsettled
	// meanwhile. THE TOKEN FIRST: a token that lapsed with the grant it made is the
	// token's expiry, not a grant some other change ended.
	switch {
	case !until.IsZero() && !until.After(s.opts.Now()):
		refuseProxyToken.write(w, s.cookies)

		return
	case !s.admitsLink(g):
		// THE GRANT ENDED, which a link or a rename does to a session that still
		// stands, or the person is unsettled: the request is refused as one to make
		// again, and the cookies stay.
		refuseUnavailable.write(w, s.cookies)

		return
	}

	st, ok := s.begin(w, r, flowLink, g.Principal.SessionID)
	if !ok {
		return
	}

	http.Redirect(w, r, s.opts.GitHub.AuthorizeURL(s.opts.Origin+"/auth/github/callback", st.State,
		webauth.Challenge(webauth.Secret(st.Verifier))), http.StatusSeeOther)
}

// linkCallback finishes a link: back at the session that began it, GitHub's
// code exchanged, the person read and what they see read whole, and only for a
// person who sees a served repository is the link written. The person's GitHub
// token is discarded here: a link holds no credential.
func (s *Server) linkCallback(w http.ResponseWriter, r *http.Request, st signInState, code string) {
	g, _, until, refused := s.linkSession(r)
	switch {
	case refused != nil:
		refused.write(w, s.cookies)

		return
	case st.Session == "" || g.Principal.SessionID != st.Session:
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this link was begun from another session; begin it again")

		return
	}

	gh := s.opts.GitHub
	p := g.Principal

	// NO LONGER THAN THE PROXY'S TOKEN THE CALLBACK CAME THROUGH: GitHub is asked
	// within it, and the ledger refuses the write once it is past. A GitHub read cut
	// short by it is the token's expiry, answered as the token's, never as GitHub
	// being away.
	ctx, cancel := context.WithTimeout(r.Context(), signInBudget)
	defer cancel()
	ctx, cancelGrant := g.Bind(ctx)
	defer cancelGrant()
	if !until.IsZero() {
		var cancelUntil context.CancelFunc
		ctx, cancelUntil = context.WithDeadlineCause(ctx, until, errProxyTokenOver)
		defer cancelUntil()
	}
	refuse := func(what string, err error, refused ...error) {
		if errors.Is(context.Cause(ctx), errProxyTokenOver) || (!until.IsZero() && !until.After(s.opts.Now())) {
			refuseProxyToken.write(w, s.cookies)

			return
		}
		s.refuseSignIn(w, what, err, refused...)
	}

	// PROVED AS OF BEFORE GITHUB WAS ASKED, as a sign-in is: a loss of the account's
	// access another session learnt of meanwhile is not outrun by a later stamp.
	proved := s.opts.Now()
	token, err := gh.Exchange(ctx, code, s.opts.Origin+"/auth/github/callback", st.Verifier, proved)
	if err != nil {
		refuse("GitHub did not prove the account", err, github.ErrSignInRefused)

		return
	}

	user, err := gh.User(ctx, token)
	if err != nil {
		refuse("who signed in could not be read from GitHub", err, github.ErrSignInAgain)

		return
	}

	repos, err := gh.VisibleRepositories(ctx, token)
	if err != nil {
		// GITHUB REFUSING THE ACCOUNT IT HAS NAMED is the loss a sign-in or a recheck
		// acts on, whichever callback learns it; the proxy's token lapsing is not.
		if errors.Is(err, github.ErrSignInAgain) && !proxyOver(ctx, until, s.opts.Now()) {
			s.githubLost(ctx, user.ID, "github: the person's token was refused")
		}
		refuse("what the account may see could not be read from GitHub", err, github.ErrSignInAgain,
			github.ErrTooManyRepositories)

		return
	}
	// THE DEADLINE AGAIN, after a read that succeeded as it passed: the request is
	// answered as the token's, not by what GitHub said.
	if !until.IsZero() && !until.After(s.opts.Now()) {
		refuseProxyToken.write(w, s.cookies)

		return
	}
	if webauth.NewScope(nil, repos).Within(s.opts.Served).Empty() {
		s.githubLost(ctx, user.ID, "github: the person sees no served repository")
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub says that account can see none of the repositories this deployment serves; nothing was linked")

		return
	}

	// THE LOGIN LOWER-CASED, as a GitHub person's subject is.
	linked := GitHubLink{ID: user.ID, Login: strings.ToLower(user.Login)}

	// ADMITTED UNDER THE EDGE'S LOCK: no write for a grant that ended, a session
	// this process barred, or a person it holds unsettled while GitHub was asked.
	// What a write already admitted meets, the ledger orders: an unknown unlink of
	// the same session concurrent with it resolves as the unlink, then the link.
	// NOR FOR AN ACCOUNT WHOSE LOSS OF ACCESS was learnt after this callback began
	// asking GitHub, by any session: a no, said as one. THE ACCOUNT'S GATE IS HELD
	// FROM HERE THROUGH THE WRITE, so a loss is recorded before this check or after
	// the link's commit, never between.
	gate := s.accountGate(strconv.FormatInt(user.ID, 10))
	gate.Lock()
	defer gate.Unlock()
	if s.lostSince(strconv.FormatInt(user.ID, 10), proved) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub ended that account's access while it was being linked; nothing was linked")

		return
	}
	if !s.admitsLink(g) {
		refuseUnavailable.write(w, s.cookies)

		return
	}

	// NOT CANCELLED WITH THE REQUEST: GitHub has proved the account, and the write
	// is decided by the ledger, which refuses it for a session that ended meanwhile.
	write, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelWrite()

	superseded, err := s.opts.Store.Link(write, NewLink{Issuer: p.Issuer, Subject: p.Subject, GitHub: linked,
		SessionID: p.SessionID, NotAfter: until})
	switch {
	case errors.Is(err, ErrLinkedElsewhere):
		api.WriteError(w, http.StatusConflict, api.CodeConflict,
			"that GitHub account is linked to another identity at this issuer; nothing was linked")

		return
	case errors.Is(err, ErrNoSession):
		// THE LEDGER SAYS THE SESSION NO LONGER STANDS: what this process holds of it
		// ends now, not when the watch next looks.
		s.ended(p.SessionID)
		refuseNoSession.write(w, s.cookies)

		return
	case errors.Is(err, ErrLinkTooLate):
		refuseProxyToken.write(w, s.cookies)

		return
	case err != nil:
		s.unconfirmed(w, g, err) //nolint:contextcheck // the end is written and retried on the edge's own life, past the request that found the outcome unknown

		return
	}

	// THE GRANTS OF THE PREVIOUS IDENTITY END, on every session of the person, with
	// whatever they authorised, and nothing is installed in their place: each
	// session's next request rebuilds its grant from its row, which now carries the
	// link, as liveFor rebuilds every issuer's session, and the generation moves,
	// so a request that read a row before the link builds nothing from it.
	s.relinked(p.Issuer, p.Subject, linked)

	s.opts.Log.Info("linked a GitHub account", "session", p.SessionID, "issuer", p.Issuer, "github", linked.Login,
		"superseded", superseded)

	http.Redirect(w, r, s.opts.Origin+st.Return, http.StatusSeeOther)
}

// unconfirmed answers a link whose write's outcome is not known: the person is
// settled as unknownOutcome says, and the browser's cookies go, its session being
// ended, so the person signs in again to a session whose row says which.
func (s *Server) unconfirmed(w http.ResponseWriter, g *webauth.Grant, cause error) {
	p := g.Principal
	s.opts.Log.Warn("a GitHub link could not be confirmed", "session", p.SessionID, "error", cause)
	s.unknownOutcome(p.SessionID, p.Issuer, p.Subject, g.ExpiresAt)

	http.SetCookie(w, s.cookies.ClearSession())
	http.SetCookie(w, s.cookies.ClearCSRF())
	api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
		"the link could not be confirmed just now; sign in again to see whether it was kept")
}

// unlink removes the link of the person the request's session is, which ends
// every session of theirs, this one included.
//
// HELD TO THE PROXY LIKE ANY REQUEST, unlike a sign-out: an unlink changes the
// person's account in the ledger and reaches every session of theirs, so a
// stolen cookie pair used past the proxy, or while the issuer cannot vouch for
// the token, does not do it. A sign-out gives up one session alone.
func (s *Server) unlink(w http.ResponseWriter, r *http.Request) {
	if !webauth.OriginIs(r, s.opts.Origin) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

		return
	}

	g, csrf, until, refused := s.linkSession(r)
	if refused != nil {
		refused.write(w, s.cookies)

		return
	}
	row := g.Principal

	// THE ACCOUNT THE PERSON MEANS TO REMOVE: the one their page showed, which its
	// form names and its token is bound to, or for the app, which sends its CSRF
	// header, the one its session counts as. The ledger removes it only while it is
	// still the link.
	// NAMED BY THE CALLER ON EITHER PATH (the form's field, or with the CSRF
	// header a parameter), read once: the account they saw, never the one the
	// session counts as now, which a relink in another tab may have changed.
	if err := r.ParseForm(); err != nil {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest, "the removal could not be read")

		return
	}
	accounts := r.Form[linkAccountField]
	if len(accounts) != 1 {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"a removal names the one GitHub account it removes, as `account`")

		return
	}
	expect, purpose := accounts[0], row.SessionID
	if len(r.Header.Values(webauth.CSRFHeader)) == 0 {
		purpose = removePurpose(row.SessionID, expect)
	}
	if err := s.checkLinkMutation(r, purpose, csrf); err != nil {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

		return
	}
	expectID, err := strconv.ParseInt(expect, 10, 64)
	if err != nil || expectID <= 0 {
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no GitHub account is linked")

		return
	}

	// AGAIN AFTER THE FORM WAS READ, under the edge's lock as a link's write is,
	// and by the ledger inside its writer: no removal is made for a proxy token
	// that expired, a grant that ended, a session barred or a person unsettled
	// meanwhile.
	switch {
	case !until.IsZero() && !until.After(s.opts.Now()):
		refuseProxyToken.write(w, s.cookies)

		return
	case !s.admitsLink(g):
		// THE GRANT ENDED, or the person is unsettled, while the session stands: the
		// request is refused as one to make again, and the cookies stay.
		refuseUnavailable.write(w, s.cookies)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	removed, _, err := s.opts.Store.Unlink(ctx, row.Issuer, row.Subject, row.SessionID, until, expectID)
	switch {
	case errors.Is(err, ErrLinkChanged):
		api.WriteError(w, http.StatusConflict, api.CodeConflict,
			"the GitHub account linked has changed since this page was shown; reload it to see which is linked now")

		return
	case errors.Is(err, ErrNoSession):
		s.ended(row.SessionID)
		refuseNoSession.write(w, s.cookies)

		return
	case errors.Is(err, ErrLinkTooLate):
		refuseProxyToken.write(w, s.cookies)

		return
	case err != nil:
		// THE OUTCOME IS NOT KNOWN: the removal may have committed, ending every
		// session of the person, or not yet be visible beside the writer; the
		// person is settled as for a link, this session ending in the ledger, the
		// write ordered behind the removal's.
		s.opts.Log.Warn("a GitHub unlink could not be confirmed", "session", row.SessionID, "error", err)
		s.unknownOutcome(row.SessionID, row.Issuer, row.Subject, g.ExpiresAt) //nolint:contextcheck // the end is written and retried on the edge's own life, past the request that found the outcome unknown
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the removal could not be confirmed just now; sign in again to see whether the link is still there")

		return
	case !removed:
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no GitHub account is linked")

		return
	}

	s.unlinked(row.Issuer, row.Subject)
	http.SetCookie(w, s.cookies.ClearSession())
	http.SetCookie(w, s.cookies.ClearCSRF())
	w.WriteHeader(http.StatusNoContent)
}
