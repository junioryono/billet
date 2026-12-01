package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/webauth"
)

// loginTimeout bounds how long a sign-in waits for its person.
const loginTimeout = 10 * time.Minute

// deviceMinInterval is the least a device sign-in waits between polls, whatever the
// control plane says (RFC 8628 3.5: five seconds when it says nothing). A variable
// only so a test need not wait it out.
var deviceMinInterval = 5 * time.Second

// login is `billet ws login`.
func login(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws login", env.Stdout)
	server := fs.String("server", "", "the control plane's address, such as https://billet.example.com (required)")
	device := fs.Bool("device", false, "sign in with a code entered in a browser anywhere, for a host with no "+
		"browser of its own (an SSH session, a workspace)")
	noBrowser := fs.Bool("no-browser", false, "print the address to open rather than opening a browser")
	caFile := fs.String("ca-file", "", "a PEM file of the certificate authority the control plane's edge is "+
		"signed by, when it is not one this system trusts")
	access := fs.String("access", "", "how to pass Cloudflare Access in front of the control plane: cloudflared "+
		"(your own `cloudflared access login`) or service-token")
	accessClientID := fs.String("access-client-id", "", "with --access service-token, the token's client id "+
		"(or set BILLET_ACCESS_CLIENT_ID)")
	accessSecretFile := fs.String("access-secret-file", "", "with --access service-token, a file only you may "+
		"read holding its secret (or set BILLET_ACCESS_CLIENT_SECRET)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	origin, err := normalServer(*server)
	if err != nil {
		return err
	}

	switch *access {
	case accessNone, accessCloudflared:
	case accessServiceToken:
		if *accessClientID == "" && env.Getenv("BILLET_ACCESS_CLIENT_ID") == "" {
			return errors.New("--access service-token needs --access-client-id or BILLET_ACCESS_CLIENT_ID")
		}
	default:
		return fmt.Errorf("--access is cloudflared or service-token, not %q", *access)
	}

	dir, err := credentialsDir(env)
	if err != nil {
		return err
	}

	loginID, err := webauth.NewSessionID()
	if err != nil {
		return errors.New("a sign-in could not be begun: no randomness")
	}

	creds := credentials{Server: origin, LoginID: loginID, CAFile: *caFile, Access: *access,
		AccessClientID: *accessClientID, AccessSecretFile: *accessSecretFile}

	hc, err := httpClient(creds.CAFile)
	if err != nil {
		return err
	}

	accessCred, err := readAccess(ctx, env, &creds)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()

	m, err := discover(ctx, hc, accessCred, origin)
	if err != nil {
		return err
	}

	var a tokenAnswer
	if *device {
		a, err = deviceLogin(ctx, env, hc, accessCred, origin, m)
	} else {
		a, err = loopbackLogin(ctx, env, hc, accessCred, origin, m, *noBrowser)
	}
	if err != nil {
		return err
	}

	creds.AccessToken, creds.RefreshToken = webauth.Secret(a.AccessToken), webauth.Secret(a.RefreshToken)
	creds.AccessExpiresAt = time.Now().Add(time.Duration(a.ExpiresIn) * time.Second)

	unlock, err := lockCredentials(dir)
	if err != nil {
		return err
	}
	defer unlock()

	replaced, readErr := loadCredentials(dir)

	if err := saveCredentials(dir, &creds); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Signed in to %s. `billet ws ls` lists your workspaces.\n", origin)

	// THE SIGN-IN THIS ONE REPLACED IS ENDED, or it would stand, counted against
	// its person's approvals, with nothing left that holds it.
	if readErr == nil {
		old, err := clientFor(ctx, env, dir, &replaced)
		if err == nil {
			err = old.revoke(ctx)
		}
		if err != nil {
			fmt.Fprintf(env.Stderr, "the sign-in this one replaced could not be ended (%v); an operator ends it "+
				"with `billet sessions revoke`\n", err)
		}
	}

	return nil
}

// loopbackLogin is the authorization code flow with PKCE, its code caught on this
// machine's loopback address on a port of its own (RFC 8252): the browser the
// person opens, here, carries the code back.
func loopbackLogin(ctx context.Context, env cli.Env, hc *http.Client, access *accessCredential, origin string,
	m metadata, noBrowser bool,
) (tokenAnswer, error) {
	if m.AuthorizationURL == "" {
		return tokenAnswer{}, fmt.Errorf("%s names no authorization endpoint", origin)
	}

	verifier, err1 := webauth.NewSecret()
	state, err2 := webauth.NewSecret()
	if err1 != nil || err2 != nil {
		return tokenAnswer{}, errors.New("a sign-in could not be begun: no randomness")
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return tokenAnswer{}, fmt.Errorf("listen on this machine's loopback address for the sign-in: %w", err)
	}
	defer ln.Close()

	redirect := "http://" + ln.Addr().String() + "/callback"

	type caught struct {
		code string
		err  error
	}

	got := make(chan caught, 1)

	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/callback" {
				http.NotFound(w, r)

				return
			}

			q := r.URL.Query()

			// NOT THIS SIGN-IN'S: a request without its state (another page on this
			// machine, a stale tab) is refused and the sign-in goes on waiting, so
			// nobody who knows only the port can end it.
			if len(q["state"]) != 1 || !webauth.SameHash(webauth.HashOf(q.Get("state")), state.Hash()) {
				http.Error(w, "billet: this is not the sign-in this command is waiting for", http.StatusBadRequest)

				return
			}

			var c caught

			switch {
			case len(q["iss"]) != 1 || q.Get("iss") != origin:
				c.err = errors.New("the sign-in came back from another server, or did not say which; begin it again")
			case q.Get("error") != "":
				c.err = errors.New("the sign-in was declined")
			case q.Get("code") == "":
				c.err = errors.New("the sign-in came back with no code")
			default:
				c.code = q.Get("code")
			}

			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			words := "billet: signed in. You can close this page.\n"
			if c.err != nil {
				w.WriteHeader(http.StatusBadRequest)
				words = "billet: " + c.err.Error() + "\n"
			}
			// A PAGE THE BROWSER DID NOT GET CHANGES NOTHING: the code, or the refusal,
			// is the command's already.
			if _, err := io.WriteString(w, words); err != nil {
				_ = err
			}

			select {
			case got <- c:
			default:
			}
		})}

	go func() {
		// A SERVER THAT STOPS EARLY ENDS IN THE WAIT BELOW, at its timeout.
		if err := srv.Serve(ln); err != nil {
			_ = err
		}
	}()
	defer func() { _ = srv.Close() }()

	q := url.Values{"response_type": {"code"}, "client_id": {cliClientID}, "redirect_uri": {redirect},
		"code_challenge": {webauth.Challenge(verifier)}, "code_challenge_method": {"S256"},
		"scope": {webauth.ScopeWorkspaces}, "state": {state.Reveal()}, "resource": {origin + "/api/v1"}}
	target := m.AuthorizationURL + "?" + q.Encode()

	fmt.Fprintf(env.Stdout, "Open this address in a browser on this machine to approve billet's command line:\n\n"+
		"  %s\n\n", target)

	if !noBrowser {
		openBrowser(ctx, target)()
	}

	var c caught
	select {
	case c = <-got:
	case <-ctx.Done():
		return tokenAnswer{}, errors.New("the sign-in was not approved in time; begin it again")
	}

	if c.err != nil {
		return tokenAnswer{}, c.err
	}

	a, err := postToken(ctx, hc, access, origin, url.Values{"grant_type": {"authorization_code"},
		"code": {c.code}, "redirect_uri": {redirect}, "client_id": {cliClientID},
		"code_verifier": {verifier.Reveal()}, "resource": {origin + "/api/v1"}})
	if err != nil {
		return tokenAnswer{}, err
	}
	if a.Error != "" {
		return tokenAnswer{}, fmt.Errorf("the control plane refused the sign-in (%s)", a.Error)
	}

	return a, nil
}

