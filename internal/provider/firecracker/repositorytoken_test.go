package firecracker

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
)

const (
	renewedToken   = "ghs_RENEWED-TOKEN-DO-NOT-LEAK"
	deliveredToken = "ghs_DELIVERED-TOKEN-DO-NOT-LEAK"
)

func aRenewedToken() agentauth.RepositoryToken {
	return agentauth.RepositoryToken{Repository: "acme/widgets", Token: agentauth.Secret(renewedToken),
		Expiration: time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)}
}

// aTokenSpec is a workspace launch with its own checkout whose delivery stage is
// handed a repository token.
func aTokenSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	tok := agentauth.RepositoryToken{Repository: "acme/widgets", Token: agentauth.Secret(deliveredToken),
		Expiration: time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)}
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{RepositoryToken: &tok}

	return spec
}

// launchedFork is a workspace fork launched, proved unique, released and given its
// checkout, and its VMM.
func launchedFork(t *testing.T) (*harness, *fakeVMM) {
	t.Helper()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	return h, vmm
}

// tokenIn is the repository token a metadata body carries under its one key, "" for
// none.
func tokenIn(body map[string]any) string {
	return metadataValue(body, agentauth.MetadataRepositoryToken)
}

// A RUNNING WORKSPACE'S REPOSITORY TOKEN IS REPLACED BY ONE PATCH OF ITS ONE KEY, asked
// of the VMM that says it is the jail's, as its model credential is.
func TestARunningGuestsRepositoryTokenIsReplacedAndNothingElse(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)
	before := len(vmm.calls())

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken()); err != nil {
		t.Fatalf("UpdateRepositoryToken: %v", err)
	}

	vmm.mu.Lock()
	puts := slices.Clone(vmm.puts[len(vmm.puts)-1:])
	vmm.mu.Unlock()

	if got := vmm.calls()[before:]; len(got) != 1 || len(puts) != 1 || puts[0].method != "PATCH" ||
		puts[0].path != "/mmds" {
		t.Fatalf("calls after the launch: %v", got)
	}

	// THE WHOLE PATCH IS ONE KEY DEEP AT EVERY LEVEL: a sibling anywhere in it would
	// overwrite something the guest was given.
	node := puts[0].body
	for _, key := range []string{"latest", "meta-data", "billet"} {
		if len(node) != 1 {
			t.Fatalf("the patch names more than one key beside %s: %v", key, puts[0].body)
		}

		next, ok := node[key].(map[string]any)
		if !ok {
			t.Fatalf("the patch has no %s object: %v", key, puts[0].body)
		}

		node = next
	}

	if len(node) != 1 {
		t.Errorf("the patch names more than the token, so it could overwrite what the guest has: %v", node)
	}

	got, err := agentauth.ParseRepositoryToken(tokenIn(puts[0].body))
	if err != nil || got.Token.Reveal() != renewedToken || got.Repository != "acme/widgets" {
		t.Errorf("the guest would read %v, %v", got, err)
	}
}

// ONLY A WORKSPACE'S FORK RECORDED PROVED UNIQUE AND RELEASED IS GIVEN A TOKEN (#1001): a
// job's guest, a fork whose proof was never recorded and one never recorded released are
// each refused before the VMM is asked anything, and the refusal quotes no token.
func TestARepositoryTokenReachesOnlyAProvedReleasedWorkspace(t *testing.T) {
	t.Parallel()

	job := newHarness(t)
	_, jobVMM := job.launch(t)
	before := len(jobVMM.calls())

	if err := job.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken()); err == nil ||
		!strings.Contains(err.Error(), "not a workspace") || strings.Contains(err.Error(), renewedToken) {
		t.Errorf("a job's guest was given a token: %v", err)
	}

	if got := jobVMM.calls()[before:]; len(got) != 0 {
		t.Errorf("a job's VMM was asked %v", got)
	}

	for name, change := range map[string]func(*resources){
		"never recorded proved":   func(res *resources) { res.Unique = nil },
		"an empty proof":          func(res *resources) { res.Unique = &uniqueRecord{} },
		"never recorded released": func(res *resources) { res.Released = false },
		// THE HOST'S OWN RECORD OF WHOSE VMM IT IS, never the command's word: a jail
		// recorded for another workspace or another repository, or with no record of
		// either (from before them), is given none.
		"recorded for another workspace":  func(res *resources) { res.Workspace.WorkspaceID = strings.Repeat("e", 32) },
		"recorded for another repository": func(res *resources) { res.Workspace.Repository = "acme/gadgets" },
		"recorded for no workspace":       func(res *resources) { res.Workspace.WorkspaceID, res.Workspace.Repository = "", "" },
	} {
		h, vmm := launchedFork(t)
		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		before := len(vmm.calls())

		err = h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken())
		if err == nil || strings.Contains(err.Error(), renewedToken) {
			t.Errorf("a fork %s was given a token: %v", name, err)
		}

		if got := vmm.calls()[before:]; len(got) != 0 {
			t.Errorf("the VMM of a fork %s was asked %v", name, got)
		}
	}
}

