package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ONE AGENT HOME USED FROM TWO GUESTS (#1155): the probes that run INSIDE a guest, against
// a directory on the home's CephFS mount, each printing what it measured as lines the
// orchestrator (TestRealAgentHomeFromTwoGuests) collects. They stand in for the coding
// agents' own file behaviour, which strace of the real agents fixed
// (docs/reference/records/credential-homes.md): what the stand-in does is the agent's
// syscall sequence, so a result about it is a result about the agent on this filesystem.
//
// It skips unless BILLET_AGENTHOME_PROBE names a mode:
//   - refresh: a login refresh per trial under the agent's lock, against a stand-in token
//     endpoint that rotates its refresh token on every use, so a token posted twice is a
//     logout;
//   - append: a transcript's appends, each timed;
//   - rewrite: two writers rewriting one JSON document as the agent rewrites its config;
//   - linkcut: appends every interval while the orchestrator cuts the link to the cluster.
//
// Every judgement it prints is ok, failed or could-not-tell: a read that failed is never
// an absent file, and a probe that could not tell ends non-zero.
func TestAgentHomeProbe(t *testing.T) {
	mode := os.Getenv("BILLET_AGENTHOME_PROBE")
	if mode == "" {
		t.Skip("BILLET_AGENTHOME_PROBE is unset; this probe runs inside a guest under TestRealAgentHomeFromTwoGuests")
	}

	dir := probeEnv(t, "BILLET_AGENTHOME_DIR")
	guest := probeEnv(t, "BILLET_AGENTHOME_GUEST")
	out := json.NewEncoder(os.Stdout)

	emit := func(v probeLine) {
		v.Guest, v.Mode = guest, mode
		if err := out.Encode(probeEnvelope{AgentHome: v}); err != nil {
			t.Fatalf("write a result: %v", err)
		}
	}

	switch mode {
	case "refresh":
		runRefreshProbe(t, dir, guest, emit)
	case "append":
		runAppendProbe(t, dir, guest, emit)
	case "rewrite":
		runRewriteProbe(t, dir, guest, emit)
	case "linkcut":
		runLinkCutProbe(t, dir, guest, emit)
	default:
		t.Fatalf("BILLET_AGENTHOME_PROBE is %q; expected refresh, append, rewrite or linkcut", mode)
	}
}

// probeEnvelope is one result line, keyed so the orchestrator finds it among a
// terminal's other output.
type probeEnvelope struct {
	AgentHome probeLine `json:"agenthome"`
}

// probeLine is one measurement.
type probeLine struct {
	Mode    string             `json:"mode"`
	Guest   string             `json:"guest"`
	Trial   int                `json:"trial,omitempty"`
	Outcome string             `json:"outcome,omitempty"`
	Values  map[string]float64 `json:"values,omitempty"`
	Detail  string             `json:"detail,omitempty"`
}

func probeEnv(t *testing.T, name string) string {
	t.Helper()

	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is unset", name)
	}

	return v
}

func probeInt(t *testing.T, name string, fallback int) int {
	t.Helper()

	v := os.Getenv(name)
	if v == "" {
		return fallback
	}

	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s is %q, not a number", name, v)
	}

	return n
}

func probeMillis(t *testing.T, name string, fallback time.Duration) time.Duration {
	t.Helper()

	return time.Duration(probeInt(t, name, int(fallback/time.Millisecond))) * time.Millisecond
}

// ---- the agent's lock ----

// dirLockOptions are the parameters of the agent's lock: a directory made with mkdir
// beside what it guards, judged stale by its mtime against the checker's own clock, its
// mtime renewed every Update by its holder, and retried with backoff (the semantics of
// proper-lockfile v4, which the agent bundles; its values are what strace showed).
type dirLockOptions struct {
	Stale      time.Duration
	Update     time.Duration
	Retries    int
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Now is the holder's clock, which a skewed guest shifts. The lock's mtime is set
	// from it, as the agent sets it from Date.now(), never from the filesystem's.
	Now func() time.Time
}

// errLockBusy is a lock still held after every retry.
var errLockBusy = errors.New("agenthome: the lock is held elsewhere")

// lockBusy is errLockBusy with what trying cost, so a refresher that gave up is measured too.
type lockBusy struct {
	attempts int
	waited   time.Duration
}

func (lockBusy) Error() string { return errLockBusy.Error() }

func (lockBusy) Is(target error) bool { return target == errLockBusy }

// dirLock is one held lock: its renewals run until it is released or compromised.
type dirLock struct {
	path string
	opts dirLockOptions

	mu          sync.Mutex
	mtime       time.Time
	lastUpdate  time.Time
	compromised string
	paused      bool
	stop        chan struct{}
	done        chan struct{}
	steals      int
	// attempts and waited are what taking it cost: how many times its directory was made
	// or tried, and how long from the first try to holding it.
	attempts int
	waited   time.Duration
}

