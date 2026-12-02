package guestcheckout

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestAReportThisPackageWritesReadsBack(t *testing.T) {
	t.Parallel()

	for name, rep := range map[string]Report{
		"saved":               {State: Saved},
		"unsaved":             {State: Unsaved, Uncommitted: []string{"a <b> & \"c\""}, UnpushedMore: 3},
		"on a branch":         {State: Saved, Branch: "feature/x"},
		"unsaved on a branch": {State: Unsaved, Uncommitted: []string{"a"}, Branch: "main"},
		"unread":              {State: Unread, Why: WhyFreeze},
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

		if !reflect.DeepEqual(got, rep) {
			t.Fatalf("%s: read back %+v, want %+v", name, got, rep)
		}
	}
}

// A READER OLDER THAN THE BRANCH SAYS IT COULD NOT TELL, NEVER A WRONG ANSWER (#1037):
// a guest image newer than its plane or its node names a member the older reader's
// strict decoder refuses, and refused is could-not-tell, which holds a removal; and a
// report from a guest older than the branch reads as one claiming none.
func TestAReaderOlderThanTheBranchCannotTellAndAnOlderReportClaimsNone(t *testing.T) {
	t.Parallel()

	line, err := Encode(Report{State: Saved, Branch: "main"})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	// THE READER AS IT WAS BEFORE, in its decoder: the same strict decode into a report
	// without the member. This proves what the writer sends that reader and that refusing
	// is all it can do with it; that a refused report is could-not-tell to the plane is
	// the plane's checkout reader's own test.
	type before struct {
		State           State    `json:"state"`
		Uncommitted     []string `json:"uncommitted,omitempty"`
		UncommittedMore int      `json:"uncommitted_more,omitempty"`
		Unpushed        []string `json:"unpushed,omitempty"`
		UnpushedMore    int      `json:"unpushed_more,omitempty"`
		Why             string   `json:"why,omitempty"`
	}

	dec := json.NewDecoder(strings.NewReader(string(line)))
	dec.DisallowUnknownFields()

	var old before
	if err := dec.Decode(&old); err == nil {
		t.Fatalf("a reader without the branch read %+v from a report naming one; it must refuse it", old)
	}

	rep, err := ReadReport(strings.NewReader(`{"state":"saved"}` + "\n"))
	if err != nil || rep.State != Saved || rep.Branch != "" {
		t.Fatalf("a report from before the branch read %+v, %v; want saved, no branch claimed", rep, err)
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
		// VALID BUT FOR ITS LENGTH, so the bound is what refuses it.
		"a line past the bound": `{"state":"saved"` + strings.Repeat(" ", maxAnswer) + `}`,
		// THE LAST OF EACH WOULD PASS ON ITS OWN, so only the repeat refuses these.
		"a member twice":           `{"state":"saved","uncommitted":["a"],"uncommitted":[]}`,
		"a null member":            `{"state":"saved","uncommitted_more":null}`,
		"a member in another case": `{"State":"saved"}`,
		"a count past the bound":   `{"state":"unsaved","uncommitted_more":1073741825}`,
		// A BRANCH ONLY OF A CHECKOUT READ, AND ONLY ONE GIT WOULD NAME (#1037).
		"a branch of an unread one": `{"state":"unread","why":"git","branch":"main"}`,
		"a branch git would refuse": `{"state":"saved","branch":"` + secret + `..x"}`,
		"a branch like an option":   `{"state":"saved","branch":"-` + secret + `"}`,
		"a branch that is a commit": `{"state":"saved","branch":"` + strings.Repeat("a", 40) + `"}`,
		"an empty branch named":     `{"state":"saved","branch":null}`,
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
	// deadline is the bound the last report was given.
	deadline time.Time
	// onThaw, when set, is told as the checkout itself is let go.
	onThaw func()
}

func (f *fakeCheckout) Report(ctx context.Context) Report {
	if f.reportRan != nil {
		f.reportRan <- struct{}{}
	}

	if d, ok := ctx.Deadline(); ok {
		f.mu.Lock()
		f.deadline = d
		f.mu.Unlock()
	}

	// READ UNDER THE LOCK the thaw clears it under.
	f.mu.Lock()
	thawed := f.thaw
	f.mu.Unlock()

	if f.block && thawed != nil {
		<-thawed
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

		if f.onThaw != nil {
			f.onThaw()
		}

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
// until the thaw) is let go by the bound's thaw, never by its own end, and its connection
// is closed with no answer before the checkout is let go.
func TestAReportWaitingOnTheFrozenCheckoutIsLetGoAtTheBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &fakeCheckout{report: Report{State: Unread, Why: WhyGit}, block: true, thaw: make(chan struct{})}
		conn, done := serve(t, t.Context(), &Server{Checkout: c})
		defer conn.Close()

		start := time.Now()

		if _, err := io.WriteString(conn, RequestFreeze+"\n"); err != nil {
			t.Fatal(err)
		}

		if _, err := ReadReport(bufio.NewReader(conn)); err == nil {
			t.Fatal("a freeze let go at its bound answered a report")
		}

		if held := time.Since(start); held != FreezeBound {
			t.Fatalf("the blocked report was let go after %s, want the freeze's bound %s", held, FreezeBound)
		}

		<-done

		if _, thawed := c.counts(); thawed != 1 {
			t.Fatalf("thawed %d times, want once", thawed)
		}
	})
}

