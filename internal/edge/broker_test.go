package edge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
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

	// THE CODE FLOW'S ANSWER AND NOTHING ELSE (ADR-045): a token in the query, or a
	// parameter the code flow does not define, never reaches the guest's callback.
	answer := BrokerCallbackPath + "?" + url.Values{"code": {"provider-code"}, "state": {ticket},
		"iss": {"https://provider.example"}, "access_token": {"provider-token"}, "id_token": {"a.b.c"},
		"session_state": {"s"}}.Encode()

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
	if forwarded := got.Query(); forwarded.Get("iss") != "https://provider.example" || len(forwarded) != 3 {
		t.Errorf("the callback forwarded %v; want code, state and iss alone", forwarded)
	}
	// AN EMPTY FRAGMENT OF ITS OWN, so the browser carries none of the provider's redirect
	// to the guest's page, where its script would read it.
	if raw := back.Header().Get("Location"); !strings.HasSuffix(raw, "#") {
		t.Errorf("the callback's Location %q has no fragment of its own, so it inherits the provider's", raw)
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
		status       int
	}{
		"a fetch, not a navigation": {to: providerURL(nil), callback: "/cb", status: http.StatusForbidden,
			edit: func(req *http.Request) { req.Header.Set("Sec-Fetch-Mode", "cors") }},
		"a POST": {to: providerURL(nil), callback: "/cb", status: http.StatusForbidden,
			edit: func(req *http.Request) { req.Method = http.MethodPost }},
		"another site's navigation": {to: providerURL(nil), callback: "/cb", status: http.StatusForbidden,
			edit: func(req *http.Request) { req.Header.Set("Sec-Fetch-Site", "cross-site") }},
		"a same-site navigation": {to: providerURL(nil), callback: "/cb", status: http.StatusForbidden,
			edit: func(req *http.Request) { req.Header.Set("Sec-Fetch-Site", "same-site") }},
		"plain http": {to: strings.Replace(providerURL(nil), "https://", "http://", 1), callback: "/cb",
			status: http.StatusBadRequest},
		"a user": {to: strings.Replace(providerURL(nil), "https://", "https://me@", 1), callback: "/cb",
			status: http.StatusBadRequest},
		"a fragment": {to: providerURL(nil) + "#x", callback: "/cb", status: http.StatusBadRequest},
		"the control plane": {to: strings.Replace(providerURL(nil), "https://provider.example", origin, 1),
			callback: "/cb", status: http.StatusBadRequest},
		"the control plane on its default port": {to: strings.Replace(providerURL(nil), "https://provider.example",
			origin+":443", 1), callback: "/cb", status: http.StatusBadRequest},
		"a preview": {to: strings.Replace(providerURL(nil), "provider.example", previewHostOf(3000, "other"), 1),
			callback: "/cb", status: http.StatusBadRequest},
		// A BROWSER MAPS THESE TO ASCII before it resolves them: the small roman numeral and
		// the fullwidth letter to "c".
		"a host of another script": {to: strings.Replace(providerURL(nil), "provider.example",
			"\u217dp.example", 1), callback: "/cb", status: http.StatusBadRequest},
		"a fullwidth host": {to: strings.Replace(providerURL(nil), "provider.example", "\uff43p.example", 1),
			callback: "/cb", status: http.StatusBadRequest},
		"another redirect": {to: providerURL(func(q url.Values) {
			q.Set("redirect_uri", "https://provider.example/cb")
		}), callback: "/cb", status: http.StatusBadRequest},
		"two redirects": {to: providerURL(func(q url.Values) {
			q.Add("redirect_uri", "https://provider.example/cb")
		}), callback: "/cb", status: http.StatusBadRequest},
		"no redirect": {to: providerURL(func(q url.Values) { q.Del("redirect_uri") }), callback: "/cb",
			status: http.StatusBadRequest},
		"two states": {to: providerURL(func(q url.Values) { q.Add("state", "again") }), callback: "/cb",
			status: http.StatusBadRequest},
		"a form post": {to: providerURL(func(q url.Values) { q.Set("response_mode", "form_post") }), callback: "/cb",
			status: http.StatusBadRequest},
		"a fragment's": {to: providerURL(func(q url.Values) { q.Set("response_mode", "fragment") }), callback: "/cb",
			status: http.StatusBadRequest},
		"another host's callback": {to: providerURL(nil), callback: "//elsewhere.example/cb",
			status: http.StatusBadRequest},
		"a callback with a query": {to: providerURL(nil), callback: "/cb?x=1", status: http.StatusBadRequest},
		"the edge's own path":     {to: providerURL(nil), callback: previewSessionPath, status: http.StatusBadRequest},
		"the edge's own path, encoded": {to: providerURL(nil), callback: "/%5F_billet/preview/session",
			status: http.StatusBadRequest},
		"a relative callback": {to: providerURL(nil), callback: "cb", status: http.StatusBadRequest},
		"a callback a browser resolves to the edge's": {to: providerURL(nil),
			callback: "/app/../__billet/preview/session", status: http.StatusBadRequest},
		"a dot segment": {to: providerURL(nil), callback: "/./cb", status: http.StatusBadRequest},
		"the control plane on a padded port": {to: strings.Replace(providerURL(nil), "https://provider.example",
			origin+":0443", 1), callback: "/cb", status: http.StatusBadRequest},
		"an empty response mode": {to: providerURL(func(q url.Values) { q.Set("response_mode", "") }), callback: "/cb",
			status: http.StatusBadRequest},
	} {
		rec := pr.startSignIn(preview, tc.to, tc.callback, tc.edit)
		if rec.Code != tc.status || rec.Header().Get("Location") != "" {
			t.Errorf("%s: the start answered %d to %q, want %d and no redirect", name, rec.Code,
				rec.Header().Get("Location"), tc.status)
		}
	}

	// A SAME-ORIGIN NAVIGATION, AS THE APPLICATION'S OWN PAGE SENDS IT, STARTS ONE.
	rec := pr.startSignIn(preview, providerURL(nil), "/cb", func(req *http.Request) {
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	})
	if rec.Code != http.StatusSeeOther {
		t.Errorf("a sign-in started from the preview itself answered %d", rec.Code)
	}
}

