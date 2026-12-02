package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/openapi"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeContexts holds application 7's context 30 and application 9's context 31.
type fakeContexts struct {
	mu       sync.Mutex
	contexts map[string]api.BrowserContextView
	created  []api.ContextCreate
	deleted  []string
	// asked is the application each read named.
	asked []string
	err   error
}

func twoApplicationsContexts() *fakeContexts {
	return &fakeContexts{contexts: map[string]api.BrowserContextView{
		wsID(30): {Context: browser.Context{ID: wsID(30), ApplicationID: wsID(7), ExternalID: "user-1",
			PinnedChrome: "158.0.7600.12", CreatedAt: now}, Status: browser.StatusReady,
			Ready:    &browser.Version{ID: wsID(32), PlainSize: 4096, SettledAt: now},
			Identity: map[string]any{"locale": "en-US"}, GuestReport: map[string]any{"cpus": float64(2)}},
		wsID(31): {Context: browser.Context{ID: wsID(31), ApplicationID: wsID(9), ExternalID: "user-1",
			CreatedAt: now}, Status: browser.StatusEmpty},
	}}
}

func (f *fakeContexts) Create(_ context.Context, req api.ContextCreate) (api.BrowserContextView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.created = append(f.created, req)
	if f.err != nil {
		return api.BrowserContextView{}, f.err
	}

	return api.BrowserContextView{Context: browser.Context{ID: wsID(33), ApplicationID: req.ApplicationID,
		ExternalID: req.ExternalID, CreatedAt: now}, Status: browser.StatusEmpty}, nil
}

func (f *fakeContexts) Context(_ context.Context, applicationID, id string) (api.BrowserContextView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, applicationID)

	if f.err != nil {
		return api.BrowserContextView{}, f.err
	}

	// ANOTHER APPLICATION'S IS ANSWERED HERE, as a ledger that did not scope its read would,
	// so the API's own check is what refuses it.
	v, ok := f.contexts[id]
	if !ok {
		return api.BrowserContextView{}, api.ErrNoContext
	}

	return v, nil
}

func (f *fakeContexts) ByExternalID(_ context.Context, applicationID, externalID string) (api.BrowserContextView,
	error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return api.BrowserContextView{}, f.err
	}

	for id := range f.contexts {
		if v := f.contexts[id]; v.Context.ApplicationID == applicationID && v.Context.ExternalID == externalID {
			return v, nil
		}
	}

	return api.BrowserContextView{}, api.ErrNoContext
}

func (f *fakeContexts) Delete(_ context.Context, applicationID, id, _ string) (api.BrowserContextView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, applicationID)

	if f.err != nil {
		return api.BrowserContextView{}, f.err
	}

	v, ok := f.contexts[id]
	if !ok || v.Context.ApplicationID != applicationID {
		return api.BrowserContextView{}, api.ErrNoContext
	}

	f.deleted = append(f.deleted, id)
	v.Context.DeletedAt = now

	return v, nil
}

func contextsAPI(t *testing.T, c api.Contexts) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now },
		api.WithBrowsers(twoApplications(), "https://edge.example"), api.WithContexts(c))
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// A KEY CREATES AND READS ITS OWN APPLICATION'S CONTEXTS, by the ids its grant carries,
// and never its contents: its status, identity, Chrome and when its READY version was
// saved.
func TestAKeyCreatesAndReadsItsApplicationsContexts(t *testing.T) {
	t.Parallel()

	c := twoApplicationsContexts()
	a := contextsAPI(t, c)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	code, body := send(t, a, g, http.MethodPost, "/api/v1/browser/contexts", "/api/v1/browser/contexts",
		`{"external_id": "user-2", "identity": {"locale": "fr-FR"}, "egress_pool": "eu"}`)
	if code != http.StatusCreated {
		t.Fatalf("create answered %d %s", code, body)
	}

	if len(c.created) != 1 || c.created[0].ApplicationID != wsID(7) || c.created[0].KeyID != wsID(8) ||
		c.created[0].ExternalID != "user-2" || string(c.created[0].Identity) != `{"locale":"fr-FR"}` ||
		c.created[0].EgressPool != "eu" {
		t.Errorf("the creation asked %+v", c.created)
	}

	code, body = send(t, a, g, http.MethodGet, "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+wsID(30),
		"")

	var got api.BrowserContextResponse
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("get answered %d %s", code, body)
	}

	if got.Status != "ready" || got.Chrome != "158.0.7600.12" || got.Ready == nil || got.Ready.SizeBytes != 4096 ||
		got.Ready.SavedAt == "" || got.Identity["locale"] != "en-US" || got.GuestReport["cpus"] != float64(2) {
		t.Errorf("the context reads %+v", got)
	}

	code, body = send(t, a, g, http.MethodGet, "/api/v1/browser/contexts", "/api/v1/browser/contexts?external_id=user-1",
		"")

	var found api.BrowserContextList
	if err := json.Unmarshal(body, &found); code != http.StatusOK || err != nil || len(found.Contexts) != 1 ||
		found.Contexts[0].ID != wsID(30) {
		t.Errorf("a lookup by external id answered %d %s", code, body)
	}

	// NONE OF ITS EXTERNAL ID is an empty list, never another application's.
	code, body = send(t, a, g, http.MethodGet, "/api/v1/browser/contexts", "/api/v1/browser/contexts?external_id=nobody",
		"")
	if err := json.Unmarshal(body, &found); code != http.StatusOK || err != nil || len(found.Contexts) != 0 {
		t.Errorf("a lookup of no context answered %d %s", code, body)
	}
}