// A FREEZE THAT IS NOT SAVED IS LET GO AS IT IS ANSWERED, at once.
func TestAnUnsavedFreezeIsLetGoAsItIsAnswered(t *testing.T) {
	t.Parallel()

	for _, rep := range []Report{
		{State: Unsaved, Unpushed: []string{"abc123 wip"}},
		{State: Unread, Why: WhyGit},
	} {
		synctest.Test(t, func(t *testing.T) {
			c := &fakeCheckout{report: rep}
			conn, done := serve(t, t.Context(), &Server{Checkout: c})
			defer conn.Close()

			start := time.Now()

			if got := ask(t, conn, RequestFreeze); got.State != rep.State {
				t.Fatalf("answered %+v, want %+v", got, rep)
			}

			// LET GO WITHOUT THE ASKER CLOSING, and without waiting for anything.
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			if held := time.Since(start); held != 0 {
				t.Fatalf("%s: held %s, want none", rep.State, held)
			}

			if _, thawed := c.counts(); thawed != 1 {
				t.Fatalf("%s: thawed %d times, want once", rep.State, thawed)
			}
		})
	}
}

func TestAFreezeRefusedIsUnreadAndHoldsNothing(t *testing.T) {
	t.Parallel()

	c := &fakeCheckout{report: Report{State: Saved}, refuse: errors.New("not a mount")}
	conn, done := serve(t, t.Context(), &Server{Checkout: c})

	if rep := ask(t, conn, RequestFreeze); rep.State != Unread || rep.Why != WhyFreeze {
		t.Fatalf("a refused freeze answered %+v", rep)
	}

	if err := <-done; err == nil || !strings.Contains(err.Error(), "freeze the checkout") {
		t.Fatalf("a refused freeze answered %v, want it said", err)
	}
}

// A SERVICE ASKED TO STOP HOLDS A SAVED FREEZE UNTIL ITS BOUND: its node may be stopping
// the VM on that answer, and knows of the bound, never of the service's stop.
func TestAServiceStoppingHoldsASavedFreezeToItsBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &fakeCheckout{report: Report{State: Saved}}
		conn, done := serve(t, ctx, &Server{Checkout: c})
		defer conn.Close()

		start := time.Now()

		if rep := ask(t, conn, RequestFreeze); rep.State != Saved {
			t.Fatalf("answered %+v", rep)
		}

		cancel()
		synctest.Wait()

		if _, thawed := c.counts(); thawed != 0 {
			t.Fatal("a service asked to stop let go of a saved freeze its node may be stopping the VM on")
		}

		<-done

		if held := time.Since(start); held != FreezeBound {
			t.Fatalf("held %s, want its bound %s", held, FreezeBound)
		}
	})
}

// streamEvents records, in order, when the server closes its end and when the checkout is
// let go.
type streamEvents struct {
	net.Conn

	mu     sync.Mutex
	events []string
}

func (s *streamEvents) Close() error {
	s.add("closed")

	return s.Conn.Close()
}

func (s *streamEvents) add(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.events = append(s.events, e)
}

// THE CONNECTION IS CLOSED BEFORE THE CHECKOUT IS LET GO, on every path out of a saved
// freeze: a node reads the close as the freeze let go, so it must come first.
func TestTheConnectionIsClosedBeforeTheCheckoutIsLetGo(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(net.Conn){
		"the asker closes": func(c net.Conn) { _ = c.Close() },
		"its bound passes": func(net.Conn) { time.Sleep(FreezeBound) },
	} {
		synctest.Test(t, func(t *testing.T) {
			near, far := net.Pipe()
			defer near.Close()

			events := &streamEvents{Conn: far}
			// THE CHECKOUT'S OWN THAW, not the server's word after it.
			srv := &Server{Checkout: &fakeCheckout{report: Report{State: Saved}, onThaw: func() { events.add("thawed") }}}
			done := make(chan error, 1)

			go func() { done <- srv.Answer(t.Context(), events) }()

			if rep := ask(t, near, RequestFreeze); rep.State != Saved {
				t.Fatalf("%s: answered %+v", name, rep)
			}

			end(near)
			<-done

			events.mu.Lock()
			got := slices.Clone(events.events)
			events.mu.Unlock()

			if !slices.Equal(got, []string{"closed", "thawed"}) {
				t.Fatalf("%s: %v, want the connection closed and then the checkout let go", name, got)
			}
		})
	}
}

