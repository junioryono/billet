package firecracker

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
)

const renewedToken = "ghs_RENEWED-TOKEN-DO-NOT-LEAK"

func aRenewedToken() agentauth.RepositoryToken {
	return agentauth.RepositoryToken{Repository: "acme/widgets", Token: agentauth.Secret(renewedToken),
		Expiration: time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)}
}

// A RUNNING GUEST'S REPOSITORY TOKEN IS REPLACED BY ONE PATCH OF ITS ONE KEY, asked
// of the VMM that says it is the jail's, as its model credential is.
func TestARunningGuestsRepositoryTokenIsReplacedAndNothingElse(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	before := len(vmm.calls())

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, aRenewedToken()); err != nil {
		t.Fatalf("UpdateRepositoryToken: %v", err)
	}

	vmm.mu.Lock()
	puts := vmm.puts[before:]
	vmm.mu.Unlock()

	if len(puts) != 1 || puts[0].method != "PATCH" || puts[0].path != "/mmds" {
		t.Fatalf("calls after the launch: %v", vmm.calls()[before:])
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

	doc, ok := node[agentauth.MetadataRepositoryToken].(string)
	if !ok {
		t.Fatalf("the patch carries no repository token: %v", node)
	}

	got, err := agentauth.ParseRepositoryToken(doc)
	if err != nil || got.Token.Reveal() != renewedToken || got.Repository != "acme/widgets" {
		t.Errorf("the guest would read %v, %v", got, err)
	}
}

// THE SAME GATES AS A MODEL CREDENTIAL'S, through the one merge both go through: a
// VMM that is not the jail's, a socket another account answers, and an answer that
// echoes the token, each send nothing or quote nothing.
func TestARepositoryTokenReachesOnlyTheJailsOwnVMM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	vmm.mu.Lock()
	vmm.id = "someone-else"
	vmm.mu.Unlock()

	before := len(vmm.calls())

	err := h.p.UpdateRepositoryToken(t.Context(), theInstance, aRenewedToken())
	if err == nil || !strings.Contains(err.Error(), "does not call itself") {
		t.Fatalf("a VMM with another id was given a token: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}

	// A TOKEN A GUEST COULD NOT USE IS NEVER SENT, asked of a VMM that would take it.
	healthy := newHarness(t)
	_, good := healthy.launch(t)
	before = len(good.calls())

	if err := healthy.p.UpdateRepositoryToken(t.Context(), theInstance, agentauth.RepositoryToken{}); err == nil ||
		!strings.Contains(err.Error(), "agentauth: a repository token") {
		t.Errorf("an empty token: %v, want the token's own refusal", err)
	}

	if got := good.calls()[before:]; len(got) != 0 {
		t.Errorf("an empty token reached the VMM: %v", got)
	}

	h2 := newHarness(t)
	_, vmm2 := h2.launch(t)
	before = len(vmm2.calls())
	peers := &refusingPeers{}
	h2.p.apiAs = peers.client

	if err := h2.p.UpdateRepositoryToken(t.Context(), theInstance, aRenewedToken()); !errors.Is(err, errVMMPeer) {
		t.Errorf("a socket another account answers: %v, want errVMMPeer", err)
	}

	if got := vmm2.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}
}

func TestAVMMsRefusalOfARepositoryTokenIsNotQuoted(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	vmm.mu.Lock()
	vmm.refuse["/mmds"] = "refused " + renewedToken
	vmm.mu.Unlock()

	err := h.p.UpdateRepositoryToken(t.Context(), theInstance, aRenewedToken())
	if err == nil || !strings.Contains(err.Error(), "took its repository token could not be told") {
		t.Fatalf("a refused PATCH answered %v", err)
	}

	if strings.Contains(err.Error(), renewedToken) {
		t.Errorf("the VMM's answer is in the error: %v", err)
	}
}
