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
	"github.com/junioryono/billet/internal/openapi"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeApplications answers one application and its key, or fails; it keeps the
// application's embed origins as SetEmbedOrigins was last given them, and what asked.
type fakeApplications struct {
	mu      sync.Mutex
	err     error
	asked   []string
	origins []string
	setBy   []string
}

func (f *fakeApplications) SetEmbedOrigins(_ context.Context, id, keyID string, origins []string, by string,
) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.setBy = append(f.setBy, id+" key "+keyID+" by "+by)
	if f.err != nil {
		return nil, f.err
	}
	if id != wsID(7) {
		return nil, api.ErrNoApplication
	}

	f.origins = origins

	return origins, nil
}

func (f *fakeApplications) Application(_ context.Context, id, keyID string) (api.ApplicationView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, id+"/"+keyID)
	if f.err != nil {
		return api.ApplicationView{}, f.err
	}
	if id != wsID(7) || keyID != wsID(8) {
		return api.ApplicationView{}, api.ErrNoApplication
	}

	return api.ApplicationView{ID: id, Name: "backend", OwnerLogin: "acme", OwnerID: 4242,
		OwnerType: "Organization", Quotas: application.Quotas{Contexts: 1000, ConcurrentSessions: 5,
			SessionsPerMinute: 30}, KeyID: keyID, KeyPrefix: "bak_abcdefgh", KeyLabel: "production",
		KeyScopes: []string{webauth.ScopeBrowserSessions}, KeyCreated: now, EmbedOrigins: f.origins,
		Webhook: api.WebhookView{Configured: true, Pending: 2, Failed: 1, LastFailureAt: now,
			LastFailure: "alerts: the destination answered 500"}}, nil
}

// keyGrant is an application's key's grant, carrying scopes.
func keyGrant(t *testing.T, appID, keyID string, scopes ...string) *webauth.Grant {
	t.Helper()

	g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
		Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: keyID}, scopes,
		time.Time{})
	t.Cleanup(g.End)

	return g
}

func applicationsAPI(t *testing.T, apps api.Applications) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, backend(), nil, apps, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// A KEY READS ITS OWN APPLICATION, by the ids its grant carries and nothing the
// request says; a person is refused there, and what no longer stands, or cannot be
// read, is said so.
func TestAKeyReadsItsOwnApplication(t *testing.T) {
	t.Parallel()

	apps := &fakeApplications{}
	a := applicationsAPI(t, apps)

	code, body := get(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), "/api/v1/application",
		"/api/v1/application?id="+wsID(9))
	if code != http.StatusOK {
		t.Fatalf("its own application: %d %s", code, body)
	}
	var got api.ApplicationResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != wsID(7) || got.Name != "backend" || got.Owner.ID != 4242 || got.Quotas.ConcurrentSessions != 5 ||
		got.Key.ID != wsID(8) || got.Key.Prefix != "bak_abcdefgh" || got.Key.ExpiresAt != "" ||
		strings.Join(got.Key.Scopes, " ") != webauth.ScopeBrowserSessions {
		t.Errorf("answered %+v", got)
	}

	if code, body := get(t, a, person(t, ""), "/api/v1/application", "/api/v1/application"); code !=
		http.StatusForbidden || !strings.Contains(string(body), "an application's") {
		t.Errorf("a person at the application's route: %d %s", code, body)
	}
	if code, _ := get(t, a, keyGrant(t, wsID(7), wsID(5)), "/api/v1/application", "/api/v1/application"); code !=
		http.StatusUnauthorized {
		t.Errorf("a key that no longer stands: %d", code)
	}

	apps.mu.Lock()
	apps.err = errors.New("ledger busy")
	apps.mu.Unlock()
	if code, _ := get(t, a, keyGrant(t, wsID(7), wsID(8)), "/api/v1/application", "/api/v1/application"); code !=
		http.StatusServiceUnavailable {
		t.Errorf("a ledger that cannot answer: %d", code)
	}

	apps.mu.Lock()
	defer apps.mu.Unlock()
	for _, asked := range apps.asked {
		if asked != wsID(7)+"/"+wsID(8) && asked != wsID(7)+"/"+wsID(5) {
			t.Errorf("read %s, which no grant named", asked)
		}
	}

	off := applicationsAPI(t, nil)
	if code, _ := get(t, off, keyGrant(t, wsID(7), wsID(8)), "/api/v1/application", "/api/v1/application"); code !=
		http.StatusNotImplemented {
		t.Errorf("an API reading no applications: %d", code)
	}
	if code, _ := get(t, off, person(t, ""), "/api/v1/application", "/api/v1/application"); code !=
		http.StatusNotImplemented {
		t.Errorf("a person at an API reading no applications: %d; want the same not offered", code)
	}
}

