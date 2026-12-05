package ws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
	"github.com/junioryono/billet/internal/workspace"
)

// fakeEdge is the control plane's edge as the command reaches it: its
// authorisation server and the workspace routes, scripted and counted.
type fakeEdge struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	challenge string
	refreshes int
	refresh   string
	access    string
	pending   int
	slowDowns int
	// interval is what the device grant tells the command to wait between polls,
	// and polls when each poll came.
	interval int
	polls    []time.Time
	revoked  []string
	headers  []http.Header
	// accessGate, when set, is what Cloudflare Access answers a request without
	// the credential it wants.
	accessGate func(http.Header) bool
	// wrongState, when set, sends the browser back with another state; noIss
	// without the issuer.
	wrongState, noIss bool
	// proxied, when set, answers every refresh as a proxy in front of the edge
	// would: a 502 with a body of its own; failing, a 503 whose body names an
	// OAuth error all the same; deviceFailing does that to a device sign-in.
	proxied, failing, deviceFailing bool
	// onExchange, when set, runs as a code is exchanged, before the answer;
	// exchangeGate, when set, holds every exchange until it is closed.
	onExchange   func()
	exchangeGate chan struct{}
	// exchanging, when set, is signalled as a held exchange begins.
	exchanging chan struct{}
	// namesNobody leaves billet_login out of every token answer; loginValue, when
	// set, is what it says instead of "octocat". callbackError, when set, is the
	// error the browser is sent back with in place of a code.
	namesNobody   bool
	loginValue    any
	callbackError string
	// limited, when set, answers every refresh 429 naming invalid_grant all the
	// same; deviceRefused refuses a device sign-in with a description that echoes;
	// clientRefused answers every refresh 401 naming invalid_client; nullList
	// answers a list with no array. deviceAsked counts device requests.
	limited, deviceRefused, clientRefused, nullList bool
	// answerID, when set, is the workspace a suspend or a read is answered with;
	// deviceStatus and deviceBody, when set, are the device endpoint's answer.
	answerID string
	// pollID, when set, is the workspace a read is answered with, in the state
	// suspended; createAnswer a create's answer; trailing answers a refresh with an
	// invalid_grant and a second document after it; revokePage answers a revocation
	// with a page. reads and creates count those requests.
	pollID       string
	createAnswer *apiwire.WorkspaceResponse
	// created is the last create's body as the edge read it.
	created        apiwire.CreateWorkspaceRequest
	trailing       bool
	revokePage     bool
	revokeBlank    bool
	padRead        bool
	reads, creates int
	// readState and readStorage, when set, are what a read answers a workspace's state
	// and storage with; readStates, when set, the states successive reads answer, the
	// last kept, each with readRequest.
	readState, readStorage string
	readStates             []string
	readRequest            string
	// readRemovalRefusal is what a read answers the last removal's refusal with, and
	// readRecovery why a start was ended.
	readRemovalRefusal string
	readRecovery       string
	// removalGuarded is whether a removal's answer says it is carried out only on a saved
	// checkout.
	removalGuarded bool
	// removalRefusedAlready, when set, is the refusal a removal's answer already carries.
	removalRefusedAlready string
	// clientStatus, when set, is the status clientRefused answers with.
	clientStatus int
	deviceStatus int
	deviceBody   map[string]any
	deviceAsked  int
	// shared is the last share's body as the edge read it, and unshared the last
	// revocation's query; shareLogin and shareRole, when set, are the login and role a
	// share's answer names instead of the ones asked (#1322).
	shared     apiwire.ShareRequest
	unshared   string
	shareLogin string
	shareRole  string
	// started is the last agent's start's body as the edge read it, startAnswer what it answers
	// (#1462); readAgent, when set, is the agent a read shows.
	started     apiwire.StartAgentRequest
	startedFor  string
	startAnswer apiwire.StartAgentResponse
	readAgent   *apiwire.AgentState
	// startRaw, when set, is the start's answer as written; readRefused, when set, is the status a
	// read is refused with once a start was asked.
	startRaw    string
	readRefused int
	// readByAccess has Cloudflare Access refuse a read in the edge's place, once a start was asked.
	readByAccess bool
}

