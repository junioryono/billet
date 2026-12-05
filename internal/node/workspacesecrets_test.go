package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

func aSet() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryWorkspaceSecrets, Secrets: &nodeapi.SecretSet{Epoch: 5,
		Sequence: 2, Entries: []nodeapi.SecretEntry{
			{Target: "env", Name: "API_KEY", Value: nodeapi.NewSecretBytes([]byte("value-delivered"))},
			{Target: "file", Name: "api/.env", Value: nodeapi.NewSecretBytes([]byte("A=1"))},
		}}}
}

// secretsHost is a launching host that also hands a running workspace's guest its
// secrets, answering outcome, and whose launch answers launched, and tokenUnsupported.
type secretsHost struct {
	*launchingHost

	delivered          []guestsecrets.Set
	names              []string
	outcome            provider.SecretsOutcome
	launched           provider.SecretsOutcome
	tokenUnsupported   bool
	persistUnsupported bool
	err                error
}

func (h *secretsHost) DeliverWorkspaceSecrets(_ context.Context, instance, ws string, set guestsecrets.Set) (
	provider.SecretsOutcome, error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.delivered = append(h.delivered, set)
	h.names = append(h.names, instance+" "+ws)

	return h.outcome, h.err
}

func (h *secretsHost) LaunchWorkspace(ctx context.Context, spec provider.Spec, snapshot string,
	want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	inst, err := h.launchingHost.LaunchWorkspace(ctx, spec, snapshot, want)
	if inst != nil {
		inst.Secrets, inst.TokenUnsupported = h.launched, h.tokenUnsupported
		inst.HomePersistUnsupported = h.persistUnsupported
	}

	return inst, err
}

func secretsRunner(t *testing.T) (*Runner, *secretsHost) {
	t.Helper()

	host := &secretsHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// A SET REACHES THE BACKEND WITH ITS START, whole, and what became of it is answered
// (#1008): a guest that runs no receiver is said, and a start goes on.
func TestASetReachesTheBackendWithTheStart(t *testing.T) {
	t.Parallel()

	r, host := secretsRunner(t)
	host.launched = provider.SecretsOutcome{NotReceived: true}

	cmd := aLaunch()
	cmd.Repository = "acme/web"
	cmd.Deliveries = []nodeapi.WorkspaceDelivery{aDelivered(), aSet()}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if !res.OK {
		t.Fatalf("a launch with a set = %+v (%s)", res.Workspace, res.Error)
	}

	specs := host.specs()
	if len(specs) != 1 || specs[0].Workspace.Deliveries.Secrets == nil {
		t.Fatalf("the backend was asked %d starts, and the set reached none", len(specs))
	}

	got := specs[0].Workspace.Deliveries.Secrets
	if got.Epoch != 5 || got.Sequence != 2 || len(got.Entries) != 2 ||
		string(got.Entries[0].Value.Reveal()) != "value-delivered" || got.Entries[1].Name != "api/.env" {
		t.Errorf("the backend was given %v", got)
	}

	if specs[0].Workspace.Deliveries.RepositoryToken == nil {
		t.Error("the token did not reach the backend beside the set")
	}

	if !res.Workspace.SecretsNotReceived {
		t.Errorf("a start whose guest runs no receiver answered %+v, without saying so", res.Workspace)
	}
}

// A START WHOSE GUEST HOLDS NO TOKEN SAYS SO, AND IS ANSWERED DONE (#1191): its backend
// went on without one (a fork an earlier billet marked), so the plane is told, never asked
// to start it again, and a start whose guest holds its token says nothing.
func TestAStartWhoseGuestHoldsNoTokenSaysSo(t *testing.T) {
	t.Parallel()

	for _, unsupported := range []bool{true, false} {
		r, host := secretsRunner(t)
		host.tokenUnsupported = unsupported

		cmd := aLaunch()
		cmd.Repository = "acme/web"
		cmd.Deliveries = []nodeapi.WorkspaceDelivery{aDelivered(), aSet()}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
		if !res.OK || res.Workspace == nil || res.Workspace.TokenUnsupported != unsupported {
			t.Errorf("a start whose backend said token-unsupported %t answered %+v (%s)", unsupported, res.Workspace,
				res.Error)
		}
	}
}

// A START WHOSE GUEST PREDATES ITS HOME'S PERSISTED DIRECTORIES SAYS SO, AND IS ANSWERED
// DONE (#1339): the plane records its home persisting nothing, and a start whose guest
// links them says nothing.
func TestAStartWhoseGuestPersistsNothingSaysSo(t *testing.T) {
	t.Parallel()

	for _, unsupported := range []bool{true, false} {
		r, host := secretsRunner(t)
		host.persistUnsupported = unsupported

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), false)
		if !res.OK || res.Workspace == nil || res.Workspace.HomePersistUnsupported != unsupported {
			t.Errorf("a start whose backend said home-persist-unsupported %t answered %+v (%s)", unsupported,
				res.Workspace, res.Error)
		}
	}
}

