package integration_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

		_ = thief.release()
		_ = holder.release()
	})
}

func TestAgentHomeTokensRotateAndCountAReuseAsALogout(t *testing.T) {
	t.Parallel()

	s := newStandInTokens()
	first := s.reset()

	second, ok := s.refresh(first)
	if !ok || second == first {
		t.Fatalf("a refresh of the current token: %q, %v", second, ok)
	}

	if _, ok := s.refresh(first); ok {
		t.Fatal("a refresh token was good twice")
	}

	if _, ok := s.refresh(second); !ok {
		t.Fatal("the rotated token was refused")
	}

	if granted, logouts := s.counts(); granted != 2 || logouts != 1 {
		t.Fatalf("counts = %d granted, %d logouts; want 2 and 1", granted, logouts)
	}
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

	if got, detail, _, _ := refreshTrial(client, "http://tokens", creds, 1, opts, 0, "rename"); got != outcomeRefreshed {
		t.Fatalf("the first refresher: %s (%s)", got, detail)
	}

	if got, detail, _, _ := refreshTrial(client, "http://tokens", creds, 1, opts, 0, "rename"); got != outcomeAdopted {
		t.Fatalf("the second refresher of the same trial: %s (%s)", got, detail)
	}

	if got, detail, _, _ := refreshTrial(client, "http://tokens", creds, 2, opts, 0, "inplace"); got != outcomeRefreshed {
		t.Fatalf("the next trial: %s (%s)", got, detail)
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

		stalled := make(chan string, 1)

		go func() {
			got, _, _, _ := refreshTrial(client, "http://tokens", creds, 1, waiting, 3*stale, "rename")
			stalled <- got
		}()

		time.Sleep(time.Second)

		second, detail, steals, _ := refreshTrial(client, "http://tokens", creds, 1, waiting, 0, "rename")
		if second != outcomeRefreshed || steals != 1 {
			t.Fatalf("the second refresher: %s with %d steals (%s); want refreshed after taking the stale lock",
				second, steals, detail)
		}

		if got := <-stalled; got != outcomeLogout {
			t.Fatalf("the stalled refresher: %s, want logout", got)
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

	script := "set -e\necho 'it'\"'\"'s here'\nprintf '%s\\n' \"$(printf x%.0s {1..3000})\" | wc -c\nexit 3\n"

	cmd := exec.CommandContext(t.Context(), bash, "--norc", "--noprofile")
	cmd.Stdin = strings.NewReader(scriptCommand(script, "0123456789abcdef", 30))

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run the typed lines: %v: %s", err, out)
	}

	body, status, ok := parseMarker(string(out), "0123456789abcdef")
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

	for _, c := range shapeCommands("tap7", "l9ab-ifb-a", "10.252.0.1/32", 80, 1, true) {
		if slices.Contains(c, "netem") && !strings.HasSuffix(strings.Join(c, " "), "netem loss 100%") {
			t.Errorf("a cut leg is not a total loss: %v", c)
		}
	}
}
