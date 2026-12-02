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
	// stallWidth, when set, stalls every read of at least that many ids;
	// rowTakes is how long a read of one id takes.
	stallWidth int
	rowTakes   time.Duration
	// slowID is a row whose read always runs past its budget; stallIf, when set,
	// says a read runs past its budget.
	slowID  string
	stallIf func(ids []string) bool
	// fail, when set, refuses a batch it answers an error for, at once; answered is
	// every id a read answered.
	fail     func(ids []string) error
	answered map[string]bool
	// rows is every id a read of one row answered, in order.
	rows []string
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
	// A READ BEGUN AFTER ITS BUDGET ENDED IS REFUSED, as a ledger's would be.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	rowTakes, stallIf := m.rowTakes, m.stallIf
	m.mu.Unlock()
	if stallIf != nil && stallIf(ids) {
		<-ctx.Done()

		return nil, ctx.Err()
	}
	if rowTakes > 0 && len(ids) == 1 {
		select {
		case <-time.After(rowTakes):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	slow := len(ids) == 1 && ids[0] == m.slowID
	m.mu.Unlock()
	if slow {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	m.mu.Lock()
	stall := m.stallBatches > 0 || (m.stallWidth > 0 && len(ids) >= m.stallWidth)
	if m.stallBatches > 0 {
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
	if m.answered == nil {
		m.answered = map[string]bool{}
	}
	for _, id := range ids {
		m.answered[id] = true
	}
	if len(ids) == 1 {
		m.rows = append(m.rows, ids[0])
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
// keys held on a server built as the edge is cost three reads, of 256, 256 and 88,
// never six hundred, when its watch's tick finds a reconciliation due, so a pass,
// and the bound on ending a stream the look missed, do not grow a row at a time
// with how many are held; and a key the ledger says was revoked, and one it holds
// no row of, each have their grant ended while the standing ones are kept.
func TestAReconciliationReadsTheKeysInUseByBatch(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 598)
	revoked := strings.Repeat("a", 32)
	r.keys.add("bak_revoked", ApplicationKey{ID: revoked, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), RevokedAt: time.Unix(2, 0), Scopes: []string{webauth.ScopeBrowserSessions}})
	missing := strings.Repeat("b", 31) + "c"
	revokedGrant, missingGrant := keyGrant(t, revoked), keyGrant(t, missing)
	defer r.srv.holdForKey(revoked, revokedGrant)()
	defer r.srv.holdForKey(missing, missingGrant)()

	now := r.clock.Now()
	p := heldPhase{since: now, reconciled: now.Add(-reconcileEvery)}
	r.srv.tick(t.Context(), r.srv.keySource(), &p, now)

	r.keys.mu.Lock()
	batches := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	if !slices.Equal(batches, []int{256, 256, 88}) || p.pass.underway() {
		t.Errorf("six hundred keys in use were read in batches of %v (underway %t); want 256, 256 and 88", batches,
			p.pass.underway())
	}
	if revokedGrant.Holds() || missingGrant.Holds() || !allHold(held) {
		t.Errorf("after the tick the revoked key's grant holds %t, the missing one's %t, every standing one %t; "+
			"want only those two ended", revokedGrant.Holds(), missingGrant.Holds(), allHold(held))
	}
}

// A BATCH THAT TIMES OUT IS READ IN HALVES WITHIN THE TICK: the pair whose read
// together ran past its two seconds is read one id at a time next, so the revoked
// key's grant ends and the standing one's is kept before the pass is done, rather
// than the pass ending with neither read.
func TestABatchThatTimesOutIsReadInHalvesWithinTheTick(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		revoked := strings.Repeat("d", 32)
		standing, gone := keyGrant(t, keyID), keyGrant(t, revoked)
		defer r.srv.holdForKey(keyID, standing)()
		defer r.srv.holdForKey(revoked, gone)()

		r.keys.mu.Lock()
		r.keys.stallBatches = 1
		r.keys.mu.Unlock()

		var pass tokenPass
		left, _ := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), time.Now(),
			pass.next(r.srv.keys.ids(), time.Now()), heldBatch)

		r.keys.mu.Lock()
		widths := slices.Clone(r.keys.batches)
		r.keys.mu.Unlock()
		if left != nil || !slices.Equal(widths, []int{1, 1}) || !standing.Holds() || gone.Holds() {
			t.Errorf("left %v, read in batches of %v after the pair timed out, standing holds %t, revoked holds "+
				"%t; want each read alone in the same tick and only the revoked one ended", left, widths,
				standing.Holds(), gone.Holds())
		}
	})
}

