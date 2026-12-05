package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// launchingHost is a backend that runs workspaces and records every launch it is
// asked for; the rest of the capability is never reached here.
type launchingHost struct {
	*fakeProvider

	mu       sync.Mutex
	launched []provider.Spec
	// tearsDown ends a launch of an instance that is there and not running, as the
	// firecracker provider does on proof, and answers its error.
	tearsDown bool
	// held and heldErr are what CheckoutMayHoldData answers, and askedHeld the volumes
	// it was asked about.
	held      bool
	heldErr   error
	askedHeld []string
	// launchErr fails every launch, leaving no instance.
	launchErr error
}

func (h *launchingHost) CheckoutMayHoldData(_ context.Context, volume string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.askedHeld = append(h.askedHeld, volume)

	return h.held, h.heldErr
}

var errUnused = errors.New("not reached by these tests")

func (h *launchingHost) WorkspaceReady(context.Context) error { return nil }

func (h *launchingHost) LaunchWorkspace(
	_ context.Context, spec provider.Spec, _ string, _ provider.SnapshotEvidence,
) (*provider.Instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.launched = append(h.launched, spec)

	// A LAUNCH THAT FAILS, leaving no instance, as one whose restore was refused does.
	if h.launchErr != nil {
		return nil, h.launchErr
	}

	if inst, ok := h.live[spec.Name]; ok && !inst.Running && h.tearsDown {
		delete(h.live, spec.Name)

		return nil, errors.New("it was not executing, and was torn down")
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

func (h *launchingHost) specs() []provider.Spec {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.launched)
}

func (h *launchingHost) SuspendWorkspace(context.Context, provider.SuspendRequest) (provider.GenerationEvidence,
	provider.Teardown, error,
) {
	return provider.GenerationEvidence{}, provider.TeardownRequested, errUnused
}

func (h *launchingHost) ResumeWorkspace(context.Context, provider.Spec, provider.GenerationEvidence,
	provider.GenerationSealer,
) (*provider.Instance, error) {
	return nil, errUnused
}

// forkingHost is a launchingHost that takes views and forks, and does not suspend; calls
// records which of its forking methods ran, in order.
type forkingHost struct {
	*launchingHost

	calls *[]string
	// refuse, when set, is what TakeView and ForkCheckout answer in place of errUnused.
	refuse error
	// store is the store this host says it is on.
	store string
}

func (h forkingHost) StoreID(context.Context) (string, error) { return h.store, nil }

func (h forkingHost) answer() error {
	if h.refuse != nil {
		return h.refuse
	}

	return errUnused
}

func (h forkingHost) record(method string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	*h.calls = append(*h.calls, method)
}

func (h forkingHost) TakeView(context.Context, string, string, string) (string, error) {
	h.record("TakeView")

	return "", h.answer()
}

func (h forkingHost) ReleaseView(context.Context, provider.CheckoutView) error {
	h.record("ReleaseView")

	return errUnused
}

func (h forkingHost) ForkCheckout(context.Context, string, provider.CheckoutView, string) error {
	h.record("ForkCheckout")

	return h.answer()
}

func (h *launchingHost) DiscardWorkspace(context.Context, string, string, []string) error {
	return errUnused
}

// suspendingHost is a launchingHost that suspends, its resumed forks released as
// released says.
type suspendingHost struct {
	*launchingHost

	released bool
	resumed  int
	// resumedSecrets and resumedTokenUnsupported are what a resume's instance says.
	resumedSecrets          provider.SecretsOutcome
	resumedTokenUnsupported bool
}

func (h *suspendingHost) TakeView(context.Context, string, string, string) (string, error) {
	return "", errUnused
}

func (h *suspendingHost) ReleaseView(context.Context, provider.CheckoutView) error { return errUnused }

func (h *suspendingHost) ForkCheckout(context.Context, string, provider.CheckoutView, string) error {
	return errUnused
}

func (h *suspendingHost) RestoredReleased(context.Context, string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.released, nil
}

func (h *suspendingHost) ResumeWorkspace(_ context.Context, spec provider.Spec, _ provider.GenerationEvidence,
	_ provider.GenerationSealer,
) (*provider.Instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.resumed++

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true, Secrets: h.resumedSecrets,
		TokenUnsupported: h.resumedTokenUnsupported}, nil
}

// aLaunch is a workspace's launch command naming its network.
func aLaunch() nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{
		Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Workspace: strings.Repeat("c", workspace.IDLength), Volume: "workspace-" + strings.Repeat("c", workspace.IDLength),
		Image: "golden", VCPU: 2, Memory: config.GiB, Snapshot: "gold-1", Golden: &nodeapi.SnapshotEvidence{},
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000},
			Previews: []nodeapi.PreviewURL{{Port: 3000, URL: "https://p3000-ws.previews.example"}}},
	}
}

func launchingRunner(t *testing.T, live map[string]*provider.Instance) (*Runner, *launchingHost) {
	t.Helper()

	if live == nil {
		live = map[string]*provider.Instance{}
	}

	host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: live}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// A WORKSPACE IS STARTED WITH ITS NETWORK OR NOT AT ALL (#976): the list compiled into