func newFakeEdge(t *testing.T) *fakeEdge {
	t.Helper()

	e := &fakeEdge{t: t, access: "bat_first", refresh: "brt_first"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		o := e.srv.URL
		writeJSON(w, http.StatusOK, map[string]string{"issuer": o, "authorization_endpoint": o + "/oauth/authorize",
			"token_endpoint": o + "/oauth/token", "revocation_endpoint": o + "/oauth/revoke",
			"device_authorization_endpoint": o + "/oauth/device_authorization"})
	})
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		e.mu.Lock()
		e.challenge = q.Get("code_challenge")
		state := q.Get("state")
		if e.wrongState {
			state = "another"
		}
		e.mu.Unlock()
		if q.Get("client_id") != cliClientID || q.Get("resource") != e.srv.URL+"/api/v1" {
			http.Error(w, "bad request", http.StatusBadRequest)

			return
		}
		back := q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(state)
		e.mu.Lock()
		if e.callbackError != "" {
			back = q.Get("redirect_uri") + "?error=" + url.QueryEscape(e.callbackError) + "&state=" +
				url.QueryEscape(state)
		}
		if !e.noIss {
			back += "&iss=" + url.QueryEscape(e.srv.URL)
		}
		e.mu.Unlock()
		http.Redirect(w, r, back, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /oauth/token", e.token)
	mux.HandleFunc("POST /oauth/device_authorization", func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.PostForm.Get("client_id") != cliClientID ||
			r.PostForm.Get("resource") != e.srv.URL+"/api/v1" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unauthorized_client"})

			return
		}
		e.mu.Lock()
		e.deviceAsked++
		interval, failing, refused := e.interval, e.deviceFailing, e.deviceRefused
		status, body := e.deviceStatus, e.deviceBody
		e.mu.Unlock()
		if body != nil {
			writeJSON(w, status, body)

			return
		}
		if refused {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "made_up_word",
				"error_description": "echoed-sekrit"})

			return
		}
		if failing {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "access_denied",
				"device_code": "bdc_x", "user_code": "BCDF-GHJK", "verification_uri": e.srv.URL + "/oauth/device"})

			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"device_code": "bdc_x", "user_code": "BCDF-GHJK",
			"verification_uri": e.srv.URL + "/oauth/device", "interval": interval, "expires_in": 600})
	})
	mux.HandleFunc("POST /oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.PostForm.Get("client_id") != cliClientID {
			http.Error(w, "bad request", http.StatusBadRequest)

			return
		}
		e.mu.Lock()
		e.revoked = append(e.revoked, r.PostForm.Get("token"))
		page, blank := e.revokePage, e.revokeBlank
		e.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if blank {
			if _, err := io.WriteString(w, strings.Repeat(" ", 2048)+"<html>sign in</html>"); err != nil {
				return
			}
		}
		if page {
			if _, err := io.WriteString(w, "<html>sign in to the proxy</html>"); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		e.mu.Lock()
		null := e.nullList
		e.mu.Unlock()
		if null {
			writeJSON(w, http.StatusOK, map[string]any{"workspaces": nil})

			return
		}
		writeJSON(w, http.StatusOK, apiwire.WorkspaceList{Workspaces: []apiwire.WorkspaceResponse{
			{ID: strings.Repeat("1", 32), Name: "feature-one", Repository: "acme/api", State: "running"}}})
	})
	mux.HandleFunc("GET /api/v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		e.mu.Lock()
		id, poll, pad := e.answerID, e.pollID, e.padRead
		readState, readStorage, readRequest := e.readState, e.readStorage, e.readRequest
		removalRefusal, recovery := e.readRemovalRefusal, e.readRecovery
		if len(e.readStates) > 0 {
			readState = e.readStates[0]
			if len(e.readStates) > 1 {
				e.readStates = e.readStates[1:]
			}
		}
		e.reads++
		e.mu.Unlock()
		if pad {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"id":"`+r.PathValue("id")+`","name":"x","state":"suspended"}`+
				strings.Repeat(" ", maxAnswer)+"{}"); err != nil {
				return
			}

			return
		}
		state := "running"
		switch {
		case poll != "":
			id, state = poll, "suspended"
		case id == "":
			id = r.PathValue("id")
		}
		if readState != "" {
			state = readState
		}
		e.mu.Lock()
		agent, refused := e.readAgent, e.readRefused != 0 && e.startedFor != ""
		status, byAccess := e.readRefused, e.readByAccess && e.startedFor != ""
		e.mu.Unlock()
		if byAccess {
			w.Header().Set("Cf-Access-Error", "access.denied")
			w.WriteHeader(http.StatusForbidden)

			return
		}
		if refused {
			writeJSON(w, status, map[string]any{"error": map[string]string{"code": "not_found",
				"message": "no such workspace"}})

			return
		}
		writeJSON(w, http.StatusOK, apiwire.WorkspaceResponse{ID: id, Name: "feature-one", State: state,
			Storage: readStorage, Request: readRequest, RemovalRefusal: removalRefusal, Recovery: recovery,
			Agent: agent})
	})
	mux.HandleFunc("POST /api/v1/workspaces/{id}/agent/start", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		var body apiwire.StartAgentRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "unreadable", http.StatusBadRequest)

			return
		}
		e.mu.Lock()
		e.started, e.startedFor = body, r.PathValue("id")
		answer, raw := e.startAnswer, e.startRaw
		e.mu.Unlock()
		if raw != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			if _, err := io.WriteString(w, raw); err != nil {
				e.t.Errorf("write the start's answer: %v", err)
			}

			return
		}
		writeJSON(w, http.StatusAccepted, answer)
	})
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		e.mu.Lock()
		guarded, refusedAlready := e.removalGuarded, e.removalRefusedAlready
		e.mu.Unlock()
		if refusedAlready != "" {
			writeJSON(w, http.StatusAccepted, apiwire.WorkspaceResponse{ID: r.PathValue("id"), Name: "feature-one",
				State: "running", RemovalRefusal: refusedAlready})

			return
		}
		writeJSON(w, http.StatusAccepted, apiwire.WorkspaceResponse{ID: r.PathValue("id"), Name: "feature-one",
			State: "destroying", Request: "destroy", RemovalGuarded: guarded})
	})
	mux.HandleFunc("POST /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		var body apiwire.CreateWorkspaceRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "unreadable", http.StatusBadRequest)

			return
		}
		e.mu.Lock()
		e.creates++
		e.created = body
		answer := e.createAnswer
		e.mu.Unlock()
		if answer == nil {
			writeJSON(w, http.StatusAccepted, map[string]any{})

			return
		}
		writeJSON(w, http.StatusAccepted, answer)
	})
	mux.HandleFunc("POST /api/v1/workspaces/{id}/suspend", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		e.mu.Lock()
		id := e.answerID
		e.mu.Unlock()
		switch id {
		case "":
			id = r.PathValue("id")
		case "none":
			id = ""
		}
		writeJSON(w, http.StatusAccepted, apiwire.WorkspaceResponse{ID: id, Name: "feature-one", State: "running",
			Request: "suspend"})
	})
	mux.HandleFunc("PUT /api/v1/workspaces/{id}/shares", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		var body apiwire.ShareRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "unreadable", http.StatusBadRequest)

			return
		}
		e.mu.Lock()
		e.shared = body
		login, role := e.shareLogin, e.shareRole
		e.mu.Unlock()
		if login == "" {
			login = body.Login
		}
		if role == "" {
			role = body.Role
		}
		share := apiwire.WorkspaceShare{Grantee: apiwire.GranteePerson, Login: login, GitHubID: 2002, Role: role}
		if body.Writers {
			share = apiwire.WorkspaceShare{Grantee: apiwire.GranteeWriters, Role: role}
		}
		writeJSON(w, http.StatusOK, apiwire.ShareResponse{Workspace: r.PathValue("id"), Share: share,
			Notice: workspace.ShareNotice})
	})
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}/shares", func(w http.ResponseWriter, r *http.Request) {
		if !e.authorised(w, r) {
			return
		}
		e.mu.Lock()
		e.unshared = r.URL.RawQuery
		e.mu.Unlock()
		share := apiwire.WorkspaceShare{Grantee: apiwire.GranteePerson, Login: r.URL.Query().Get("login"),
			GitHubID: 2002, Role: "viewer"}
		if r.URL.Query().Get("writers") == "true" {
			share = apiwire.WorkspaceShare{Grantee: apiwire.GranteeWriters, Role: "viewer"}
		}
		writeJSON(w, http.StatusOK, apiwire.ShareResponse{Workspace: r.PathValue("id"), Share: share, Revoked: true})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found",
			"message": apiwire.NoSuchRoute}})
	})

	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.headers = append(e.headers, r.Header.Clone())
		gate := e.accessGate
		e.mu.Unlock()
		// THE BROWSER'S LEG PASSES ACCESS AS ANY PAGE DOES, with the person's own
		// Access cookie; only the command's own requests carry its credential.
		if gate != nil && r.URL.Path != "/oauth/authorize" && !gate(r.Header) {
			http.Redirect(w, r, "https://team.cloudflareaccess.com/cdn-cgi/access/login", http.StatusFound)

			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(e.srv.Close)

	return e
}

// refreshCount, revokedTokens and pollTimes are what the handlers recorded, read
// under the lock they were written under.
func (e *fakeEdge) refreshCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.refreshes
}

func (e *fakeEdge) revokedTokens() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return append([]string(nil), e.revoked...)
}

func (e *fakeEdge) pollTimes() []time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()

	return append([]time.Time(nil), e.polls...)
}

func (e *fakeEdge) authorised(w http.ResponseWriter, r *http.Request) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+e.access {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "unauthenticated",
			"message": "the bearer token is not one this control plane minted"}})

		return false
	}

	return true
}

func (e *fakeEdge) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)

		return
	}
	f := r.PostForm

	e.mu.Lock()
	gate, entered := e.exchangeGate, e.exchanging
	e.mu.Unlock()
	if gate != nil && f.Get("grant_type") == "authorization_code" {
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if f.Get("client_id") != cliClientID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client"})

		return
	}

	switch f.Get("grant_type") {
	case "authorization_code":
		if e.onExchange != nil {
			e.onExchange()
		}
		if f.Get("code") != "the-code" ||
			webauth.Challenge(webauth.Secret(f.Get("code_verifier"))) != e.challenge {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})

			return
		}
	case "refresh_token":
		if e.trailing {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if _, err := io.WriteString(w, `{"error":"invalid_grant"}{"access_token":"x"}`); err != nil {
				return
			}

			return
		}
		if e.proxied {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": "bad gateway"})

			return
		}
		if e.failing {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "invalid_grant"})

			return
		}
		if e.limited {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "invalid_grant"})

			return
		}
		if e.clientRefused {
			writeJSON(w, cmp.Or(e.clientStatus, http.StatusUnauthorized), map[string]string{"error": "invalid_client"})

			return
		}
		if f.Get("refresh_token") != e.refresh || f.Get("resource") != e.srv.URL+"/api/v1" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})

			return
		}
		e.refreshes++
		e.access, e.refresh = fmt.Sprintf("bat_%d", e.refreshes), fmt.Sprintf("brt_%d", e.refreshes)
	case "urn:ietf:params:oauth:grant-type:device_code":
		e.polls = append(e.polls, time.Now())
		switch {
		case f.Get("device_code") != "bdc_x":
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expired_token"})

			return
		case e.pending > 0:
			e.pending--
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "authorization_pending"})

			return
		case e.slowDowns > 0:
			e.slowDowns--
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "slow_down"})

			return
		}
	}

	answer := map[string]any{"access_token": e.access, "refresh_token": e.refresh, "expires_in": 3600,
		"token_type": "Bearer", "billet_login": "octocat"}
	if e.namesNobody {
		delete(answer, "billet_login")
	}
	if e.loginValue != nil {
		answer["billet_login"] = e.loginValue
	}
	writeJSON(w, http.StatusOK, answer)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		_ = err
	}
}

// testEnv is an env whose configuration directory is a test's own.
func testEnv(t *testing.T, out io.Writer, extra map[string]string) cli.Env {
	t.Helper()

	dir := t.TempDir()

	return cli.Env{Stdout: out, Stderr: out, Stdin: strings.NewReader(""), Getenv: func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		if k == "BILLET_WS_CONFIG_DIR" {
			return dir
		}

		return ""
	}}
}

// configDir is where env keeps the sign-in.
func configDir(t *testing.T, env cli.Env) string {
	t.Helper()

	dir, err := credentialsDir(env)
	if err != nil {
		t.Fatal(err)
	}

	return dir
}

// syncBuffer is a buffer a command writes to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

var startURL = regexp.MustCompile(`http://127\.0\.0\.1:\d+/start\?key=\S+`)

// openStart opens a login's one-shot address as a browser would, once, and
// answers the authorization request it sends the browser on to.
func openStart(t *testing.T, start string) string {
	t.Helper()

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := noFollow.Get(start) //nolint:noctx // a test's browser
	if err != nil {
		t.Fatalf("open the login's address: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the login's address answered %d", resp.StatusCode)
	}

	return resp.Header.Get("Location")
}

// browse plays the person's browser: it opens the address login printed and
// follows the edge's redirect back to the command's loopback.
// waitForAddress is the address a login printed for the browser.
func waitForAddress(t *testing.T, out *syncBuffer) string {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	var target string
	for target == "" {
		if time.Now().After(deadline) {
			t.Fatalf("login printed no address: %s", out.String())
		}
		target = startURL.FindString(out.String())
		time.Sleep(10 * time.Millisecond)
	}

	return openStart(t, target)
}

func browse(t *testing.T, out *syncBuffer) {
	t.Helper()

	target := waitForAddress(t, out)
	resp, err := http.Get(target) //nolint:noctx // a test's browser
	if err != nil {
		t.Fatalf("the browser: %v", err)
	}
	_ = resp.Body.Close()
}

func loginWith(t *testing.T, e *fakeEdge, env cli.Env, out *syncBuffer, args ...string) error {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), env, append([]string{"login", "--server", e.srv.URL, "--no-browser"}, args...))
	}()
	browse(t, out)

	return <-done
}

// A SIGN-IN IS THE CODE FLOW WITH PKCE ON THIS MACHINE'S LOOPBACK, AND ITS TOKENS
// ARE KEPT FOR THE PERSON ALONE: the code is exchanged with the verifier its
// challenge was made from, the file is 0600, and a command then reaches the API
// with the token.
func TestASignInKeepsItsTokensForThePersonAlone(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := loginWith(t, e, env, out); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	dir := configDir(t, env)
	info, err := os.Stat(filepath.Join(dir, credentialsFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the sign-in file: %v, %v", info, err)
	}
	creds, err := loadCredentials(dir)
	if err != nil || creds.AccessToken.Reveal() != "bat_first" || creds.Server != e.srv.URL {
		t.Fatalf("the sign-in kept %+v, %v", creds, err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v", creds, creds), "bat_first") {
		t.Error("the sign-in renders its token")
	}

	var listed bytes.Buffer
	lenv := env
	lenv.Stdout = &listed
	if err := Run(t.Context(), lenv, []string{"ls"}); err != nil || !strings.Contains(listed.String(), "feature-one") {
		t.Errorf("ls: %v\n%s", err, listed.String())
	}
}

// A CALLBACK THAT IS NOT THE SIGN-IN'S IS REFUSED AND THE SIGN-IN GOES ON: a page
// on this machine that knows only the port cannot end it, and the browser coming
// back with the right state, to the same listener, still signs the command in.
func TestACallbackThatIsNotTheSignInsIsIgnored(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.wrongState = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--no-browser"}) }()

	target := waitForAddress(t, out)
	resp, err := http.Get(target) //nolint:noctx // a test's browser
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a callback with another state answered %d", resp.StatusCode)
	}

	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	back := q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(q.Get("state")) + "&iss=" +
		url.QueryEscape(e.srv.URL)
	resp, err = http.Get(back) //nolint:noctx // a test's browser
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the sign-in's own callback answered %d", resp.StatusCode)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the login after a stray callback: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the login did not end on its own callback")
	}
	creds, err := loadCredentials(configDir(t, env))
	if err != nil || creds.AccessToken.Reveal() != "bat_first" {
		t.Errorf("the sign-in kept %+v, %v", creds, err)
	}
}

// A CALLBACK THAT DOES NOT SAY WHICH SERVER IT CAME FROM IS REFUSED, and nothing
// is kept.
func TestACallbackWithoutTheIssuerIsRefused(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.noIss = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	err := loginWith(t, e, env, out)
	if err == nil || !strings.Contains(err.Error(), "did not say which") {
		t.Errorf("a callback without the issuer: %v", err)
	}
	if _, err := loadCredentials(configDir(t, env)); !errors.Is(err, errNotSignedIn) {
		t.Errorf("a refused sign-in kept %v", err)
	}
}

