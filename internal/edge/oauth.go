package edge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// The edge's authorisation server (#517, the new ADR): billet's own clients and
// the clients a person approves, through the authorization code flow with PKCE
// and, for billet's command line alone, the device authorization grant. Every
// token it mints acts for the GitHub person who approved it, on that person's own
// workspaces, and is kept in the ledger only as its hash.

// cliClientID is billet's own command line: a public client whose redirects are
// loopback, on any port, and the one client the device grant serves.
const cliClientID = "billet-cli"

// registeredPrefix starts the id of a client that registered itself. The id is
// its registration: nothing is written when one registers.
const registeredPrefix = "billet-client."

// The bounds of a registration, which travels inside the client id and the
// sign-in cookie of a person who approves it.
const (
	maxRedirects      = 4
	maxRedirectLength = 256
	maxClientName     = 64
)

// The grants the token endpoint serves.
const (
	grantCode    = "authorization_code"
	grantRefresh = "refresh_token"
	grantDevice  = "urn:ietf:params:oauth:grant-type:device_code"
)

// client is one client the server knows: billet's command line, or one that
// registered itself.
type client struct {
	ID        string
	Name      string
	Redirects []string
	CLI       bool
}

// registration is what a registered client's id carries.
type registration struct {
	Name      string   `json:"n"`
	Redirects []string `json:"r"`
}

// clientNamed is the client an id names, read again from the id and held to the
// same bounds a registration was.
func (s *Server) clientNamed(id string) (client, bool) {
	if id == cliClientID {
		return client{ID: id, Name: "billet's command line", CLI: true}, true
	}

	raw, ok := strings.CutPrefix(id, registeredPrefix)
	if !ok || raw == "" {
		return client{}, false
	}

	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return client{}, false
	}

	var reg registration
	if json.Unmarshal(body, &reg) != nil || checkRegistration(reg) != nil {
		return client{}, false
	}

	return client{ID: id, Name: reg.Name, Redirects: reg.Redirects}, true
}

// checkRegistration holds a registration to the bounds: a name a person can read,
// and one to four redirects, each https or a loopback http.
func checkRegistration(reg registration) error {
	switch {
	case len(reg.Name) > maxClientName:
		return fmt.Errorf("client_name is longer than %d bytes", maxClientName)
	case strings.ContainsFunc(reg.Name, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return errors.New("client_name holds a control character")
	case len(reg.Redirects) == 0:
		return errors.New("redirect_uris names no redirect")
	case len(reg.Redirects) > maxRedirects:
		return fmt.Errorf("redirect_uris names more than %d redirects", maxRedirects)
	}

	for _, r := range reg.Redirects {
		if err := checkRedirect(r); err != nil {
			return err
		}
	}

	return nil
}

// checkRedirect holds one redirect to what a code may be sent to: an absolute
// https URL, or http on a loopback address (RFC 8252); no user, no fragment.
func checkRedirect(r string) error {
	if len(r) > maxRedirectLength {
		return fmt.Errorf("a redirect is longer than %d bytes", maxRedirectLength)
	}

	u, err := url.Parse(r)
	switch {
	case err != nil || !u.IsAbs() || u.Host == "" || u.Opaque != "":
		return errors.New("a redirect is not an absolute URL")
	case u.User != nil || u.Fragment != "" || strings.Contains(r, "#"):
		return errors.New("a redirect carries a user or a fragment")
	case !redirectHost.MatchString(u.Hostname()):
		// A NAME OR AN IPV4 ADDRESS, AND NOTHING ELSE: the host is written into the
		// consent page's form-action and shown to the person, and Go's parser takes
		// a host with ';', ',', '*' or a quote. An IPv6 literal cannot be named in
		// a form-action, so a browser would refuse to follow the approval to it.
		return errors.New("a redirect names its host by name or IPv4 address; use 127.0.0.1 for loopback")
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && loopbackHost(u.Hostname()):
		return nil
	}

	return errors.New("a redirect is https, or http on a loopback address")
}

// redirectHost is a redirect's host: DNS labels of letters, digits and hyphens,
// which an IPv4 address also is.
var redirectHost = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?` +
	`(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// loopbackHost says host is a loopback address written as one, or localhost.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// redirectAllowed says the client may be sent its code at redirect: one of its
// registered redirects exactly, or, for a loopback one, the same on any port
// (RFC 8252 7.3: a native app takes whichever port is free). billet's command
// line takes any loopback port at /callback.
func (c *client) redirectAllowed(redirect string) bool {
	if checkRedirect(redirect) != nil {
		return false
	}

	u, err := url.Parse(redirect)
	if err != nil {
		return false
	}

	if c.CLI {
		return u.Scheme == "http" && loopbackHost(u.Hostname()) && u.Path == "/callback" && u.RawQuery == ""
	}

	for _, registered := range c.Redirects {
		if registered == redirect {
			return true
		}

		r, err := url.Parse(registered)
		if err != nil || r.Scheme != "http" || !loopbackHost(r.Hostname()) {
			continue
		}

		if u.Scheme == "http" && strings.EqualFold(u.Hostname(), r.Hostname()) && u.EscapedPath() == r.EscapedPath() &&
			u.RawQuery == r.RawQuery {
			return true
		}
	}

	return false
}

// redirectOrigin is the origin a redirect sends a code to, which a consent page
// names and its form may post on to.
func redirectOrigin(redirect string) string {
	u, err := url.Parse(redirect)
	if err != nil {
		return ""
	}

	return u.Scheme + "://" + u.Host
}

// authServerMetadata is the authorisation server's metadata (RFC 8414).
func (s *Server) authServerMetadata(w http.ResponseWriter, _ *http.Request) {
	o := s.opts.Origin
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         o,
		"authorization_endpoint":                         o + "/oauth/authorize",
		"token_endpoint":                                 o + "/oauth/token",
		"registration_endpoint":                          o + "/oauth/register",
		"revocation_endpoint":                            o + "/oauth/revoke",
		"device_authorization_endpoint":                  o + "/oauth/device_authorization",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{grantCode, grantRefresh, grantDevice},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"scopes_supported":                               []string{webauth.ScopeWorkspaces},
		"authorization_response_iss_parameter_supported": true,
	})
}