// A SESSION HOLDS AT MOST previewPerParent SIGN-INS AT ONCE, and a start refused after its
// place was taken gives the place back.
func TestASessionsSignInsAreBounded(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	preview := pr.openPreview(pr.signIn())

	for i := range previewPerParent - 1 {
		if rec := pr.startSignIn(preview, providerURL(nil), "/cb", nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("sign-in %d answered %d", i+1, rec.Code)
		}
	}

	// REFUSED AFTER ITS PLACE WAS TAKEN: the preview's binding ended, and the workspace could
	// not be read again.
	pr.source.mu.Lock()
	pr.source.errs[aWorkspace] = errors.New("the ledger could not be read")
	pr.source.mu.Unlock()
	pr.source.moved()

	for range 3 {
		if rec := pr.startSignIn(preview, providerURL(nil), "/cb", nil); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a start whose workspace could not be read answered %d, want 503", rec.Code)
		}
	}

	pr.source.mu.Lock()
	delete(pr.source.errs, aWorkspace)
	pr.source.mu.Unlock()

	if rec := pr.startSignIn(preview, providerURL(nil), "/cb", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("the session's last sign-in answered %d; a refused start kept its place", rec.Code)
	}

	if rec := pr.startSignIn(preview, providerURL(nil), "/cb", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a sign-in past the session's bound answered %d, want 503", rec.Code)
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

			answer := BrokerCallbackPath + "?" + url.Values{"code": {"the-providers-secret-code"},
				"state": {ticket}}.Encode()

			if rec := pr.do(http.MethodGet, answer, send); rec.Code != tc.status ||
				rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), "the-providers-secret-code") {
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

// NO CODE OF THE EDGE'S OWN IS SENT TO ITSELF: a client may not register a redirect there,
// nor use one its id carries, which an id made by hand can. A preview's host is the edge's
// own too (TestAPreviewsHostIsTheEdgesOwn).
func TestTheEdgeSendsNoCodeToItself(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)

	b := r.signIn()

	for _, redirect := range []string{origin + BrokerCallbackPath, origin + ":443/x", origin + ":0443" + BrokerCallbackPath,
		"https://127.1" + BrokerCallbackPath} {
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
		// A BROWSER READS THESE AS 127.0.0.1, so none is told apart from an edge served there.
		"https://127.1/cb":          true,
		"https://0x7f.0.0.1/cb":     true,
		"https://2130706433/cb":     true,
		"https://127.000.000.1/cb":  true,
		"http://127.0.0.1:53123/cb": false,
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

// A MALFORMED ANSWER SPENDS EVERY TICKET IT NAMES: an answer naming its ticket twice, or
// beside a field that does not read, leaves none to be used by a well-formed one after it.
func TestAMalformedAnswerSpendsItsTicket(t *testing.T) {
	t.Parallel()

	for name, malformed := range map[string]func(ticket string) string{
		// PAST THE QUERY PARSER'S COUNT OF FIELDS, which then answers no field at all.
		"ten thousand separators": func(ticket string) string { return "state=" + ticket + strings.Repeat("&", 10000) },
		"two states":              func(ticket string) string { return "state=" + ticket + "&state=" + ticket },
		"a field that won't read": func(ticket string) string { return "state=" + ticket + "&code=%zz" },
	} {
		pr := newPreviewRig(t)
		b := pr.signIn()
		ticket := ticketOf(t, pr.startSignIn(pr.openPreview(b), providerURL(nil), "/cb", nil))

		if rec := pr.do(http.MethodGet, BrokerCallbackPath+"?"+malformed(url.QueryEscape(ticket)), b.send); rec.Code !=
			http.StatusBadRequest {
			t.Errorf("%s: the malformed answer answered %d, want 400", name, rec.Code)
		}

		answer := BrokerCallbackPath + "?" + url.Values{"code": {"c"}, "state": {ticket}}.Encode()
		if rec := pr.do(http.MethodGet, answer, b.send); rec.Code != http.StatusForbidden {
			t.Errorf("%s: the ticket a malformed answer named answered %d after, want 403", name, rec.Code)
		}
	}
}

// A SESSION THAT COULD NOT BE CHECKED IS NOT ONE THAT ENDED: the callback answers 503, and
// forwards nothing.
func TestACallbackWhoseSessionCannotBeCheckedSaysSo(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	ticket := ticketOf(t, pr.startSignIn(pr.openPreview(b), providerURL(nil), "/cb", nil))

	pr.store.mu.Lock()
	pr.store.readErr = errors.New("the ledger could not be read")
	pr.store.mu.Unlock()

	answer := BrokerCallbackPath + "?" + url.Values{"code": {"the-providers-secret-code"}, "state": {ticket}}.Encode()
	if rec := pr.do(http.MethodGet, answer, b.send); rec.Code != http.StatusServiceUnavailable ||
		rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), "the-providers-secret-code") {
		t.Errorf("a callback whose session could not be checked answered %d to %q, want 503 and nothing forwarded",
			rec.Code, rec.Header().Get("Location"))
	}
}

