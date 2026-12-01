package edge

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// providerURL is an application's authorisation URL at a provider, its redirect the
// broker's callback, with edit's changes to its query.
func providerURL(edit func(url.Values)) string {
	q := url.Values{"client_id": {"app"}, "redirect_uri": {origin + BrokerCallbackPath}, "state": {"app-state"},
		"scope": {"profile"}}
	if edit != nil {
		edit(q)
	}

	return "https://provider.example/authorize?" + q.Encode()
}

// startSignIn starts an application's sign-in on the preview of port 3000 with the preview
// cookie, as the application's page would send the browser there.
func (pr *previewRig) startSignIn(preview *http.Cookie, to, callback string, edit func(*http.Request),
) *httptestRecorder {
	q := url.Values{"to": {to}, "callback": {callback}}

	return pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), brokerStartPath+"?"+q.Encode(),
		func(req *http.Request) {
			req.AddCookie(preview)

			if edit != nil {
				edit(req)
			}
		})
}

// ticketOf is the ticket a started sign-in sent the provider, as its state.
func ticketOf(t *testing.T, rec *httptestRecorder) string {
	t.Helper()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("the sign-in's start answered %d: %s", rec.Code, rec.Body)
	}

	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || to.Host != "provider.example" {
		t.Fatalf("the start sent the browser to %q, want the provider", rec.Header().Get("Location"))
	}

	return to.Query().Get("state")
}

// AN APPLICATION'S SIGN-IN IS BROKERED TO ITS CALLBACK: the provider is sent the ticket in
// place of the application's state and everything else as it was, and its answer reaches
// the application's callback on its preview with the application's state restored, once.
func TestAnApplicationsSignInIsBrokeredToItsCallback(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	preview := pr.openPreview(b)

	start := pr.startSignIn(preview, providerURL(nil), "/auth/callback", nil)
	ticket := ticketOf(t, start)

	to, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	q := to.Query()
	if ticket == "" || ticket == "app-state" || q.Get("client_id") != "app" || q.Get("scope") != "profile" ||
		q.Get("redirect_uri") != origin+BrokerCallbackPath || to.Path != "/authorize" {
		t.Fatalf("the provider was sent %q; want the application's request with a ticket for its state", to)
	}

	if start.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Error("the start's redirect may send the preview's URL as a referrer")
	}

	answer := BrokerCallbackPath + "?" + url.Values{"code": {"provider-code"}, "state": {ticket}}.Encode()

	back := pr.do(http.MethodGet, answer, b.send)
	if back.Code != http.StatusSeeOther {
		t.Fatalf("the callback answered %d: %s", back.Code, back.Body)
	}

	got, err := url.Parse(back.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	if got.Scheme+"://"+got.Host != "https://"+previewHostOf(3000, aWorkspace) || got.Path != "/auth/callback" ||
		got.Query().Get("code") != "provider-code" || got.Query().Get("state") != "app-state" {
		t.Fatalf("the callback forwarded to %q, want the application's callback with its own state", got)
	}

	// ONCE: the ticket is spent.
	if again := pr.do(http.MethodGet, answer, b.send); again.Code != http.StatusForbidden {
		t.Errorf("a ticket used twice answered %d, want 403", again.Code)
	}
}

// AN APPLICATION THAT SENT NO STATE IS FORWARDED NONE: the ticket never reaches it.
func TestAnApplicationWithoutAStateIsForwardedNone(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	preview := pr.openPreview(b)

	ticket := ticketOf(t, pr.startSignIn(preview, providerURL(func(q url.Values) { q.Del("state") }), "/cb", nil))

	back := pr.do(http.MethodGet, BrokerCallbackPath+"?"+url.Values{"code": {"c"}, "state": {ticket}}.Encode(),
		b.send)

	got, err := url.Parse(back.Header().Get("Location"))
	if err != nil || back.Code != http.StatusSeeOther || got.Query().Has("state") || got.Query().Get("code") != "c" {
		t.Fatalf("a sign-in without a state was forwarded to %q (%d), want no state", got, back.Code)
	}
}

