package e2e

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	sessions "github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
)

// A SIGN-IN SAVED FROM ONE SESSION IS PRESENT IN THE NEXT, ON ANOTHER HOST (#1023's
// done-when, over the real plane, wire and two nodes): a persisting session's profile is
// saved by its node, sealed and kept by the plane, and restored byte for byte by a session
// on the other node, whose own spool never held it; the second session runs with the
// identity the first pinned, learning nothing; a second persisting session is refused
// while the first holds the context, and one started mid-save is told to wait.
func TestASignInSavedFromOneSessionIsPresentInTheNextOnAnotherHost(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	contexts := filepath.Join(t.TempDir(), "contexts")
	gate := &gatedProvider{}

	s := newStack(t, browserStackOpts(host, gate, withConfigure(func(c *config.Config) {
		c.Server.Browsers = &config.BrowsersConfig{
			GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
			Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: contexts}},
		}
	}))...)
	stop := s.run(t)
	defer stop()

	deployment := s.assembled.ctl.Deployment()

	if _, _, _, err := app.MintSealingKey(t.Context(), s.alloc, s.dir, deployment, "e2e"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	buildBrowserGolden(t, s)

	// A SECOND HOST, the simulated backend's own on the same simulated machine, which its
	// goldens are shared through.
	second, err := simulated.New(deployment, simulated.OnHost(host), simulated.WithLogger(testLogger(t)))
	if err != nil {
		t.Fatalf("simulated.New: %v", err)
	}

	const hostB = "e2e-host-b"

	gateB := &gatedProvider{Provider: second}

	// EACH NODE LISTS WHAT RUNS ON IT: an instance whose compute the ledger places on the other
	// node is not this one's.
	on := func(node string) func(context.Context, string) (bool, error) {
		return func(ctx context.Context, name string) (bool, error) {
			id, ok := provider.LeaseOf(name)
			if !ok {
				return false, nil
			}

			// ONE THAT IS NO COMPUTE AT ALL (a job's runner) IS THIS NODE'S; a ledger that cannot
			// say fails the listing.
			cmp, err := s.alloc.WorkspaceCompute(ctx, id)

			switch {
			case errors.Is(err, alloc.ErrComputeNotFound):
				return false, nil
			case err != nil:
				return false, err
			}

			return cmp.Node != node, nil
		}
	}

	gate.listOnly(on("e2e-host"))
	gateB.listOnly(on(hostB))

	b := startNodeLoop(t, testLogger(t), s.wireAddr, nodeProcess{host: hostB, deployment: deployment,
		provider: gateB, kind: config.ProviderSimulated, hurry: s.hurry})

	waitUntil(t, hostB+" to register running browser sessions", func() bool {
		nodes, err := s.alloc.WorkspaceNodes(t.Context())
		if err != nil {
			t.Fatalf("WorkspaceNodes: %v", err)
		}

		for _, n := range nodes {
			if n.Name == hostB && n.Browsers {
				return true
			}
		}

		return false
	})

	application := anApplication(t, s)

	chosen, err := browserctl.ContextIdentity(nil)
	if err != nil {
		t.Fatalf("ContextIdentity: %v", err)
	}

	c, err := s.alloc.CreateBrowserContext(t.Context(), alloc.BrowserContextRequest{ApplicationID: application.ID,
		ExternalID: "end-user-1", Chosen: chosen})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	browsers := s.scheduler.Browsers()

	first, err := browsers.Start(t.Context(), browserctl.StartRequest{ApplicationID: application.ID,
		ContextID: c.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start the persisting session: %v", err)
	}

	first = awaitSession(t, s, first.ID, sessions.StateRunning)

	// ONE WRITER: a second persisting session is refused while the first holds the context.
	if _, err := browsers.Start(t.Context(), browserctl.StartRequest{ApplicationID: application.ID, ContextID: c.ID,
		Persist: true}); !errors.Is(err, alloc.ErrContextLocked) {
		t.Fatalf("a second persisting session = %v, want ErrContextLocked", err)
	}

	// ITS SAVE HELD AT THE HOST'S TEARDOWN, so a start mid-save is seen.
	vmm := provider.InstanceName(first.ComputeID)

	// WHAT THE LEDGER SAID AS THE TEARDOWN BEGAN, read inside it before it waits.
	var (
		atEntry   sync.Mutex
		readyThen string
		readErr   error
	)

	var entries int

	onEnter := func() {
		atEntry.Lock()
		defer atEntry.Unlock()

		// THE FIRST ENTRY ONLY, its ledger read under the lock: a later one, on either host,
		// would hide what held at the first.
		entries++
		if entries == 1 {
			v, err := s.alloc.BrowserContext(context.WithoutCancel(t.Context()), c.ID)
			readyThen, readErr = v.Context.ReadyVersion, err
		}
	}

	enteredA, releaseA := gate.holdDestroysOf(vmm, onEnter)
	enteredB, releaseB := gateB.holdDestroysOf(vmm, onEnter)
	release := func() { releaseA(); releaseB() }
	// RELEASED BEFORE THE STACK STOPS on every path, a failure's included: a held destroy
	// would keep the deferred stop waiting.
	defer release()

	// ITS SAVE HELD AT THE ENGINE, so the start below is made while the version is saving.
	saving, releaseSave := engines.of(first.ID).holdSave()
	defer releaseSave()

	if err := browsers.Release(t.Context(), first.ID, sessions.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	select {
	case <-saving:
	case <-time.After(time.Minute):
		t.Fatal("the save never reached the engine")
	}

	if v, err := s.alloc.BrowserContext(t.Context(), c.ID); err != nil || v.Newest == nil ||
		v.Newest.State != sessions.VersionSaving {
		t.Fatalf("with its save held the context reads %+v, %v; want a version saving", v.Newest, err)
	}

	if _, err := browsers.Start(t.Context(), browserctl.StartRequest{ApplicationID: application.ID, ContextID: c.ID,
		Persist: true}); !errors.Is(err, alloc.ErrContextNotReady) {
		t.Fatalf("a persisting session mid-save = %v, want ErrContextNotReady", err)
	}

	releaseSave()

	// THE SAVE IS READY BEFORE ITS VMM'S TEARDOWN BEGINS: the teardown is held as it enters,
	// and the version must already be READY then.
	select {
	case <-enteredA:
	case <-enteredB:
	case <-time.After(time.Minute):
		t.Fatal("no host's teardown began after the release")
	}

	atEntry.Lock()
	ready, err := readyThen, readErr
	atEntry.Unlock()

	if err != nil || ready == "" {
		t.Fatalf("the VMM's teardown began with its context's READY version %q (%v); want its save READY first",
			ready, err)
	}

	release()

	awaitSession(t, s, first.ID, sessions.StateReleased)

	view, err := s.alloc.BrowserContext(t.Context(), c.ID)
	if err != nil {
		t.Fatalf("BrowserContext: %v", err)
	}

	if view.Status != sessions.StatusReady || view.Context.Pinned == "" {
		t.Fatalf("after its save the context reads %s, pinned %q", view.Status, view.Context.Pinned)
	}

	// THE NEXT SESSION ON THE OTHER HOST: the one the first ran on stops taking work.
	firstCompute, err := s.alloc.WorkspaceCompute(t.Context(), first.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if firstCompute.Node == hostB {
		b.stop()
	} else {
		s.stopNode()
	}

	next, err := browsers.Start(t.Context(), browserctl.StartRequest{ApplicationID: application.ID, ContextID: c.ID})
	if err != nil {
		t.Fatalf("Start from the saved context: %v", err)
	}

	next = awaitSession(t, s, next.ID, sessions.StateRunning)

	nextCompute, err := s.alloc.WorkspaceCompute(t.Context(), next.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if nextCompute.Node == firstCompute.Node {
		t.Fatalf("the next session ran on %s, the first's host", nextCompute.Node)
	}

	saved, restored := engines.of(first.ID), engines.of(next.ID)

	saved.mu.Lock()
	pack := bytes.Clone(saved.pack)
	saved.mu.Unlock()

	restored.mu.Lock()
	got, learned, identity := bytes.Clone(restored.restored), restored.learned, restored.identity
	restored.mu.Unlock()

	if !bytes.Equal(got, pack) {
		t.Errorf("the next session restored %d bytes, want the %d the first saved", len(got), len(pack))
	}

	pinned, err := guestbrowser.DecodeIdentity([]byte(view.Context.Pinned))
	if err != nil {
		t.Fatalf("the pinned identity: %v", err)
	}

	if learned || identity.Chrome != pinned.Chrome || !guestbrowser.SameChoices(identity, pinned) ||
		next.FromVersion != view.Context.ReadyVersion {
		t.Errorf("the next session started learning %v from %q with %+v, want the pinned identity from %q", learned,
			next.FromVersion, identity, view.Context.ReadyVersion)
	}
}