// A TICKET PAST ITS LIFE IS REAPED, so the bound counts only live ones.
func TestAnExpiredTicketIsReaped(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	ticketOf(t, pr.startSignIn(pr.openPreview(pr.signIn()), providerURL(nil), "/cb", nil))

	count := func() int {
		pr.srv.previews.mu.Lock()
		defer pr.srv.previews.mu.Unlock()

		return len(pr.srv.previews.tickets)
	}

	pr.srv.reapPreviews(pr.clock.Now())
	if n := count(); n != 1 {
		t.Fatalf("a live ticket was reaped: %d held", n)
	}

	pr.srv.reapPreviews(pr.clock.Now().Add(brokerTicketLife))
	if n := count(); n != 0 {
		t.Errorf("an expired ticket was kept: %d held", n)
	}
}

// A SESSION THAT ENDS WHILE THE CALLBACK READS THE WORKSPACE FORWARDS NOTHING: its grant
// ended, though its principal still reads as the owner.
func TestASessionThatEndsDuringTheCallbackForwardsNothing(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	ticket := ticketOf(t, pr.startSignIn(pr.openPreview(b), providerURL(nil), "/cb", nil))

	// ENDED AS THE CALLBACK READS THE WORKSPACE, and not before.
	var once sync.Once

	pr.source.mu.Lock()
	pr.source.onTarget = func() { once.Do(func() { pr.srv.drop(pr.store.only().ID) }) }
	pr.source.mu.Unlock()

	answer := BrokerCallbackPath + "?" + url.Values{"code": {"the-providers-secret-code"}, "state": {ticket}}.Encode()
	if rec := pr.do(http.MethodGet, answer, b.send); rec.Code != http.StatusUnauthorized ||
		rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), "the-providers-secret-code") {
		t.Errorf("a callback whose session ended as it read the workspace answered %d to %q, want 401 and "+
			"nothing forwarded", rec.Code, rec.Header().Get("Location"))
	}
}

