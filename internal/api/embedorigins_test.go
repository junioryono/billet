package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
)

const embedPath = "/api/v1/application/embed-origins"

// AN APPLICATION SETS ITS OWN EMBED ORIGINS WITH browser:embed (#1026, ADR-050): the
// list is replaced whole, held to the parser before anything is written, for the
// application its grant carries and nothing its request says; the answer and the
// application's own read show it as kept.
func TestAnApplicationSetsItsOwnEmbedOrigins(t *testing.T) {
	t.Parallel()

	apps := &fakeApplications{}
	a := applicationsAPI(t, apps)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserEmbed)

	code, body := send(t, a, g, http.MethodPut, embedPath, embedPath+"?id="+wsID(9),
		`{"origins": ["https://B.example", "https://a.example:8443"]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT embed origins: %d %s", code, body)
	}

	var set api.EmbedOriginsResponse
	if err := json.Unmarshal(body, &set); err != nil {
		t.Fatal(err)
	}

	want := []string{"https://a.example:8443", "https://b.example"}
	if !slices.Equal(set.EmbedOrigins, want) {
		t.Errorf("answered %q, want %q", set.EmbedOrigins, want)
	}

	apps.mu.Lock()
	setBy := slices.Clone(apps.setBy)
	apps.mu.Unlock()

	if len(setBy) != 1 || setBy[0] != wsID(7)+" key "+wsID(8)+" by application "+wsID(7)+" key "+wsID(8) {
		t.Errorf("wrote %q; want the grant's application, by its key", setBy)
	}

	code, body = get(t, a, keyGrant(t, wsID(7), wsID(8)), "/api/v1/application", "/api/v1/application")

	var got api.ApplicationResponse
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || !slices.Equal(got.EmbedOrigins, want) {
		t.Errorf("the application reads %d %s; want embed_origins %q", code, body, want)
	}

	// AN EMPTY LIST FRAMES NOWHERE, and is answered as one.
	code, body = send(t, a, g, http.MethodPut, embedPath, embedPath, `{"origins": []}`)
	if code != http.StatusOK || !strings.Contains(string(body), `"embed_origins":[]`) {
		t.Errorf("an empty list: %d %s", code, body)
	}

	code, body = get(t, a, keyGrant(t, wsID(7), wsID(8)), "/api/v1/application", "/api/v1/application")
	if code != http.StatusOK || !strings.Contains(string(body), `"embed_origins":[]`) {
		t.Errorf("an application with none reads %d %s; want an empty embed_origins", code, body)
	}
}

// WHAT THE PARSER REFUSES, OR A KEY WITHOUT THE SCOPE, WRITES NOTHING: each refusal says
// why, and the store is never asked.
func TestAnEmbedOriginsRefusalWritesNothing(t *testing.T) {
	t.Parallel()

	apps := &fakeApplications{}
	a := applicationsAPI(t, apps)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserEmbed)

	for _, c := range []struct{ body, why string }{
		{`{"origins": ["http://a.example"]}`, "https://"},
		{`{"origins": ["https://*.a.example"]}`, "character other than"},
		{`{"origins": ["https://a.example/"]}`, "character other than"},
		{`{"origins": ["https://a.example", "https://A.example"]}`, "names the same origin"},
		{`{"origins": ["https://a.example:443"]}`, "443"},
		{`{}`, "origins is required"},
		{`{"origins": null}`, "names a member"},
		{`{"origins": "https://a.example"}`, "not the JSON object"},
		{`{"origins": [], "more": 1}`, "names a member"},
	} {
		code, body := send(t, a, g, http.MethodPut, embedPath, embedPath, c.body)
		if code != http.StatusBadRequest || !strings.Contains(string(body), c.why) {
			t.Errorf("%s: %d %s; want 400 saying %q", c.body, code, body, c.why)
		}
	}

	many := make([]string, 17)
	for i := range many {
		many[i] = `"https://a` + strings.Repeat("b", i) + `.example"`
	}

	if code, body := send(t, a, g, http.MethodPut, embedPath, embedPath,
		`{"origins": [`+strings.Join(many, ",")+`]}`); code != http.StatusBadRequest ||
		!strings.Contains(string(body), "at most 16") {
		t.Errorf("17 origins: %d %s", code, body)
	}

	for _, scopes := range [][]string{{webauth.ScopeBrowserSessions, webauth.ScopeBrowserLiveView}, nil} {
		if code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), scopes...), http.MethodPut, embedPath, embedPath,
			`{"origins": []}`); code != http.StatusForbidden || !strings.Contains(string(body), webauth.ScopeBrowserEmbed) {
			t.Errorf("a key carrying %q: %d %s; want 403 naming %s", scopes, code, body, webauth.ScopeBrowserEmbed)
		}
	}

	if code, _ := send(t, a, person(t, "", webauth.ScopeWorkspaces), http.MethodPut, embedPath, embedPath,
		`{"origins": []}`); code != http.StatusForbidden {
		t.Errorf("a person: %d; want 403", code)
	}

	// AN APPLICATION'S PRINCIPAL WITH NO KEY ID IS NO KEY: the write is held to the key that
	// asked, and there would be none.
	if code, _ := send(t, a, keyGrant(t, wsID(7), "", webauth.ScopeBrowserEmbed), http.MethodPut, embedPath,
		embedPath, `{"origins": []}`); code != http.StatusForbidden {
		t.Errorf("a key with no id: %d; want 403", code)
	}

	apps.mu.Lock()
	setBy := slices.Clone(apps.setBy)
	apps.mu.Unlock()

	if len(setBy) != 0 {
		t.Errorf("a refused request reached the store: %q", setBy)
	}
}

// AN APPLICATION GONE IS ANSWERED AS ITS KEY'S END, a ledger that cannot answer as
// could-not-tell, and an API taking no applications' keys as a route it does not offer.
func TestAnEmbedOriginsWriteSaysWhatCouldNotBeDone(t *testing.T) {
	t.Parallel()

	apps := &fakeApplications{}
	a := applicationsAPI(t, apps)

	if code, _ := send(t, a, keyGrant(t, wsID(6), wsID(8), webauth.ScopeBrowserEmbed), http.MethodPut, embedPath,
		embedPath, `{"origins": []}`); code != http.StatusUnauthorized {
		t.Errorf("an application gone: %d; want 401", code)
	}

	// TOO MANY CHANGES IN A MINUTE: 429, naming the bound.
	apps.mu.Lock()
	apps.err = fmt.Errorf("alloc: %w", &application.Exceeded{Which: application.QuotaEmbedOriginChanges,
		Limit: application.EmbedOriginChangesPerMinute, RetryAfter: 30 * time.Second})
	apps.mu.Unlock()

	if code, body := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserEmbed), http.MethodPut, embedPath,
		embedPath, `{"origins": []}`); code != http.StatusTooManyRequests ||
		!strings.Contains(string(body), `"quota":"embed_origin_changes"`) {
		t.Errorf("changes past the bound: %d %s; want 429 naming embed_origin_changes", code, body)
	}

	apps.mu.Lock()
	apps.err = errors.New("ledger busy")
	apps.mu.Unlock()

	if code, _ := send(t, a, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserEmbed), http.MethodPut, embedPath,
		embedPath, `{"origins": []}`); code != http.StatusServiceUnavailable {
		t.Errorf("a ledger that cannot answer: %d; want 503", code)
	}

	off := applicationsAPI(t, nil)
	if code, _ := send(t, off, keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserEmbed), http.MethodPut, embedPath,
		embedPath, `{"origins": []}`); code != http.StatusNotImplemented {
		t.Errorf("an API reading no applications: %d; want 501", code)
	}
}