// A RENEWAL NAMING ANOTHER WORKSPACE THAN THE ONE THE JAIL WAS STARTED FOR IS REFUSED,
// before the VMM is asked anything: a token reaches only the workspace it was minted
// for, by the host's record, whatever compute the command paired it with.
func TestARepositoryTokenReachesOnlyItsOwnWorkspace(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)
	before := len(vmm.calls())

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, strings.Repeat("e", 32),
		aRenewedToken()); err == nil || !strings.Contains(err.Error(), "not recorded as workspace") {
		t.Errorf("another workspace's renewal was given to this jail: %v", err)
	}

	other := aRenewedToken()
	other.Repository = "acme/gadgets"

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, other); err == nil ||
		!strings.Contains(err.Error(), "recorded for repository") {
		t.Errorf("another repository's token was given to this jail: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}
}

// A LAUNCH NAMING A VMM THE HOST RECORDED AS ANOTHER WORKSPACE'S TOUCHES NOTHING OF IT
// (#1001), running or paused, and under the binary it is running or an earlier one: the
// jail's own record, where Find found it, is read before anything is torn down, opened or
// attached, and the VMM is left as it was, never ended, where a paused one would
// otherwise be torn down as one not executing.
func TestALaunchNamingAnotherWorkspacesVMMTouchesNothingOfIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		paused, earlier bool
	}{
		"running":                         {},
		"paused":                          {paused: true},
		"paused, under an earlier binary": {paused: true, earlier: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
			if err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			if tc.paused {
				vmm.mu.Lock()
				vmm.state = "Paused"
				vmm.mu.Unlock()
			}

			// A BINARY SINCE REPLACED: the jail is where the earlier one put it, and the path
			// the current binary names holds nothing.
			if tc.earlier {
				now := h.p.jailFor(theInstance)
				earlier := jail{base: now.base, execName: "firecracker-earlier", id: now.id}

				if err := os.MkdirAll(filepath.Dir(earlier.dir()), 0o755); err != nil {
					t.Fatal(err)
				}

				if err := os.Rename(now.dir(), earlier.dir()); err != nil {
					t.Fatal(err)
				}
			}

			before := len(patched(vmm))
			disk := len(h.disk.calledVolumes())
			runs := len(h.commands())

			other := strings.Repeat("e", 32)
			spec := aTokenSpec(t)
			spec.Workspace.WorkspaceID, spec.Workspace.Volume = other, workspaceVolumePrefix+other

			if _, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want); !errors.Is(err,
				errNotThisWorkspace) {
				t.Fatalf("a launch naming another guest's VMM = %v, want it refused as another's", err)
			}

			if got := patched(vmm)[before:]; len(got) != 0 {
				t.Errorf("another guest's VMM was sent %v", got)
			}

			if got := h.disk.calledVolumes()[disk:]; len(got) != 0 {
				t.Errorf("the store was asked %q for a VMM recorded as another guest's", got)
			}

			if got := h.commands()[runs:]; len(got) != 0 {
				t.Errorf("the host ran %v for a VMM recorded as another guest's", got)
			}

			if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found ||
				inst.Running == tc.paused {
				t.Errorf("another guest's VMM is found %t, running %t (%v), want it left as it was", found,
					inst != nil && inst.Running, err)
			}
		})
	}
}

// THE SAME GATES AS A MODEL CREDENTIAL'S, through the one merge both go through: a
// VMM that is not the jail's, a socket another account answers, and an answer that
// echoes the token, each send nothing or quote nothing.
func TestARepositoryTokenReachesOnlyTheJailsOwnVMM(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)

	vmm.mu.Lock()
	vmm.id = "someone-else"
	vmm.mu.Unlock()

	before := len(vmm.calls())

	err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken())
	if err == nil || !strings.Contains(err.Error(), "does not call itself") {
		t.Fatalf("a VMM with another id was given a token: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}

	// A TOKEN A GUEST COULD NOT USE IS NEVER SENT, asked of a VMM that would take it.
	healthy, good := launchedFork(t)
	before = len(good.calls())

	if err := healthy.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, agentauth.RepositoryToken{}); err == nil ||
		!strings.Contains(err.Error(), "agentauth: a repository token") {
		t.Errorf("an empty token: %v, want the token's own refusal", err)
	}

	if got := good.calls()[before:]; len(got) != 0 {
		t.Errorf("an empty token reached the VMM: %v", got)
	}

	h2, vmm2 := launchedFork(t)
	before = len(vmm2.calls())
	peers := &refusingPeers{}
	h2.p.apiAs = peers.client

	if err := h2.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken()); !errors.Is(err, errVMMPeer) {
		t.Errorf("a socket another account answers: %v, want errVMMPeer", err)
	}

	if got := vmm2.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}
}

