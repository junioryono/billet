package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// checkoutProvider is a backend that reads a workspace's checkout: DestroySaved answers
// saved (nil, the instance gone) or the error a test sets, and OpenCheckoutReport hands
// back one end of a pipe.
type checkoutProvider struct {
	*fakeProvider

	saved error
	// requested answers a stop asked and not proved, and stoppedThen a stop proved
	// followed by a failure of what came after it.
	requested   bool
	stoppedThen error
	// gate, when set, holds each DestroySaved until it is closed, and inside counts those
	// under way at once, the most in max.
	gate        chan struct{}
	mu          sync.Mutex
	inside, max int
	finished    []string
	// finishFails is how many FinishSaved calls still to come fail.
	finishFails int
	openErr     error
	destroys    []string
	opened      []string
}

func (p *checkoutProvider) OpenCheckoutReport(_ context.Context, instance string) (io.ReadWriteCloser, error) {
	p.opened = append(p.opened, instance)

	if p.openErr != nil {
		return nil, p.openErr
	}

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

func (p *checkoutProvider) DestroySaved(_ context.Context, instance string) (provider.Teardown, error) {
	p.mu.Lock()
	p.destroys = append(p.destroys, instance)
	p.inside++
	p.max = max(p.max, p.inside)
	gate := p.gate
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.inside--
		p.mu.Unlock()
	}()

	if gate != nil {
		<-gate
	}

	if p.saved != nil {
		return provider.TeardownRequested, p.saved
	}

	if p.requested {
		return provider.TeardownRequested, nil
	}

	if p.stoppedThen != nil {
		delete(p.live, instance)

		return provider.TeardownStopped, p.stoppedThen
	}

	delete(p.live, instance)

	return provider.TeardownStopped, nil
}

// FinishSaved records what it finished, and tears it down as the fake does.
func (p *checkoutProvider) FinishSaved(ctx context.Context, instance string) error {
	p.mu.Lock()
	p.finished = append(p.finished, instance)

	if p.finishFails > 0 {
		p.finishFails--
		p.mu.Unlock()

		return errors.New("the tap is still there")
	}
	p.mu.Unlock()

	_, err := p.Destroy(ctx, instance)

	return err
}

func removeSaved(t *testing.T, r *Runner, compute string) nodeapi.CommandResult {
	t.Helper()

	return r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker}, false)
}

// A REMOVAL IS CARRIED OUT ONLY ON A SAVED CHECKOUT: unsaved and unread are answered so,
// the VMM left running; anything else the backend cannot tell is no answer at all; and a
// backend that reads no checkout refuses every one.
func TestARemovalIsCarriedOutOnlyOnASavedCheckout(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		saved      error
		requested  bool
		noKeeper   bool
		ok         bool
		stopped    bool
		unsaved    bool
		unread     bool
		stillThere bool
	}{
		"saved":           {ok: true, stopped: true},
		"unsaved":         {saved: fmt.Errorf("guest: %w", provider.ErrCheckoutUnsaved), ok: true, unsaved: true, stillThere: true},
		"unread":          {saved: errors.Join(provider.ErrCheckoutUnread, errors.New("no service")), ok: true, unread: true, stillThere: true},
		"could not tell":  {saved: errors.New("the VMM's pid could not be proved"), stillThere: true},
		"no such backend": {noKeeper: true, ok: true, unread: true, stillThere: true},
		// A STOP ASKED AND NOT PROVED is answered as asked, and remembered as no stop.
		"a stop not proved": {requested: true, ok: true, stillThere: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			cp := &checkoutProvider{fakeProvider: fake, saved: tc.saved, requested: tc.requested}

			var p provider.Provider = cp
			if tc.noKeeper {
				p = fake
			}

			a, host := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}},
				host, &fakeJIT{setID: 7}, p, nil)

			res := removeSaved(t, r, compute)

			if res.OK != tc.ok || res.Workspace.Stopped != tc.stopped || res.Workspace.CheckoutUnsaved != tc.unsaved ||
				res.Workspace.CheckoutUnread != tc.unread {
				t.Fatalf("answered %+v (%s), want ok %v stopped %v unsaved %v unread %v", res.Workspace, res.Error,
					tc.ok, tc.stopped, tc.unsaved, tc.unread)
			}

			if _, there := fake.live[provider.InstanceName(compute)]; there != tc.stillThere || len(fake.destroyed) != 0 {
				t.Fatalf("the VMM is there %v, want %v; plain destroys %v", there, tc.stillThere, fake.destroyed)
			}

			if r.savedStops.has(compute) != tc.stopped {
				t.Fatalf("the stop is remembered %v, want %v", r.savedStops.has(compute), tc.stopped)
			}
		})
	}
}

