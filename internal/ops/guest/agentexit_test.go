package guest

import (
	"errors"
	"os"
	"path/filepath"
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

// THE EXEC RUNS ITS AGENT AS A CHILD AND TELLS HOW IT ENDED: its status, the signal that ended
// it, and a stop it was told and passed on.
func TestTheExecToldHowItsChildEnded(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		argv []string
		stop bool
		want agentExit
	}{
		"its status":       {argv: []string{"/bin/sh", "-c", "exit 3"}, want: agentExit{Code: 3}},
		"a signal":         {argv: []string{"/bin/sh", "-c", "kill -SEGV $$"}, want: agentExit{Signal: int(syscall.SIGSEGV)}},
		"a stop passed on": {argv: []string{"/bin/sleep", "30"}, stop: true, want: agentExit{Signal: int(syscall.SIGTERM), Stopped: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stop := make(chan os.Signal, 1)
			if c.stop {
				stop <- syscall.SIGTERM
			}

			got, err := runAgentChild(c.argv, nil, nil, nil, nil, stop)
			if err != nil || got != c.want {
				t.Errorf("the child ended %+v (%v), want %+v", got, err, c.want)
			}
		})
	}

	if _, err := runAgentChild([]string{filepath.Join(t.TempDir(), "absent")}, nil, nil, nil, nil, nil); err == nil {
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

			err := agentExec(env, []string{"--state", dir, "--", "/usr/local/bin/claude"},
				func([]string, []string, <-chan os.Signal) (agentExit, error) { return c.end, nil }, rootOnly)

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