// the spec's policy, listed, and the preview ports beside it; a command naming none, or
// a list that does not compile, starts nothing and says so.
func TestAWorkspaceIsStartedWithItsNetworkOrNotAtAll(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), provider.WorkspaceDeliveries{}, nil, &out); err != nil {
		t.Fatalf("workspaceLaunch: %v", err)
	}

	specs := host.specs()
	if len(specs) != 1 {
		t.Fatalf("the backend was asked for %d launches, want 1", len(specs))
	}

	spec := specs[0]
	if !spec.Egress.Listed() || !spec.Egress.AllowsName("registry.npmjs.org") || spec.Egress.AllowsName("evil.example") {
		t.Errorf("the spec's egress is not the workspace's list: listed %t", spec.Egress.Listed())
	}

	if spec.Workspace == nil || !slices.Equal(spec.Workspace.PreviewPorts, []uint16{3000}) {
		t.Errorf("the spec's preview ports are %+v, want [3000]", spec.Workspace)
	}

	// AND ITS PREVIEWS' URLS, which its guest is told.
	if spec.Workspace == nil || !slices.Equal(spec.Workspace.PreviewURLs,
		[]provider.PreviewURL{{Port: 3000, URL: "https://p3000-ws.previews.example"}}) {
		t.Errorf("the spec's preview URLs are %+v, want the command's", spec.Workspace)
	}

	for name, change := range map[string]func(*nodeapi.WorkspaceCommand){
		"no network":         func(c *nodeapi.WorkspaceCommand) { c.Network = nil },
		"an unread entry":    func(c *nodeapi.WorkspaceCommand) { c.Network.Allow = []string{"not a name!"} },
		"a port named twice": func(c *nodeapi.WorkspaceCommand) { c.Network.PreviewPorts = []uint16{3000, 3000} },
		"a URL that is no origin": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Previews = []nodeapi.PreviewURL{{Port: 3000, URL: "https://a.example/$(id)"}}
		},
		"a URL of no preview port": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Previews = []nodeapi.PreviewURL{{Port: 22, URL: "https://a.example"}}
		},
	} {
		r, host := launchingRunner(t, nil)

		cmd := aLaunch()
		change(&cmd)

		var out nodeapi.WorkspaceResult
		if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, provider.WorkspaceDeliveries{}, nil, &out); err == nil {
			t.Errorf("%s: the launch succeeded", name)
		}

		if !out.NothingStarted || len(host.specs()) != 0 {
			t.Errorf("%s: nothing started %t, launches %d; want nothing asked of the backend", name,
				out.NothingStarted, len(host.specs()))
		}
	}
}

// A LAUNCH OF A WORKSPACE THAT ALREADY RUNS IS STILL ASKED OF THE BACKEND, which finishes
// what an earlier one did not (its checkout, #976), rather than answered started.
func TestALaunchOfARunningWorkspaceIsAskedToFinish(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	r, host := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}})

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, provider.WorkspaceDeliveries{}, nil, &out); err != nil {
		t.Fatalf("workspaceLaunch: %v", err)
	}

	if len(host.specs()) != 1 {
		t.Fatalf("a running workspace's launch asked the backend %d times, want once", len(host.specs()))
	}
}

// A LAUNCH OF A WORKSPACE THERE AND NOT RUNNING IS THE BACKEND'S TO RECONCILE, never
// refused before it: the backend tears it down on proof, and only then is nothing
// started said, from a Find that no longer finds it.
func TestALaunchOfAStoppedWorkspaceIsReconciledByTheBackend(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	r, host := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name}})
	host.tearsDown = true

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, provider.WorkspaceDeliveries{}, nil, &out); err == nil {
		t.Fatal("the launch of a stopped workspace succeeded")
	}

	if len(host.specs()) != 1 {
		t.Fatalf("a stopped workspace's launch asked the backend %d times, want once", len(host.specs()))
	}

	if !out.NothingStarted {
		t.Error("the backend tore the stopped workspace down and nothing started was not said")
	}
}

// A FAILED START THAT LEFT NO INSTANCE IS NOTHING STARTED ONLY ON THE CHECKOUT'S PROOF
// THAT NO GUEST WAS EVER GIVEN IT: one that may hold a guest's writes is stopped (its
// compute gone, its checkout kept), and one that cannot be read is neither, so the plane
// never destroys a workspace whose checkout a lost answer hid. The same answer holds for
// a refusal before the backend is asked, after a teardown left nothing.
func TestAFailedStartSaysNothingStartedOnlyOnTheCheckoutsProof(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                  string
		held                  bool
		heldErr               error
		early                 bool
		noVolume              bool
		wantNothing, wantGone bool
	}{
		{name: "never given to a guest", wantNothing: true},
		{name: "may hold data", held: true, wantGone: true},
		{name: "could not tell", heldErr: errors.New("the store did not answer")},
		{name: "refused before the backend, may hold data", held: true, early: true, wantGone: true},
		{name: "refused before the backend, never given", early: true, wantNothing: true},
		{name: "no volume named", early: true, noVolume: true, held: true, wantNothing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmd := aLaunch()
			name := provider.InstanceName(cmd.Compute)

			live := map[string]*provider.Instance{name: {ID: name, Name: name}}
			if tc.early {
				live = nil
				cmd.Golden = nil
			}

			if tc.noVolume {
				cmd.Volume = ""
			}

			r, host := launchingRunner(t, live)
			host.tearsDown, host.held, host.heldErr = true, tc.held, tc.heldErr

			var out nodeapi.WorkspaceResult
			if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, provider.WorkspaceDeliveries{}, nil, &out); err == nil {
				t.Fatal("the failed start succeeded")
			}

			if out.NothingStarted != tc.wantNothing || out.Stopped != tc.wantGone {
				t.Errorf("nothing started %t and stopped %t, want %t and %t", out.NothingStarted, out.Stopped,
					tc.wantNothing, tc.wantGone)
			}

			host.mu.Lock()
			asked := slices.Clone(host.askedHeld)
			host.mu.Unlock()

			want := []string{cmd.Volume}
			if tc.noVolume {
				want = nil
			}

			if !slices.Equal(asked, want) {
				t.Errorf("the backend was asked about the checkouts %q, want %q", asked, want)
			}
		})
	}
}

