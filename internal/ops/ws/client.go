package ws

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/webauth"
)

// cliClientID is billet's command line, as the edge's authorisation server knows it.
const cliClientID = "billet-cli"

// requestTimeout bounds one request to the edge.
const requestTimeout = 60 * time.Second

// refreshAhead is how long before its expiry an access token is replaced.
const refreshAhead = time.Minute

// maxAnswer bounds what is read of one answer.
const maxAnswer = 4 << 20

// metadata is what the authorisation server says of itself (RFC 8414), the parts
// this command uses.
type metadata struct {
	Issuer              string `json:"issuer"`
	AuthorizationURL    string `json:"authorization_endpoint"`
	TokenURL            string `json:"token_endpoint"`
	RevocationURL       string `json:"revocation_endpoint"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
}

// client is one command's way to the edge: the person's sign-in, the HTTP client
// that trusts the edge's certificate, and Cloudflare Access's credential if one is
// needed.
type client struct { //nolint:recvcheck // the redacting renderers are value receivers, so a client formatted by value redacts too (billet-security's secrets rule); its other methods change it
	env    cli.Env
	dir    string
	creds  credentials
	http   *http.Client
	access *accessCredential
	now    func() time.Time
}

// normalServer is the control plane's address as an origin: https, or http on a
// loopback address; no path, query or user.
func normalServer(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" {
		return "", fmt.Errorf("--server is the control plane's address, such as https://billet.example.com")
	}

	switch {
	case u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("--server is an origin alone: a scheme, a host and a port")
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopback(u.Hostname()):
	default:
		return "", errors.New("--server is https, or http on this machine's loopback address")
	}

	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// httpClient is a client that trusts the system's roots, or caFile's when given,
// and follows no redirect: a redirect from the edge is either Access's sign-in or
// nothing a program should follow with a token on it.
func httpClient(caFile string) (*http.Client, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("the default HTTP transport is not the standard library's")
	}
	transport := base.Clone()

	if caFile != "" {
		pem, err := regularfile.ReadFile(caFile, 1<<20, regularfile.Options{})
		if err != nil {
			return nil, fmt.Errorf("read --ca-file %s: %w", caFile, err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-file %s holds no PEM certificate", caFile)
		}

		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	}

	return &http.Client{Transport: transport, Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// signedIn is a client over the person's sign-in, with --server overriding the
// one it names only when they agree: a token is for one control plane.
func signedIn(ctx context.Context, env cli.Env, server string) (*client, error) {
	dir, err := credentialsDir(env)
	if err != nil {
		return nil, err
	}

	creds, err := loadCredentials(dir)
	if err != nil {
		return nil, err
	}

	if server != "" {
		s, err := normalServer(server)
		if err != nil {
			return nil, err
		}
		if s != creds.Server {
			return nil, fmt.Errorf("you are signed in to %s, not %s; run `billet ws login --server %s`",
				creds.Server, s, s)
		}
	}

	// A SIGN-IN WITH NO LOGIN ID cannot be told from the next one, so a command
	// could go on as whoever signed in after it began: it is signed in again.
	if creds.LoginID == "" {
		return nil, fmt.Errorf("the sign-in to %s is from an older billet ws; run `billet ws login` again", creds.Server)
	}

	return clientFor(ctx, env, dir, &creds)
}

// clientFor is a client of the sign-in creds, kept in dir: its CA and its Access
// credential read now.
func clientFor(ctx context.Context, env cli.Env, dir string, creds *credentials) (*client, error) {
	hc, err := httpClient(creds.CAFile)
	if err != nil {
		return nil, err
	}

	access, err := readAccess(ctx, env, creds)
	if err != nil {
		return nil, err
	}

	return &client{env: env, dir: dir, creds: *creds, http: hc, access: access, now: time.Now}, nil
}

// discover reads the authorisation server's metadata from server.
func discover(ctx context.Context, hc *http.Client, access *accessCredential, server string) (metadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/.well-known/oauth-authorization-server", http.NoBody)
	if err != nil {
		return metadata{}, err
	}
	applyAccess(access, req.Header)

	resp, err := hc.Do(req)
	if err != nil {
		return metadata{}, unreached(server, err, req.Header)
	}
	defer resp.Body.Close()

	switch {
	case accessIntercepted(resp):
		return metadata{}, errBehindAccess
	case resp.StatusCode == http.StatusNotFound:
		return metadata{}, fmt.Errorf("%s mints no tokens: its edge has no server.edge.tokens", server)
	case resp.StatusCode != http.StatusOK:
		return metadata{}, fmt.Errorf("%s answered %d to a request for its authorisation server", server,
			resp.StatusCode)
	}

	var m metadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&m); err != nil {
		return metadata{}, fmt.Errorf("%s's authorisation server metadata is not JSON", server)
	}

	// THE ISSUER IS THE SERVER ASKED, AND EVERY ENDPOINT IS ON IT: a document that
	// sends a token elsewhere is not this control plane's.
	if m.Issuer != server {
		return metadata{}, fmt.Errorf("%s's authorisation server names itself %q", server, m.Issuer)
	}
	for _, e := range []string{m.AuthorizationURL, m.TokenURL, m.RevocationURL, m.DeviceAuthorization} {
		if e != "" && !strings.HasPrefix(e, server+"/") {
			return metadata{}, fmt.Errorf("%s's authorisation server names an endpoint on another origin", server)
		}
	}

	return m, nil
}

// String, GoString and LogValue render nothing of a client's sign-in: fmt does
// not call its secrets' own renderers through unexported fields.
func (client) String() string       { return "[redacted]" }
func (client) GoString() string     { return "[redacted]" }
func (client) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format renders a client [redacted] under every verb: fmt's diagnostic for a verb
// that does not fit would otherwise walk its fields.
func (client) Format(f fmt.State, _ rune) { writeRedacted(f) }

// tokenAnswer is the token endpoint's answer.
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
	Interval     int64  `json:"interval"`
	// Login is the GitHub login the tokens act for, as billet's edge says; one that
	// is not a string is none, so it never costs a refresh its tokens.
	Login loginName `json:"billet_login"`
}

// loginName is a token answer's login: a string, or none.
type loginName string

// UnmarshalJSON takes a string and reads anything else as none.
func (n *loginName) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		*n = ""

		return nil //nolint:nilerr // a login that is not a string is none: a refresh keeps the tokens beside it, and a login refuses none
	}
	*n = loginName(s)

	return nil
}

// String, GoString and LogValue render nothing of the tokens an answer holds.
func (tokenAnswer) String() string       { return "[redacted]" }
func (tokenAnswer) GoString() string     { return "[redacted]" }
func (tokenAnswer) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format renders an answer [redacted] under every verb.
func (tokenAnswer) Format(f fmt.State, _ rune) { writeRedacted(f) }

// MarshalJSON renders nothing of the answer's tokens either.
func (tokenAnswer) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// postToken posts form to the token endpoint and reads its answer, which is JSON
// whatever its status.
func postToken(ctx context.Context, hc *http.Client, access *accessCredential, server string, form url.Values,
) (tokenAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/oauth/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return tokenAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyAccess(access, req.Header)

	resp, err := hc.Do(req)
	if err != nil {
		return tokenAnswer{}, unreached(server, err, req.Header, form.Get("refresh_token"), form.Get("code"),
			form.Get("code_verifier"), form.Get("device_code"))
	}
	defer resp.Body.Close()

	if accessIntercepted(resp) {
		return tokenAnswer{}, errBehindAccess
	}

	var a tokenAnswer
	if err := wholeAnswer(resp.Body, &a); err != nil {
		return tokenAnswer{}, fmt.Errorf("%s's token endpoint answered %d, not as one", server, resp.StatusCode)
	}

	// A SUCCESS IS A 200 WITH BOTH TOKENS, AND A REFUSAL NAMES ITS ERROR: anything
	// else (a proxy's 502 with a body of its own) is could-not-tell, which ends and
	// overwrites nothing.
	switch {
	case resp.StatusCode == http.StatusOK && (a.Error != "" || a.AccessToken == "" || a.RefreshToken == ""):
		return tokenAnswer{}, fmt.Errorf("%s's token endpoint answered no token", server)
	case resp.StatusCode >= http.StatusInternalServerError:
		// WHATEVER IT SAYS: a server that failed, or a proxy in front of one, has not
		// refused anything, however its body reads.
		return tokenAnswer{}, fmt.Errorf("%s's token endpoint answered %d; try again", server, resp.StatusCode)
	case resp.StatusCode != http.StatusOK && (!oauthWords[a.Error] || resp.StatusCode != http.StatusBadRequest ||
		a.AccessToken != "" || a.RefreshToken != ""):
		// ONLY A REFUSAL THE EDGE GIVES: an OAuth error word on a 400, with no token
		// beside it. A rate limit, a proxy's word or anything else is could-not-tell,
		// and its words are not repeated.
		return tokenAnswer{}, fmt.Errorf("%s's token endpoint answered %d; try again", server, resp.StatusCode)
	}

	return a, nil
}

// oauthWords are the token endpoint's errors billet's edge answers (RFC 6749 5.2,
// RFC 8628 3.5), the only ones a command reads as a refusal or repeats.
var oauthWords = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true, "unauthorized_client": true,
	"unsupported_grant_type": true, "invalid_scope": true, "invalid_target": true, "access_denied": true,
	"authorization_pending": true, "slow_down": true, "expired_token": true,
}

// token is an access token good for the next request: the one held, or a fresh
// one from a refresh taken under the sign-in's lock, the file read again after the
// lock was taken so a refresh another command just made is used, never repeated.
//
// THE FILE IS READ AT EVERY REQUEST: a login made since this command began is
// another person's, perhaps, and stops it; a refresh another command made since is
// this login's, and is used.
func (c *client) token(ctx context.Context) (webauth.Secret, error) {
	fresh, err := loadCredentials(c.dir)
	if err != nil {
		return "", err
	}
	if fresh.Server != c.creds.Server || fresh.LoginID == "" || fresh.LoginID != c.creds.LoginID {
		return "", errors.New("the sign-in changed while this command ran; run it again")
	}
	c.creds = fresh

	if c.now().Add(refreshAhead).Before(c.creds.AccessExpiresAt) {
		return c.creds.AccessToken, nil
	}

	return c.refresh(ctx, "")
}

// refresh replaces the access token under the sign-in's lock. rejected, when set,
// is a token the edge refused although it had not expired (an attach whose
// authorisation ended): it is refreshed whatever its expiry says, unless another
// command already replaced it, whose token is then used.
func (c *client) refresh(ctx context.Context, rejected webauth.Secret) (webauth.Secret, error) {
	unlock, err := lockCredentials(ctx, c.dir)
	if err != nil {
		return "", err
	}
	defer unlock()

	fresh, err := loadCredentials(c.dir)
	if err != nil {
		return "", err
	}
	if fresh.Server != c.creds.Server || fresh.LoginID != c.creds.LoginID {
		return "", errors.New("the sign-in changed while this command ran; run it again")
	}
	c.creds = fresh

	replaced := !rejected.Empty() && c.creds.AccessToken.Reveal() != rejected.Reveal()
	if replaced || (rejected.Empty() && c.now().Add(refreshAhead).Before(c.creds.AccessExpiresAt)) {
		return c.creds.AccessToken, nil
	}

	a, err := postToken(ctx, c.http, c.access, c.creds.Server, url.Values{"grant_type": {"refresh_token"},
		"refresh_token": {c.creds.RefreshToken.Reveal()}, "client_id": {cliClientID},
		"resource": {c.creds.Server + "/api/v1"}})
	if err != nil {
		return "", err
	}

	// ONLY THE CONTROL PLANE'S REFUSAL ENDS THE SIGN-IN: anything else (it could not
	// answer just now) is could-not-tell, and the sign-in is kept to try again.
	switch a.Error {
	case "":
	case "invalid_grant":
		// THE ONE WORD BILLET'S EDGE ENDS A REFRESH WITH: a grant revoked, replaced,
		// spent or expired.
		return "", fmt.Errorf("the sign-in has ended (%s); run `billet ws login` again", a.Error)
	default:
		return "", fmt.Errorf("the control plane could not refresh the sign-in just now (%s); try again", a.Error)
	}

	c.creds.AccessToken, c.creds.RefreshToken = webauth.Secret(a.AccessToken), webauth.Secret(a.RefreshToken)
	c.creds.AccessExpiresAt = c.now().Add(time.Duration(a.ExpiresIn) * time.Second)

	// KEPT BEFORE IT IS USED: the refresh token just spent is gone, and losing its
	// successor would end the sign-in.
	if err := saveCredentials(c.dir, &c.creds); err != nil {
		return "", err
	}

	return c.creds.AccessToken, nil
}

// do sends one API request and decodes a success into out. A refusal is the
// edge's own words; Access's refusal says so.
func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.creds.Server+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+tok.Reveal())
	applyAccess(c.access, req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		return unreached(c.creds.Server, err, req.Header)
	}
	defer resp.Body.Close()

	if accessIntercepted(resp) {
		return errBehindAccess
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("read %s's answer: %w", c.creds.Server, err)
	}
	if len(raw) > maxAnswer {
		return fmt.Errorf("%s's answer exceeds %d bytes; whether anything was recorded is not known", c.creds.Server,
			maxAnswer)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return refusalFrom(resp.StatusCode, raw, req.Header)
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s's answer is not one this billet reads", c.creds.Server)
	}

	return nil
}

// errorBody is the edge's refusal as the API documents it (api.ErrorResponse):
// read here by its shape, so the command line links nothing of the server.
type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// apiError is a refusal the edge answered, in its words.
type apiError struct {
	status        int
	code, message string
}

func (e *apiError) Error() string {
	if e.status == http.StatusUnauthorized {
		return e.message + "; run `billet ws login` again"
	}

	return e.message
}

// refusalFrom is an answer that is not a success: the edge's error body, or its
// status alone when the body is not one or repeats a credential the request sent.
func refusalFrom(status int, raw []byte, sent http.Header) error {
	var body errorBody
	if json.Unmarshal(raw, &body) != nil || body.Error.Message == "" || echoes(body.Error.Message, sent) ||
		echoes(body.Error.Code, sent) {
		return &apiError{status: status, code: "", message: fmt.Sprintf("the control plane answered %d %s", status,
			http.StatusText(status))}
	}

	return &apiError{status: status, code: body.Error.Code, message: body.Error.Message}
}

// echoes says words repeat a credential the request carried: its bearer or an
// Access credential.
func echoes(words string, sent http.Header, body ...string) bool {
	for _, name := range []string{"Authorization", "Cf-Access-Token", "Cf-Access-Client-Secret"} {
		for _, v := range sent.Values(name) {
			v = strings.TrimPrefix(v, "Bearer ")
			if v != "" && strings.Contains(words, v) {
				return true
			}
		}
	}
	for _, v := range body {
		if v != "" && strings.Contains(words, v) {
			return true
		}
	}

	return false
}

// unreached is a request that got no answer, its error shown unless it repeats a
// credential the request carried (a malformed redirect's address, a handshake's
// key), when only that it failed is.
func unreached(server string, err error, sent http.Header, body ...string) error {
	if echoes(err.Error(), sent, body...) {
		return fmt.Errorf("reach %s: the connection failed", server)
	}

	return fmt.Errorf("reach %s: %w", server, err)
}

// wholeAnswer decodes one JSON document that is the whole of body and no more than
// maxAnswer bytes: a first document followed by another, or cut at the bound, is
// no answer to decide from.
func wholeAnswer(body io.Reader, v any) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxAnswer+1))
	if err != nil {
		return err
	}
	if len(raw) > maxAnswer {
		return errors.New("the answer exceeds its bound")
	}

	return json.Unmarshal(raw, v)
}
