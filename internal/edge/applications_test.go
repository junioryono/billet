package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// batches is the size of each batch of ids read by ByIDs; stallBatches is how
	// many of the next batches wait out their reader's budget.
	batches      []int
	stallBatches int
	// fail, when set, refuses a batch it answers an error for, at once.
	fail func(ids []string) error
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

func (m *memKeys) ByIDs(ctx context.Context, ids []string) ([]ApplicationKey, error) {
	m.mu.Lock()
	stall := m.stallBatches > 0
	if stall {
		m.stallBatches--
	}
	m.mu.Unlock()
	if stall {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.batches = append(m.batches, len(ids))
	if m.readErr != nil {
		return nil, m.readErr
	}
	if m.fail != nil {
		if err := m.fail(ids); err != nil {
			return nil, err
		}
	}
	var out []ApplicationKey
	for _, id := range ids {
		if k, ok := m.byID[id]; ok {
			out = append(out, *k)
		}
	}

	return out, nil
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

// A RECONCILIATION READS THE KEYS IN USE A BATCH AT A TIME (#1114): six hundred
// keys held on a server built as the edge is cost three reads, never six hundred,
// when its watch's tick finds a reconciliation due, so a pass, and the bound on
// ending a stream the look missed, do not grow a row at a time with how many are
// held; and a revoked key's grant is ended while the standing ones are kept.
func TestAReconciliationReadsTheKeysInUseByBatch(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 599)
	revoked := strings.Repeat("a", 32)
	gone := keyGrant(t, revoked)
	defer r.srv.holdForKey(revoked, gone)()

	now := r.clock.Now()
	p := heldPhase{since: now, reconciled: now.Add(-reconcileEvery)}
	r.srv.tick(t.Context(), r.srv.keySource(), &p, now)

	r.keys.mu.Lock()
	batches := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	if !slices.Equal(batches, []int{heldBatch, heldBatch, 600 - 2*heldBatch}) || p.pass.underway() {
		t.Errorf("six hundred keys in use were read in batches of %v (underway %t); want %d, %d and %d", batches,
			p.pass.underway(), heldBatch, heldBatch, 600-2*heldBatch)
	}
	if gone.Holds() || !allHold(held) {
		t.Errorf("after the tick the revoked grant holds %t, every standing one %t; want only the revoked one "+
			"ended", gone.Holds(), allHold(held))
	}
}

// A BATCH THAT TIMES OUT IS CARRIED, EVEN THE LAST: the pass is not done, and the
// next read of it ends the revoked key's grant and keeps the standing one's, rather
// than the pass ending with neither read and the revoked one running a whole
// interval more.
func TestABatchThatTimesOutIsReadAgainBeforeThePassEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		revoked := strings.Repeat("d", 32)
		grant := func(id string) *webauth.Grant {
			g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
				Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: id},
				[]string{webauth.ScopeBrowserSessions}, time.Time{})
			t.Cleanup(g.End)

			return g
		}
		standing, gone := grant(keyID), grant(revoked)
		defer r.srv.holdForKey(keyID, standing)()
		defer r.srv.holdForKey(revoked, gone)()

		r.keys.mu.Lock()
		r.keys.stallBatches = 1
		r.keys.mu.Unlock()

		var pass tokenPass
		ids := pass.next(r.srv.keys.ids(), time.Now())
		left, failed := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), time.Now(), ids, pass.batchOr(heldBatch))
		if pass.after(left, failed) {
			t.Fatal("a pass whose only batch timed out was taken for done")
		}
		if !standing.Holds() || !gone.Holds() {
			t.Fatal("a batch that timed out ended a grant")
		}

		left, failed = r.srv.reconcileHeld(t.Context(), r.srv.keySource(), time.Now(),
			pass.next(r.srv.keys.ids(), time.Now()), pass.batchOr(heldBatch))
		if !pass.after(left, failed) || !standing.Holds() || gone.Holds() {
			t.Errorf("the carried batch read again: done %t, standing holds %t, revoked holds %t; want done, "+
				"the standing one held and the revoked one ended", left == nil, standing.Holds(), gone.Holds())
		}
	})
}

