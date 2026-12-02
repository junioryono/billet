package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// The pieces of TestRealAgentHomeFromTwoGuests and TestAgentHomeProbe that decide what the
// measurement says, proved without a host: the stand-in lock keeps out a live holder and
// takes a stale one, a skewed clock or a stalled holder is what turns that into a second
// refresh, the stand-in endpoint counts a reused token as a logout, and a script typed into a
// terminal is found again by its marker.

func lockOptions(stale time.Duration, now func() time.Time) dirLockOptions {
	return dirLockOptions{
		Stale: stale, Update: stale / 2, Retries: 0, MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		Now: now,
	}
}

func TestAgentHomeLockKeepsOutASecondHolderUntilItIsReleased(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), ".credentials.json.lock")
	opts := lockOptions(time.Hour, time.Now)

	first, err := acquireDirLock(path, opts)
	if err != nil {
		t.Fatalf("the first holder: %v", err)
	}

	if _, err := acquireDirLock(path, opts); !errors.Is(err, errLockBusy) {
		t.Fatalf("a second holder of a live lock: %v, want errLockBusy", err)
	}

	if err := first.release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	second, err := acquireDirLock(path, opts)
	if err != nil {
		t.Fatalf("a holder after the release: %v", err)
	}

	if second.steals != 0 {
		t.Errorf("a released lock was counted as stolen %d times", second.steals)
	}

	if err := second.release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestAgentHomeLockTakesOnlyAStaleLock(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		age   time.Duration
		taken bool
	}{
		{"older than stale", 2 * time.Minute, true},
		{"younger than stale", 10 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "x.lock")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}

			old := time.Now().Add(-tc.age)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}

			l, err := acquireDirLock(path, lockOptions(time.Minute, time.Now))
			if !tc.taken {
				if !errors.Is(err, errLockBusy) {
					t.Fatalf("a live lock: %v, want errLockBusy", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("a stale lock was not taken: %v", err)
			}

			if l.steals != 1 {
				t.Errorf("steals = %d, want 1", l.steals)
			}

			if err := l.release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A CLOCK AHEAD OF THE HOLDER'S BY MORE THAN STALE judges a live, renewed lock stale and
// takes it, and the holder's next renewal finds the lock is no longer the one it set.
func TestAgentHomeLockASkewedClockTakesALiveLock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x.lock")
		stale := 10 * time.Second

		holder, err := acquireDirLock(path, lockOptions(stale, time.Now))
		if err != nil {
			t.Fatal(err)
		}

		ahead := func() time.Time { return time.Now().Add(2 * stale) }

		thief, err := acquireDirLock(path, lockOptions(stale, ahead))
		if err != nil {
			t.Fatalf("a clock 2x stale ahead did not take the live lock: %v", err)
		}

		if thief.steals != 1 {
			t.Errorf("steals = %d, want 1", thief.steals)
		}

		time.Sleep(stale)
		synctest.Wait()

		if holder.Compromised() == "" {
			t.Error("the holder's renewal did not see its lock taken")
		}

		if err := thief.release(); err != nil {
			t.Errorf("the thief's release: %v", err)
		}

		if err := holder.release(); err != nil {
			t.Errorf("the holder's release: %v", err)
		}
	})
}

func TestAgentHomeFindsTheOneTapALaunchAdded(t *testing.T) {
	t.Parallel()

	if got, err := onlyNew([]string{"bt-1", "bt-2"}, []string{"bt-2", "bt-1", "bt-7"}); err != nil || got != "bt-7" {
		t.Errorf("one new member: %q, %v", got, err)
	}

	for _, after := range [][]string{{"bt-1"}, {"bt-1", "bt-3", "bt-4"}} {
		if _, err := onlyNew([]string{"bt-1"}, after); err == nil {
			t.Errorf("members %v after [bt-1] named one tap", after)
		}
	}
}

