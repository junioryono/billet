package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeKeepAlives holds the keep-alive of application 7's context 30.
type fakeKeepAlives struct {
	mu   sync.Mutex
	set  []api.KeepAliveSet
	kept map[string]api.KeepAliveView
	// cleared is the contexts whose keep-alive was cleared.
	cleared []string
	err     error
}

func (f *fakeKeepAlives) Set(_ context.Context, req api.KeepAliveSet) (api.KeepAliveView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.set = append(f.set, req)
	if f.err != nil {
		return api.KeepAliveView{}, f.err
	}

	// ANOTHER APPLICATION'S CONTEXT IS NONE, as the ledger answers.
	if req.ApplicationID != wsID(7) || req.ContextID != wsID(30) {
		return api.KeepAliveView{}, api.ErrNoContext
	}

	v := api.KeepAliveView{KeepAlive: browser.KeepAlive{ContextID: req.ContextID, ApplicationID: req.ApplicationID,
		Every: req.Every, Probe: req.Probe, NextAt: now.Add(req.Every)}}
	f.kept[req.ContextID] = v

	return v, nil
}

func (f *fakeKeepAlives) Get(_ context.Context, applicationID, contextID string) (api.KeepAliveView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	v, ok := f.kept[contextID]
	if !ok || v.KeepAlive.ApplicationID != applicationID {
		return api.KeepAliveView{}, api.ErrNoKeepAlive
	}

	return v, nil
}

func (f *fakeKeepAlives) Clear(_ context.Context, applicationID, contextID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if v, ok := f.kept[contextID]; !ok || v.KeepAlive.ApplicationID != applicationID {
		return api.ErrNoKeepAlive
	}

	delete(f.kept, contextID)
	f.cleared = append(f.cleared, contextID)

	return nil
}

func keepAlivesAPI(t *testing.T, b *fakeBrowsers, k api.KeepAlives) *api.API {
	t.Helper()

	opts := []api.Option{api.WithBrowsers(b, "https://edge.example"),
		api.WithContexts(twoApplicationsContexts())}
	if k != nil {
		opts = append(opts, api.WithKeepAlives(k))
	}

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

const keepAlivePattern = "/api/v1/browser/contexts/{id}/keep-alive"

// A KEY SETS, READS AND CLEARS ITS CONTEXT'S KEEP-ALIVE, by the ids its grant carries, and
// reads what its last probe found; a sign-out not yet answered says it needs a sign-in.
func TestAKeySetsReadsAndClearsItsContextsKeepAlive(t *testing.T) {
	t.Parallel()

	k := &fakeKeepAlives{kept: map[string]api.KeepAliveView{}}
	a := keepAlivesAPI(t, twoApplications(), k)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)
	path := "/api/v1/browser/contexts/" + wsID(30) + "/keep-alive"

	code, body := send(t, a, g, http.MethodPut, keepAlivePattern, path,
		`{"every_s": 21600, "probe": {"url": "https://app.example/account", "signed_in": "#account",
		"signed_out": "form#login"}}`)
	if code != http.StatusOK {
		t.Fatalf("set answered %d %s", code, body)
	}

	if len(k.set) != 1 || k.set[0].ApplicationID != wsID(7) || k.set[0].ContextID != wsID(30) ||
		k.set[0].Every != 6*time.Hour || k.set[0].Probe != (browser.KeepAliveProbe{URL: "https://app.example/account",
		SignedIn: "#account", SignedOut: "form#login"}) || !strings.Contains(k.set[0].By, wsID(8)) {
		t.Errorf("the set asked %+v", k.set)
	}

	k.mu.Lock()
	v := k.kept[wsID(30)]
	v.KeepAlive.SignIn, v.KeepAlive.ProbedAt, v.KeepAlive.NeedsSignInAt = browser.SignInSignedOut, now, now
	v.Last = &browser.KeepAliveRun{Slot: now, SessionID: wsID(40), Answer: browser.SignInSignedOut, EndedAt: now}
	k.kept[wsID(30)] = v
	k.mu.Unlock()

	code, body = send(t, a, g, http.MethodGet, keepAlivePattern, path, "")

	var got api.KeepAliveResponse
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("get answered %d %s", code, body)
	}

	if got.EverySeconds != 21600 || got.SignIn != "signed_out" || !got.NeedsSignIn || got.ProbedAt == "" ||
		got.LastRun == nil || got.LastRun.SessionID != wsID(40) || got.Probe.SignedOut != "form#login" {
		t.Errorf("the keep-alive reads %+v", got)
	}

	code, body = send(t, a, g, http.MethodDelete, keepAlivePattern, path, "")
	if code != http.StatusOK || len(k.cleared) != 1 {
		t.Fatalf("clear answered %d %s, cleared %v", code, body, k.cleared)
	}

	if code, body := send(t, a, g, http.MethodGet, keepAlivePattern, path, ""); code != http.StatusNotFound ||
		codeOf(t, body) != api.CodeNotFound {
		t.Errorf("a cleared keep-alive read %d %s", code, body)
	}
}