// acquireDirLock takes the lock at path, as proper-lockfile's lock() does: mkdir, and on
// EEXIST a stale lock is removed and taken once more without the staleness check, a live
// one retried with backoff. It answers how many stale locks it removed on the way.
func acquireDirLock(path string, opts dirLockOptions) (*dirLock, error) {
	backoff := opts.MinBackoff
	began := time.Now()
	steals, attempts := 0, 0

	held := func() (*dirLock, error) {
		l := &dirLock{path: path, opts: opts, stop: make(chan struct{}), done: make(chan struct{}), steals: steals,
			attempts: attempts}
		if err := l.stamp(); err != nil {
			_ = os.Remove(path)

			return nil, err
		}

		// THE WAIT RUNS TO HOLDING IT, its stamp included.
		l.waited = time.Since(began)

		go l.renew()

		return l, nil
	}

	for retry := 0; ; retry++ {
		attempts++

		err := tryDirLock(path, opts, true)
		if err == nil {
			return held()
		}

		var stolen staleRemoved
		if errors.As(err, &stolen) {
			steals++
			attempts++

			if err := tryDirLock(path, opts, false); err == nil {
				return held()
			} else if !errors.Is(err, errLockBusy) {
				return nil, err
			}
		} else if !errors.Is(err, errLockBusy) {
			return nil, err
		}

		if retry >= opts.Retries {
			return nil, lockBusy{attempts: attempts, waited: time.Since(began)}
		}

		time.Sleep(backoff)

		backoff = min(backoff*2, opts.MaxBackoff)
	}
}

// staleRemoved says a stale lock was removed and the caller should take it once more.
type staleRemoved struct{}

func (staleRemoved) Error() string { return "agenthome: removed a stale lock" }

// tryDirLock makes the lock's directory once. With checkStale, an existing lock whose
// mtime is older than Stale by the caller's clock is removed (staleRemoved); without, an
// existing lock is busy.
func tryDirLock(path string, opts dirLockOptions, checkStale bool) error {
	err := os.Mkdir(path, 0o777)
	if err == nil {
		return nil
	}

	if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("agenthome: make the lock: %w", err)
	}

	if !checkStale {
		return errLockBusy
	}

	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		// RELEASED BETWEEN THE MKDIR AND THE STAT: taken again at once without the staleness
		// check, as proper-lockfile retries with stale 0.
		return tryDirLock(path, opts, false)
	}

	if err != nil {
		return fmt.Errorf("agenthome: read the lock: %w", err)
	}

	if !st.ModTime().Before(opts.Now().Add(-opts.Stale)) {
		return errLockBusy
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("agenthome: remove a stale lock: %w", err)
	}

	return staleRemoved{}
}

// stamp sets the lock's mtime from the holder's clock and remembers it, which is what a
// later renewal compares the lock against.
//
// AS proper-lockfile 4.1.2's mtime probe DOES (mtime-precision.js), and as the agent's strace
// shows (`utimensat` to the next whole second plus 5 ms right after each `mkdir`): the time
// is the holder's clock rounded up, and what it remembers is the mtime read back.
func (l *dirLock) stamp() error {
	// THE CEILING OF THE SECOND, as Math.ceil gives it: a time already on a second stays there.
	at := l.opts.Now().Truncate(time.Second)
	if at.Before(l.opts.Now()) {
		at = at.Add(time.Second)
	}

	at = at.Add(5 * time.Millisecond)

	if err := os.Chtimes(l.path, at, at); err != nil {
		return fmt.Errorf("agenthome: stamp the lock: %w", err)
	}

	st, err := os.Stat(l.path)
	if err != nil {
		return fmt.Errorf("agenthome: read back the lock's stamp: %w", err)
	}

	l.mu.Lock()
	l.mtime, l.lastUpdate = st.ModTime(), l.opts.Now()
	l.mu.Unlock()

	return nil
}

// touch is a renewal's stamp, as proper-lockfile's updateLock makes it: the holder's clock at
// millisecond precision, REMEMBERED AS WRITTEN rather than read back, so another holder's
// stamp landing between the write and a read can never become this holder's own.
func (l *dirLock) touch() error {
	at := l.opts.Now().Truncate(time.Millisecond)
	if err := os.Chtimes(l.path, at, at); err != nil {
		return err
	}

	l.mu.Lock()
	l.mtime, l.lastUpdate = at, l.opts.Now()
	l.mu.Unlock()

	return nil
}

// renewRetry is how soon a renewal that failed without losing the lock is tried again,
// proper-lockfile's own second.
const renewRetry = time.Second

// renew is the holder's renewal loop: each Update it proves the lock's mtime is still the
// one it set (another holder's removal or stamp makes it the agent's "compromised"), and
// sets it again. A renewal later than Stale is compromised too. A renewal that failed is
// tried again after renewRetry.
func (l *dirLock) renew() {
	defer close(l.done)

	timer := time.NewTimer(l.opts.Update)
	defer timer.Stop()

	for {
		select {
		case <-l.stop:
			return
		case <-timer.C:
		}

		next := l.opts.Update

		l.mu.Lock()
		paused, mtime, last := l.paused, l.mtime, l.lastUpdate
		l.mu.Unlock()

		if paused {
			timer.Reset(next)

			continue
		}

		st, err := os.Stat(l.path)

		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
			l.compromise("the lock was removed")

			return
		case err != nil:
			if last.Add(l.opts.Stale).Before(l.opts.Now()) {
				l.compromise("the lock could not be read within the stale threshold")

				return
			}

			timer.Reset(renewRetry)

			continue
		case !st.ModTime().Equal(mtime):
			l.compromise("the lock's mtime is not the one its holder set")

			return
		}

		if err := l.touch(); err != nil {
			// A LOCK GONE WHEN ITS STAMP IS WRITTEN is lost at once, as proper-lockfile
			// treats ENOENT from its utimes.
			if errors.Is(err, fs.ErrNotExist) {
				l.compromise("the lock was removed")

				return
			}

			if last.Add(l.opts.Stale).Before(l.opts.Now()) {
				l.compromise("the lock could not be renewed within the stale threshold")

				return
			}

			next = renewRetry
		}

		timer.Reset(next)
	}
}