// A SIGN-IN IS STARTED ONLY BY A NAVIGATION, TO A PROVIDER THAT IS NOT THE CONTROL PLANE,
// WHOSE ANSWER COMES TO THE BROKER IN A REDIRECT'S QUERY, FOR A CALLBACK ON THE PREVIEW.
func TestASignInsStartIsRefusedWhatItCannotBroker(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	preview := pr.openPreview(pr.signIn())

	for name, tc := range map[string]struct {
		to, callback string
		edit         func(*http.Request)
	}{
		"a fetch, not a navigation": {to: providerURL(nil), callback: "/cb", edit: func(req *http.Request) {
			req.Header.Set("Sec-Fetch-Mode", "cors")
		}},
		"a POST":     {to: providerURL(nil), callback: "/cb", edit: func(req *http.Request) { req.Method = http.MethodPost }},
		"plain http": {to: strings.Replace(providerURL(nil), "https://", "http://", 1), callback: "/cb"},
		"a user":     {to: strings.Replace(providerURL(nil), "https://", "https://me@", 1), callback: "/cb"},
		"a fragment": {to: providerURL(nil) + "#x", callback: "/cb"},
		"the control plane": {to: strings.Replace(providerURL(nil), "https://provider.example", origin, 1),
			callback: "/cb"},
		"the control plane on its default port": {to: strings.Replace(providerURL(nil), "https://provider.example",
			origin+":443", 1), callback: "/cb"},
		"a preview": {to: strings.Replace(providerURL(nil), "provider.example",
			previewHostOf(3000, "other"), 1), callback: "/cb"},
		"another redirect": {to: providerURL(func(q url.Values) {
			q.Set("redirect_uri", "https://provider.example/cb")
		}), callback: "/cb"},
		"two redirects": {to: providerURL(func(q url.Values) {
			q.Add("redirect_uri", "https://provider.example/cb")
		}), callback: "/cb"},
		"no redirect":             {to: providerURL(func(q url.Values) { q.Del("redirect_uri") }), callback: "/cb"},
		"two states":              {to: providerURL(func(q url.Values) { q.Add("state", "again") }), callback: "/cb"},
		"a form post":             {to: providerURL(func(q url.Values) { q.Set("response_mode", "form_post") }), callback: "/cb"},
		"a fragment's":            {to: providerURL(func(q url.Values) { q.Set("response_mode", "fragment") }), callback: "/cb"},
		"another host's callback": {to: providerURL(nil), callback: "//elsewhere.example/cb"},
		"a callback with a query": {to: providerURL(nil), callback: "/cb?x=1"},
		"the edge's own path":     {to: providerURL(nil), callback: previewSessionPath},
		"a relative callback":     {to: providerURL(nil), callback: "cb"},
	} {
		rec := pr.startSignIn(preview, tc.to, tc.callback, tc.edit)
		if rec.Code == http.StatusSeeOther {
			t.Errorf("%s: the start was sent on to %q", name, rec.Header().Get("Location"))
		}
	}
}