// resourceMetadata is a protected resource's metadata (RFC 9728), at the path the
// resource's own path is inserted into.
func (s *Server) resourceMetadata(path, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeOAuthJSON(w, http.StatusOK, map[string]any{
			"resource":                 s.resource(path),
			"resource_name":            name,
			"authorization_servers":    []string{s.opts.Origin},
			"scopes_supported":         []string{webauth.ScopeWorkspaces},
			"bearer_methods_supported": []string{"header"},
		})
	}
}

// metadataURL is where a resource's metadata is read from.
func (s *Server) metadataURL(path string) string {
	return s.opts.Origin + "/.well-known/oauth-protected-resource" + path
}

// register registers a public client (RFC 7591). NOTHING IS WRITTEN: the client's
// id is its registration, read again at every use and held to the same bounds,
// so an anonymous request cannot grow the ledger. Integrity would add nothing,
// since anyone may register any redirect; what protects a person is the consent
// page, which names where the code goes.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration is not a JSON object")

		return
	}

	// A CLIENT ASKING FOR A SECRET IS REGISTERED AS THE PUBLIC CLIENT IT IS, and
	// told so in the answer (RFC 7591 3.2.1): PKCE, not a secret, binds its codes.
	switch {
	case slices.ContainsFunc(req.GrantTypes, func(g string) bool { return g != grantCode && g != grantRefresh }):
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata",
			"a registered client uses the authorization_code and refresh_token grants only")

		return
	case slices.ContainsFunc(req.ResponseTypes, func(t string) bool { return t != "code" }):
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "the one response type is code")

		return
	}

	reg := registration{Name: strings.TrimSpace(req.ClientName), Redirects: req.RedirectURIs}
	if reg.Name == "" {
		reg.Name = "an unnamed client"
	}

	if err := checkRegistration(reg); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())

		return
	}

	// NOT TO THIS CONTROL PLANE, NOR A PREVIEW: a code sent to the broker's callback would
	// be forwarded to a workspace's application, and a preview's host is its guest's.
	if slices.ContainsFunc(reg.Redirects, s.ownRedirect) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri",
			"a redirect is not to this control plane or a workspace's preview")

		return
	}

	body, err := json.Marshal(reg)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "the registration could not be encoded")

		return
	}

	writeOAuthJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  registeredPrefix + base64.RawURLEncoding.EncodeToString(body),
		"client_id_issued_at":        s.opts.Now().Unix(),
		"client_name":                reg.Name,
		"redirect_uris":              reg.Redirects,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{grantCode, grantRefresh},
		"response_types":             []string{"code"},
		"scope":                      webauth.ScopeWorkspaces,
	})
}

