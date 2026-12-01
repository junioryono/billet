package ws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

	// THE SIGN-IN CAN BE KEPT BEFORE ANYTHING IS APPROVED: a directory it cannot be
	// written to, or a file in its place that is none, is found now, not once a grant
	// stands with nowhere to put it.
	if err := canKeep(ctx, dir); err != nil {
		return err
	}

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

	// WHOM THE TOKENS ACT FOR IS SAID, or a person could not see a sign-in that is
	// not theirs. An edge that does not say has still made a grant, which is ended.
	if a.Login == "" {
		revokeAnswer(ctx, env, hc, accessCred, origin, &a)

		return fmt.Errorf("%s did not say whom the sign-in acts for; it is older than this command", origin)
	}

	creds.AccessToken, creds.RefreshToken = webauth.Secret(a.AccessToken), webauth.Secret(a.RefreshToken)
	creds.AccessExpiresAt = time.Now().Add(time.Duration(a.ExpiresIn) * time.Second)

	unlock, err := lockCredentials(ctx, dir)
	if err != nil {
		// NOTHING WAS WRITTEN: the grant is this command's alone, and is ended.
		revokeAnswer(ctx, env, hc, accessCred, origin, &a)

		return fmt.Errorf("keep the sign-in: %w", err)
	}
	defer unlock()

	replaced, readErr := loadCredentials(dir)

	if err := saveFile(dir, &creds); err != nil {
		// WHAT THE FILE NOW HOLDS DECIDES, read back, never the write's error alone:
		// a rename done and a sync failed leaves this sign-in in place.
		kept, kerr := loadCredentials(dir)
		switch {
		case kerr == nil && kept.LoginID == creds.LoginID && kept.RefreshToken.Reveal() == creds.RefreshToken.Reveal():
			// IN PLACE BUT NOT PROVED DURABLE: kept, and the sign-in it replaced is
			// left standing too, since a crash could bring its file back.
			fmt.Fprintf(env.Stdout, "Signed in to %s as %s.\n", origin, a.Login)
			fmt.Fprintf(env.Stderr, "the sign-in was kept, but not proved durable (%v); the one it replaced was "+
				"not ended\n", err)

			return nil
		case kerr == nil || errors.Is(kerr, errNotSignedIn):
			// PROVED NOT KEPT: another sign-in's file, or none, is in place. The new
			// grant, held by nobody, is ended.
			revokeAnswer(ctx, env, hc, accessCred, origin, &a)

			return fmt.Errorf("keep the sign-in: %w", err)
		default:
			// COULD NOT TELL: nothing is ended, and the person is told what may stand.
			return fmt.Errorf("keep the sign-in: %w; whether it was kept could not be read (%v), so nothing was "+
				"ended: run `billet ws login` again, and an operator ends what stands with `billet sessions revoke`",
				err, kerr)
		}
	}

	fmt.Fprintf(env.Stdout, "Signed in to %s as %s. `billet ws ls` lists your workspaces.\n", origin, a.Login)

	// THE SIGN-IN THIS ONE REPLACED IS ENDED, or it would stand, counted against
	// its person's approvals, with nothing left that holds it. Only on this server:
	// what this command reads for Access is this server's, and another's sign-in is
	// said to still stand rather than be ended with what was never its.
	switch {
	case readErr == nil && replaced.Server == origin:
		old, err := clientFor(ctx, env, dir, &replaced)
		if err == nil {
			err = old.revoke(ctx)
		}
		if err != nil {
			fmt.Fprintf(env.Stderr, "the sign-in this one replaced could not be ended (%v); an operator ends it "+
				"with `billet sessions revoke`\n", err)
		}
	case readErr == nil:
		fmt.Fprintf(env.Stderr, "the sign-in to %s this one replaced still stands until it expires; an operator "+
			"there ends it with `billet sessions revoke`\n", replaced.Server)
	case !errors.Is(readErr, errNotSignedIn):
		fmt.Fprintf(env.Stderr, "the sign-in this one replaced could not be read (%v), so it was not ended; if it "+
			"still stands, an operator ends it with `billet sessions revoke`\n", readErr)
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
	deliver := func(c caught) {
		select {
		case got <- c:
		default:
		}
	}

	q := url.Values{"response_type": {"code"}, "client_id": {cliClientID}, "redirect_uri": {redirect},
		"code_challenge": {webauth.Challenge(verifier)}, "code_challenge_method": {"S256"},
		"scope": {webauth.ScopeWorkspaces}, "state": {state.Reveal()}, "resource": {origin + "/api/v1"}}
	target := m.AuthorizationURL + "?" + q.Encode()

	// THE BROWSER IS SENT HERE FIRST, never to target: target carries the state and
	// the challenge, and another user of this machine can read a process's
	// arguments. This address names only a key, and is answered once: opened a
	// second time, by whoever read it, it ends the sign-in, which the person then
	// begins again.
	key, err := webauth.NewSecret()
	if err != nil {
		return tokenAnswer{}, errors.New("a sign-in could not be begun: no randomness")
	}
	start := "http://" + ln.Addr().String() + "/start?key=" + url.QueryEscape(key.Reveal())

	var (
		startMu sync.Mutex
		opened  int
		decided bool
	)

	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				// ONLY A BROWSER'S GET SPENDS IT: a HEAD or a probe of the address by
				// whatever opens it is answered and changes nothing.
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					http.Error(w, "billet: GET only", http.StatusMethodNotAllowed)

					return
				}
				if !webauth.SameHash(webauth.HashOf(r.URL.Query().Get("key")), key.Hash()) {
					http.NotFound(w, r)

					return
				}

				startMu.Lock()
				if decided {
					startMu.Unlock()
					http.Error(w, "billet: this sign-in has ended", http.StatusGone)

					return
				}
				opened++
				again := opened > 1
				startMu.Unlock()

				if again {
					http.Error(w, "billet: this sign-in was opened twice; begin it again", http.StatusBadRequest)
					deliver(caught{err: errors.New("the sign-in's address was opened twice, perhaps by another " +
						"program on this machine; begin it again")})

					return
				}

				http.Redirect(w, r, target, http.StatusSeeOther)

				return
			}

			if r.URL.Path != "/callback" {
				http.NotFound(w, r)

				return
			}

			// A QUERY THAT DOES NOT PARSE is not this sign-in's answer, which goes on
			// waiting: nothing is read from what parsed of it.
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil {
				http.Error(w, "billet: this is not the sign-in this command is waiting for", http.StatusBadRequest)

				return
			}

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
			case len(q["error"]) > 1 || len(q["code"]) > 1 || (q.Has("error") && q.Has("code")):
				c.err = errors.New("the control plane could not finish the sign-in just now; begin it again")
			case q.Get("error") == "access_denied":
				c.err = errors.New("the sign-in was declined")
			case q.Get("error") != "":
				// ANY OTHER ERROR IS THE SERVER'S, not the person's answer.
				c.err = errors.New("the control plane could not finish the sign-in just now; begin it again")
			case q.Get("code") == "":
				c.err = errors.New("the sign-in came back with no code")
			default:
				c.code = q.Get("code")
			}

			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			words := "billet: the command has the sign-in's answer; your terminal says how it ended. You can " +
				"close this page.\n"
			status := http.StatusOK
			if c.err != nil {
				status, words = http.StatusBadRequest, "billet: "+c.err.Error()+"\n"
			}
			// THE PAGE IS SENT WHOLE BEFORE THE COMMAND HEARS THE ANSWER, which may close
			// this server at once. A page the browser did not get changes nothing: the
			// code, or the refusal, is the command's already.
			w.Header().Set("Content-Length", strconv.Itoa(len(words)))
			w.WriteHeader(status)
			if _, err := io.WriteString(w, words); err != nil {
				_ = err
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}

			deliver(c)
		})}

	go func() {
		// A SERVER THAT STOPS EARLY ENDS IN THE WAIT BELOW, at its timeout.
		if err := srv.Serve(ln); err != nil {
			_ = err
		}
	}()
	defer func() { _ = srv.Close() }()

	// THE ONE-SHOT ADDRESS, printed as opened: the request it leads to is in neither
	// the opener's arguments nor this command's output. Opened twice it ends the
	// sign-in, which the words say.
	if noBrowser {
		fmt.Fprintf(env.Stdout, "Open this address in a browser on this machine to approve billet's command line "+
			"(it works once):\n\n  %s\n\n", start)
	} else {
		fmt.Fprintf(env.Stdout, "Approve billet's command line in the browser that opens. If none does, open this "+
			"address in a browser on this machine instead (it works once):\n\n  %s\n\n", start)
	}

	if !noBrowser {
		openBrowser(ctx, start)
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

	// OPENED TWICE BY NOW, the code may be another's: whoever read the address
	// first could approve as themselves. The grant is ended and nothing is kept.
	// Closed as it is judged, so no later opening can be answered as though the
	// sign-in were still to be decided.
	startMu.Lock()
	twice := opened > 1
	decided = true
	startMu.Unlock()
	// CLOSED AT THE DECISION, so no browser is answered as though it were still to
	// be made.
	_ = srv.Close()
	if twice {
		revokeAnswer(ctx, env, hc, access, origin, &a)

		return tokenAnswer{}, errors.New("the sign-in's address was opened twice, perhaps by another program " +
			"on this machine; begin it again")
	}

	return a, nil
}

