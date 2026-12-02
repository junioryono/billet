package firecracker

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/provider"
)

// aCloneSpec is a create's launch asking its guest to clone the workspace's repository.
func aCloneSpec(t *testing.T, ref string) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	spec.Workspace.Clone = &provider.CheckoutClone{Ref: ref}

	return spec
}

// patchIndex is the index in patches of the first PATCH naming key, -1 for none.
func patchIndex(patches []recordedPut, key string) int {
	return slices.IndexFunc(patches, func(p recordedPut) bool { return namesMetadataKey(p.body, key) })
}

// recordedClone is the jail's record of whether its guest was asked to clone.
func recordedClone(t *testing.T, h *harness) bool {
	t.Helper()

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	return res.CloneAsked
}

// A CREATE'S CLONE IS IN THE GUEST'S METADATA BEFORE IT IS TOLD ITS CHECKOUT (#1150),
// since its agent reads the key only once the checkout is mounted, and an absence then
// is final; and it names the workspace's repository and its owner's ref.
func TestACreatesCloneIsAskedBeforeItsGuestIsToldItsCheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCloneSpec(t, "feature/x"), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	patches := patched(vmm)
	asked, told := patchIndex(patches, checkoutCloneKey), patchIndex(patches, checkoutBytesKey)

	if asked < 0 || told < 0 || asked > told {
		t.Fatalf("the clone was asked at PATCH %d and the checkout told at %d; want the clone first", asked, told)
	}

	got, err := guestclone.ParseRequest([]byte(metadataValue(patches[asked].body, checkoutCloneKey)))
	if err != nil || got != (guestclone.Request{Repository: "acme/widgets", Ref: "feature/x"}) {
		t.Fatalf("the guest would read the clone %+v, %v", got, err)
	}

	if !recordedClone(t, h) {
		t.Error("the jail does not record its guest asked to clone")
	}
}

// A LAUNCH WITH NO CLONE (a fork's, or one from a plane that asks none) WRITES NO KEY,
// and its VMM is answered as never asked, without its guest being asked anything.
func TestALaunchWithNoCloneAsksNoneAndSaysSo(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)

	if i := patchIndex(patched(vmm), checkoutCloneKey); i >= 0 {
		t.Fatalf("a launch with no clone wrote one at PATCH %d", i)
	}

	h.p.cloneDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		t.Error("a VMM never asked to clone was asked what became of its clone")

		return nil, errors.New("not reached")
	}

	got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID)
	if err != nil || !got.NotAsked {
		t.Fatalf("CloneOutcome = %+v, %v; want NotAsked", got, err)
	}
}

// A CHECKOUT AN EARLIER LAUNCH ALREADY MARKED WITHOUT ASKING IS NEVER ASKED LATER: its
// guest may have been told it, and passed the stage that reads the key, so a key written
// now would be read by nothing and the clone would wait for good.
func TestACheckoutMarkedWithoutAskingIsNeverAskedLater(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("the first launch: %v", err)
	}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	if i := patchIndex(patched(vmm)[before:], checkoutCloneKey); i >= 0 {
		t.Fatal("a launch asked again of a checkout already marked wrote a clone")
	}

	if recordedClone(t, h) {
		t.Error("the jail records a clone asked of a guest that may never read it")
	}
}

// THE CLONE NAMES THE REPOSITORY THE HOST RECORDED FOR THE JAIL, never the command's: a
// launch asked again of a jail whose record names another writes that one.
func TestTheCloneNamesTheRepositoryTheHostRecorded(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Workspace.Repository = "acme/recorded"

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	again := patched(vmm)[before:]

	i := patchIndex(again, checkoutCloneKey)
	if i < 0 {
		t.Fatal("a launch asked again of a guest asked to clone did not ask again")
	}

	if got, _ := guestclone.ParseRequest([]byte(metadataValue(again[i].body, checkoutCloneKey))); got.Repository !=
		"acme/recorded" {
		t.Errorf("the clone names %q, want the jail's recorded acme/recorded", got.Repository)
	}
}

