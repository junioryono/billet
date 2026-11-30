package firecracker

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
)

const refreshedSecret = "REFRESHED-SECRET-DO-NOT-LEAK"

func aRefreshedCredential() agentauth.ModelCredential {
	return agentauth.ModelCredential{Kind: agentauth.KindBedrock, Bedrock: agentauth.BedrockCredential{
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: refreshedSecret,
			SessionToken: "REFRESHED-TOKEN"},
		Region:     "us-west-2",
		Expiration: time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC),
	}}
}

// A RUNNING GUEST'S CREDENTIAL IS REPLACED BY ONE PATCH OF THE ONE KEY: a merge that
// keeps the runner's registration and everything else it was given (measured on
// v1.16.1), asked of the VMM that says it is the jail's.
func TestARunningGuestsModelCredentialIsReplacedAndNothingElse(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	before := len(vmm.calls())

	if err := h.p.UpdateModelCredential(t.Context(), theInstance, aRefreshedCredential()); err != nil {
		t.Fatalf("UpdateModelCredential: %v", err)
	}

	vmm.mu.Lock()
	puts := vmm.puts[before:]
	vmm.mu.Unlock()

	if len(puts) != 1 || puts[0].method != "PATCH" || puts[0].path != "/mmds" {
		t.Fatalf("calls after the launch: %v", vmm.calls()[before:])
	}

	billet := puts[0].body
	for _, key := range []string{"latest", "meta-data", "billet"} {
		next, ok := billet[key].(map[string]any)
		if !ok {
			t.Fatalf("the patch has no %s object: %v", key, puts[0].body)
		}

		billet = next
	}

	if len(billet) != 1 {
		t.Errorf("the patch names more than the credential, so it could overwrite what the guest has: %v", billet)
	}

	doc, ok := billet[agentauth.MetadataModelCredential].(string)
	if !ok {
		t.Fatalf("the patch carries no credential: %v", billet)
	}

	got, err := agentauth.ParseModelCredential(doc)
	if err != nil || got.Bedrock.Credentials.SecretAccessKey != refreshedSecret {
		t.Errorf("the guest would read %v, %v", got, err)
	}
}

// A VMM THAT IS NOT THE JAIL'S IS NEVER HANDED A CREDENTIAL, and neither is one
// that is not there or not this deployment's, and nothing malformed is sent at all.
func TestAModelCredentialReachesOnlyTheJailsOwnVMM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	vmm.mu.Lock()
	vmm.id = "someone-else"
	vmm.mu.Unlock()

	before := len(vmm.calls())

	err := h.p.UpdateModelCredential(t.Context(), theInstance, aRefreshedCredential())
	if err == nil || !strings.Contains(err.Error(), "calls itself") {
		t.Fatalf("a VMM with another id was given a credential: %v", err)
	}

	if strings.Contains(err.Error(), refreshedSecret) {
		t.Errorf("the refusal quotes the credential: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}

	if err := h.p.UpdateModelCredential(t.Context(), "billet-no-such-lease", aRefreshedCredential()); err == nil {
		t.Error("a credential was given to a microVM that is not there")
	}

	if err := h.p.UpdateModelCredential(t.Context(), theInstance, agentauth.ModelCredential{}); err == nil {
		t.Error("an empty credential was sent")
	}
}