// A WORKSPACE START ON A NODE OF ANOTHER BACKEND IS ANSWERED NEITHER: that backend cannot
// say what the one the command names left, its checkout included; another start still
// proves nothing started.
func TestAStartForAnotherBackendIsAnsweredNeither(t *testing.T) {
	t.Parallel()

	r, _ := launchingRunner(t, nil)

	for kind, want := range map[nodeapi.CommandKind]bool{
		nodeapi.CommandWorkspaceLaunch: false,
		nodeapi.CommandWorkspaceFork:   false,
		nodeapi.CommandWorkspaceResume: false,
		nodeapi.CommandGoldenBuild:     true,
	} {
		cmd := aLaunch()
		cmd.Provider = config.ProviderDocker

		res := r.WorkspaceCommand(t.Context(), kind, cmd, false)
		if res.OK || res.Workspace == nil || res.Workspace.NothingStarted != want || res.Workspace.Stopped {
			t.Errorf("%s for another backend = %+v, want nothing started %t", kind, res.Workspace, want)
		}
	}
}

// aDelivered is a repository token's delivery for aLaunch's repository.
func aDelivered() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryRepositoryToken, Repository: "acme/web",
		Token: nodeapi.NewCredential("ghs_delivered"), ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second)}
}

// A DELIVERY THIS NODE DOES NOT DEFINE, OR NOT WHOLE (each is delivered only to a fork
// recorded proved unique and released, #938): a start naming one is refused when the
// command is taken, the launch, the fork and a resume of a compute already running
// alike, before the backend is asked anything and before any answer a start gives
// itself, and the refusal quotes no token.
func TestADeliveryIsRefusedBeforeAnyStartAnswers(t *testing.T) {
	t.Parallel()

	unknown := aDelivered()
	unknown.Kind = "model-credential"
	another := aDelivered()
	another.Repository = "acme/other"
	unprintable := aDelivered()
	unprintable.Token = nodeapi.NewCredential("ghs delivered")
	buildToken := aDelivered()
	buildToken.Kind = nodeapi.DeliveryGoldenBuildToken

	for why, deliveries := range map[string][]nodeapi.WorkspaceDelivery{
		"a kind nothing defines":         {unknown},
		"another repository's token":     {another},
		"a token git could not be given": {unprintable},
		"two tokens":                     {aDelivered(), aDelivered()},
		"a golden build's token":         {buildToken},
	} {
		cmd := aLaunch()
		cmd.Repository = "acme/web"
		name := provider.InstanceName(cmd.Compute)
		cmd.Deliveries = deliveries

		// A DRAINING NODE REFUSES IT THE SAME WAY, before it looks for what is there: an
		// absent instance would otherwise answer the start as one that started nothing.
		for _, draining := range []bool{false, true} {
			for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork,
				nodeapi.CommandWorkspaceResume} {
				live := map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}
				if draining {
					live = nil
				}

				r, host := launchingRunner(t, live)

				res := r.WorkspaceCommand(t.Context(), kind, cmd, draining)
				if res.OK || !strings.Contains(res.Error, "deliver") || res.Workspace == nil ||
					res.Workspace.NothingStarted || res.Workspace.Stopped || !res.Workspace.NotAttempted {
					t.Errorf("%s naming %s, draining %t = %+v (%s), want it refused, answered not attempted", kind,
						why, draining, res.Workspace, res.Error)
				}

				if strings.Contains(res.Error, "ghs") {
					t.Errorf("%s naming %s quoted the token: %s", kind, why, res.Error)
				}

				if len(host.specs()) != 0 {
					t.Errorf("%s naming %s asked the backend %d times", kind, why, len(host.specs()))
				}
			}
		}
	}
}

// A WORKSPACE'S TOKEN REACHES ITS BACKEND WITH ITS START, AS THE GUEST'S DOCUMENT CARRIES
// IT (#1001), and a delivery to anything but a workspace's start is refused unasked.
func TestATokenReachesTheBackendWithTheStart(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Repository = "acme/web"
	// CAPTURED ONCE, so the expiry compared is the one sent.
	want := aDelivered()
	cmd.Deliveries = []nodeapi.WorkspaceDelivery{want}

	r, host := launchingRunner(t, nil)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
		t.Fatalf("a launch with a token = %+v (%s)", res.Workspace, res.Error)
	}

	specs := host.specs()
	if len(specs) != 1 || specs[0].Workspace == nil || specs[0].Workspace.Deliveries.RepositoryToken == nil {
		t.Fatalf("the backend was asked %d starts, and the token reached none of them", len(specs))
	}

	got := *specs[0].Workspace.Deliveries.RepositoryToken

	if got.Repository != "acme/web" || got.Token.Reveal() != "ghs_delivered" || !got.Expiration.Equal(want.ExpiresAt) {
		t.Errorf("the backend was given %s", got)
	}

	// THE ONE CONVERSION IS THE GUEST'S DOCUMENT, WHOLE: what the backend merges reads back.
	doc, err := got.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	if back, err := agentauth.ParseRepositoryToken(doc); err != nil || back.Token.Reveal() != "ghs_delivered" {
		t.Errorf("the guest would read %s, %v", back, err)
	}

	build := aLaunch()
	build.Deliveries = []nodeapi.WorkspaceDelivery{aDelivered()}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, build, false); res.OK ||
		!strings.Contains(res.Error, "only a workspace's start") {
		t.Errorf("a golden build carrying a token = %+v (%s), want it refused", res.Workspace, res.Error)
	}

	if n := len(host.specs()); n != 1 {
		t.Errorf("a refused golden build asked the backend; %d starts in all", n)
	}
}