// openBrowser asks the desktop to open target, and answers what removes what it
// left behind. Failing is not an error: the address is printed for the person to
// open.
//
// NOT IN ARGV: the address carries the sign-in's state and challenge, and another
// user of this machine can read a process's arguments. The browser is handed a
// page in a directory of this user's alone that sends it on.
func openBrowser(ctx context.Context, target string) func() {
	var name string

	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "linux":
		name = "xdg-open"
	default:
		return func() {}
	}

	page, done, err := launchPage(target)
	if err != nil {
		return func() {}
	}

	if err := launch(ctx, name, page); err != nil {
		return done
	}

	return done
}

// launch starts the desktop's opener on a file; a test sees what it was given.
var launch = func(ctx context.Context, name, file string) error {
	return exec.CommandContext(ctx, name, file).Start()
}

// launchPage writes a page that sends a browser to target, in a new directory
// only this user may read, and answers its path and what removes it.
func launchPage(target string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "billet-ws-login-")
	if err != nil {
		return "", nil, err
	}
	done := func() { _ = os.RemoveAll(dir) }

	escaped := html.EscapeString(target)
	page := filepath.Join(dir, "login.html")
	body := "<!doctype html><meta charset=\"utf-8\"><meta http-equiv=\"refresh\" content=\"0;url=" + escaped +
		"\"><title>billet</title><a href=\"" + escaped + "\">Approve billet's command line</a>\n"
	if err := os.WriteFile(page, []byte(body), 0o600); err != nil {
		done()

		return "", nil, err
	}

	return page, done, nil
}