// A KEY IS NOBODY ON A PERSON'S ROUTES: the session, jobs and every workspace route
// refuse it, and the workspace backend is never asked.
func TestAKeyIsNobodyOnAPersonsRoutes(t *testing.T) {
	t.Parallel()

	ws := backend()
	a, err := api.New(&fakeJobs{}, ws, nil, &fakeApplications{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	g := keyGrant(t, wsID(7), wsID(8), webauth.ApplicationScopes()...)

	for _, c := range []struct{ method, pattern, target, body string }{
		{http.MethodGet, "/api/v1/session", "/api/v1/session", ""},
		{http.MethodGet, "/api/v1/jobs", "/api/v1/jobs", ""},
		{http.MethodGet, "/api/v1/jobs/{lease}", "/api/v1/jobs/" + lease(1), ""},
		{http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", ""},
		{http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/" + wsID(1), ""},
		{http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces", `{"repository":"acme/api","name":"n"}`},
		{http.MethodDelete, "/api/v1/workspaces/{id}", "/api/v1/workspaces/" + wsID(1), ""},
		{http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", ""},
		{http.MethodPost, "/api/v1/secrets", "/api/v1/secrets", `{`},
		{http.MethodPut, "/api/v1/secrets/{id}/value", "/api/v1/secrets/" + wsID(1) + "/value", `{`},
		// A BODY THAT DOES NOT PARSE is never read for an application: the refusal is
		// the principal's, not the body's.
		{http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces", `{`},
		{http.MethodPost, "/api/v1/workspaces/{id}/fork", "/api/v1/workspaces/" + wsID(1) + "/fork", `{`},
		{http.MethodPost, "/api/v1/workspaces/{id}/suspend", "/api/v1/workspaces/" + wsID(1) + "/suspend", ""},
	} {
		code, body := send(t, a, g, c.method, c.pattern, c.target, c.body)
		if code != http.StatusForbidden || !strings.Contains(string(body), "an application's key acts for its") {
			t.Errorf("%s %s with a key: %d %s", c.method, c.target, code, body)
		}
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if len(ws.created)+len(ws.requests)+len(ws.ownerIDs)+ws.checkouts != 0 {
		t.Errorf("the workspace backend was asked for an application: %v %v %v %d", ws.created, ws.requests,
			ws.ownerIDs, ws.checkouts)
	}
}

// A ROUTE OF AN APPLICATION'S ADMITS ONLY A KEY CARRYING ITS SCOPE, a person
// never, and names the scope a key lacks.
func TestRequireApplicationHoldsAKeyToItsScope(t *testing.T) {
	t.Parallel()

	sessions := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)
	if r := api.RequireApplication(sessions, webauth.ScopeBrowserSessions); r != nil {
		t.Errorf("a key carrying the scope: %+v", r)
	}
	if r := api.RequireApplication(sessions, ""); r != nil {
		t.Errorf("a key on a route needing no scope: %+v", r)
	}
	if r := api.RequireApplication(sessions, webauth.ScopeBrowserContexts); r == nil ||
		r.Status != http.StatusForbidden || !strings.Contains(r.Message, webauth.ScopeBrowserContexts) {
		t.Errorf("a key without the scope: %+v", r)
	}
	if r := api.RequireApplication(person(t, ""), ""); r == nil || r.Status != http.StatusForbidden {
		t.Errorf("a person: %+v", r)
	}
	if r := api.RequireApplication(person(t, "tok", webauth.ScopeBrowserSessions), webauth.ScopeBrowserSessions); r ==
		nil {
		t.Error("a person's token carrying the scope's name passed as an application")
	}
	noApp := keyGrant(t, "", wsID(8), webauth.ScopeBrowserSessions)
	if r := api.RequireApplication(noApp, webauth.ScopeBrowserSessions); r == nil {
		t.Error("a key's grant naming no application passed")
	}
}

// A QUOTA'S REFUSAL IS 429, NAMES THE QUOTA, says when to try again for a rate,
// and is the document's error shape.
func TestAQuotasRefusalSaysWhich(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		err   *application.Exceeded
		retry string
	}{
		{&application.Exceeded{Which: application.QuotaConcurrentSessions, Limit: 5}, ""},
		{&application.Exceeded{Which: application.QuotaSessionsPerMinute, Limit: 30, RetryAfter: 1200 * time.Millisecond},
			"2"},
		{&application.Exceeded{Which: application.QuotaContexts, Limit: 1000}, ""},
	} {
		rec := httptest.NewRecorder()
		api.WriteQuotaRefusal(rec, c.err)

		var got api.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusTooManyRequests || got.Error.Code != api.CodeQuotaExceeded ||
			got.Error.Quota != c.err.Which || got.Error.Message != c.err.Error() ||
			rec.Header().Get("Retry-After") != c.retry {
			t.Errorf("%s: %d %+v Retry-After %q", c.err.Which, rec.Code, got, rec.Header().Get("Retry-After"))
		}

		// NO ROUTE ANSWERS 429 YET (#1022's sessions will), so the body is held to the
		// one error shape every refusal of the document shares.
		if err := openapi.Validate(schema(t), http.MethodGet, "/api/v1/application", http.StatusForbidden,
			rec.Body.Bytes()); err != nil {
			t.Errorf("%s: the refusal is not the document's error shape: %v", c.err.Which, err)
		}
	}

	// THE RULE AND THE ANSWER TOGETHER: 1.4 s left in the minute is a Retry-After of
	// 2, never 1, which would send a client back while the window is still shut.
	quotas := application.Quotas{Contexts: 1, ConcurrentSessions: 10, SessionsPerMinute: 3}
	err := quotas.AdmitSession(0, []time.Time{now, now.Add(-time.Second), now.Add(-time.Minute + 1400*time.Millisecond)}, now)
	var ex *application.Exceeded
	if !errors.As(err, &ex) {
		t.Fatalf("the rate's refusal: %v", err)
	}
	rec := httptest.NewRecorder()
	api.WriteQuotaRefusal(rec, ex)
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("1.4 s left answered Retry-After %q; want 2", got)
	}
}

// THE DOCUMENT OFFERS AN APPLICATION'S ROUTE ONLY AN APPLICATION'S KEY (#1124),
// since a person's session or token is refused there, and every other route a
// person's credentials; the person's bearer scheme names no application key.
func TestTheApplicationsRouteOffersOnlyAnApplicationsKey(t *testing.T) {
	t.Parallel()

	var doc struct {
		Paths map[string]map[string]struct {
			Security []map[string][]string `json:"security"`
		} `json:"paths"`
		Components struct {
			SecuritySchemes map[string]struct {
				Type, Scheme, Description string
			} `json:"securitySchemes"`
		} `json:"components"`
		Security []map[string][]string `json:"security"`
	}
	if err := json.Unmarshal(schema(t), &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.Paths["/api/v1/application"]["get"].Security
	if len(got) != 1 || len(got[0]) != 1 || got[0]["applicationKey"] == nil {
		t.Errorf("GET /api/v1/application offers %v; want the applicationKey scheme alone", got)
	}
	schemes := doc.Components.SecuritySchemes
	if key := schemes["applicationKey"]; key.Type != "http" || key.Scheme != "bearer" ||
		!strings.Contains(key.Description, "bak_") {
		t.Errorf("the applicationKey scheme is %+v", key)
	}
	if strings.Contains(schemes["bearer"].Description, "bak_") {
		t.Errorf("the person's bearer scheme still names an application's key: %q", schemes["bearer"].Description)
	}
	if s := doc.Paths["/api/v1/jobs"]["get"].Security; s != nil {
		t.Errorf("GET /api/v1/jobs overrides the document's schemes with %v", s)
	}
	// A PERSON'S ROUTES ARE OFFERED A PERSON'S CREDENTIALS ALONE: the document's
	// alternatives are the session and the person's bearer, never a key.
	if got, err := json.Marshal(doc.Security); err != nil || string(got) != `[{"session":[]},{"bearer":[]}]` {
		t.Errorf("the document offers %s, %v; want the session, then the person's bearer, and nothing anonymous",
			got, err)
	}
}

// WHERE AN APPLICATION'S DELIVERIES STAND IS SHOWN TO A KEY THAT READS ITS EVENTS, and to
// no other: the counts and the last failure's words, never its address.
func TestAnApplicationsWebhookIsShownToAKeyThatReadsItsEvents(t *testing.T) {
	t.Parallel()

	a := applicationsAPI(t, &fakeApplications{})

	code, body := get(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead), "/api/v1/application",
		"/api/v1/application")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}

	var got api.ApplicationResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if w := got.Webhook; w == nil || !w.Configured || w.Pending != 2 || w.Failed != 1 ||
		w.LastFailure != "alerts: the destination answered 500" || w.LastFailureAt != now.UTC().Format(time.RFC3339) {
		t.Fatalf("a key reading events was shown %+v", got.Webhook)
	}

	code, body = get(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), "/api/v1/application",
		"/api/v1/application")
	if code != http.StatusOK || strings.Contains(string(body), `"webhook"`) {
		t.Fatalf("a key that does not read events was shown %d %s", code, body)
	}
}