// authRequest is an authorization request, read and checked.
type authRequest struct {
	client   client
	redirect string
	// named says the request named its redirect, which its exchange must then
	// name too (RFC 6749 4.1.3).
	named     bool
	state     string
	challenge string
	resource  string
	scope     string
}

// digest names the request a consent page was shown for, which its form token
// binds: a token shown for one request approves no other.
func (a *authRequest) digest() string {
	sum := sha256.Sum256([]byte(strings.Join([]string{a.client.ID, a.redirect, strconv.FormatBool(a.named), a.state,
		a.challenge, a.resource, a.scope}, "\x00")))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authFailure is why an authorization request was refused: shown on a page when
// the redirect cannot be trusted, else sent back to it.
type authFailure struct {
	toRedirect  bool
	code, words string
}

// readAuthRequest reads an authorization request from v. A client or redirect
// that cannot be trusted is refused on a page, never redirected to; anything else
// wrong goes back to the redirect with its error.
func (s *Server) readAuthRequest(v url.Values) (authRequest, *authFailure) {
	for _, k := range []string{"client_id", "redirect_uri", "response_type", "code_challenge",
		"code_challenge_method", "scope", "state", "resource"} {
		if len(v[k]) > 1 {
			return authRequest{}, &authFailure{code: "invalid_request", words: "the request names " + k + " twice"}
		}
	}

	c, ok := s.clientNamed(v.Get("client_id"))
	if !ok {
		return authRequest{}, &authFailure{code: "invalid_client", words: "this client is not one this control " +
			"plane knows; it registers itself first"}
	}

	redirect := v.Get("redirect_uri")
	if redirect == "" && len(c.Redirects) == 1 {
		redirect = c.Redirects[0]
	}
	if !c.redirectAllowed(redirect) {
		return authRequest{}, &authFailure{code: "invalid_request", words: "the redirect is not one this client " +
			"registered"}
	}

	// ASKED AGAIN FOR A CLIENT REGISTERED BEFORE THE REFUSAL ABOVE WAS MADE.
	if s.ownRedirect(redirect) {
		return authRequest{}, &authFailure{code: "invalid_request", words: "the redirect is not to this control " +
			"plane or a workspace's preview"}
	}

	req := authRequest{client: c, redirect: redirect, named: v.Get("redirect_uri") != "", state: v.Get("state"),
		challenge: v.Get("code_challenge"), resource: v.Get("resource"), scope: v.Get("scope")}

	if req.resource == "" {
		req.resource = s.resource(resourceMCP)
		if c.CLI {
			req.resource = s.resource(resourceAPI)
		}
	}
	if req.scope == "" {
		req.scope = webauth.ScopeWorkspaces
	}

	switch {
	case v.Get("response_type") != "code":
		return req, &authFailure{toRedirect: true, code: "unsupported_response_type", words: "the one response " +
			"type is code"}
	case v.Get("code_challenge_method") != "S256" || !validChallenge(req.challenge):
		return req, &authFailure{toRedirect: true, code: "invalid_request", words: "PKCE with S256 is required"}
	case req.scope != webauth.ScopeWorkspaces:
		return req, &authFailure{toRedirect: true, code: "invalid_scope", words: "the one scope is workspaces"}
	case !s.knownResource(req.resource):
		return req, &authFailure{toRedirect: true, code: "invalid_target", words: "the resource is not one of " +
			"this control plane's"}
	case len(req.state) > 512:
		return req, &authFailure{toRedirect: true, code: "invalid_request", words: "the state is too long"}
	}

	return req, nil
}

// validChallenge says c is an S256 challenge as base64url writes one.
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}

	_, err := base64.RawURLEncoding.DecodeString(c)

	return err == nil
}

// redirectWith sends the browser back to the client with params, and this
// server's identity (RFC 9207).
func (s *Server) redirectWith(w http.ResponseWriter, r *http.Request, redirect string, params url.Values) {
	u, err := url.Parse(redirect)
	if err != nil {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This request cannot be completed",
			Words: "the redirect could not be read"})

		return
	}

	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	q.Set("iss", s.opts.Origin)
	u.RawQuery = q.Encode()

	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// consentPerson is the GitHub person a browser's session is, for a page that acts
