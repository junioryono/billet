package guestcheckout

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestAReportThisPackageWritesReadsBack(t *testing.T) {
	t.Parallel()

	for name, rep := range map[string]Report{
		"saved":   {State: Saved},
		"unsaved": {State: Unsaved, Uncommitted: []string{"a <b> & \"c\""}, UnpushedMore: 3},
		"unread":  {State: Unread, Why: WhyFreeze},
		"full": {State: Unsaved, Uncommitted: repeat(strings.Repeat("\\", MaxName), MaxNamed),
			Unpushed: repeat(strings.Repeat("\"", MaxName), MaxNamed), UncommittedMore: 1 << 20},
	} {
		line, err := Encode(rep)
		if err != nil {
			t.Fatalf("%s: encode: %v", name, err)
		}

		got, err := ReadReport(strings.NewReader(string(line)))
		if err != nil {
			t.Fatalf("%s: read back: %v", name, err)
		}

		if got.State != rep.State || len(got.Uncommitted) != len(rep.Uncommitted) ||
			got.UncommittedMore != rep.UncommittedMore || got.UnpushedMore != rep.UnpushedMore || got.Why != rep.Why {
			t.Fatalf("%s: read back %+v, want %+v", name, got, rep)
		}
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}

	return out
}

// A GUEST'S ANSWER IS READ STRICTLY: anything this package would not write is
// ErrMalformed, and its words quote nothing of what the guest wrote.
func TestAnAnswerThisPackageWouldNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	const secret = "guest-words-quoted"

	for name, line := range map[string]string{
		"an unknown member":       `{"state":"saved","` + secret + `":1}`,
		"two values":              `{"state":"saved"} {"state":"saved"}`,
		"a saved one naming":      `{"state":"saved","uncommitted":["` + secret + `"]}`,
		"a saved one counting":    `{"state":"saved","unpushed_more":1}`,
		"an unsaved one naming 0": `{"state":"unsaved"}`,
		"an unread one, no why":   `{"state":"unread"}`,
		"an unread one, a why":    `{"state":"unread","why":"` + secret + `"}`,
		"an unread one naming":    `{"state":"unread","why":"git","uncommitted":["a"]}`,
		"a state outside the set": `{"state":"` + secret + `"}`,
		"a control character":     `{"state":"unsaved","uncommitted":["a\u0007` + secret + `"]}`,
		"an empty name":           `{"state":"unsaved","uncommitted":[""]}`,
		"a name too long":         `{"state":"unsaved","uncommitted":["` + strings.Repeat("a", MaxName+1) + `"]}`,
		"a count below zero":      `{"state":"unsaved","uncommitted":["a"],"unpushed_more":-1}`,
		"not JSON":                secret,
		"too many names":          `{"state":"unsaved","unpushed":[` + strings.Repeat(`"a",`, MaxNamed) + `"a"]}`,
		"a line past the bound":   `{"state":"saved","why":"` + strings.Repeat("a", maxAnswer) + `"}`,
	} {
		_, err := ReadReport(strings.NewReader(line + "\n"))
		if !errors.Is(err, ErrMalformed) {
			t.Fatalf("%s: read %v, want ErrMalformed", name, err)
		}

		if strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: the refusal quotes the guest: %v", name, err)
		}
	}

	// A LINE NEVER ENDED is no answer either, and not one that is cut and believed.
	if _, err := ReadReport(strings.NewReader(`{"state":"saved"}`)); err == nil {
		t.Fatal("an answer with no end of line was read")
	}
}

func TestANameIsPrintableAndBounded(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"plain":                              "plain",
		"a\x00b\x1fc\x7fd":                   "a?b?c?d",
		"bad\xffbyte":                        "bad?byte",
		"é" + strings.Repeat("a", MaxName):   "é" + strings.Repeat("a", MaxName-2),
		strings.Repeat("a", MaxName-1) + "é": strings.Repeat("a", MaxName-1),
	} {
		got := Name(in)
		if got != want {
			t.Fatalf("Name(%q) = %q, want %q", in, got, want)
		}

		if len(got) > MaxName || !printable(got) {
			t.Fatalf("Name(%q) = %q, which a report refuses", in, got)
		}
	}
}