func (l *dirLock) compromise(why string) {
	l.mu.Lock()
	if l.compromised == "" {
		l.compromised = why
	}
	l.mu.Unlock()
}

// pause stops renewals, as a suspended process's timers stop, and resume starts them again.
func (l *dirLock) pause(on bool) {
	l.mu.Lock()
	l.paused = on
	l.mu.Unlock()
}

// Compromised says why the lock stopped being this holder's, or nothing.
func (l *dirLock) Compromised() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.compromised
}

// release ends renewals and removes the lock, unless it was compromised: a holder that lost
// its lock must not remove another's.
//
// THE LOCK IS JUDGED AGAIN AS RENEWALS STOP, because a renewal sees a lost lock only at its
// next tick: a holder that let go within one Update of losing its lock would otherwise never
// say so, and Compromised read after release is the verdict.
func (l *dirLock) release() error {
	close(l.stop)
	<-l.done

	if l.Compromised() == "" {
		st, err := os.Stat(l.path)

		l.mu.Lock()
		mtime := l.mtime
		l.mu.Unlock()

		switch {
		case errors.Is(err, fs.ErrNotExist):
			l.compromise("the lock was removed")
		case err != nil:
			// COULD NOT TELL, said as such: the lock is left for its staleness to end rather
			// than removed by a holder that may no longer own it.
			l.compromise(couldNotTellLock)
		case !st.ModTime().Equal(mtime):
			l.compromise("the lock's mtime is not the one its holder set")
		}
	}

	if l.Compromised() != "" {
		return nil
	}

	// A LIMIT, as in proper-lockfile's own unlock: the check above and this removal are two
	// operations, so a lock taken over between them is removed. The stand-in only narrows the
	// window upstream leaves open; it cannot close it with a directory lock.
	if err := os.Remove(l.path); errors.Is(err, fs.ErrNotExist) {
		l.compromise("the lock was removed")
	} else if err != nil {
		return fmt.Errorf("agenthome: release the lock: %w", err)
	}

	return nil
}

// ---- the stand-in token endpoint ----

// standInTokens is a token endpoint that rotates its refresh token on every refresh, as a
// subscription login's does: a refresh token is good once, and a second use of one is the
// logout the agent would show. Only the orchestrator serves it.
//
// A REUSE IS ONLY A TOKEN THIS ENDPOINT ISSUED AND HAS SPENT: a token it never issued, or
// none, is a malformed request (invalid_request), never counted as a logout. What it cannot
// say is whether a real endpoint, seeing a reuse, would also revoke the newer token another
// VM holds; it does not.
type standInTokens struct {
	mu      sync.Mutex
	current string
	spent   map[string]bool
	serial  int
	granted int
	logouts int
	unknown int
	// gates are the barriers, one per batch and trial.
	gates map[gateKey]*gate
}

func newStandInTokens() *standInTokens {
	return &standInTokens{spent: map[string]bool{}, gates: map[gateKey]*gate{}}
}

// reset starts a new login and answers its first refresh token.
func (s *standInTokens) reset() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.serial++
	s.current = "rt-" + strconv.Itoa(s.serial)

	return s.current
}

// refreshVerdict is what the endpoint made of a refresh.
type refreshVerdict int

const (
	refreshGranted refreshVerdict = iota
	refreshReused                 // a token it issued and has spent: the logout
	refreshUnknown                // a token it never issued, or none
)

// refresh answers a new refresh token for the current one, a reuse for one it has spent,
// and unknown for any other.
func (s *standInTokens) refresh(token string) (string, refreshVerdict) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case token != "" && token == s.current:
	case s.spent[token]:
		s.logouts++

		return "", refreshReused
	default:
		s.unknown++

		return "", refreshUnknown
	}

	s.spent[token] = true
	s.serial++
	s.current = "rt-" + strconv.Itoa(s.serial)
	s.granted++

	return s.current, refreshGranted
}

// counts answers how many refreshes it granted and how many logouts it gave.
func (s *standInTokens) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.granted, s.logouts
}