// A GUEST WHOSE PROOF NAMES AN OLDER BARRIER CLONES NOTHING, so it is asked nothing, and
// its golden is said to predate the clone rather than waited on.
func TestAGuestOlderThanTheCloneIsAskedNothingAndSaidToPredateIt(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	h.hold.mu.Lock()
	h.hold.revision = 2
	h.hold.mu.Unlock()

	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want)
	if err != nil {
		t.Fatalf("a create on an older golden failed: %v", err)
	}

	if i := patchIndex(patched(vmm), checkoutCloneKey); i >= 0 {
		t.Fatalf("a guest that clones nothing was asked to at PATCH %d", i)
	}

	got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID)
	if err != nil || !got.GoldenPredates {
		t.Fatalf("CloneOutcome = %+v, %v; want GoldenPredates", got, err)
	}
}

// fakeCloneService answers a status exchange with its line, counting the asks.
type fakeCloneService struct {
	line  string
	asked atomic.Int64
}

func (f *fakeCloneService) dial(context.Context, string) (io.ReadWriteCloser, error) {
	f.asked.Add(1)

	node, guest := net.Pipe()

	go func() {
		defer guest.Close()

		buf := make([]byte, 64)
		if _, err := guest.Read(buf); err != nil {
			return
		}

		_, _ = io.WriteString(guest, f.line+"\n")
	}()

	return node, nil
}

// WHAT BECAME OF THE CLONE IS THE GUEST'S WORD, carried whole, and an answer that is not
// one of its words is could-not-tell, never quoted.
func TestTheClonesOutcomeIsTheGuestsWordAndNothingElse(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	commit := strings.Repeat("ab", 20)
	guest := &fakeCloneService{line: `{"state":"cloned","commit":"` + commit + `"}`}
	h.p.cloneDialer = guest.dial

	got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID)
	if err != nil || got.Outcome != (guestclone.Outcome{State: guestclone.Cloned, Commit: commit}) ||
		got.GoldenPredates || got.NotAsked {
		t.Fatalf("CloneOutcome = %+v, %v", got, err)
	}

	guest.line = `{"state":"refused","reason":"fatal: secret-in-git-output"}`

	if got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); err == nil ||
		!errors.Is(err, guestclone.ErrUnanswered) || strings.Contains(err.Error(), "secret-in-git-output") {
		t.Fatalf("an answer that is no outcome = %+v, %v; want ErrUnanswered, unquoted", got, err)
	}
}

// ONLY THE NAMED WORKSPACE'S FORK, PROVED AND RELEASED, IS ASKED: another workspace's,
// one never proved or never released, and a browser session's are refused before their
// guest is reached.
func TestTheClonesOutcomeIsAskedOnlyOfItsOwnProvedFork(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*resources){
		"never recorded proved":   func(res *resources) { res.Unique = nil },
		"never recorded released": func(res *resources) { res.Released = false },
		"a browser session's":     func(res *resources) { res.Browser = strings.Repeat("b", 32) },
		"another workspace's":     func(res *resources) { res.Workspace.WorkspaceID = strings.Repeat("e", 32) },
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)

		if _, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want); err != nil {
			t.Fatalf("%s: LaunchWorkspace: %v", name, err)
		}

		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		guest := &fakeCloneService{line: `{"state":"pending"}`}
		h.p.cloneDialer = guest.dial

		if got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); err == nil {
			t.Errorf("%s: CloneOutcome = %+v, want it refused", name, got)
		}

		if guest.asked.Load() != 0 {
			t.Errorf("%s: the guest was asked", name)
		}
	}
}

// THE CLONE'S STATUS SERVICE IS THE PROVIDER'S TO ASK: no stream a node relays reaches
// its port.
func TestNoStreamReachesTheClonesStatusService(t *testing.T) {
	t.Parallel()

	h, _ := launchedFork(t)

	if _, err := h.p.DialGuest(t.Context(), theInstance, guestclone.Port); !errors.Is(err, errCloneStatusPort) {
		t.Fatalf("DialGuest(%d) = %v, want it refused as the clone's status service", guestclone.Port, err)
	}
}
