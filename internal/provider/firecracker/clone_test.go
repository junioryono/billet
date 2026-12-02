package firecracker

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/provider"
)

// aCloneSpec is a create's launch asking its guest to clone the workspace's repository, beside
// its token, as a clone is only ever asked.
func aCloneSpec(t *testing.T, ref string) provider.Spec {
	t.Helper()

	spec := aTokenSpec(t)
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
// jail whose record names another repository is asked to clone that one.
func TestTheCloneNamesTheRepositoryTheHostRecorded(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.CheckoutMarked, res.Workspace.Repository = false, "acme/recorded"

	before := len(patched(vmm))

	if err := h.p.askCloneLocked(t.Context(), j, &res, &provider.CheckoutClone{Ref: "main"}); err != nil {
		t.Fatalf("askCloneLocked: %v", err)
	}

	asked := patched(vmm)[before:]

	i := patchIndex(asked, checkoutCloneKey)
	if i < 0 {
		t.Fatal("a guest never asked to clone was not asked")
	}

	if got, err := guestclone.ParseRequest([]byte(metadataValue(asked[i].body, checkoutCloneKey))); err != nil ||
		got.Repository != "acme/recorded" {
		t.Errorf("the clone names %q, want the jail's recorded acme/recorded", got.Repository)
	}

	if !recordedClone(t, h) {
		t.Error("the jail does not record its guest asked to clone")
	}
}

// A GUEST ASKED TO CLONE IS NEVER ASKED AGAIN: a launch whose answer was lost, asked
// again, writes nothing more of the clone, since the guest may be reading the key.
func TestAGuestAskedToCloneIsNeverAskedAgain(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "feature"), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	if i := patchIndex(patched(vmm)[before:], checkoutCloneKey); i >= 0 {
		t.Fatal("a launch asked again wrote the clone again")
	}
}

// A CLONE THAT COULD NOT BE ASKED FOR KEEPS ITS FORK (#1150): a PATCH of the key the VMM
// refused is could-not-tell, so the fork is left running, its checkout neither marked nor
// told, and the launch asked again asks, marks and tells, never ending the create.
func TestACloneThatCouldNotBeAskedForKeepsItsForkForTheReask(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm = h.serveVMM(t, id)
		vmm.mu.Lock()
		vmm.failMetadataKey = checkoutCloneKey
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); !errors.Is(err,
		errCloneUnasked) {
		t.Fatalf("a launch whose clone could not be asked for = %v, want errCloneUnasked", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("the fork is found %t (%v), want it left running", found, err)
	}

	if i := patchIndex(patched(vmm), checkoutBytesKey); i >= 0 {
		t.Fatal("the guest was told its checkout though its clone was never asked for")
	}

	vmm.mu.Lock()
	vmm.failMetadataKey = ""
	vmm.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	again := patched(vmm)[before:]
	if asked, told := patchIndex(again, checkoutCloneKey), patchIndex(again, checkoutBytesKey); asked < 0 ||
		told < asked {
		t.Errorf("the launch asked again asked the clone at %d and told the checkout at %d", asked, told)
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

		if _, err := io.WriteString(guest, f.line+"\n"); err != nil {
			return
		}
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

// A CLONE IS ASKED ONLY BESIDE A TOKEN (#1150): a launch carrying a clone and no token, as a
// plane never sends but a node must not trust, writes no request, and its VMM is answered
// as never asked.
func TestACloneWithoutATokenIsNeverAsked(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	spec := aCheckoutSpec(t)
	spec.Workspace.Clone = &provider.CheckoutClone{Ref: "main"}

	vmm, err := launchWorkspace(t, h, spec, want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if i := patchIndex(patched(vmm), checkoutCloneKey); i >= 0 {
		t.Fatalf("a clone with no token was asked at PATCH %d", i)
	}

	if got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); err != nil || !got.NotAsked {
		t.Errorf("CloneOutcome = %+v, %v; want NotAsked", got, err)
	}
}

// A REQUEST AN EARLIER LAUNCH MAY HAVE WRITTEN IS WITHDRAWN BY ONE THAT ASKS NONE (#1150):
// its key is set empty, which the guest reads as no clone, before the guest is told its
// checkout, and until then what became of the clone cannot be told.
func TestARequestThatMayHaveBeenWrittenIsWithdrawnByALaunchAskingNone(t *testing.T) {
	t.Parallel()

	h, vmm := launchedFork(t)
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.CheckoutMarked, res.CloneRequested, res.CloneAsked = false, true, false

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); err == nil {
		t.Fatal("a clone that may or may not have been asked for was answered")
	}

	before := len(patched(vmm))

	if err := h.p.askCloneLocked(t.Context(), j, &res, nil); err != nil {
		t.Fatalf("askCloneLocked: %v", err)
	}

	withdrawn := patched(vmm)[before:]

	i := patchIndex(withdrawn, checkoutCloneKey)
	if i < 0 || metadataValue(withdrawn[i].body, checkoutCloneKey) != "" {
		t.Fatalf("the request was not withdrawn: %v", withdrawn)
	}

	if got, err := resourcesOf(j); err != nil || got.CloneRequested || got.CloneAsked {
		t.Errorf("after the withdrawal the jail records requested %t, asked %t (%v)", got.CloneRequested,
			got.CloneAsked, err)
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

// A CLONE WHOSE TOKEN NEVER REACHED ITS GUEST IS WITHDRAWN BY A LAUNCH CARRYING NONE
// (#1150): the guest is told its checkout only after the token, so it never read the
// request, which a tokenless retry withdraws rather than let it be read without its token.
func TestACloneWhoseTokenNeverArrivedIsWithdrawnByATokenlessRetry(t *testing.T) {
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

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err == nil {
		t.Fatal("a launch whose token could not be delivered succeeded")
	}

	if i := patchIndex(patched(vmm), checkoutCloneKey); i < 0 {
		t.Fatal("the first launch never asked the clone, so the retry proves nothing")
	}

	if i := patchIndex(patched(vmm), checkoutBytesKey); i >= 0 {
		t.Fatal("the guest was told its checkout though its token never arrived")
	}

	vmm.mu.Lock()
	vmm.failMetadataKey = ""
	vmm.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	// THE RETRY CARRIES NO TOKEN, its repository's refused by GitHub meanwhile.
	spec := aCheckoutSpec(t)
	spec.Workspace.Clone = &provider.CheckoutClone{Ref: "main"}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want); err != nil {
		t.Fatalf("the tokenless launch asked again: %v", err)
	}

	again := patched(vmm)[before:]

	withdrawn, told := patchIndex(again, checkoutCloneKey), patchIndex(again, checkoutBytesKey)
	if withdrawn < 0 || metadataValue(again[withdrawn].body, checkoutCloneKey) != "" || told < withdrawn {
		t.Fatalf("the request was withdrawn at %d and the checkout told at %d: %v", withdrawn, told, again)
	}

	if got, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); err != nil || !got.NotAsked {
		t.Errorf("CloneOutcome = %+v, %v; want NotAsked", got, err)
	}
}

// A CLONE ASKED BESIDE ITS DELIVERED TOKEN IS NEVER WITHDRAWN (#1150): its guest may be
// reading the request, so a tokenless launch asked again leaves the key as it is.
func TestATokenedCloneIsNeverWithdrawnByATokenlessRetry(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCloneSpec(t, "main"), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	spec := aCheckoutSpec(t)
	spec.Workspace.Clone = &provider.CheckoutClone{Ref: "main"}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want); err != nil {
		t.Fatalf("the tokenless launch asked again: %v", err)
	}

	if i := patchIndex(patched(vmm)[before:], checkoutCloneKey); i >= 0 {
		t.Fatal("a tokenless launch asked again rewrote a clone its guest may be reading")
	}

	if !recordedClone(t, h) {
		t.Error("the jail no longer records its guest asked to clone")
	}
}