// A BATCH TOO SLOW TO READ WHOLE NEVER KEEPS THE IDS IT SHARES A BATCH WITH FROM
// BEING READ: a ledger that refuses a read of more than 128 ids, as a statement
// timeout would, has 257 keys in use read as 256 (refused), then those 256 a row
// at a time and the 257th, in one tick, and the revoked one's grant ended, the
// standing ones kept.
func TestABatchTooSlowToReadWholeIsReadInHalves(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 256)
	revoked := strings.Repeat("e", 32)
	gone := keyGrant(t, revoked)
	defer r.srv.holdForKey(revoked, gone)()

	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 128 {
			return errors.New("canceling statement due to statement timeout")
		}

		return nil
	}
	r.keys.mu.Unlock()

	var pass tokenPass
	left, _ := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
		pass.next(r.srv.keys.ids(), r.clock.Now()), heldBatch)

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	want := append([]int{256}, slices.Repeat([]int{1}, 257)...)
	if left != nil || !slices.Equal(widths, want) || gone.Holds() || !allHold(held) {
		t.Errorf("left %v, read in batches of %v, the revoked grant holding %t; want 256, then each of 257 alone "+
			"in one tick, only the revoked one ended", left, widths, gone.Holds())
	}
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

		// THE SECOND AND THIRD READS RUN LONG, whichever id the set hands over first:
		// the first row is read, the second yields twice and is read on the third tick.
		reads, failures := 0, 0
		r.keys.mu.Lock()
		r.keys.stallIf = func([]string) bool {
			reads++
			if reads == 2 || reads == 3 {
				failures++

				return true
			}

			return false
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

// A PAIR THAT CANNOT BE READ TOGETHER IS READ ONE AT A TIME IN THE SAME TICK, and
// the revoked one's grant ended then.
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
	standing, gone := keyGrant(t, keyID), keyGrant(t, revoked)
	defer r.srv.holdForKey(keyID, standing)()
	defer r.srv.holdForKey(revoked, gone)()

	var pass tokenPass
	left, _ := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
		pass.next(r.srv.keys.ids(), r.clock.Now()), heldBatch)

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	if left != nil || !slices.Equal(widths, []int{2, 1, 1}) || !standing.Holds() || gone.Holds() {
		t.Errorf("left %v, read in batches of %v, the standing grant holding %t and the revoked one %t; want a "+
			"pair, then each alone in the same tick, and only the revoked one ended", left, widths,
			standing.Holds(), gone.Holds())
	}
}

// A LEDGER THAT ANSWERS ONLY NARROW READS IS READ A ROW AT A TIME: 64 keys in use,
// reads of 16 or more refused, are read as one refused batch of 64 and then each
// of the 64 alone, every one decided in the tick, the revoked key's grant ended
// and the standing ones kept.
func TestALedgerThatAnswersOnlyNarrowReadsIsReadByRows(t *testing.T) {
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
	left, _ := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
		pass.next(r.srv.keys.ids(), r.clock.Now()), heldBatch)

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	want := append([]int{64}, slices.Repeat([]int{1}, 64)...)
	if left != nil || !slices.Equal(widths, want) || gone.Holds() || !allHold(held) {
		t.Errorf("left %v, read in batches of %v, the revoked grant holding %t; want one refused read of 64 "+
			"and then each of the 64 alone, only the revoked one ended", left, widths, gone.Holds())
	}
}

// THE IDS A TICK LEFT UNREAD ARE READ FIRST NEXT, in the order the pass would have
// read them: 704 keys in use on a ledger that refuses reads of more than 64, with
// a budget that ends each tick after five rows, are read a row at a time once the
// first batch fails, and each tick begins at the first row the last one left, so
// none is read twice and none is skipped.
func TestTheIDsATickLeftUnreadAreReadFirstNext(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	heldKeys(t, r, 704)

	var answeredThisTick int
	var cut context.CancelFunc
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 64 {
			return errors.New("canceling statement due to statement timeout")
		}
		answeredThisTick++
		if answeredThisTick == 5 {
			cut()
		}

		return nil
	}
	r.keys.mu.Unlock()

	var pass tokenPass
	var first []string
	for tick := range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		r.keys.mu.Lock()
		answeredThisTick, cut = 0, cancel
		r.keys.mu.Unlock()
		ids := pass.next(r.srv.keys.ids(), r.clock.Now())
		if tick == 0 {
			first = slices.Clone(ids)
		}
		size := heldBatch
		if tick > 0 {
			size = 1
		}
		left, _ := r.srv.reconcileHeld(ctx, r.srv.keySource(), r.clock.Now(), ids, size)
		cancel()
		pass.after(left)
	}

	r.keys.mu.Lock()
	rows := slices.Clone(r.keys.rows)
	r.keys.mu.Unlock()
	if !slices.Equal(rows, first[:15]) {
		t.Errorf("three ticks of five rows read %d rows, %v of the pass's first 15 in order; want exactly the "+
			"pass's first 15, in order", len(rows), slices.Equal(rows, first[:min(15, len(rows))]))
	}
}

