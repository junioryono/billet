package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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
	// ends are the guest's ends of every connection it was dialled on.
	ends []net.Conn
	// paused, when set, says whether the guest's VMM is paused, which no dial reaches.
	paused func() bool
	// read is every byte the guest read, on every connection.
	read []byte
}

// letGoNow closes the guest's end of every connection, as a guest letting go of its
// freeze does.
func (g *fakeCheckoutGuest) letGoNow() {
	g.mu.Lock()
	defer g.mu.Unlock()

	for _, c := range g.ends {
		if err := c.Close(); err != nil {
			panic(err)
		}
	}
}

// asked is what the guest was asked, and how many times it froze.
func (g *fakeCheckoutGuest) asked() ([]string, int) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.requests), g.frozen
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

	if g.paused != nil && g.paused() {
		return nil, fmt.Errorf("a paused guest: %w", provider.ErrNoGuestListener)
	}

	node, guest := net.Pipe()

	g.mu.Lock()
	g.ends = append(g.ends, guest)
	g.mu.Unlock()

	if g.letGo {
		go func() {
			defer guest.Close()

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
				return
			}

			line, err := guestcheckout.Encode(guestcheckout.Report{State: guestcheckout.Saved})
			if err != nil {
				panic(err)
			}

			if _, err := guest.Write(line); err != nil {
				return
			}
		}()

		return node, nil
	}

	recorder := &recordingStream{Conn: guest, g: g}

	go func() {
		defer guest.Close()

		// ITS ERROR IS THE ASKER'S CLOSE, which ends every exchange: what is asserted is
		// what the guest recorded.
		if err := (&guestcheckout.Server{Checkout: g}).Answer(context.Background(), recorder); err != nil {
			return
		}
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

	r.g.mu.Lock()
	r.g.read = append(r.g.read, p[:n]...)
	r.g.mu.Unlock()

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
	g.paused = func() bool { return v.currentState() == "Paused" }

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
// and its jail carries neither a removal's intent nor its mark.
func stillRunning(t *testing.T, h *harness) {
	t.Helper()

	inst, found, err := h.p.Find(t.Context(), theInstance)
	if err != nil || !found || !inst.Running {
		t.Fatalf("the workspace's VMM did not run on: found %v, %+v, %v", found, inst, err)
	}

	j := h.p.jailFor(theInstance)
	if recorded(t, j, savedStopFile) || recorded(t, j, savedPauseFile) {
		t.Fatalf("a removal not carried out left its records: mark %v, intent %v", recorded(t, j, savedStopFile),
			recorded(t, j, savedPauseFile))
	}
}

// A SAVED CHECKOUT'S VMM IS PAUSED WHILE ITS WRITES ARE HELD, AND STOPPED: the freeze is
// let go only once the teardown is over, its jail gone, and the VMM never resumed.
func TestASavedCheckoutsVMMIsStoppedWhileItsWritesAreHeld(t *testing.T) {
	t.Parallel()

	h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	// THE INTENT IS RECORDED BEFORE THE PAUSE IS ASKED, as it lands.
	var intentAtPause []bool

	vmm.v.mu.Lock()
	vmm.v.onPatch = func() {
		intentAtPause = append(intentAtPause, recorded(t, h.p.jailFor(theInstance), savedPauseFile))
	}
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("DestroySaved answered %v, %v", teardown, err)
	}

	vmm.v.mu.Lock()
	atPause := slices.Clone(intentAtPause)
	vmm.v.mu.Unlock()

	if !slices.Equal(atPause, []bool{true}) {
		t.Fatalf("the intent at each PATCH was %v, want recorded at the pause", atPause)
	}

	select {
	case jailThere := <-g.thawed:
		if jailThere {
			t.Fatal("the guest's checkout was let go while its jail was still there")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guest's checkout was never let go")
	}

	if requests, frozen := g.asked(); requests[0] != guestcheckout.RequestFreeze || frozen != 1 {
		t.Fatalf("the guest was asked %q and froze %d times", requests, frozen)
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

// A FREEZE NOT PROVED HELD TO THE PAUSE RESUMES THE VMM, unread, each judged once the
// pause is confirmed: a guest that lets go of its freeze while the VMM is being paused, a
// pause that comes too late for the guest's own bound,
// though it landed, and a VMM that says it is not paused.
func TestAFreezeNotProvedHeldToThePauseResumesTheVMM(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		during func(*harness, *fakeCheckoutGuest, *fakeVMM)
		// confirm runs as the paused VMM is asked its state.
		confirm func()
		// within, when set, is the bound a pause must land in; the default otherwise, so
		// what else a case proves never rests on how fast the host runs.
		within time.Duration
		stays  bool
		why    string
	}{
		"let go during the pause": {
			during: func(_ *harness, g *fakeCheckoutGuest, _ *fakeVMM) { g.letGoNow() },
			why:    errFreezeLetGo.Error(),
		},
		"too late by the pause": {
			during: func(*harness, *fakeCheckoutGuest, *fakeVMM) { time.Sleep(150 * time.Millisecond) },
			within: 100 * time.Millisecond,
			why:    errSignalTooLate.Error(),
		},
		"too late by its confirmation": {
			confirm: func() { time.Sleep(150 * time.Millisecond) },
			within:  100 * time.Millisecond,
			why:     errSignalTooLate.Error(),
		},
		"a pause the VMM did not take": {stays: true, why: "asked to pause"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
			h.p.checkoutStopWithin = tc.within

			vmm.v.mu.Lock()
			vmm.v.ignorePause = tc.stays

			if tc.during != nil {
				vmm.v.onPatch = func() { tc.during(h, g, vmm.v) }
			}

			if tc.confirm != nil {
				// beforeInfo holds mu, so the state is read as it is.
				vmm.v.beforeInfo = func() {
					if vmm.v.state == "Paused" {
						tc.confirm()
					}
				}
			}
			vmm.v.mu.Unlock()

			teardown, err := h.p.DestroySaved(t.Context(), theInstance)
			if !errors.Is(err, provider.ErrCheckoutUnread) || !strings.Contains(err.Error(), tc.why) ||
				teardown == provider.TeardownStopped {
				t.Fatalf("DestroySaved answered %v, %v; want unread saying %q", teardown, err, tc.why)
			}

			// A VMM THAT NEVER PAUSED is asked nothing more: it runs.
			want := []string{"Paused", "Resumed"}
			if tc.stays {
				want = want[:1]
			}

			if states := vmm.since(); !slices.Equal(states, want) {
				t.Fatalf("the VMM was asked %v, want %v", states, want)
			}

			if state := vmm.v.currentState(); state != stateRunning {
				t.Fatalf("the VMM is %s after a removal not carried out", state)
			}

			stillRunning(t, h)
		})
	}
}

// A RESUME THAT DOES NOT TAKE IS COULD-NOT-TELL, NEVER UNREAD, and the next ask resumes
// the VMM it left paused before it asks the guest again: no VMM a removal paused is ever
// left so.
func TestAVMMAResumeLeftPausedIsResumedByTheNextAsk(t *testing.T) {
	t.Parallel()

	h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	h.p.checkoutStopWithin = 100 * time.Millisecond

	vmm.v.mu.Lock()
	vmm.v.stayPausedOnResume = true
	vmm.v.onPatch = func() { time.Sleep(150 * time.Millisecond) }
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err == nil || errors.Is(err, provider.ErrCheckoutUnread) || errors.Is(err, provider.ErrCheckoutUnsaved) ||
		teardown == provider.TeardownStopped {
		t.Fatalf("a resume that did not take answered %v, %v; want could-not-tell", teardown, err)
	}

	j := h.p.jailFor(theInstance)
	if !recorded(t, j, savedPauseFile) || recorded(t, j, savedStopFile) || vmm.v.currentState() != "Paused" {
		t.Fatalf("a VMM left paused: intent %v, mark %v, state %s", recorded(t, j, savedPauseFile),
			recorded(t, j, savedStopFile), vmm.v.currentState())
	}

	// ASKED AGAIN, the resume takes: the VMM runs before its guest is asked, and the
	// guest's unsaved answer leaves it running.
	vmm.v.mu.Lock()
	vmm.v.stayPausedOnResume, vmm.v.onPatch = false, nil
	vmm.v.mu.Unlock()

	g.mu.Lock()
	g.report = guestcheckout.Report{State: guestcheckout.Unsaved, Uncommitted: []string{"a.txt"}}
	g.mu.Unlock()

	if _, err := h.p.DestroySaved(t.Context(), theInstance); !errors.Is(err, provider.ErrCheckoutUnsaved) {
		t.Fatalf("the next ask answered %v, want unsaved", err)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused", "Resumed", "Resumed"}) {
		t.Fatalf("the VMM was asked %v", states)
	}

	stillRunning(t, h)
}

// A REMOVAL WHOSE KILL LANDED AND WHOSE CLEANUP FAILED IS FINISHED WITHOUT ITS GUEST: the
// mark the first ask left, on a VMM never resumed, is the proof the next ask stops it on.
func TestARemovalProvedOnceIsFinishedWithoutItsGuest(t *testing.T) {
	t.Parallel()

	h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})
	h.disk.discardErr = errors.New("rbd: timed out")

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err == nil || teardown != provider.TeardownStopped || errors.Is(err, provider.ErrCheckoutUnread) {
		t.Fatalf("a removal whose cleanup failed answered %v, %v; want stopped with its failure", teardown, err)
	}

	j := h.p.jailFor(theInstance)
	if !recorded(t, j, savedStopFile) || vmm.v.currentState() != "Paused" {
		t.Fatalf("a removal proved and not finished left mark %v, state %s", recorded(t, j, savedStopFile),
			vmm.v.currentState())
	}

	h.disk.discardErr = nil

	teardown, err = h.p.DestroySaved(t.Context(), theInstance)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("the removal asked again answered %v, %v; want stopped", teardown, err)
	}

	if requests, frozen := g.asked(); len(requests) != 1 || frozen != 1 {
		t.Fatalf("the guest was asked %q and froze %d times; want once, the first time", requests, frozen)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Fatalf("the VMM was asked %v, want paused once and never resumed", states)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("the finished removal left the VMM: found %v, %v", found, err)
	}
}