// A WITHDRAWAL THAT ENDS PARTWAY NEVER LEAVES A RECORD SAYING ASKED OVER A KEY EMPTIED
// (#1150): its record after the empty write failing, the request reads as one that may or
// may not be in the metadata, which says could-not-tell, and a launch asking the clone
// again writes it again, before the guest is told its checkout.
func TestAWithdrawalEndedPartwayIsAskedAgain(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("a directory without write permission refuses nothing to root")
	}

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

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err == nil {
		t.Fatal("a launch whose token could not be delivered succeeded")
	}

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	// THE WITHDRAWAL'S EMPTY WRITE LANDS, and the jail then refuses the record after it.
	dir := h.p.jailFor(theInstance).dir()

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	vmm.mu.Lock()
	vmm.failMetadataKey = ""
	vmm.onPatch = func() {
		if last := vmm.puts[len(vmm.puts)-1]; namesMetadataKey(last.body, checkoutCloneKey) &&
			metadataValue(last.body, checkoutCloneKey) == "" {
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Error(err)
			}
		}
	}
	vmm.mu.Unlock()

	tokenless := aCheckoutSpec(t)
	tokenless.Workspace.Clone = &provider.CheckoutClone{Ref: "main"}

	if _, err := h.p.LaunchWorkspace(t.Context(), tokenless, "gold-1", want); !errors.Is(err, errCloneUnasked) {
		t.Fatalf("a withdrawal whose record failed = %v, want errCloneUnasked", err)
	}

	vmm.mu.Lock()
	vmm.onPatch = nil
	vmm.mu.Unlock()

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || !res.CloneRequested || res.CloneAsked {
		t.Fatalf("after a withdrawal ended partway the jail records requested %t, asked %t (%v), want requested and "+
			"not asked", res.CloneRequested, res.CloneAsked, err)
	}

	h.p.cloneDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
		t.Error("a request withdrawn partway was asked of its guest")

		return nil, errors.New("no guest is asked")
	}

	if _, err := h.p.CloneOutcome(t.Context(), theInstance, theWorkspaceID); !errors.Is(err,
		provider.ErrWorkspaceNotRunning) {
		t.Errorf("a request withdrawn partway = %v, want could-not-tell (ErrWorkspaceNotRunning)", err)
	}

	h.p.cloneDialer = nil

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCloneSpec(t, "main"), "gold-1", want); err != nil {
		t.Fatalf("the launch asking the clone again: %v", err)
	}

	again := patched(vmm)[before:]

	asked, told := patchIndex(again, checkoutCloneKey), patchIndex(again, checkoutBytesKey)
	if asked < 0 || metadataValue(again[asked].body, checkoutCloneKey) == "" || told < asked {
		t.Fatalf("the clone was asked again at %d and the checkout told at %d: %v", asked, told, again)
	}
}