func TestAVMMsRefusalOfARepositoryTokenIsNotQuoted(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)

	vmm.mu.Lock()
	vmm.refuse["/mmds"] = "refused " + renewedToken
	vmm.mu.Unlock()

	err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken())
	if err == nil || !strings.Contains(err.Error(), "took its repository token could not be told") {
		t.Fatalf("a refused PATCH answered %v", err)
	}

	if strings.Contains(err.Error(), renewedToken) {
		t.Errorf("the VMM's answer is in the error: %v", err)
	}
}

// A WORKSPACE'S TOKEN IS HANDED OVER ONLY AFTER ITS FORK IS PROVED AND RELEASED, AND
// BEFORE ITS GUEST IS TOLD ITS CHECKOUT (#1001): the restore's metadata names the
// delivery by kind alone and carries no token, and the token is merged after the slot
// holds the checkout and before checkout-bytes, the first thing the guest's agent waits
// for once its delivery stage has passed.
func TestAWorkspacesTokenIsMergedAfterItsProofAndBeforeItsCheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aTokenSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	body, ok := vmm.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(raw), deliveredToken) {
		t.Fatal("the restore's metadata, installed before the fork is proved unique, carries the token")
	}

	if got := metadataValue(body, "deliveries"); got != `[{"kind":"repository-token"}]` {
		t.Errorf("the restore's metadata names deliveries %v, want the token's kind alone", got)
	}

	var order []string

	for _, p := range patched(vmm) {
		switch {
		case p.path == "/vm" && p.body["state"] == "Resumed":
			order = append(order, "resumed")
		case p.path == "/drives/cache0":
			order = append(order, "cache0")
		case p.path == "/mmds" && tokenIn(p.body) != "":
			got, err := agentauth.ParseRepositoryToken(tokenIn(p.body))
			if err != nil || got.Token.Reveal() != deliveredToken {
				t.Errorf("the guest would read %v, %v", got, err)
			}

			order = append(order, "token")
		case p.path == "/mmds" && checkoutSignal(p) != "":
			order = append(order, "signal")
		}
	}

	if want := []string{"resumed", "cache0", "token", "signal"}; !slices.Equal(order, want) {
		t.Errorf("the fork was given %q, want %q", order, want)
	}

	// A WORKSPACE GIVEN NO TOKEN IS TOLD SO, and is merged none.
	bare, _ := checkoutHarness(t)
	bareVMM, err := launchWorkspace(t, bare, aCheckoutSpec(t), publishWorkspaceGolden(t, bare))
	if err != nil {
		t.Fatalf("LaunchWorkspace without a token: %v", err)
	}

	bareBody, ok := bareVMM.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore without a token placed no metadata")
	}

	if got := metadataValue(bareBody, "deliveries"); got != "[]" {
		t.Errorf("a workspace given nothing names deliveries %v, want []", got)
	}

	for _, p := range patched(bareVMM) {
		if p.path == "/mmds" && tokenIn(p.body) != "" {
			t.Error("a workspace given no token was merged one")
		}
	}
}

// A TOKEN WHOSE MERGE FAILS LEAVES THE FORK RUNNING, ITS GUEST NOT YET TOLD ITS CHECKOUT,
// AND THE LAUNCH ASKED AGAIN DELIVERS IT: the checkout is marked by then, so the fork may
// hold its guest's writes and is never ended for it, and the failure quotes no token.
func TestATokenWhoseMergeFailedIsDeliveredByTheReask(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm = h.serveVMM(t, id)
		vmm.mu.Lock()
		vmm.failMetadataKey = agentauth.MetadataRepositoryToken
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	_, err := h.p.LaunchWorkspace(t.Context(), aTokenSpec(t), "gold-1", want)
	if err == nil || !strings.Contains(err.Error(), "repository token could not be told") ||
		strings.Contains(err.Error(), deliveredToken) {
		t.Fatalf("a launch whose token merge failed = %v, want could-not-tell, quoting no token", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("the fork whose token merge failed is found %t (%v), want it left running", found, err)
	}

	for _, p := range patched(vmm) {
		if p.path == "/mmds" && checkoutSignal(p) != "" {
			t.Fatal("the guest was told its checkout though its token was never merged")
		}
	}

	vmm.mu.Lock()
	vmm.failMetadataKey = ""
	vmm.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	asked := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aTokenSpec(t), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	var tokens, signals int

	for _, p := range patched(vmm)[asked:] {
		switch {
		case p.path == "/mmds" && tokenIn(p.body) != "":
			tokens++
		case p.path == "/mmds" && checkoutSignal(p) != "":
			signals++
		}
	}

	if tokens != 1 || signals != 1 {
		t.Errorf("the re-ask merged %d tokens and told the guest %d times, want 1 and 1", tokens, signals)
	}
}
