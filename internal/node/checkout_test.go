package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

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
	p.destroys = append(p.destroys, instance)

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

	// WHAT FAILED AFTER THE STOP IS FINISHED by a teardown of no instance, before the stop
	// is answered.
	if len(fake.destroyed) != 1 || fake.destroyed[0] != provider.InstanceName(compute) {
		t.Fatalf("the removal asked again tore down %v, want its instance's leftovers once", fake.destroyed)
	}
}