// A BATCH TOO SLOW TO READ WHOLE NEVER KEEPS THE IDS IT SHARES A BATCH WITH FROM
// BEING READ: a ledger that refuses a read of more than 128 ids, as a statement
// timeout would, still has the 257th of 257 keys in use read within a few ticks,
// in halved batches, and its revoked grant ended, the standing one's kept.
func TestABatchTooSlowToReadWholeIsReadInHalves(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 128 {
			return errors.New("canceling statement due to statement timeout")
		}

		return nil
	}
	r.keys.mu.Unlock()

	grant := func(id string) *webauth.Grant {
		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: id},
			[]string{webauth.ScopeBrowserSessions}, time.Time{})
		t.Cleanup(g.End)

		return g
	}
	// 256 STANDING IDS THE STORE DOES NOT KNOW, HELD FIRST, then the standing key
	// and a revoked one last: the 257th and 258th.
	for i := range 256 {
		defer r.srv.holdForKey(fmt.Sprintf("%032x", i+1), grant(keyID))()
	}
	revoked := strings.Repeat("e", 32)
	standing, gone := grant(keyID), grant(revoked)
	defer r.srv.holdForKey(keyID, standing)()
	defer r.srv.holdForKey(revoked, gone)()

	var pass tokenPass
	for tick := range 8 {
		ids := pass.next(r.srv.keys.ids(), r.clock.Now())
		left, failed := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(), ids,
			pass.batchOr(heldBatch))
		if pass.after(left, failed) {
			if !standing.Holds() || gone.Holds() {
				t.Errorf("after %d ticks the standing grant holds %t and the revoked one %t", tick+1,
					standing.Holds(), gone.Holds())
			}

			return
		}
	}
	t.Errorf("eight ticks never finished the pass; the revoked grant holds %t", gone.Holds())
}

// A PASS IS RECONCILED AS OF WHEN IT BEGAN: one whose last batch failed twice and
// read on the third tick is stamped with its first tick's time, so the next pass
// is due an interval after the first batch was read, not after the last.
func TestAPassIsReconciledAsOfWhenItBegan(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		r.srv.heldBatch = 1
		other := strings.Repeat("f", 32)
		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: keyID},
			[]string{webauth.ScopeBrowserSessions}, time.Time{})
		t.Cleanup(g.End)
		defer r.srv.holdForKey(keyID, g)()
		defer r.srv.holdForKey(other, g)()

		// THE SECOND AND THIRD READS FAIL, whichever id the set hands over first: the
		// first batch is read, the second fails twice and is read on the third tick.
		reads, failures := 0, 0
		r.keys.mu.Lock()
		r.keys.fail = func([]string) error {
			reads++
			if reads == 2 || reads == 3 {
				failures++

				return errors.New("ledger busy")
			}

			return nil
		}
		r.keys.mu.Unlock()

		began := time.Now()
		p := heldPhase{since: began, reconciled: began.Add(-reconcileEvery)}
		for range 3 {
			r.srv.tick(t.Context(), r.srv.keySource(), &p, time.Now())
			time.Sleep(10 * time.Second)
		}

		r.keys.mu.Lock()
		failed := failures
		r.keys.mu.Unlock()
		if failed != 2 || p.pass.underway() || !p.reconciled.Equal(began) {
			t.Errorf("a pass begun at %v, %d reads failing, finished %v later is reconciled as of %v (underway "+
				"%t); want two failed and when it began", began, failed, time.Since(began), p.reconciled,
				p.pass.underway())
		}
	})
}

// A PAIR THAT FAILED IS READ ONE AT A TIME NEXT: the pass halves the failed batch's
// own size, so two keys whose read together failed are read singly on the next
// tick, and the revoked one's grant ended then, never retried whole at limits it
// never reached.
func TestAFailedPairIsReadOneAtATimeNext(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 1 {
			return errors.New("canceling statement due to statement timeout")
		}

		return nil
	}
	r.keys.mu.Unlock()

	revoked := strings.Repeat("a", 32)
	grant := func(id string) *webauth.Grant {
		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: id},
			[]string{webauth.ScopeBrowserSessions}, time.Time{})
		t.Cleanup(g.End)

		return g
	}
	standing, gone := grant(keyID), grant(revoked)
	defer r.srv.holdForKey(keyID, standing)()
	defer r.srv.holdForKey(revoked, gone)()

	var pass tokenPass
	for range 2 {
		left, failed := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
			pass.next(r.srv.keys.ids(), r.clock.Now()), pass.batchOr(heldBatch))
		if pass.after(left, failed) {
			break
		}
	}

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	if !slices.Equal(widths, []int{2, 1, 1}) || !standing.Holds() || gone.Holds() {
		t.Errorf("read in batches of %v, the standing grant holding %t and the revoked one %t; want a pair, "+
			"then each alone on the next tick, and only the revoked one ended", widths, standing.Holds(),
			gone.Holds())
	}
}

