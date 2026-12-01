package edge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// memKeys is an application key store in memory, which can be made to fail.
type memKeys struct {
	mu      sync.Mutex
	byHash  map[string]*ApplicationKey
	byID    map[string]*ApplicationKey
	readErr error
	touches []time.Time
	// unrecorded leaves a use off the key's row, as a write that has not landed
	// does, so only the edge's own memory holds the next request back.
	unrecorded bool
}

func newMemKeys() *memKeys {
	return &memKeys{byHash: map[string]*ApplicationKey{}, byID: map[string]*ApplicationKey{}}
}

// add keeps k under the hash of key.
func (m *memKeys) add(key string, k ApplicationKey) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.byHash[webauth.HashOf(key)] = &k
	m.byID[k.ID] = &k
}

// edit changes the key id names.
func (m *memKeys) edit(id string, f func(*ApplicationKey)) {
	m.mu.Lock()
	defer m.mu.Unlock()

	f(m.byID[id])
}

func (m *memKeys) ByHash(_ context.Context, hash string) (ApplicationKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.readErr != nil {
		return ApplicationKey{}, m.readErr
	}
	k, ok := m.byHash[hash]
	if !ok {
		return ApplicationKey{}, ErrNoApplicationKey
	}

	return *k, nil
}

func (m *memKeys) ByID(_ context.Context, id string) (ApplicationKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.readErr != nil {
		return ApplicationKey{}, m.readErr
	}
	k, ok := m.byID[id]
	if !ok {
		return ApplicationKey{}, ErrNoApplicationKey
	}

	return *k, nil
}

func (m *memKeys) EndedSince(_ context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []EndedSession
	for _, k := range m.byID {
		if k.RevokedAt.IsZero() || k.RevokedAt.Before(since) || (k.RevokedAt.Equal(since) && k.ID <= afterID) {
			continue
		}
		out = append(out, EndedSession{ID: k.ID, EndedAt: k.RevokedAt})
	}
	if len(out) > limit {
		out = out[:limit]
	}

	return out, nil
}

func (m *memKeys) Touch(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.touches = append(m.touches, at)
	if k, ok := m.byID[id]; ok && !m.unrecorded && at.After(k.LastUsedAt) {
		k.LastUsedAt = at
	}

	return nil
}

func (m *memKeys) Forget(context.Context, time.Time) (int64, error) { return 0, nil }

// touched is how many uses were recorded.
func (m *memKeys) touched() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.touches)
}

// The tests' application and key.
const (
	appID    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyID    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	appKey   = "bak_the-key-the-application-holds"
	otherKey = "bak_another-key"
)

// keyRig is a rig whose edge takes applications' keys, and with tokens when asked.
type keyRig struct {
	*rig
	keys   *memKeys
	tokens *memTokens
	mcp    *mcpWho
}

func newKeyRig(t *testing.T, now func() time.Time, withTokens bool) *keyRig {
	t.Helper()

	r := &keyRig{rig: newRig(t, now), keys: newMemKeys(),
		mcp: &mcpWho{entered: make(chan struct{}, 4), ended: make(chan struct{}, 4)}}
	if now == nil {
		now = r.clock.Now
	}
	opts := Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour, Recheck: 5 * time.Minute,
		Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: now, Log: slog.New(slog.DiscardHandler),
		Applications: &ApplicationOptions{Store: r.keys}}
	if withTokens {
		r.tokens = newMemTokens()
		opts.Tokens = &TokenOptions{Store: r.tokens, RefreshLifetime: 720 * time.Hour, MCP: r.mcp}
	}
	srv, err := New(t.Context(), opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.srv, r.h = srv, srv.Handler()

	r.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		Scopes: []string{webauth.ScopeBrowserSessions, webauth.ScopeEventsRead}})

	return r
}

