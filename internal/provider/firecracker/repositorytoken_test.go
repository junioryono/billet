package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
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
// checkout, its VMM, and the receiver in its guest.
func launchedFork(t *testing.T) (*harness, *fakeVMM, *fakeReceiver) {
	t.Helper()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	return h, vmm, h.receiver
}

// heldToken reads a token's document as the receiver was handed it.
func heldToken(t *testing.T, doc []byte) agentauth.RepositoryToken {
	t.Helper()

	tok, err := agentauth.ParseRepositoryToken(string(doc))
	if err != nil {
		t.Fatalf("the receiver was handed a document no helper would read: %v", err)
	}

	return tok
}

// namesKey reports whether body names key at any depth: a metadata document that would
// hand the guest a value under that name.
func namesKey(body map[string]any, key string) bool {
	for k, v := range body {
		if k == key {
			return true
		}

		if inner, ok := v.(map[string]any); ok && namesKey(inner, key) {
			return true
		}
	}

	return false
}

// noTokenInMetadata fails when anything vmm was sent, the restore's PUT and every PATCH,
// names the token's old key or carries a token: the guest's metadata, which every process
// in it reads, never holds one (#1191). The kind delivered is named there, and is no key.
func noTokenInMetadata(t *testing.T, vmm *fakeVMM) {
	t.Helper()

	vmm.mu.Lock()
	defer vmm.mu.Unlock()

	for _, p := range vmm.puts {
		if p.path != "/mmds" {
			continue
		}

		raw, err := json.Marshal(p.body)
		if err != nil {
			t.Fatal(err)
		}

		if namesKey(p.body, "repository-token") || strings.Contains(string(raw), deliveredToken) ||
			strings.Contains(string(raw), renewedToken) {
			t.Errorf("the guest's metadata was sent its repository token by a %s: %s", p.method, raw)
		}
	}
}

// A RUNNING WORKSPACE'S REPOSITORY TOKEN IS PUSHED TO ITS GUEST'S RECEIVER, and its VMM is
// sent nothing (#1191): the metadata never holds it.
func TestARunningGuestsRepositoryTokenReachesItsReceiverAndNothingElse(t *testing.T) {
	t.Parallel()

	h, vmm, r := launchedFork(t)
	before := len(vmm.calls())

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken()); err != nil {
		t.Fatalf("UpdateRepositoryToken: %v", err)
	}

	if got := vmm.calls()[before:]; len(got) != 0 {
		t.Errorf("the VMM was sent %v for a token's renewal", got)
	}

	held := r.heldTokens()
	if len(held) != 1 {
		t.Fatalf("the receiver was handed %d tokens, want 1", len(held))
	}

	if got := heldToken(t, held[0]); got.Token.Reveal() != renewedToken || got.Repository != "acme/widgets" {
		t.Errorf("the receiver holds %v", got)
	}

	noTokenInMetadata(t, vmm)
}

// ONLY A WORKSPACE'S FORK RECORDED PROVED UNIQUE AND RELEASED, OF A GOLDEN WHOSE RECEIVER
// HOLDS A TOKEN, IS GIVEN ONE (#1001, #1191): a job's guest, a fork whose proof was never
// recorded, one never recorded released and one whose proof names an older barrier are
// each refused before its receiver is reached, and the refusal quotes no token.
// unprovedClause is the refusal of a fork never recorded proved unique and released.
const unprovedClause = "never recorded proved unique and released"