// A LEDGER THAT ANSWERS ONLY NARROW READS IS NARROWED UNTIL IT ANSWERS, across the
// pass beginning again: 64 keys in use, reads of 16 or more refused, are read at
// 64, 32 and 16, then at 8 until done, and the revoked key's grant ended while the
// standing ones are kept.
func TestALedgerThatAnswersOnlyNarrowReadsIsNarrowedUntilItAnswers(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 63)
	revoked := strings.Repeat("a", 32)
	gone := keyGrant(t, revoked)
	defer r.srv.holdForKey(revoked, gone)()

	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) >= 16 {
			return errors.New("canceling statement due to statement timeout")
		}

		return nil
	}
	r.keys.mu.Unlock()

	var pass tokenPass
	done := false
	for range 8 {
		left, failed := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
			pass.next(r.srv.keys.ids(), r.clock.Now()), pass.batchOr(heldBatch))
		if pass.after(left, failed) {
			done = true

			break
		}
	}

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	if !done || len(widths) < 4 || !slices.Equal(widths[:3], []int{64, 32, 16}) || slices.Max(widths[3:]) > 8 ||
		gone.Holds() || !allHold(held) {
		t.Errorf("done %t, read in batches of %v, the revoked grant holding %t; want 64, 32, 16, then 8 until "+
			"done, only the revoked one ended", done, widths, gone.Holds())
	}
}

// A RECOVERED LEDGER IS READ AT FULL WIDTH AGAIN: a singleton that failed three
// times narrows the pass to one id a read, kept as it begins again; the first tick
// whose reads all succeed, cut short by its budget, has the rest read in one batch.
func TestARecoveredLedgerIsReadAtFullWidthAgain(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 257)

	ctx, cut := context.WithCancel(t.Context())
	defer cut()
	failures, succeeded := 3, 0
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		switch {
		case len(ids) == 1 && failures > 0:
			failures--

			return errors.New("ledger busy")
		case failures == 0 && len(ids) == 1:
			// RECOVERED: five reads of one, then the tick's budget ends.
			if succeeded++; succeeded == 5 {
				cut()
			}
		}

		return nil
	}
	r.keys.mu.Unlock()

	var pass tokenPass
	done := false
	for range 6 {
		tick := t.Context()
		if failures == 0 && succeeded < 5 {
			tick = ctx
		}
		left, failed := r.srv.reconcileHeld(tick, r.srv.keySource(), r.clock.Now(),
			pass.next(r.srv.keys.ids(), r.clock.Now()), pass.batchOr(heldBatch))
		if pass.after(left, failed) {
			done = true

			break
		}
	}

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	want := []int{heldBatch, 1, 1, 1, 1, 1, 1, 1, 1, 257 - 5}
	if !done || !slices.Equal(widths, want) || !allHold(held) {
		t.Errorf("done %t, read in batches of %v; want %v: 256, the singleton failing three times, five reads of "+
			"one as the pass begins again, then the rest in one batch", done, widths, want)
	}
}

// heldKeys makes n standing keys the store knows, each holding a grant, and
// answers the grants.
func heldKeys(t *testing.T, r *keyRig, n int) []*webauth.Grant {
	t.Helper()

	grants := make([]*webauth.Grant, 0, n)
	for i := range n {
		id := fmt.Sprintf("%032x", i+1)
		r.keys.add(fmt.Sprintf("bak_held-%d", i), ApplicationKey{ID: id, ApplicationID: appID,
			ApplicationName: "backend", CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeBrowserSessions}})
		g := keyGrant(t, id)
		t.Cleanup(r.srv.holdForKey(id, g))
		grants = append(grants, g)
	}

	return grants
}

// keyGrant is a grant of the application's key id.
func keyGrant(t *testing.T, id string) *webauth.Grant {
	t.Helper()

	g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
		Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: appID, KeyID: id},
		[]string{webauth.ScopeBrowserSessions}, time.Time{})
	t.Cleanup(g.End)

	return g
}

// allHold says every grant still holds.
func allHold(grants []*webauth.Grant) bool {
	for _, g := range grants {
		if !g.Holds() {
			return false
		}
	}

	return true
}