// A REMOVAL WHOSE ANSWER WAS LOST is answered by the stop this process made; one no
// process of this node made reads its VMM's absence as a checkout nobody can ask.
func TestALostRemovalsAnswerIsTheStopThisProcessMade(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake}
	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}

	r := New(ledger, host, &fakeJIT{setID: 7}, cp, nil)

	if res := removeSaved(t, r, compute); !res.OK || !res.Workspace.Stopped {
		t.Fatalf("the removal answered %+v (%s)", res.Workspace, res.Error)
	}

	if res := removeSaved(t, r, compute); !res.OK || !res.Workspace.Stopped || len(cp.destroys) != 1 {
		t.Fatalf("the removal asked again answered %+v, %d stops; want the stop it made, once", res.Workspace,
			len(cp.destroys))
	}

	next := New(ledger, host, &fakeJIT{setID: 7}, cp, nil)

	if res := removeSaved(t, next, compute); !res.OK || res.Workspace.Stopped || !res.Workspace.CheckoutUnread {
		t.Fatalf("another process asked about a VMM it never stopped answered %+v", res.Workspace)
	}
}

// A CHECKOUT'S STREAM REACHES ONLY A WORKSPACE THIS NODE RUNS, through its backend's report.
func TestACheckoutStreamReachesOnlyAWorkspaceHere(t *testing.T) {
	t.Parallel()

	compute := aWorkspaceCompute()
	golden := aJobLease

	for name, tc := range map[string]struct {
		compute  string
		noKeeper bool
		openErr  error
		want     string
	}{
		"a workspace":          {compute: compute},
		"a golden build":       {compute: golden, want: nodeapi.StreamNotFound},
		"no backend reads one": {compute: compute, noKeeper: true, want: nodeapi.StreamUnavailable},
		"nothing listening": {compute: compute, openErr: fmt.Errorf("x: %w", provider.ErrNoGuestListener),
			want: nodeapi.StreamNoListener},
		"not running yet": {compute: compute, openErr: fmt.Errorf("x: %w", provider.ErrWorkspaceNotRunning),
			want: nodeapi.StreamNotRunning},
		"anything else": {compute: compute, openErr: errors.New("/srv/jail/secret path"),
			want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeProvider{kind: config.ProviderFirecracker}
			cp := &checkoutProvider{fakeProvider: fake, openErr: tc.openErr}

			var p provider.Provider = cp
			if tc.noKeeper {
				p = fake
			}

			a, host := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{
				compute: workspace.KindWorkspace, golden: workspace.KindGoldenBuild,
			}}, host, &fakeJIT{setID: 7}, p, nil)

			stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceCheckout,
				Compute: tc.compute})

			if tc.want == "" {
				if err != nil {
					t.Fatalf("a workspace's checkout was refused: %v", err)
				}

				_ = stream.Close()

				if len(cp.opened) != 1 || cp.opened[0] != provider.InstanceName(compute) {
					t.Fatalf("the backend was asked %v", cp.opened)
				}

				return
			}

			if got := refusalCode(t, err); got != tc.want {
				t.Fatalf("refused %s, want %s", got, tc.want)
			}

			// BILLET'S OWN WORDS, never the backend's.
			if strings.Contains(err.Error(), "/srv/jail") {
				t.Fatalf("the refusal quotes the backend: %v", err)
			}

			if tc.compute == golden && len(cp.opened) != 0 {
				t.Fatalf("a golden build's checkout was asked: %v", cp.opened)
			}
		})
	}
}

func aWorkspaceCompute() string {
	_, compute := aWorkspaceVMM()

	return compute
}

// THE STOPS REMEMBERED ARE FORGOTTEN OLDEST FIRST, one at a time, so the one just made is
// never what a full memory forgets.
func TestTheOldestStopRememberedIsForgottenFirst(t *testing.T) {
	t.Parallel()

	var s savedStops

	// ONE ADDED TWICE IS ONE: it takes one place, not two, so a full memory of it and the
	// others forgets nothing.
	s.add("again")
	s.add("again")

	for i := range maxSavedStops - 1 {
		s.add(fmt.Sprintf("filler-%d", i))
	}

	if !s.has("again") || !s.has("filler-0") {
		t.Fatal("a stop added twice took two places")
	}

	s = savedStops{}

	for i := range maxSavedStops + 2 {
		s.add(fmt.Sprintf("compute-%d", i))
	}

	for _, gone := range []string{"compute-0", "compute-1"} {
		if s.has(gone) {
			t.Fatalf("%s is still remembered past the bound", gone)
		}
	}

	for _, kept := range []string{"compute-2", fmt.Sprintf("compute-%d", maxSavedStops+1)} {
		if !s.has(kept) {
			t.Fatalf("%s was forgotten", kept)
		}
	}
}