// A DEVICE SIGN-IN POLLS UNTIL ITS PERSON APPROVES, NO FASTER THAN IT IS TOLD, AND
// SLOWS DOWN WHEN TOLD.
func TestADeviceSignInPollsUntilApproved(t *testing.T) { //nolint:paralleltest // it shortens the poll floor
	was := deviceMinInterval
	deviceMinInterval = 10 * time.Millisecond
	t.Cleanup(func() { deviceMinInterval = was })

	e := newFakeEdge(t)
	e.pending, e.slowDowns, e.interval = 1, 1, 1
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--device"}); err != nil {
		t.Fatalf("a device login: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "BCDF-GHJK") || !strings.Contains(out.String(), "/oauth/device") {
		t.Errorf("the code was not shown: %s", out)
	}

	// pending at the first poll, slow_down at the second, the tokens at the third.
	if len(e.pollTimes()) != 3 {
		t.Fatalf("%d polls", len(e.pollTimes()))
	}
	if gap := e.pollTimes()[1].Sub(e.pollTimes()[0]); gap < time.Second {
		t.Errorf("the second poll came %s after the first; the edge said to wait a second", gap)
	}
	if gap := e.pollTimes()[2].Sub(e.pollTimes()[1]); gap < 6*time.Second {
		t.Errorf("the poll after slow_down came %s later; it should wait five seconds more", gap)
	}
}

// TWO COMMANDS AT ONCE SPEND ONE REFRESH TOKEN ONCE: the second reads the token the
// first one's refresh kept, under the lock, so the control plane never sees a
// replaced refresh token again and never ends the sign-in.
func TestCommandsAtOnceRefreshOnce(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_stale",
		AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Go(func() { errs <- Run(t.Context(), env, []string{"ls"}) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a command: %v", err)
		}
	}
	if e.refreshCount() != 1 {
		t.Errorf("six commands refreshed %d times", e.refreshCount())
	}
}

// A SERVICE TOKEN TRAVELS ON EVERY REQUEST BESIDE BILLET'S TOKEN, from the
// environment, and its secret is never printed; a secret file others may read is
// refused.
func TestAServiceTokenTravelsOnEveryRequest(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.accessGate = func(h http.Header) bool {
		return h.Get("Cf-Access-Client-Id") == "svc.access" && h.Get("Cf-Access-Client-Secret") == "the-secret"
	}
	out := &syncBuffer{}
	env := testEnv(t, out, map[string]string{"BILLET_ACCESS_CLIENT_ID": "svc.access",
		"BILLET_ACCESS_CLIENT_SECRET": "the-secret"})

	if err := loginWith(t, e, env, out, "--access", "service-token"); err != nil {
		t.Fatalf("login through Access: %v\n%s", err, out)
	}
	if err := Run(t.Context(), env, []string{"ls"}); err != nil {
		t.Fatalf("ls through Access: %v", err)
	}
	if strings.Contains(out.String(), "the-secret") {
		t.Error("the Access secret was printed")
	}
	dir := configDir(t, env)
	if body, err := os.ReadFile(filepath.Join(dir, credentialsFile)); err != nil || bytes.Contains(body, []byte("the-secret")) {
		t.Errorf("the Access secret was kept, or the sign-in could not be read: %v", err)
	}

	noSecret := testEnv(t, io.Discard, map[string]string{"BILLET_ACCESS_CLIENT_ID": "svc.access"})
	if err := Run(t.Context(), noSecret, []string{"login", "--server", e.srv.URL, "--access", "service-token"}); err == nil ||
		!strings.Contains(err.Error(), "needs its secret") {
		t.Errorf("a service token with no secret: %v", err)
	}

	loose := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(loose, []byte("the-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := serviceSecret(testEnv(t, io.Discard, nil), loose); err == nil ||
		!strings.Contains(err.Error(), "may be read by others") {
		t.Errorf("a secret file others may read: %v", err)
	}
}

// AN EDGE BEHIND ACCESS THAT REFUSES THE REQUEST IS SAID TO BE, never read as
// billet's refusal.
func TestAccesssRefusalIsSaidToBeAccesss(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.accessGate = func(http.Header) bool { return false }
	err := Run(t.Context(), testEnv(t, io.Discard, nil), []string{"login", "--server", e.srv.URL, "--no-browser"})
	if !errors.Is(err, errBehindAccess) {
		t.Errorf("a login Access refused: %v", err)
	}
}

// CLOUDFLARED'S TOKEN IS ASKED FOR THE SERVER ALONE AND SENT AS ACCESS'S TOKEN.
func TestCloudflaredsTokenIsSent(t *testing.T) {
	t.Parallel()

	stub := filepath.Join(t.TempDir(), "cloudflared")
	script := "#!/bin/sh\n[ \"$1 $2\" = \"access token\" ] || exit 2\necho \"$3\" > \"$0.args\"\necho eyJ.eyJ.sig\n"
	if err := forkSafeWriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	e := newFakeEdge(t)
	e.accessGate = func(h http.Header) bool { return h.Get("Cf-Access-Token") == "eyJ.eyJ.sig" }
	out := &syncBuffer{}
	env := testEnv(t, out, map[string]string{"BILLET_CLOUDFLARED": stub})

	if err := loginWith(t, e, env, out, "--access", "cloudflared"); err != nil {
		t.Fatalf("login with cloudflared: %v\n%s", err, out)
	}
	args, err := os.ReadFile(stub + ".args")
	if err != nil || strings.TrimSpace(string(args)) != "-app="+e.srv.URL {
		t.Errorf("cloudflared was asked %q, %v", args, err)
	}
}

// ATTACH TO AN EDGE THAT OFFERS NONE SAYS SO, rather than reading as a workspace
// that does not exist.
func TestAttachToAnEdgeWithoutItSaysSo(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := Run(ctx, env, []string{"attach", strings.Repeat("1", 32)}); !errors.Is(err, errNotOffered) {
		t.Errorf("attach to an edge without it: %v", err)
	}
}

// A SIGN-IN FILE OTHERS MAY READ IS NOT USED.
func TestASignInOthersMayReadIsNotUsed(t *testing.T) {
	t.Parallel()

	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: "https://billet.example.com", LoginID: "one", AccessToken: "bat_x",
		RefreshToken: "brt_x"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, credentialsFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"ls"}); err == nil || !strings.Contains(err.Error(), "may be read by others") {
		t.Errorf("ls with a sign-in others may read: %v", err)
	}
}

// A SERVICE TOKEN'S SECRET FILE IS READ AT EVERY COMMAND, never kept: login and ls
// both send it from the file the login named.
func TestAServiceTokensSecretFileIsReadAtEveryCommand(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("from-the-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e := newFakeEdge(t)
	e.accessGate = func(h http.Header) bool {
		return h.Get("Cf-Access-Client-Id") == "svc.access" && h.Get("Cf-Access-Client-Secret") == "from-the-file"
	}
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := loginWith(t, e, env, out, "--access", "service-token", "--access-client-id", "svc.access",
		"--access-secret-file", secret); err != nil {
		t.Fatalf("login with a secret file: %v\n%s", err, out)
	}
	if err := Run(t.Context(), env, []string{"ls"}); err != nil {
		t.Fatalf("ls with the secret file: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(configDir(t, env), credentialsFile)); err != nil ||
		bytes.Contains(body, []byte("from-the-file")) {
		t.Errorf("the secret was kept, or the sign-in could not be read: %v", err)
	}
}

// LOGOUT REVOKES THE GRANT, THEN FORGETS THE SIGN-IN.
func TestLogoutRevokesThenForgets(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if len(e.revokedTokens()) != 1 || e.revokedTokens()[0] != "brt_first" {
		t.Errorf("logout revoked %v", e.revokedTokens())
	}
	if _, err := loadCredentials(dir); !errors.Is(err, errNotSignedIn) {
		t.Errorf("logout kept the sign-in: %v", err)
	}
}

// A FORCED REFRESH REFRESHES A TOKEN THE EDGE REFUSED THOUGH IT HAD NOT EXPIRED,
// and a second command that held the same token uses the first's refresh rather
// than spending the refresh token twice.
func TestAForcedRefreshReplacesARejectedToken(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	first, err := signedIn(t.Context(), env, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := signedIn(t.Context(), env, "")
	if err != nil {
		t.Fatal(err)
	}

	tok, err := first.refresh(t.Context(), "bat_first")
	if err != nil || tok.Reveal() != "bat_1" || e.refreshCount() != 1 {
		t.Fatalf("a forced refresh: %v, %v after %d refreshes", tok.Reveal(), err, e.refreshCount())
	}

	again, err := second.refresh(t.Context(), "bat_first")
	if err != nil || again.Reveal() != "bat_1" || e.refreshCount() != 1 {
		t.Errorf("another command's forced refresh of the same token: %v, %v after %d refreshes", again.Reveal(),
			err, e.refreshCount())
	}
}

// A COMMAND THAT FINDS ANOTHER LOGIN STOPS, at its next request and whether or not
// its token had expired: it never goes on as whoever signed in while it ran.
func TestACommandStopsWhenTheLoginChangesUnderIt(t *testing.T) {
	t.Parallel()

	for name, expires := range map[string]time.Duration{"fresh": time.Hour, "expired": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newFakeEdge(t)
			env := testEnv(t, io.Discard, nil)
			dir := configDir(t, env)
			if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
				AccessExpiresAt: time.Now().Add(expires), RefreshToken: "brt_first"}); err != nil {
				t.Fatal(err)
			}
			c, err := signedIn(t.Context(), env, "")
			if err != nil {
				t.Fatal(err)
			}

			if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "two", AccessToken: "bat_first",
				AccessExpiresAt: time.Now().Add(expires), RefreshToken: "brt_first"}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.token(t.Context()); err == nil || !strings.Contains(err.Error(), "changed") {
				t.Errorf("a request under another login: %v", err)
			}
			if e.refreshCount() != 0 {
				t.Errorf("%d refreshes for another login", e.refreshCount())
			}
		})
	}
}

// A REFRESH ANOTHER COMMAND MADE IS USED AT THE NEXT REQUEST, not the token this
// command began with, which the edge no longer takes.
func TestAnotherCommandsRefreshIsUsed(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_old",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_old"}); err != nil {
		t.Fatal(err)
	}
	c, err := signedIn(t.Context(), env, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	if tok, err := c.token(t.Context()); err != nil || tok.Reveal() != "bat_first" {
		t.Errorf("the next request's token: %v, %v", tok.Reveal(), err)
	}
}

