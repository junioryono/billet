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
}

// acquireDirLock takes the lock at path, as proper-lockfile's lock() does: mkdir, and on
// EEXIST a stale lock is removed and taken once more without the staleness check, a live
// one retried with backoff. It answers how many stale locks it removed on the way.
func acquireDirLock(path string, opts dirLockOptions) (*dirLock, error) {
	backoff := opts.MinBackoff
	steals := 0

	for attempt := 0; ; attempt++ {
		err := tryDirLock(path, opts, true)
		if err == nil {
			l := &dirLock{path: path, opts: opts, stop: make(chan struct{}), done: make(chan struct{}), steals: steals}
			if err := l.stamp(); err != nil {
				_ = os.Remove(path)

				return nil, err
			}

			go l.renew()

			return l, nil
		}

		var stolen staleRemoved
		if errors.As(err, &stolen) {
			steals++

			if err := tryDirLock(path, opts, false); err == nil {
				l := &dirLock{path: path, opts: opts, stop: make(chan struct{}), done: make(chan struct{}), steals: steals}
				if err := l.stamp(); err != nil {
					_ = os.Remove(path)

					return nil, err
				}

				go l.renew()

				return l, nil
			} else if !errors.Is(err, errLockBusy) {
				return nil, err
			}
		} else if !errors.Is(err, errLockBusy) {
			return nil, err
		}

		if attempt >= opts.Retries {
			return nil, errLockBusy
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
		// RELEASED BETWEEN THE MKDIR AND THE STAT: taken again at once, as the agent does.
		return tryDirLock(path, opts, true)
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
func (l *dirLock) stamp() error {
	now := l.opts.Now().Truncate(time.Millisecond)
	if err := os.Chtimes(l.path, now, now); err != nil {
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

// renew is the holder's renewal loop: each Update it proves the lock's mtime is still the
// one it set (another holder's removal or stamp makes it the agent's "compromised"), and
// sets it again. A renewal later than Stale is compromised too.
func (l *dirLock) renew() {
	defer close(l.done)

	tick := time.NewTicker(l.opts.Update)
	defer tick.Stop()

	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
		}

		l.mu.Lock()
		paused, mtime, last := l.paused, l.mtime, l.lastUpdate
		l.mu.Unlock()

		if paused {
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

			continue
		case !st.ModTime().Equal(mtime):
			l.compromise("the lock's mtime is not the one its holder set")

			return
		}

		if err := l.stamp(); err != nil {
			if last.Add(l.opts.Stale).Before(l.opts.Now()) {
				l.compromise("the lock could not be renewed within the stale threshold")

				return
			}
		}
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
func (l *dirLock) release() error {
	close(l.stop)
	<-l.done

	if l.Compromised() != "" {
		return nil
	}

	if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("agenthome: release the lock: %w", err)
	}

	return nil
}

// ---- the stand-in token endpoint ----

// standInTokens is a token endpoint that rotates its refresh token on every refresh, as a
// subscription login's does: a refresh token is good once, and a second use of one is the
// logout the agent would show. Only the orchestrator serves it.
type standInTokens struct {
	mu      sync.Mutex
	current string
	serial  int
	granted int
	logouts int
}

func newStandInTokens() *standInTokens {
	return &standInTokens{}
}

// reset starts a new login and answers its first refresh token.
func (s *standInTokens) reset() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.serial++
	s.current = "rt-" + strconv.Itoa(s.serial)

	return s.current
}

// refresh answers a new refresh token for the current one, and a logout for any other.
func (s *standInTokens) refresh(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if token == "" || token != s.current {
		s.logouts++

		return "", false
	}

	s.serial++
	s.current = "rt-" + strconv.Itoa(s.serial)
	s.granted++

	return s.current, true
}

// counts answers how many refreshes it granted and how many logouts it gave.
func (s *standInTokens) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.granted, s.logouts
}

// ServeHTTP is the endpoint: POST /reset, POST /token with refresh_token, GET /counts.
func (s *standInTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/reset":
		writeJSON(w, http.StatusOK, map[string]string{"refresh_token": s.reset()})
	case r.Method == http.MethodPost && r.URL.Path == "/token":
		if err := r.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})

			return
		}

		next, ok := s.refresh(r.PostForm.Get("refresh_token"))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})

			return
		}

		writeJSON(w, http.StatusOK, map[string]string{"refresh_token": next})
	case r.Method == http.MethodGet && r.URL.Path == "/counts":
		refreshes, logouts := s.counts()
		writeJSON(w, http.StatusOK, map[string]int{"refreshes": refreshes, "logouts": logouts})
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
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
)