// oauthWord is an error word a command may repeat: one billet's edge answers, or
// nothing of what the server wrote.
func oauthWord(w string) string {
	if oauthWords[w] {
		return w
	}

	return "an error this command does not know"
}

// revokeAnswer ends the grant a token answer holds, through the client and Access
// credential that just got it and under a deadline of its own, since the login's
// may be what ended; one it could not end is said, for an operator to.
func revokeAnswer(ctx context.Context, env cli.Env, hc *http.Client, access *accessCredential, origin string,
	a *tokenAnswer,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	c := &client{creds: credentials{Server: origin, RefreshToken: webauth.Secret(a.RefreshToken)}, http: hc,
		access: access}
	if err := c.revoke(ctx); err != nil {
		fmt.Fprintf(env.Stderr, "the sign-in's grant could not be ended (%v); an operator ends it with "+
			"`billet sessions revoke`\n", err)
	}
}

// saveFile installs a sign-in's file; a test makes it fail where it is told to.
var saveFile = saveCredentials

// canKeep says a sign-in can be kept in dir: its lock taken, nothing but a file
// where the sign-in goes, and a private file made and removed beside it.
func canKeep(ctx context.Context, dir string) error {
	unlock, err := lockCredentials(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()

	// A FILE OR NOTHING; a link is refused, since the sign-in it led to would be
	// read as this one's and ended, and a lookup that fails is could-not-tell.
	path := filepath.Join(dir, credentialsFile)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("whether a sign-in can be kept at %s could not be read: %w", path, err)
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a link; billet ws keeps its sign-in in a file of its own, so remove the link", path)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a file, so a sign-in cannot be kept there", path)
	}

	probe, err := os.CreateTemp(dir, ".ws-*.probe")
	if err != nil {
		return fmt.Errorf("a sign-in cannot be kept in %s: %w", dir, err)
	}
	name := probe.Name()
	closeErr := probe.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("a sign-in cannot be kept in %s: %w", dir, err)
	}
	if closeErr != nil {
		return fmt.Errorf("a sign-in cannot be kept in %s: %w", dir, closeErr)
	}

	return nil
}