// A GUEST'S ADDRESS IS ITS ONE DELIMITED RECORD, whatever the terminal printed around it.
func TestAgentHomeLearnsAGuestsAddressFromItsRecord(t *testing.T) {
	t.Parallel()

	paste := "\x1b[?2004h\x1b[?2004l\r"

	for out, want := range map[string]string{
		paste + "\r\n@@addr:10.252.0.17@@\r\n" + paste: "10.252.0.17",
		"@@addr:@@\n": "",
		"@@addr:10.252.0.17@@\n@@addr:10.252.0.18@@\n": "",
		"10.252.0.17\n":        "",
		"@@addr:999.1.1.1@@\n": "",
	} {
		addr, ok := parseAddrRecord(out)
		if got := map[bool]string{true: addr.String(), false: ""}[ok]; got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}

	// THE SCRIPT ITSELF PRINTS THE RECORD, run by a shell with a stand-in ip(1).
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}

	bin := t.TempDir()

	syscall.ForkLock.Lock()
	err = os.WriteFile(filepath.Join(bin, "ip"),
		// NOTHING ON THE FIRST ASK, as before a lease: the script waits for one.
		[]byte("#!/bin/sh\nif [ ! -e \"$0.asked\" ]; then : > \"$0.asked\"; exit 0; fi\n"+
			"echo '2: eth0    inet 10.252.0.17/24 brd 10.252.0.255 scope global eth0'\n"), 0o700)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	// WITHIN 15 s, so a script that does not stop at its first answer fails rather than
	// finding it in the end.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bash, "--norc", "--noprofile", "-c", learnAddrScript)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run the script: %v", err)
	}

	if addr, ok := parseAddrRecord(string(out)); !ok || addr.String() != "10.252.0.17" {
		t.Errorf("the script printed %q", out)
	}

	// TWO ADDRESSES ARE NO ANSWER, not the first of them.
	syscall.ForkLock.Lock()
	err = os.WriteFile(filepath.Join(bin, "ip"), []byte("#!/bin/sh\n"+
		"echo '2: eth0    inet 10.252.0.17/24 brd 10.252.0.255 scope global eth0'\n"+
		"echo '2: eth0    inet 10.252.0.18/24 brd 10.252.0.255 scope global secondary eth0'\n"), 0o700)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	cmd = exec.CommandContext(t.Context(), bash, "--norc", "--noprofile", "-c", learnAddrScript)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("run the script: %v", err)
	}

	if got := addrRecord.FindAllString(string(out), -1); !slices.Equal(got,
		[]string{"@@addr:10.252.0.17@@", "@@addr:10.252.0.18@@"}) {
		t.Errorf("the script printed %q for two addresses, not one record of each", got)
	}

	if addr, ok := parseAddrRecord(string(out)); ok {
		t.Errorf("a guest with two addresses answered %v", addr)
	}
}

// A TEMPORARY LEFT BY A KILLED RUN IS FOUND by its name as os.CreateTemp really makes it, and
// nothing else in the directory is.
func TestAgentHomeFindsTheTemporariesItLeaves(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for _, name := range []string{"ready", "001.result.json"} {
		f, err := os.CreateTemp(dir, "."+name+".*.tmp")
		if err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		if base := filepath.Base(f.Name()); !controlTemp.MatchString(base) {
			t.Errorf("%s, a temporary CreateTemp made, is not recognised", base)
		}
	}

	if name := claimedRequest("001.json"); !controlTemp.MatchString(name) {
		t.Errorf("%s, a claimed request, is not recognised", name)
	}

	for _, name := range []string{
		"ready", "001.json", "001.result.json", ".001.json.5.tmp", ".ready.tmp", "x.ready.5.tmp", ".ready.5.tmpx",
		".ready.x.tmp", ".claimed-x.json", ".claimed-001.json.tmp",
	} {
		if controlTemp.MatchString(name) {
			t.Errorf("%s is taken for a temporary", name)
		}
	}
}

// A CREDENTIAL'S VALUE THAT CANNOT BE BOUNDED, cut off or nested, is redacted to the end, and
// nothing of it is kept.
func TestAgentHomeRedactsACredentialItCannotBound(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		`{"access-token":["opaque-first","label]`:                         `{"access-token":"<redacted>"`,
		`{"x-api-key":{"inner":{"v":"opaque-first"}}}`:                    `{"x-api-key":"<redacted>"`,
		`{"refresh_token":"opaque-first`:                                  `{"refresh_token":"<redacted>"`,
		`{"token":[["a"],["opaque-first"]]} after`:                        `{"token":"<redacted>"`,
		`{"token":[{"v":["a"]},"opaque-first"]}`:                          `{"token":"<redacted>"`,
		"{\"x-api-key\": [\n  \"a\",\n  \"opaque-first\"\n]}\nlater line": `{"x-api-key": "<redacted>"`,
		`{"token":"bounded","next":"opaque-first"}`:                       `{"token":"<redacted>"`,
		`{"body":"{\"token\":\"opaque-first\"}"}`:                         `{"body":"{\"token\":"<redacted>"`,
		`{"a":"{\"b\":\"{\\\"token\\\":\\\"opaque-first\\\"}\"}"}`:        `{"a":"{\"b\":\"{\\\"token\\\":"<redacted>"`,
		`{'token': 'opaque-first', 'next': 'kept'}`:                       `{'token': "<redacted>"`,
		`{'token': b'opaque-first'}`:                                      `{'token': "<redacted>"`,
		`"password": 'a''opaque-first'`:                                   `"password": "<redacted>"`,
		`{"token"=>"opaque-first"}`:                                       `{"token"=>"<redacted>"`,
		`{"token owner's copy":"opaque-first"}`:                           `{"token owner's copy":"<redacted>"`,
		`{"Api Key":"opaque-first"}`:                                      `{"Api Key":"<redacted>"`,
		`{"aws:secret":"opaque-first"}`:                                   `{"aws:secret":"<redacted>"`,
		`{"to\u006ben":"opaque-first"}`:                                   `{"token":"<redacted>"`,
		`{"\u0054OKEN":"opaque-first"}`:                                   `{"TOKEN":"<redacted>"`,
		`{"password":"\u0022opaque-first"}`:                               `{"password":"<redacted>"`,
		`no credential \u007f here`:                                       `no credential \u007f here`,
		// A COUNT OR A FLAG UNDER A CREDENTIAL'S NAME IS NO CREDENTIAL, and what follows it
		// is judged on its own.
		`{"input_tokens":123,"output_tokens":4.5e2,"has_key":true,"api_key":null,"model":"m"}`: `{"input_tokens":123,"output_tokens":4.5e2,"has_key":true,"api_key":null,"model":"m"}`,
		`{"input_tokens": 12, "token":"opaque-first"} after`:                                   `{"input_tokens": 12, "token":"<redacted>"`,
		`{"token":123abc}`:                    `{"token":"<redacted>"`,
		`{"token":1e+,"next":"opaque-first"}`: `{"token":"<redacted>"`,
		`{"token":1-2}`:                       `{"token":"<redacted>"`,
		`{"token":-1}`:                        `{"token":-1}`,
	} {
		if got := redactText("before " + in); got != "before "+want {
			t.Errorf("%q redacted as %q, want %q", in, got, "before "+want)
		}
	}
}