func TestARepositoryTokenReachesOnlyAProvedReleasedWorkspace(t *testing.T) {
	t.Parallel()

	job := newHarness(t)
	_, jobVMM := job.launch(t)
	before := len(jobVMM.calls())
	jobReceiver := &fakeReceiver{}
	job.p.secretsDialer = jobReceiver.dial

	if err := job.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken()); err == nil ||
		!strings.Contains(err.Error(), "not a workspace") || strings.Contains(err.Error(), renewedToken) {
		t.Errorf("a job's guest was given a token: %v", err)
	}

	if got := jobVMM.calls()[before:]; len(got) != 0 || jobReceiver.dialled() != 0 {
		t.Errorf("a job's VMM was asked %v and its receiver dialled %d times", got, jobReceiver.dialled())
	}

	for name, c := range map[string]struct {
		change func(*resources)
		// want is the refusal's sentinel, or with none its clause: a fork refused for what
		// its record says is never answered as one whose golden holds no token.
		want   error
		clause string
	}{
		"never recorded proved":   {func(res *resources) { res.Unique = nil }, nil, unprovedClause},
		"an empty proof":          {func(res *resources) { res.Unique = &uniqueRecord{} }, nil, unprovedClause},
		"never recorded released": {func(res *resources) { res.Released = false }, nil, unprovedClause},
		// THE HOST'S OWN RECORD OF WHOSE VMM IT IS, never the command's word: a jail
		// recorded for another workspace or another repository, or with no record of
		// either (from before them), is given none.
		"recorded for another workspace": {func(res *resources) {
			res.Workspace.WorkspaceID = strings.Repeat("e", 32)
		}, nil, "is not recorded as workspace"},
		"recorded for another repository": {func(res *resources) {
			res.Workspace.Repository = "acme/gadgets"
		}, nil, "so it is given no token for"},
		"recorded for no workspace": {func(res *resources) {
			res.Workspace.WorkspaceID, res.Workspace.Repository = "", ""
		}, nil, "is not recorded as workspace"},
		// A GOLDEN WHOSE GUEST READS ITS TOKEN FROM ITS METADATA is given none at all.
		"proved by an older barrier": {func(res *resources) { res.Unique.Barrier = guesthold.ForkRevision }, errTokenUnsupported, ""},
		"proved before revisions":    {func(res *resources) { res.Unique.Barrier = 0 }, errTokenUnsupported, ""},
	} {
		h, vmm, r := launchedFork(t)
		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		c.change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		before := len(vmm.calls())
		dials := r.dialled()

		err = h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken())
		if err == nil || strings.Contains(err.Error(), renewedToken) || (c.want != nil && !errors.Is(err, c.want)) ||
			(c.want == nil && (errors.Is(err, errTokenUnsupported) || !strings.Contains(err.Error(), c.clause))) {
			t.Errorf("a fork %s was given a token, or refused for another reason: %v", name, err)
		}

		if got := vmm.calls()[before:]; len(got) != 0 || r.dialled() != dials {
			t.Errorf("a fork %s: its VMM was asked %v and its receiver dialled %d times", name, got,
				r.dialled()-dials)
		}
	}
}

// A RENEWAL NAMING ANOTHER WORKSPACE THAN THE ONE THE JAIL WAS STARTED FOR IS REFUSED,
// before its receiver is reached: a token reaches only the workspace it was minted for, by
// the host's record, whatever compute the command paired it with.
func TestARepositoryTokenReachesOnlyItsOwnWorkspace(t *testing.T) {
	t.Parallel()

	h, _, r := launchedFork(t)
	dials := r.dialled()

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

	// A TOKEN A GUEST COULD NOT USE IS NEVER SENT, asked of a guest that would take it.
	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID,
		agentauth.RepositoryToken{}); err == nil || !strings.Contains(err.Error(), "agentauth: a repository token") {
		t.Errorf("an empty token: %v, want the token's own refusal", err)
	}

	if r.dialled() != dials {
		t.Errorf("the receiver was dialled %d times", r.dialled()-dials)
	}
}