// A STOP FOLLOWED BY A FAILURE IS STILL A STOP: the removal is asked again, finds no
// instance, and is answered by the stop this process made, never as a checkout unread.
func TestAStopWhoseCleanupFailedIsRemembered(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake, stoppedThen: errors.New("the root disk could not be discarded")}
	a, host := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}},
		host, &fakeJIT{setID: 7}, cp, nil)

	if res := removeSaved(t, r, compute); res.OK {
		t.Fatalf("a stop whose cleanup failed answered %+v, want its failure", res.Workspace)
	}

	if res := removeSaved(t, r, compute); !res.OK || !res.Workspace.Stopped || res.Workspace.CheckoutUnread {
		t.Fatalf("the removal asked again answered %+v (%s), want the stop it made", res.Workspace, res.Error)
	}

	// WHAT FAILED AFTER THE STOP IS FINISHED, by the teardown that never stops a VMM it
	// finds executing, before the stop is answered; its guest is not asked again.
	if !slices.Equal(cp.finished, []string{provider.InstanceName(compute)}) || len(cp.destroys) != 1 {
		t.Fatalf("the removal asked again finished %v and asked %d removals, want its leftovers finished once",
			cp.finished, len(cp.destroys))
	}
}

// TWO ASKS OF ONE REMOVAL ARE CARRIED OUT ONE AFTER THE OTHER: the second waits for the
// first, and is answered by the stop it made, never by a guest asked again.
func TestTwoAsksOfOneRemovalAreOneAfterTheOther(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake, gate: make(chan struct{})}
	a, host := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}},
		host, &fakeJIT{setID: 7}, cp, nil)

	answers := make(chan nodeapi.CommandResult, 2)

	var opened sync.Once

	t.Cleanup(func() { opened.Do(func() { close(cp.gate) }) })

	for range 2 {
		go func() { answers <- removeSaved(t, r, compute) }()
	}

	// THE FIRST IS UNDER WAY, held at its stop, AND THE SECOND WAITS BEHIND IT.
	awaitCondition(t, "the first removal under way and the second waiting", func() bool {
		cp.mu.Lock()
		inside := cp.inside
		cp.mu.Unlock()

		r.savedStops.mu.Lock()
		defer r.savedStops.mu.Unlock()

		return inside == 1 && r.savedStops.waiting == 1
	})

	opened.Do(func() { close(cp.gate) })

	for range 2 {
		if res := <-answers; !res.OK || !res.Workspace.Stopped {
			t.Fatalf("an ask answered %+v (%s), want the stop", res.Workspace, res.Error)
		}
	}

	cp.mu.Lock()
	defer cp.mu.Unlock()

	if cp.max != 1 || len(cp.destroys) != 1 {
		t.Fatalf("%d removals were under way at once, and %d asked; want one", cp.max, len(cp.destroys))
	}
}

// A REMOVAL WAITING FOR ANOTHER STOPS WAITING WHEN ITS ASK ENDS.
func TestAWaitForARemovalUnderWayEndsWithItsAsk(t *testing.T) {
	t.Parallel()

	var s savedStops

	release, err := s.hold(t.Context(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	waited := make(chan error, 1)

	go func() {
		_, err := s.hold(ctx, "c1")
		waited <- err
	}()

	// CANCELLED WHILE IT WAITS, the removal it waits for still under way.
	awaitCondition(t, "the second ask waiting", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		return s.waiting == 1
	})

	cancel()

	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("a wait whose ask ended answered %v", err)
	}

	other, err := s.hold(ctx, "c2")
	if err != nil {
		t.Fatalf("another compute's removal waited on c1's: %v", err)
	}

	other()
}

// A STOP WHOSE CLEANUP STILL FAILS IS NOT ANSWERED: it is asked again until what is left is
// finished.
func TestAStopIsAnsweredOnlyOnceItsCleanupIsFinished(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake, stoppedThen: errors.New("the root disk could not be discarded"),
		finishFails: 1}
	a, host := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}},
		host, &fakeJIT{setID: 7}, cp, nil)

	for ask, want := range []bool{false, false, true} {
		res := removeSaved(t, r, compute)
		if res.OK != want || res.Workspace.Stopped != want {
			t.Fatalf("ask %d answered ok %v stopped %v (%s), want %v", ask+1, res.OK, res.Workspace.Stopped, res.Error, want)
		}
	}

	if len(cp.finished) != 2 {
		t.Fatalf("the cleanup was asked %d times, want twice: once failing, once finishing", len(cp.finished))
	}
}