// A PROVIDER'S REFUSAL REACHES THE CALLBACK AS THE CODE FLOW WRITES ONE, and an answer
// that repeats a field is refused rather than forwarded twice.
func TestAProvidersRefusalIsBrokeredAndARepeatIsNot(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	preview := pr.openPreview(b)

	ticket := ticketOf(t, pr.startSignIn(preview, providerURL(nil), "/cb", nil))
	refusal := url.Values{"state": {ticket}, "error": {"access_denied"}, "error_description": {"no"},
		"error_uri": {"https://provider.example/e"}, "iss": {"https://provider.example"}, "extra": {"x"}}
	back := pr.do(http.MethodGet, BrokerCallbackPath+"?"+refusal.Encode(), b.send)

	got, err := url.Parse(back.Header().Get("Location"))
	if err != nil || back.Code != http.StatusSeeOther {
		t.Fatalf("a provider's refusal answered %d to %q", back.Code, back.Header().Get("Location"))
	}
	want := url.Values{"state": {"app-state"}, "error": {"access_denied"}, "error_description": {"no"},
		"error_uri": {"https://provider.example/e"}, "iss": {"https://provider.example"}}
	if q := got.Query(); !maps.EqualFunc(q, want, slices.Equal) {
		t.Errorf("the refusal was forwarded as %v; want %v", q, want)
	}

	ticket = ticketOf(t, pr.startSignIn(preview, providerURL(nil), "/cb", nil))
	twice := BrokerCallbackPath + "?state=" + url.QueryEscape(ticket) + "&code=one&code=two"
	if again := pr.do(http.MethodGet, twice, b.send); again.Code != http.StatusBadRequest {
		t.Errorf("an answer naming two codes answered %d to %q; want 400", again.Code, again.Header().Get("Location"))
	}
}

// A SIGN-IN'S START WARNS OF WHAT ARRIVED, once its binding: a front end that adds its
// assertion on the broker's path alone is still a breach said.
func TestASignInsStartWarnsOfABreach(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	logs := &lockedLog{}
	pr.srv.opts.Log = slog.New(slog.NewTextHandler(logs, nil))
	b := pr.signIn()
	preview := pr.openPreview(b)

	start := pr.startSignIn(preview, providerURL(nil), "/cb", func(req *http.Request) {
		req.Header.Set("Cf-Access-Jwt-Assertion", "front-door")
	})
	if start.Code != http.StatusSeeOther {
		t.Fatalf("the sign-in's start answered %d: %s", start.Code, start.Body)
	}
	if n := strings.Count(logs.String(), "ADR-045"); n != 1 || !slices.Contains(warnedFields(t, logs.String()),
		"Cf-Access-Jwt-Assertion") {
		t.Errorf("a sign-in's start carrying a front end's field warned %d times: %q; want once, naming it", n,
			logs.String())
	}
}

// AN APPLICATION'S SIGN-IN IS BROKERED ONLY FOR THE WORKSPACE'S OWNER (#1322): a person it
// is shared with previews it, and a sign-in started from their preview is refused before
// any ticket is minted, since the owner's guest steers that preview and would receive
// their code.
func TestASignInIsBrokeredOnlyForTheWorkspacesOwner(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	// THE SIGNED-IN PERSON (1001) IS A VIEWER of a workspace another owns.
	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/page", func(req *http.Request) {
		req.AddCookie(preview)
	})
	if got.Code != http.StatusOK || got.Body.String() != "guest /page" {
		t.Fatalf("a viewer's preview answered %d %q, want the guest's page", got.Code, got.Body)
	}

	start := pr.startSignIn(preview, providerURL(nil), "/auth/callback", nil)
	if start.Code != http.StatusForbidden || !strings.Contains(start.Body.String(), "only for the workspace's owner") {
		t.Errorf("a viewer's sign-in started with %d %q, want 403", start.Code, start.Body)
	}

	pr.srv.previews.mu.Lock()
	tickets := len(pr.srv.previews.tickets)
	pr.srv.previews.mu.Unlock()

	if tickets != 0 {
		t.Errorf("a refused sign-in minted %d tickets", tickets)
	}
}