// fakeCheckout is a checkout a test scripts: its report, whether it freezes, and what
// became of each freeze.
type fakeCheckout struct {
	mu        sync.Mutex
	report    Report
	refuse    error
	frozen    int
	thawed    int
	reportRan chan struct{}
	// block, when set, is a report that waits until the checkout is thawed: a git that
	// wrote to a frozen checkout.
	block bool
	thaw  chan struct{}
}

func (f *fakeCheckout) Report(ctx context.Context) Report {
	if f.reportRan != nil {
		f.reportRan <- struct{}{}
	}

	if f.block {
		<-f.thaw
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	return f.report
}

func (f *fakeCheckout) Freeze() (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.refuse != nil {
		return nil, f.refuse
	}

	f.frozen++

	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()

		f.thawed++

		if f.thaw != nil {
			close(f.thaw)
			f.thaw = nil
		}
	}, nil
}

func (f *fakeCheckout) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.frozen, f.thawed
}

// serve answers one connection of srv's on a pipe, and answers the asker's end and
// what Answer returned once it does.
func serve(t *testing.T, ctx context.Context, srv *Server) (net.Conn, <-chan error) {
	t.Helper()

	near, far := net.Pipe()
	done := make(chan error, 1)

	go func() {
		defer far.Close()

		done <- srv.Answer(ctx, far)
	}()

	return near, done
}

func ask(t *testing.T, conn net.Conn, request string) Report {
	t.Helper()

	if _, err := io.WriteString(conn, request+"\n"); err != nil {
		t.Fatal(err)
	}

	rep, err := ReadReport(bufio.NewReader(conn))
	if err != nil {
		t.Fatalf("read the answer to %q: %v", request, err)
	}

	return rep
}

func TestAReportIsAnsweredAndFreezesNothing(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Unsaved, Uncommitted: []string{"a.txt"}}}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})

	rep := ask(t, conn, RequestReport)
	if rep.State != Unsaved || len(rep.Uncommitted) != 1 || rep.Uncommitted[0] != "a.txt" {
		t.Fatalf("answered %+v", rep)
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if frozen, _ := c.counts(); frozen != 0 {
		t.Fatalf("a report froze the checkout %d times", frozen)
	}
}

func TestARequestItDoesNotKnowIsUnread(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Saved}}
	conn, _ := serve(t, t.Context(), &Server{Checkout: c})

	if rep := ask(t, conn, "release"); rep.State != Unread || rep.Why != WhyRequest {
		t.Fatalf("an unknown request answered %+v", rep)
	}

	if frozen, _ := c.counts(); frozen != 0 {
		t.Fatal("an unknown request froze the checkout")
	}
}

// A SAVED FREEZE IS HELD UNTIL ITS ASKER LETS GO, and let go the moment it does.
func TestASavedFreezeIsHeldUntilTheAskerClosesTheConnection(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &fakeCheckout{report: Report{State: Saved}}
		conn, done := serve(t, t.Context(), &Server{Checkout: c})

		if rep := ask(t, conn, RequestFreeze); rep.State != Saved {
			t.Fatalf("answered %+v", rep)
		}

		time.Sleep(FreezeBound - time.Second)
		synctest.Wait()

		if frozen, thawed := c.counts(); frozen != 1 || thawed != 0 {
			t.Fatalf("held with its asker still there: frozen %d, thawed %d", frozen, thawed)
		}

		_ = conn.Close()

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if _, thawed := c.counts(); thawed != 1 {
			t.Fatalf("thawed %d times once the asker closed, want once", thawed)
		}
	})
}

// A FREEZE WHOSE ASKER NEVER LETS GO is let go at its bound, counted from the freeze.
func TestAFreezeIsLetGoAtItsBoundWhateverTheAskerDoes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &fakeCheckout{report: Report{State: Saved}}
		conn, done := serve(t, t.Context(), &Server{Checkout: c})
		defer conn.Close()

		start := time.Now()

		if rep := ask(t, conn, RequestFreeze); rep.State != Saved {
			t.Fatalf("answered %+v", rep)
		}

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if held := time.Since(start); held != FreezeBound {
			t.Fatalf("held %s, want its bound %s", held, FreezeBound)
		}

		if _, thawed := c.counts(); thawed != 1 {
			t.Fatalf("thawed %d times at the bound, want once", thawed)
		}
	})
}

