package guest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A HUNG AGENT IS KILLED ONCE ITS TIME TO END HAS PASSED (#1462): one that ignores the stop passed
// on to it is killed kill after it, counted from that stop, and its command records it told to
// stop; one that ends of the stop is never killed, however short its time to end.
func TestAnAgentThatIgnoresItsStopIsKilled(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, script string
		want         agentExit
		// kill is the child's time to end past its stop: short where it must be killed, and long where
		// it must not, so a loaded machine never kills a child that ends of its stop.
		kill time.Duration
	}{
		// IGNORES A TERMINATE AND A HANG-UP, and says so before it is stopped; never past a minute.
		{"ignored", `trap '' TERM HUP; : >"$0"; i=0; while [ "$i" -lt 1200 ]; do sleep 0.05; i=$((i+1)); done`,
			agentExit{Signal: int(syscall.SIGKILL), Stopped: true}, 300 * time.Millisecond},
		// ENDS OF THE TERMINATE, within its time to end, and is never killed.
		{"ended of its stop", `trap 'exit 143' TERM; : >"$0"; i=0; ` +
			`while [ "$i" -lt 1200 ]; do sleep 0.05; i=$((i+1)); done`, agentExit{Code: 143, Stopped: true}, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ready := filepath.Join(t.TempDir(), "ready")
			stop := make(chan os.Signal, 1)
			done := make(chan childEnd, 1)

			kill := tc.kill

			go func() {
				e, err := runAgentChild(t.Context(), []string{"/bin/sh", "-c", tc.script, ready}, nil, nil, nil, nil,
					stop, 0, kill)
				done <- childEnd{e, err}
			}()

			waitForPath(t, ready)

			stopped := time.Now()
			stop <- syscall.SIGTERM

			got := <-done
			if got.err != nil || got.exit != tc.want {
				t.Fatalf("the child ended %+v (%v), want %+v", got.exit, got.err, tc.want)
			}

			if tc.want.Signal == int(syscall.SIGKILL) && time.Since(stopped) < kill {
				t.Fatalf("the child was killed %v after its stop, before its time to end", time.Since(stopped))
			}
		})
	}
}

// waitForPath waits, at most thirty seconds, for path to exist: a guard, never the condition.
func waitForPath(t *testing.T, path string) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("%s did not appear", path)
}