// A MARK ON A VMM THAT RUNS IS NO PROOF: a removal never resumes a VMM it marked, so one
// running was resumed by something else, and its guest is asked afresh.
func TestAMarkOnARunningVMMIsNoProof(t *testing.T) {
	t.Parallel()

	h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Unsaved,
		Uncommitted: []string{"written-after.txt"}})

	if err := installEmpty(h.p.jailFor(theInstance).dir(), savedStopFile); err != nil {
		t.Fatal(err)
	}

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if !errors.Is(err, provider.ErrCheckoutUnsaved) || teardown == provider.TeardownStopped {
		t.Fatalf("a mark on a running VMM answered %v, %v; want its guest's unsaved", teardown, err)
	}

	if requests, _ := g.asked(); len(requests) != 1 || requests[0] != guestcheckout.RequestFreeze {
		t.Fatalf("the guest was asked %q, want one freeze", requests)
	}

	stillRunning(t, h)
}

// A PAUSE THIS REMOVAL DID NOT RECORD IS NOT ITS TO UNDO: a VMM paused by something else
// (a suspend's capture) is never resumed by a removal.
func TestAPauseARemovalDidNotRecordIsNotResumed(t *testing.T) {
	t.Parallel()

	h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	vmm.v.mu.Lock()
	vmm.v.state = "Paused"
	vmm.v.mu.Unlock()

	// ITS GUEST STILL ANSWERS here, as a fake can: what refuses is the VMM's own state.
	g.mu.Lock()
	g.paused = nil
	g.mu.Unlock()

	if _, err := h.p.DestroySaved(t.Context(), theInstance); !errors.Is(err, provider.ErrCheckoutUnread) {
		t.Fatalf("a removal of a VMM it did not pause answered %v, want unread", err)
	}

	if states := vmm.since(); len(states) != 0 || vmm.v.currentState() != "Paused" {
		t.Fatalf("a pause the removal did not record was asked %v, and is %s", states, vmm.v.currentState())
	}

	if j := h.p.jailFor(theInstance); recorded(t, j, savedPauseFile) || recorded(t, j, savedStopFile) {
		t.Fatal("a removal of a VMM it did not pause recorded an intent or a mark")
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

	if requests, frozen := g.asked(); len(requests) != 1 || requests[0] != guestcheckout.RequestReport || frozen != 0 {
		t.Fatalf("the guest was asked %q and froze %d times", requests, frozen)
	}

	if _, err := h.p.DialGuest(t.Context(), theInstance, guestcheckout.Port); err == nil ||
		!strings.Contains(err.Error(), "checkout service") {
		t.Fatalf("a stream reached the checkout service's port: %v", err)
	}

	stillRunning(t, h)
}

// AN OWNER'S START OF THE AGENT IS THE ONE THING ITS STREAM ASKS (#1462): its request, or its
// restart's, written once, and the guest's answer handed back unread; nothing is frozen.
func TestAnAgentStartStreamAsksTheStartAlone(t *testing.T) {
	t.Parallel()

	for _, restart := range []bool{false, true} {
		h, g, _ := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

		stream, err := h.p.OpenAgentStart(t.Context(), theInstance, restart)
		if err != nil {
			t.Fatalf("OpenAgentStart: %v", err)
		}

		// A GUEST GIVEN NO STARTER answers no agent, which is what this stream hands back, unread.
		rep, err := guestcheckout.ReadReport(bufio.NewReader(stream))
		if err != nil || rep.State != guestcheckout.Unsettled || rep.Why != guestcheckout.WhyNoAgent {
			t.Fatalf("the start's answer read %+v, %v", rep, err)
		}

		_ = stream.Close()

		want := guestcheckout.RequestStartAgent
		if restart {
			want = guestcheckout.RequestRestartAgent
		}

		if requests, frozen := g.asked(); len(requests) != 1 || requests[0] != want || frozen != 0 {
			t.Fatalf("the guest was asked %q and froze %d times, want %q once", requests, frozen, want)
		}

		stillRunning(t, h)
	}

	h, _ := checkoutHarness(t)
	if _, err := h.p.OpenAgentStart(t.Context(), theInstance, false); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Fatal("an agent's start reached a jail that is no workspace's running VMM")
	}
}