// barrier waits until guests guests have arrived for trial, or limit passes, so a trial's
// attempts start together however far one guest's earlier trials ran over.
//
// A GATE IS ONE BATCH'S ONE TRIAL, its number of guests fixed when the first arrives: a
// guest arriving again is refused, as is any arrival once the gate opened or a guest asking
// for another number, and a gate that expired before every guest arrived fails for all of
// them, a late one included, so no trial is ever certified as contended that was not.
func (s *standInTokens) barrier(batch string, trial int, guest string, guests int, limit time.Duration) bool {
	key := gateKey{batch, trial}

	s.mu.Lock()

	g, ok := s.gates[key]
	if !ok {
		g = &gate{want: guests, names: map[string]bool{}, open: make(chan struct{}), deadline: time.Now().Add(limit)}
		s.gates[key] = g
	}

	// ONE DEADLINE FOR THE GATE, judged under the lock: an arrival past it finds the gate
	// expired, whichever waiter's timer fired first.
	if !g.opened && !time.Now().Before(g.deadline) {
		g.expired = true
	}

	// A GATE ALREADY OPEN admits no further arrival: every guest that opened it is already
	// waiting on it, so another is a third guest or a batch run again under the same name.
	if g.want != guests || g.expired || g.opened || g.names[guest] {
		s.mu.Unlock()

		return false
	}

	g.names[guest] = true
	if len(g.names) == g.want && !g.opened {
		g.opened = true
		close(g.open)
	}
	s.mu.Unlock()

	timer := time.NewTimer(time.Until(g.deadline))
	defer timer.Stop()

	select {
	case <-g.open:
		return true
	case <-timer.C:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if g.opened {
		return true
	}

	g.expired = true

	return false
}

// gateKey names a barrier: a batch (the trials one start time began) and a trial in it.
type gateKey struct {
	batch string
	trial int
}

// gate is one barrier's state.
type gate struct {
	want     int
	names    map[string]bool
	open     chan struct{}
	deadline time.Time
	opened   bool
	expired  bool
}

// ServeHTTP is the endpoint: POST /reset, POST /token with refresh_token, POST
// /barrier?trial=K&guests=N, GET /counts.
func (s *standInTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/reset":
		// A STAND-IN'S SEED, NAMED SO, which what the harness records does not redact as a
		// credential: it is none, and a seed redacted would seed nothing.
		writeJSON(w, http.StatusOK, map[string]string{"seed": s.reset()})
	case r.Method == http.MethodPost && r.URL.Path == "/token":
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})

			return
		}

		switch next, verdict := s.refresh(r.PostForm.Get("refresh_token")); verdict {
		case refreshGranted:
			writeJSON(w, http.StatusOK, map[string]string{"refresh_token": next})
		case refreshReused:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		}
	case r.Method == http.MethodPost && r.URL.Path == "/barrier":
		q := r.URL.Query()
		trial, err1 := strconv.Atoi(q.Get("trial"))
		guests, err2 := strconv.Atoi(q.Get("guests"))

		if err1 != nil || err2 != nil || guests < 1 || q.Get("batch") == "" || q.Get("guest") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})

			return
		}

		if !s.barrier(q.Get("batch"), trial, q.Get("guest"), guests, 4*time.Minute) {
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "the other guest never arrived"})

			return
		}

		writeJSON(w, http.StatusOK, map[string]int{"trial": trial})
	case r.Method == http.MethodGet && r.URL.Path == "/counts":
		s.mu.Lock()
		refreshes, logouts, unknown := s.granted, s.logouts, s.unknown
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]int{"refreshes": refreshes, "logouts": logouts, "unknown": unknown})
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "the stand-in could not encode its answer", http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	// THE ANSWER HAS BEGUN, so a body that cannot be written is a caller gone, which the
	// caller's own read reports.
	_, _ = w.Write(append(body, '\n')) //nolint:errcheck // the status is sent; a failed body is the caller's to see
}

// standInCredentials is the stand-in login file: the token the next refresh posts, and the
// trial that last refreshed it, which is how a second refresher sees it was refreshed
// meanwhile and adopts it, as the agent rereads its file under the lock.
type standInCredentials struct {
	RefreshToken string `json:"refreshToken"`
	Trial        int    `json:"trial"`
}

// ---- refresh ----

// refreshOutcome is what one trial came to in one guest.
const (
	outcomeRefreshed   = "refreshed"
	outcomeAdopted     = "adopted"
	outcomeLogout      = "logout"
	outcomeBusy        = "lock_busy"
	outcomeCouldNotTel = "could_not_tell"
	outcomeAhead       = "other_guest_ahead"
)