// A SIGN-IN'S ANSWER IS FORWARDED ONLY TO THE SESSION THAT STARTED IT, IN TIME, WHILE ITS
// WORKSPACE RUNS WHERE IT DID; ANY REFUSAL SPENDS THE TICKET.
func TestASignInsAnswerReachesOnlyTheSessionThatStartedIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		before func(pr *previewRig)
		other  bool
		none   bool
		status int
	}{
		"another session":   {other: true, status: http.StatusForbidden},
		"no session":        {none: true, status: http.StatusForbidden},
		"after ten minutes": {before: func(pr *previewRig) { pr.clock.advance(brokerTicketLife) }, status: http.StatusForbidden},
		"a workspace moved": {before: func(pr *previewRig) {
			pr.source.mu.Lock()
			t := pr.source.targets[aWorkspace]
			t.Compute = "c2"
			pr.source.targets[aWorkspace] = t
			pr.source.mu.Unlock()
		}, status: http.StatusConflict},
		"a workspace gone": {before: func(pr *previewRig) {
			pr.source.mu.Lock()
			pr.source.errs[aWorkspace] = ErrNoWorkspace
			pr.source.mu.Unlock()
		}, status: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			b := pr.signIn()
			ticket := ticketOf(t, pr.startSignIn(pr.openPreview(b), providerURL(nil), "/cb", nil))

			if tc.before != nil {
				tc.before(pr)
			}

			send := b.send
			switch {
			case tc.other:
				send = pr.signIn().send
			case tc.none:
				send = func(*http.Request) {}
			}

			answer := BrokerCallbackPath + "?" + url.Values{"code": {"c"}, "state": {ticket}}.Encode()

			if rec := pr.do(http.MethodGet, answer, send); rec.Code != tc.status ||
				rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), "c&") {
				t.Fatalf("the callback answered %d to %q, want %d and nothing forwarded", rec.Code,
					rec.Header().Get("Location"), tc.status)
			}

			// SPENT BY THE REFUSAL: the session that started it cannot use it now.
			if rec := pr.do(http.MethodGet, answer, b.send); rec.Code != http.StatusForbidden {
				t.Errorf("a ticket a refusal spent answered %d, want 403", rec.Code)
			}
		})
	}
}

// NO CODE OF THE EDGE'S OWN IS SENT TO ITSELF OR A PREVIEW: a client may not register a
// redirect there, nor use one its id carries, which an id made by hand can.
func TestTheEdgeSendsNoCodeToItselfOrAPreview(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)

	b := r.signIn()

	for _, redirect := range []string{origin + BrokerCallbackPath, origin + ":443/x"} {
		body, err := json.Marshal(map[string]any{"client_name": "c", "redirect_uris": []string{redirect}})
		if err != nil {
			t.Fatal(err)
		}

		rec := r.do(http.MethodPost, "/oauth/register", func(req *http.Request) {
			req.Body = readCloser(string(body))
			req.Header.Set("Content-Type", "application/json")
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("a registration redirecting to %s answered %d, want 400", redirect, rec.Code)
		}

		// AN ID MADE BY HAND carries what registration would refuse: authorize asks again.
		reg, err := json.Marshal(registration{Name: "c", Redirects: []string{redirect}})
		if err != nil {
			t.Fatal(err)
		}

		id := registeredPrefix + base64.RawURLEncoding.EncodeToString(reg)
		q := url.Values{"client_id": {id}, "redirect_uri": {redirect}, "response_type": {"code"},
			"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"}, "state": {"s"}}

		auth := r.do(http.MethodGet, "/oauth/authorize?"+q.Encode(), b.send)
		// REFUSED ON A PAGE, never shown for consent nor redirected to.
		if auth.Code != http.StatusBadRequest || auth.Header().Get("Location") != "" ||
			!strings.Contains(auth.Body.String(), "not to this control plane") {
			t.Errorf("authorize for a client redirecting to %s answered %d %q, want it refused on a page", redirect,
				auth.Code, auth.Header().Get("Location"))
		}
	}

	// A LOOPBACK CLIENT ON ANOTHER PORT IS NOT THE CONTROL PLANE.
	r.register("cli", "http://127.0.0.1:53123/callback")
}

// A PREVIEW'S HOST IS THE EDGE'S OWN, to which it sends no code: every name in the preview
// domain, and the control plane's own origin at its default port, but not another port.
func TestAPreviewsHostIsTheEdgesOwn(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	for raw, own := range map[string]bool{
		"https://" + previewHostOf(3000, aWorkspace) + "/cb": true,
		"https://" + previewDomain + "/cb":                   true,
		origin + "/x":                                        true,
		origin + ":443/x":                                    true,
		origin + ":8443/x":                                   false,
		"https://provider.example/cb":                        false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}

		if got := pr.srv.ownHost(u); got != own {
			t.Errorf("%s is the edge's own: %t, want %t", raw, got, own)
		}
	}
}