// A TICK WHOSE WIDE READS RUN OUT THEIR TIME STILL READS ITS IDS A ROW AT A TIME:
// 64 keys in use on a ledger where a read of four or more runs past its two seconds
// but a row answers at once are all decided in one ten-second tick, the revoked
// one's grant ended, rather than the tick spending itself on ever narrower reads
// and the next beginning wide again.
func TestATickWhoseWideReadsRunOutStillReadsItsRows(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		held := heldKeys(t, r, 63)
		revoked := strings.Repeat("a", 32)
		gone := keyGrant(t, revoked)
		defer r.srv.holdForKey(revoked, gone)()
		r.keys.mu.Lock()
		r.keys.stallWidth = 4
		r.keys.mu.Unlock()

		tick, cancel := context.WithTimeout(t.Context(), watchPhaseBudget)
		defer cancel()
		var pass tokenPass
		left, _ := r.srv.reconcileHeld(tick, r.srv.keySource(), time.Now(), pass.next(r.srv.keys.ids(), time.Now()),
			heldBatch)

		r.keys.mu.Lock()
		answered := len(r.keys.answered)
		r.keys.mu.Unlock()
		if left != nil || answered != 64 || gone.Holds() || !allHold(held) {
			t.Errorf("left %d, %d keys answered, the revoked grant holding %t; want all 64 read in the tick, only "+
				"the revoked one ended", len(left), answered, gone.Holds())
		}
	})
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

// A BATCH IS NEVER TRIED WITHOUT A ROW'S READ TO SPARE AFTER IT: with two and a
// half seconds of a tick left, a pair whose read together would run out its two
// seconds is read a row at a time instead, each row taking one, so both are
// decided and the revoked one's grant ended, rather than the pair taking the
// budget and neither row ever read.
func TestABatchIsNeverTriedWithoutARowToSpare(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		revoked := strings.Repeat("a", 32)
		standing, gone := keyGrant(t, keyID), keyGrant(t, revoked)
		defer r.srv.holdForKey(keyID, standing)()
		defer r.srv.holdForKey(revoked, gone)()
		r.keys.mu.Lock()
		r.keys.stallWidth, r.keys.rowTakes = 2, time.Second
		r.keys.mu.Unlock()

		tick, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		var pass tokenPass
		left, _ := r.srv.reconcileHeld(tick, r.srv.keySource(), time.Now(), pass.next(r.srv.keys.ids(), time.Now()),
			heldBatch)

		if left != nil || !standing.Holds() || gone.Holds() {
			t.Errorf("left %v, the standing grant holding %t and the revoked one %t; want both rows read in the "+
				"two and a half seconds and only the revoked one ended", left, standing.Holds(), gone.Holds())
		}
	})
}

// A PASS WHOSE BATCH FAILED IS READ A ROW AT A TIME UNTIL A NEW ONE BEGINS, as
// every pass was before batches: the tick after a batch failed tries no batch,
// so a ledger that cannot answer one costs one try a pass.
func TestAPassWhoseBatchFailedIsReadByRows(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		held := heldKeys(t, r, 8)
		r.keys.mu.Lock()
		r.keys.fail = func(ids []string) error {
			if len(ids) > 1 {
				return errors.New("canceling statement due to statement timeout")
			}

			return nil
		}
		r.keys.rowTakes = time.Second
		r.keys.mu.Unlock()

		// THE FIRST TICK HAS FOUR AND A HALF SECONDS: the batch, then four rows.
		begun := time.Now()
		p := heldPhase{since: begun, reconciled: begun.Add(-reconcileEvery)}
		tick, cancel := context.WithTimeout(t.Context(), 4500*time.Millisecond)
		r.srv.tick(tick, r.srv.keySource(), &p, time.Now())
		cancel()
		if !p.pass.underway() || !p.pass.byRows {
			t.Fatalf("after a tick whose batch failed the pass is underway %t, by rows %t; want both",
				p.pass.underway(), p.pass.byRows)
		}

		r.keys.mu.Lock()
		before := len(r.keys.batches)
		r.keys.mu.Unlock()
		r.srv.tick(t.Context(), r.srv.keySource(), &p, time.Now())

		r.keys.mu.Lock()
		next := slices.Clone(r.keys.batches[before:])
		r.keys.mu.Unlock()
		if slices.Max(next) != 1 || p.pass.underway() || !allHold(held) {
			t.Errorf("the next tick read in batches of %v, the pass underway %t; want every read of one row and "+
				"the pass done", next, p.pass.underway())
		}
	})
}

