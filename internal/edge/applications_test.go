package edge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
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
	// stallEnded makes the ended-since read wait out its caller's budget, as a
	// ledger that does not answer it does.
	stallEnded bool
	// forgot is the bound of each sweep asked of it.
	forgot []time.Time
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

// edit changes the rig's key.
func (m *memKeys) edit(f func(*ApplicationKey)) {
	m.mu.Lock()
	defer m.mu.Unlock()

	f(m.byID[keyID])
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

func (m *memKeys) EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error) {
	m.mu.Lock()
	stalled := m.stallEnded
	m.mu.Unlock()
	if stalled {
		<-ctx.Done()

		return nil, ctx.Err()
	}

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

func (m *memKeys) Forget(_ context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.forgot = append(m.forgot, before)

	return 0, nil
}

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

	r.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend", CreatedAt: time.Unix(1, 0),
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
		"an unknown key":           {key: otherKey, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"a revoked key":            {edit: func(k *ApplicationKey) { k.RevokedAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "revoked"},
		"a removed app":            {edit: func(k *ApplicationKey) { k.ApplicationRemovedAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "revoked"},
		"an expired key":           {edit: func(k *ApplicationKey) { k.ExpiresAt = time.Unix(1, 0) }, status: http.StatusUnauthorized, words: "ask the operator for another"},
		"an unknown scope":         {edit: func(k *ApplicationKey) { k.Scopes = []string{"browser:everything"} }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"two scopes joined in one": {edit: func(k *ApplicationKey) { k.Scopes = []string{"browser:contexts,events:read"} }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"no scope at all":          {edit: func(k *ApplicationKey) { k.Scopes = nil }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"no time it was made":      {edit: func(k *ApplicationKey) { k.CreatedAt = time.Time{} }, status: http.StatusUnauthorized, words: "not one this control plane holds"},
		"a ledger that fails":      {fail: true, status: http.StatusServiceUnavailable, words: "could not be checked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newKeyRig(t, nil, true)
			if tc.edit != nil {
				r.keys.edit(tc.edit)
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
		awaitEntered(t, r.api.entered, done)

		time.Sleep(3 * watchEvery)
		synctest.Wait()
		select {
		case <-r.api.ended:
			t.Fatal("a standing key's request ended")
		default:
		}

		r.keys.edit(func(k *ApplicationKey) { k.RevokedAt = time.Now() })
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
		awaitEntered(t, r.api.entered, done)

		r.keys.edit(func(k *ApplicationKey) { k.RevokedAt = time.Now().Add(-time.Hour) })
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

// A LOOK THAT NEVER ANSWERS DOES NOT STARVE THE RECONCILIATION: with the ended-since
// read stalling every pass, the row of each key in use is still read, and a
// revoked one's request ended.
func TestAStalledLookStillLetsAKeysEndBeReconciled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		r.keys.mu.Lock()
		r.keys.stallEnded = true
		r.keys.mu.Unlock()
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Watch(ctx)

		done := make(chan int, 1)
		go func() { done <- r.do(http.MethodGet, "/api/v1/wait", bearer(appKey)).Code }()
		awaitEntered(t, r.api.entered, done)

		r.keys.edit(func(k *ApplicationKey) { k.RevokedAt = time.Now() })
		time.Sleep(reconcileEvery + 2*watchPhaseBudget + 2*watchEvery)
		synctest.Wait()

		select {
		case <-r.api.ended:
		default:
			t.Fatal("a stalled look kept the reconciliation from ending a revoked key's request")
		}
		<-done
		stop()
	})
}

// THE SWEEP FORGETS KEYS THAT ENDED A RETENTION AGO, every hour, on an edge that
// mints no tokens.
func TestTheSweepForgetsOldApplicationKeys(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Sweep(ctx)

		time.Sleep(sweepEvery + time.Second)
		synctest.Wait()

		r.keys.mu.Lock()
		forgot := slices.Clone(r.keys.forgot)
		r.keys.mu.Unlock()
		if len(forgot) != 1 || !forgot[0].Equal(time.Now().Add(-time.Second).Add(-sessionsKept)) {
			t.Errorf("an hour's sweep asked the keys to forget before %v; want once, %s ago", forgot, sessionsKept)
		}
		stop()
	})
}

// A KEY'S STAMP OF USE IS FORGOTTEN ONCE IT IS TWO MINUTES OLD, so the edge's
// memory of keys holds only those used lately.
func TestAKeysStampOfUseIsForgottenOnceOld(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	now := r.clock.Now()
	r.srv.touchMu.Lock()
	r.srv.touched["old"] = now.Add(-touchKept)
	r.srv.touched["recent"] = now.Add(-touchKept + time.Second)
	r.srv.touchMu.Unlock()

	r.srv.pruneTouches(now)

	r.srv.touchMu.Lock()
	defer r.srv.touchMu.Unlock()
	if _, ok := r.srv.touched["old"]; ok {
		t.Error("a stamp two minutes old was kept")
	}
	if _, ok := r.srv.touched["recent"]; !ok {
		t.Error("a stamp under two minutes old was forgotten")
	}
}

// THE SCHEME IS READ IN ANY CASE AND AFTER ANY SPACES, as RFC 9110 and RFC 6750
// write it: a key so sent is the application's, and one so sent and refused is
// still never challenged.
func TestAKeyIsReadUnderAnySpellingOfBearer(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, true)
	for _, scheme := range []string{"bearer ", "BEARER ", "Bearer   "} {
		send := func(req *http.Request) { req.Header.Set("Authorization", scheme+appKey) }
		if rec := r.do(http.MethodGet, "/api/v1/who", send); rec.Code != http.StatusOK {
			t.Errorf("%q: %d %s", scheme, rec.Code, rec.Body)
		}
		unknown := func(req *http.Request) { req.Header.Set("Authorization", scheme+otherKey) }
		if rec := r.do(http.MethodGet, "/api/v1/who", unknown); rec.Code != http.StatusUnauthorized ||
			rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("%q, an unknown key: %d, challenged %q", scheme, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	}
}

// A KEY'S GRANT THAT ENDS BETWEEN ITS AUTHENTICATION AND ITS DISPATCH is refused as
// a key's, with no OAuth challenge, on an edge that mints tokens too.
func TestAKeyEndedBeforeDispatchIsNotChallenged(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, true)
	r.srv.authenticatedHook = func() { r.srv.keys.end(keyID) }

	rec := r.do(http.MethodGet, "/api/v1/who", bearer(appKey))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a key whose grant ended before dispatch: %d %s", rec.Code, rec.Body)
	}
	if c := rec.Header().Get("WWW-Authenticate"); c != "" {
		t.Errorf("a key's late refusal challenged it with %q", c)
	}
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
		fresh.keys.edit(func(k *ApplicationKey) { k.LastUsedAt = time.Now() })
		if rec := fresh.do(http.MethodGet, "/api/v1/who", bearer(appKey)); rec.Code != http.StatusOK {
			t.Fatalf("a key used a moment ago: %d %s", rec.Code, rec.Body)
		}
		synctest.Wait()
		if n := fresh.keys.touched(); n != 0 {
			t.Errorf("a key used a moment ago was recorded %d times", n)
		}
	})
}