// A FAILED SERVER'S REFUSAL IS NO REFUSAL: a 503 whose body names invalid_grant
// says to try again, never that the sign-in has ended.
func TestAFailedServersRefusalIsNoRefusal(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.failing = true
	env := testEnv(t, io.Discard, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "ended") {
		t.Errorf("a refresh a failed server answered: %v", err)
	}
}

// AN ANSWER THAT IS NEITHER TOKENS NOR A REFUSAL ENDS NOTHING: a proxy's 502 is
// could-not-tell, and the sign-in is kept to try again.
func TestAProxysAnswerKeepsTheSignIn(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.proxied = true
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	kept := credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(-time.Minute).Round(0), RefreshToken: "brt_first"}
	if err := saveCredentials(dir, &kept); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || !strings.Contains(err.Error(), "try again") {
		t.Errorf("ls through a proxy that failed: %v", err)
	}
	got, err := loadCredentials(dir)
	if err != nil || got.RefreshToken.Reveal() != "brt_first" || got.AccessToken.Reveal() != "bat_first" {
		t.Errorf("the sign-in after a proxy's 502: %+v, %v", got, err)
	}
}

// A LOGIN ENDS THE SIGN-IN IT REPLACES, which would otherwise stand with nothing
// left that holds it.
func TestALoginEndsTheSignInItReplaces(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "old",
		AccessToken: "bat_old", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_old"}); err != nil {
		t.Fatal(err)
	}

	if err := loginWith(t, e, env, out); err != nil {
		t.Fatalf("login: %v", err)
	}
	if len(e.revokedTokens()) != 1 || e.revokedTokens()[0] != "brt_old" {
		t.Errorf("the replaced sign-in's refresh token was not revoked: %v", e.revokedTokens())
	}
}

// A LOGIN TO ANOTHER SERVER SENDS THE OLD ONE NOTHING: what this command reads for
// Access is the new server's, and the old sign-in is said to still stand.
func TestALoginToAnotherServerSendsTheOldOneNothing(t *testing.T) {
	t.Parallel()

	old, e := newFakeEdge(t), newFakeEdge(t)
	out := &syncBuffer{}
	stderr := &syncBuffer{}
	env := testEnv(t, out, map[string]string{"BILLET_ACCESS_CLIENT_ID": "svc.new",
		"BILLET_ACCESS_CLIENT_SECRET": "new-secret"})
	env.Stderr = stderr
	if err := saveCredentials(configDir(t, env), &credentials{Server: old.srv.URL, LoginID: "old",
		AccessToken: "bat_old", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_old",
		Access: "service-token", AccessClientID: "svc.old"}); err != nil {
		t.Fatal(err)
	}

	if err := loginWith(t, e, env, out, "--access", "service-token", "--access-client-id", "svc.new"); err != nil {
		t.Fatalf("login: %v", err)
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if len(old.headers) != 0 || len(old.revoked) != 0 {
		t.Errorf("the old server was sent %d requests, %v revoked", len(old.headers), old.revoked)
	}
	if !strings.Contains(stderr.String(), old.srv.URL) || !strings.Contains(stderr.String(), "still stands") {
		t.Errorf("the old sign-in was not said to still stand: %q", stderr.String())
	}
}

// LOGOUT FORGETS THE SIGN-IN EVEN WHEN THE CONTROL PLANE CANNOT BE TOLD: a CA file
// that is gone is one more way it could not be.
func TestLogoutForgetsWhatItCannotRevoke(t *testing.T) {
	t.Parallel()

	stderr := &syncBuffer{}
	env := testEnv(t, io.Discard, nil)
	env.Stderr = stderr
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: "https://billet.example.com", LoginID: "one",
		CAFile: filepath.Join(t.TempDir(), "gone.pem"), AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if _, err := loadCredentials(dir); !errors.Is(err, errNotSignedIn) {
		t.Errorf("logout kept the sign-in: %v", err)
	}
	if !strings.Contains(stderr.String(), "could not be told") {
		t.Errorf("logout did not say the control plane was not told: %q", stderr.String())
	}
}

// THE BROWSER IS SENT TO A ONE-SHOT ADDRESS, NEVER THE SIGN-IN'S: the state and
// challenge are in no process's arguments, and the address leads the browser on
// to the sign-in, which completes.
func TestTheBrowserIsSentToAOneShotAddress(t *testing.T) { //nolint:paralleltest // it replaces the launcher
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the desktop's opener is darwin's or linux's")
	}

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	var argv []string
	was := launch
	launch = func(_ context.Context, name, target string) error {
		argv = []string{name, target}
		go func() {
			if resp, err := http.Get(target); err == nil { //nolint:noctx // a test's browser
				_ = resp.Body.Close()
			}
		}()

		return nil
	}
	t.Cleanup(func() { launch = was })

	if err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL}); err != nil {
		t.Fatalf("a login whose browser was launched: %v\n%s", err, out)
	}
	if len(argv) != 2 || !strings.Contains(argv[1], "/start?key=") || strings.Contains(argv[1], "state") ||
		strings.Contains(argv[1], "code_challenge") {
		t.Errorf("the opener was given %v", argv)
	}
	if creds, err := loadCredentials(configDir(t, env)); err != nil || creds.AccessToken.Reveal() != "bat_first" {
		t.Errorf("the sign-in: %+v, %v", creds, err)
	}
}

// THE ONE-SHOT ADDRESS OPENED TWICE ENDS THE SIGN-IN: whoever opened it besides the
// browser learnt the state, which is then good for nothing.
func TestTheOneShotAddressOpenedTwiceEndsTheSignIn(t *testing.T) { //nolint:paralleltest // it replaces the launcher
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the desktop's opener is darwin's or linux's")
	}

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	was := launch
	launch = func(_ context.Context, _, target string) error {
		go func() {
			noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}}
			for range 2 {
				if resp, err := noFollow.Get(target); err == nil { //nolint:noctx // a test's browser
					_ = resp.Body.Close()
				}
			}
		}()

		return nil
	}
	t.Cleanup(func() { launch = was })

	ended := make(chan error, 1)
	go func() { ended <- Run(t.Context(), env, []string{"login", "--server", e.srv.URL}) }()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "opened twice") {
			t.Errorf("a sign-in whose address was opened twice: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a sign-in whose address was opened twice went on waiting")
	}
	if _, err := loadCredentials(configDir(t, env)); !errors.Is(err, errNotSignedIn) {
		t.Errorf("an ended sign-in kept %v", err)
	}
}

// WHAT IS TYPED REACHES THE NEXT SESSION IN THE ORDER IT WAS TYPED: a session that
// ended while its read waited takes nothing more, and nothing is read from the
// terminal before the first session.
func TestTypingReachesTheNextSessionInOrder(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		in, typing := io.Pipe()
		defer typing.Close()
		pump := newInputPump(in)
		defer pump.close()

		early := make(chan error, 1)
		go func() {
			_, err := typing.Write([]byte("a"))
			early <- err
		}()
		synctest.Wait()
		select {
		case err := <-early:
			t.Fatalf("the terminal was read before any session: %v", err)
		default:
		}

		first := pump.session()
		buf := make([]byte, 8)
		if n, err := first.Read(buf); err != nil || string(buf[:n]) != "a" {
			t.Fatalf("the first session read %q, %v", buf[:n], err)
		}
		<-early

		// THE FIRST SESSION'S READ IS WAITING when it ends.
		waiting := make(chan error, 1)
		go func() {
			_, err := first.Read(make([]byte, 8))
			waiting <- err
		}()
		synctest.Wait()
		first.end()
		if err := <-waiting; !errors.Is(err, io.EOF) {
			t.Errorf("an ended session's waiting read: %v", err)
		}

		for _, b := range []string{"b", "c", "d"} {
			if _, err := typing.Write([]byte(b)); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()

		// AN ENDED SESSION READING AGAIN, with input waiting, takes none of it.
		if n, err := first.Read(buf); !errors.Is(err, io.EOF) || n != 0 {
			t.Errorf("an ended session read %q, %v with input waiting", buf[:n], err)
		}

		second := pump.session()
		defer second.end()
		var got strings.Builder
		for got.Len() < 3 {
			n, err := second.Read(buf)
			if err != nil {
				t.Fatalf("the next session: %v after %q", err, got.String())
			}
			got.Write(buf[:n])
		}
		if got.String() != "bcd" {
			t.Errorf("the next session read %q, want what was typed in order", got.String())
		}
	})
}

// THE PUMP HOLDS SO MUCH AND NO MORE, to the byte: past it, it stops reading the
// terminal until a session takes some; and what waits can be dropped.
func TestThePumpHoldsABoundedQueue(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		in, typing := io.Pipe()
		pump := newInputPump(in)
		s := pump.session()
		defer func() {
			s.end()
			pump.close()
			_ = typing.Close()
		}()

		// IN WRITES THAT DO NOT DIVIDE THE BOUND, so a read past the room left shows.
		chunk := make([]byte, 4095)
		for left := maxQueued - 1; left > 0; left -= min(left, len(chunk)) {
			if _, err := typing.Write(chunk[:min(left, len(chunk))]); err != nil {
				t.Fatal(err)
			}
		}

		over := make(chan error, 1)
		go func() {
			_, err := typing.Write([]byte("xy"))
			over <- err
		}()
		synctest.Wait()

		pump.mu.Lock()
		queued := pump.queued
		pump.mu.Unlock()
		if queued != maxQueued {
			t.Errorf("the pump holds %d bytes; its bound is %d", queued, maxQueued)
		}
		select {
		case err := <-over:
			t.Fatalf("the pump read past its bound: %v", err)
		default:
		}

		if _, err := s.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		if err := <-over; err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		if n := pump.drop(); n != maxQueued {
			t.Errorf("dropped %d bytes; %d waited", n, maxQueued)
		}
		pump.mu.Lock()
		defer pump.mu.Unlock()
		if pump.queued != 0 || len(pump.queue) != 0 {
			t.Errorf("after a drop %d bytes in %d chunks wait", pump.queued, len(pump.queue))
		}
	})
}

// AN UPGRADE THAT HAPPENED HAS NO REFUSAL TO READ: the dial's own error is said, and
// nothing reads a body that is not there.
func TestAnUpgradeWithoutARefusalIsItsDialsError(t *testing.T) {
	t.Parallel()

	c := &client{creds: credentials{Server: "https://billet.example.com"}}
	dial := errors.New("websocket: the server did not take the subprotocol offered")
	for _, resp := range []*http.Response{nil, {StatusCode: http.StatusSwitchingProtocols},
		{StatusCode: http.StatusSwitchingProtocols, Body: io.NopCloser(strings.NewReader(""))}} {
		if err := c.refusedUpgrade(resp, dial, nil); !errors.Is(err, dial) {
			t.Errorf("an upgrade answered %+v: %v", resp, err)
		}
	}
}