func TestAgentHomeTakesOnlyNumberedRequests(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		"001.json": true, "12000.json": true, "001.result.json": false, "ready": false,
		"notes.json": false, "001.json.tmp": false, "../001.json": false,
	} {
		if got := requestName.MatchString(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}

	for name, want := range map[string]bool{
		"001.result.json": true, "001.json": false, "ready": false, "x.result.json": false, ".001.result.json.tmp": false,
	} {
		if got := resultName.MatchString(name); got != want {
			t.Errorf("as an answer, %q: %v, want %v", name, got, want)
		}
	}
}

func TestAgentHomeTokensRotateAndCountAReuseAsALogout(t *testing.T) {
	t.Parallel()

	s := newStandInTokens()
	first := s.reset()

	second, verdict := s.refresh(first)
	if verdict != refreshGranted || second == first {
		t.Fatalf("a refresh of the current token: %q, %v", second, verdict)
	}

	if _, verdict := s.refresh(first); verdict != refreshReused {
		t.Fatalf("a spent refresh token: %v, want a reuse", verdict)
	}

	// A TOKEN IT NEVER ISSUED, OR NONE, IS NO LOGOUT: only a spent one is.
	for _, never := range []string{"", "rt-never-issued"} {
		if _, verdict := s.refresh(never); verdict != refreshUnknown {
			t.Fatalf("token %q: %v, want unknown", never, verdict)
		}
	}

	if _, verdict := s.refresh(second); verdict != refreshGranted {
		t.Fatalf("the rotated token: %v, want granted", verdict)
	}

	if granted, logouts := s.counts(); granted != 2 || logouts != 1 {
		t.Fatalf("counts = %d granted, %d logouts; want 2 and 1", granted, logouts)
	}
}

// A TRIAL'S BARRIER OPENS ONLY WHEN EVERY GUEST HAS ARRIVED FOR THAT TRIAL.
func TestAgentHomeTheBarrierWaitsForEveryGuest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := newStandInTokens()

		// BOTH GUESTS, ONCE EACH.
		both := func(batch string, trial int) []bool {
			opened := make(chan bool, 2)
			for _, g := range []string{"a", "b"} {
				go func() { opened <- s.barrier(batch, trial, g, 2, time.Minute) }()
			}

			return []bool{<-opened, <-opened}
		}

		if got := both("batch1", 1); !got[0] || !got[1] {
			t.Fatalf("the barrier did not open when both guests arrived: %v", got)
		}

		// AN OPEN GATE ADMITS NO FURTHER ARRIVAL: a third guest, or the batch run again under
		// the same name, which would otherwise pass with one guest.
		if s.barrier("batch1", 1, "c", 2, time.Minute) {
			t.Fatal("a third guest passed a gate two had opened")
		}

		if s.barrier("batch1", 1, "a", 2, time.Minute) {
			t.Fatal("a guest passed alone through a gate its batch had already opened")
		}

		// A GUEST ASKING TWICE IS STILL ONE GUEST.
		twice := make(chan bool, 2)
		for range 2 {
			go func() { twice <- s.barrier("batch1", 2, "a", 2, time.Minute) }()
		}

		first, second := <-twice, <-twice
		if first || second {
			t.Fatal("one guest asking twice opened a barrier for two")
		}

		// A LATE GUEST FINDS ITS TRIAL EXPIRED, rather than passing alone.
		if s.barrier("batch1", 2, "b", 2, time.Minute) {
			t.Fatal("a guest arriving after its partner's gate expired passed it")
		}

		// A SECOND BATCH'S TRIAL 1 IS A GATE OF ITS OWN, not the first batch's already open.
		if s.barrier("batch2", 1, "a", 2, time.Minute) {
			t.Fatal("a new batch's trial passed on an earlier batch's open gate")
		}

		if got := both("batch3", 1); !got[0] || !got[1] {
			t.Fatalf("a fresh batch's barrier did not open for both: %v", got)
		}

		// A DUPLICATE BEFORE THE GATE OPENS IS REFUSED, and the gate still opens once for each
		// of its two guests.
		pair := make(chan bool, 2)

		go func() { pair <- s.barrier("batch5", 1, "a", 2, time.Minute) }()

		synctest.Wait()

		if s.barrier("batch5", 1, "a", 2, time.Minute) {
			t.Fatal("a guest's second arrival at a gate passed")
		}

		go func() { pair <- s.barrier("batch5", 1, "b", 2, time.Minute) }()

		if a, b := <-pair, <-pair; !a || !b {
			t.Fatalf("the gate did not open for its two guests after a duplicate: %v %v", a, b)
		}

		// A GUEST ASKING FOR ANOTHER NUMBER OF GUESTS IS REFUSED.
		go func() { _ = s.barrier("batch4", 1, "a", 2, time.Minute) }()

		synctest.Wait()

		if s.barrier("batch4", 1, "b", 3, time.Minute) {
			t.Fatal("a guest asking for three passed a gate made for two")
		}

		// THE FIRST GUEST'S WAIT ENDS, so nothing outlives the bubble.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
	})
}

