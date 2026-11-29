package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
)

// unusableSessions answers its first opens with sessions GitHub opened that
// cannot be polled, as the provisioner reports them, and then with an error that
// ends the tier.
type unusableSessions struct {
	fakeProvisioner

	refusals int64
	attempts atomic.Int64
}

func (u *unusableSessions) Session(context.Context, int, string) (Session, error) {
	if u.attempts.Add(1) <= u.refusals {
		return nil, fmt.Errorf("%w: scale set 1: it has no message queue URL", ErrSessionUnusable)
	}

	return nil, errors.New("no session is needed past this point in this test")
}

// A SESSION GITHUB OPENED THAT CANNOT BE POLLED IS OPENED AGAIN, NOT REPORTED.
//
// GitHub's broker handed these out within the 03:00 UTC hour on five days of
// November 2026, and a fresh open is what got a usable one. At a start, reported,
// it would stop the tier, and so every tier (#943). Driven through runTier, the
// branch that has to do the waiting, as the held-session test is.
func TestAnUnusableSessionIsOpenedAgainRatherThanReported(t *testing.T) {
	original, ceiling := sessionRetryFor, sessionUnusableRetryMax
	sessionRetryFor, sessionUnusableRetryMax = time.Millisecond, 4*time.Millisecond

	t.Cleanup(func() { sessionRetryFor, sessionUnusableRetryMax = original, ceiling })

	unusable := &unusableSessions{refusals: 4}
	tiers := []config.Tier{tier("linux")}
	logged := newCapturingHandler()
	s := &Server{prov: unusable, log: slog.New(logged), owner: "billet",
		alloc: newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)}

	err := s.runTier(t.Context(), &tiers[0], &ScaleSet{ID: 1}, s.prov)

	if errors.Is(err, ErrSessionUnusable) {
		t.Fatalf("it gave up on an unusable session rather than opening another: %v", err)
	}

	if got := unusable.attempts.Load(); got != unusable.refusals+1 {
		t.Errorf("it tried %d opens against %d unusable sessions, so it is not opening again",
			got, unusable.refusals)
	}

	if got := logged.errorsFor(tiers[0].Label); got < int(unusable.refusals) {
		t.Errorf("it logged %d Error records over %d unusable sessions; a tier GitHub is "+
			"not assigning work to must be loud", got, unusable.refusals)
	}
}

// THE WAIT BETWEEN OPENS DOUBLES FROM THE HELD-SESSION PACE AND STOPS AT A MINUTE,
// well under the five the poll recovery doubles to, which is what kept a tier out
// for 30.8 minutes when GitHub's trouble had lasted a fraction of that.
func TestTheWaitForAUsableSessionIsCappedAtAMinute(t *testing.T) {
	if sessionRetryFor != 10*time.Second || sessionUnusableRetryMax != time.Minute {
		t.Fatalf("the paces are %v doubling to %v, want 10s doubling to 1m",
			sessionRetryFor, sessionUnusableRetryMax)
	}

	want := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute,
	}

	for i, w := range want {
		if got := unusableRetryFor(i + 1); got != w {
			t.Errorf("after %d unusable sessions the wait is %v, want %v", i+1, got, w)
		}
	}
}