// tokenHost is a launching host that also renews a running workspace's token.
type tokenHost struct {
	*launchingHost

	renewed []string
	err     error
}

func (h *tokenHost) UpdateRepositoryToken(_ context.Context, instance, ws string,
	tok agentauth.RepositoryToken,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.renewed = append(h.renewed, instance+" "+ws+" "+tok.Token.Reveal())

	return h.err
}

// A DELIVER RENEWS THE TOKEN THROUGH THE BACKEND, and only one that can (#1001): it is
// answered by the backend's word, and a backend that cannot renew is refused by name.
func TestADeliverRenewsTheTokenThroughTheBackend(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength),
		Workspace: strings.Repeat("c", workspace.IDLength), Repository: "acme/web",
		Provider: config.ProviderFirecracker, Deliveries: []nodeapi.WorkspaceDelivery{aDelivered()}}

	r, host := launchingRunner(t, nil)

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, true); res.OK ||
		!strings.Contains(res.Error, "cannot renew") {
		t.Errorf("a deliver to a backend that cannot renew = %+v (%s), want it refused", res.Workspace, res.Error)
	}

	renewing := &tokenHost{launchingHost: host}
	a, node := newAllocatorWithHost(t)
	r = New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, renewing, nil)

	// ON A DRAINING NODE TOO: a renewal starts nothing.
	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, true); !res.OK {
		t.Fatalf("a deliver = %+v (%s)", res.Workspace, res.Error)
	}

	if want := provider.InstanceName(cmd.Compute) + " " + cmd.Workspace + " ghs_delivered"; len(renewing.renewed) != 1 ||
		renewing.renewed[0] != want {
		t.Errorf("the backend renewed %q, want %q", renewing.renewed, want)
	}

	renewing.err = errors.New("whether it took its repository token could not be told")

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, false); res.OK ||
		!strings.Contains(res.Error, "could not be told") {
		t.Errorf("a deliver the backend could not prove = %+v (%s), want its error", res.Workspace, res.Error)
	}

	// A DELIVER NAMING NO WORKSPACE IS REFUSED BEFORE THE BACKEND IS ASKED: the backend
	// holds the name against its own record of the instance.
	asked := len(renewing.renewed)
	nameless := cmd
	nameless.Workspace = ""

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, nameless, false); res.OK ||
		!strings.Contains(res.Error, "the deliver's workspace") || len(renewing.renewed) != asked {
		t.Errorf("a deliver naming no workspace = %+v (%s), %d renewals", res.Workspace, res.Error,
			len(renewing.renewed)-asked)
	}

	empty := cmd
	empty.Deliveries = nil

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, empty, false); res.OK ||
		!strings.Contains(res.Error, "nothing to deliver") {
		t.Errorf("a deliver of nothing = %+v (%s), want it refused", res.Workspace, res.Error)
	}
}

// A BACKEND THAT NEITHER SUSPENDS NOR FORKS IS ASKED NO SUSPEND, RESUME, VIEW OR FORK
// (#1070, #1150): each is refused, a resume and a fork as not attempted, and a fork
// restores nothing.
func TestABackendThatDoesNotSuspendIsAskedNothingOfIt(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)

	if _, forks := any(host).(provider.WorkspaceForker); forks {
		t.Fatal("the test's host forks; it must not")
	}

	cmd := aLaunch()
	cmd.Generation, cmd.View, cmd.ViewSnap, cmd.Branch = strings.Repeat("d", workspace.IDLength),
		strings.Repeat("e", workspace.IDLength), "snap", "billet/fork"
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume,
		nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView, nodeapi.CommandWorkspaceFork} {
		res := r.WorkspaceCommand(t.Context(), kind, cmd, false)
		if res.OK || !strings.Contains(res.Error, "cannot") {
			t.Errorf("%s on a backend that does not suspend = %+v (%s), want it refused", kind, res.Workspace,
				res.Error)
		}

		starts := kind == nodeapi.CommandWorkspaceResume || kind == nodeapi.CommandWorkspaceFork
		if starts && (res.Workspace == nil || !res.Workspace.NotAttempted) {
			t.Errorf("%s on a backend that does not suspend = %+v, want it not attempted", kind, res.Workspace)
		}
	}

	if specs := host.specs(); len(specs) != 0 {
		t.Errorf("a refused fork restored %d VMMs", len(specs))
	}
}

// A RESUME ASKED AGAIN IS STARTED ONLY ONCE ITS FORK WAS RELEASED (#938, #1070): a VMM
// that runs and is not yet released is neither started nor absent, and is not resumed
// a second time either.
func TestAResumeAskedAgainIsStartedOnlyOnceReleased(t *testing.T) {
	t.Parallel()

	cmd := withGenerationKey(aLaunch())
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
	name := provider.InstanceName(cmd.Compute)

	for _, released := range []bool{false, true} {
		live := map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}
		host := &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: live}}, released: released}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil, WithGenerationSealers(fakeGenerationSealers))

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false)
		if res.OK != released {
			t.Errorf("a resume found running, released %t: OK %t (%s), want %t", released, res.OK, res.Error, released)
		}

		if host.resumed != 0 {
			t.Errorf("a resume found running, released %t, was resumed again", released)
		}

		if !released && (res.Workspace == nil || res.Workspace.NothingStarted || res.Workspace.NotAttempted) {
			t.Errorf("a resume found running and not released answered %+v, want neither", res.Workspace)
		}
	}
}