// openBrowser asks the desktop to open target. Failing is not an error: the
// address is printed for the person to open.
func openBrowser(ctx context.Context, target string) {
	var name string

	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "linux":
		name = "xdg-open"
	default:
		return
	}

	if err := launch(ctx, name, target); err != nil {
		return
	}
}

// launch starts the desktop's opener on an address; a test is the browser.
var launch = func(ctx context.Context, name, target string) error {
	return exec.CommandContext(ctx, name, target).Start()
}

// deviceWords are the refusals billet's edge gives a device authorization's
// request, as distinct from its polling.
var deviceWords = map[string]bool{
	"invalid_request": true, "unauthorized_client": true, "invalid_scope": true, "invalid_target": true,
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

// String, GoString and LogValue render nothing of the codes an answer holds.
func (deviceAnswer) String() string       { return "[redacted]" }
func (deviceAnswer) GoString() string     { return "[redacted]" }
func (deviceAnswer) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Format renders an answer [redacted] under every verb.
func (deviceAnswer) Format(f fmt.State, _ rune) { writeRedacted(f) }

// MarshalJSON renders nothing of the answer's codes either.
func (deviceAnswer) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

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
	applyAccess(access, req.Header)

	resp, err := hc.Do(req)
	if err != nil {
		return tokenAnswer{}, unreached(origin, err, req.Header)
	}

	var d deviceAnswer
	decodeErr := wholeAnswer(resp.Body, &d)
	intercepted := accessIntercepted(resp)
	_ = resp.Body.Close()

	switch {
	case intercepted:
		return tokenAnswer{}, errBehindAccess
	case resp.StatusCode >= http.StatusInternalServerError:
		return tokenAnswer{}, fmt.Errorf("%s answered %d to a device sign-in; try again", origin, resp.StatusCode)
	case decodeErr != nil:
		return tokenAnswer{}, fmt.Errorf("%s answered %d to a device sign-in, not as one", origin, resp.StatusCode)
	case resp.StatusCode == http.StatusBadRequest && deviceWords[d.Error] && d.DeviceCode == "" && d.UserCode == "":
		return tokenAnswer{}, fmt.Errorf("the control plane refused a device sign-in (%s)", oauthWord(d.Error))
	case resp.StatusCode != http.StatusOK || d.Error != "":
		// ANYTHING ELSE THAT IS NOT A PLAIN ANSWER, an error on a 200 or a refusal
		// beside codes, is could-not-tell.
		return tokenAnswer{}, fmt.Errorf("%s answered %d to a device sign-in; try again", origin, resp.StatusCode)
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
			// THE PERSON'S NO: the edge writes any refusal of its own to issue as
			// another word.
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

	unlock, err := lockCredentials(ctx, dir)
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
		// A FILE THAT IS NOT A WHOLE SIGN-IN is still the person's to forget: one read
		// whole, private and theirs, is revoked with the refresh token that survives
		// in it, and any other goes without the control plane being told.
		left, ok := creds, errors.Is(err, errPartialSignIn) && creds.Server != "" &&
			(creds.RefreshToken != "" || creds.AccessToken != "")
		if !ok {
			fmt.Fprintf(env.Stderr, "the sign-in could not be read (%v), so the control plane was not told to end "+
				"it; an operator ends it with `billet sessions revoke`\n", err)
			if err := removeCredentials(dir); err != nil {
				return fmt.Errorf("forget the sign-in: %w", err)
			}
			fmt.Fprintln(env.Stdout, "Signed out.")

			return nil
		}
		creds = left
	}

	// THE SIGN-IN IS FORGOTTEN HERE WHATEVER THE CONTROL PLANE SAYS: a client that
	// cannot be built (a CA file gone, Access's login expired) is one more way it
	// could not be told.
	c, err := clientFor(ctx, env, dir, &creds)
	if err == nil {
		err = c.revoke(ctx)
	}
	switch {
	case err != nil:
		fmt.Fprintf(env.Stderr, "the control plane could not be told to end this sign-in (%v); an operator ends it "+
			"with `billet sessions revoke`\n", err)
	case creds.RefreshToken == "":
		// AN ACCESS TOKEN A REFRESH REPLACED IS ONE THE CONTROL PLANE NO LONGER KNOWS,
		// and its answer is the same either way.
		fmt.Fprintln(env.Stderr, "only the sign-in's access token was left, so whether its grant ended is not "+
			"known; an operator makes sure with `billet sessions revoke`")
	}

	if err := removeCredentials(dir); err != nil {
		return fmt.Errorf("forget the sign-in: %w", err)
	}

	fmt.Fprintf(env.Stdout, "Signed out of %s.\n", creds.Server)

	return nil
}

// revoke ends the sign-in's grant at the control plane (RFC 7009).
func (c *client) revoke(ctx context.Context) error {
	// THE REFRESH TOKEN ENDS THE WHOLE GRANT; a sign-in that kept only its access
	// token ends the grant with that.
	token := c.creds.RefreshToken
	if token == "" {
		token = c.creds.AccessToken
	}
	form := url.Values{"token": {token.Reveal()}, "client_id": {cliClientID}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.creds.Server+"/oauth/revoke",
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	applyAccess(c.access, req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		return unreached(c.creds.Server, err, req.Header, token.Reveal())
	}
	// BILLET'S EDGE ANSWERS A REVOCATION WITH AN EMPTY 200: a page a proxy served
	// with a 200, blank or not, is no word that the grant ended, and one byte says so.
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1))
	_ = resp.Body.Close()

	switch {
	case accessIntercepted(resp):
		return errBehindAccess
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("it answered %d", resp.StatusCode)
	case readErr != nil || len(raw) != 0:
		return errors.New("it answered with a page that is not the control plane's")
	}

	return nil
}