func runRefreshProbe(t *testing.T, dir, guest string, emit func(probeLine)) {
	t.Helper()

	endpoint := probeEnv(t, "BILLET_AGENTHOME_TOKEN_URL")
	trials := probeInt(t, "BILLET_AGENTHOME_TRIALS", 100)
	start := time.UnixMilli(int64(probeInt(t, "BILLET_AGENTHOME_START_MS", 0)))
	interval := probeMillis(t, "BILLET_AGENTHOME_INTERVAL_MS", 2*time.Second)
	skew := probeMillis(t, "BILLET_AGENTHOME_SKEW_MS", 0)
	stall := probeMillis(t, "BILLET_AGENTHOME_STALL_MS", 0)
	write := os.Getenv("BILLET_AGENTHOME_WRITE")

	opts := dirLockOptions{
		Stale:      probeMillis(t, "BILLET_AGENTHOME_STALE_MS", 10*time.Second),
		Update:     probeMillis(t, "BILLET_AGENTHOME_UPDATE_MS", 5*time.Second),
		Retries:    probeInt(t, "BILLET_AGENTHOME_RETRIES", 10),
		MinBackoff: probeMillis(t, "BILLET_AGENTHOME_MIN_BACKOFF_MS", 100*time.Millisecond),
		MaxBackoff: probeMillis(t, "BILLET_AGENTHOME_MAX_BACKOFF_MS", time.Second),
		Now:        func() time.Time { return time.Now().Add(skew) },
	}

	creds := filepath.Join(dir, ".credentials.json")
	client := &http.Client{Timeout: 30 * time.Second}
	// THE BARRIER IS ASKED FOR, NEVER LEFT OUT BY OMISSION: 1 runs a guest alone, and more
	// than 1 holds every trial until they all reach it.
	guests, err := strconv.Atoi(probeEnv(t, "BILLET_AGENTHOME_GUESTS"))
	if err != nil || guests < 1 {
		t.Fatalf("BILLET_AGENTHOME_GUESTS is %q; how many guests run these trials", os.Getenv("BILLET_AGENTHOME_GUESTS"))
	}

	// A BATCH IS NAMED BY ITS START, so two guests running trials together are told one.
	if guests > 1 && start.UnixMilli() == 0 {
		t.Fatal("BILLET_AGENTHOME_START_MS names the batch the guests' barriers share; it is required with more than one guest")
	}

	indeterminate := 0

	for k := 1; k <= trials; k++ {
		// ONE START FOR BOTH GUESTS, read from the host's clock as each guest's own: a
		// skewed guest is told its offset and waits by the host's.
		time.Sleep(time.Until(start.Add(time.Duration(k) * interval)))

		// AND, WITH A BARRIER, NOT BEFORE THE OTHER GUEST IS READY FOR THE SAME TRIAL: a
		// schedule alone lets a guest whose trials ran long drift a trial behind, and two
		// guests a trial apart never contend.
		if guests > 1 && !standInBarrier(t.Context(), endpoint, strconv.FormatInt(start.UnixMilli(), 10), k, guest, guests) {
			emit(probeLine{Trial: k, Outcome: outcomeCouldNotTel, Detail: "the other guest never reached the trial"})

			indeterminate++

			continue
		}

		began := time.Now()
		r := refreshTrial(t.Context(), client, endpoint, creds, k, opts, stall, write)

		if r.outcome == outcomeCouldNotTel || r.outcome == outcomeAhead {
			indeterminate++
		}

		line := probeLine{Trial: k, Outcome: r.outcome, Detail: r.detail, Values: map[string]float64{
			"ms": float64(time.Since(began).Microseconds()) / 1000, "steals": float64(r.steals),
			"attempts": float64(r.attempts), "waited_ms": float64(r.waited.Microseconds()) / 1000,
		}}
		if r.compromised != "" && r.compromised != couldNotTellLock {
			line.Values["compromised"] = 1
			line.Detail = strings.TrimSpace(line.Detail + " compromised: " + r.compromised)
		}

		emit(line)
	}

	// EVERY TRIAL IS STILL PRINTED, and then the run says it could not tell, rather than
	// passing over trials that measured nothing.
	if indeterminate > 0 {
		t.Errorf("%d of %d trials could not tell what happened, or found the other guest a trial ahead",
			indeterminate, trials)
	}
}

// standInBarrier waits at the stand-in endpoint's barrier for trial, answering whether every
// guest arrived.
//
// ITS OWN CLIENT, longer than the endpoint's own wait: the other guest's trial before may run
// for tens of seconds at a long round trip.
func standInBarrier(ctx context.Context, endpoint, batch string, trial int, guest string, guests int) bool {
	client := &http.Client{Timeout: 5 * time.Minute}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/barrier?%s", endpoint, url.Values{"batch": {batch}, "trial": {strconv.Itoa(trial)}, "guest": {guest}, "guests": {strconv.Itoa(guests)}}.Encode()), http.NoBody)
	if err != nil {
		return false
	}

	resp, err := client.Do(req)
	if err != nil {
		return false
	}

	_ = resp.Body.Close()

	return resp.StatusCode == http.StatusOK
}

// refreshTrial is one login refresh as the agent makes it: take the lock, read the file,
// adopt a refresh another holder made for this trial, otherwise post the file's token and
// write what comes back, then let go. stall holds it between the read and the post with its
// renewals stopped, as a suspended process does.
func refreshTrial(ctx context.Context, client *http.Client, endpoint, creds string, trial int, opts dirLockOptions,
	stall time.Duration, write string,
) trialResult {
	lock, err := acquireDirLock(creds+".lock", opts)
	var busy lockBusy
	if errors.As(err, &busy) {
		return trialResult{outcome: outcomeBusy, attempts: busy.attempts, waited: busy.waited}
	}

	if err != nil {
		return trialResult{outcome: outcomeCouldNotTel, detail: err.Error()}
	}

	outcome, detail := refreshHeld(ctx, client, endpoint, creds, trial, lock, stall, write)

	// THE VERDICT IS READ AFTER THE RELEASE, which is where a lock lost within one renewal
	// period is found.
	if err := lock.release(); err != nil {
		outcome, detail = outcomeCouldNotTel, err.Error()
	}

	r := trialResult{outcome: outcome, detail: detail, steals: lock.steals, attempts: lock.attempts,
		waited: lock.waited, compromised: lock.Compromised()}
	if r.compromised == couldNotTellLock {
		r.outcome, r.detail = outcomeCouldNotTel, couldNotTellLock
	}

	return r
}