// AN APPLICATION'S KEY AUTHENTICATES THE API AS THE APPLICATION, with its scopes
// and nothing of a person's, and holds its grant under the key only while its
// request runs.
func TestAnApplicationsKeyAuthenticatesTheAPIAsTheApplication(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	rec := r.do(http.MethodGet, "/api/v1/who", bearer(appKey))
	if rec.Code != http.StatusOK {
		t.Fatalf("a standing key: %d %s", rec.Code, rec.Body)
	}

	var who struct {
		Kind, Subject, Application, Key, GitHub string
		Scopes                                  []string
		GitHubID                                int64 `json:"github_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &who); err != nil {
		t.Fatal(err)
	}
	if who.Kind != string(webauth.KindApplication) || who.Subject != "backend" || who.Application != appID ||
		who.Key != keyID || strings.Join(who.Scopes, " ") != "browser:sessions events:read" || who.GitHub != "" ||
		who.GitHubID != 0 {
		t.Errorf("the key's request was for %+v", who)
	}

	if held := r.srv.keys.ids(); len(held) != 0 {
		t.Errorf("a finished request's grant is still held under %v", held)
	}
}

// WHAT IS NOT A STANDING KEY OF A STANDING APPLICATION IS REFUSED, each in its own
// words, a ledger that cannot answer as could-not-tell, and none with an OAuth
// challenge: an application asks no person.
func TestAnApplicationsKeyIsRefusedUnlessItStands(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		edit   func(*ApplicationKey)
		key    string
		fail   bool
		status int
		words  string
	}{
		"an unknown key":      {key: otherKey, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"a revoked key":       {edit: func(k *ApplicationKey) { k.RevokedAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "revoked"},
		"a removed app":       {edit: func(k *ApplicationKey) { k.ApplicationRemovedAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "revoked"},
		"an expired key":      {edit: func(k *ApplicationKey) { k.ExpiresAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "expired"},
		"an unknown scope":    {edit: func(k *ApplicationKey) { k.Scopes = []string{"browser:everything"} }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"no scope at all":     {edit: func(k *ApplicationKey) { k.Scopes = nil }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"a ledger that fails": {fail: true, status: http.StatusServiceUnavailable, words: "could not be checked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newKeyRig(t, nil, true)
			if tc.edit != nil {
				r.keys.edit(keyID, tc.edit)
			}
			if tc.fail {
				r.keys.mu.Lock()
				r.keys.readErr = errors.New("ledger busy")
				r.keys.mu.Unlock()
			}
			key := appKey
			if tc.key != "" {
				key = tc.key
			}

			rec := r.do(http.MethodGet, "/api/v1/who", bearer(key))
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.words) {
				t.Errorf("%d %s; want %d saying %q", rec.Code, rec.Body, tc.status, tc.words)
			}
			if c := rec.Header().Get("WWW-Authenticate"); c != "" {
				t.Errorf("a key's refusal challenged it with %q", c)
			}
		})
	}
}

// A KEY IS THE API'S ALONE: MCP refuses it before anything is read, and an edge
// that takes no applications' keys answers one as a bearer token nobody vouches
// for, its ledger never asked.
func TestAnApplicationsKeyIsTheAPIsAlone(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, true)
	r.keys.mu.Lock()
	r.keys.readErr = errors.New("must not be read")
	r.keys.mu.Unlock()
	if rec := r.do(http.MethodPost, "/mcp", bearer(appKey)); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "an application's key is for /api/v1") {
		t.Errorf("a key at MCP: %d %s", rec.Code, rec.Body)
	}

	plain := newRig(t, nil)
	if rec := plain.do(http.MethodGet, "/api/v1/who", bearer(appKey)); rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Body.String(), "not one an issuer this control plane trusts") {
		t.Errorf("a key at an edge without applications: %d %s", rec.Code, rec.Body)
	}
}

// A REVOCATION ENDS WHAT A KEY IS RUNNING, through the watch, within two of its
// passes, on an edge that mints no tokens.
func TestARevocationEndsAKeysRequestInFlight(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", bearer(appKey)).Code }()
		<-r.api.entered

		time.Sleep(3 * watchEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
			t.Fatal("a standing key's request ended")
		default:
		}

		r.keys.edit(keyID, func(k *ApplicationKey) { k.RevokedAt = time.Now() })
		time.Sleep(2 * watchEvery)
		synctest.Wait()

		select {
		case <-r.api.ended:
		default:
			t.Fatal("the request the revoked key authorised is still running")
		}
		<-done
		if held := r.srv.keys.ids(); len(held) != 0 {
			t.Errorf("an ended request's grant is still held under %v", held)
		}
		stop()
	})
}

// A REVOCATION THE LOOK MISSED IS RECONCILED: an end stamped further back than the
// watch's overlap still ends what the key runs, within the reconciliation's
// interval.
func TestAKeysEndTheLookMissedIsReconciled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", bearer(appKey)).Code }()
		<-r.api.entered

		r.keys.edit(keyID, func(k *ApplicationKey) { k.RevokedAt = time.Now().Add(-time.Hour) })
		time.Sleep(2 * watchEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
			t.Fatal("the look saw an end stamped before its overlap; this test stages nothing")
		default:
		}

		time.Sleep(reconcileEvery + watchEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
		default:
			t.Fatal("the reconciliation did not end the request a revoked key authorised")
		}
		<-done
		stop()
	})
}

// A KEY'S USE IS RECORDED AT MOST ONCE A MINUTE, off the request's path, and not
// at all while the row says it was used within the minute.
func TestAKeysUseIsRecordedAtMostOnceAMinute(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		// THE EDGE'S OWN MEMORY IS WHAT HOLDS A USE BACK, the row never saying it
		// was used.
		r.keys.mu.Lock()
		r.keys.unrecorded = true
		r.keys.mu.Unlock()

		for range 5 {
			if rec := r.do(http.MethodGet, "/api/v1/who", bearer(appKey)); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		}
		synctest.Wait()
		if n := r.keys.touched(); n != 1 {
			t.Fatalf("five uses in a minute recorded %d times; want once", n)
		}

		time.Sleep(touchEvery)
		r.do(http.MethodGet, "/api/v1/who", bearer(appKey))
		synctest.Wait()
		if n := r.keys.touched(); n != 2 {
			t.Errorf("a use a minute later recorded %d in all; want 2", n)
		}

		// A ROW SAYING IT WAS USED A MOMENT AGO, by another controller before a
		// handover say, is not written again.
		fresh := newKeyRig(t, time.Now, false)
		fresh.keys.edit(keyID, func(k *ApplicationKey) { k.LastUsedAt = time.Now() })
		fresh.do(http.MethodGet, "/api/v1/who", bearer(appKey))
		synctest.Wait()
		if n := fresh.keys.touched(); n != 0 {
			t.Errorf("a key used a moment ago was recorded %d times", n)
		}
	})
}