// A REMOVAL ON A SAVED CHECKOUT LETS GO OF THE COMPUTE'S HOME BEFORE IT SAYS STOPPED, as a
// destroy does, since the plane releases the compute on that answer and sends nothing after
// it (#513); one whose home cannot be let go of is not stopped, and the removal asked again
// finishes the stop it made and lets go of the home then.
func TestARemovalOnASavedCheckoutLetsGoOfItsHome(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake}
	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}

	homes := &recordingHomes{failDetach: map[string]bool{compute: true}}
	records := filepath.Join(t.TempDir(), "homes")
	homes.records = records

	r := New(ledger, host, &fakeJIT{setID: 7}, cp, nil,
		WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records))

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	if res := removeSaved(t, r, compute); res.OK || res.Workspace.Stopped {
		t.Fatalf("a removal whose home could not be let go of answered %+v (%s)", res.Workspace, res.Error)
	}

	// THE HOME WAS ASKED, AND ITS RECORD KEPT, by the first removal itself.
	homes.mu.Lock()
	attempts := homes.attempts
	homes.failDetach = nil
	homes.mu.Unlock()

	if attempts != 1 {
		t.Errorf("the first removal asked the home %d times, want once", attempts)
	}

	if _, found, err := r.readHomeRecord(compute); err != nil || !found {
		t.Fatalf("a home not let go of lost its record (%v)", err)
	}

	if res := removeSaved(t, r, compute); !res.OK || !res.Workspace.Stopped {
		t.Fatalf("the removal asked again answered %+v (%s)", res.Workspace, res.Error)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{compute + "/cephfs"}) {
		t.Errorf("the removal let go of %v, want the compute's home", detached)
	}

	if _, found, err := r.readHomeRecord(compute); err != nil || found {
		t.Errorf("the home's record outlived the removal (%v)", err)
	}
}

// A REMOVAL ASKED OF A PROCESS THAT DID NOT STOP ITS VMM, which is gone, lets go of its
// home on that absence before it answers the checkout unread: the process that stopped it
// and failed its revoke may have ended.
func TestARemovalFindingItsVMMGoneLetsGoOfItsHome(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	cp := &checkoutProvider{fakeProvider: fake}
	a, host := newAllocatorWithHost(t)
	ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}

	homes := &recordingHomes{failDetach: map[string]bool{compute: true}}
	records := filepath.Join(t.TempDir(), "homes")
	homes.records = records

	attach := WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records)
	r := New(ledger, host, &fakeJIT{setID: 7}, cp, nil, attach)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	if res := removeSaved(t, r, compute); res.OK || res.Workspace.Stopped {
		t.Fatalf("a removal whose home could not be let go of answered %+v (%s)", res.Workspace, res.Error)
	}

	homes.mu.Lock()
	homes.failDetach = nil
	homes.mu.Unlock()

	next := New(ledger, host, &fakeJIT{setID: 7}, cp, nil, attach)

	res := removeSaved(t, next, compute)
	if !res.OK || res.Workspace.Stopped || !res.Workspace.CheckoutUnread {
		t.Fatalf("a removal of a VMM gone, asked of another process, answered %+v (%s)", res.Workspace, res.Error)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{compute + "/cephfs"}) {
		t.Errorf("the removal let go of %v, want the compute's home", detached)
	}

	if _, found, err := next.readHomeRecord(compute); err != nil || found {
		t.Errorf("the home's record outlived the removal (%v)", err)
	}
}

// A REMOVAL WHOSE RECORD OF ITS HOME WAS LOST LETS GO OF THE HOME IT NAMES, as a destroy
// does, whether it stops its VMM or finds it gone: the plane releases the compute on
// either answer and asks nothing after it (#513).
func TestARemovalLetsGoOfTheHomeItNamesWhenItsRecordIsLost(t *testing.T) {
	t.Parallel()

	for name, gone := range map[string]bool{"stopped": false, "found gone": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			if gone {
				delete(fake.live, provider.InstanceName(compute))
			}

			cp := &checkoutProvider{fakeProvider: fake}
			a, host := newAllocatorWithHost(t)
			ledger := workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}

			homes := &recordingHomes{}
			records := filepath.Join(t.TempDir(), "homes")
			homes.records = records

			r := New(ledger, host, &fakeJIT{setID: 7}, cp, nil,
				WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records))

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved,
				nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker, Home: &nodeapi.HomeDelivery{
					Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
				}}, false)
			if !res.OK || res.Workspace.Stopped == gone || res.Workspace.CheckoutUnread != gone {
				t.Fatalf("the removal answered %+v (%s)", res.Workspace, res.Error)
			}

			if _, detached := homes.seen(); !slices.Equal(detached, []string{compute + "/cephfs"}) {
				t.Errorf("the removal let go of %v, want the home it names", detached)
			}

			homes.mu.Lock()
			owners := slices.Clone(homes.owners)
			homes.mu.Unlock()

			if !slices.Equal(owners, []agentauth.Owner{{Org: 42, User: 7}}) {
				t.Errorf("the home let go of was %v's, want the named owner's", owners)
			}
		})
	}
}
