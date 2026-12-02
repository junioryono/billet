package firecracker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// fakeCheckoutGuest is a guest's checkout service a test scripts: the real protocol's
// server over a pipe, its checkout a stand-in whose report the test sets and whose every
// freeze and thaw it records, with whether the jail was still there at the thaw.
type fakeCheckoutGuest struct {
	mu       sync.Mutex
	report   guestcheckout.Report
	refuse   error
	slow     time.Duration
	frozen   int
	thawed   chan bool
	requests []string
	jailDir  string
	dialErr  error
}

func (g *fakeCheckoutGuest) Report(context.Context) guestcheckout.Report {
	g.mu.Lock()
	slow, rep := g.slow, g.report
	g.mu.Unlock()

	time.Sleep(slow)

	return rep
}

func (g *fakeCheckoutGuest) Freeze() (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.refuse != nil {
		return nil, g.refuse
	}

	g.frozen++

	return func() {
		_, err := os.Stat(g.jailDir)
		g.thawed <- err == nil
	}, nil
}

func (g *fakeCheckoutGuest) dial(context.Context, string) (io.ReadWriteCloser, error) {
	if g.dialErr != nil {
		return nil, g.dialErr
	}

	node, guest := net.Pipe()
	recorder := &recordingStream{Conn: guest, g: g}

	go func() {
		defer guest.Close()

		_ = (&guestcheckout.Server{Checkout: g}).Answer(context.Background(), recorder)
	}()

	return node, nil
}

// recordingStream records the request line the guest reads.
type recordingStream struct {
	net.Conn
	g    *fakeCheckoutGuest
	once sync.Once
	line strings.Builder
}

func (r *recordingStream) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.line.Write(p[:n])

	if strings.Contains(r.line.String(), "\n") {
		r.once.Do(func() {
			r.g.mu.Lock()
			r.g.requests = append(r.g.requests, strings.TrimSpace(r.line.String()))
			r.g.mu.Unlock()
		})
	}

	return n, err
}

// checkoutGuestHarness is a workspace launched and released, whose guest's checkout
// service is g.
func checkoutGuestHarness(t *testing.T, rep guestcheckout.Report) (*harness, *fakeCheckoutGuest) {
	t.Helper()

	h, _, launch := secretsHarness(t)

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	g := &fakeCheckoutGuest{report: rep, thawed: make(chan bool, 4), jailDir: h.p.jailFor(theInstance).dir()}
	h.p.checkoutDialer = g.dial

	return h, g
}

// stillRunning fails the test unless theInstance's jail and VMM are still there.
func stillRunning(t *testing.T, h *harness) {
	t.Helper()

	inst, found, err := h.p.Find(t.Context(), theInstance)
	if err != nil || !found || !inst.Running {
		t.Fatalf("the workspace's VMM did not run on: found %v, %+v, %v", found, inst, err)
	}
}

// A SAVED CHECKOUT'S VMM IS STOPPED WHILE ITS WRITES ARE HELD: the freeze is let go only
// once the teardown is over, its jail gone.
func TestASavedCheckoutsVMMIsStoppedWhileItsWritesAreHeld(t *testing.T) {
	t.Parallel()

	h, g := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("DestroySaved answered %v, %v", teardown, err)
	}

	select {
	case jailThere := <-g.thawed:
		if jailThere {
			t.Fatal("the guest's checkout was let go while its jail was still there")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guest's checkout was never let go")
	}

	if g.requests[0] != guestcheckout.RequestFreeze || g.frozen != 1 {
		t.Fatalf("the guest was asked %q and froze %d times", g.requests, g.frozen)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("a saved removal left the VMM: found %v, %v", found, err)
	}
}

