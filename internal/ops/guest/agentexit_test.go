package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/guestagentstate"
)

// HOW AN AGENT ENDED IS TOLD FROM ITS END ALONE (#1391): status 0 is its own choice (Claude
// Code 2.1.331 exits 0 on /exit, a double Ctrl-C or Ctrl-D and an interrupt), a stop signal or
// the status its handler of one exits with (143 on a terminate, 129 on a hang-up, measured
// 2026-12-04) is a stop, and so is a command told to stop; anything else crashed.
func TestHowAnAgentEndedIsToldFromItsEnd(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		exit agentExit
		how  string
	}{
		"/exit":                    {agentExit{}, guestagentstate.ExitDeliberate},
		"a failure":                {agentExit{Code: 1}, guestagentstate.ExitCrashed},
		"a terminate it caught":    {agentExit{Code: 143}, guestagentstate.ExitStopped},
		"a hang-up it caught":      {agentExit{Code: 129}, guestagentstate.ExitStopped},
		"an interrupt it caught":   {agentExit{Code: 130}, guestagentstate.ExitStopped},
		"a kill's status":          {agentExit{Code: 137}, guestagentstate.ExitCrashed},
		"killed by a terminate":    {agentExit{Signal: int(syscall.SIGTERM)}, guestagentstate.ExitStopped},
		"killed by a hang-up":      {agentExit{Signal: int(syscall.SIGHUP)}, guestagentstate.ExitStopped},
		"a segmentation fault":     {agentExit{Signal: int(syscall.SIGSEGV)}, guestagentstate.ExitCrashed},
		"killed":                   {agentExit{Signal: int(syscall.SIGKILL)}, guestagentstate.ExitCrashed},
		"its command told to stop": {agentExit{Code: 1, Stopped: true}, guestagentstate.ExitStopped},
	} {
		if got := c.exit.how(); got != c.how {
			t.Errorf("%s: %+v ended %q, want %q", name, c.exit, got, c.how)
		}
	}
}

// AN EXIT RECORD IS READ STRICTLY, as the account's word in the account's directory: only a
// regular file reached without a link, within its bound, one record of exactly its members,
// of its own attempt.
func TestAnExitRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	attempt := strings.Repeat("ab", 16)
	dir := t.TempDir()

	want := agentExit{Attempt: attempt, Code: 2, At: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	if err := writeAgentExit(dir, want); err != nil {
		t.Fatal(err)
	}

	if got, err := readAgentExit(dir, attempt); err != nil || got != want {
		t.Fatalf("the record read back is %+v (%v), want %+v", got, err, want)
	}

	if _, err := readAgentExit(dir, strings.Repeat("cd", 16)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("another attempt's record answered %v, want none", err)
	}

	for name, body := range map[string]string{
		"another attempt's":   `{"attempt":"` + strings.Repeat("cd", 16) + `","code":2,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z"}`,
		"a member missing":    `{"attempt":"` + attempt + `","code":2,"signal":0,"at":"2026-12-04T09:00:00Z"}`,
		"a member twice":      `{"attempt":"` + attempt + `","code":0,"code":2,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z"}`,
		"a member it lacks":   `{"attempt":"` + attempt + `","code":2,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z","x":1}`,
		"a null":              `{"attempt":"` + attempt + `","code":null,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z"}`,
		"a code and a signal": `{"attempt":"` + attempt + `","code":2,"signal":9,"stopped":false,"at":"2026-12-04T09:00:00Z"}`,
		"two records":         `{"attempt":"` + attempt + `","code":2,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z"}{}`,
		"past its bound":      `{"attempt":"` + attempt + `","code":2,"signal":0,"stopped":false,"at":"2026-12-04T09:00:00Z"}` + strings.Repeat(" ", maxExitRecord),
	} {
		if err := os.WriteFile(filepath.Join(dir, exitName(attempt)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if got, err := readAgentExit(dir, attempt); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: read as %+v (%v), want refused", name, got, err)
		}
	}

	// A LINK IN ITS PLACE, the account's to make, is followed by nothing.
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := writeAgentExit(filepath.Dir(target), agentExit{Attempt: attempt}); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, exitName(attempt))
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(filepath.Dir(target), exitName(attempt)), link); err != nil {
		t.Fatal(err)
	}

	if got, err := readAgentExit(dir, attempt); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a link was read as %+v (%v), want refused", got, err)
	}
}

// childEnd is how a child runAgentChild ran ended, as it answered.
type childEnd struct {
	exit agentExit
	err  error
}