// ANOTHER APPLICATION'S CONTEXT IS ONE THAT DOES NOT EXIST, to a read and a delete alike,
// and nothing of it is deleted.
func TestAnotherApplicationsContextIsNone(t *testing.T) {
	t.Parallel()

	c := twoApplicationsContexts()
	a := contextsAPI(t, c)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		code, body := send(t, a, g, method, "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+wsID(31), "")
		if code != http.StatusNotFound || codeOf(t, body) != api.CodeNotFound {
			t.Errorf("%s of another application's context answered %d %s", method, code, body)
		}
	}

	if len(c.deleted) != 0 {
		t.Errorf("another application's context was deleted: %v", c.deleted)
	}

	// EACH READ IS SCOPED BY THE KEY'S APPLICATION, so the ledger refuses another's first.
	for _, asked := range c.asked {
		if asked != wsID(7) {
			t.Errorf("a read named application %q, want the key's own", asked)
		}
	}

	if len(c.asked) == 0 {
		t.Error("no read named an application")
	}
}

// A CONTEXT'S REFUSALS ARE ITS OWN: an external id the application has is 409 naming the
// context that has it, one held by a persisting session refuses its deletion 409, the
// contexts quota is 429 naming it, and a request billet does not offer is 400 in its words.
func TestAContextIsRefusedAsItShouldBe(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	for name, tc := range map[string]struct {
		err          error
		method, body string
		code         int
		reply        string
	}{
		"an external id it has": {&api.ContextExists{ID: wsID(30)}, http.MethodPost, `{"external_id": "user-1"}`,
			http.StatusConflict, api.CodeContextExists},
		"its quota": {&application.Exceeded{Which: application.QuotaContexts, Limit: 1}, http.MethodPost,
			`{"external_id": "user-2"}`, http.StatusTooManyRequests, api.CodeQuotaExceeded},
		"not one offered": {&api.BrowserRefusal{Reason: "stealth is not offered"}, http.MethodPost,
			`{"external_id": "user-2", "stealth": true}`, http.StatusBadRequest, api.CodeBadRequest},
		"a null body":         {nil, http.MethodPost, `null`, http.StatusBadRequest, api.CodeBadRequest},
		"its writer holds it": {api.ErrContextLocked, http.MethodDelete, ``, http.StatusConflict, api.CodeContextLocked},
		"its application gone": {api.ErrNoApplication, http.MethodPost, `{"external_id": "user-2"}`,
			http.StatusUnauthorized, api.CodeUnauthenticated},
	} {
		c := twoApplicationsContexts()
		c.err = tc.err
		a := contextsAPI(t, c)

		pattern, target := "/api/v1/browser/contexts", "/api/v1/browser/contexts"
		if tc.method == http.MethodDelete {
			pattern, target = "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+wsID(30)
		}

		code, body := send(t, a, g, tc.method, pattern, target, tc.body)
		if code != tc.code || codeOf(t, body) != tc.reply {
			t.Errorf("%s: answered %d %s, want %d %s", name, code, body, tc.code, tc.reply)
		}

		if tc.reply == api.CodeContextExists && !strings.Contains(string(body), `"context_id":"`+wsID(30)+`"`) {
			t.Errorf("%s: the refusal names no context: %s", name, body)
		}
	}
}