// A REPORT THAT WAITS ON THE FROZEN CHECKOUT (a git that wrote, which no signal ends
// until the thaw) is let go by the bound's thaw, never by its own end.
func TestAReportWaitingOnTheFrozenCheckoutIsLetGoAtTheBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &fakeCheckout{report: Report{State: Unread, Why: WhyGit}, block: true, thaw: make(chan struct{})}
		conn, done := serve(t, t.Context(), &Server{Checkout: c})
		defer conn.Close()

		start := time.Now()

		if rep := ask(t, conn, RequestFreeze); rep.State != Unread {
			t.Fatalf("answered %+v", rep)
		}

		if held := time.Since(start); held != FreezeBound {
			t.Fatalf("the blocked report was let go after %s, want the freeze's bound %s", held, FreezeBound)
		}

		<-done
	})
}

func TestAnUnsavedFreezeIsLetGoAsItIsAnswered(t *testing.T) {
	t.Parallel()

	for _, rep := range []Report{
		{State: Unsaved, Unpushed: []string{"abc123 wip"}},
		{State: Unread, Why: WhyGit},
	} {
		c := &fakeCheckout{report: rep}
		conn, done := serve(t, t.Context(), &Server{Checkout: c})

		if got := ask(t, conn, RequestFreeze); got.State != rep.State {
			t.Fatalf("answered %+v, want %+v", got, rep)
		}

		// LET GO WITHOUT THE ASKER CLOSING: Answer returns with the connection still open.
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if _, thawed := c.counts(); thawed != 1 {
			t.Fatalf("%s: thawed %d times, want once", rep.State, thawed)
		}

		_ = conn.Close()
	}
}

func TestAFreezeRefusedIsUnreadAndHoldsNothing(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Saved}, refuse: errors.New("not a mount")}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})

	if rep := ask(t, conn, RequestFreeze); rep.State != Unread || rep.Why != WhyFreeze {
		t.Fatalf("a refused freeze answered %+v", rep)
	}

	if err := <-done; err == nil {
		t.Fatal("a refused freeze was not said")
	}
}

func TestAServiceStoppingLetsGoOfItsFreeze(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &fakeCheckout{report: Report{State: Saved}}
		conn, _ := serve(t, ctx, &Server{Checkout: c})
		defer conn.Close()

		if rep := ask(t, conn, RequestFreeze); rep.State != Saved {
			t.Fatalf("answered %+v", rep)
		}

		cancel()
		synctest.Wait()

		if _, thawed := c.counts(); thawed != 1 {
			t.Fatalf("thawed %d times once the service stopped, want once", thawed)
		}
	})
}

// ONE FREEZE AT A TIME: a second, while the first holds, is unread and freezes nothing.
func TestASecondFreezeWhileOneHoldsIsBusy(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Saved}}
	srv := &Server{Checkout: c}

	first, firstDone := serve(t, t.Context(), srv)
	if rep := ask(t, first, RequestFreeze); rep.State != Saved {
		t.Fatalf("the first answered %+v", rep)
	}

	second, _ := serve(t, t.Context(), srv)
	if rep := ask(t, second, RequestFreeze); rep.State != Unread || rep.Why != WhyBusy {
		t.Fatalf("the second answered %+v while the first held", rep)
	}

	if frozen, _ := c.counts(); frozen != 1 {
		t.Fatalf("frozen %d times, want once", frozen)
	}

	_ = first.Close()
	<-firstDone

	third, _ := serve(t, t.Context(), srv)
	defer third.Close()

	if rep := ask(t, third, RequestFreeze); rep.State != Saved {
		t.Fatalf("a freeze after the first was let go answered %+v", rep)
	}
}

// AN ASKER FREEZES, AND READS THE ANSWER, THROUGH Ask.
func TestAskWritesTheRequestAndReadsTheAnswer(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Saved}, reportRan: make(chan struct{}, 1)}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})

	rep, err := Ask(conn, RequestFreeze)
	if err != nil || rep.State != Saved {
		t.Fatalf("Ask answered %+v, %v", rep, err)
	}

	<-c.reportRan

	_ = conn.Close()
	<-done

	if _, err := Ask(conn, "anything"); err == nil {
		t.Fatal("Ask wrote a request outside the set")
	}
}
