package simulated

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// A WORKSPACE'S FIRST START IS REFUSED A TOKEN FOR ANOTHER REPOSITORY, before anything
// starts, as the guest's document refuses it; one for its own is installed, and kept in
// the host's history as the start's (#1001).
func TestAFreshStartTakesOnlyItsOwnRepositorysToken(t *testing.T) {
	t.Parallel()

	p, _ := newProvider(t)
	ctx := t.Context()

	builder := provider.InstanceName(strings.Repeat("a", 32))
	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	ev, err := p.Capture(ctx, builder, "gold-1", "acme/web")
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	id := strings.Repeat("c", 32)
	spec := func(repository string) provider.Spec {
		tok := agentauth.RepositoryToken{Repository: repository, Token: agentauth.Secret("ghs_fresh"),
			Expiration: time.Now().Add(time.Hour)}

		return provider.Spec{
			Name: provider.InstanceName(strings.Repeat("b", 32)), Image: "img", VCPU: 2, Memory: config.GiB,
			Trust: provider.TrustTrusted, Workload: provider.WorkloadWorkspace,
			Workspace: &provider.WorkspaceSpec{WorkspaceID: id, Volume: "workspace-" + id, Repository: "acme/web",
				Deliveries: provider.WorkspaceDeliveries{RepositoryToken: &tok}},
		}
	}

	if _, err := p.LaunchWorkspace(ctx, spec("acme/other"), "gold-1", ev); err == nil {
		t.Fatal("a first start carrying another repository's token was started")
	}

	if got := p.host.RepositoryTokensOf(id); len(got) != 0 {
		t.Fatalf("a refused start installed %d tokens", len(got))
	}

	if _, err := p.LaunchWorkspace(ctx, spec("acme/web"), "gold-1", ev); err != nil {
		t.Fatalf("LaunchWorkspace with its own repository's token: %v", err)
	}

	if got := p.host.RepositoryTokensOf(id); len(got) != 1 || !got[0].ByStart ||
		got[0].Token.Token.Reveal() != "ghs_fresh" {
		t.Errorf("the start installed %d tokens, want its own, by the start", len(got))
	}

	// AND A RESUME CARRYING ANOTHER REPOSITORY'S TOKEN IS REFUSED BEFORE ITS GENERATION IS
	// SPENT: the corrected resume still runs it.
	gen, _, err := p.SuspendWorkspace(ctx, provider.SuspendRequest{Instance: spec("acme/web").Name,
		Generation: "gen-1", Sealer: keySealer("k1")})
	if err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	if _, err := p.ResumeWorkspace(ctx, spec("acme/other"), gen, keySealer("k1")); err == nil {
		t.Fatal("a resume carrying another repository's token was resumed")
	}

	// NOR UNDER ANOTHER KEY THAN ITS SUSPEND'S (#514), which leaves it unspent too.
	if _, err := p.ResumeWorkspace(ctx, spec("acme/web"), gen, keySealer("k2")); err == nil {
		t.Fatal("a resume under another key than its suspend's was resumed")
	}

	if _, err := p.ResumeWorkspace(ctx, spec("acme/web"), gen, keySealer("k1")); err != nil {
		t.Errorf("the corrected resume after a refused one = %v, want its generation still there to run", err)
	}
}

// A LAUNCH ASKED AGAIN IS THE SAME INSTANCE, WHATEVER HAS BECOME OF ITS GOLDEN OR THE
// HOST'S READINESS SINCE (#976): the node asks a launch of a workspace that already runs,
// and the instance is found before anything a new restore needs is asked for, as
// Firecracker's is. A new launch still needs both.
func TestALaunchAskedAgainIsTheSameInstanceWhateverItsGoldenBecame(t *testing.T) {
	t.Parallel()

	p, _ := newProvider(t)
	ctx := t.Context()

	builder := provider.InstanceName(strings.Repeat("a", 32))
	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	ev, err := p.Capture(ctx, builder, "gold-1", "acme/web")
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	spec := func(name string) provider.Spec {
		return provider.Spec{
			Name: name, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
			Workload: provider.WorkloadWorkspace,
			Workspace: &provider.WorkspaceSpec{WorkspaceID: strings.Repeat("c", 32),
				Volume: "workspace-" + strings.Repeat("c", 32)},
		}
	}

	name := provider.InstanceName(strings.Repeat("b", 32))

	first, err := p.LaunchWorkspace(ctx, spec(name), "gold-1", ev)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// ONLY THE SAME LAUNCH: one naming another volume is no re-ask of this one, while the
	// host is ready and the golden present, so nothing else refuses it.
	other := spec(name)
	other.Workspace.Volume = "workspace-" + strings.Repeat("e", 32)

	if _, err := p.LaunchWorkspace(ctx, other, "gold-1", ev); err == nil {
		t.Fatal("a launch of the same instance naming another volume was answered as the same launch")
	}

	if err := p.RemoveGolden(ctx, "gold-1", ev); err != nil {
		t.Fatalf("RemoveGolden: %v", err)
	}

	p.FailWorkspaces(errors.New("the host's rules are not in force"))

	again, err := p.LaunchWorkspace(ctx, spec(name), "gold-1", ev)
	if err != nil || again.ID != first.ID {
		t.Fatalf("a launch asked again = %+v, %v, want the instance %s", again, err, first.ID)
	}

	// A NEW ONE STILL NEEDS THE HOST READY AND THE GOLDEN PRESENT.
	if _, err := p.LaunchWorkspace(ctx, spec(provider.InstanceName(strings.Repeat("d", 32))), "gold-1",
		ev); err == nil {
		t.Fatal("a new launch on a host not ready, of a golden it no longer holds, succeeded")
	}
}

