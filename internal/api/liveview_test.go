package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/webauth"
)

// liveViews is a fakeBrowsers' live views: what was minted, what revoked, and every
// mint's and revoke's answer when set.
type liveViews struct {
	mu      sync.Mutex
	minted  []api.LiveViewMint
	revoked []string // each as application/key/view
	err     error
}

func (l *liveViews) MintLiveView(_ context.Context, req api.LiveViewMint) (api.LiveViewMinted, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.minted = append(l.minted, req)
	if l.err != nil {
		return api.LiveViewMinted{}, l.err
	}

	// AN EXPIRY OF A FRACTION OF A SECOND, which the answer must keep.
	return api.LiveViewMinted{View: browser.LiveView{ID: wsID(60), SessionID: req.SessionID,
		ApplicationID: req.ApplicationID, KeyID: req.KeyID, Mode: req.Mode, CreatedAt: now,
		ExpiresAt: now.Add(req.TTL + 250*time.Millisecond)}, Token: webauth.Secret(webauth.LiveViewTokenPrefix + "secret")}, nil
}

func (l *liveViews) RevokeLiveView(_ context.Context, applicationID, keyID, id, _ string) (browser.LiveView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.revoked = append(l.revoked, applicationID+"/"+keyID+"/"+id)
	if l.err != nil {
		return browser.LiveView{}, l.err
	}

	return browser.LiveView{ID: id, SessionID: wsID(20), ApplicationID: applicationID, Mode: browser.ViewWatch,
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Minute), RevokedAt: now.Add(1500 * time.Millisecond)}, nil
}

func (l *liveViews) mints() []api.LiveViewMint {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]api.LiveViewMint(nil), l.minted...)
}

// A KEY WITH THE LIVE VIEW'S SCOPE MINTS A TOKEN FOR ITS APPLICATION'S SESSION: the token
// is answered once, the view's URL carries no token, and the token is offered in the
// subprotocols.
func TestALiveViewIsMintedWithItsScope(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserLiveView)

	code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions/{id}/live-view",
		"/api/v1/browser/sessions/"+wsID(20)+"/live-view", `{"mode": "input", "ttl_s": 120}`)
	if code != http.StatusCreated {
		// THE STATUS AND THE ERROR'S CODE ALONE: a body could hold a token.
		t.Fatalf("a mint answered %d (%s)", code, codeOf(t, body))
	}

	var got api.MintedLiveViewResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if expires, err := time.Parse(time.RFC3339Nano, got.ExpiresAt); err != nil ||
		!expires.Equal(now.Add(2*time.Minute+250*time.Millisecond)) {
		t.Errorf("the token's expiry reads %q, want it to the fraction of a second", got.ExpiresAt)
	}

	if !strings.HasPrefix(got.Token, webauth.LiveViewTokenPrefix) || got.Mode != "input" ||
		got.URL != "wss://edge.example/api/v1/browser/sessions/"+wsID(20)+"/view" || strings.Contains(got.URL, got.Token) ||
		got.Subprotocol != api.LiveViewSubprotocol {
		// NEVER THE TOKEN, which the answer holds.
		t.Errorf("the mint answered mode %q, url %q (token in it: %t), subprotocol %q, token prefixed: %t",
			got.Mode, strings.ReplaceAll(got.URL, got.Token, "[token]"), strings.Contains(got.URL, got.Token),
			got.Subprotocol, strings.HasPrefix(got.Token, webauth.LiveViewTokenPrefix))
	}

	// THE VIEWER'S PAGE ON THE EDGE'S OWN ORIGIN (#1026), and never the token in it.
	// A URL CARRYING THE TOKEN IS NEVER PRINTED.
	if want := "https://edge.example/browser/sessions/" + wsID(20) + "/live"; strings.Contains(got.ViewerURL,
		got.Token) {
		t.Error("viewer_url carries the live view's token")
	} else if got.ViewerURL != want {
		t.Errorf("viewer_url is %q, want %q", got.ViewerURL, want)
	}

	if m := b.mints(); len(m) != 1 || m[0].ApplicationID != wsID(7) || m[0].KeyID != wsID(8) ||
		m[0].SessionID != wsID(20) || m[0].TTL != 2*time.Minute {
		t.Errorf("the mint asked %+v", m)
	}
}