// A CONTEXT IS AN APPLICATION'S, REACHED WITH browser:contexts: a key without it is 403
// naming it, a person is refused, and a control plane that keeps none offers none.
func TestAContextIsReachedOnlyWithItsScope(t *testing.T) {
	t.Parallel()

	a := contextsAPI(t, twoApplicationsContexts())

	code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodGet,
		"/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+wsID(30), "")
	if code != http.StatusForbidden || !strings.Contains(string(body), webauth.ScopeBrowserContexts) {
		t.Errorf("a key without browser:contexts answered %d %s", code, body)
	}

	plain, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now },
		api.WithBrowsers(twoApplications(), "https://edge.example"))
	if err != nil {
		t.Fatal(err)
	}

	code, body = send(t, plain, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts), http.MethodGet,
		"/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+wsID(30), "")
	if code != http.StatusNotImplemented || codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("a control plane that keeps no contexts answered %d %s", code, body)
	}
}

// A START OF A CONTEXT WHOSE SAVE IS IN FLIGHT IS TOLD WHEN TO ASK AGAIN: 409
// context_not_ready and a Retry-After in whole seconds, rounded up.
func TestAStartMidSaveIsToldWhenToAskAgain(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.err = &api.ContextNotReady{RetryAfter: 1500 * time.Millisecond}
	a := browsersAPI(t, b)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/browser/sessions",
		strings.NewReader(`{"context_id": "`+wsID(30)+`", "persist": true}`))
	req = req.WithContext(webauth.WithGrant(req.Context(), keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions,
		webauth.ScopeBrowserContexts)))
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	if err := openapi.Validate(schema(t), http.MethodPost, "/api/v1/browser/sessions", rec.Code,
		rec.Body.Bytes()); err != nil {
		t.Errorf("the answer is not the document's: %v", err)
	}

	if rec.Code != http.StatusConflict || rec.Header().Get("Retry-After") != "2" ||
		codeOf(t, rec.Body.Bytes()) != api.CodeContextNotReady {
		t.Errorf("a start mid-save answered %d, Retry-After %q, %s", rec.Code, rec.Header().Get("Retry-After"),
			rec.Body)
	}

	if len(b.started) != 1 || b.started[0].ContextID != wsID(30) || !b.started[0].Persist {
		t.Errorf("the start asked %+v, want its context and persist carried", b.started)
	}
}

// A SESSION SAYS WHICH CONTEXT IT STARTED FROM, WHICH VERSION IT RESTORED, AND THAT ITS
// SAVE WAS LOST, so an application learns its end user's sign-in was not kept.
func TestASessionSaysWhatBecameOfItsContext(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.sessions[wsID(22)] = browser.Session{ID: wsID(22), ApplicationID: wsID(7), State: browser.StateReleased,
		CreatedAt: now, Deadline: now.Add(time.Hour), ContextID: wsID(30), FromVersion: wsID(32),
		Detail: browser.SaveLostDetail + "its compute ended before its save was kept"}
	a := browsersAPI(t, b)

	code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodGet,
		"/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(22), "")

	var got api.BrowserSessionResponse
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("get answered %d %s", code, body)
	}

	if got.ContextID != wsID(30) || got.FromVersion != wsID(32) || got.Persist || !got.SaveLost {
		t.Errorf("the session reads %+v, want its context, its version, no persisting and its save lost", got)
	}
}

// A CONTEXT THAT COULD NOT BE READ OR WRITTEN IS COULD-NOT-TELL, on every route: 503,
// never a context that does not exist and never one answered.
func TestAContextThatCannotBeReadIsCouldNotTell(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	for name, tc := range map[string]struct{ method, pattern, target, body string }{
		"create": {http.MethodPost, "/api/v1/browser/contexts", "/api/v1/browser/contexts",
			`{"external_id": "user-2"}`},
		"find": {http.MethodGet, "/api/v1/browser/contexts", "/api/v1/browser/contexts?external_id=user-1", ""},
		"get":  {http.MethodGet, "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/" + wsID(30), ""},
		"delete": {http.MethodDelete, "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/" + wsID(30),
			""},
	} {
		c := twoApplicationsContexts()
		c.err = errors.New("the ledger did not answer")
		a := contextsAPI(t, c)

		code, body := send(t, a, g, tc.method, tc.pattern, tc.target, tc.body)
		if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable {
			t.Errorf("%s: answered %d %s, want 503 unavailable", name, code, body)
		}

		if strings.Contains(string(body), "ledger") {
			t.Errorf("%s: the refusal quotes the error: %s", name, body)
		}
	}
}