func runRefreshProbe(t *testing.T, dir, guest string, emit func(probeLine)) {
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

	for k := 1; k <= trials; k++ {
		// ONE START FOR BOTH GUESTS, read from the host's clock as each guest's own: a
		// skewed guest is told its offset and waits by the host's.
		time.Sleep(time.Until(start.Add(time.Duration(k) * interval)))

		began := time.Now()
		outcome, detail, steals, compromised := refreshTrial(client, endpoint, creds, k, opts, stall, write)

		line := probeLine{Trial: k, Outcome: outcome, Detail: detail, Values: map[string]float64{
			"ms": float64(time.Since(began).Microseconds()) / 1000, "steals": float64(steals),
		}}
		if compromised != "" {
			line.Values["compromised"] = 1
			line.Detail = strings.TrimSpace(line.Detail + " compromised: " + compromised)
		}

		emit(line)
	}
}

// refreshTrial is one login refresh as the agent makes it: take the lock, read the file,
// adopt a refresh another holder made for this trial, otherwise post the file's token and
// write what comes back, then let go. stall holds it between the read and the post with its
// renewals stopped, as a suspended process does.
func refreshTrial(client *http.Client, endpoint, creds string, trial int, opts dirLockOptions,
	stall time.Duration, write string,
) (string, string, int, string) {
	lock, err := acquireDirLock(creds+".lock", opts)
	if errors.Is(err, errLockBusy) {
		return outcomeBusy, "", 0, ""
	}

	if err != nil {
		return outcomeCouldNotTel, err.Error(), 0, ""
	}

	defer func() { _ = lock.release() }()

	raw, err := os.ReadFile(creds)
	if err != nil {
		return outcomeCouldNotTel, "read the credentials: " + err.Error(), lock.steals, ""
	}

	var c standInCredentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return outcomeCouldNotTel, "the credentials do not parse", lock.steals, ""
	}

	if c.Trial >= trial {
		return outcomeAdopted, "", lock.steals, lock.Compromised()
	}

	if stall > 0 {
		lock.pause(true)
		time.Sleep(stall)
		lock.pause(false)
	}

	resp, err := client.PostForm(endpoint+"/token", url.Values{"refresh_token": {c.RefreshToken}})
	if err != nil {
		return outcomeCouldNotTel, "post the refresh: " + err.Error(), lock.steals, lock.Compromised()
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()

	if err != nil {
		return outcomeCouldNotTel, "read the refresh's answer: " + err.Error(), lock.steals, lock.Compromised()
	}

	if resp.StatusCode == http.StatusBadRequest {
		return outcomeLogout, "", lock.steals, lock.Compromised()
	}

	var answer struct {
		RefreshToken string `json:"refresh_token"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &answer) != nil || answer.RefreshToken == "" {
		return outcomeCouldNotTel, "the refresh answered " + strconv.Itoa(resp.StatusCode), lock.steals,
			lock.Compromised()
	}

	next, err := json.Marshal(standInCredentials{RefreshToken: answer.RefreshToken, Trial: trial})
	if err != nil {
		return outcomeCouldNotTel, err.Error(), lock.steals, lock.Compromised()
	}

	if err := writeDocument(creds, next, write); err != nil {
		return outcomeCouldNotTel, "write the credentials: " + err.Error(), lock.steals, lock.Compromised()
	}

	return outcomeRefreshed, "", lock.steals, lock.Compromised()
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
	count := probeInt(t, "BILLET_AGENTHOME_APPENDS", 500)
	size := probeInt(t, "BILLET_AGENTHOME_APPEND_BYTES", 2048)
	sync := os.Getenv("BILLET_AGENTHOME_FSYNC") == "1"

	path := filepath.Join(dir, "projects", "-work-agenthome", guest+"-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("make the transcript's directory: %v", err)
	}

	line := append(bytes.Repeat([]byte("x"), size-1), '\n')
	samples := make([]time.Duration, 0, count)

	for range count {
		began := time.Now()

		if err := appendOnce(path, line, sync); err != nil {
			emit(probeLine{Outcome: outcomeCouldNotTel, Detail: err.Error()})
			t.Fatalf("append: %v", err)
		}

		samples = append(samples, time.Since(began))
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("read the transcript back: %v", err)
	}

	outcome := "ok"
	if st.Size() != int64(count*size) {
		outcome = "failed"
	}

	values := percentiles(samples)
	values["bytes"] = float64(st.Size())

	emit(probeLine{Outcome: outcome, Values: values})
}

// appendOnce opens, appends one line and closes, as the agent appends a transcript line,
// syncing first when asked.
func appendOnce(path string, line []byte, sync bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}

	if _, err := f.Write(line); err != nil {
		_ = f.Close()

		return err
	}

	if sync {
		if err := f.Sync(); err != nil {
			_ = f.Close()

			return err
		}
	}

	return f.Close()
}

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

	corrupt, lost, busy := 0, 0, 0

	for round := 1; round <= rounds; round++ {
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
			doc = map[string]int{}
		case readErr != nil:
			t.Fatalf("read the document: %v", readErr)
		}

		// OUR OWN LAST WRITE IS IN WHAT WE READ, or the other writer's rewrite lost it.
		if round > 1 && doc[guest] != round-1 {
			lost++
		}

		doc[guest] = round

		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}

		if err := writeDocument(file, data, write); err != nil {
			t.Fatalf("write the document: %v", err)
		}

		if lock != nil {
			if err := lock.release(); err != nil {
				t.Fatalf("release the lock: %v", err)
			}
		}
	}

	emit(probeLine{Outcome: "ok", Values: map[string]float64{
		"rounds": float64(rounds), "corrupt_reads": float64(corrupt), "lost_own_writes": float64(lost),
		"lock_busy": float64(busy),
	}})
}

// errNotJSON is a document that was read whole and does not parse.
var errNotJSON = errors.New("agenthome: the document does not parse")

// readDocument reads the shared document; a file not there yet is an empty one.
func readDocument(path string) (map[string]int, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]int{}, nil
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
	duration := probeMillis(t, "BILLET_AGENTHOME_DURATION_MS", 10*time.Minute)
	every := probeMillis(t, "BILLET_AGENTHOME_EVERY_MS", 500*time.Millisecond)
	path := filepath.Join(dir, "projects", "-work-agenthome", "linkcut-"+guest+".jsonl")

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("make the transcript's directory: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()

	written, failed := 0, 0
	var firstFail, lastFail time.Time

	tick := time.NewTicker(every)
	defer tick.Stop()

	for seq := 1; ; seq++ {
		select {
		case <-ctx.Done():
			emit(probeLine{Outcome: "ok", Values: map[string]float64{
				"written": float64(written), "failed": float64(failed),
				"first_fail_unix_ms": unixMillisOrZero(firstFail), "last_fail_unix_ms": unixMillisOrZero(lastFail),
			}})

			return
		case <-tick.C:
		}

		// EACH WRITE IN A GOROUTINE OF ITS OWN WITH A BOUND, because a write on a cut link
		// can block in the kernel for as long as the client waits, and the timeline is the
		// measurement.
		began := time.Now()
		line := fmt.Appendf(nil, "{\"seq\":%d,\"at\":%d}\n", seq, began.UnixMilli())
		result := make(chan error, 1)

		go func() { result <- appendOnce(path, line, true) }()

		var err error

		select {
		case err = <-result:
		case <-time.After(30 * time.Second):
			err = errors.New("blocked for 30 s")
		}

		values := map[string]float64{"seq": float64(seq), "ms": float64(time.Since(began).Microseconds()) / 1000,
			"at_unix_ms": float64(began.UnixMilli())}

		if err != nil {
			failed++
			if firstFail.IsZero() {
				firstFail = began
			}

			lastFail = began

			emit(probeLine{Trial: seq, Outcome: "failed", Detail: err.Error(), Values: values})

			continue
		}

		written++

		emit(probeLine{Trial: seq, Outcome: "ok", Values: values})
	}
}

func unixMillisOrZero(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}

	return float64(t.UnixMilli())
}