// runningChild runs a child that says its pid and sleeps, under stop and grace, and answers
// its pid once it runs and the end runAgentChild answers.
func runningChild(t *testing.T, stop <-chan os.Signal, grace time.Duration) (int, <-chan childEnd) {
	t.Helper()

	pidfile := filepath.Join(t.TempDir(), "pid")
	done := make(chan childEnd, 1)

	go func() {
		// THE CHILD IGNORES NOTHING: a terminate passed on ends it at once. It says its pid only a
		// second after it starts, so a stop sent once it has is past the moment its command passes
		// on at once a stop that came as it started.
		e, err := runAgentChild(t.Context(), []string{"/bin/sh", "-c", `sleep 1; echo $$ >"$0"; exec sleep 30`, pidfile},
			nil, nil, nil, nil, stop, grace, time.Hour)
		done <- childEnd{e, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidfile); err == nil && strings.HasSuffix(string(raw), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}

			return pid, done
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("the child never said its pid")

	return 0, nil
}

// A STOP THE AGENT WAS SENT TOO IS NEVER SENT IT AGAIN WITHIN ITS GRACE: a settle's terminate
// reaches the agent and its command alike, and a second would cut short the last state the
// agent writes as it ends (#1316); past its grace, a stop sent to its command alone is passed
// on.
func TestAStopIsPassedOnOnlyAfterItsGrace(t *testing.T) {
	t.Parallel()

	t.Run("within its grace", func(t *testing.T) {
		t.Parallel()

		stop := make(chan os.Signal, 1)
		pid, done := runningChild(t, stop, time.Hour)
		stop <- syscall.SIGTERM

		// STILL RUNNING WELL AFTER THE STOP REACHED ITS COMMAND: nothing was passed on.
		time.Sleep(300 * time.Millisecond)

		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("the child was ended within its grace: %v", err)
		}

		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}

		if got := <-done; got.err != nil || got.exit != (agentExit{Signal: int(syscall.SIGKILL), Stopped: true}) {
			t.Errorf("the child ended %+v (%v), want killed, its command told to stop", got.exit, got.err)
		}
	})

	t.Run("past its grace", func(t *testing.T) {
		t.Parallel()

		stop := make(chan os.Signal, 1)
		_, done := runningChild(t, stop, 0)
		stop <- syscall.SIGTERM

		if got := <-done; got.err != nil || got.exit != (agentExit{Signal: int(syscall.SIGTERM), Stopped: true}) {
			t.Errorf("the child ended %+v (%v), want ended by the stop passed on", got.exit, got.err)
		}
	})
}

// A STOP AFTER ONE ALREADY PASSED ON HAS A GRACE OF ITS OWN, and is passed on too: an agent that
// survived the first is not left running past the second.
func TestEachStopIsPassedOn(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ready, took := filepath.Join(dir, "ready"), filepath.Join(dir, "took")
	stop := make(chan os.Signal, 2)
	done := make(chan childEnd, 1)

	go func() {
		// ENDS AT ITS SECOND TERMINATE, having said it took the first; never past a minute.
		e, err := runAgentChild(t.Context(), []string{"/bin/sh", "-c",
			`n=0; trap 'n=$((n+1)); : >"$1"; [ "$n" -ge 2 ] && exit 7' TERM; echo $$ >"$0"; i=0; ` +
				`while [ "$i" -lt 1200 ]; do sleep 0.05; i=$((i+1)); done`, ready, took},
			nil, nil, nil, nil, stop, 0, time.Hour)
		done <- childEnd{e, err}
	}()

	waitFor := func(path string) {
		t.Helper()

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(path); err == nil && (path != ready || strings.HasSuffix(string(raw), "\n")) {
				return
			}

			time.Sleep(10 * time.Millisecond)
		}

		t.Fatalf("the child never wrote %s", filepath.Base(path))
	}

	waitFor(ready)

	raw, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}

	// NEVER LEFT RUNNING, and never a pid signalled after its child was reaped, which another
	// process could have taken.
	var reaped bool

	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
		t.Cleanup(func() {
			if reaped {
				return
			}

			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("the child could not be ended: %v", err)
			}
		})
	}

	stop <- syscall.SIGTERM
	waitFor(took)
	stop <- syscall.SIGTERM

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	select {
	case got := <-done:
		reaped = true

		if got.err != nil || got.exit != (agentExit{Code: 7, Stopped: true}) {
			t.Errorf("the child ended %+v (%v), want its end at the second stop", got.exit, got.err)
		}
	case <-timer.C:
		t.Fatal("a second stop was never passed on")
	}
}