// A CHECKOUT A LAUNCH GAVE A GUEST MAY HOLD DATA, past a restart that took its instance
// and a golden removed since (#976): the node then answers a failed start stopped,
// never nothing started, so the plane keeps the volume. One never given a guest holds
// nothing, and another deployment's is could-not-tell.
func TestACheckoutALaunchGaveAGuestMayHoldDataPastARestart(t *testing.T) {
	t.Parallel()

	p, _ := newProvider(t)
	host := p.host
	ctx := t.Context()
	volume := "workspace-" + strings.Repeat("c", 32)

	if held, err := p.CheckoutMayHoldData(ctx, volume); err != nil || held {
		t.Fatalf("a checkout no launch made may hold data %t (%v), want false", held, err)
	}

	builder := provider.InstanceName(strings.Repeat("a", 32))
	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	ev, err := p.Capture(ctx, builder, "gold-1", "acme/web")
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if _, err := p.LaunchWorkspace(ctx, provider.Spec{
		Name: provider.InstanceName(strings.Repeat("b", 32)), Image: "img", VCPU: 2, Memory: config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadWorkspace,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: strings.Repeat("c", 32), Volume: volume},
	}, "gold-1", ev); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	host.Restart()

	if err := p.RemoveGolden(ctx, "gold-1", ev); err != nil {
		t.Fatalf("RemoveGolden: %v", err)
	}

	if held, err := p.CheckoutMayHoldData(ctx, volume); err != nil || !held {
		t.Fatalf("a checkout a launch gave a guest may hold data %t (%v) after a restart, want true", held, err)
	}

	host.mu.Lock()
	host.volumes[volume].owner = "another"
	host.mu.Unlock()

	if _, err := p.CheckoutMayHoldData(ctx, volume); err == nil {
		t.Error("another deployment's volume was answered for")
	}
}

// A RUNNING WORKSPACE'S SECRETS REACH ITS SIMULATED GUEST AS FIRECRACKER'S DO (#1008):
// another workspace's instance is refused, and a set older than the one held is answered
// with the one held.
func TestARunningWorkspaceTakesOnlyItsOwnSetAndNoOlderOne(t *testing.T) {
	t.Parallel()

	p, _ := newProvider(t)
	ctx := t.Context()

	builder := provider.InstanceName(strings.Repeat("a", 32))
	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	ev, err := p.Capture(ctx, builder, "gold-1", "acme/web")
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	id := strings.Repeat("c", 32)
	name := provider.InstanceName(strings.Repeat("b", 32))

	if _, err := p.LaunchWorkspace(ctx, provider.Spec{
		Name: name, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload:  provider.WorkloadWorkspace,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: id, Volume: "workspace-" + id, Repository: "acme/web"},
	}, "gold-1", ev); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	set := func(sequence int64) guestsecrets.Set {
		return guestsecrets.Set{Epoch: 2, Sequence: sequence, Entries: []workspacesecret.Delivered{
			{Target: workspacesecret.TargetEnv, Name: "API_KEY", Value: workspacesecret.NewValue([]byte("v"))},
		}}
	}

	if _, err := p.DeliverWorkspaceSecrets(ctx, name, strings.Repeat("e", 32), set(1)); err == nil {
		t.Error("another workspace's set was handed to this instance")
	}

	if out, err := p.DeliverWorkspaceSecrets(ctx, name, id, set(5)); err != nil || out.Held != nil || out.NotReceived {
		t.Fatalf("the workspace's own set = %+v, %v; want it held", out, err)
	}

	if out, err := p.DeliverWorkspaceSecrets(ctx, name, id, set(4)); err != nil || out.Held == nil ||
		out.Held.Sequence != 5 {
		t.Errorf("an older set = %+v, %v; want the set held named", out, err)
	}
}