// handlerTransport answers a client's requests from a handler in memory, so a test in a
// synctest bubble waits on no socket.
type handlerTransport struct{ h http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, r)

	return rec.Result(), nil
}

func seedCredentials(t *testing.T, dir string, tokens *standInTokens) string {
	t.Helper()

	creds := filepath.Join(dir, ".credentials.json")

	raw, err := json.Marshal(standInCredentials{RefreshToken: tokens.reset()})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(creds, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	return creds
}

func TestAgentHomeASecondRefresherAdoptsTheFirstsRefresh(t *testing.T) {
	t.Parallel()

	tokens := newStandInTokens()
	creds := seedCredentials(t, t.TempDir(), tokens)
	client := &http.Client{Transport: handlerTransport{tokens}}
	opts := lockOptions(time.Hour, time.Now)

	if r := refreshTrial(t.Context(), client, "http://tokens", creds, 1, opts, 0, "rename"); r.outcome != outcomeRefreshed ||
		r.compromised != "" || r.attempts != 1 {
		t.Fatalf("the first refresher: %+v", r)
	}

	if r := refreshTrial(t.Context(), client, "http://tokens", creds, 1, opts, 0, "rename"); r.outcome != outcomeAdopted {
		t.Fatalf("the second refresher of the same trial: %+v", r)
	}

	if r := refreshTrial(t.Context(), client, "http://tokens", creds, 2, opts, 0, "inplace"); r.outcome != outcomeRefreshed {
		t.Fatalf("the next trial: %+v", r)
	}

	if granted, logouts := tokens.counts(); granted != 2 || logouts != 0 {
		t.Fatalf("counts = %d granted, %d logouts; want 2 and 0", granted, logouts)
	}

	entries, err := os.ReadDir(filepath.Dir(creds))
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if e.Name() != ".credentials.json" {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// A HOLDER STALLED PAST STALE between reading the file and posting its token loses the lock
// to a second refresher, which refreshes; the stalled one then posts a token already used,
// which is the logout #1155 asks about.
func TestAgentHomeAStalledHolderIsLoggedOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		tokens := newStandInTokens()
		creds := seedCredentials(t, t.TempDir(), tokens)
		client := &http.Client{Transport: handlerTransport{tokens}}

		stale := 10 * time.Second
		waiting := dirLockOptions{Stale: stale, Update: stale / 2, Retries: 100, MinBackoff: time.Second,
			MaxBackoff: time.Second, Now: time.Now}

		stalled := make(chan trialResult, 1)

		go func() {
			stalled <- refreshTrial(t.Context(), client, "http://tokens", creds, 1, waiting, 3*stale, "rename")
		}()

		time.Sleep(time.Second)

		second := refreshTrial(t.Context(), client, "http://tokens", creds, 1, waiting, 0, "rename")
		if second.outcome != outcomeRefreshed || second.steals != 1 || second.compromised != "" {
			t.Fatalf("the second refresher: %+v; want refreshed after taking the stale lock, still its own", second)
		}

		if second.attempts < 2 || second.waited < stale {
			t.Errorf("the second refresher took its lock in %d attempts after %v; want a wait past stale (%v)",
				second.attempts, second.waited, stale)
		}

		// THE STALLED HOLDER IS TOLD ITS LOCK WAS TAKEN, though no renewal ran after its
		// stall: the release judges it.
		if got := <-stalled; got.outcome != outcomeLogout || got.compromised == "" {
			t.Fatalf("the stalled refresher: %+v; want a logout, its lock compromised", got)
		}

		if granted, logouts := tokens.counts(); granted != 1 || logouts != 1 {
			t.Fatalf("counts = %d granted, %d logouts; want 1 and 1", granted, logouts)
		}
	})
}

func TestAgentHomePercentiles(t *testing.T) {
	t.Parallel()

	var samples []time.Duration
	for i := 100; i >= 1; i-- {
		samples = append(samples, time.Duration(i)*time.Millisecond)
	}

	got := percentiles(samples)
	for key, want := range map[string]float64{"n": 100, "p50_ms": 50, "p95_ms": 95, "p99_ms": 99, "max_ms": 100} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}

	if got := percentiles(nil); got["n"] != 0 {
		t.Errorf("no samples: %v", got)
	}
}

