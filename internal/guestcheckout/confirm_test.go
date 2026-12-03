package guestcheckout

import (
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A HOLD IS CONFIRMED ONLY WHILE IT IS HELD (#1150): a confirmation is answered Held and
// lets nothing go, as often as it is asked, and once the hold has been let go (at its
// bound, or by a close the asker has not seen yet) no confirmation is answered at all.
func TestAHoldIsConfirmedOnlyWhileItIsHeld(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		defer near.Close()

		var thawed atomic.Bool

		checkout := &fakeCheckout{
			report:    Report{State: Unsaved, Uncommitted: []string{"a"}},
			reportRan: make(chan struct{}, 1),
			onThaw:    func() { thawed.Store(true) },
		}
		done := make(chan error, 1)

		go func() { done <- (&Server{Checkout: checkout}).Answer(t.Context(), far) }()

		if rep := ask(t, near, RequestHold); rep.State != Held {
			t.Fatalf("a hold answered %+v", rep)
		}

		for range 3 {
			time.Sleep(FreezeBound / 8)

			if !ConfirmHeld(near, time.Now().Add(time.Second)) {
				t.Fatal("a hold still held was not confirmed")
			}

			if thawed.Load() {
				t.Fatal("a confirmation let the hold go")
			}
		}

		// PAST THE BOUND, the hold is let go whatever its asker does, and says nothing more.
		time.Sleep(FreezeBound)
		synctest.Wait()

		if !thawed.Load() {
			t.Fatal("the hold was not let go at its bound")
		}

		if ConfirmHeld(near, time.Now().Add(time.Second)) {
			t.Fatal("a hold let go at its bound was confirmed")
		}

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if frozen, thawed := checkout.counts(); frozen != 1 || thawed != 1 {
			t.Fatalf("frozen %d, thawed %d, want once each", frozen, thawed)
		}
	})
}

// A CONFIRMATION IS NEVER TAKEN FROM SILENCE: one whose answer does not come by its
// deadline, or that is asked past it, is no confirmation.
func TestAConfirmationNotAnsweredIsNone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		defer near.Close()
		defer far.Close()

		// A GUEST THAT READS WHAT IT IS ASKED AND ANSWERS NOTHING.
		go func() {
			var b [1]byte
			for {
				if _, err := far.Read(b[:]); err != nil {
					return
				}
			}
		}()

		if ConfirmHeld(near, time.Now().Add(time.Second)) {
			t.Error("silence was taken for a confirmation")
		}

		if ConfirmHeld(near, time.Now().Add(-time.Second)) {
			t.Error("a confirmation asked past its deadline was taken")
		}
	})
}