// A TERMINATE THE COMMAND LINE TOOK BEFORE THE EXEC TOOK ITS OWN, which ended its context, is
// passed on to the agent at once: the agent may never have been sent it.
func TestACancelledCommandLineStopsItsAgentAtOnce(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	pidfile := filepath.Join(t.TempDir(), "pid")
	done := make(chan childEnd, 1)

	go func() {
		e, err := runAgentChild(ctx, []string{"/bin/sh", "-c", `echo $$ >"$0"; exec sleep 30`, pidfile}, nil, nil, nil,
			nil, make(chan os.Signal, 1), time.Hour, time.Hour)
		done <- childEnd{e, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidfile); err == nil && strings.HasSuffix(string(raw), "\n") {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	cancel()

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	select {
	case got := <-done:
		if got.err != nil || got.exit != (agentExit{Signal: int(syscall.SIGTERM), Stopped: true}) {
			t.Errorf("the child ended %+v (%v), want ended by a terminate passed on at once", got.exit, got.err)
		}
	case <-timer.C:
		t.Fatal("a cancelled command line's agent was left running past its stop")
	}
}

// A START WAITS A MOMENT FOR THE END OF AN ATTEMPT WHOSE SESSION IT SAW GO: a pane closed under the
// agent ends the session before its command records how the agent ended, and a fallback is never
// chosen on an end not yet recorded; past the wait, there is none.
func TestAStartWaitsForAnEndBeingRecorded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	attempt := strings.Repeat("ab", 16)

	go func() {
		time.Sleep(300 * time.Millisecond)

		if err := writeAgentExit(dir, agentExit{Attempt: attempt, Code: 143, Stopped: true}); err != nil {
			t.Error(err)
		}
	}()

	if e, err := awaitAgentExit(t.Context(), dir, attempt, 10*time.Second); err != nil || !e.Stopped {
		t.Errorf("the end recorded a moment later read as %+v (%v), want its stop", e, err)
	}

	from := time.Now()
	if _, err := awaitAgentExit(t.Context(), dir, strings.Repeat("cd", 16), 500*time.Millisecond); !errors.Is(err,
		os.ErrNotExist) || time.Since(from) < 500*time.Millisecond {
		t.Errorf("an end never recorded answered %v after %v, want none once the wait passed", err, time.Since(from))
	}

	// A WAIT ITS START'S BOUND ENDED IS COULD-NOT-TELL, never an end that is not there.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := awaitAgentExit(ctx, dir, strings.Repeat("cd", 16), time.Hour); err == nil || errors.Is(err,
		os.ErrNotExist) {
		t.Errorf("a cancelled wait answered %v, want could-not-tell", err)
	}

	// PAST THE EXEC'S OWN GRACE, so a stop it holds is recorded before the start gives up on it.
	if agentEndWait <= stopGrace {
		t.Errorf("the start waits %v for an end, within the exec's grace of %v", agentEndWait, stopGrace)
	}
}

// A STOP THAT CAME BEFORE THE AGENT RAN STARTS NO AGENT: a settle's terminate to the whole
// unit never reached it, and would leave it running past the settle.
func TestAStopBeforeTheAgentRunsStartsNone(t *testing.T) {
	t.Parallel()

	ran := filepath.Join(t.TempDir(), "ran")
	stop := make(chan os.Signal, 1)
	stop <- syscall.SIGTERM

	got, err := runAgentChild(t.Context(), []string{"/bin/sh", "-c", `: >"$0"`, ran}, nil, nil, nil, nil, stop, 0, time.Hour)
	if err != nil || got != (agentExit{Stopped: true}) {
		t.Errorf("a stopped command answered %+v (%v), want stopped", got, err)
	}

	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent ran after its stop: %v", err)
	}

	// AND A COMMAND LINE ALREADY ENDED BY ONE, before the exec took its signals, records a stop
	// and runs nothing.
	dir := t.TempDir()
	env, _, _ := testEnv()
	env.Getenv = func(k string) string {
		if k == envAgentAttempt {
			return strings.Repeat("ab", 16)
		}

		return ""
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = agentExec(ctx, env, []string{"--state", dir, "--", "/usr/local/bin/claude"},
		func(context.Context, []string, []string, <-chan os.Signal) (agentExit, error) {
			t.Error("the agent was run after the command line ended")

			return agentExit{}, nil
		}, rootOnly)
	if err != nil {
		t.Errorf("a stopped exec answered %v", err)
	}

	if e, err := readAgentExit(dir, strings.Repeat("ab", 16)); err != nil || e.how() != guestagentstate.ExitStopped {
		t.Errorf("the stopped exec recorded %+v (%v), want a stop", e, err)
	}
}