// THE TYPED SCRIPT IS EXECUTED, as a terminal's shell would run it, and its marker read back.
func TestAgentHomeATypedScriptIsFoundAgainByItsMarker(t *testing.T) {
	t.Parallel()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}

	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no timeout(1) here, and a script is run only bounded")
	}

	// A LITERAL LONGER THAN SEVERAL UPLOAD CHUNKS, so the chunked upload is what is tested.
	script := "set -e\necho 'it'\"'\"'s here'\nprintf '%s\\n' '" + strings.Repeat("x", 3000) + "' | wc -c\nexit 3\n"

	cmd := exec.CommandContext(t.Context(), bash, "--norc", "--noprofile")
	// A TAG OF THIS RUN'S OWN, since the script's files are named by it in /tmp.
	tag := freshLease(t)[:16]

	cmd.Stdin = strings.NewReader(scriptCommand(script, tag, 30))

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run the typed lines: %v: %s", err, out)
	}

	body, status, ok := parseMarker(string(out), tag)
	if !ok {
		t.Fatalf("no marker in %q", out)
	}

	if status != 3 {
		t.Errorf("status = %d, want 3", status)
	}

	if !strings.Contains(body, "it's here") || !strings.Contains(body, "3001") {
		t.Errorf("the script's output was not carried: %q", body)
	}

	if _, _, ok := parseMarker(string(out), "fedcba9876543210"); ok {
		t.Error("another script's tag found this one's marker")
	}

	if _, _, ok := parseMarker("x\r\n@@0123456789abcdef:0@@\r\n", "0123456789abcdef"); !ok {
		t.Error("a terminal's CRLF hid the marker")
	}
}

func TestAgentHomeProbeLinesAreTheProbesAlone(t *testing.T) {
	t.Parallel()

	output := "noise\n{\"agenthome\":{\"mode\":\"append\",\"guest\":\"a\",\"outcome\":\"ok\"}}\r\n{\"other\":1}\n"

	got := probeLines(output)
	if len(got) != 1 || got[0].Mode != "append" || got[0].Guest != "a" {
		t.Fatalf("probeLines = %+v", got)
	}
}

// THE SHAPING TOUCHES ONLY THE CLUSTER'S TRAFFIC, in each direction: from it on the tap's
// egress (toward the guest), to it on the ifb the guest's packets are redirected to.
func TestAgentHomeShapingIsTheClustersTrafficOnly(t *testing.T) {
	t.Parallel()

	cmds := shapeCommands("tap7", "l9ab-ifb-a", "10.252.0.1/32", 80, 1, false)

	var tapMatch, ifbMatch, netems []string

	for _, c := range cmds {
		line := strings.Join(c, " ")

		switch {
		case strings.Contains(line, "dev tap7 parent 1:0"):
			tapMatch = c
		case strings.Contains(line, "dev l9ab-ifb-a parent 1:0"):
			ifbMatch = c
		case slices.Contains(c, "netem"):
			netems = append(netems, line)
		}
	}

	if !strings.Contains(strings.Join(tapMatch, " "), "match ip src 10.252.0.1/32 flowid 1:3") {
		t.Errorf("the tap's filter: %v", tapMatch)
	}

	if !strings.Contains(strings.Join(ifbMatch, " "), "match ip dst 10.252.0.1/32 flowid 1:3") {
		t.Errorf("the ifb's filter: %v", ifbMatch)
	}

	if len(netems) != 2 {
		t.Fatalf("netem on %d legs, want 2: %v", len(netems), netems)
	}

	for _, n := range netems {
		if !strings.Contains(n, "delay 40ms loss 1%") {
			t.Errorf("a leg is not half the round trip with the loss: %s", n)
		}
	}

	// THE IFB IS MADE FIRST, which is what lets a failed shaping know whether it made it.
	if got := strings.Join(cmds[0], " "); got != "ip link add l9ab-ifb-a type ifb" {
		t.Errorf("the first command is %q, not the ifb's add", got)
	}

	// ONLY THE CLUSTER'S TRAFFIC IS DELAYED: netem sits under band 3, which only the filter
	// sends to, and every priority's default is band 2.
	maps := map[string]int{}

	for _, c := range cmds {
		line := strings.Join(c, " ")

		if slices.Contains(c, "netem") && !strings.Contains(line, "parent 1:3 ") {
			t.Errorf("netem is not under band 3: %s", line)
		}

		if i := slices.Index(c, "priomap"); i >= 0 {
			maps[c[slices.Index(c, "dev")+1]]++

			if len(c[i+1:]) != 16 {
				t.Errorf("a priority map of %d entries, not 16: %s", len(c[i+1:]), line)
			}

			for _, band := range c[i+1:] {
				if band != "1" {
					t.Errorf("a priority defaults to band %s, not the unshaped band: %s", band, line)
				}
			}
		}
	}

	if maps["tap7"] != 1 || maps["l9ab-ifb-a"] != 1 || len(maps) != 2 {
		t.Errorf("priority maps by device %v, not one on each leg", maps)
	}

	// THE GUEST'S OWN PACKETS REACH THE IFB, or its leg shapes nothing.
	redirected := false

	for _, c := range cmds {
		if strings.Contains(strings.Join(c, " "), "dev tap7 parent ffff: protocol ip prio 1 u32 match u32 0 0 "+
			"action mirred egress redirect dev l9ab-ifb-a") {
			redirected = true
		}
	}

	if !redirected {
		t.Error("the tap's ingress is not redirected to the ifb")
	}

	cutLegs := 0

	for _, c := range shapeCommands("tap7", "l9ab-ifb-a", "10.252.0.1/32", 80, 1, true) {
		if !slices.Contains(c, "netem") {
			continue
		}

		cutLegs++

		if !strings.HasSuffix(strings.Join(c, " "), "limit 100000 loss 100%") {
			t.Errorf("a cut leg is not a total loss: %v", c)
		}
	}

	if cutLegs != 2 {
		t.Errorf("a cut has %d legs, want both directions", cutLegs)
	}
}