// THE REFRESH TOKEN IS SPENT ONCE ACROSS PROCESSES: while another process holds the
// sign-in's lock, a command waits rather than refreshing.
func TestTheSignInsLockHoldsAcrossProcesses(t *testing.T) { //nolint:paralleltest // it watches the lock's wait
	contended := make(chan struct{}, 1)
	was := lockWaits
	lockWaits = func() {
		select {
		case contended <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { lockWaits = was })

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_stale",
		AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHoldTheSignInsLock$")
	child.Env = append(os.Environ(), "BILLET_WS_TEST_HOLD="+dir)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if err := child.Wait(); err != nil {
			t.Logf("the child that held the lock: %v", err)
		}
	})

	held := make([]byte, 4)
	if _, err := io.ReadFull(stdout, held); err != nil || string(held) != "held" {
		t.Fatalf("the child did not take the lock: %q, %v", held, err)
	}

	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), env, []string{"ls"}) }()

	select {
	case <-contended:
	case err := <-done:
		t.Fatalf("ls ran while another process held the lock: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("ls never waited on the lock")
	}
	if e.refreshCount() != 0 {
		t.Fatalf("%d refreshes while another process held the lock", e.refreshCount())
	}

	_ = stdin.Close()
	if err := <-done; err != nil || e.refreshCount() != 1 {
		t.Errorf("ls after the lock was released: %v after %d refreshes", err, e.refreshCount())
	}
}

// TestHoldTheSignInsLock is the other process: it takes the lock on the directory
// it is given, says so, and holds it until its input closes.
func TestHoldTheSignInsLock(t *testing.T) { //nolint:paralleltest // a child process's whole run
	dir := os.Getenv("BILLET_WS_TEST_HOLD")
	if dir == "" {
		t.Skip("run only as another process's child")
	}

	unlock, err := lockCredentials(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	if _, err := os.Stdout.WriteString("held"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin) //nolint:errcheck // its end is the release
}

// forkSafeWriteFile writes an executable a test is about to run, under
// syscall.ForkLock, so no fork by a parallel test inherits it open (ETXTBSY).
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

// A LOGIN SAYS WHOM IT SIGNED IN AS, which is how a person sees a sign-in that is
// not theirs.
func TestALoginSaysWhomItSignedInAs(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := loginWith(t, e, env, out); err != nil {
		t.Fatalf("login: %v", err)
	}
	if !strings.Contains(out.String(), "as octocat") {
		t.Errorf("the login did not say whom it signed in as: %s", out)
	}
}

// ONLY THE BROWSER'S GET SPENDS THE ONE-SHOT ADDRESS: a HEAD, or the address with
// another key, changes nothing, and the browser then signs in.
func TestOnlyAGetWithTheKeySpendsTheAddress(t *testing.T) { //nolint:paralleltest // it replaces the launcher
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the desktop's opener is darwin's or linux's")
	}

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	was := launch
	launch = func(_ context.Context, _, target string) error {
		go func() {
			u, err := url.Parse(target)
			if err != nil {
				return
			}
			wrong := *u
			wrong.RawQuery = "key=not-the-key"
			for _, probe := range []*http.Request{
				mustRequest(http.MethodHead, target), mustRequest(http.MethodGet, wrong.String()),
			} {
				noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				}}
				if resp, err := noFollow.Do(probe); err == nil {
					_ = resp.Body.Close()
				}
			}
			if resp, err := http.Get(target); err == nil { //nolint:noctx // a test's browser
				_ = resp.Body.Close()
			}
		}()

		return nil
	}
	t.Cleanup(func() { launch = was })

	ended := make(chan error, 1)
	go func() { ended <- Run(t.Context(), env, []string{"login", "--server", e.srv.URL}) }()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("a login after a HEAD and a wrong key: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the login never ended")
	}
}

func mustRequest(method, target string) *http.Request {
	req, err := http.NewRequestWithContext(context.Background(), method, target, http.NoBody)
	if err != nil {
		panic(err)
	}

	return req
}

// A DEVICE SIGN-IN A FAILED SERVER ANSWERED IS NO SIGN-IN AND NO REFUSAL: no code
// is shown, and the person is told to try again.
func TestADeviceSignInAFailedServerAnsweredShowsNoCode(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.deviceFailing = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--device"})
	if err == nil || !strings.Contains(err.Error(), "try again") {
		t.Errorf("a device sign-in a failed server answered: %v", err)
	}
	if strings.Contains(out.String(), "BCDF-GHJK") {
		t.Errorf("a code from a failed answer was shown: %s", out)
	}
}

// A SIGN-IN THAT CANNOT BE KEPT IS FOUND BEFORE ANYTHING IS APPROVED: nothing is
// opened, and no grant is made to be ended.
func TestASignInThatCannotBeKeptIsFoundFirst(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := os.MkdirAll(filepath.Join(configDir(t, env), credentialsFile), 0o700); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--no-browser"})
	if err == nil || !strings.Contains(err.Error(), "cannot be kept") {
		t.Fatalf("a login with nowhere to keep it: %v", err)
	}
	if strings.Contains(out.String(), "/start") {
		t.Errorf("an address was printed for a sign-in that could not be kept: %s", out)
	}
}

// A COMMAND WAITS FOR THE SIGN-IN'S LOCK NO LONGER THAN ITS CONTEXT.
func TestTheLockWaitsNoLongerThanItsContext(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	unlock, err := lockCredentials(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	waited := make(chan error, 1)
	go func() {
		u, err := lockCredentials(ctx, dir)
		if err == nil {
			u()
		}
		waited <- err
	}()

	select {
	case err := <-waited:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a wait past its deadline: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the lock was waited for past its context")
	}
}

// NOTHING THAT HOLDS A CREDENTIAL RENDERS IT, however it is printed.
func TestNothingThatHoldsACredentialRendersIt(t *testing.T) {
	t.Parallel()

	const secret = "s3cret-value"
	for name, v := range map[string]any{
		"a token answer":  tokenAnswer{AccessToken: secret, RefreshToken: secret},
		"a device answer": deviceAnswer{DeviceCode: secret, UserCode: secret},
		"the stored file": stored{AccessToken: secret, RefreshToken: secret},
		"an Access credential": accessCredential{userToken: webauth.Secret(secret), clientID: "id",
			clientSecret: webauth.Secret(secret)},
		"a sign-in": credentials{AccessToken: secret, RefreshToken: secret},
		"a secret":  webauth.Secret(secret),
	} {
		var logged strings.Builder
		slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "v", v)
		for _, rendered := range []string{fmt.Sprintf("%v", v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v),
			fmt.Sprint(v), fmt.Sprintf("%d", v), fmt.Sprintf("%x", v), logged.String()} {
			if strings.Contains(rendered, secret) {
				t.Errorf("%s rendered its secret: %s", name, rendered)
			}
		}
	}
}

// A REFRESH THAT WAITED ON THE LOCK READS THE SIGN-IN AGAIN UNDER IT: another
// login taken meanwhile stops the command, and no refresh is spent.
func TestARefreshUnderTheLockStopsAtAnotherLogin(t *testing.T) { //nolint:paralleltest // it watches the lock's wait
	contended := make(chan struct{}, 1)
	was := lockWaits
	lockWaits = func() {
		select {
		case contended <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { lockWaits = was })

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	c, err := signedIn(t.Context(), env, "")
	if err != nil {
		t.Fatal(err)
	}

	unlock, err := lockCredentials(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		_, err := c.token(t.Context())
		got <- err
	}()
	select {
	case <-contended:
	case <-time.After(30 * time.Second):
		unlock()
		t.Fatal("the refresh never waited on the lock")
	}

	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "two", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	unlock()

	if err := <-got; err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("a refresh that found another login under the lock: %v", err)
	}
	if e.refreshCount() != 0 {
		t.Errorf("%d refreshes for another login", e.refreshCount())
	}
}

// THE ONE-SHOT ADDRESS OPENED AGAIN AFTER THE CODE CAME BACK still ends the
// sign-in, and the grant the code got.
func TestAnAddressOpenedAgainAfterTheCodeEndsTheGrant(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.exchangeGate, e.exchanging = make(chan struct{}), make(chan struct{}, 1)
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(e.exchangeGate) }) })
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	ended := make(chan error, 1)
	go func() { ended <- Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--no-browser"}) }()

	var start string
	deadline := time.Now().Add(30 * time.Second)
	for start == "" && time.Now().Before(deadline) {
		start = startURL.FindString(out.String())
		time.Sleep(10 * time.Millisecond)
	}
	if start == "" {
		t.Fatalf("login printed no address: %s", out)
	}
	target := openStart(t, start)
	resp, err := http.Get(target) //nolint:noctx // a test's browser, through the edge back to the command
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// THE EXCHANGE HAS BEGUN AND IS HELD: the address is opened again.
	select {
	case <-e.exchanging:
	case <-time.After(30 * time.Second):
		t.Fatal("the command never exchanged its code")
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	again, err := noFollow.Get(start) //nolint:noctx // a test's other opener
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Body.Close()
	if again.StatusCode != http.StatusBadRequest {
		t.Errorf("the address opened again answered %d", again.StatusCode)
	}
	released.Do(func() { close(e.exchangeGate) })

	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "opened twice") {
			t.Errorf("a sign-in whose address was opened again after its code: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the login never ended")
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "brt_first" {
		t.Errorf("the grant the code got was not ended: %v", revoked)
	}
	if _, err := loadCredentials(configDir(t, env)); !errors.Is(err, errNotSignedIn) {
		t.Errorf("a sign-in opened twice was kept: %v", err)
	}
}

// A CLIENT RENDERS NOTHING OF ITS SIGN-IN, however it is printed.
func TestAClientRendersNothingOfItsSignIn(t *testing.T) {
	t.Parallel()

	const secret = "s3cret-value"
	c := &client{creds: credentials{AccessToken: secret, RefreshToken: secret}}
	for _, rendered := range []string{c.String(), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c),
		fmt.Sprintf("%+v", *c), fmt.Sprintf("%#v", *c), fmt.Sprintf("%d", c), fmt.Sprintf("%d", *c),
		fmt.Sprintf("%x", *c)} {
		if strings.Contains(rendered, secret) {
			t.Errorf("a client rendered its sign-in: %s", rendered)
		}
	}
}