// renewingSuspender is a suspending host that also replaces a running guest's token.
type renewingSuspender struct {
	*suspendingHost

	renewed []string
}

func (h *renewingSuspender) UpdateRepositoryToken(_ context.Context, instance, ws string,
	tok agentauth.RepositoryToken,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.renewed = append(h.renewed, instance+" "+ws+" "+tok.Token.Reveal())

	return nil
}

// A RESUME ASKED AGAIN AND FOUND RUNNING IS ANSWERED ONLY ONCE ITS GUEST HOLDS THE TOKEN
// IT CARRIES (#1001): handed over as a renewal is, never acknowledged unapplied, and a
// backend that cannot hand it over says so rather than answer started.
func TestAResumeAskedAgainHandsOverItsToken(t *testing.T) {
	t.Parallel()

	cmd := withGenerationKey(aLaunch())
	cmd.Repository = "acme/web"
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
	cmd.Deliveries = []nodeapi.WorkspaceDelivery{aDelivered()}
	name := provider.InstanceName(cmd.Compute)

	running := func() *suspendingHost {
		return &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{
				name: {ID: name, Name: name, Running: true},
			}}}, released: true}
	}

	plain := running()
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, plain, nil, WithGenerationSealers(fakeGenerationSealers))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false); res.OK ||
		!strings.Contains(res.Error, "cannot renew") {
		t.Errorf("a resume found running on a backend that cannot hand its token over = %+v (%s), want refused",
			res.Workspace, res.Error)
	}

	renewing := &renewingSuspender{suspendingHost: running()}
	a, node = newAllocatorWithHost(t)
	r = New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, renewing, nil, WithGenerationSealers(fakeGenerationSealers))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false); !res.OK {
		t.Fatalf("a resume found running = %+v (%s)", res.Workspace, res.Error)
	}

	if want := name + " " + cmd.Workspace + " ghs_delivered"; len(renewing.renewed) != 1 || renewing.renewed[0] != want ||
		renewing.resumed != 0 {
		t.Errorf("the resume found running handed over %q and resumed %d times, want %q once and none",
			renewing.renewed, renewing.resumed, want)
	}
}

// A FIND ANSWERS A RESTORED FORK RUNNING ONLY ONCE IT WAS RELEASED, where the backend can
// say (#938, #1070): the plane finishes a resume whose answer was lost on this answer.
// Not yet released is could-not-tell.
func TestAFindAnswersAForkRunningOnlyOnceReleased(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	for _, released := range []bool{false, true} {
		live := map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}
		host := &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: live}}, released: released}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceFind, cmd, false)
		if res.OK != released || (released && (res.Workspace == nil || !res.Workspace.Running)) {
			t.Errorf("a find of a running fork, released %t = %+v (%s), want answered running only once released",
				released, res.Workspace, res.Error)
		}
	}
}

// A RESUME REFUSED BY A BACKEND THAT DOES NOT SUSPEND claims nothing started only where
// nothing is there: an instance found may be what an earlier process started.
func TestARefusedResumeClaimsNothingStartedOnlyOnAbsence(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
	name := provider.InstanceName(cmd.Compute)

	r, _ := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}})

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false)
	if res.OK || res.Workspace == nil || res.Workspace.NothingStarted || res.Workspace.NotAttempted {
		t.Errorf("a refused resume with its instance there = %+v (%s), want neither", res.Workspace, res.Error)
	}
}

// discardingHost is a launchingHost on a golden store, which records the discards it
// carries out.
type discardingHost struct {
	*launchingHost

	store     string
	storeErr  error
	discarded int
}

func (h *discardingHost) StoreID(context.Context) (string, error) { return h.store, h.storeErr }

func (h *discardingHost) DiscardWorkspace(context.Context, string, string, []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.discarded++

	return nil
}

// A CHECKOUT IS DISCARDED ONLY BY A NODE ON THE STORE IT IS IN (#1085): one that has
// moved to another store, or cannot say which it is on, discards nothing and says so,
// since it would answer the volume gone from its own pool while it survives in the one
// named, and so is a discard naming none, from a plane below the store's wire; one on
// the named store is carried out.
func TestACheckoutIsDiscardedOnlyByANodeOnItsStore(t *testing.T) {
	t.Parallel()

	const here, there = "ceph:fsid/pool-a", "ceph:fsid/pool-b"

	for name, c := range map[string]struct {
		store    string
		storeErr error
		named    string
		discards bool
		says     string
	}{
		"on the named store":     {here, nil, here, true, ""},
		"naming none":            {there, nil, "", false, "names no store"},
		"moved to another store": {there, nil, here, false, "is on store " + there},
		"unable to say":          {"", errors.New("the cluster did not answer"), here, false, "read which store"},
	} {
		host := &discardingHost{launchingHost: &launchingHost{
			fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
		}, store: c.store, storeErr: c.storeErr}

		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		cmd := aLaunch()
		cmd.Store = c.named

		err := r.workspaceDiscard(t.Context(), cmd)

		switch {
		case c.discards && (err != nil || host.discarded != 1):
			t.Errorf("%s: discarded %d times, %v; want once", name, host.discarded, err)
		case !c.discards && (err == nil || !strings.Contains(err.Error(), c.says) || host.discarded != 0):
			t.Errorf("%s: discarded %d times, %v; want none and an error saying %q", name, host.discarded, err, c.says)
		}
	}
}

