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

// linkSession is the session a link request presents, its grant and CSRF hash:
// a browser's session, of a person an issuer that allows linking signed in.
func (s *Server) linkSession(r *http.Request) (*webauth.Grant, string, *refusal) {
	if len(r.Header.Values("Authorization")) > 0 {
		return nil, "", &refusal{http.StatusBadRequest, api.CodeBadRequest,
			"a GitHub account is linked from a browser's session, never with a bearer token", false}
	}

	token, ok := s.cookies.SessionToken(r)
	switch {
	case !ok && s.cookies.SessionPresented(r):
		return nil, "", refuseNoSession
	case !ok:
		return nil, "", refuseNoCredential
	}

	g, csrf, _, refused := s.session(r, token)
	if refused != nil {
		return nil, "", refused
	}

	p := g.Principal
	if p.Kind != webauth.KindOIDC {
		return nil, "", &refusal{http.StatusForbidden, api.CodeForbidden,
			"a GitHub person is already themselves; only a person an issuer signed in links a GitHub account", false}
	}
	if issuer, ok := s.issuerNamed(p.Issuer); !ok || !issuer.LinkGitHub {
		return nil, "", &refusal{http.StatusForbidden, api.CodeForbidden,
			"the issuer that signed you in does not let its people link a GitHub account here", false}
	}

	return g, csrf, nil
}

// formToken is the token a link page's form carries for one session: an HMAC
// under this process's key, so a form only this process showed that session
// posts, and a restart, which forgets the key, asks for the page again.
func (s *Server) formToken(session string) string {
	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write([]byte("billet link form\x00" + session))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// checkLinkMutation is the browser rule a link or an unlink passes: the exact
// public origin, and either the session's CSRF token in its header (the app) or
// the form token this process gave the session's page (a form, which cannot set
// a header).
func (s *Server) checkLinkMutation(r *http.Request, g *webauth.Grant, csrfHash string) error {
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
	if len(got) != 1 || !hmac.Equal([]byte(got[0]), []byte(s.formToken(g.Principal.SessionID))) {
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
<input type="hidden" name="` + linkFormField + `" value="{{.Token}}">
<button type="submit">Remove the link and sign out</button>
</form>{{end}}
</body></html>
`))

// linkPage shows a signed-in issuer's person the form that starts a link.
func (s *Server) linkPage(w http.ResponseWriter, r *http.Request) {
	g, _, refused := s.linkSession(r)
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
		"Linked": p.LinkedLogin, "Token": s.formToken(p.SessionID), "Return": template.URL(back)}); err != nil {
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

	g, csrf, refused := s.linkSession(r)
	if refused != nil {
		refused.write(w, s.cookies)

		return
	}
	if err := s.checkLinkMutation(r, g, csrf); err != nil {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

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
	g, _, refused := s.linkSession(r)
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

	ctx, cancel := context.WithTimeout(r.Context(), signInBudget)
	defer cancel()

	token, err := gh.Exchange(ctx, code, s.opts.Origin+"/auth/github/callback", st.Verifier, s.opts.Now())
	if err != nil {
		s.refuseSignIn(w, "GitHub did not prove the account", err, github.ErrSignInRefused)

		return
	}

	user, err := gh.User(ctx, token)
	if err != nil {
		s.refuseSignIn(w, "who signed in could not be read from GitHub", err, github.ErrSignInAgain)

		return
	}

	repos, err := gh.VisibleRepositories(ctx, token)
	if err != nil {
		s.refuseSignIn(w, "what the account may see could not be read from GitHub", err, github.ErrSignInAgain,
			github.ErrTooManyRepositories)

		return
	}
	if webauth.NewScope(nil, repos).Within(s.opts.Served).Empty() {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden,
			"GitHub says that account can see none of the repositories this deployment serves; nothing was linked")

		return
	}

	// THE LOGIN LOWER-CASED, as a GitHub person's subject is.
	linked := GitHubLink{ID: user.ID, Login: strings.ToLower(user.Login)}

	// NOT CANCELLED WITH THE REQUEST: GitHub has proved the account, and the write
	// is decided by the ledger, which refuses it for a session that ended meanwhile.
	write, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelWrite()

	superseded, err := s.opts.Store.Link(write, NewLink{Issuer: p.Issuer, Subject: p.Subject, GitHub: linked,
		SessionID: p.SessionID})
	switch {
	case errors.Is(err, ErrLinkedElsewhere):
		api.WriteError(w, http.StatusConflict, api.CodeConflict,
			"that GitHub account is linked to another identity at this issuer; nothing was linked")

		return
	case errors.Is(err, ErrNoSession):
		refuseNoSession.write(w, s.cookies)

		return
	case err != nil:
		// A WRITE WHOSE OUTCOME IS NOT KNOWN MAY HAVE COMMITTED (a commit's answer
		// lost): what the session's grant was running ends as for a link made, and
		// its next request reads the row to learn which.
		s.relinked(p.SessionID)
		s.opts.Log.Warn("a GitHub link could not be confirmed", "session", p.SessionID, "error", err)
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the link could not be confirmed just now; reload to see whether it was kept, or begin it again")

		return
	}

	// THE GRANT THE UNLINKED IDENTITY HELD ENDS, with whatever it authorised, and
	// nothing is installed in its place: the session's next request rebuilds its
	// grant from the row, which now carries the link, as liveFor rebuilds every
	// issuer's session, and the link generation moves, so a request that read the
	// row before the link builds nothing from it.
	s.relinked(p.SessionID)

	s.opts.Log.Info("linked a GitHub account", "session", p.SessionID, "issuer", p.Issuer, "github", linked.Login,
		"superseded", superseded)

	http.Redirect(w, r, s.opts.Origin+st.Return, http.StatusSeeOther)
}

// unlink removes the link of the person the request's session is, which ends
// every session of theirs, this one included.
func (s *Server) unlink(w http.ResponseWriter, r *http.Request) {
	if !webauth.OriginIs(r, s.opts.Origin) {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, webauth.ErrWrongOrigin.Error())

		return
	}

	g, csrf, refused := s.linkSession(r)
	if refused != nil {
		refused.write(w, s.cookies)

		return
	}
	if err := s.checkLinkMutation(r, g, csrf); err != nil {
		api.WriteError(w, http.StatusForbidden, api.CodeForbidden, err.Error())

		return
	}

	p := g.Principal

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	removed, _, err := s.opts.Store.Unlink(ctx, p.Issuer, p.Subject, p.SessionID)
	switch {
	case errors.Is(err, ErrNoSession):
		refuseNoSession.write(w, s.cookies)

		return
	case err != nil:
		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable, "the link could not be removed; try again")

		return
	case !removed:
		api.WriteError(w, http.StatusNotFound, api.CodeNotFound, "no GitHub account is linked")

		return
	}

	s.drop(p.SessionID)
	http.SetCookie(w, s.cookies.ClearSession())
	http.SetCookie(w, s.cookies.ClearCSRF())
	w.WriteHeader(http.StatusNoContent)
}