// recorded is hasRecord, failing the test on an error.
func recorded(t *testing.T, j jail, name string) bool {
	t.Helper()

	has, err := hasRecord(j, name)
	if err != nil {
		t.Fatal(err)
	}

	return has
}

// A REMOVAL'S RECORDS ARE ITS OWN TO READ, AND ITS VMM ITS OWN TO RESUME: an intent on a
// VMM in a state billet does not know is kept, never forgotten; a VMM answering under
// another id is asked nothing; and a record that is not a file is could-not-tell.
func TestWhatARemovalCannotProveItLeavesAlone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		prepare func(t *testing.T, h *harness, v *fakeVMM)
		// intentKept is whether the intent must still be there after.
		intentKept bool
	}{
		"an intent on a state billet does not know": {
			prepare: func(t *testing.T, h *harness, v *fakeVMM) {
				t.Helper()

				if err := installEmpty(h.p.jailFor(theInstance).dir(), savedPauseFile); err != nil {
					t.Fatal(err)
				}

				v.state = "Halted"
			},
			intentKept: true,
		},
		"another VMM answering for the jail at the resume": {
			prepare: func(t *testing.T, h *harness, v *fakeVMM) {
				t.Helper()

				if err := installEmpty(h.p.jailFor(theInstance).dir(), savedPauseFile); err != nil {
					t.Fatal(err)
				}

				v.state, v.id = "Paused", "someone-else"
			},
			intentKept: true,
		},
		"a mark that is not a file": {
			prepare: func(t *testing.T, h *harness, _ *fakeVMM) {
				t.Helper()

				if err := os.Mkdir(filepath.Join(h.p.jailFor(theInstance).dir(), savedStopFile), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, g, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

			vmm.v.mu.Lock()
			tc.prepare(t, h, vmm.v)
			vmm.v.mu.Unlock()

			teardown, err := h.p.DestroySaved(t.Context(), theInstance)
			if couldNotTell := err != nil && teardown == provider.TeardownRequested &&
				!errors.Is(err, provider.ErrCheckoutUnread) && !errors.Is(err, provider.ErrCheckoutUnsaved); !couldNotTell {
				t.Fatalf("answered %v, %v; want could-not-tell", teardown, err)
			}

			if states := vmm.since(); len(states) != 0 {
				t.Fatalf("the VMM was asked %v, want nothing", states)
			}

			if requests, _ := g.asked(); len(requests) != 0 {
				t.Fatalf("the guest was asked %q, want nothing", requests)
			}

			if tc.intentKept && !recorded(t, h.p.jailFor(theInstance), savedPauseFile) {
				t.Fatal("the intent was forgotten")
			}
		})
	}
}