// A WORKSPACE IS STARTED ONLY ON THE STORE ITS START NAMES (#1085): a node now on another
// store, or that cannot say which it is on, starts nothing, so its checkout is never
// claimed where the ledger does not say it is, and never answers that nothing started:
// an earlier attempt may have attached the checkout. With no instance there, its VMM is
// gone and the checkout kept for recovery.
func TestAWorkspaceIsStartedOnlyOnTheStoreItNames(t *testing.T) {
	t.Parallel()

	const here, there = "ceph:fsid/pool-a", "ceph:fsid/pool-b"

	for name, c := range map[string]struct {
		store    string
		storeErr error
		starts   bool
	}{
		"on the named store":     {here, nil, true},
		"moved to another store": {there, nil, false},
		"unable to say":          {"", errors.New("the cluster did not answer"), false},
	} {
		host := &discardingHost{launchingHost: &launchingHost{
			fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
		}, store: c.store, storeErr: c.storeErr}

		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		cmd := aLaunch()
		cmd.Store = here

		var out nodeapi.WorkspaceResult

		err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, provider.WorkspaceDeliveries{}, nil, &out)

		switch {
		case c.starts && (err != nil || len(host.specs()) != 1):
			t.Errorf("%s: started %d, %v; want one", name, len(host.specs()), err)
		case !c.starts && (err == nil || out.NothingStarted || out.NotAttempted || !out.Stopped ||
			len(host.specs()) != 0):
			t.Errorf("%s: started %d, nothing started %t, not attempted %t, stopped %t, %v; want none, gone with "+
				"its checkout kept", name, len(host.specs()), out.NothingStarted, out.NotAttempted, out.Stopped, err)
		}
	}
}

// A BACKEND THAT FORKS AND DOES NOT SUSPEND IS ASKED VIEWS AND FORKS, AND NO SUSPEND OR
// RESUME (#1150): the two are capabilities apart, each asked of the interface that says it.
func TestABackendThatForksIsAskedForksAndNoSuspend(t *testing.T) {
	t.Parallel()

	host := forkingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}},
		calls: &[]string{}}
	if _, suspends := any(host).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the test's forking host suspends; it must not")
	}

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

	cmd := aLaunch()
	cmd.Generation, cmd.View, cmd.ViewSnap, cmd.Branch = strings.Repeat("d", workspace.IDLength),
		strings.Repeat("e", workspace.IDLength), "snap", "billet/fork"
	cmd.ViewWorkspace = strings.Repeat("f", workspace.IDLength)
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume} {
		if res := r.WorkspaceCommand(t.Context(), kind, cmd, false); res.OK || !strings.Contains(res.Error, "cannot") {
			t.Errorf("%s on a backend that forks and does not suspend = %+v (%s), want it refused", kind,
				res.Workspace, res.Error)
		}
	}

	// ASKED OF THE BACKEND, which answers the stand-in's own error: never refused for want
	// of the capability. A fork restores its VMM, then asks the backend's copy.
	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView,
		nodeapi.CommandWorkspaceFork} {
		if res := r.WorkspaceCommand(t.Context(), kind, cmd, false); strings.Contains(res.Error, "cannot") ||
			!strings.Contains(res.Error, errUnused.Error()) {
			t.Errorf("%s on a backend that forks = %+v (%s), want it asked of the backend", kind, res.Workspace,
				res.Error)
		}
	}

	if specs := host.specs(); len(specs) != 1 {
		t.Errorf("a fork on a backend that forks restored %d VMMs, want one before its copy", len(specs))
	}

	host.mu.Lock()
	calls := slices.Clone(*host.calls)
	host.mu.Unlock()

	if want := []string{"TakeView", "ReleaseView", "ForkCheckout"}; !slices.Equal(calls, want) {
		t.Errorf("the backend was asked %v, want %v", calls, want)
	}
}

// aFork is a fork's command, naming its view whole.
func aFork() nodeapi.WorkspaceCommand {
	cmd := aLaunch()
	cmd.View, cmd.ViewSnap, cmd.ViewWorkspace, cmd.Branch = strings.Repeat("e", workspace.IDLength), "view-snap",
		strings.Repeat("f", workspace.IDLength), "billet/fork"
	cmd.OwnerID = 4242

	return cmd
}

func forkingRunner(t *testing.T, refuse error) (*Runner, forkingHost) {
	t.Helper()

	host := forkingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}},
		calls: &[]string{}, refuse: refuse}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// A FORK IS GIVEN ITS VIEW WITH ITS LAUNCH (#1150), so a backend whose guest copies the
// view puts it before the guest before the guest is told its checkout; and every launch
// carries its owner's GitHub id, which a view is stamped with. A create carries no view.
func TestAForkIsGivenItsViewWithItsLaunch(t *testing.T) {
	t.Parallel()

	r, host := forkingRunner(t, nil)

	r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceFork, aFork(), false)

	create := aLaunch()
	create.OwnerID = 4242
	r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, create, false)

	specs := host.specs()
	if len(specs) != 2 {
		t.Fatalf("restored %d VMMs, want the fork's and the create's", len(specs))
	}

	want := provider.CheckoutFork{View: provider.CheckoutView{ID: strings.Repeat("e", workspace.IDLength),
		Workspace: strings.Repeat("f", workspace.IDLength), Snap: "view-snap"}, Branch: "billet/fork"}
	if fork := specs[0].Workspace.Fork; fork == nil || *fork != want || specs[0].Workspace.OwnerID != 4242 {
		t.Errorf("the fork was launched with %+v and owner %d, want %+v and 4242", fork, specs[0].Workspace.OwnerID,
			want)
	}

	if specs[1].Workspace.Fork != nil || specs[1].Workspace.OwnerID != 4242 {
		t.Errorf("the create was launched with %+v and owner %d, want no view and 4242", specs[1].Workspace.Fork,
			specs[1].Workspace.OwnerID)
	}
}

