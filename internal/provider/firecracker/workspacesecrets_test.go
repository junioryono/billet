package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacesecret"
)

const deliveredValue = "VALUE-DELIVERED-DO-NOT-LEAK"

func aSecretSet(sequence int64) guestsecrets.Set {
	return guestsecrets.Set{Epoch: 3, Sequence: sequence, Entries: []workspacesecret.Delivered{
		{Target: workspacesecret.TargetEnv, Name: "API_KEY", Value: workspacesecret.NewValue([]byte(deliveredValue))},
	}}
}

// fakeReceiver is every guest's secrets' receiver, answering over a pipe as answer says,
// and recording what it was handed and what the VMM had been sent by then.
type fakeReceiver struct {
	mu       sync.Mutex
	answer   func(guestsecrets.Set) guestsecrets.Answer
	received []guestsecrets.Set
	// signalled says, at each push, whether the guest had been told its checkout yet, and
	// released whether its hold had proved it unique and released it.
	signalled []bool
	released  []bool
	dials     int
	vmm       func() *fakeVMM
	hold      *fakeHold
	// homes are the home documents pushed, with what the guest had been told and whether
	// it was released at each; homeAnswer answers them, nil mounting each.
	homes         [][]byte
	homeSignalled []bool
	homeReleased  []bool
	homeAnswer    func([]byte) guestsecrets.HomeAnswer
	// tokens are the repository tokens' documents pushed (#1191), with what the guest had
	// been told and whether it was released at each; tokenAnswer answers them, nil holding
	// each.
	tokens         [][]byte
	tokenSignalled []bool
	tokenReleased  []bool
	tokenAnswer    func([]byte) guestsecrets.TokenAnswer
}

func (f *fakeReceiver) dial(_ context.Context, _ string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	f.dials++
	f.mu.Unlock()

	node, guest := net.Pipe()

	go func() {
		defer guest.Close()

		// told and released are what the guest had been told and whether its hold released
		// it, read as the exchange arrives.
		state := func() (bool, bool) {
			told := false

			if f.vmm != nil {
				if v := f.vmm(); v != nil {
					for _, p := range patched(v) {
						told = told || (p.path == "/mmds" && checkoutSignal(p) != "")
					}
				}
			}

			released := false

			if f.hold != nil {
				f.hold.mu.Lock()
				released = f.hold.proved[theInstance] && f.hold.released[theInstance]
				f.hold.mu.Unlock()
			}

			return told, released
		}

		if err := guestsecrets.Receive(guest, guestsecrets.Handlers{Set: func(s guestsecrets.Set) guestsecrets.Answer {
			told, released := state()

			f.mu.Lock()
			defer f.mu.Unlock()

			f.received = append(f.received, s)
			f.signalled = append(f.signalled, told)
			f.released = append(f.released, released)

			if f.answer != nil {
				return f.answer(s)
			}

			return guestsecrets.Answer{Outcome: guestsecrets.Applied}
		}, Home: func(doc []byte) guestsecrets.HomeAnswer {
			told, released := state()

			f.mu.Lock()
			defer f.mu.Unlock()

			f.homes = append(f.homes, slices.Clone(doc))
			f.homeSignalled = append(f.homeSignalled, told)
			f.homeReleased = append(f.homeReleased, released)

			if f.homeAnswer != nil {
				return f.homeAnswer(doc)
			}

			return guestsecrets.HomeAnswer{Outcome: guestsecrets.Mounted}
		}, Token: func(doc []byte) guestsecrets.TokenAnswer {
			told, released := state()

			f.mu.Lock()
			defer f.mu.Unlock()

			f.tokens = append(f.tokens, slices.Clone(doc))
			f.tokenSignalled = append(f.tokenSignalled, told)
			f.tokenReleased = append(f.tokenReleased, released)

			if f.tokenAnswer != nil {
				return f.tokenAnswer(doc)
			}

			return guestsecrets.TokenAnswer{Outcome: guestsecrets.Held}
		}}); err != nil {
			return
		}
	}()

	return node, nil
}