// on it: answered with the session's grant, or the response already written (a
// redirect to sign in, or a refusal).
func (s *Server) consentPerson(w http.ResponseWriter, r *http.Request) (*webauth.Grant, time.Time, bool) {
	signIn := func() {
		http.Redirect(w, r, s.opts.Origin+"/auth/github/start?return="+url.QueryEscape(r.URL.RequestURI()),
			http.StatusFound)
	}

	// ONE CREDENTIAL, A BROWSER'S SESSION: an approval is recorded for the cookie's
	// person, never beside a bearer token that names another.
	if len(r.Header.Values("Authorization")) > 0 {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "Sign in again",
			Words: "a browser approves with its session alone, and this request also carries a bearer token"})

		return nil, time.Time{}, false
	}

	token, ok := s.cookies.SessionToken(r)
	if !ok {
		if s.cookies.SessionPresented(r) {
			s.page(w, http.StatusBadRequest, "", errorPage{Title: "Sign in again",
				Words: "this browser holds more than one session cookie, or one that is not a session"})

			return nil, time.Time{}, false
		}
		signIn()

		return nil, time.Time{}, false
	}

	g, _, _, refused := s.session(r, token)
	// A REFUSAL THAT SAYS THE COOKIES ARE NOT THIS BROWSER'S PERSON'S, or name no
	// session, clears them here as on any other route.
	if refused != nil && refused.clear {
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
	}
	switch {
	case refused == refuseNoSession || refused == refuseSignInAgain:
		signIn()

		return nil, time.Time{}, false
	case refused != nil:
		s.page(w, refused.status, "", errorPage{Title: "This cannot be done just now", Words: refused.message})

		return nil, time.Time{}, false
	}

	// A GITHUB SIGN-IN, NOT ONLY A GITHUB ID: the person's approvals end when a
	// recheck of that sign-in finds GitHub ended their access, and a session that
	// GitHub never rechecks (an issuer's, however it learnt a GitHub id) would
	// leave its approvals standing past that.
	if _, ok := g.Principal.GitHubID(); !ok || g.Principal.Kind != webauth.KindGitHub {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "Sign in with GitHub",
			Words: "a client acts on its person's own workspaces, which belong to a GitHub user; sign in with GitHub"})

		return nil, time.Time{}, false
	}

	// AN APPROVAL IS AS OLD AS THE SESSION'S PROOF, not the click: another session
	// of the person's may have learnt since that GitHub ended their access, and
	// this one is not asked again until its own recheck. Signing in again proves it
	// afresh, or refuses.
	proved, ok := s.provedAt(g.Principal.SessionID)
	if !ok || s.lostSince(g.Principal.SubjectID, proved) {
		signIn()

		return nil, time.Time{}, false
	}

	return g, proved, true
}

// authorizeGet shows a signed-in GitHub person what a client asks, to approve or
// deny.
func (s *Server) authorizeGet(w http.ResponseWriter, r *http.Request) {
	// NOTHING IS REDIRECTED BEFORE THE PERSON DECIDES: anyone may register any
	// redirect, so sending a request's error back to one would make this origin an
	// open redirector. A malformed request is refused on a page, its error named.
	req, failed := s.readAuthRequest(r.URL.Query())
	if failed != nil {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This request cannot be completed",
			Words: failed.code + ": " + failed.words})

		return
	}

	g, _, ok := s.consentPerson(w, r)
	if !ok {
		return
	}

	expires := s.opts.Now().Add(signInLife)

	// THE REDIRECT IS POSTED BACK ONLY IF THE REQUEST NAMED IT, so the approval is
	// of the same request, which its exchange must then match (RFC 6749 4.1.3);
	// the form token's digest holds which it was.
	fields := []field{{"client_id", req.client.ID}}
	if req.named {
		fields = append(fields, field{"redirect_uri", req.redirect})
	}
	fields = append(fields, []field{{"response_type", "code"}, {"code_challenge", req.challenge},
		{"code_challenge_method", "S256"}, {"scope", req.scope}, {"state", req.state}, {"resource", req.resource},
		{"form_token", s.formToken("consent", g.Principal.SessionID, req.digest(), expires)}}...)

	s.page(w, http.StatusOK, redirectOrigin(req.redirect), consentPage{
		Person: personName(g.Principal), Client: req.client.Name, CLI: req.client.CLI,
		Origin: redirectOrigin(req.redirect), Resource: req.resource, Scope: req.scope, Fields: fields,
	})
}