// A SESSION OF A CONTEXT NEEDS browser:contexts BESIDE browser:sessions: it restores the
// context's saved state into a browser its key drives, and one that persists writes it. A
// key without it is refused 403 naming it, and nothing is asked of the controller.
func TestASessionOfAContextNeedsTheContextsScope(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"a context":        `{"context_id": "` + wsID(30) + `"}`,
		"persisting alone": `{"persist": true}`,
		"persisting":       `{"context_id": "` + wsID(30) + `", "persist": true}`,
	} {
		b := twoApplications()
		a := browsersAPI(t, b)

		code, answer := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodPost,
			"/api/v1/browser/sessions", "/api/v1/browser/sessions", body)
		if code != http.StatusForbidden || !strings.Contains(string(answer), webauth.ScopeBrowserContexts) {
			t.Errorf("%s: a key without browser:contexts answered %d %s", name, code, answer)
		}

		if len(b.started) != 0 {
			t.Errorf("%s: a refused start was asked of the controller: %+v", name, b.started)
		}
	}

	// A FRESH PROFILE NEEDS NO MORE THAN browser:sessions.
	b := twoApplications()

	code, answer := send(t, browsersAPI(t, b), keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions),
		http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions", `{}`)
	if code != http.StatusCreated {
		t.Errorf("a fresh profile's start answered %d %s", code, answer)
	}
}

// A LIVE VIEW'S MINT SAYS WHETHER ITS KEY CARRIES browser:contexts, and a view of a
// context's session refused for want of it answers 403 naming the scope.
func TestALiveViewsMintCarriesTheContextsScope(t *testing.T) {
	t.Parallel()

	for name, scopes := range map[string][]string{
		"without browser:contexts": {webauth.ScopeBrowserLiveView},
		"with browser:contexts":    {webauth.ScopeBrowserLiveView, webauth.ScopeBrowserContexts},
	} {
		b := twoApplications()
		a := browsersAPI(t, b)

		code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), scopes...), http.MethodPost,
			"/api/v1/browser/sessions/{id}/live-view", "/api/v1/browser/sessions/"+wsID(20)+"/live-view",
			`{"mode": "input"}`)
		if code != http.StatusCreated || len(b.minted) != 1 || b.minted[0].Contexts != (len(scopes) == 2) {
			t.Errorf("%s: answered %d %s, and asked %+v", name, code, body, b.minted)
		}
	}

	b := twoApplications()
	b.liveViews.err = api.ErrLiveViewOfContext
	a := browsersAPI(t, b)

	code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserLiveView), http.MethodPost,
		"/api/v1/browser/sessions/{id}/live-view", "/api/v1/browser/sessions/"+wsID(20)+"/live-view",
		`{"mode": "input"}`)
	if code != http.StatusForbidden || !strings.Contains(string(body), webauth.ScopeBrowserContexts) {
		t.Errorf("a view of a context's session without the scope answered %d %s", code, body)
	}
}

// A PERSISTING SESSION'S RELEASE IS A WRITE OF ITS CONTEXT: its profile is saved into the
// context when it is asked, so a key without browser:contexts is refused 403 and nothing
// is released; a key with it releases the session.
func TestAPersistingSessionsReleaseNeedsTheContextsScope(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.sessions[wsID(23)] = browser.Session{ID: wsID(23), ApplicationID: wsID(7), State: browser.StateRunning,
		CreatedAt: now, StartedAt: now, Deadline: now.Add(time.Hour), ContextID: wsID(30), Persist: true}
	a := browsersAPI(t, b)

	code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodPost,
		"/api/v1/browser/sessions/{id}/release", "/api/v1/browser/sessions/"+wsID(23)+"/release", "")
	if code != http.StatusForbidden || !strings.Contains(string(body), webauth.ScopeBrowserContexts) {
		t.Errorf("a sessions-only key's release of a persisting session answered %d %s", code, body)
	}

	if len(b.released) != 0 {
		t.Fatalf("a refused release was asked of the controller: %v", b.released)
	}

	code, body = send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions, webauth.ScopeBrowserContexts),
		http.MethodPost, "/api/v1/browser/sessions/{id}/release", "/api/v1/browser/sessions/"+wsID(23)+"/release", "")
	if code != http.StatusAccepted || len(b.released) != 1 {
		t.Errorf("a key with browser:contexts answered %d %s, released %v", code, body, b.released)
	}

	// ONE THAT NEVER STARTED SAVES NOTHING, and any of its application's keys releases it.
	b.sessions[wsID(24)] = browser.Session{ID: wsID(24), ApplicationID: wsID(7), State: browser.StateStarting,
		CreatedAt: now, Deadline: now.Add(time.Hour), ContextID: wsID(30), Persist: true}

	code, body = send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), http.MethodPost,
		"/api/v1/browser/sessions/{id}/release", "/api/v1/browser/sessions/"+wsID(24)+"/release", "")
	if code != http.StatusAccepted || len(b.released) != 2 {
		t.Errorf("a sessions-only key's release of a persisting session never started answered %d %s", code, body)
	}
}