// couldNotTellLock is a release that could not read its lock, so cannot say whether it was
// still the holder's.
const couldNotTellLock = "could not tell whether the lock was still this holder's"

// trialResult is one trial in one guest: its outcome and what taking the lock cost.
type trialResult struct {
	outcome, detail string
	steals          int
	attempts        int
	waited          time.Duration
	compromised     string
}

// refreshHeld is a trial's work while it holds the lock.
func refreshHeld(ctx context.Context, client *http.Client, endpoint, creds string, trial int, lock *dirLock, stall time.Duration,
	write string,
) (string, string) {
	raw, err := os.ReadFile(creds)
	if err != nil {
		return outcomeCouldNotTel, "read the credentials: " + err.Error()
	}

	var c standInCredentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return outcomeCouldNotTel, "the credentials do not parse"
	}

	// EXACTLY THIS TRIAL'S REFRESH IS ADOPTED: a file already past it says the other guest ran
	// ahead, and is no proof the two contended.
	switch {
	case c.Trial == trial:
		return outcomeAdopted, ""
	case c.Trial > trial:
		return outcomeAhead, "the credentials were already refreshed for trial " + strconv.Itoa(c.Trial)
	}

	if stall > 0 {
		lock.pause(true)
		time.Sleep(stall)
		lock.pause(false)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/token",
		strings.NewReader(url.Values{"refresh_token": {c.RefreshToken}}.Encode()))
	if err != nil {
		return outcomeCouldNotTel, "build the refresh: " + err.Error()
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return outcomeCouldNotTel, "post the refresh: " + err.Error()
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()

	if err != nil {
		return outcomeCouldNotTel, "read the refresh's answer: " + err.Error()
	}

	// A LOGOUT IS THE ENDPOINT SAYING THE TOKEN WAS SPENT (invalid_grant); any other refusal
	// is a request this probe got wrong, which says nothing either way.
	if resp.StatusCode == http.StatusBadRequest {
		var refusal struct {
			Error string `json:"error"`
		}

		if json.Unmarshal(body, &refusal) == nil && refusal.Error == "invalid_grant" {
			return outcomeLogout, ""
		}

		return outcomeCouldNotTel, "the refresh was refused as malformed"
	}

	var answer struct {
		RefreshToken string `json:"refresh_token"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &answer) != nil || answer.RefreshToken == "" {
		return outcomeCouldNotTel, "the refresh answered " + strconv.Itoa(resp.StatusCode)
	}

	next, err := json.Marshal(standInCredentials{RefreshToken: answer.RefreshToken, Trial: trial})
	if err != nil {
		return outcomeCouldNotTel, err.Error()
	}

	if err := writeDocument(creds, next, write); err != nil {
		return outcomeCouldNotTel, "write the credentials: " + err.Error()
	}

	return outcomeRefreshed, ""
}

// writeDocument writes a whole document as the agent does: "rename" writes a temporary
// beside it, syncs it and renames it over; "inplace" truncates and writes the file itself.
func writeDocument(path string, data []byte, how string) error {
	switch how {
	case "", "rename":
		tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())

		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}

		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)

			return err
		}

		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)

			return err
		}

		if err := f.Close(); err != nil {
			_ = os.Remove(tmp)

			return err
		}

		return os.Rename(tmp, path)
	case "inplace":
		return os.WriteFile(path, data, 0o600)
	default:
		return fmt.Errorf("agenthome: no write pattern %q", how)
	}
}

// ---- append ----

func runAppendProbe(t *testing.T, dir, guest string, emit func(probeLine)) {
	t.Helper()

	count := probeInt(t, "BILLET_AGENTHOME_APPENDS", 500)
	size := probeInt(t, "BILLET_AGENTHOME_APPEND_BYTES", 2048)
	fsync := os.Getenv("BILLET_AGENTHOME_FSYNC") == "1"

	path := filepath.Join(dir, "projects", "-work-agenthome", guest+"-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("make the transcript's directory: %v", err)
	}

	samples := make([]time.Duration, 0, count)

	for i := range count {
		began := time.Now()

		if err := appendOnce(path, appendLine(i, size), fsync); err != nil {
			emit(probeLine{Outcome: outcomeCouldNotTel, Detail: err.Error()})
			t.Fatalf("append: %v", err)
		}

		samples = append(samples, time.Since(began))
	}

	// EVERY LINE, WHOLE AND IN ORDER, not only as many bytes as were written.
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the transcript back: %v", err)
	}

	outcome := "ok"
	if !bytes.Equal(got, appendLines(count, size)) {
		outcome = "failed"
	}

	values := percentiles(samples)
	values["bytes"] = float64(len(got))

	emit(probeLine{Outcome: outcome, Values: values})

	if outcome != "ok" {
		t.Errorf("the transcript read back is not the %d lines appended", count)
	}
}

// appendLine is the i'th line the append probe writes: its number, padded to size bytes.
func appendLine(i, size int) []byte {
	head := fmt.Appendf(nil, "%08d ", i)

	return append(append(head, bytes.Repeat([]byte("x"), max(size-len(head)-1, 0))...), '\n')
}

// appendLines is what count appends leave in a file.
func appendLines(count, size int) []byte {
	var b []byte
	for i := range count {
		b = append(b, appendLine(i, size)...)
	}

	return b
}

// appendOnce opens, appends one line and closes, as the agent appends a transcript line,
// syncing first when asked.
func appendOnce(path string, line []byte, fsync bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}

	if n, err := f.Write(line); err != nil {
		_ = f.Close()

		// PART OF THE LINE MAY BE IN THE FILE: a short write is not a refused one.
		if n > 0 {
			return fmt.Errorf("%w: %d of %d bytes written: %w", errAfterWrite, n, len(line), err)
		}

		return err
	}

	if fsync {
		if err := f.Sync(); err != nil {
			_ = f.Close()

			return fmt.Errorf("%w: fsync: %w", errAfterWrite, err)
		}
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: close: %w", errAfterWrite, err)
	}

	return nil
}

// errAfterWrite is a failure once the line was written: the bytes may be in the file, so
// whether the append landed is unknown, not refused.
var errAfterWrite = errors.New("agenthome: failed after the write")

// percentiles summarises samples in milliseconds: p50, p95, p99 and the maximum.
func percentiles(samples []time.Duration) map[string]float64 {
	if len(samples) == 0 {
		return map[string]float64{"n": 0}
	}

	sorted := slices.Clone(samples)
	slices.Sort(sorted)

	at := func(q float64) float64 {
		i := int(math.Ceil(q*float64(len(sorted)))) - 1
		i = max(0, min(i, len(sorted)-1))

		return float64(sorted[i].Microseconds()) / 1000
	}

	return map[string]float64{
		"n": float64(len(sorted)), "p50_ms": at(0.50), "p95_ms": at(0.95), "p99_ms": at(0.99),
		"max_ms": float64(sorted[len(sorted)-1].Microseconds()) / 1000,
	}
}

// ---- rewrite ----

func runRewriteProbe(t *testing.T, dir, guest string, emit func(probeLine)) {
	t.Helper()

	rounds := probeInt(t, "BILLET_AGENTHOME_ROUNDS", 200)
	locked := os.Getenv("BILLET_AGENTHOME_LOCKED") == "1"
	write := os.Getenv("BILLET_AGENTHOME_WRITE")
	file := filepath.Join(dir, probeEnv(t, "BILLET_AGENTHOME_FILE"))
	opts := dirLockOptions{
		Stale: probeMillis(t, "BILLET_AGENTHOME_STALE_MS", 10*time.Second), Update: probeMillis(t,
			"BILLET_AGENTHOME_UPDATE_MS", 5*time.Second),
		Retries: probeInt(t, "BILLET_AGENTHOME_RETRIES", 10), MinBackoff: 100 * time.Millisecond,
		MaxBackoff: time.Second, Now: time.Now,
	}

	corrupt, lost, busy, written, compromised, unknown := 0, 0, 0, 0, 0, 0

	checked, corruptRun, attempted, stuck := 0, 0, 0, false

	for round := 1; round <= rounds; round++ {
		// EVERY ROUND BEGUN COUNTS, one refused the lock included.
		attempted = round

		var lock *dirLock

		if locked {
			l, err := acquireDirLock(file+".lock", opts)
			if errors.Is(err, errLockBusy) {
				busy++

				continue
			}

			if err != nil {
				t.Fatalf("take the lock: %v", err)
			}

			lock = l
		}

		doc, readErr := readDocument(file)

		switch {
		case errors.Is(readErr, errNotJSON):
			corrupt++
			corruptRun++

			// A DOCUMENT THAT STAYS CORRUPT ends the measurement after this round's release: no
			// writer will write over it, so every later round would measure nothing.
			stuck = corruptRun >= 20
		case errors.Is(readErr, errNoDocument) && written > 0:
			// GONE AFTER WE WROTE IT is no lost update the other writer made; it is something
			// this probe cannot account for.
			unknown++
			doc = map[string]int{}
		case errors.Is(readErr, errNoDocument):
			doc = map[string]int{}
		case readErr != nil:
			t.Fatalf("read the document: %v", readErr)
		}

		if !errors.Is(readErr, errNotJSON) {
			corruptRun = 0
		}

		// OUR OWN LAST WRITE IS IN WHAT WE READ, or the other writer's rewrite lost it: the
		// round we last wrote, not the round before, since a round refused the lock wrote none.
		if written > 0 && readErr == nil {
			checked++

			if doc[guest] != written {
				lost++
			}
		}

		// A ROUND THAT READ A CORRUPT DOCUMENT WRITES NOTHING: writing what it could not read
		// would erase the other writer's key, which that writer would then count as a loss.
		if !errors.Is(readErr, errNotJSON) {
			doc[guest] = round
			written = round

			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}

			if err := writeDocument(file, data, write); err != nil {
				t.Fatalf("write the document: %v", err)
			}
		}

		if lock != nil {
			if err := lock.release(); err != nil {
				t.Fatalf("release the lock: %v", err)
			}

			switch lock.Compromised() {
			case "":
			case couldNotTellLock:
				unknown++
			default:
				compromised++
			}
		}

		if stuck {
			break
		}
	}

	// NO LOSS IS CLAIMED FROM NO COMPARISON: rounds that never read back a write of their
	// own say nothing of lost writes.
	outcome := "ok"
	if unknown > 0 || checked == 0 || stuck {
		outcome = outcomeCouldNotTel
	}

	stuckRuns := 0.0
	if stuck {
		stuckRuns = 1
	}

	emit(probeLine{Outcome: outcome, Values: map[string]float64{
		"rounds": float64(attempted), "corrupt_reads": float64(corrupt), "lost_own_writes": float64(lost),
		"stopped_corrupt": stuckRuns,
		"writes_checked":  float64(checked),
		"lock_busy":       float64(busy), "lock_compromised": float64(compromised), "lock_unknown": float64(unknown),
	}})

	if unknown > 0 {
		t.Errorf("%d rounds could not tell whether their lock was still theirs, or found the document gone", unknown)
	}

	if stuck {
		t.Errorf("the document stayed corrupt for %d reads, so the run stopped at round %d", corruptRun, attempted)
	}
}

// errNoDocument is a document not there, which before the first write is an empty one.
var errNoDocument = errors.New("agenthome: the document is not there")

// errNotJSON is a document that was read whole and does not parse.
var errNotJSON = errors.New("agenthome: the document does not parse")

// readDocument reads the shared document; a file not there yet is an empty one.
func readDocument(path string) (map[string]int, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]int{}, errNoDocument
	}

	if err != nil {
		return nil, err
	}

	doc := map[string]int{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errNotJSON
	}

	return doc, nil
}

// ---- link cut ----

func runLinkCutProbe(t *testing.T, dir, guest string, emit func(probeLine)) {
	t.Helper()

	duration := probeMillis(t, "BILLET_AGENTHOME_DURATION_MS", 10*time.Minute)
	every := probeMillis(t, "BILLET_AGENTHOME_EVERY_MS", 500*time.Millisecond)
	path := filepath.Join(dir, "projects", "-work-agenthome", "linkcut-"+guest+".jsonl")

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("make the transcript's directory: %v", err)
	}

	grace := probeMillis(t, "BILLET_AGENTHOME_GRACE_MS", time.Minute)

	type done struct {
		seq   int
		began time.Time
		took  time.Duration
		err   error
	}

	// EVERY TICK STARTS A WRITE, whatever the earlier ones are doing: a write on a cut link can
	// block in the kernel for as long as the client waits, and one that blocked the loop would
	// make the schedule the measurement's casualty. Each answers when it ends, however late.
	results := make(chan done, 1024)
	pending := map[int]time.Time{}
	counts := map[string]int{}

	record := func(d done) {
		delete(pending, d.seq)

		values := map[string]float64{"seq": float64(d.seq), "ms": float64(d.took.Microseconds()) / 1000,
			"at_unix_ms": float64(d.began.UnixMilli())}

		outcome := "acknowledged"

		switch {
		case errors.Is(d.err, errAfterWrite):
			outcome = "durability_unknown"
		case d.err != nil:
			outcome = "refused"
		case d.took > 30*time.Second:
			outcome = "acknowledged_late"
		}

		counts[outcome]++

		line := probeLine{Trial: d.seq, Outcome: outcome, Values: values}
		if d.err != nil {
			line.Detail = d.err.Error()
		}

		emit(line)
	}

	tick := time.NewTicker(every)
	stop := time.After(duration)

	for seq := 1; ; seq++ {
		select {
		case <-stop:
			tick.Stop()

			// THE WRITES STILL OUT are waited on for a grace, and what never answered is
			// unacknowledged: not failed, since it may yet land.
			wait := time.After(grace)

			for len(pending) > 0 {
				select {
				case d := <-results:
					record(d)
				case <-wait:
					// WHAT HAD ANSWERED BY THE DEADLINE is taken first, so a completion queued
					// beside the deadline is not called unacknowledged.
					for drained := false; !drained; {
						select {
						case d := <-results:
							record(d)
						default:
							drained = true
						}
					}

					for s, began := range pending {
						counts["unacknowledged"]++

						emit(probeLine{Trial: s, Outcome: "unacknowledged", Values: map[string]float64{
							"seq": float64(s), "at_unix_ms": float64(began.UnixMilli())}})
					}

					pending = map[int]time.Time{}
				}
			}

			summary := map[string]float64{}
			for k, v := range counts {
				summary[k] = float64(v)
			}

			emit(probeLine{Outcome: "summary", Values: summary})

			return
		case d := <-results:
			record(d)
			seq--

			continue
		case <-tick.C:
		}

		began := time.Now()
		pending[seq] = began
		line := fmt.Appendf(nil, "{\"seq\":%d,\"at\":%d}\n", seq, began.UnixMilli())

		go func(seq int) {
			err := appendOnce(path, line, true)
			results <- done{seq: seq, began: began, took: time.Since(began), err: err}
		}(seq)
	}
}