// A KEEP-ALIVE IS REFUSED AS IT SHOULD BE: not offered without one configured (501), an
// interval that is no whole number of seconds and a probe billet does not run (400, in its
// words), another application's context (404), and a key without browser:contexts (403).
func TestAKeepAliveIsRefusedAsItShouldBe(t *testing.T) {
	t.Parallel()

	path := "/api/v1/browser/contexts/" + wsID(30) + "/keep-alive"
	body := `{"every_s": 21600, "probe": {"url": "https://app.example/", "signed_in": "a", "signed_out": "b"}}`
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	if code, out := send(t, keepAlivesAPI(t, twoApplications(), nil), g, http.MethodPut, keepAlivePattern, path,
		body); code != http.StatusNotImplemented || codeOf(t, out) != api.CodeNotOffered {
		t.Errorf("a keep-alive with none configured answered %d %s", code, out)
	}

	k := &fakeKeepAlives{kept: map[string]api.KeepAliveView{}}
	a := keepAlivesAPI(t, twoApplications(), k)

	if code, out := send(t, a, g, http.MethodPut, keepAlivePattern, path, `{"every_s": 0, "probe": {}}`); code !=
		http.StatusBadRequest || len(k.set) != 0 {
		t.Errorf("an interval of nothing answered %d %s", code, out)
	}

	k.err = &api.BrowserRefusal{Reason: "its URL is an https one"}

	if code, out := send(t, a, g, http.MethodPut, keepAlivePattern, path, body); code != http.StatusBadRequest ||
		!strings.Contains(string(out), "its URL is an https one") {
		t.Errorf("a refused probe answered %d %s", code, out)
	}

	k.err = nil

	if code, out := send(t, a, g, http.MethodPut, keepAlivePattern, "/api/v1/browser/contexts/"+wsID(31)+
		"/keep-alive", body); code != http.StatusNotFound {
		t.Errorf("another application's context answered %d %s", code, out)
	}

	if code, out := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodPut,
		keepAlivePattern, path, body); code != http.StatusForbidden {
		t.Errorf("a key without browser:contexts answered %d %s", code, out)
	}
}

// A KEEP-ALIVE'S SESSION IS BILLET'S: listed with keep_alive and no CDP endpoint, and its
// release refused 409 whatever the key carries, nothing asked of the controller.
func TestAKeepAlivesSessionIsBillets(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.sessions[wsID(25)] = browser.Session{ID: wsID(25), ApplicationID: wsID(7), State: browser.StateRunning,
		CreatedAt: now, StartedAt: now, Deadline: now.Add(10 * time.Minute), ContextID: wsID(30), Persist: true,
		KeepAliveRun: wsID(41)}
	a := keepAlivesAPI(t, b, nil)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions, webauth.ScopeBrowserContexts)

	code, body := send(t, a, g, http.MethodGet, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(25),
		"")

	var got api.BrowserSessionResponse
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || !got.KeepAlive || got.CDPURL != "" {
		t.Errorf("a keep-alive's session reads %d %s", code, body)
	}

	code, body = send(t, a, g, http.MethodPost, "/api/v1/browser/sessions/{id}/release",
		"/api/v1/browser/sessions/"+wsID(25)+"/release", "")
	if code != http.StatusConflict || codeOf(t, body) != api.CodeKeepAliveSession || len(b.released) != 0 {
		t.Errorf("a keep-alive's session's release answered %d %s, released %v", code, body, b.released)
	}

	// ANY OTHER SESSION SAYS NOTHING OF A KEEP-ALIVE.
	got = api.BrowserSessionResponse{}

	code, body = send(t, a, g, http.MethodGet, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20),
		"")
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || got.KeepAlive || got.CDPURL == "" {
		t.Errorf("an application's own session reads %d %s", code, body)
	}
}