// answerTokens makes answer the receiver's answer to every token from now on, nil holding
// each.
func (f *fakeReceiver) answerTokens(answer func([]byte) guestsecrets.TokenAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.tokenAnswer = answer
}

// heldTokens are the token documents the receiver was handed, in order.
func (f *fakeReceiver) heldTokens() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.tokens)
}

// refuseTokens is a receiver that could not write a token to its store.
func refuseTokens([]byte) guestsecrets.TokenAnswer {
	return guestsecrets.TokenAnswer{Outcome: guestsecrets.TokenRefused, Reason: guestsecrets.TokenReasonStore}
}

// dialled is how many times the receiver was dialled.
func (f *fakeReceiver) dialled() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.dials
}

// secretsHarness is a checkout harness whose guests' receivers are r, and whose launches
// keep the VMM they started where r can read it.
func secretsHarness(t *testing.T) (*harness, *fakeReceiver, func(spec provider.Spec) (*provider.Instance, error)) {
	t.Helper()

	h, _ := checkoutHarness(t)
	r, launch := receiverOn(t, h)

	return h, r, launch
}

// receiverOn gives h's guests the receiver it answers, and a launch that keeps the VMM it
// started where the receiver can read it.
func receiverOn(t *testing.T, h *harness) (*fakeReceiver, func(spec provider.Spec) (*provider.Instance, error)) {
	t.Helper()

	want := publishWorkspaceGolden(t, h)

	var (
		mu  sync.Mutex
		vmm *fakeVMM
	)

	r := &fakeReceiver{vmm: func() *fakeVMM { mu.Lock(); defer mu.Unlock(); return vmm }, hold: h.hold}
	h.receiver, h.p.secretsDialer = r, r.dial

	launch := func(spec provider.Spec) (*provider.Instance, error) {
		h.mu.Lock()
		h.onJailer = func(id string) {
			v := h.serveVMM(t, id)

			mu.Lock()
			vmm = v
			mu.Unlock()
		}
		h.mu.Unlock()

		return h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want)
	}

	return r, launch
}

func aSecretsSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	set := aSecretSet(1)
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Secrets: &set}

	return spec
}

// A WORKSPACE'S SECRETS ARE PUSHED ONLY AFTER ITS FORK IS PROVED AND RELEASED, AND BEFORE
// ITS GUEST IS TOLD ITS CHECKOUT (#1008): the restore's metadata carries no value and names
// no secrets' kind, so an older agent reads what it always did, and the receiver is handed
// the set whole before checkout-bytes.
func TestASetIsPushedAfterReleaseAndBeforeTheCheckout(t *testing.T) {
	t.Parallel()

	_, r, launch := secretsHarness(t)

	inst, err := launch(aSecretsSpec(t))
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if inst.Secrets.NotReceived || inst.Secrets.Held != nil {
		t.Errorf("a set the guest applied was answered %+v", inst.Secrets)
	}

	r.mu.Lock()
	received, signalled, released := r.received, r.signalled, r.released
	r.mu.Unlock()

	if len(received) != 1 || len(received[0].Entries) != 1 ||
		string(received[0].Entries[0].Value.Reveal()) != deliveredValue {
		t.Fatalf("the receiver was handed %v", received)
	}

	if signalled[0] {
		t.Error("the set was pushed after the guest was told its checkout")
	}

	if !released[0] {
		t.Error("the set was pushed to a fork its hold had not proved unique and released")
	}

	v := r.vmm()

	body, ok := v.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	if got := metadataValue(body, "deliveries"); got != "[]" {
		t.Errorf("the restore's metadata names deliveries %v, want none: secrets are never named there", got)
	}

	told := false

	for _, p := range patched(v) {
		raw, err := json.Marshal(p.body)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(raw), deliveredValue) {
			t.Errorf("a value reached the guest's metadata: %s %s", p.path, raw)
		}

		told = told || (p.path == "/mmds" && checkoutSignal(p) != "")
	}

	if !told {
		t.Error("the guest was never told its checkout")
	}
}