// A MINT IS REFUSED FOR WHAT IT ASKS BEFORE ANYTHING IS MINTED, and for what the
// session's state says after.
func TestALiveViewMintIsRefusedAsItShouldBe(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserLiveView)

	for name, tc := range map[string]struct {
		grant  *webauth.Grant
		err    error
		body   string
		code   int
		reply  string
		minted bool
	}{
		"no live-view scope": {keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), nil, `{"mode": "view"}`,
			http.StatusForbidden, api.CodeForbidden, false},
		"a null body":       {g, nil, `null`, http.StatusBadRequest, api.CodeBadRequest, false},
		"a mode":            {g, nil, `{"mode": "drive"}`, http.StatusBadRequest, api.CodeBadRequest, false},
		"too short":         {g, nil, `{"mode": "view", "ttl_s": 5}`, http.StatusBadRequest, api.CodeBadRequest, false},
		"too long":          {g, nil, `{"mode": "view", "ttl_s": 7200}`, http.StatusBadRequest, api.CodeBadRequest, false},
		"negative":          {g, nil, `{"mode": "view", "ttl_s": -1}`, http.StatusBadRequest, api.CodeBadRequest, false},
		"no such session":   {g, api.ErrNoBrowserSession, `{"mode": "view"}`, http.StatusNotFound, api.CodeNotFound, true},
		"an ending session": {g, api.ErrBrowserSessionEnding, `{"mode": "view"}`, http.StatusConflict, api.CodeConflict, true},
		"too many":          {g, api.ErrTooManyLiveViews, `{"mode": "view"}`, http.StatusConflict, api.CodeConflict, true},
		"too many kept":     {g, api.ErrLiveViewsHeld, `{"mode": "view"}`, http.StatusConflict, api.CodeConflict, true},
		"its key gone": {g, api.ErrNoApplication, `{"mode": "view"}`, http.StatusUnauthorized,
			api.CodeUnauthenticated, true},
		"could not tell": {g, errors.New("the ledger"), `{"mode": "view"}`, http.StatusServiceUnavailable,
			api.CodeUnavailable, true},
		"not one offered": {g, &api.BrowserRefusal{Reason: "a live view opens for 30s to 1h0m0s"}, `{"mode": "view"}`,
			http.StatusBadRequest, api.CodeBadRequest, true},
	} {
		b := twoApplications()
		b.liveViews.err = tc.err

		code, body := send(t, browsersAPI(t, b), tc.grant, http.MethodPost, "/api/v1/browser/sessions/{id}/live-view",
			"/api/v1/browser/sessions/"+wsID(20)+"/live-view", tc.body)
		if code != tc.code || codeOf(t, body) != tc.reply {
			t.Errorf("%s: answered %d %s, want %d %s", name, code, body, tc.code, tc.reply)
		}

		if minted := len(b.mints()) > 0; minted != tc.minted {
			t.Errorf("%s: the backend was asked to mint: %t, want %t", name, minted, tc.minted)
		}
	}
}

// A REVOKE ANSWERS THE TOKEN'S RECORD AND NEVER THE TOKEN, and another application's is
// one that does not exist.
func TestALiveViewIsRevokedByItsApplication(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserLiveView)

	code, body := send(t, browsersAPI(t, b), g, http.MethodDelete, "/api/v1/browser/live-views/{id}",
		"/api/v1/browser/live-views/"+wsID(60), "")
	if code != http.StatusOK {
		t.Fatalf("a revoke answered %d %s", code, body)
	}

	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if _, has := got["token"]; has {
		t.Error("a revoke answered a token")
	}

	revokedAt, _ := got["revoked_at"].(string) //nolint:errcheck // a missing or other value is the empty string, which fails below
	if at, err := time.Parse(time.RFC3339Nano, revokedAt); err != nil || !at.Equal(now.Add(1500*time.Millisecond)) {
		t.Errorf("a revoke answered revoked_at %q (%v), want when it was revoked", revokedAt, err)
	}

	// THE CALLER'S OWN APPLICATION AND KEY, which the revoke requires to stand.
	b.liveViews.mu.Lock()
	revoked := append([]string(nil), b.revoked...)
	b.liveViews.mu.Unlock()

	if len(revoked) != 1 || revoked[0] != wsID(7)+"/"+wsID(8)+"/"+wsID(60) {
		t.Errorf("the revoke asked %v", revoked)
	}

	b.liveViews.err = api.ErrNoApplication

	code, body = send(t, browsersAPI(t, b), g, http.MethodDelete, "/api/v1/browser/live-views/{id}",
		"/api/v1/browser/live-views/"+wsID(60), "")
	if code != http.StatusUnauthorized || codeOf(t, body) != api.CodeUnauthenticated {
		t.Errorf("a revoke by a key gone answered %d %s", code, body)
	}

	b.liveViews.err = api.ErrNoLiveView

	code, body = send(t, browsersAPI(t, b), g, http.MethodDelete, "/api/v1/browser/live-views/{id}",
		"/api/v1/browser/live-views/"+wsID(61), "")
	if code != http.StatusNotFound || codeOf(t, body) != api.CodeNotFound {
		t.Errorf("another application's revoke answered %d %s", code, body)
	}
}