// WHAT IS TYPED IS SPLIT WITHIN A RELAY FRAME, at line ends, and nothing is lost or reordered.
func TestAgentHomeTypedLinesFitRelayFrames(t *testing.T) {
	t.Parallel()

	typed := scriptCommand(strings.Repeat("echo "+strings.Repeat("y", 200)+"\n", 1000), "0123456789abcdef", 30)
	if len(typed) <= 64<<10 {
		t.Fatalf("the fixture is %d bytes, not past one frame", len(typed))
	}

	chunks := frameChunks(typed, 32<<10)
	if len(chunks) < 2 {
		t.Fatalf("%d bytes typed as %d chunk(s)", len(typed), len(chunks))
	}

	for i, c := range chunks {
		if len(c) > 32<<10 {
			t.Errorf("chunk %d is %d bytes", i, len(c))
		}

		if i < len(chunks)-1 && !strings.HasSuffix(c, "\n") {
			t.Errorf("chunk %d does not end at a line's end", i)
		}
	}

	if strings.Join(chunks, "") != typed {
		t.Error("the chunks are not what was typed")
	}
}

// AN UPLOAD THAT LOST A LINE IS NOT RUN, though what is left still decodes.
func TestAgentHomeATruncatedUploadIsNotRun(t *testing.T) {
	t.Parallel()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}

	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no timeout(1) here, and a script is run only bounded")
	}

	tag := freshLease(t)[:16]
	// THE WITNESS IS LAST, in a chunk that survives the loss of the first.
	typed := scriptCommand(strings.Repeat("# padding\n", 200)+"echo ran\n", tag, 30)

	var kept []string

	dropped := false

	for _, line := range strings.SplitAfter(typed, "\n") {
		if !dropped && strings.HasPrefix(line, "printf %s '") && strings.Contains(typed[strings.Index(typed, line)+len(line):],
			"printf %s '") {
			dropped = true

			continue
		}

		kept = append(kept, line)
	}

	if !dropped {
		t.Fatal("the fixture has a single upload line to lose")
	}

	cmd := exec.CommandContext(t.Context(), bash, "--norc", "--noprofile")
	cmd.Stdin = strings.NewReader(strings.Join(kept, ""))

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run the typed lines: %v: %s", err, out)
	}

	body, status, ok := parseMarker(string(out), tag)
	if !ok || status != 65 || strings.Contains(body, "ran") {
		t.Errorf("a truncated upload: status %d, ran %v, marker %v; want 65 and not run", status,
			strings.Contains(body, "ran"), ok)
	}
}

// A FILE ALREADY REFRESHED FOR A LATER TRIAL IS THE OTHER GUEST AHEAD, never an adoption.
func TestAgentHomeARefreshAheadIsNotAnAdoption(t *testing.T) {
	t.Parallel()

	tokens := newStandInTokens()
	creds := seedCredentials(t, t.TempDir(), tokens)
	client := &http.Client{Transport: handlerTransport{tokens}}
	opts := lockOptions(time.Hour, time.Now)

	if r := refreshTrial(t.Context(), client, "http://tokens", creds, 5, opts, 0, "rename"); r.outcome != outcomeRefreshed {
		t.Fatalf("trial 5: %+v", r)
	}

	if r := refreshTrial(t.Context(), client, "http://tokens", creds, 4, opts, 0, "rename"); r.outcome != outcomeAhead {
		t.Fatalf("trial 4 after trial 5's refresh: %+v, want the other guest ahead", r)
	}
}