// GIT IS BOUND BY GitBound, a report's and a freeze's alike.
func TestAReportIsBoundByTheGitBound(t *testing.T) {
	t.Parallel()

	for _, request := range []string{RequestReport, RequestFreeze} {
		synctest.Test(t, func(t *testing.T) {
			c := &fakeCheckout{report: Report{State: Unsaved, Uncommitted: []string{"a"}}}
			conn, done := serve(t, t.Context(), &Server{Checkout: c})
			defer conn.Close()

			start := time.Now()

			ask(t, conn, request)
			<-done

			c.mu.Lock()
			deadline := c.deadline
			c.mu.Unlock()

			if want := start.Add(GitBound); !deadline.Equal(want) {
				t.Fatalf("%s: the report was bound at %s, want %s", request, deadline.Sub(start), GitBound)
			}
		})
	}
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

	var wrote bytes.Buffer
	if _, err := Ask(&struct {
		io.Reader
		io.Writer
	}{strings.NewReader(""), &wrote}, "anything"); err == nil || !strings.Contains(err.Error(), "is not a request") ||
		wrote.Len() != 0 {
		t.Fatalf("Ask of a request outside the set answered %v after writing %q", err, wrote.String())
	}
}

// WHAT THE GUEST WRITES AFTER ITS ANSWER STAYS ON THE CONNECTION, where StillHeld finds it:
// an ask reads its answer and nothing more, and a connection holding more is not a freeze
// held. A connection quiet after its answer is.
func TestAnAskLeavesWhatFollowsItsAnswerWhereStillHeldSeesIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		after string
		held  bool
	}{
		"quiet after its answer":   {held: true},
		"writing after its answer": {after: "more\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node, guest := net.Pipe()
			defer node.Close()

			line, err := Encode(Report{State: Saved})
			if err != nil {
				t.Fatal(err)
			}

			go func() {
				defer guest.Close()

				if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
					return
				}

				if _, err := guest.Write(append(line, tc.after...)); err != nil {
					return
				}

				// HELD until the node lets go.
				if _, err := io.Copy(io.Discard, guest); err != nil {
					return
				}
			}()

			if rep, err := Ask(node, RequestFreeze); err != nil || rep.State != Saved {
				t.Fatalf("Ask answered %+v, %v", rep, err)
			}

			if got := StillHeld(node, 200*time.Millisecond); got != tc.held {
				t.Fatalf("StillHeld answered %v, want %v", got, tc.held)
			}
		})
	}
}

// noHoldDeadline is a connection that takes its request's deadline and refuses every one
// after it: a hold that cannot be bounded.
type noHoldDeadline struct {
	net.Conn
	mu  sync.Mutex
	set int
}

func (c *noHoldDeadline) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.set++
	if c.set > 1 {
		return errors.New("the deadline could not be set")
	}

	return c.Conn.SetReadDeadline(t)
}

// A HOLD THAT CANNOT BE BOUNDED IS NO HOLD, said before "saved" is: the asker is told its
// freeze could not be held, and the checkout is let go at once.
func TestAHoldThatCannotBeBoundedIsAnsweredSo(t *testing.T) {
	t.Parallel()

	near, far := net.Pipe()
	defer near.Close()

	c := &fakeCheckout{report: Report{State: Saved}}
	done := make(chan error, 1)

	go func() {
		defer far.Close()

		done <- (&Server{Checkout: c}).Answer(t.Context(), &noHoldDeadline{Conn: far})
	}()

	if rep := ask(t, near, RequestFreeze); rep.State != Unread || rep.Why != WhyFreeze {
		t.Fatalf("a freeze whose hold could not be bounded answered %+v, want unread", rep)
	}

	if err := <-done; err == nil {
		t.Fatal("the exchange ended with no error")
	}

	if frozen, thawed := c.counts(); frozen != 1 || thawed != 1 {
		t.Fatalf("froze %d times and let go %d times, want once each", frozen, thawed)
	}
}

// resetAfterRequest is a connection that reads its request and then answers every read
// with a reset, the asker still holding its end.
type resetAfterRequest struct {
	net.Conn
	mu   sync.Mutex
	read bool
}

func (c *resetAfterRequest) Read(p []byte) (int, error) {
	c.mu.Lock()
	read := c.read
	c.mu.Unlock()

	if read {
		return 0, syscall.ECONNRESET
	}

	n, err := c.Conn.Read(p)
	if n > 0 && bytes.ContainsRune(p[:n], '\n') {
		c.mu.Lock()
		c.read = true
		c.mu.Unlock()
	}

	return n, err
}

// A READ THAT ENDS IN A RESET IS NO ASKER LETTING GO: a saved freeze is held to its bound,
// since the node may be pausing the VM on its answer.
func TestAResetHoldsASavedFreezeToItsBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		defer near.Close()

		c := &fakeCheckout{report: Report{State: Saved}}
		done := make(chan error, 1)

		go func() {
			defer far.Close()

			done <- (&Server{Checkout: c}).Answer(t.Context(), &resetAfterRequest{Conn: far})
		}()

		start := time.Now()

		if rep := ask(t, near, RequestFreeze); rep.State != Saved {
			t.Fatalf("answered %+v", rep)
		}

		synctest.Wait()

		if _, thawed := c.counts(); thawed != 0 {
			t.Fatal("a reset let go of a saved freeze before its bound")
		}

		<-done

		if held := time.Since(start); held != FreezeBound {
			t.Fatalf("held %s, want its bound %s", held, FreezeBound)
		}
	})
}