// A CREATE ASKED TO CLONE HOLDS ITS CLONE, AS ITS GUEST SAYS IT (#1150): what the harness
// scripted for its repository and ref, or a clone; a workspace never asked says so; and
// only the named workspace's VMM is answered.
func TestACreatesCloneIsWhatItsCheckoutHolds(t *testing.T) {
	t.Parallel()

	p, _ := newProvider(t)
	ctx := t.Context()

	builder := provider.InstanceName(strings.Repeat("a", 32))
	if _, err := p.Launch(ctx, provider.Spec{
		Name: builder, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	ev, err := p.Capture(ctx, builder, "gold-1", "acme/web")
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	p.host.ScriptClone("ACME/web", "nope", guestclone.Outcome{State: guestclone.Refused,
		Reason: guestclone.RefNotFound})

	launch := func(id string, clone *provider.CheckoutClone) string {
		t.Helper()

		name := provider.InstanceName(id)
		if _, err := p.LaunchWorkspace(ctx, provider.Spec{
			Name: name, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
			Workload: provider.WorkloadWorkspace,
			Workspace: &provider.WorkspaceSpec{WorkspaceID: id, Volume: "workspace-" + id, Repository: "acme/web",
				Clone: clone},
		}, "gold-1", ev); err != nil {
			t.Fatalf("LaunchWorkspace: %v", err)
		}

		return name
	}

	cloned, refused, unasked := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)

	got, err := p.CloneOutcome(ctx, launch(cloned, &provider.CheckoutClone{Ref: "main"}), cloned)
	if err != nil || got.State != guestclone.Cloned || got.Check() != nil || got.NotAsked {
		t.Errorf("a clone of main = %+v, %v; want cloned at a commit", got, err)
	}

	if got, err := p.CloneOutcome(ctx, launch(refused, &provider.CheckoutClone{Ref: "nope"}), refused); err != nil ||
		got.Outcome != (guestclone.Outcome{State: guestclone.Refused, Reason: guestclone.RefNotFound}) {
		t.Errorf("a scripted refusal = %+v, %v", got, err)
	}

	if got, err := p.CloneOutcome(ctx, launch(unasked, nil), unasked); err != nil || !got.NotAsked {
		t.Errorf("a launch asking no clone = %+v, %v; want NotAsked", got, err)
	}

	if _, err := p.CloneOutcome(ctx, provider.InstanceName(cloned), refused); err == nil {
		t.Error("a VMM was answered for another workspace's clone")
	}

	// A RESUME CARRIES ITS VOLUME'S CLONE: the checkout it restores is the one cloned, so
	// its VMM says so, never that it was never asked.
	gen, _, err := p.SuspendWorkspace(ctx, provider.SuspendRequest{Instance: provider.InstanceName(cloned),
		Generation: "gen-1", Sealer: keySealer("k1")})
	if err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	resumed := provider.InstanceName(strings.Repeat("4", 32))
	if _, err := p.ResumeWorkspace(ctx, provider.Spec{
		Name: resumed, Image: "img", VCPU: 2, Memory: config.GiB, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadWorkspace,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: cloned, Volume: "workspace-" + cloned,
			Repository: "acme/web"},
	}, gen, keySealer("k1")); err != nil {
		t.Fatalf("ResumeWorkspace: %v", err)
	}

	if got, err := p.CloneOutcome(ctx, resumed, cloned); err != nil || got.State != guestclone.Cloned || got.NotAsked {
		t.Errorf("a resumed workspace's clone = %+v, %v; want the clone its checkout holds", got, err)
	}
}

// keySealer is a sealer that binds what it seals to its key, its generation and its field,
// and opens only what was sealed under all three: what this package needs of a sealer to
// tell one key from another; internal/app's is the real one.
type keySealer string

func (k keySealer) prefix(generation, field string) string {
	return string(k) + "|" + generation + "|" + field + "|"
}

func (k keySealer) Seal(generation, field string, dst io.Writer) (io.WriteCloser, error) {
	if _, err := io.WriteString(dst, k.prefix(generation, field)); err != nil {
		return nil, err
	}

	return nopCloser{dst}, nil
}

func (k keySealer) Open(generation, field string, src io.Reader) (io.Reader, error) {
	want := k.prefix(generation, field)
	got := make([]byte, len(want))

	if _, err := io.ReadFull(src, got); err != nil || string(got) != want {
		return nil, errors.New("not sealed under this key")
	}

	return src, nil
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