// A GUEST WHOSE PROOF NAMES AN OLDER BARRIER RUNS NO RECEIVER, and is pushed nothing: a
// start goes on, answered NotReceived for a set that is not empty, and an empty set is
// answered as one it holds, since it never held any.
func TestAGuestThatRunsNoReceiverIsPushedNothing(t *testing.T) {
	t.Parallel()

	h, r, launch := secretsHarness(t)
	h.hold.mu.Lock()
	h.hold.revision = 1
	h.hold.mu.Unlock()

	inst, err := launch(aSecretsSpec(t))
	if err != nil {
		t.Fatalf("a start on an older golden, with a set, failed: %v", err)
	}

	if !inst.Secrets.NotReceived {
		t.Errorf("a start on an older golden answered %+v, without saying its set was not received", inst.Secrets)
	}

	empty := guestsecrets.Set{Epoch: 3, Sequence: 2}

	out, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, empty)
	if err != nil || out.NotReceived {
		t.Errorf("the empty set to an older golden = %+v, %v; want it held, nothing to remove", out, err)
	}

	out, err = h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, aSecretSet(3))
	if err != nil || !out.NotReceived {
		t.Errorf("a set to an older golden = %+v, %v; want NotReceived", out, err)
	}

	if n := r.dialled(); n != 0 {
		t.Errorf("a guest that runs no receiver was dialled %d times", n)
	}
}

// ONLY A WORKSPACE'S FORK RECORDED PROVED UNIQUE AND RELEASED, BY THE HOST'S OWN RECORD,
// IS HANDED A SET, and the refusal quotes no value.
func TestASetReachesOnlyAProvedReleasedWorkspace(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		change func(*resources)
		says   string
	}{
		"never recorded proved":          {func(res *resources) { res.Unique = nil }, "never recorded proved unique"},
		"never recorded released":        {func(res *resources) { res.Released = false }, "never recorded proved unique"},
		"recorded for another workspace": {func(res *resources) { res.Workspace.WorkspaceID = strings.Repeat("e", 32) }, "not recorded as workspace"},
		"a browser session's":            {func(res *resources) { res.Browser = "session" }, "only a workspace is given"},
	} {
		h, r, launch := secretsHarness(t)

		if _, err := launch(aCheckoutSpec(t)); err != nil {
			t.Fatalf("LaunchWorkspace: %v", err)
		}

		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		c.change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		_, err = h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, aSecretSet(2))
		if err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), deliveredValue) {
			t.Errorf("a fork %s was handed a set: %v, want it refused saying %q", name, err, c.says)
		}

		if r.dialled() != 0 {
			t.Errorf("the receiver of a fork %s was dialled", name)
		}
	}
}

// A PUSH NOT ANSWERED LEAVES THE FORK RUNNING, never told its checkout and never ended:
// whether its guest holds the set cannot be told, and the start is asked again rather
// than answered as one that started nothing, which would end the workspace's create.
func TestAnUnansweredPushLeavesTheForkRunningAndAsksAgain(t *testing.T) {
	t.Parallel()

	h, r, launch := secretsHarness(t)
	r.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonStore}
	}

	_, err := launch(aSecretsSpec(t))
	if !errors.Is(err, errSecretsUnanswered) || strings.Contains(err.Error(), deliveredValue) {
		t.Fatalf("a start whose push was refused = %v, want errSecretsUnanswered", err)
	}

	inst, found, ferr := h.p.Find(t.Context(), theInstance)
	if ferr != nil || !found || !inst.Running {
		t.Errorf("the fork whose push was refused is %+v, %t, %v; want it left running", inst, found, ferr)
	}

	for _, p := range patched(r.vmm()) {
		if p.path == "/mmds" && checkoutSignal(p) != "" {
			t.Error("a fork whose set was not taken was told its checkout")
		}
	}

	// ASKED AGAIN, the receiver answering now: the start finishes on the fork it left.
	r.mu.Lock()
	r.answer = nil
	r.mu.Unlock()

	if _, err := launch(aSecretsSpec(t)); err != nil {
		t.Fatalf("the start asked again: %v", err)
	}

	if n := r.dialled(); n != 2 {
		t.Errorf("the receiver was dialled %d times, want once a start", n)
	}
}

