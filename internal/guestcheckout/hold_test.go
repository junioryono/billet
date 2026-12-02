package guestcheckout

import (
	"bufio"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A HOLD IS NEVER HELD PAST ITS BOUND, AND A DROPPED CONNECTION LETS IT GO AT ONCE (#1150):
// on every way its asker can end it, the checkout is held whatever it holds, git is never
// asked, the connection is closed before the checkout is let go, and the checkout is let
// go when the asker ends it or at the bound, whichever is first.
func TestAHoldIsLetGoWhenItsAskerEndsItAndNeverPastItsBound(t *testing.T) {
	t.Parallel()

	const wait = FreezeBound / 2

	for name, c := range map[string]struct {
		reset bool
		// bare is a stream that takes no deadline, so the bound's own timer lets it go.
		bare bool
		end  func(*testing.T, net.Conn)
		held time.Duration
	}{
		"the asker closes": {end: func(t *testing.T, c net.Conn) {
			t.Helper()
			time.Sleep(wait)

			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}, held: wait},
		"the asker writes": {end: func(t *testing.T, c net.Conn) {
			t.Helper()
			time.Sleep(wait)

			if _, err := io.WriteString(c, "x"); err != nil {
				t.Error(err)
			}
		}, held: wait},
		// A RESET IS A DROPPED CONNECTION: let go at once, unlike a freeze's.
		"the connection is reset":                             {reset: true, end: func(*testing.T, net.Conn) {}, held: 0},
		"the asker does nothing":                              {end: func(*testing.T, net.Conn) {}, held: FreezeBound},
		"the asker does nothing on a stream with no deadline": {bare: true, end: func(*testing.T, net.Conn) {}, held: FreezeBound},
	} {
		synctest.Test(t, func(t *testing.T) {
			near, far := net.Pipe()
			defer near.Close()

			conn := far
			if c.reset {
				conn = &resetAfterRequest{Conn: far}
			}

			events := &streamEvents{Conn: conn}

			var (
				mu       sync.Mutex
				thawedAt time.Time
			)

			checkout := &fakeCheckout{
				// AN UNSAVED CHECKOUT, which a freeze would let go as it answered.
				report:    Report{State: Unsaved, Uncommitted: []string{"a"}},
				reportRan: make(chan struct{}, 1),
				onThaw: func() {
					events.add("thawed")

					mu.Lock()
					thawedAt = time.Now()
					mu.Unlock()
				},
			}
			done := make(chan error, 1)

			var stream io.ReadWriter = events
			if c.bare {
				stream = undeadlined{events}
			}

			go func() { done <- (&Server{Checkout: checkout}).Answer(t.Context(), stream) }()

			start := time.Now()

			if rep := ask(t, near, RequestHold); rep.State != Held {
				t.Fatalf("%s: a hold answered %+v", name, rep)
			}

			c.end(t, near)

			if err := <-done; err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			mu.Lock()
			held := thawedAt.Sub(start)
			mu.Unlock()

			if held != c.held || held > FreezeBound {
				t.Fatalf("%s: held %s, want %s and never past the bound %s", name, held, c.held, FreezeBound)
			}

			events.mu.Lock()
			got := slices.Clone(events.events)
			events.mu.Unlock()

			if !slices.Equal(got, []string{"closed", "thawed"}) {
				t.Fatalf("%s: %v, want the connection closed and then the checkout let go", name, got)
			}

			if frozen, thawed := checkout.counts(); frozen != 1 || thawed != 1 {
				t.Fatalf("%s: frozen %d, thawed %d, want once each", name, frozen, thawed)
			}

			if len(checkout.reportRan) != 0 {
				t.Fatalf("%s: a hold asked git what the checkout holds", name)
			}
		})
	}
}

// ONE HOLD OR FREEZE AT A TIME: either, while the other holds, is busy and freezes nothing.
func TestAHoldAndAFreezeAreNeverHeldTogether(t *testing.T) {
	t.Parallel()

	for _, pair := range [][2]string{{RequestHold, RequestFreeze}, {RequestFreeze, RequestHold}, {RequestHold, RequestHold}} {
		c := &fakeCheckout{report: Report{State: Saved}}
		srv := &Server{Checkout: c}

		first, firstDone := serve(t, t.Context(), srv)
		if rep := ask(t, first, pair[0]); rep.State != Held && rep.State != Saved {
			t.Fatalf("%v: the first answered %+v", pair, rep)
		}

		second, secondDone := serve(t, t.Context(), srv)
		if rep := ask(t, second, pair[1]); rep.State != Unread || rep.Why != WhyBusy {
			t.Fatalf("%v: the second answered %+v while the first held", pair, rep)
		}

		_ = second.Close()
		<-secondDone

		if frozen, thawed := c.counts(); frozen != 1 || thawed != 0 {
			t.Fatalf("%v: frozen %d, thawed %d while the first held, want 1 and 0", pair, frozen, thawed)
		}

		_ = first.Close()
		<-firstDone
	}
}

// A HOLD THE CHECKOUT REFUSES is unread for its freeze, and holds nothing.
func TestAHoldTheCheckoutRefusesIsUnread(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{refuse: errors.New("frozen already")}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})
	defer conn.Close()

	if rep := ask(t, conn, RequestHold); rep.State != Unread || rep.Why != WhyFreeze {
		t.Fatalf("a refused hold answered %+v, want unread for its freeze", rep)
	}

	if err := <-done; err == nil || !strings.Contains(err.Error(), "hold the checkout") {
		t.Fatalf("a refused hold returned %v", err)
	}

	if frozen, thawed := c.counts(); frozen != 0 || thawed != 0 {
		t.Fatalf("a refused hold froze %d and thawed %d", frozen, thawed)
	}
}

// A HOLD'S ANSWER names nothing: Held alone reads back, and Ask asks for one.
func TestAHoldsAnswerNamesNothing(t *testing.T) {
	t.Parallel()

	line, err := Encode(Report{State: Held})
	if err != nil {
		t.Fatal(err)
	}

	if rep, err := ReadReport(bufio.NewReader(strings.NewReader(string(line)))); err != nil || rep.State != Held {
		t.Fatalf("a held answer read back as %+v, %v", rep, err)
	}

	for name, rep := range map[string]Report{
		"a name":   {State: Held, Uncommitted: []string{"a"}},
		"a count":  {State: Held, UnpushedMore: 1},
		"a reason": {State: Held, Why: WhyBusy},
	} {
		if err := rep.Check(); !errors.Is(err, ErrMalformed) {
			t.Errorf("a held answer with %s checked %v, want it refused", name, err)
		}
	}

	c := &fakeCheckout{report: Report{State: Saved}}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})

	if rep, err := Ask(conn, RequestHold); err != nil || rep.State != Held {
		t.Fatalf("Ask(hold) answered %+v, %v", rep, err)
	}

	_ = conn.Close()
	<-done
}

// undeadlined is a stream that can be closed and takes no deadline.
type undeadlined struct{ c io.ReadWriteCloser }

func (u undeadlined) Read(p []byte) (int, error)  { return u.c.Read(p) }
func (u undeadlined) Write(p []byte) (int, error) { return u.c.Write(p) }
func (u undeadlined) Close() error                { return u.c.Close() }