// ANYTHING BUT SAVED LEAVES THE VMM RUNNING, UNTOUCHED, and lets the guest's writes go.
func TestAnythingButASavedCheckoutLeavesItsVMMRunning(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		rep     guestcheckout.Report
		refuse  error
		dialErr error
		want    error
		thaws   bool
	}{
		"unsaved": {rep: guestcheckout.Report{State: guestcheckout.Unsaved, Uncommitted: []string{"a.txt"}},
			want: provider.ErrCheckoutUnsaved, thaws: true},
		"unread": {rep: guestcheckout.Report{State: guestcheckout.Unread, Why: guestcheckout.WhyGit},
			want: provider.ErrCheckoutUnread, thaws: true},
		"no freeze": {rep: guestcheckout.Report{State: guestcheckout.Saved}, refuse: errors.New("not a mount"),
			want: provider.ErrCheckoutUnread},
		"no service": {rep: guestcheckout.Report{State: guestcheckout.Saved}, dialErr: provider.ErrNoGuestListener,
			want: provider.ErrCheckoutUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, g := checkoutGuestHarness(t, tc.rep)
			g.refuse, g.dialErr = tc.refuse, tc.dialErr

			teardown, err := h.p.DestroySaved(t.Context(), theInstance)
			if !errors.Is(err, tc.want) || teardown != provider.TeardownRequested {
				t.Fatalf("DestroySaved answered %v, %v; want %v", teardown, err, tc.want)
			}

			if tc.thaws {
				if jailThere := <-g.thawed; !jailThere {
					t.Fatal("the jail was gone when the guest let go")
				}
			}

			stillRunning(t, h)
		})
	}
}

// AN ANSWER TOO LATE TO BE SIGNALLED WHILE THE CHECKOUT IS HELD is unread: the guest may
// let go of its freeze before the VMM is stopped.
func TestASavedAnswerTooLateToSignalIsUnread(t *testing.T) {
	t.Parallel()

	h, g := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	h.p.checkoutStopWithin = 50 * time.Millisecond
	g.slow = 200 * time.Millisecond

	if _, err := h.p.DestroySaved(t.Context(), theInstance); !errors.Is(err, provider.ErrCheckoutUnread) {
		t.Fatalf("a late answer answered %v, want unread", err)
	}

	stillRunning(t, h)
}

// NO MICROVM TO ASK IS UNREAD, NEVER STOPPED: the teardown's no-jail path, which never
// reaches the guard, reads no checkout.
func TestNoMicroVMToAskIsUnread(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if !errors.Is(err, provider.ErrCheckoutUnread) || teardown == provider.TeardownStopped {
		t.Fatalf("DestroySaved of nothing answered %v, %v; want unread", teardown, err)
	}
}

// A REPORT IS THE ONE THING A STREAM ASKS, and a freeze no stream reaches.
func TestAReportStreamAsksForAReportAlone(t *testing.T) {
	t.Parallel()

	h, g := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Unsaved,
		Unpushed: []string{"abc1234 wip"}})

	stream, err := h.p.OpenCheckoutReport(t.Context(), theInstance)
	if err != nil {
		t.Fatalf("OpenCheckoutReport: %v", err)
	}
	defer stream.Close()

	rep, err := guestcheckout.ReadReport(bufio.NewReader(stream))
	if err != nil || rep.State != guestcheckout.Unsaved || rep.Unpushed[0] != "abc1234 wip" {
		t.Fatalf("the report read %+v, %v", rep, err)
	}

	if len(g.requests) != 1 || g.requests[0] != guestcheckout.RequestReport || g.frozen != 0 {
		t.Fatalf("the guest was asked %q and froze %d times", g.requests, g.frozen)
	}

	if _, err := h.p.DialGuest(t.Context(), theInstance, guestcheckout.Port); err == nil ||
		!strings.Contains(err.Error(), "checkout service") {
		t.Fatalf("a stream reached the checkout service's port: %v", err)
	}

	stillRunning(t, h)
}

// A VMM IS NOT SIGNALLED PAST ITS DEADLINE, and is before it: a removal's kill lands while
// its guest's checkout is still frozen, or not at all (#1039).
func TestStopVMMDoesNotSignalPastItsDeadline(t *testing.T) {
	requireProc(t)

	h := newHarness(t)
	j := h.p.jailFor(theInstance)

	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim the stand-in jail: %v", err)
	}

	pid := standIn(t, theInstance, false)
	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatalf("make the pid directory: %v", err)
	}

	if err := os.WriteFile(j.pidFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatalf("write the pid file: %v", err)
	}

	err := h.p.stopVMM(t.Context(), j, true, time.Now().Add(-time.Millisecond))
	if !errors.Is(err, errSignalTooLate) {
		t.Fatalf("stopVMM past its deadline answered %v, want errSignalTooLate", err)
	}

	if owns, err := pidIsVMM(pid, theInstance); err != nil || !owns {
		t.Fatalf("a VMM past its deadline was signalled: owns=%v err=%v", owns, err)
	}

	if err := h.p.stopVMM(t.Context(), j, true, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("stopVMM within its deadline: %v", err)
	}

	if owns, _ := pidIsVMM(pid, theInstance); owns {
		t.Fatal("a VMM within its deadline was not stopped")
	}
}