// ANOTHER VMM ANSWERING AFTER THE PAUSE is asked nothing more: no resume, the intent kept,
// could-not-tell.
func TestAnotherVMMAnsweringAfterThePauseIsAskedNothing(t *testing.T) {
	t.Parallel()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	vmm.v.mu.Lock()
	vmm.v.beforeInfo = func() {
		if vmm.v.state == "Paused" {
			vmm.v.id = "someone-else"
		}
	}
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if couldNotTell := err != nil && teardown == provider.TeardownRequested &&
		!errors.Is(err, provider.ErrCheckoutUnread) && !errors.Is(err, provider.ErrCheckoutUnsaved); !couldNotTell {
		t.Fatalf("answered %v, %v; want could-not-tell", teardown, err)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Fatalf("the VMM was asked %v, want only its pause", states)
	}

	if !recorded(t, h.p.jailFor(theInstance), savedPauseFile) {
		t.Fatal("the intent was forgotten")
	}
}

// A STOP FINISHED NEVER STOPS A VMM IT FINDS EXECUTING, and tears one down that is not.
func TestFinishingASavedStopNeverStopsARunningVMM(t *testing.T) {
	t.Parallel()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	if err := h.p.FinishSaved(t.Context(), theInstance); !errors.Is(err, errExecutingNow) {
		t.Fatalf("finishing a running VMM's stop answered %v, want it refused", err)
	}

	stillRunning(t, h)

	vmm.v.mu.Lock()
	vmm.v.state = "Paused"
	vmm.v.mu.Unlock()

	if err := h.p.FinishSaved(t.Context(), theInstance); err != nil {
		t.Fatalf("finishing a paused VMM's stop: %v", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("a stop finished left the VMM: found %v, %v", found, err)
	}
}

// A PAUSE THAT FAILED MAY YET HAVE LANDED, whether its answer never arrived or refused it
// after it paused: the VMM is resumed if it paused, and its intent kept so a pause that
// lands later is still this removal's to undo.
func TestAFailedPauseKeepsItsIntent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		configure func(*fakeVMM)
		// unread is whether the removal is answered unread: a refusal, its VMM confirmed
		// running again, is; an answer that never arrived is could-not-tell.
		unread bool
	}{
		"its answer never arrived":    {configure: func(v *fakeVMM) { v.dropPauseAnswer = true }},
		"refused after it had paused": {configure: func(v *fakeVMM) { v.losePauseAnswer = true }, unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

			vmm.v.mu.Lock()
			tc.configure(vmm.v)
			vmm.v.mu.Unlock()

			teardown, err := h.p.DestroySaved(t.Context(), theInstance)
			if err == nil || teardown != provider.TeardownRequested || errors.Is(err, provider.ErrCheckoutUnsaved) ||
				errors.Is(err, provider.ErrCheckoutUnread) != tc.unread {
				t.Fatalf("answered %v, %v; want unread %v", teardown, err, tc.unread)
			}

			if states := vmm.since(); !slices.Equal(states, []string{"Paused", "Resumed"}) {
				t.Fatalf("the VMM was asked %v, want paused and resumed", states)
			}

			if vmm.v.currentState() != stateRunning {
				t.Fatalf("the VMM is %s, want running", vmm.v.currentState())
			}

			if j := h.p.jailFor(theInstance); !recorded(t, j, savedPauseFile) || recorded(t, j, savedStopFile) {
				t.Fatal("a failed pause lost its intent, or was marked")
			}
		})
	}
}