// deviceAnswer is the device authorization endpoint's answer.
type deviceAnswer struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
	Error                   string `json:"error"`
	Description             string `json:"error_description"`
}

// deviceLogin is the device authorization grant (RFC 8628): a code the person
// enters in a browser anywhere, and polling until they approve it.
func deviceLogin(ctx context.Context, env cli.Env, hc *http.Client, access *accessCredential, origin string,
	m metadata,
) (tokenAnswer, error) {
	if m.DeviceAuthorization == "" {
		return tokenAnswer{}, fmt.Errorf("%s offers no device sign-in", origin)
	}

	form := url.Values{"client_id": {cliClientID}, "scope": {webauth.ScopeWorkspaces},
		"resource": {origin + "/api/v1"}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.DeviceAuthorization,
		strings.NewReader(form.Encode()))
	if err != nil {
		return tokenAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	access.apply(req.Header)

	resp, err := hc.Do(req)
	if err != nil {
		return tokenAnswer{}, fmt.Errorf("reach %s: %w", origin, err)
	}

	var d deviceAnswer
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&d)
	intercepted := accessIntercepted(resp)
	_ = resp.Body.Close()

	switch {
	case intercepted:
		return tokenAnswer{}, errBehindAccess
	case decodeErr != nil:
		return tokenAnswer{}, fmt.Errorf("%s answered %d to a device sign-in, not as one", origin, resp.StatusCode)
	case d.Error != "":
		return tokenAnswer{}, fmt.Errorf("the control plane refused a device sign-in (%s): %s", d.Error, d.Description)
	case d.DeviceCode == "" || d.UserCode == "" || !strings.HasPrefix(d.VerificationURI, origin+"/"):
		return tokenAnswer{}, fmt.Errorf("%s's device sign-in answered without a code or on another origin", origin)
	}

	fmt.Fprintf(env.Stdout, "In a browser anywhere, open\n\n  %s\n\nsign in, and enter the code\n\n  %s\n\n"+
		"Approve it only if you started it here, just now. Waiting...\n", d.VerificationURI, d.UserCode)

	interval := max(time.Duration(d.Interval)*time.Second, deviceMinInterval)

	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()

			return tokenAnswer{}, errors.New("the code was not approved in time; begin the sign-in again")
		case <-timer.C:
		}

		a, err := postToken(ctx, hc, access, origin, url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {d.DeviceCode},
			"client_id": {cliClientID}})
		if err != nil {
			return tokenAnswer{}, err
		}

		switch a.Error {
		case "":
			return a, nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return tokenAnswer{}, errors.New("the sign-in was declined")
		case "expired_token":
			return tokenAnswer{}, errors.New("the code expired before it was approved; begin the sign-in again")
		default:
			return tokenAnswer{}, fmt.Errorf("the control plane refused the device sign-in (%s)", a.Error)
		}
	}
}

// logout is `billet ws logout`: the grant revoked at the control plane, then the
// sign-in forgotten here, all under the sign-in's lock, so a login or a refresh
// running at once neither loses its new tokens nor writes back revoked ones. A
// revocation that cannot be made is said, and the sign-in is forgotten anyway.
func logout(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws logout", env.Stdout)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	dir, err := credentialsDir(env)
	if err != nil {
		return err
	}

	unlock, err := lockCredentials(dir)
	if err != nil {
		return err
	}
	defer unlock()

	creds, err := loadCredentials(dir)
	if errors.Is(err, errNotSignedIn) {
		fmt.Fprintln(env.Stdout, "Not signed in.")

		return nil
	}
	if err != nil {
		return err
	}

	// THE SIGN-IN IS FORGOTTEN HERE WHATEVER THE CONTROL PLANE SAYS: a client that
	// cannot be built (a CA file gone, Access's login expired) is one more way it
	// could not be told.
	c, err := clientFor(ctx, env, dir, &creds)
	if err == nil {
		err = c.revoke(ctx)
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "the control plane could not be told to end this sign-in (%v); an operator ends it "+
			"with `billet sessions revoke`\n", err)
	}

	if err := removeCredentials(dir); err != nil {
		return fmt.Errorf("forget the sign-in: %w", err)
	}

	fmt.Fprintf(env.Stdout, "Signed out of %s.\n", creds.Server)

	return nil
}

// revoke ends the sign-in's grant at the control plane (RFC 7009).
func (c *client) revoke(ctx context.Context) error {
	form := url.Values{"token": {c.creds.RefreshToken.Reveal()}, "client_id": {cliClientID}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.creds.Server+"/oauth/revoke",
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.access.apply(req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()

	switch {
	case accessIntercepted(resp):
		return errBehindAccess
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("it answered %d", resp.StatusCode)
	}

	return nil
}