// A RECEIVER'S ANSWER IS ITS GUEST'S WORD, AND NOTHING OF IT IS QUOTED: held is done; a
// refusal by its rules, or one that holds no token, is a golden older than this billet; and
// a refusal of its store, or no answer, is could-not-tell.
func TestAReceiversAnswerToATokenIsItsGuestsWord(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer guestsecrets.TokenAnswer
		want   error
	}{
		"its store refused": {guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused,
			Reason: guestsecrets.TokenReasonStore}, errTokenUnanswered},
		"a garbled exchange": {guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused,
			Reason: guestsecrets.TokenReasonMalformed}, errTokenUnanswered},
		"its rules refused": {guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused,
			Reason: guestsecrets.TokenReasonRules}, errTokenUnsupported},
		"it holds none": {guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused,
			Reason: guestsecrets.TokenReasonUnsupported}, errTokenUnsupported},
	} {
		h, _, r := launchedFork(t)
		r.answerTokens(func([]byte) guestsecrets.TokenAnswer { return c.answer })

		err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID, aRenewedToken())
		if !errors.Is(err, c.want) || strings.Contains(err.Error(), renewedToken) {
			t.Errorf("%s: answered %v, want %v quoting no token", name, err, c.want)
		}
	}

	// A RECEIVER THAT IS NOT THERE IS COULD-NOT-TELL.
	h, _, _ := launchedFork(t)
	h.p.secretsDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		return nil, errors.New("nothing listens")
	}

	if err := h.p.UpdateRepositoryToken(t.Context(), theInstance, theWorkspaceID,
		aRenewedToken()); !errors.Is(err, errTokenUnanswered) {
		t.Errorf("a receiver that is not there answered %v, want errTokenUnanswered", err)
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
			dials := h.receiver.dialled()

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

			if got := h.receiver.dialled() - dials; got != 0 {
				t.Errorf("another guest's receiver was dialled %d times", got)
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

// A WORKSPACE'S TOKEN IS HANDED OVER ONLY AFTER ITS FORK IS PROVED AND RELEASED, AND
// BEFORE ITS GUEST IS TOLD ITS CHECKOUT (#1001), TO ITS RECEIVER AND NEVER ITS METADATA
// (#1191): the restore's metadata names the delivery by kind alone, and the receiver is
// handed the token before checkout-bytes, the first thing the guest's agent waits for once
// its delivery stage has passed.
func TestAWorkspacesTokenReachesItsReceiverAfterItsProofAndBeforeItsCheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	r, launch := receiverOn(t, h)

	if _, err := launch(aTokenSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	vmm := r.vmm()

	body, ok := vmm.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	if got := metadataValue(body, "deliveries"); got != `[{"kind":"repository-token"}]` {
		t.Errorf("the restore's metadata names deliveries %v, want the token's kind alone", got)
	}

	noTokenInMetadata(t, vmm)

	r.mu.Lock()
	held, signalled, released := r.tokens, r.tokenSignalled, r.tokenReleased
	r.mu.Unlock()

	if len(held) != 1 || heldToken(t, held[0]).Token.Reveal() != deliveredToken {
		t.Fatalf("the receiver was handed %d tokens, want the one delivered", len(held))
	}

	if !released[0] || signalled[0] {
		t.Errorf("the token was handed over released %t, after the checkout was told %t; want released, before",
			released[0], signalled[0])
	}

	if i := patchIndex(patched(vmm), checkoutBytesKey); i < 0 {
		t.Error("the guest was never told its checkout")
	}

	// A WORKSPACE GIVEN NO TOKEN IS TOLD SO, and its receiver is handed none.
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

	if got := len(bare.receiver.heldTokens()); got != 0 {
		t.Errorf("a workspace given no token was handed %d", got)
	}
}

// A TOKEN ITS RECEIVER DID NOT TAKE LEAVES THE FORK RUNNING, ITS GUEST NOT YET TOLD ITS
// CHECKOUT, AND THE LAUNCH ASKED AGAIN DELIVERS IT: the checkout is marked by then, so the
// fork may hold its guest's writes and is never ended for it, and the failure quotes no
// token.
func TestATokenItsReceiverDidNotTakeIsDeliveredByTheReask(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	h.receiver.answerTokens(refuseTokens)

	vmm, err := launchWorkspace(t, h, aTokenSpec(t), want)
	if !errors.Is(err, errTokenUnanswered) || strings.Contains(err.Error(), deliveredToken) {
		t.Fatalf("a launch whose token was not taken = %v, want errTokenUnanswered, quoting no token", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("the fork whose token was not taken is found %t (%v), want it left running", found, err)
	}

	if i := patchIndex(patched(vmm), checkoutBytesKey); i >= 0 {
		t.Fatal("the guest was told its checkout though its token was never taken")
	}

	h.receiver.answerTokens(nil)

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	asked := len(patched(vmm))
	pushed := len(h.receiver.heldTokens())

	inst, err := h.p.LaunchWorkspace(t.Context(), aTokenSpec(t), "gold-1", want)
	if err != nil || inst == nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	// A GUEST THAT TOOK ITS TOKEN IS NEVER SAID TO HOLD NONE.
	if inst.TokenUnsupported {
		t.Error("a launch whose guest took its token answered token-unsupported")
	}

	signals := 0

	for _, p := range patched(vmm)[asked:] {
		if p.path == "/mmds" && checkoutSignal(p) != "" {
			signals++
		}
	}

	if tokens := len(h.receiver.heldTokens()) - pushed; tokens != 1 || signals != 1 {
		t.Errorf("the re-ask pushed %d tokens and told the guest %d times, want 1 and 1", tokens, signals)
	}

	noTokenInMetadata(t, vmm)
}

// A FORK OF A GOLDEN WHOSE GUEST READS ITS TOKEN FROM ITS METADATA IS ENDED BEFORE ITS
// CHECKOUT IS MARKED, AND ITS START NAMES THE GOLDEN TO BUILD AGAIN (#1191): no token
// reaches a guest's metadata any more, so it could never clone or push, and asking again
// of the same golden changes nothing.
func TestAGoldenOlderThanTheTokensRevisionIsRefusedBeforeItsCheckout(t *testing.T) {
	t.Parallel()

	for name, revision := range map[string]int{
		"forks, no token": guesthold.ForkRevision, "homes, no token": guesthold.HomesRevision,
		"the first": guesthold.MinBarrierRevision,
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)

		h.hold.mu.Lock()
		h.hold.revision = revision
		h.hold.mu.Unlock()

		vmm, err := launchWorkspace(t, h, aTokenSpec(t), want)
		if !errors.Is(err, errTokenUnsupported) || !strings.Contains(err.Error(), "build the golden again") ||
			strings.Contains(err.Error(), deliveredToken) {
			t.Errorf("%s: a start on an older golden answered %v, want errTokenUnsupported", name, err)
		}

		if got := len(h.receiver.heldTokens()); got != 0 {
			t.Errorf("%s: a guest that holds no token was handed %d", name, got)
		}

		if vmm != nil {
			if i := patchIndex(patched(vmm), checkoutBytesKey); i >= 0 {
				t.Errorf("%s: the guest was told its checkout", name)
			}

			noTokenInMetadata(t, vmm)
		}

		if _, found, ferr := h.p.Find(t.Context(), theInstance); ferr != nil || found {
			t.Errorf("%s: the fork is found %t (%v), want it ended", name, found, ferr)
		}
	}
}

// A FORK MARKED BY AN EARLIER BILLET WHOSE GOLDEN HOLDS NO TOKEN IS NEVER ENDED OVER IT, AND
// ITS LAUNCH ASKED AGAIN SAYS SO (#1191): its checkout may hold its guest's writes, so it goes
// on handed no token, its guest told its checkout, and the launch answers TokenUnsupported
// rather than an error the plane would ask again for ever.
func TestAMarkedForkWhoseGoldenHoldsNoTokenGoesOnWithout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	h.receiver.answerTokens(refuseTokens)

	// MARKED, AND LEFT RUNNING, its token not taken; then recorded as an earlier billet's
	// fork of a golden whose guest holds none.
	vmm, err := launchWorkspace(t, h, aTokenSpec(t), want)
	if !errors.Is(err, errTokenUnanswered) {
		t.Fatalf("the first launch = %v, want errTokenUnanswered", err)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if !res.CheckoutMarked {
		t.Fatal("the first launch left the checkout unmarked, so this stages nothing")
	}

	res.Unique.Barrier = guesthold.ForkRevision
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.receiver.answerTokens(nil)

	asked := len(patched(vmm))
	pushed := len(h.receiver.heldTokens())

	inst, err := h.p.LaunchWorkspace(t.Context(), aTokenSpec(t), "gold-1", want)
	if err != nil || inst == nil || !inst.TokenUnsupported {
		t.Fatalf("the launch asked again = %+v, %v; want it answered, saying its guest holds no token", inst, err)
	}

	if got := len(h.receiver.heldTokens()) - pushed; got != 0 {
		t.Errorf("a guest that holds no token was handed %d", got)
	}

	signals := 0

	for _, p := range patched(vmm)[asked:] {
		if p.path == "/mmds" && checkoutSignal(p) != "" {
			signals++
		}
	}

	if signals != 1 {
		t.Errorf("the guest was told its checkout %d times, want 1", signals)
	}

	if _, found, ferr := h.p.Find(t.Context(), theInstance); ferr != nil || !found {
		t.Errorf("the marked fork is found %t (%v), want it running", found, ferr)
	}

	noTokenInMetadata(t, vmm)
}

// A LAUNCH WHOSE RECEIVER REFUSES ITS TOKEN, ITS CHECKOUT MARKED, GOES ON AND SAYS SO (#1191):
// a refusal of the token as one it cannot hold is answered as a deliver answers it, never as
// a start that failed and is asked again for ever; one it could not be told about is asked
// again.
func TestALaunchWhoseReceiverCannotHoldItsTokenGoesOnAndSaysSo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		reason      string
		unsupported bool
	}{
		"rules":       {guestsecrets.TokenReasonRules, true},
		"unsupported": {guestsecrets.TokenReasonUnsupported, true},
		"store":       {guestsecrets.TokenReasonStore, false},
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)
		h.receiver.answerTokens(func([]byte) guestsecrets.TokenAnswer {
			return guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused, Reason: c.reason}
		})

		h.mu.Lock()
		h.onJailer = func(id string) { h.serveVMM(t, id) }
		h.mu.Unlock()

		inst, err := h.p.LaunchWorkspace(t.Context(), aTokenSpec(t), "gold-1", want)

		switch {
		case c.unsupported && (err != nil || inst == nil || !inst.TokenUnsupported):
			t.Errorf("%s: a launch whose receiver cannot hold its token = %+v, %v; want it answered, saying so", name,
				inst, err)
		case !c.unsupported && !errors.Is(err, errTokenUnanswered):
			t.Errorf("%s: a launch whose receiver did not take its token = %v, want errTokenUnanswered", name, err)
		}

		if _, found, ferr := h.p.Find(t.Context(), theInstance); ferr != nil || !found {
			t.Errorf("%s: the marked fork is found %t (%v), want it running", name, found, ferr)
		}
	}
}