// ONLY A VMM KNOWN PAUSED IS RESUMED: one that answers a state billet does not know after
// its pause is asked nothing more, its intent kept, could-not-tell.
func TestAVMMInAStateUnknownIsNeverResumed(t *testing.T) {
	t.Parallel()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	vmm.v.mu.Lock()
	vmm.v.beforeInfo = func() {
		if vmm.v.state == "Paused" {
			vmm.v.state = "Halted"
		}
	}
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if couldNotTell := err != nil && teardown == provider.TeardownRequested &&
		!errors.Is(err, provider.ErrCheckoutUnread) && !errors.Is(err, provider.ErrCheckoutUnsaved); !couldNotTell {
		t.Fatalf("answered %v, %v; want could-not-tell", teardown, err)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Fatalf("the VMM was asked %v, want only its pause", states)
	}

	if !recorded(t, h.p.jailFor(theInstance), savedPauseFile) {
		t.Fatal("the intent was forgotten")
	}
}

// A PAUSE THE VMM REFUSED WHILE IT RAN ON is answered unread, so its owner is told, and
// nothing more is asked of the VMM; its intent is kept for the next ask to forget.
func TestAPauseRefusedWhileItRanOnIsUnread(t *testing.T) {
	t.Parallel()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	vmm.v.mu.Lock()
	vmm.v.refuse = map[string]string{"/vm": "the VMM is busy"}
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if !errors.Is(err, provider.ErrCheckoutUnread) || teardown == provider.TeardownStopped {
		t.Fatalf("answered %v, %v; want unread", teardown, err)
	}

	if vmm.v.currentState() != stateRunning {
		t.Fatalf("the VMM is %s, want running", vmm.v.currentState())
	}

	if j := h.p.jailFor(theInstance); !recorded(t, j, savedPauseFile) || recorded(t, j, savedStopFile) {
		t.Fatal("a refused pause lost its intent, or was marked")
	}
}

