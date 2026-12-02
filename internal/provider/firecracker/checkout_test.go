package firecracker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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
	// letGo answers saved and closes the connection at once, as a guest whose service
	// stopped would: the freeze let go before the VMM is signalled.
	letGo bool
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

	if g.letGo {
		go func() {
			defer guest.Close()

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
				return
			}

			line, _ := guestcheckout.Encode(guestcheckout.Report{State: guestcheckout.Saved})
			_, _ = guest.Write(line)
		}()

		return node, nil
	}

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
// service is g, and the run states its VMM was asked to move to since its launch.
func checkoutGuestHarness(t *testing.T, rep guestcheckout.Report) (*harness, *fakeCheckoutGuest, *vmmStates) {
	t.Helper()

	h, r, launch := secretsHarness(t)

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	g := &fakeCheckoutGuest{report: rep, thawed: make(chan bool, 4), jailDir: h.p.jailFor(theInstance).dir()}
	h.p.checkoutDialer = g.dial

	v := r.vmm()

	return h, g, &vmmStates{v: v, from: len(runStates(v))}
}

// vmmStates are the run states a VMM was asked to move to after from of them.
type vmmStates struct {
	v    *fakeVMM
	from int
}

func (s *vmmStates) since() []string { return runStates(s.v)[s.from:] }

// runStates are the run states a VMM was asked to move to, in order.
func runStates(v *fakeVMM) []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	var states []string

	for _, p := range v.puts {
		if p.method == http.MethodPatch && p.path == "/vm" {
			state, ok := p.body["state"].(string)
			if !ok {
				state = "?"
			}

			states = append(states, state)
		}
	}

	return states
}

// stillRunning fails the test unless theInstance's jail and VMM are still there, running,
// and its jail carries no removal's mark.
func stillRunning(t *testing.T, h *harness) {
	t.Helper()

	inst, found, err := h.p.Find(t.Context(), theInstance)
	if err != nil || !found || !inst.Running {
		t.Fatalf("the workspace's VMM did not run on: found %v, %+v, %v", found, inst, err)
	}

	if h.p.savedStopMarked(theInstance) {
		t.Fatal("a removal that was not carried out left its mark on the jail")
	}
}

// A SAVED CHECKOUT'S VMM IS PAUSED WHILE ITS WRITES ARE HELD, AND STOPPED: the freeze is
// let go only once the teardown is over, its jail gone, and the VMM never resumed.
func TestASavedCheckoutsVMMIsStoppedWhileItsWritesAreHeld(t *testing.T) {
	t.Parallel()

	h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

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

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Fatalf("the VMM was asked %v, want paused once and never resumed", states)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("a saved removal left the VMM: found %v, %v", found, err)
	}
}

// ANYTHING BUT SAVED LEAVES THE VMM RUNNING, NEVER PAUSED, and lets the guest's writes go.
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

			h, g, vmm := checkoutGuestHarness(t, tc.rep)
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

			if states := vmm.since(); len(states) != 0 {
				t.Fatalf("a removal refused before any pause asked the VMM %v", states)
			}

			stillRunning(t, h)
		})
	}
}

// A FREEZE NOT PROVED HELD TO THE PAUSE RESUMES THE VMM, unread: a guest that let go of its
// freeze, an answer too late for the guest's own bound, and a pause the VMM refused.
func TestAFreezeNotProvedHeldToThePauseResumesTheVMM(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		letGo bool
		late  bool
		pause bool
		why   error
	}{
		"let go":          {letGo: true, why: errFreezeLetGo},
		"too late":        {late: true, why: errSignalTooLate},
		"a pause refused": {pause: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
			g.letGo = tc.letGo

			if tc.late {
				h.p.checkoutStopWithin = 50 * time.Millisecond
				g.slow = 200 * time.Millisecond
			}

			if tc.pause {
				vmm.v.mu.Lock()
				vmm.v.refuse = map[string]string{"/vm": "the VMM is busy"}
				vmm.v.mu.Unlock()
			}

			teardown, err := h.p.DestroySaved(t.Context(), theInstance)
			if !errors.Is(err, provider.ErrCheckoutUnread) || (tc.why != nil && !errors.Is(err, tc.why)) ||
				teardown == provider.TeardownStopped {
				t.Fatalf("DestroySaved answered %v, %v; want unread", teardown, err)
			}

			if states := vmm.since(); !tc.pause && !slices.Equal(states, []string{"Paused", "Resumed"}) {
				t.Fatalf("the VMM was asked %v, want paused and resumed", states)
			}

			stillRunning(t, h)
		})
	}
}

// A JAIL MARKED FOR A REMOVAL PROVED SAVED IS FINISHED WITHOUT ITS GUEST: its kill landed,
// and its teardown is asked again.
func TestAMarkedRemovalIsFinishedWithoutItsGuest(t *testing.T) {
	t.Parallel()

	h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Unsaved,
		Uncommitted: []string{"written-after.txt"}})

	if err := os.WriteFile(filepath.Join(h.p.jailFor(theInstance).dir(), savedStopFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("a marked removal answered %v, %v; want stopped", teardown, err)
	}

	if len(g.requests) != 0 {
		t.Fatalf("a marked removal asked the guest %q", g.requests)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("a marked removal left the VMM: found %v, %v", found, err)
	}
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

	h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Unsaved,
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