// A DELIVER MAY CARRY A SET ALONE, which the backend hands over without any token, and
// answers as it said: the identity of a newer set its guest kept, a refusal by name, and
// a backend that cannot hand one over is refused unasked.
func TestADeliverHandsASetAloneToTheBackend(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength),
		Workspace: strings.Repeat("c", workspace.IDLength), Repository: "acme/web",
		Provider: config.ProviderFirecracker, Deliveries: []nodeapi.WorkspaceDelivery{aSet()}}

	plain, _ := launchingRunner(t, nil)
	if res := plain.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, false); res.OK ||
		!strings.Contains(res.Error, "cannot deliver a workspace's secrets") {
		t.Errorf("a set to a backend that cannot hand one over = %+v (%s), want it refused", res.Workspace, res.Error)
	}

	r, host := secretsRunner(t)
	host.outcome = provider.SecretsOutcome{Held: &guestsecrets.Set{Epoch: 9, Sequence: 1}}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, true)
	if !res.OK {
		t.Fatalf("a deliver of a set alone = %+v (%s)", res.Workspace, res.Error)
	}

	if want := provider.InstanceName(cmd.Compute) + " " + cmd.Workspace; len(host.names) != 1 || host.names[0] != want ||
		host.delivered[0].Sequence != 2 {
		t.Errorf("the backend was handed %v %v, want the set for %s", host.names, host.delivered, want)
	}

	if held := res.Workspace.SecretsHeld; held == nil || held.Epoch != 9 || held.Sequence != 1 {
		t.Errorf("a deliver whose guest kept a newer set answered %+v, without naming it", res.Workspace)
	}

	host.err = errors.New("whether it took its secrets could not be told")

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, false); res.OK ||
		!strings.Contains(res.Error, "could not be told") {
		t.Errorf("a deliver the backend could not prove = %+v (%s), want its error", res.Workspace, res.Error)
	}
}

// tokenSecretsHost is a secrets host that also renews a running workspace's token,
// answering tokenErr.
type tokenSecretsHost struct {
	*secretsHost

	tokenErr error
	renewals int
}

func (h *tokenSecretsHost) UpdateRepositoryToken(context.Context, string, string, agentauth.RepositoryToken) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.renewals++

	return h.tokenErr
}

// A GUEST THAT HOLDS NO TOKEN STILL GETS ITS SECRETS FROM A RENEWAL (#1191): its golden
// predates the token's receiver, so the deliver is answered done with TokenUnsupported,
// the secrets handed over; a token that could not be told delivered stops the renewal
// there, as its error.
func TestARenewalToAGuestHoldingNoTokenStillHandsOverItsSecrets(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength),
		Workspace: strings.Repeat("c", workspace.IDLength), Repository: "acme/web",
		Provider: config.ProviderFirecracker, Deliveries: []nodeapi.WorkspaceDelivery{aDelivered(), aSet()}}

	for name, c := range map[string]struct {
		tokenErr    error
		ok          bool
		unsupported bool
		handed      int
	}{
		"a guest holding no token": {fmt.Errorf("billet-x: %w", provider.ErrRepositoryTokenUnsupported), true, true,
			1},
		"a token that could not be told": {errors.New("whether it took its repository token could not be told"), false,
			false, 0},
	} {
		_, base := secretsRunner(t)
		host := &tokenSecretsHost{secretsHost: base, tokenErr: c.tokenErr}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDeliver, cmd, false)
		if res.OK != c.ok || res.Workspace == nil || res.Workspace.TokenUnsupported != c.unsupported ||
			(!c.ok && !strings.Contains(res.Error, c.tokenErr.Error())) {
			t.Errorf("%s: answered %+v (%s), want OK %t and unsupported %t", name, res.Workspace, res.Error, c.ok,
				c.unsupported)
		}

		if host.renewals != 1 || len(host.delivered) != c.handed {
			t.Errorf("%s: the token was asked %d times and the set handed over %d, want 1 and %d", name,
				host.renewals, len(host.delivered), c.handed)
		}
	}
}

// secretsSuspender is a suspending host that also hands a running guest its secrets.
type secretsSuspender struct {
	*suspendingHost

	delivered int
}

func (h *secretsSuspender) DeliverWorkspaceSecrets(context.Context, string, string, guestsecrets.Set) (
	provider.SecretsOutcome, error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.delivered++

	return provider.SecretsOutcome{}, nil
}

// A RESUME ASKED AGAIN AND FOUND RUNNING HANDS OVER ITS SET, as a deliver does, never
// acknowledging a set its guest did not get.
func TestAResumeAskedAgainHandsOverItsSet(t *testing.T) {
	t.Parallel()

	cmd := withGenerationKey(aLaunch())
	cmd.Repository = "acme/web"
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
	cmd.Deliveries = []nodeapi.WorkspaceDelivery{aSet()}
	name := provider.InstanceName(cmd.Compute)

	host := &secretsSuspender{suspendingHost: &suspendingHost{launchingHost: &launchingHost{
		fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{
			name: {ID: name, Name: name, Running: true},
		}}}, released: true}}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil, WithGenerationSealers(fakeGenerationSealers))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false); !res.OK {
		t.Fatalf("a resume found running = %+v (%s)", res.Workspace, res.Error)
	}

	if host.delivered != 1 || host.resumed != 0 {
		t.Errorf("the resume found running handed over %d sets and resumed %d times, want one and none",
			host.delivered, host.resumed)
	}
}

// A SET THE RULES REFUSE IS REFUSED WHEN THE COMMAND IS TAKEN, before the backend is
// asked, and the refusal quotes no value.
func TestASetTheRulesRefuseIsRefusedUnasked(t *testing.T) {
	t.Parallel()

	r, host := secretsRunner(t)

	bad := aSet()
	bad.Secrets.Entries[0].Name = "LD_PRELOAD"

	two := aSet()

	for name, deliveries := range map[string][]nodeapi.WorkspaceDelivery{
		"a reserved name": {bad},
		"two sets":        {aSet(), two},
	} {
		cmd := aLaunch()
		cmd.Repository = "acme/web"
		cmd.Deliveries = deliveries

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
		if res.OK || strings.Contains(res.Error, "value-delivered") {
			t.Errorf("%s = %+v (%s), want refused, quoting no value", name, res.Workspace, res.Error)
		}
	}

	if n := len(host.specs()); n != 0 {
		t.Errorf("a refused set asked the backend %d starts", n)
	}
}
