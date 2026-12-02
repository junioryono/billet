package firecracker

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// refreshedSecret is a credential mergeMetadata hands a guest, as the repository
// token's renewal does.
const refreshedSecret = "REFRESHED-SECRET-DO-NOT-LEAK"

// mergeCredentialKey is the key the merge is tested under.
const mergeCredentialKey = "a-credential"

// mergeCredential merges refreshedSecret into theInstance's metadata.
func mergeCredential(t *testing.T, h *harness) error {
	t.Helper()

	return h.p.mergeMetadata(t.Context(), theInstance, mergeCredentialKey, refreshedSecret, "credential")
}

// A RUNNING GUEST'S CREDENTIAL IS REPLACED BY ONE PATCH OF THE ONE KEY: a merge that
// keeps the runner's registration and everything else it was given (measured on
// v1.16.1), asked of the VMM that says it is the jail's.
func TestARunningGuestsCredentialIsReplacedAndNothingElse(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	before := len(vmm.calls())

	if err := mergeCredential(t, h); err != nil {
		t.Fatalf("mergeMetadata: %v", err)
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

	if doc, ok := billet[mergeCredentialKey].(string); !ok || doc != refreshedSecret {
		t.Fatalf("the patch carries no credential: %v", billet)
	}
}

// A VMM THAT IS NOT THE JAIL'S IS NEVER HANDED A CREDENTIAL, and neither is one
// that is not there or not this deployment's, and nothing malformed is sent at all.
func TestACredentialReachesOnlyTheJailsOwnVMM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	vmm.mu.Lock()
	vmm.id = "someone-else"
	vmm.mu.Unlock()

	before := len(vmm.calls())

	err := mergeCredential(t, h)
	if err == nil || !strings.Contains(err.Error(), "does not call itself") {
		t.Fatalf("a VMM with another id was given a credential: %v", err)
	}

	if strings.Contains(err.Error(), "someone-else") {
		t.Errorf("the refusal quotes what the VMM called itself: %v", err)
	}

	if strings.Contains(err.Error(), refreshedSecret) {
		t.Errorf("the refusal quotes the credential: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}

	if err := h.p.mergeMetadata(t.Context(), "billet-0000000000000000", mergeCredentialKey, refreshedSecret,
		"credential"); err == nil || !strings.Contains(err.Error(), "there is no microVM") {
		t.Errorf("a microVM that is not there: %v", err)
	}
}

// A VMM THAT REFUSES THE CREDENTIAL BY ECHOING IT HAS NOTHING OF ITS ANSWER QUOTED.
func TestAVMMsRefusalOfACredentialIsNotQuoted(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)

	vmm.mu.Lock()
	vmm.refuse["/mmds"] = "refused " + refreshedSecret
	vmm.mu.Unlock()

	err := mergeCredential(t, h)
	if err == nil || !strings.Contains(err.Error(), "took its credential could not be told") {
		t.Fatalf("a refused PATCH answered %v", err)
	}

	if strings.Contains(err.Error(), refreshedSecret) || strings.Contains(err.Error(), "refused ") {
		t.Errorf("the VMM's answer is in the error: %v", err)
	}
}

// THE CREDENTIAL GOES ONLY TO A SOCKET THE JAIL'S ACCOUNT ANSWERS, asked for the
// jail's own uid, and never to a jail of another deployment's or one whose account
// was never recorded.
func TestACredentialIsNeverGivenToAnotherAccountsVMM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)
	before := len(vmm.calls())

	peers := &refusingPeers{}
	h.p.apiAs = peers.client

	if err := mergeCredential(t, h); !errors.Is(err, errVMMPeer) {
		t.Errorf("a socket another account answers: %v, want errVMMPeer", err)
	}

	if uids := peers.builtFor(); len(uids) != 1 || uids[0] != 900000 {
		t.Errorf("the checked client was built for %v, want the jail's 900000", uids)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v", got)
	}

	for name, tc := range map[string]struct {
		stage func(t *testing.T, h *harness)
		want  string
	}{
		"another deployment's": {func(t *testing.T, h *harness) {
			t.Helper()

			if err := os.WriteFile(h.p.jailFor(theInstance).ownerFile(), []byte("fedcba9876543210fedcba9876543210\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "belongs to deployment"},
		"no recorded account": {func(t *testing.T, h *harness) {
			t.Helper()

			if err := os.Remove(h.p.jailFor(theInstance).resourceFile()); err != nil {
				t.Fatal(err)
			}
		}, "has no recorded account"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launch(t)
			before := len(vmm.calls())

			tc.stage(t, h)

			if err := mergeCredential(t, h); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v, want it to say %q", err, tc.want)
			}

			if got := vmm.calls()[before:]; len(got) != 0 {
				t.Errorf("the VMM was sent %v", got)
			}
		})
	}
}