// authorizePost records a person's decision: a code for the client on approval,
// its refusal otherwise. The browser that posts it is this origin's page, holding
// the session the page was shown to and the form token shown for this request.
func (s *Server) authorizePost(w http.ResponseWriter, r *http.Request) {
	// THIS ORIGIN BEFORE ANYTHING IS READ: an approval another site posts, the
	// person's Lax cookie left behind, is refused whatever it names.
	if !webauth.OriginIs(r, s.opts.Origin) {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "This request cannot be completed",
			Words: webauth.ErrWrongOrigin.Error()})

		return
	}

	if err := r.ParseForm(); err != nil {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This request cannot be completed",
			Words: "the form could not be read"})

		return
	}

	req, failed := s.readAuthRequest(r.PostForm)
	if failed != nil {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This request cannot be completed", Words: failed.words})

		return
	}

	g, proved, ok := s.consentPerson(w, r)
	if !ok {
		return
	}

	if !s.checkFormToken(r.PostForm.Get("form_token"), "consent", g.Principal.SessionID, req.digest()) {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "This approval has expired",
			Words: "the page was shown for another request or another sign-in, or long ago; begin again from the client"})

		return
	}

	if !oneDecision(r.PostForm) {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This answer cannot be read",
			Words: "it is neither one approval nor one denial; begin again from the client"})

		return
	}
	if r.PostForm.Get("decision") != "approve" {
		s.redirectWith(w, r, req.redirect, url.Values{"error": {"access_denied"}, "state": {req.state}})

		return
	}

	code, err := s.codes.issue(req, g.Principal, proved, s.opts.Now())
	if err != nil {
		s.page(w, http.StatusServiceUnavailable, "", errorPage{Title: "This cannot be done just now",
			Words: "too many approvals are waiting to be exchanged; try again in a minute"})

		return
	}

	s.opts.Log.Info("a person approved a client", "subject", g.Principal.Subject, "client", req.client.Name,
		"redirect", redirectOrigin(req.redirect), "resource", req.resource)
	s.redirectWith(w, r, req.redirect, url.Values{"code": {code.Reveal()}, "state": {req.state}})
}

// personName is how a page names the person it acts for.
func personName(p webauth.Principal) string {
	if p.DisplayName != "" {
		return p.DisplayName + " (" + p.Subject + ")"
	}

	return p.Subject
}

// formToken binds a page's form to the session it was shown to and to what it was
// shown for, until expires: HMAC under this process's key, so it is never stored.
func (s *Server) formToken(purpose, sessionID, subject string, expires time.Time) string {
	exp := strconv.FormatInt(expires.Unix(), 10)

	return exp + "." + base64.RawURLEncoding.EncodeToString(s.formMAC(purpose, sessionID, subject, exp))
}

func (s *Server) formMAC(purpose, sessionID, subject, exp string) []byte {
	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write([]byte(strings.Join([]string{"form", purpose, sessionID, subject, exp}, "\x00")))

	return mac.Sum(nil)
}

// checkFormToken says tok is a form token this process issued for this purpose,
// session and subject, and not yet expired.
func (s *Server) checkFormToken(tok, purpose, sessionID, subject string) bool {
	exp, sum, ok := strings.Cut(tok, ".")
	if !ok || sessionID == "" {
		return false
	}

	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || s.opts.Now().Unix() > unix {
		return false
	}

	got, err := base64.RawURLEncoding.DecodeString(sum)
	if err != nil {
		return false
	}

	return hmac.Equal(got, s.formMAC(purpose, sessionID, subject, exp))
}

// codeLife is how long an authorization code waits to be exchanged, maxCodes how
// many may wait at once, and maxCodesPerSession how many of them one session's
// approvals hold, so one person cannot take every slot.
const (
	codeLife           = time.Minute
	maxCodes           = 4096
	maxCodesPerSession = 16
	// maxCodesPerPerson bounds them across a person's sessions, each sign-in being
	// a session of its own.
	maxCodesPerPerson = 64
)

// codeVerifier is a PKCE verifier as RFC 7636 4.1 writes one: 43 to 128
// unreserved characters. Anything else is refused before it is hashed, so an empty
// verifier never matches a challenge made from one.
var codeVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// maxRotations bounds how often one grant is refreshed, each refresh keeping the
// hash it replaced: hourly for the longest refresh lifetime is 2160.
const maxRotations = 20000

// maxGrantsPerPerson bounds the approvals one person holds standing: each writes a
// row that lives as long as its refresh token, and a person approving clients in
// a loop must not grow the ledger without bound.
const maxGrantsPerPerson = 100

// pendingCode is an authorization code waiting to be exchanged, held in memory:
// it lives a minute, and a restart costs its person one approval.
type pendingCode struct {
	req      authRequest
	person   webauth.Principal
	approved time.Time
	expires  time.Time
}

