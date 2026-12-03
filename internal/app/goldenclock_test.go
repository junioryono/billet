package app

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A TOKEN ANOTHER PROCESS MINTED IS CLEARED AS EXPIRED ONLY WHEN THE WALL CLOCK AND THE TIME
// THAT HAS PASSED SINCE IT WAS FIRST SEEN BOTH SAY SO (#518): a wall clock stepped forward
// clears nothing early, and neither does time passing while the wall clock stood behind.
func TestAClockSteppedClearsNoTokenEarly(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		wall, passed time.Duration
		captured     bool
	}{
		"the wall stepped forward":     {2 * time.Hour, time.Minute, false},
		"time passed, the wall behind": {0, 2 * time.Hour, false},
		"both past its expiry":         {2 * time.Hour, 2 * time.Hour, true},
	} {
		elapsed := &atomic.Int64{}
		h := newAppBuildWith(t, nodeapi.Version, workspacectl.WithElapsed(func(time.Time) time.Duration {
			return time.Duration(elapsed.Load())
		}))
		_, b := h.request(t)

		epoch, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "inc-1")
		if err == nil {
			_, err = h.a.MarkComputeRunning(t.Context(), b.ID, epoch)
		}

		if err != nil {
			t.Fatal(err)
		}

		foreign := nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint("ghs_another-process"),
			ExpiresAt: time.Now().Add(30 * time.Minute)}

		h.holdAnswers(held(foreign))
		h.pass(t)

		h.offset.Store(int64(c.wall))
		elapsed.Store(int64(c.passed))
		h.pass(t)

		if got := h.wire.count(nodeapi.CommandGoldenCapture) > 0; got != c.captured {
			t.Errorf("%s: captured %t, want %t", name, got, c.captured)
		}
	}
}