// THE EXEC TAKES ITS STOP SIGNALS FOR ITSELF, AS THE COMMAND LINE RUNS IT: a terminate reaches
// its agent's run as a stop, and three of them never set off the command line's escalation,
// which would write a role's drain into the agent's pane and exit with no record. Run in a
// process of its own, since it is sent signals.
func TestTheExecTakesItsStopSignals(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	attempt := strings.Repeat("cd", 16)

	// ITS AGENT IGNORES A TERMINATE: one the exec took as its agent started is passed on at once,
	// and the test cannot tell when the exec is past that moment, so either way the agent ends by
	// itself.
	args, err := json.Marshal([]string{"guest", "agent", "exec", "--state", dir, "--", "/bin/sh", "-c",
		`trap '' TERM; : >"$0"; sleep 2`, ready})
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMonitorChild$")
	cmd.Env = append(os.Environ(), childEnv+"="+string(args), envAgentAttempt+"="+attempt)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// ONCE ITS AGENT RUNS, which the exec starts only after it took its signals.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	for range 3 {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// ITS AGENT ENDED BY ITSELF WITHIN THE GRACE: the exec waited for it, and exits with its status.
	if err := cmd.Wait(); err != nil {
		t.Errorf("the exec ended %v, want its agent's own status 0; it said:\n%s", err, stderr.String())
	}

	if strings.Contains(stderr.String(), "signal;") {
		t.Errorf("the command line's escalation spoke in the agent's pane:\n%s", stderr.String())
	}

	if e, err := readAgentExit(dir, attempt); err != nil || e.how() != guestagentstate.ExitStopped {
		t.Errorf("the exec recorded %+v (%v), want a stop", e, err)
	}
}

// THE EXEC RUNS ITS AGENT AS A CHILD AND TELLS HOW IT ENDED: its status and the signal that
// ended it.
func TestTheExecToldHowItsChildEnded(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		argv []string
		want agentExit
	}{
		"its status": {argv: []string{"/bin/sh", "-c", "exit 3"}, want: agentExit{Code: 3}},
		"a signal":   {argv: []string{"/bin/sh", "-c", "kill -SEGV $$"}, want: agentExit{Signal: int(syscall.SIGSEGV)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := runAgentChild(t.Context(), c.argv, nil, nil, nil, nil, make(chan os.Signal, 1), 0, time.Hour)
			if err != nil || got != c.want {
				t.Errorf("the child ended %+v (%v), want %+v", got, err, c.want)
			}
		})
	}

	if _, err := runAgentChild(t.Context(), []string{filepath.Join(t.TempDir(), "absent")}, nil, nil, nil, nil, nil, 0, time.Hour); err == nil {
		t.Error("an agent that could not be started answered no error")
	}
}

// THE EXEC RECORDS HOW ITS AGENT ENDED UNDER THE ATTEMPT ITS START GAVE IT, AND NOWHERE ELSE,
// and exits with the agent's own status: a command run by hand records nothing.
func TestTheExecRecordsTheEndUnderItsAttemptAlone(t *testing.T) {
	t.Parallel()

	attempt := strings.Repeat("ef", 16)

	for name, c := range map[string]struct {
		attempt string
		end     agentExit
		code    int
		records bool
	}{
		"a crash under its attempt":  {attempt: attempt, end: agentExit{Code: 1}, code: 1, records: true},
		"a signal under its attempt": {attempt: attempt, end: agentExit{Signal: 11}, code: 128 + 11, records: true},
		"an exit under its attempt":  {attempt: attempt, end: agentExit{}, records: true},
		"no attempt":                 {end: agentExit{Code: 1}, code: 1},
		"an attempt that is not one": {attempt: "../../x", end: agentExit{Code: 1}, code: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			env, _, stderr := testEnv()
			env.Getenv = func(k string) string {
				if k == envAgentAttempt {
					return c.attempt
				}

				return ""
			}

			err := agentExec(t.Context(), env, []string{"--state", dir, "--", "/usr/local/bin/claude"},
				func(context.Context, []string, []string, <-chan os.Signal) (agentExit, error) { return c.end, nil }, rootOnly)

			if got := cli.ExitStatus(err); (err == nil) != (c.code == 0) || (c.code != 0 && got != c.code) {
				t.Errorf("the exec answered %v (status %d), want status %d", err, got, c.code)
			}

			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				t.Fatal(rerr)
			}

			got, readErr := readAgentExit(dir, attempt)

			switch {
			case c.records && (readErr != nil || got.Code != c.end.Code || got.Signal != c.end.Signal):
				t.Errorf("the record is %+v (%v), want the agent's end %+v", got, readErr, c.end)
			case !c.records && (len(entries) != 0 || stderr.Len() != 0):
				t.Errorf("a command with no attempt recorded %d files, or tried to: %q", len(entries), stderr)
			}
		})
	}
}