// AN EDGE THAT DOES NOT SAY WHOM A SIGN-IN ACTS FOR SIGNS NOTHING IN.
func TestASignInThatNamesNobodyIsRefused(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.namesNobody = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := loginWith(t, e, env, out); err == nil || !strings.Contains(err.Error(), "whom") {
		t.Errorf("a sign-in that names nobody: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "brt_first" {
		t.Errorf("the grant a sign-in that names nobody got was not ended: %v", revoked)
	}
	if _, err := loadCredentials(configDir(t, env)); !errors.Is(err, errNotSignedIn) {
		t.Errorf("a sign-in that names nobody was kept: %v", err)
	}
}

// WHAT THE FILE HOLDS AFTER A SAVE THAT FAILED DECIDES: another sign-in's file in
// place ends the new grant; this one's in place keeps it and ends nothing; a file
// that cannot be read ends nothing and says so.
func TestWhatTheFileHoldsAfterAFailedSaveDecides(t *testing.T) { //nolint:paralleltest // it replaces the save
	for _, tc := range []struct {
		name         string
		save         func(dir string, c *credentials) error
		kept         bool
		revoked      []string
		errorSays    string
		stderrSays   string
		unreadableAt bool
		noneBefore   bool
	}{
		{name: "before the install", save: func(string, *credentials) error { return errors.New("no space") },
			revoked: []string{"brt_first"}, errorSays: "keep the sign-in"},
		{name: "with none before", save: func(string, *credentials) error { return errors.New("no space") },
			revoked: []string{"brt_first"}, errorSays: "keep the sign-in", noneBefore: true},
		{name: "after the install", save: func(dir string, c *credentials) error {
			if err := saveCredentials(dir, c); err != nil {
				return err
			}

			return errors.New("the directory's sync failed")
		}, kept: true, stderrSays: "not proved durable"},
		{name: "unreadable after", save: func(dir string, c *credentials) error {
			if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte("{"), 0o600); err != nil {
				return err
			}

			return errors.New("half written")
		}, errorSays: "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFakeEdge(t)
			out, stderr := &syncBuffer{}, &syncBuffer{}
			env := testEnv(t, out, nil)
			env.Stderr = stderr
			dir := configDir(t, env)
			if !tc.noneBefore {
				if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "old", AccessToken: "bat_old",
					AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_old"}); err != nil {
					t.Fatal(err)
				}
			}

			was := saveFile
			saveFile = tc.save
			t.Cleanup(func() { saveFile = was })

			err := loginWith(t, e, env, out)
			if tc.kept {
				if err != nil {
					t.Fatalf("a sign-in in place though its save failed: %v", err)
				}
				if got, err := loadCredentials(dir); err != nil || got.RefreshToken.Reveal() != "brt_first" {
					t.Errorf("the sign-in in place: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.errorSays) {
				t.Errorf("a login whose save failed %s: %v", tc.name, err)
			}
			if revoked := e.revokedTokens(); strings.Join(revoked, ",") != strings.Join(tc.revoked, ",") {
				t.Errorf("revoked %v, want %v", revoked, tc.revoked)
			}
			if tc.stderrSays != "" && !strings.Contains(stderr.String(), tc.stderrSays) {
				t.Errorf("the person was not told: %q", stderr.String())
			}
		})
	}
}

// A SIGN-IN FROM BEFORE LOGIN IDS IS SIGNED IN AGAIN, since it cannot be told from
// the next one.
func TestASignInWithoutALoginIDIsSignedInAgain(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"ls"}); err == nil || !strings.Contains(err.Error(), "login") {
		t.Errorf("ls with a sign-in that has no login id: %v", err)
	}
}

// A LOCK THAT CANNOT BE TAKEN ONCE THE SIGN-IN IS APPROVED ends the grant, which
// nothing was written for.
func TestALockThatFailsAfterApprovalEndsTheGrant(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	dir := configDir(t, env)
	lock := filepath.Join(dir, credentialsFile+".lock")
	e.onExchange = func() {
		if err := os.Remove(lock); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Error(err)
		}
	}

	if err := loginWith(t, e, env, out); err == nil || !strings.Contains(err.Error(), "keep the sign-in") {
		t.Fatalf("a login whose lock failed after approval: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "brt_first" {
		t.Errorf("the grant nothing was written for was not ended: %v", revoked)
	}
}

// A LINK WHERE THE SIGN-IN GOES IS REFUSED BEFORE ANYTHING IS APPROVED: the sign-in
// it leads to would be read as this one's and ended.
func TestALinkWhereTheSignInGoesIsRefused(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	dir := configDir(t, env)
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.json"), filepath.Join(dir, credentialsFile)); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--no-browser"})
	if err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("a login over a link: %v", err)
	}
	if strings.Contains(out.String(), "/start") {
		t.Errorf("an address was printed for a sign-in that could not be kept: %s", out)
	}
}

// A LOGIN NAME THAT IS NOT A STRING IS NONE: a login refuses it and ends the grant;
// a refresh keeps the tokens it rotated.
func TestALoginNameThatIsNotAStringIsNone(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.loginValue = 42
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := loginWith(t, e, env, out); err == nil || !strings.Contains(err.Error(), "whom") {
		t.Errorf("a login whose name is a number: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "brt_first" {
		t.Errorf("the grant it got was not ended: %v", revoked)
	}

	refreshed := newFakeEdge(t)
	refreshed.loginValue = map[string]string{"not": "a string"}
	renv := testEnv(t, io.Discard, nil)
	dir := configDir(t, renv)
	if err := saveCredentials(dir, &credentials{Server: refreshed.srv.URL, LoginID: "one", AccessToken: "bat_first",
		AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), renv, []string{"ls"}); err != nil {
		t.Fatalf("a refresh whose answer's name is not a string: %v", err)
	}
	if got, err := loadCredentials(dir); err != nil || got.RefreshToken.Reveal() != "brt_1" {
		t.Errorf("the rotated tokens were not kept: %v", err)
	}
}

// A SIGN-IN THE SERVER COULD NOT FINISH IS NOT ONE THE PERSON DECLINED.
func TestASignInTheServerCouldNotFinishIsNotDeclined(t *testing.T) {
	t.Parallel()

	for word, says := range map[string]string{"access_denied": "declined", "server_error": "could not finish"} {
		e := newFakeEdge(t)
		e.callbackError = word
		out := &syncBuffer{}
		env := testEnv(t, out, nil)
		if err := loginWith(t, e, env, out); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("a sign-in that came back with %s: %v", word, err)
		}
	}
}

// A SIGN-IN FILE WITHOUT EITHER OF ITS TOKENS IS NOT ONE: nothing is decided from it.
func TestASignInFileWithoutItsTokensIsNotOne(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"neither":         `{"server":"https://billet.example.com","login_id":"one"}`,
		"no access token": `{"server":"https://billet.example.com","login_id":"one","refresh_token":"brt_x"}`,
		"no refresh token": `{"server":"https://billet.example.com","login_id":"one","access_token":"bat_x",` +
			`"access_expires_at":"2026-12-01T00:00:00Z"}`,
	} {
		env := testEnv(t, io.Discard, nil)
		dir := configDir(t, env)
		if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCredentials(dir); err == nil || errors.Is(err, errNotSignedIn) {
			t.Errorf("a sign-in file with %s read as %v", name, err)
		}
	}
}

// A REFUSAL ON ANOTHER STATUS IS NO REFUSAL: a rate limit naming invalid_grant says
// to try again, never that the sign-in has ended.
func TestARefusalOnAnotherStatusIsNoRefusal(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.limited = true
	env := testEnv(t, io.Discard, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "ended") {
		t.Errorf("a refresh a rate limit answered: %v", err)
	}
}

// A DEVICE ANSWER IN A WORD BILLET'S EDGE NEVER USES is could-not-tell, and repeats nothing.
func TestADeviceRefusalRepeatsNothingOfTheServers(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.deviceRefused = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--device"})
	e.mu.Lock()
	asked := e.deviceAsked
	e.mu.Unlock()
	if asked != 1 {
		t.Fatalf("the device endpoint was asked %d times", asked)
	}
	if err == nil || !strings.Contains(err.Error(), "try again") ||
		strings.Contains(err.Error(), "echoed-sekrit") || strings.Contains(err.Error(), "made_up_word") {
		t.Errorf("a device refusal: %v", err)
	}
}

// A 401 THE EDGE NEVER ANSWERS A REFRESH WITH IS NO REFUSAL: try again, never ended.
func TestARefreshAnsweredOtherThanTheEdgeDoesIsNoRefusal(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.clientRefused = true
	env := testEnv(t, io.Discard, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || !strings.Contains(err.Error(), "answered 401; try again") || strings.Contains(err.Error(), "ended") {
		t.Errorf("a refresh answered 401 invalid_client: %v", err)
	}
}

// INVALID_CLIENT ON A 400 IS NO END OF A SIGN-IN EITHER: only invalid_grant is.
func TestARefreshRefusedForItsClientIsNoEnd(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.clientRefused, e.clientStatus = true, http.StatusBadRequest
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "ended") {
		t.Errorf("a refresh answered 400 invalid_client: %v", err)
	}
	if kept, err := loadCredentials(dir); err != nil || kept.RefreshToken != "brt_first" {
		t.Errorf("the sign-in was not kept: %v", err)
	}
}

// LOGOUT FORGETS A FILE THAT IS NOT A WHOLE SIGN-IN, revoking what survives in it.
func TestLogoutForgetsAHalfWrittenSignIn(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	body := `{"server":"` + e.srv.URL + `","login_id":"one","refresh_token":"brt_left"}`
	if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout of a half-written sign-in: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "brt_left" {
		t.Errorf("what survived was not revoked: %v", revoked)
	}
	if _, err := os.Stat(filepath.Join(dir, credentialsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the half-written sign-in was kept: %v", err)
	}
}

// A LIST WITHOUT ITS ARRAY IS NOT AN EMPTY LIST.
func TestAListWithoutItsArrayIsNotEmpty(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.nullList = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"ls"}); err == nil || strings.Contains(out.String(), "No workspaces") {
		t.Errorf("a list without its array: %v, %q", err, out.String())
	}
}