// A NEW LOCK IS STAMPED AS proper-lockfile's PRECISION PROBE STAMPS IT: the next whole second
// plus 5 ms, and a time already on a second stays on it.
func TestAgentHomeANewLockIsStampedAsProperLockfileDoes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		now, want time.Time
	}{
		{time.Date(2026, 12, 2, 7, 8, 1, 984_000_000, time.UTC), time.Date(2026, 12, 2, 7, 8, 2, 5_000_000, time.UTC)},
		{time.Date(2026, 12, 2, 7, 8, 2, 0, time.UTC), time.Date(2026, 12, 2, 7, 8, 2, 5_000_000, time.UTC)},
	} {
		path := filepath.Join(t.TempDir(), "x.lock")

		l, err := acquireDirLock(path, lockOptions(time.Hour, func() time.Time { return tc.now }))
		if err != nil {
			t.Fatal(err)
		}

		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if !st.ModTime().Equal(tc.want) {
			t.Errorf("at %v the lock was stamped %v, want %v", tc.now, st.ModTime().UTC(), tc.want)
		}

		if err := l.release(); err != nil {
			t.Fatal(err)
		}
	}
}

// A SCRIPT PAST ITS LIMIT IS KILLED, so the shell is free again and the marker still says how
// the script ended. Where there is no `timeout` (macOS) the script runs unbounded, and this
// skips.
func TestAgentHomeAScriptPastItsLimitIsKilled(t *testing.T) {
	t.Parallel()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}

	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no timeout(1) here; the guests have it")
	}

	tag := freshLease(t)[:16]
	cmd := exec.CommandContext(t.Context(), bash, "--norc", "--noprofile")
	cmd.Stdin = strings.NewReader(scriptCommand("echo before; sleep 60; echo after\n", tag, 1))

	began := time.Now()

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run the typed lines: %v: %s", err, out)
	}

	body, status, ok := parseMarker(string(out), tag)
	if !ok {
		t.Fatalf("no marker in %q", out)
	}

	if status != 137 || strings.Contains(body, "after") {
		t.Errorf("status %d, output %q; want the script killed (137) before it finished", status, body)
	}

	if elapsed := time.Since(began); elapsed > 30*time.Second {
		t.Errorf("the script ran %v past a 1 s limit", elapsed)
	}
}

// A HOLDER WHOSE LOCK WAS TAKEN DOES NOT REMOVE THE TAKER'S when it lets go, and is told it
// lost it.
func TestAgentHomeACompromisedHolderLeavesTheNewHoldersLock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x.lock")
		stale := 10 * time.Second

		holder, err := acquireDirLock(path, lockOptions(stale, time.Now))
		if err != nil {
			t.Fatal(err)
		}

		holder.pause(true)
		time.Sleep(2 * stale)

		taker, err := acquireDirLock(path, lockOptions(stale, time.Now))
		if err != nil {
			t.Fatalf("the stale lock was not taken: %v", err)
		}

		if err := holder.release(); err != nil {
			t.Fatalf("the old holder's release: %v", err)
		}

		if holder.Compromised() == "" {
			t.Error("the old holder was not told its lock was taken")
		}

		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the old holder's release removed the taker's lock: %v", err)
		}

		if err := taker.release(); err != nil || taker.Compromised() != "" {
			t.Fatalf("the taker's release: %v, compromised %q", err, taker.Compromised())
		}

		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the taker's release left its lock: %v", err)
		}
	})
}