// A FAILED BATCH IS TRIED ONCE A TICK: 512 keys in use on a ledger refusing reads
// of more than one are read as one batch of 256, refused, then every row of both
// batches alone, never the second batch whole.
func TestAFailedBatchIsTriedOnceATick(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 512)
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 1 {
			return errors.New("canceling statement due to statement timeout")
		}

		return nil
	}
	r.keys.mu.Unlock()

	var pass tokenPass
	left, failed := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), r.clock.Now(),
		pass.next(r.srv.keys.ids(), r.clock.Now()), heldBatch)

	r.keys.mu.Lock()
	widths := slices.Clone(r.keys.batches)
	r.keys.mu.Unlock()
	wide := 0
	for _, w := range widths {
		if w > 1 {
			wide++
		}
	}
	if left != nil || !failed || wide != 1 || len(widths) != 1+512 || !allHold(held) {
		t.Errorf("left %d, failed %t, %d wide reads in %d; want one wide read refused and 512 rows, all read",
			len(left), failed, wide, len(widths))
	}
}

// A ROW THAT RUNS LONG IN A FAILED BATCH YIELDS, as one always did: the batch is
// refused, its rows read one at a time, and the slow one ends the tick with the
// rows not yet read first and it behind them.
func TestASlowRowInAFailedBatchYields(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newKeyRig(t, time.Now, false)
		heldKeys(t, r, 3)
		r.keys.mu.Lock()
		r.keys.fail = func(ids []string) error {
			if len(ids) > 1 {
				return errors.New("canceling statement due to statement timeout")
			}

			return nil
		}
		r.keys.mu.Unlock()

		var pass tokenPass
		ids := pass.next(r.srv.keys.ids(), time.Now())
		r.keys.mu.Lock()
		r.keys.slowID = ids[1]
		r.keys.mu.Unlock()
		left, _ := r.srv.reconcileHeld(t.Context(), r.srv.keySource(), time.Now(), ids, heldBatch)

		if want := []string{ids[2], ids[1]}; !slices.Equal(left, want) {
			t.Errorf("a slow second row left %v; want %v, the third first and the slow one behind it", left, want)
		}
	})
}

// A PASS BEGUN AGAIN TRIES BATCHES AGAIN: at maxCuts the pass is a new one, and the
// rows its last batch failure set it to are forgotten.
func TestAPassBegunAgainTriesBatchesAgain(t *testing.T) {
	t.Parallel()

	p := tokenPass{left: []string{"a"}, cuts: maxCuts, byRows: true}
	p.next([]string{"a", "b"}, time.Unix(1, 0))
	if p.byRows {
		t.Error("a pass begun again at maxCuts still reads by rows")
	}
	q := tokenPass{left: []string{"a"}, read: map[string]bool{"a": true}, cuts: 1, byRows: true}
	q.next([]string{"a", "b"}, time.Unix(1, 0))
	if !q.byRows {
		t.Error("a pass going on forgot that its batch failed")
	}
}

// A BATCH THAT FAILS AS THE PHASE ENDS FAILED STILL: its pass reads its rows next,
// rather than try the same batch on every tick and never reach a row the ledger
// answers alone.
func TestABatchThatFailsAsThePhaseEndsFailedStill(t *testing.T) {
	t.Parallel()

	r := newKeyRig(t, nil, false)
	held := heldKeys(t, r, 2)
	phase, endPhase := context.WithCancel(t.Context())
	r.keys.mu.Lock()
	r.keys.fail = func(ids []string) error {
		if len(ids) > 1 {
			// THE PHASE ENDS WHILE THE WIDE READ RUNS, and it returns its failure after.
			endPhase()

			return errors.New("interrupted")
		}

		return nil
	}
	r.keys.mu.Unlock()

	now := r.clock.Now()
	p := heldPhase{since: now, reconciled: now.Add(-reconcileEvery)}
	r.srv.tick(phase, r.srv.keySource(), &p, now)
	if !p.pass.underway() || !p.pass.byRows {
		t.Fatalf("after a batch failed as the phase ended the pass is underway %t, by rows %t; want both",
			p.pass.underway(), p.pass.byRows)
	}

	r.keys.mu.Lock()
	before := len(r.keys.batches)
	r.keys.mu.Unlock()
	r.srv.tick(t.Context(), r.srv.keySource(), &p, now)
	r.keys.mu.Lock()
	next := slices.Clone(r.keys.batches[before:])
	r.keys.mu.Unlock()
	if !slices.Equal(next, []int{1, 1}) || p.pass.underway() || !allHold(held) {
		t.Errorf("the next tick read in batches of %v, underway %t; want each row alone and the pass done", next,
			p.pass.underway())
	}
}