// AN ANSWER NAMING ANOTHER WORKSPACE, OR NONE, is not the request's: the command
// fails and says nothing was recorded.
func TestAMutationAnsweredForAnotherWorkspaceIsNotRecorded(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]string{"this one": "", "another": strings.Repeat("2", 32), "none": "none"} {
		e := newFakeEdge(t)
		e.answerID = answer
		out := &syncBuffer{}
		env := testEnv(t, out, nil)
		if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
			AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
			t.Fatal(err)
		}
		err := Run(t.Context(), env, []string{"suspend", strings.Repeat("1", 32)})
		recorded := strings.Contains(out.String(), "Recorded")
		if name == "this one" {
			if err != nil || !recorded {
				t.Errorf("a suspend answered for this workspace: %v, %q", err, out.String())
			}

			continue
		}
		if err == nil {
			t.Errorf("a suspend answered for %s succeeded", name)
		}
		if recorded {
			t.Errorf("a suspend answered for %s said it was recorded: %q", name, out.String())
		}
	}
}

// A WAIT WHOSE POLL IS ANSWERED FOR ANOTHER WORKSPACE, in the very state waited
// for, does not end as though this one reached it.
func TestAWaitAnsweredForAnotherWorkspaceDoesNotEnd(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.pollID = strings.Repeat("2", 32)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	err := Run(t.Context(), env, []string{"suspend", strings.Repeat("1", 32), "--wait", "--timeout", "5s"})
	e.mu.Lock()
	polls := e.reads
	e.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "names \""+strings.Repeat("2", 32)+"\"") || polls == 0 ||
		strings.Contains(out.String(), "suspended") {
		t.Errorf("a wait answered for another workspace after %d polls: %v, %q", polls, err, out.String())
	}
}