// codeBook is the codes waiting, by their hash.
type codeBook struct {
	mu    sync.Mutex
	codes map[string]pendingCode
}

func (b *codeBook) issue(req authRequest, p webauth.Principal, approved, now time.Time) (webauth.Secret, error) {
	code, err := webauth.NewToken(webauth.CodePrefix)
	if err != nil {
		return "", err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.codes == nil {
		b.codes = map[string]pendingCode{}
	}
	bySession, byPerson := 0, 0
	for h := range b.codes {
		c := b.codes[h]
		if !now.Before(c.expires) {
			delete(b.codes, h)

			continue
		}
		if c.person.SessionID == p.SessionID {
			bySession++
		}
		if c.person.SubjectID == p.SubjectID {
			byPerson++
		}
	}
	if len(b.codes) >= maxCodes || bySession >= maxCodesPerSession || byPerson >= maxCodesPerPerson {
		return "", errors.New("edge: too many codes wait")
	}

	b.codes[code.Hash()] = pendingCode{req: req, person: p, approved: approved, expires: now.Add(codeLife)}

	return code, nil
}

// take removes and answers the code a hash names: a code is spent by its first
// exchange, whatever that exchange then finds.
func (b *codeBook) take(hash string, now time.Time) (pendingCode, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	c, ok := b.codes[hash]
	delete(b.codes, hash)

	return c, ok && now.Before(c.expires)
}

// tokenEndpoint serves the token endpoint (RFC 6749 3.2).
func (s *Server) tokenEndpoint(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "the request is not a form")

		return
	}

	f := r.PostForm
	for k, vs := range f {
		if len(vs) > 1 {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "the request names "+k+" twice")

			return
		}
	}

	switch f.Get("grant_type") {
	case grantCode:
		s.exchangeCode(w, r, f)
	case grantRefresh:
		s.refresh(w, r, f)
	case grantDevice:
		s.exchangeDevice(w, r, f)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"the grants are authorization_code, refresh_token and the device code")
	}
}

// exchangeCode turns an approval into tokens: the code, its client, its redirect
// and the verifier its challenge was made from, each as the approval had them.
func (s *Server) exchangeCode(w http.ResponseWriter, r *http.Request, f url.Values) {
	now := s.opts.Now()

	code, ok := s.codes.take(webauth.HashOf(f.Get("code")), now)
	switch {
	case !ok:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code is unknown, spent or expired")

		return
	case f.Get("client_id") != code.req.client.ID:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code was issued to another client")

		return
	case f.Get("redirect_uri") != code.req.redirect && (f.Get("redirect_uri") != "" || code.req.named ||
		len(code.req.client.Redirects) != 1):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the redirect is not the one the code was sent to")

		return
	case f.Get("resource") != "" && f.Get("resource") != code.req.resource:
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the code was approved for another resource")

		return
	case !codeVerifier.MatchString(f.Get("code_verifier")):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code verifier is not one PKCE allows")

		return
	case !webauth.SameHash(webauth.HashOf(webauth.Challenge(webauth.Secret(f.Get("code_verifier")))),
		webauth.HashOf(code.req.challenge)):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the code verifier does not match its challenge")

		return
	}

	s.mint(w, r, code.person, code.approved, code.req.client, grantCode, redirectOrigin(code.req.redirect),
		code.req.resource, code.req.scope)
}