// A FORK NAMING LESS THAN ITS WHOLE VIEW, OR A BRANCH GIT WOULD NOT TAKE, IS REFUSED BEFORE
// ANYTHING IS RESTORED, and answered as nothing started.
func TestAForkNamingLessThanItsViewIsRefusedBeforeAnythingIsRestored(t *testing.T) {
	t.Parallel()

	for name, spoil := range map[string]func(*nodeapi.WorkspaceCommand){
		"no view":            func(c *nodeapi.WorkspaceCommand) { c.View = "" },
		"no snapshot":        func(c *nodeapi.WorkspaceCommand) { c.ViewSnap = "" },
		"no view workspace":  func(c *nodeapi.WorkspaceCommand) { c.ViewWorkspace = "" },
		"no branch":          func(c *nodeapi.WorkspaceCommand) { c.Branch = "" },
		"a branch git skips": func(c *nodeapi.WorkspaceCommand) { c.Branch = "--upload-pack=x" },
		"a commit":           func(c *nodeapi.WorkspaceCommand) { c.Branch = strings.Repeat("a", 40) },
	} {
		r, host := forkingRunner(t, nil)

		cmd := aFork()
		spoil(&cmd)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceFork, cmd, false)
		if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted || !res.Workspace.NothingStarted {
			t.Errorf("%s: answered %+v (%s), want refused with nothing started", name, res.Workspace, res.Error)
		}

		if specs := host.specs(); len(specs) != 0 {
			t.Errorf("%s: restored %d VMMs before the fork was refused", name, len(specs))
		}
	}
}

// A VIEW OR A FORK THE BACKEND REFUSES FOR GOOD SAYS WHY, one word of the wire's closed
// set, so the plane ends the fork; a reason outside the set is answered as a plain error,
// asked again, and so is any other error.
func TestAForkTheBackendRefusesForGoodSaysWhy(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		refuse error
		want   nodeapi.ForkRefusal
	}{
		"the guest's reason": {refuse: fmt.Errorf("copy: %w", &provider.ForkRefused{Reason: "view_unsafe"}),
			want: "view_unsafe"},
		"the host's reason":        {refuse: &provider.ForkRefused{Reason: "not_same_owner"}, want: "not_same_owner"},
		"a reason outside the set": {refuse: &provider.ForkRefused{Reason: "whatever the guest said"}},
		"any other error":          {refuse: errors.New("the guest did not answer")},
	} {
		for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceFork, nodeapi.CommandWorkspaceView} {
			r, _ := forkingRunner(t, c.refuse)

			res := r.WorkspaceCommand(t.Context(), kind, aFork(), false)
			if res.OK || res.Workspace == nil || res.Workspace.ForkRefused != c.want {
				t.Errorf("%s: a %s answered %+v (%s), want refused for %q", name, kind, res.Workspace, res.Error,
					c.want)
			}
		}
	}
}

// A VIEW IS TAKEN AND RELEASED ONLY IN THE STORE IT NAMES (#1150): a node on another store
// asks its backend nothing and answers an error, so a release is never recorded on the word
// of a store that does not hold the view.
func TestAViewIsTakenAndReleasedOnlyInItsStore(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView} {
		host := forkingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}},
			calls: &[]string{}, store: "site-a"}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		cmd := aFork()
		cmd.Store = "site-b"

		if res := r.WorkspaceCommand(t.Context(), kind, cmd, false); res.OK || !strings.Contains(res.Error, "site-b") {
			t.Errorf("a %s for another store answered %+v (%s), want it refused", kind, res.Workspace, res.Error)
		}

		cmd.Store = "site-a"
		r.WorkspaceCommand(t.Context(), kind, cmd, false)

		host.mu.Lock()
		calls := slices.Clone(*host.calls)
		host.mu.Unlock()

		if len(calls) != 1 {
			t.Errorf("a %s asked the backend %v, want once, for its own store alone", kind, calls)
		}
	}
}

// ONLY A FORK'S START ANSWERS A REFUSAL: a create whose backend answers one says nothing of
// a fork.
func TestOnlyAForksStartAnswersAForkRefusal(t *testing.T) {
	t.Parallel()

	r, host := forkingRunner(t, nil)
	host.launchErr = &provider.ForkRefused{Reason: "view_gone"}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), false)
	if res.OK || res.Workspace == nil || res.Workspace.ForkRefused != "" {
		t.Errorf("a create whose backend refused a fork answered %+v, want no fork's refusal", res.Workspace)
	}

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceFork, aFork(), false)
	if res.OK || res.Workspace == nil || res.Workspace.ForkRefused != "view_gone" {
		t.Errorf("a fork whose backend refused its view answered %+v, want view_gone", res.Workspace)
	}
}