// LOGOUT NEVER FOLLOWS A SIGN-IN FILE OTHERS MAY WRITE: nothing in it is sent
// anywhere, and the file goes.
func TestLogoutSendsNothingFromAFileOthersMayWrite(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	path := filepath.Join(dir, credentialsFile)
	body := `{"server":"` + e.srv.URL + `","login_id":"one","refresh_token":"brt_left"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout of a file others may write: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 0 {
		t.Errorf("a token from a file others may write was sent: %v", revoked)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file was kept: %v", err)
	}
}

// A DEVICE ANSWER THAT IS NOT PLAINLY ONE OR THE OTHER is could-not-tell: an error
// on a 200, a refusal beside codes.
func TestADeviceAnswerThatContradictsItselfIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for name, a := range map[string]struct {
		status int
		body   map[string]any
	}{
		"an error on a 200": {http.StatusOK, map[string]any{"error": "access_denied", "device_code": "bdc_x",
			"user_code": "BCDF-GHJK"}},
		"a refusal beside codes": {http.StatusBadRequest, map[string]any{"error": "invalid_scope",
			"device_code": "bdc_x", "user_code": "BCDF-GHJK"}},
		"a polling word at creation": {http.StatusBadRequest, map[string]any{"error": "authorization_pending"}},
	} {
		e := newFakeEdge(t)
		e.deviceStatus, e.deviceBody = a.status, a.body
		env := testEnv(t, io.Discard, nil)
		err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--device"})
		if err == nil || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: %v", name, err)
		}
	}

	e := newFakeEdge(t)
	e.deviceStatus, e.deviceBody = http.StatusBadRequest, map[string]any{"error": "invalid_scope"}
	env := testEnv(t, io.Discard, nil)
	if err := Run(t.Context(), env, []string{"login", "--server", e.srv.URL, "--device"}); err == nil ||
		!strings.Contains(err.Error(), "refused") {
		t.Errorf("a plain refusal: %v", err)
	}
}

// A READ OF ONE WORKSPACE ANSWERED FOR ANOTHER is not its state, so show and every
// wait refuse it.
func TestAReadAnsweredForAnotherWorkspaceIsNotItsState(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.answerID = strings.Repeat("2", 32)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"show", strings.Repeat("1", 32)}); err == nil ||
		strings.Contains(out.String(), "feature-one") {
		t.Errorf("a read answered for another workspace: %v, %q", err, out.String())
	}
}

// LOGOUT OF A SIGN-IN THAT KEPT ONLY ITS ACCESS TOKEN ends the grant with that.
func TestLogoutRevokesWithTheAccessTokenWhenThatIsAllThatIsLeft(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	dir := configDir(t, env)
	body := `{"server":"` + e.srv.URL + `","login_id":"one","access_token":"bat_left"}`
	if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if revoked := e.revokedTokens(); len(revoked) != 1 || revoked[0] != "bat_left" {
		t.Errorf("the access token that was left was not revoked: %v", revoked)
	}
	// AN ACCESS TOKEN A REFRESH REPLACED IS REVOKED AS NOTHING, so the person is
	// told what is not known.
	if !strings.Contains(out.String(), "whether its grant ended is not known") {
		t.Errorf("logout with only an access token said %q", out.String())
	}
}

// THE CLI'S ANSWERS SERIALISED RENDER NOTHING OF THEIR TOKENS OR CODES.
func TestTheAnswersSerialisedRenderNoSecret(t *testing.T) {
	t.Parallel()

	for _, v := range []any{tokenAnswer{AccessToken: "s3cret-a", RefreshToken: "s3cret-r"},
		&tokenAnswer{AccessToken: "s3cret-a"}, deviceAnswer{DeviceCode: "s3cret-d"}, &deviceAnswer{DeviceCode: "s3cret-d"}} {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "s3cret") {
			t.Errorf("%T serialised its secret: %s", v, body)
		}
	}
}

// A SIGN-IN FILE IS THE PERSON'S BY ITS OWNER, and a stat that does not say whose
// it is is nobody's.
func TestASignInFileIsOnlyItsOwnersOwn(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedBy(info, os.Geteuid()) {
		t.Error("a file this process made is not its own")
	}
	if ownedBy(info, os.Geteuid()+1) || ownedBy(info, -1) {
		t.Error("a file was taken as another's own")
	}
	if ownedBy(statless{info}, os.Geteuid()) {
		t.Error("a stat that does not say whose a file is was taken as yours")
	}
}

// statless is a file's info whose stat says nothing of its owner.
type statless struct{ fs.FileInfo }

func (statless) Sys() any { return nil }

// A SIGN-IN FILE HOLDING MORE THAN ONE DOCUMENT is not one this command wrote, and
// is not half of one either.
func TestASignInFileOfTwoDocumentsIsNotOne(t *testing.T) {
	t.Parallel()

	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	one := `{"server":"https://billet.example.com","login_id":"one","refresh_token":"brt_x"}`
	if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte(one+one), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCredentials(dir); err == nil || errors.Is(err, errPartialSignIn) {
		t.Errorf("a file of two documents read as %v", err)
	}
}

// A REFUSAL THAT REPEATS WHAT THE REQUEST SENT is its status alone.
func TestARefusalEchoingACredentialIsItsStatusAlone(t *testing.T) {
	t.Parallel()

	sent := http.Header{}
	sent.Set("Authorization", "Bearer bat_s3cret-bearer")
	sent.Set("Cf-Access-Client-Secret", "s3cret-access-secret")
	for _, message := range []string{"you sent bat_s3cret-bearer", "secret s3cret-access-secret refused"} {
		raw := []byte(`{"error":{"code":"forbidden","message":"` + message + `"}}`)
		if err := refusalFrom(http.StatusForbidden, raw, sent); strings.Contains(err.Error(), "s3cret") ||
			!strings.Contains(err.Error(), "403") {
			t.Errorf("a refusal echoing a credential: %v", err)
		}
	}
	raw := []byte(`{"error":{"code":"forbidden","message":"not yours"}}`)
	if err := refusalFrom(http.StatusForbidden, raw, sent); err.Error() != "not yours" {
		t.Errorf("a plain refusal: %v", err)
	}
}

// A NEW WORKSPACE ANSWERED WITH NONE is not recorded, as far as the command knows.
func TestANewWorkspaceAnsweredWithNoneIsNotRecorded(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	asked := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()

		return e.creates
	}
	err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature"})
	if err == nil || !strings.Contains(err.Error(), "not the workspace asked for") || asked() != 1 ||
		strings.Contains(out.String(), "Recorded") {
		t.Errorf("a new workspace answered with none: %v, %q", err, out.String())
	}

	// THE REF IT NAMES REACHES THE EDGE, so its checkout is cloned there (#1150).
	if err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", "--ref",
		"release/1"}); err == nil {
		t.Error("a new workspace answered with none was recorded")
	}
	e.mu.Lock()
	if e.created.Ref != "release/1" || e.created.Repository != "acme/api" {
		t.Errorf("the edge was asked %+v, want the ref release/1", e.created)
	}
	e.mu.Unlock()

	// ANOTHER REPOSITORY'S, OR THE ONE ASKED FOR.
	for name, a := range map[string]apiwire.WorkspaceResponse{
		"another repository's": {ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/web"},
		"the one asked for":    {ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/api"},
	} {
		e.mu.Lock()
		e.createAnswer = &a
		e.mu.Unlock()
		out.Reset()
		err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature"})
		recorded := strings.Contains(out.String(), "Recorded")
		if name == "the one asked for" {
			if err != nil || !recorded {
				t.Errorf("a new workspace answered with %s: %v, %q", name, err, out.String())
			}

			continue
		}
		if err == nil || !strings.Contains(err.Error(), "not the workspace asked for") {
			t.Errorf("a new workspace answered with %s: %v", name, err)
		}
		if recorded {
			t.Errorf("a new workspace answered with %s said it was recorded: %q", name, out.String())
		}
	}
}

// A RESUME IS ASKED AS IT WAS NAMED, AND ITS ANSWER HELD TO IT (#1037): an empty --resume is
// refused before anything is sent, a resume with no --repository is sent, and an answer
// that is not that conversation, resumed, is not the workspace asked for.
func TestANewWorkspaceResumingAConversationIsHeldToIt(t *testing.T) {
	t.Parallel()

	const conversation = "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10"

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	asked := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()

		return e.creates
	}

	if err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", "--resume",
		""}); err == nil || !strings.Contains(err.Error(), "given empty") || asked() != 0 {
		t.Fatalf("an empty --resume: %v, %d creates sent", err, asked())
	}

	for name, a := range map[string]apiwire.WorkspaceResponse{
		"another conversation": {ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/api",
			Conversation: strings.Repeat("1", 8) + conversation[8:], ConversationResumed: true},
		"one begun, not resumed": {ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/api",
			Conversation: conversation},
		"the one asked for": {ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/api",
			Conversation: conversation, ConversationResumed: true},
	} {
		e.mu.Lock()
		e.createAnswer = &a
		e.mu.Unlock()
		out.Reset()

		err := Run(t.Context(), env, []string{"new", "--name", "feature", "--resume", conversation})

		e.mu.Lock()
		sent := e.created
		e.mu.Unlock()

		if sent.Resume == nil || *sent.Resume != conversation || sent.Repository != "" {
			t.Fatalf("the edge was asked %+v, want the conversation and no repository", sent)
		}

		if name == "the one asked for" {
			if err != nil {
				t.Errorf("a resume answered with %s: %v", name, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), "not the workspace asked for") {
			t.Errorf("a resume answered with %s: %v", name, err)
		}
	}
}

// A REFRESH ANSWERED WITH A REFUSAL AND MORE AFTER IT is no refusal: try again.
func TestARefreshAnsweredWithMoreThanOneDocumentIsNoRefusal(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.trailing = true
	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	if err := saveCredentials(dir, &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(-time.Minute), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	err := Run(t.Context(), env, []string{"ls"})
	if err == nil || strings.Contains(err.Error(), "ended") || !strings.Contains(err.Error(), "not as one") {
		t.Errorf("a refresh answered with two documents: %v", err)
	}
}

// A REVOCATION ANSWERED WITH A PAGE is no word that the grant ended.
func TestARevocationAnsweredWithAPageIsNotTaken(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.revokePage = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if !strings.Contains(out.String(), "could not be told") {
		t.Errorf("a revocation answered with a page was taken: %q", out.String())
	}
}

// A SIGN-IN NAMING A SERVER LOGIN WOULD NOT TAKE is not used, logout included.
func TestASignInNamingAServerLoginWouldNotTakeIsNotUsed(t *testing.T) {
	t.Parallel()

	for _, server := range []string{"http://billet.example.com", "https://billet.example.com/path",
		"https://BILLET.example.com"} {
		env := testEnv(t, io.Discard, nil)
		dir := configDir(t, env)
		body := `{"server":"` + server + `","login_id":"one","access_token":"bat_x","refresh_token":"brt_x"}`
		if err := os.WriteFile(filepath.Join(dir, credentialsFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCredentials(dir); err == nil || errors.Is(err, errPartialSignIn) {
			t.Errorf("a sign-in naming %s read as %v", server, err)
		}
	}
}

// A SIGN-IN TOO LARGE TO READ BACK is never written.
func TestASignInTooLargeToReadBackIsNotKept(t *testing.T) {
	t.Parallel()

	env := testEnv(t, io.Discard, nil)
	dir := configDir(t, env)
	err := saveCredentials(dir, &credentials{Server: "https://billet.example.com", LoginID: "one",
		AccessToken: "bat_x", RefreshToken: "brt_x", AccessClientID: strings.Repeat("x", maxSignInFile)})
	if err == nil {
		t.Error("a sign-in past the bound was kept")
	}
	if _, err := os.Stat(filepath.Join(dir, credentialsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file was written: %v", err)
	}
}

// A CONNECTION ERROR THAT REPEATS A CREDENTIAL, however short, says only that it
// failed.
func TestAnUnreachedRequestRepeatsNoCredential(t *testing.T) {
	t.Parallel()

	sent := http.Header{}
	sent.Set("Authorization", "Bearer bat_x")
	sent.Set("Cf-Access-Client-Secret", "s3")
	for _, words := range []string{"bad location bat_x", "accept key s3 is wrong"} {
		if err := unreached("https://billet.example.com", errors.New(words), sent); strings.Contains(err.Error(),
			"bat_x") || strings.Contains(err.Error(), "s3 ") || !strings.Contains(err.Error(), "failed") {
			t.Errorf("an error %q rendered %v", words, err)
		}
	}
	// A CREDENTIAL THE REQUEST'S BODY CARRIED, a refresh token, is one too.
	if err := unreached("https://billet.example.com", errors.New("redirect to brt_s3cret refused"), nil,
		"brt_s3cret"); strings.Contains(err.Error(), "brt_s3cret") {
		t.Errorf("an error repeating a body's credential rendered %v", err)
	}
	plain := errors.New("connection refused")
	if err := unreached("https://billet.example.com", plain, sent); !errors.Is(err, plain) {
		t.Errorf("a plain connection error lost its cause: %v", err)
	}
}

// A REVOCATION ANSWERED WITH A BLANK-LED PAGE is no empty answer either.
func TestARevocationAnsweredWithABlankLedPageIsNotTaken(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.revokeBlank = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"logout"}); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if !strings.Contains(out.String(), "could not be told") {
		t.Errorf("a revocation answered with a blank-led page was taken: %q", out.String())
	}
}

// AN ANSWER PAST ITS BOUND is not read from its first part.
func TestAnAnswerPastItsBoundIsNotRead(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.padRead = true
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), env, []string{"show", strings.Repeat("1", 32)}); err == nil ||
		!strings.Contains(err.Error(), "exceeds") || strings.Contains(out.String(), "suspended") {
		t.Errorf("an answer past its bound: %v, %q", err, out.String())
	}
}

// A REFUSAL THAT THE WORKSPACE STOPPED RUNNING IS READ AS A MOVE: the workspace is read
// again, as a close that says it moved would have it, and nothing else is.
func TestARefusalThatTheWorkspaceStoppedIsAMove(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err   error
		moved bool
	}{
		{&apiError{status: http.StatusConflict, code: "conflict", message: "the workspace is not running"}, true},
		{&apiError{status: http.StatusForbidden, code: "forbidden", message: "no"}, false},
		{&apiError{status: http.StatusServiceUnavailable, code: "unavailable", message: "later"}, false},
		{errors.New("dial"), false},
	} {
		if got := endedBy(tc.err) == websocket.CloseMoved; got != tc.moved {
			t.Errorf("an attach ended by %v reads as a move: %v, want %v", tc.err, got, tc.moved)
		}
	}
}

// A REMOVAL THAT ENDED ON ITS STORE'S LOSS IS OVER, AND SHOWN AS WHAT IT IS (#1085): a
// wait for it to be destroyed ends at store_lost and prints why, never destroyed.
func TestARemovalEndedOnALostStoreIsShownAsWhatItIs(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.readState, e.readStorage = workspace.StoreLostState, "discard not performed: store acknowledged lost"
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"rm", strings.Repeat("1", 32), "--wait", "--timeout", "5s"})
	if err != nil || !strings.Contains(out.String(), "store_lost") ||
		!strings.Contains(out.String(), "discard not performed: store acknowledged lost") ||
		strings.Contains(out.String(), "destroyed") {
		t.Errorf("a removal that ended on a lost store: %v, %q", err, out.String())
	}
}

// A REMOVAL REFUSED WHEN IT WAS CARRIED OUT ENDS ITS WAIT (#1039): the workspace runs on
// with no request and the refusal on it, and the wait says so rather than waiting out its
// bound.
func TestAWaitForARemovalEndsOnItsRefusal(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.readStates = []string{string(workspace.StateRunning)}
	e.readRemovalRefusal = "removal refused: when it was carried out, its checkout held work that is nowhere else"
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()

	err := Run(t.Context(), env, []string{"rm", strings.Repeat("1", 32), "--wait", "--timeout", "1m"})
	if err == nil || !strings.Contains(err.Error(), "was not removed") ||
		!strings.Contains(err.Error(), "held work that is nowhere else") {
		t.Fatalf("a refused removal's wait answered %v", err)
	}

	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("a refused removal's wait took %s", took)
	}
}

// A WAIT FOR A WORKSPACE TO RUN ENDS AS SOON AS ITS START IS ENDED (#1037): the reason is
// recorded as it goes to destroying, and its storage may outlast the wait.
func TestAWaitToRunEndsOnAnEndedStart(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.readStates = []string{string(workspace.StateDestroying)}
	e.readRecovery = "its host could not be told to resume the conversation"
	env := testEnv(t, &syncBuffer{}, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()

	e.createAnswer = &apiwire.WorkspaceResponse{ID: strings.Repeat("1", 32), Name: "feature-one", Repository: "acme/api",
		State: string(workspace.StateCreating)}

	err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature-one", "--wait",
		"--timeout", "1m"})
	if err == nil || !strings.Contains(err.Error(), "will not run") ||
		!strings.Contains(err.Error(), "could not be told") {
		t.Fatalf("a wait for a start that was ended answered %v", err)
	}

	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("a wait for an ended start took %s", took)
	}
}

// A WAIT FOR A REMOVAL GOES ON THROUGH NEEDS_RECOVERY WHILE THE REMOVAL IS RECORDED: the
// controller ends one that needs recovery, and the wait reports what it ended as.
func TestAWaitForARemovalGoesOnWhileItIsPending(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.readStates = []string{string(workspace.StateNeedsRecovery), string(workspace.StateDestroyed)}
	e.readRequest = string(workspace.RequestDestroy)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"rm", strings.Repeat("1", 32), "--wait", "--timeout", "10s"}); err != nil ||
		!strings.Contains(out.String(), "destroyed") {
		t.Errorf("a wait for a pending removal of one needing recovery: %v, %q", err, out.String())
	}
}

// WHAT A REMOVAL SAYS IS WHAT THE CONTROL PLANE RECORDED (#1039): a guarded one may still
// be refused when it is carried out, and one recorded unguarded, asked without --discard of
// a workspace with nothing to lose, is said to be destroyed.
func TestARemovalSaysWhatWasRecorded(t *testing.T) {
	t.Parallel()

	for name, guarded := range map[string]bool{"guarded": true, "unguarded": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newFakeEdge(t)
			e.removalGuarded = guarded
			out := &syncBuffer{}
			env := testEnv(t, out, nil)
			if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
				AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour),
				RefreshToken: "brt_first"}); err != nil {
				t.Fatal(err)
			}

			if err := Run(t.Context(), env, []string{"rm", strings.Repeat("1", 32)}); err != nil {
				t.Fatalf("rm: %v", err)
			}

			if says := strings.Contains(out.String(), "refuses it otherwise"); says != guarded {
				t.Fatalf("a removal recorded guarded %v said %q", guarded, out.String())
			}
		})
	}
}

// A REMOVAL REFUSED BEFORE ITS ANSWER WAS WRITTEN IS SAID SO, never announced as recorded:
// the workspace the answer names runs on with the refusal on it.
func TestARemovalRefusedBeforeItsAnswerIsSaidSo(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	e.removalRefusedAlready = "removal refused: when it was carried out, its checkout held work that is nowhere else"
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), env, []string{"rm", strings.Repeat("1", 32)})
	if err == nil || !strings.Contains(err.Error(), "was not removed") || strings.Contains(out.String(), "Recorded") {
		t.Fatalf("a removal refused before its answer: %v, %q", err, out.String())
	}
}