// mint writes a new grant for person and answers its tokens. A grant that cannot
// be written is could-not-tell: no token is answered without its row.
func (s *Server) mint(w http.ResponseWriter, r *http.Request, person webauth.Principal, approved time.Time, c client,
	grantType, origin, resource, scope string,
) {
	now := s.opts.Now()

	// AN APPROVAL OUTLIVES NEITHER ITS SESSION NOR ITS PERSON'S ACCESS: one given
	// before GitHub ended the person's access, or by a session since revoked (an
	// operator's `billet sessions revoke`, which the watch carries here), mints
	// nothing.
	if why := s.approvalEnded(person, approved); why != "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", why)

		return
	}

	id, err1 := webauth.NewSessionID()
	access, err2 := webauth.NewToken(webauth.AccessTokenPrefix)
	refresh, err3 := webauth.NewToken(webauth.RefreshTokenPrefix)
	if err1 != nil || err2 != nil || err3 != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "a token could not be drawn")

		return
	}

	t := NewToken{ID: id, AccessHash: access.Hash(), AccessExpiresAt: now.Add(accessLifetime),
		RefreshHash: refresh.Hash(), ClientID: c.ID, ClientName: c.Name, RedirectOrigin: origin, GrantType: grantType,
		Resource: resource, Scope: scope, Subject: person.Subject, SubjectID: person.SubjectID,
		DisplayName: person.DisplayName, CreatedAt: now, ExpiresAt: now.Add(s.opts.Tokens.RefreshLifetime),
		ApprovedBy: person.SessionID}

	switch err := s.opts.Tokens.Store.Create(r.Context(), t, maxGrantsPerPerson); {
	case errors.Is(err, ErrApprovalEnded):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the sign-in that approved this has ended")

		return
	case errors.Is(err, ErrTooManyTokens):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", fmt.Sprintf("this person holds %d approvals "+
			"already; revoke some (`billet sessions`) before approving another", maxGrantsPerPerson))

		return
	case err != nil:
		s.opts.Log.Warn("a token could not be written", "error", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable",
			"the token could not be kept just now; try again")

		return
	}

	// ASKED AGAIN ONCE THE ROW IS WRITTEN: an end of the person's access that ran
	// while it was being written ended no row of this grant, so this one is ended
	// here. The fence refuses it at once whatever that write does.
	if why := s.approvalEnded(person, approved); why != "" {
		if err := s.endToken(r.Context(), id, t.ExpiresAt, EndTokenLost,
			"edge: the approval ended as this was minted"); err != nil {
			s.opts.Log.Warn("a token minted as its approval ended could not be ended", "token", id, "error", err)
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", why)

		return
	}

	s.opts.Log.Info("minted a token", "token", id, "subject", person.Subject, "client", c.Name, "resource", resource)
	writeTokens(w, access, refresh, scope, person.Subject)
}

// approvalEnded says why an approval given by a person's session at approved no
// longer mints anything, or nothing when it still may.
func (s *Server) approvalEnded(person webauth.Principal, approved time.Time) string {
	if s.lostSince(person.SubjectID, approved) {
		return "the person's access ended after this approval"
	}
	if _, held := s.provedAt(person.SessionID); !held {
		return "the sign-in that approved this has ended"
	}

	return ""
}

// writeTokens answers a grant's tokens, and the GitHub login they act for
// (billet_login, a parameter of billet's own, RFC 6749 5.1 allowing others), so a
// client can say whom it signed in as.
func writeTokens(w http.ResponseWriter, access, refresh webauth.Secret, scope, login string) {
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token": access.Reveal(), "token_type": "Bearer", "expires_in": int(accessLifetime.Seconds()),
		"refresh_token": refresh.Reveal(), "scope": scope, "billet_login": login,
	})
}

// refresh rotates a grant's tokens. A refresh token a rotation already replaced
// ends the grant: it is a stolen token replayed or a client racing itself, and
// billet cannot tell which.
func (s *Server) refresh(w http.ResponseWriter, r *http.Request, f url.Values) {
	presented := f.Get("refresh_token")
	if !strings.HasPrefix(presented, webauth.RefreshTokenPrefix) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not one this control plane minted")

		return
	}

	hash := webauth.HashOf(presented)

	t, current, err := s.opts.Tokens.Store.ByRefresh(r.Context(), hash)
	switch {
	case errors.Is(err, ErrNoToken):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is unknown")

		return
	case err != nil:
		s.opts.Log.Warn("a refresh token could not be read", "error", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")

		return
	}

	now := s.opts.Now()

	switch {
	case !current:
		s.endReused(w, r, &t, EndTokenReused, "edge: a replaced refresh token was presented again",
			"the refresh token was already used; the approval it belonged to has ended, so approve the client again")

		return
	case !t.standsAt(now), s.fenced(&t):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the approval has ended or expired")

		return
	case f.Get("client_id") != t.ClientID:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token was issued to another client")

		return
	case f.Get("resource") != "" && f.Get("resource") != t.Resource:
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the approval was for another resource")

		return
	}

	access, err1 := webauth.NewToken(webauth.AccessTokenPrefix)
	next, err2 := webauth.NewToken(webauth.RefreshTokenPrefix)
	if err1 != nil || err2 != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "a token could not be drawn")

		return
	}

	rotated, err := s.opts.Tokens.Store.Rotate(r.Context(), t.ID, hash,
		Rotation{AccessHash: access.Hash(), AccessExpiresAt: now.Add(accessLifetime), RefreshHash: next.Hash(),
			MaxRotations: maxRotations}, now)
	switch {
	case errors.Is(err, ErrRotationsSpent):
		s.endReused(w, r, &t, EndTokenSpent, "edge: the approval was refreshed as often as one may be",
			"the approval was refreshed as often as one may be; approve the client again")

		return
	case err != nil:
		s.opts.Log.Warn("a token could not be rotated", "token", t.ID, "error", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")

		return
	case !rotated:
		// A RACE LOST IS A REPLAY TOO: another rotation spent this refresh token
		// between the read and the write, and whichever of the two was the thief,
		// the grant this refresh token named is ended. Asked of nothing else first:
		// a grant that ended or expired meanwhile is ended again to no effect, and a
		// read that could not tell would leave the winner's tokens standing.
		s.endReused(w, r, &t, EndTokenReused, "edge: a refresh token was used twice at once",
			"the refresh token was already used or has ended")

		return
	}

	writeTokens(w, access, next, t.Scope, t.Subject)
}