// A GUEST THAT KEPT A NEWER SET SAYS WHICH, and the push is done.
func TestAGuestThatKeptANewerSetSaysWhich(t *testing.T) {
	t.Parallel()

	h, r, launch := secretsHarness(t)

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	r.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Superseded, Held: guestsecrets.Set{Epoch: 8, Sequence: 1}}
	}

	out, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, aSecretSet(2))
	if err != nil || out.Held == nil || out.Held.Epoch != 8 {
		t.Errorf("a superseded push = %+v, %v; want the newer set named", out, err)
	}
}

// NO STREAM A NODE RELAYS REACHES THE RECEIVER: only the provider's own push does.
func TestNoStreamReachesTheSecretsReceiver(t *testing.T) {
	t.Parallel()

	h, _, launch := secretsHarness(t)

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if _, err := h.p.DialGuest(t.Context(), theInstance, guestsecrets.Port); err == nil ||
		!strings.Contains(err.Error(), "secrets' receiver") {
		t.Errorf("a stream reached the receiver's port: %v", err)
	}
}

// A SET THE GUEST'S OWN RULES REFUSE IS AN OLDER GOLDEN'S BILLET, which asking again
// never changes: answered as one that cannot receive it, the start going on, where a
// refusal to store it is could-not-tell.
func TestASetTheGuestsRulesRefuseIsNotReceived(t *testing.T) {
	t.Parallel()

	h, r, launch := secretsHarness(t)

	if _, err := launch(aCheckoutSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// AN OLDER GOLDEN'S RULES refuse a set with values, and take the empty set, as every
	// rule does.
	r.mu.Lock()
	r.answer = func(s guestsecrets.Set) guestsecrets.Answer {
		if len(s.Entries) > 0 {
			return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonRules}
		}

		return guestsecrets.Answer{Outcome: guestsecrets.Applied}
	}
	r.mu.Unlock()

	if out, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, aSecretSet(2)); err != nil ||
		!out.NotReceived {
		t.Errorf("a set the guest's rules refuse = %+v, %v; want NotReceived", out, err)
	}

	// CLEARED OF WHAT IT HELD BEFORE, under the refused set's own number.
	r.mu.Lock()
	received := slices.Clone(r.received)
	r.mu.Unlock()

	if last := received[len(received)-1]; len(received) < 2 || len(last.Entries) != 0 || !last.Same(aSecretSet(2)) {
		t.Errorf("after its rules refused a set, the guest was sent %v, want the empty set under its number", received)
	}

	// THE EMPTY SET REFUSED is no older golden's word, since every rule takes it: it is
	// could-not-tell, never a set not received.
	r.mu.Lock()
	r.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonRules}
	}
	r.mu.Unlock()

	empty := guestsecrets.Set{Epoch: 3, Sequence: 3}

	if out, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, empty); !errors.Is(err,
		errSecretsUnanswered) || out.NotReceived {
		t.Errorf("the empty set refused by the guest's rules = %+v, %v; want errSecretsUnanswered", out, err)
	}

	r.mu.Lock()
	r.answer = func(guestsecrets.Set) guestsecrets.Answer {
		return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonStore}
	}
	r.mu.Unlock()

	if _, err := h.p.DeliverWorkspaceSecrets(t.Context(), theInstance, theWorkspaceID, aSecretSet(3)); !errors.Is(err,
		errSecretsUnanswered) {
		t.Errorf("a set the guest could not store = %v, want errSecretsUnanswered", err)
	}
}