// A REFUSED PAUSE WHOSE RESUME DID NOT TAKE is could-not-tell, never unread: the VMM is
// still paused, so its intent stays for the next ask to resume.
func TestARefusedPauseWhoseResumeDidNotTakeIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	vmm.v.mu.Lock()
	vmm.v.losePauseAnswer, vmm.v.stayPausedOnResume = true, true
	vmm.v.mu.Unlock()

	teardown, err := h.p.DestroySaved(t.Context(), theInstance)
	if err == nil || teardown != provider.TeardownRequested || errors.Is(err, provider.ErrCheckoutUnread) ||
		errors.Is(err, provider.ErrCheckoutUnsaved) {
		t.Fatalf("answered %v, %v; want could-not-tell", teardown, err)
	}

	if vmm.v.currentState() != "Paused" {
		t.Fatalf("the VMM is %s, want still paused", vmm.v.currentState())
	}

	if j := h.p.jailFor(theInstance); !recorded(t, j, savedPauseFile) || recorded(t, j, savedStopFile) {
		t.Fatal("a pause left in place lost its intent, or was marked")
	}
}

// A REQUEST WHOSE WRITE BLOCKS ENDS WITH ITS ASKER'S CONTEXT (#1462): the stream is closed under
// it and the ask refused, never left holding its asker; one written in time is handed back open.
func TestARequestWriteEndsWithItsAsker(t *testing.T) {
	t.Parallel()

	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if stream, err := writeRequest(ctx, near, theInstance, guestcheckout.RequestStartAgent); err == nil ||
		stream != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a write nobody read answered %v, %v; want refused at its context's end", stream, err)
	}

	if _, err := near.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("the stream of a refused write is still open: %v", err)
	}

	near, far = net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })

	read := make(chan string, 1)

	go func() {
		line, err := bufio.NewReader(far).ReadString('\n')
		if err != nil {
			t.Errorf("read the request: %v", err)
		}

		read <- line
	}()

	stream, err := writeRequest(t.Context(), near, theInstance, guestcheckout.RequestRestartAgent)
	if err != nil || stream != near || <-read != guestcheckout.RequestRestartAgent+"\n" {
		t.Fatalf("a write read in time answered %v, %v", stream, err)
	}

	// AN ASKER GONE BEFORE THE WRITE SENDS NOTHING, to a stream that would take it whole.
	gone, end := context.WithCancel(t.Context())
	end()

	took := &takingStream{}
	if stream, err := writeRequest(gone, took, theInstance, guestcheckout.RequestRestartAgent); err == nil ||
		stream != nil || took.written != 0 || !took.closed {
		t.Fatalf("an asker gone already sent %d bytes (%v, %v, closed %t)", took.written, stream, err, took.closed)
	}
}

// takingStream takes every write whole, counting it, and says whether it was closed.
type takingStream struct {
	written int
	closed  bool
}

func (s *takingStream) Read([]byte) (int, error) { return 0, io.EOF }

func (s *takingStream) Write(p []byte) (int, error) {
	s.written += len(p)

	return len(p), nil
}

func (s *takingStream) Close() error {
	s.closed = true

	return nil
}