// A FIRST RESUME ANSWERS WHAT BECAME OF ITS TOKEN AND ITS SET, as a launch does (#1380): a
// guest that holds no token, or runs no receiver, is said, never taken as one that took them.
func TestAFirstResumeSaysWhatBecameOfItsTokenAndSet(t *testing.T) {
	t.Parallel()

	cmd := withGenerationKey(aLaunch())
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}

	for _, c := range []struct{ unheld, notReceived bool }{{true, false}, {false, true}, {false, false}} {
		host := &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}},
			resumedTokenUnsupported: c.unheld, resumedSecrets: provider.SecretsOutcome{NotReceived: c.notReceived}}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil, WithGenerationSealers(fakeGenerationSealers))

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false)
		if !res.OK || host.resumed != 1 || res.Workspace == nil || res.Workspace.TokenUnsupported != c.unheld ||
			res.Workspace.SecretsNotReceived != c.notReceived {
			t.Errorf("a first resume whose instance says %+v answered %+v (%s) after %d resumes", c,
				res.Workspace, res.Error, host.resumed)
		}
	}
}

// learningHost is a launchingHost on a node that learns its own address; learned says it has
// learned one.
type learningHost struct {
	*launchingHost

	learned bool
}

func (h learningHost) OwnAddress() (bool, bool) { return true, h.learned }

// A NODE STILL LEARNING ITS OWN ADDRESS STARTS NO WORKSPACE, AND SAYS IT WAS NOT ATTEMPTED (#1511):
// its egress would refuse it, and an answer of nothing started alone would end the workspace's
// create; once it has learned one the same start goes ahead.
func TestANodeStillLearningItsOwnAddressAttemptsNoWorkspace(t *testing.T) {
	t.Parallel()

	for _, learned := range []bool{false, true} {
		host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
			live: map[string]*provider.Instance{}}}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningHost{host, learned}, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), false)

		switch {
		case !learned && (res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
			!res.Workspace.NothingStarted || !strings.Contains(res.Error, "has learned none yet") ||
			len(host.specs()) != 0):
			t.Errorf("a node still learning its address answered %+v (%s) after %d launches", res.Workspace,
				res.Error, len(host.specs()))
		case learned && len(host.specs()) != 1:
			t.Errorf("a node that has learned its address launched %d VMMs (%s), want one", len(host.specs()),
				res.Error)
		}
	}
}

// A NODE STILL LEARNING ITS OWN ADDRESS RESTORES NO STOPPED INSTANCE AND SAYS NOTHING OF IT
// (#1511): the provider would restore it and its egress refuse it, and only could-not-tell is
// true of an instance that is there, so it is asked again.
func TestANodeStillLearningItsOwnAddressRestoresNoStoppedInstance(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)
	host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{name: {ID: name, Name: name}}}, tearsDown: true}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningHost{host, false}, nil)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || res.Workspace == nil || res.Workspace.NotAttempted || res.Workspace.NothingStarted ||
		res.Workspace.Stopped || !strings.Contains(res.Error, "has learned none yet") || len(host.specs()) != 0 {
		t.Errorf("a stopped instance on a node still learning its address answered %+v (%s) after %d launches",
			res.Workspace, res.Error, len(host.specs()))
	}

	// ONCE ONE IS LEARNED, the provider is asked to reconcile it.
	learned := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningHost{host, true}, nil)
	learned.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)

	if len(host.specs()) != 1 {
		t.Errorf("a node that has learned its address asked the provider %d times, want once", len(host.specs()))
	}
}

// refreshingHost is a launchingHost on a node that learns its own address, whose launch ends the
// instance it found and fails restoring it afresh, as the firecracker provider does with a fork
// never released when its egress refuses the new restore; learned is whether it holds one, and
// learns has it learn one during the launch.
type refreshingHost struct {
	*launchingHost

	learned *atomic.Bool
	learns  bool
}

func (h refreshingHost) OwnAddress() (bool, bool) { return true, h.learned.Load() }

func (h refreshingHost) LaunchWorkspace(ctx context.Context, spec provider.Spec, snapshot string,
	golden provider.SnapshotEvidence,
) (*provider.Instance, error) {
	h.mu.Lock()
	delete(h.live, spec.Name)
	h.mu.Unlock()

	if h.learns {
		h.learned.Store(true)
	}

	if _, err := h.launchingHost.LaunchWorkspace(ctx, spec, snapshot, golden); err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("restore %s afresh: %w", spec.Name, errors.New("egress refused"))
}

// A START A NODE STILL LEARNING ITS OWN ADDRESS FAILED, ITS INSTANCE GONE, SAYS NOTHING OF WHAT
// STARTED (#1511): the backend ended a fork an earlier process left and its egress refused the
// restore afresh, which is asked again, never taken as final, nor stopped where its checkout may
// hold a guest's writes. What decides is what the node said BEFORE the backend was asked: one
// that learns its address while the restore unwinds says nothing either, and one that had
// learned it says what the failure proves.
func TestAFailedStartOnANodeStillLearningSaysNothingStartedOfNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		before, during, held bool
	}{
		"still learning":              {false, false, false},
		"still learning, data held":   {false, false, true},
		"learns meanwhile":            {false, true, false},
		"learns meanwhile, data held": {false, true, true},
		"had learned":                 {true, true, false},
		"had learned, data held":      {true, true, true},
	} {
		cmd := aLaunch()
		instance := provider.InstanceName(cmd.Compute)
		host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
			live: map[string]*provider.Instance{instance: {ID: instance, Name: instance, Running: true}}}, held: c.held}
		a, node := newAllocatorWithHost(t)

		refreshing := refreshingHost{launchingHost: host, learned: &atomic.Bool{}, learns: c.during}
		refreshing.learned.Store(c.before)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, refreshing, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
		if res.OK || res.Workspace == nil || res.Workspace.NotAttempted ||
			res.Workspace.NothingStarted != (c.before && !c.held) || res.Workspace.Stopped != (c.before && c.held) {
			t.Errorf("%s: answered %+v (%s)", name, res.Workspace, res.Error)
		}
	}
}