// endReused ends a grant a refresh may not continue (its refresh token presented
// twice, or its refreshes spent) and answers the refresh: refused with words, or,
// when the ledger did not take the end, asked to try again. This process refuses
// the grant either way.
func (s *Server) endReused(w http.ResponseWriter, r *http.Request, t *Token, why, by, words string) {
	if err := s.endToken(r.Context(), t.ID, t.ExpiresAt, why, by); err != nil {
		s.opts.Log.Warn("a grant a refresh may not continue could not be ended in the ledger; this process "+
			"refuses it and asks again", "token", t.ID, "error", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")

		return
	}
	writeOAuthError(w, http.StatusBadRequest, "invalid_grant", words)
}

// endToken ends a grant in the store and what it is running here, and answers
// whether the store was written: a revocation that was not is not one. This
// process refuses the grant from before the write, whatever the write does.
func (s *Server) endToken(ctx context.Context, id string, expires time.Time, why, by string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	s.markEnded(id, expires)
	s.inflight.end(id)

	_, err := s.opts.Tokens.Store.End(ctx, id, why, by)
	if err != nil {
		s.pend(pendingEnd{id: id, why: why, by: by})
	}

	return err
}

// revokeToken ends the grant a token names (RFC 7009). It answers 200 whatever it
// found, so it tells nobody whether a token was real.
func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "the request is not a form")

		return
	}

	tok := r.PostForm.Get("token")
	hash := webauth.HashOf(tok)

	var (
		t   Token
		err error
	)

	switch {
	case strings.HasPrefix(tok, webauth.AccessTokenPrefix):
		t, err = s.opts.Tokens.Store.ByAccess(r.Context(), hash)
	case strings.HasPrefix(tok, webauth.RefreshTokenPrefix):
		t, _, err = s.opts.Tokens.Store.ByRefresh(r.Context(), hash)
	default:
		err = ErrNoToken
	}

	switch {
	case errors.Is(err, ErrNoToken):
	case err != nil:
		s.opts.Log.Warn("a token to revoke could not be read", "error", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")

		return
	case r.PostForm.Get("client_id") == t.ClientID:
		// A REVOCATION THE LEDGER DID NOT TAKE IS NOT ONE: the client is told to try
		// again rather than that its token is gone.
		if err := s.endToken(r.Context(), t.ID, t.ExpiresAt, EndTokenRevoked, "client "+t.ClientName); err != nil {
			s.opts.Log.Warn("a token could not be revoked", "token", t.ID, "error", err)
			writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again")

			return
		}
	}

	w.WriteHeader(http.StatusOK)
}

// writeOAuthJSON writes one of the authorisation server's answers, never cached.
func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"server_error"}`)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	api.WriteBody(w, append(body, '\n'))
}

// writeOAuthError writes an error as RFC 6749 5.2 has one, in billet's words.
func writeOAuthError(w http.ResponseWriter, status int, code, words string) {
	writeOAuthJSON(w, status, map[string]string{"error": code, "error_description": words})
}

// oneDecision says a consent form carries exactly one answer, and one of the two
// the page offers: anything else is neither, and approves nothing.
func oneDecision(f url.Values) bool {
	d := f["decision"]

	return len(d) == 1 && (d[0] == "approve" || d[0] == "deny")
}

// ownRedirect says redirect is to the control plane's own host or a name in the preview
// domain, which no code of this authorisation server is sent to.
func (s *Server) ownRedirect(redirect string) bool {
	u, err := url.Parse(redirect)

	return err != nil || s.ownHost(u)
}