// A USE THAT FINDS EVERY WRITE SLOT TAKEN CLAIMS NO MINUTE: the key's next request
// writes it, rather than the key reading as unused for a minute it never wrote.
func TestAUseWithNoSlotIsRecordedAtTheNext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		r.keys.mu.Lock()
		r.keys.unrecorded = true
		r.keys.mu.Unlock()

		for range cap(r.srv.touching) {
			r.srv.touching <- struct{}{}
		}
		if rec := r.do(http.MethodGet, "/api/v1/who", bearer(appKey)); rec.Code != http.StatusOK {
			t.Fatalf("a use with every slot taken: %d %s", rec.Code, rec.Body)
		}
		synctest.Wait()
		if n := r.keys.touched(); n != 0 {
			t.Fatalf("a use with every slot taken was written %d times", n)
		}

		for range cap(r.srv.touching) {
			<-r.srv.touching
		}
		if rec := r.do(http.MethodGet, "/api/v1/who", bearer(appKey)); rec.Code != http.StatusOK {
			t.Fatalf("the next use: %d %s", rec.Code, rec.Body)
		}
		synctest.Wait()
		if n := r.keys.touched(); n != 1 {
			t.Errorf("the next use once a slot freed was written %d times; want once", n)
		}
	})
}

// THE SWEEP FORGETS OLD KEYS THROUGH ITS HOOK ON AN EDGE THAT ACCEPTS NONE: the
// ledger's retention does not stop when keys are taken away.
func TestTheSweepForgetsOldKeysWhenKeysAreOff(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		r.srv.opts.Applications = nil
		r.srv.opts.ForgetApplicationKeys = r.keys.Forget
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go r.srv.Sweep(ctx)

		time.Sleep(sweepEvery + time.Second)
		synctest.Wait()

		r.keys.mu.Lock()
		forgot := len(r.keys.forgot)
		r.keys.mu.Unlock()
		if forgot != 1 {
			t.Errorf("an hour's sweep with keys off forgot %d times; want once", forgot)
		}
		stop()
	})
}

// awaitEntered waits for a handler to be entered, and fails at once if the request
// ended first: an authentication that refused would otherwise leave the bubble's
// watch ticking until the package timed out.
func awaitEntered(t *testing.T, entered <-chan struct{}, done <-chan int) {
	t.Helper()

	select {
	case <-entered:
	case code := <-done:
		t.Fatalf("the request ended %d before its handler was entered", code)
	}
}