func TestAgentHomeRedactsWhatAGuestShowedOfACredential(t *testing.T) {
	t.Parallel()

	// WHAT NO FIELD NAMES FIRST, since a credential's field takes the rest of the text with it.
	in := `ceph rw,name=billet-home-x,secret=AQBxyz==,ms_mode=secure` + "\n" +
		`Authorization: Bearer tok-in-a-header` + "\n" +
		`a bare eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig in a log line` + "\n" +
		"[client.billet-home-x]\n\tkey = AQBkeyringvalueAAAAAAAAAAAAAAAAAAAAAAAAAA==\n" +
		// A KEY ALONE, as `ceph auth print-key` prints one: 28 bytes, 40 characters.
		"AQBCYXJlS2V5T2ZUd2VudHlFaWdodEJ5dGVzIQ==" + "\n" +
		`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-abcdefghijklmnop","refreshToken":"rt-with-\"quote\"-def",` +
		`"expiresAt":1}}` + "\n"

	// EACH FIELD ALONE TOO, since in one text the first takes the others with it and so would
	// hide a failure of theirs.
	for _, alone := range []string{
		`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-abcdefghijklmnop","refreshToken":"rt-with-\"quote\"-def"}}`,
		`{"OPENAI_API_KEY":"sk-proj-abcdefghijklmnopqrst","fsid":"f","key":"AQBkey=="}`,
		"\x1b[1;34m\"session_token\"\x1b[0m\x1b[1;39m: \x1b[0;32m\"colour-tok\"\x1b[0m",
		`{"aws":{"secret_access_key":"wJalrXUt"}}`,
		`{"db.password":"printedvalue52","refreshes":3}`,
		`{"tokens":{"id_token":"eyJhbGc.eyJzdWI.c2ln","access_token":"opaque-at","refresh_token":"rt_1"}}`,
		`{"access-token":["printedvalue51"]}`,
		`{"db.credential":{"v":"printedvalue53}leak53"}}`,
		`{"x-api-key":["leak54]x","printedvalue55"]}`,
	} {
		doc, err := json.Marshal(map[string]any{"output": alone})
		if err != nil {
			t.Fatal(err)
		}

		for _, form := range []string{redactText(alone), string(redactSecrets(doc))} {
			for _, secret := range []string{
				"opaque-at", "rt_1", "eyJ", "printedvalue5", "leak5", "sk-ant", "quote", "def", "sk-proj", "AQBkey",
				"colour-tok", "wJalrXUt",
			} {
				if strings.Contains(form, secret) {
					t.Errorf("%q survived in %s", secret, form)
				}
			}
		}
	}

	// AS THE HARNESS KEEPS IT: the guest's output inside a recorded JSON document.
	recorded, err := json.Marshal(map[string]any{"a": map[string]any{"output": in, "exit": 3}, "request": "001.json"})
	if err != nil {
		t.Fatal(err)
	}

	for _, form := range [][]byte{[]byte(in), recorded} {
		got := string(redactSecrets(form))

		for _, secret := range []string{
			"AQBxyz", "sk-ant", "quote", "def", "eyJ", "opaque-at", "rt_1", "AQBkey", "sk-proj", "tok-in-a-header",
			"colour-tok", "AQBkeyring", "wJalrXUt", "AQBCYXJl", "printedvalue5", "leak5",
		} {
			if strings.Contains(got, secret) {
				t.Errorf("%q survived in %s", secret, got)
			}
		}

		for _, kept := range []string{"ms_mode=secure", "in a log line", "[client.billet-home-x]"} {
			if !strings.Contains(got, kept) {
				t.Errorf("%q, which is no credential, was lost: %s", kept, got)
			}
		}
	}

	// THE RECORD STILL PARSES, its other fields as they were.
	var back struct {
		A struct {
			Exit int `json:"exit"`
		} `json:"a"`
		Request string `json:"request"`
	}

	if err := json.Unmarshal(redactSecrets(recorded), &back); err != nil || back.Request != "001.json" || back.A.Exit != 3 {
		t.Errorf("the redacted record does not parse as it was: %v %+v", err, back)
	}

	// A CREDENTIAL HELD AS A FIELD OF THE RECORD ITSELF, not printed text: its value alone
	// looks like nothing a pattern knows, so its name decides.
	structured := string(redactSecrets([]byte(`{"refresh_token":"plainvalue42","access-token":["plainvalue43"],` +
		`"password":"plainvalue44","db.credential":{"v":"plainvalue45"},` +
		`"stand_in":"http://10.252.0.1:8080","refreshes":3,"tokens_spent":2,"has_token":true,"api_key":null}`)))
	if strings.Contains(structured, "plainvalue4") || !strings.Contains(structured, "10.252.0.1:8080") ||
		!strings.Contains(structured, `"refreshes":3`) || !strings.Contains(structured, `"tokens_spent":2`) ||
		!strings.Contains(structured, `"has_token":true`) || !strings.Contains(structured, `"api_key":null`) {
		t.Errorf("a structured record redacted as %s", structured)
	}
}

func TestAgentHomeStandInsAnswerOnlyTheGuests(t *testing.T) {
	t.Parallel()

	host := netip.MustParseAddr("10.252.0.1")
	// THE HOST AND AN ADDRESS OUTSIDE THE PREFIX ARE ADMITTED TOO, so each is refused by its
	// own rule and not only for missing from the list.
	admitted := []netip.Addr{
		netip.MustParseAddr("10.252.0.54"), netip.MustParseAddr("10.252.0.56"),
		host, netip.MustParseAddr("192.168.1.126"),
	}
	h := onlyGuests(host, netip.MustParsePrefix("10.252.0.0/24"), admitted,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	for _, tc := range []struct {
		from string
		want int
	}{
		{"10.252.0.54:40000", http.StatusTeapot},
		{"10.252.0.56:40000", http.StatusTeapot},
		{"10.252.0.55:40000", http.StatusForbidden},
		{"10.252.0.1:40000", http.StatusForbidden},
		{"[::ffff:10.252.0.1]:40000", http.StatusForbidden},
		{"192.168.1.126:40000", http.StatusForbidden},
		{"[::ffff:10.252.0.54]:40000", http.StatusTeapot},
		{"not an address", http.StatusForbidden},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/latest/meta-data/billet/home", http.NoBody)
		r.RemoteAddr = tc.from

		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		if w.Code != tc.want {
			t.Errorf("from %s: %d, want %d", tc.from, w.Code, tc.want)
		}
	}
}

// AN ARRIVAL PAST ITS GATE'S DEADLINE IS REFUSED, though no waiter's timer has yet marked it.
func TestAgentHomeAGatePastItsDeadlineAdmitsNoOne(t *testing.T) {
	t.Parallel()

	s := newStandInTokens()
	s.gates[gateKey{"b", 1}] = &gate{
		want: 2, names: map[string]bool{"a": true}, open: make(chan struct{}), deadline: time.Now().Add(-time.Second),
	}

	if s.barrier("b", 1, "b", 2, time.Minute) {
		t.Fatal("a guest arriving past its gate's deadline passed it")
	}
}
