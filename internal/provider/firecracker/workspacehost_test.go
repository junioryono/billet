package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

// The fake disk's workspace volumes: a volume is mapped at theCheckoutDevice.

const (
	theWorkspaceID    = "0123456789abcdef0123456789abcdef"
	theCheckout       = workspaceVolumePrefix + theWorkspaceID
	theCheckoutDevice = "/dev/rbd9"
	theCheckoutBytes  = int64(40 << 30) // not the configured size, which the guest is never told
)

func (d *fakeDisk) volumeCall(call string, err error) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.volumeCalls = append(d.volumeCalls, call)

	return err
}

func (d *fakeDisk) calledVolumes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.volumeCalls)
}

func (d *fakeDisk) ClaimWorkspaceVolume(_ context.Context, name, deployment string, size int64) error {
	d.mu.Lock()
	err, hook := d.claimErr, d.onClaim
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	return d.volumeCall(fmt.Sprintf("claim %s %s %d", name, deployment, size), err)
}

func (d *fakeDisk) MapWorkspaceVolume(_ context.Context, name, deployment string) (string, error) {
	d.mu.Lock()
	err, hook := d.mapErr, d.onMap
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	if err := d.volumeCall("map "+name+" "+deployment, err); err != nil {
		return "", err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.mapAnswers) > 0 {
		answer := d.mapAnswers[0]
		d.mapAnswers = d.mapAnswers[1:]

		return answer, nil
	}

	return theCheckoutDevice, nil
}

func (d *fakeDisk) UnmapWorkspaceVolume(_ context.Context, name, deployment string) error {
	d.mu.Lock()
	err, hook := d.unmapErr, d.onUnmap
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	return d.volumeCall("unmap "+name+" "+deployment, err)
}

func (d *fakeDisk) MarkWorkspaceVolumeAttached(_ context.Context, name, deployment string) error {
	d.mu.Lock()
	err := d.markErr
	if err == nil {
		d.attached = true
	}
	d.mu.Unlock()

	return d.volumeCall("mark "+name+" "+deployment, err)
}

func (d *fakeDisk) WorkspaceVolumeAttached(_ context.Context, _, _ string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.attached, d.attachedErr
}

func (d *fakeDisk) DiscardWorkspaceVolume(_ context.Context, name, deployment string) error {
	d.mu.Lock()
	err, hook := d.discardVolumeErr, d.onDiscardVolume
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	return d.volumeCall("discard "+name+" "+deployment, err)
}

// heldDisks is which devices are held open now, by the checkout harness's openDisk.
type heldDisks struct {
	mu   sync.Mutex
	open map[string]int
}

func (d *heldDisks) holding(device string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.open[device] > 0
}

type heldDisk struct {
	d      *heldDisks
	device string
}

func (h heldDisk) Sync() error { return nil }

func (h heldDisk) Close() error {
	h.d.mu.Lock()
	defer h.d.mu.Unlock()

	h.d.open[h.device]--

	return nil
}

// checkoutHarness is a workspace harness whose slots hold a device only once one is
// placed in them (the fake mknod writes "device node", the placeholder is empty), whose
// checkout device is theCheckoutBytes, and whose held devices are observed.
func checkoutHarness(t *testing.T) (*harness, *workspaceHost) {
	t.Helper()

	h, w, _ := checkoutHarnessHolding(t)

	return h, w
}

func checkoutHarnessHolding(t *testing.T) (*harness, *workspaceHost, *heldDisks) {
	t.Helper()

	h, w, held, _ := checkoutHarnessOn(t)

	return h, w, held
}

// checkoutHarnessOn is checkoutHarnessHolding with the namespace its workspace is made in.
func checkoutHarnessOn(t *testing.T) (*harness, *workspaceHost, *heldDisks, *fakeNS) {
	t.Helper()

	h, w, ns := workspaceHarness(t)

	held := &heldDisks{open: map[string]int{}}
	h.p.openDisk = func(device string) (diskHandle, error) {
		held.mu.Lock()
		defer held.mu.Unlock()

		held.open[device]++

		return heldDisk{d: held, device: device}, nil
	}

	h.p.slotHolds = func(slot, _ string) bool {
		raw, err := os.ReadFile(slot)

		return err == nil && string(raw) == "device node"
	}
	h.p.deviceBytes = func(device string) (int64, error) {
		if device != theCheckoutDevice {
			return 0, fmt.Errorf("no such device %s", device)
		}

		return theCheckoutBytes, nil
	}

	// A RECEIVER IN EVERY GUEST, which a workspace's repository token reaches (#1191).
	h.receiver = &fakeReceiver{hold: h.hold}
	h.p.secretsDialer = h.receiver.dial

	return h, w, held, ns
}

// aCheckoutSpec is a workspace launch with its own checkout that should succeed.
func aCheckoutSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aWorkspaceSpec(t)
	spec.Workspace.WorkspaceID, spec.Workspace.Volume = theWorkspaceID, theCheckout
	spec.Workspace.Owner, spec.Workspace.Organisation, spec.Workspace.Repository = "octo", "acme", "acme/widgets"

	return spec
}

// launchWorkspace launches spec from gold-1 against a fake VMM, answering the VMM the
// restore started (nil when none was).
func launchWorkspace(t *testing.T, h *harness, spec provider.Spec, want provider.SnapshotEvidence) (*fakeVMM,
	error,
) {
	t.Helper()

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	_, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want)

	return vmm, err
}

// patched lists each PATCH the VMM was sent, as "path key=value" for the keys a test
// names, in order.
func patched(v *fakeVMM) []recordedPut {
	v.mu.Lock()
	defer v.mu.Unlock()

	var out []recordedPut

	for _, p := range v.puts {
		if p.method == "PATCH" {
			out = append(out, p)
		}
	}

	return out
}

// checkoutSignal is the checkout-bytes a PATCH of /mmds carried, "" for none.
func checkoutSignal(p recordedPut) string {
	latest, ok := p.body["latest"].(map[string]any)
	if !ok {
		return ""
	}

	meta, ok := latest["meta-data"].(map[string]any)
	if !ok {
		return ""
	}

	billet, ok := meta["billet"].(map[string]any)
	if !ok {
		return ""
	}

	value, ok := billet[checkoutBytesKey].(string)
	if !ok {
		return ""
	}

	return value
}

// A WORKSPACE IS RESTORED WITH NOTHING IN ITS SLOTS, AND ITS CHECKOUT ATTACHED ONCE IT
// RUNS: claimed for this deployment before anything records it, recorded in its
// resources before it is mapped, swapped into slot 0 and the VMM's answer recorded as
// the attachment, and only then the guest told its size, read from the device. Its own
// metadata says it is a workspace and carries nothing of a job's.
func TestAWorkspaceGetsItsOwnCheckoutAfterTheRestore(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	recorded := func() resources {
		res, err := resourcesOf(h.p.jailFor(theInstance))
		if err != nil {
			t.Errorf("read the jail's resources: %v", err)
		}

		return res
	}

	var atClaim, atMap resources

	h.disk.mu.Lock()
	h.disk.onClaim = func() { atClaim = recorded() }
	h.disk.onMap = func() { atMap = recorded() }
	h.disk.mu.Unlock()

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if atClaim.Checkout != "" || atMap.Checkout != theCheckout || atMap.CheckoutDevice != "" {
		t.Errorf("at the claim the jail named %q, at the map %q (attached %q); want nothing, then the checkout, "+
			"unattached", atClaim.Checkout, atMap.Checkout, atMap.CheckoutDevice)
	}

	if got := recorded(); got.CheckoutDevice != theCheckoutDevice {
		t.Errorf("after the launch the attachment recorded is %q, want %s", got.CheckoutDevice, theCheckoutDevice)
	}

	if got, want := h.disk.calledVolumes(), []string{
		fmt.Sprintf("claim %s %s %d", theCheckout, h.p.owner, int64(h.p.cfg.WorkspaceVolume)),
		"map " + theCheckout + " " + h.p.owner,
		// AGAIN, WITH THE DEVICE HELD OPEN, so the answer stays true through the swap.
		"map " + theCheckout + " " + h.p.owner,
		// MARKED, JUST BEFORE THE GUEST IS TOLD.
		"mark " + theCheckout + " " + h.p.owner,
	}; !slices.Equal(got, want) {
		t.Errorf("the store was asked %q, want %q", got, want)
	}

	// THE SLOT AFTER THE GUEST RUNS, AND THE SIGNAL AFTER THE SLOT.
	var order []string

	for _, p := range patched(vmm) {
		switch {
		case p.path == "/vm" && p.body["state"] == "Resumed":
			order = append(order, "resumed")
		case p.path == "/drives/cache0":
			order = append(order, "cache0 "+fmt.Sprint(p.body["path_on_host"]))
		case p.path == "/mmds" && checkoutSignal(p) != "":
			order = append(order, "signal "+checkoutSignal(p))
		}
	}

	if want := []string{"resumed", "cache0 /cache0", "signal 42949672960"}; !slices.Equal(order, want) {
		t.Errorf("the checkout went in as %q, want %q", order, want)
	}

	raw, err := os.ReadFile(h.p.jailFor(theInstance).volumePath(checkoutSlot))
	if err != nil || string(raw) != "device node" {
		t.Errorf("slot 0 holds %q, %v, want the checkout's device node", raw, err)
	}

	// ITS OWN METADATA: a workspace, for whom, and nothing a job's agent would act on.
	body, ok := vmm.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	latest, ok := body["latest"].(map[string]any)
	meta, metaOK := latest["meta-data"].(map[string]any)
	billet, billetOK := meta["billet"].(map[string]any)

	if !ok || !metaOK || !billetOK {
		t.Fatalf("the restore's metadata has no latest/meta-data/billet: %v", body)
	}
	if billet["workload"] != "workspace" || billet["workspace"] != theWorkspaceID ||
		billet["repository"] != "acme/widgets" || billet["checkout-dir"] != "/work/acme/widgets" ||
		billet["guest-attach"] != "1" {
		t.Errorf("the workspace's metadata is %v, want it named a workspace, for whom, where its checkout is, "+
			"and its terminal asked for", billet)
	}

	for _, key := range []string{"jit-config", "command", "cache-token", checkoutBytesKey} {
		if _, has := billet[key]; has {
			t.Errorf("the restore's metadata carries %s", key)
		}
	}
}

// A LAUNCH ASKED AGAIN FINISHES, never restores again: the fork is found, a slot that
// already holds the checkout is not swapped under a guest that may have mounted it, and
// the guest is told again.
func TestALaunchAskedAgainFinishesWithoutRestoringOrSwapping(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	before := patched(vmm)

	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	var swaps, signals int

	for _, p := range patched(vmm)[len(before):] {
		switch {
		case p.path == "/drives/cache0":
			swaps++
		case p.path == "/mmds" && checkoutSignal(p) == "42949672960":
			signals++
		}
	}

	if swaps != 0 || signals != 1 {
		t.Errorf("asked again, it swapped the slot %d times and told the guest %d, want 0 and 1", swaps, signals)
	}
}

// A FORK WHOSE CHECKOUT CANNOT BE ATTACHED IS ENDED, and the error says so: its VMM, its
// namespace and its root disk go, the mapping it may have is let go of, and nothing is
// left for a caller to mistake for a workspace.
func TestAForkWhoseCheckoutCannotBeAttachedIsEnded(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		stage func(*harness)
		// recorded is whether the checkout was named in the jail before the failure,
		// and so whether the ended fork's teardown lets go of a mapping of it.
		recorded bool
	}{
		"a volume another deployment holds": {stage: func(h *harness) {
			h.disk.mu.Lock()
			h.disk.claimErr = errors.New("ceph: the volume is deployment dep-2's")
			h.disk.mu.Unlock()
		}},
		"a volume open elsewhere": {stage: func(h *harness) {
			h.disk.mu.Lock()
			h.disk.mapErr = errors.New("ceph: the workspace volume is open elsewhere")
			h.disk.mu.Unlock()
		}, recorded: true},
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)
		tc.stage(h)

		_, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
		if err == nil || !strings.Contains(err.Error(), "was ended") {
			t.Errorf("%s: LaunchWorkspace = %v, want the fork ended", name, err)
		}

		if _, found, ferr := h.p.Find(t.Context(), theInstance); found || ferr != nil {
			t.Errorf("%s: after the refusal the fork is found %t, %v", name, found, ferr)
		}

		// A VOLUME A REFUSED CLAIM NAMED IS NEVER UNMAPPED: it may be another deployment's.
		if calls := h.disk.calledVolumes(); slices.Contains(calls, "unmap "+theCheckout+" "+h.p.owner) !=
			tc.recorded {
			t.Errorf("%s: the ended fork's teardown asked %q, want an unmap %t", name, calls, tc.recorded)
		}

		assertNothingClaimed(t, h)
	}
}

// A FORK WHOSE CHECKOUT THIS LAUNCH ATTACHED, AND WHOSE GUEST IT COULD NOT YET TELL, IS
// KEPT: its record says attached, so it is never ended on a launch's failure, and the
// launch asked again finishes it by telling the guest.
func TestAnAttachedForkWhoseGuestWasNotToldIsFinishedByTheReask(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	var vmm *fakeVMM

	// THE SIGNAL IS REFUSED, once the guest runs: the checkout is attached and marked,
	// and the guest may have been told, so the fork is left running.
	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm = h.serveVMM(t, id)

		vmm.mu.Lock()
		vmm.onPatch = func() {
			if last := vmm.puts[len(vmm.puts)-1]; last.path == "/vm" {
				vmm.refuse["/mmds"] = "the metadata store is busy"
			}
		}
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	_, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want)
	if err == nil || !strings.Contains(err.Error(), "left running") {
		t.Fatalf("a launch that attached, marked and could not tell the guest = %v, want it left running", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.CheckoutDevice != theCheckoutDevice ||
		!res.CheckoutMarked {
		t.Fatalf("the attachment recorded is %q, marked %t (%v), want %s, marked", res.CheckoutDevice,
			res.CheckoutMarked, err, theCheckoutDevice)
	}

	vmm.mu.Lock()
	delete(vmm.refuse, "/mmds")
	vmm.onPatch = nil
	vmm.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again: %v", err)
	}

	signals := 0
	for _, p := range patched(vmm) {
		if p.path == "/mmds" && checkoutSignal(p) == "42949672960" {
			signals++
		}
	}

	if signals != 1 {
		t.Errorf("the guest was told %d times, want once, by the launch asked again", signals)
	}
}

// A LAUNCH THAT IS NOT A WORKSPACE'S WITH ITS OWN CHECKOUT IS REFUSED BEFORE ANYTHING IS
// ASKED: a job, no workspace, an id that is not one, and a volume that is not the
// workspace's own.
func TestALaunchWithoutItsOwnCheckoutIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*provider.Spec){
		"a job": func(s *provider.Spec) {
			s.Workload, s.Workspace, s.JITConfig = provider.WorkloadJob, nil, "jit"
		},
		"no workspace": func(s *provider.Spec) { s.Workspace = nil },
		"a repository with no checkout path": func(s *provider.Spec) {
			s.Workspace.Repository = "acme/.."
		},
		"an id that is not one": func(s *provider.Spec) { s.Workspace.WorkspaceID = "ws-1" },
		"another's volume": func(s *provider.Spec) {
			s.Workspace.Volume = workspaceVolumePrefix + "fedcba9876543210fedcba9876543210"
		},
		"no volume": func(s *provider.Spec) { s.Workspace.Volume = "" },
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)

		spec := aCheckoutSpec(t)
		change(&spec)

		vmm, err := launchWorkspace(t, h, spec, want)
		if err == nil {
			t.Errorf("%s: LaunchWorkspace succeeded", name)
		}

		// REFUSED BEFORE ANY VMM IS STARTED, not by a restore that fails after.
		if vmm != nil {
			t.Errorf("%s: a VMM was started for a launch refused", name)
		}

		if calls := h.disk.calledVolumes(); len(calls) != 0 {
			t.Errorf("%s: the store was asked %q", name, calls)
		}

		assertNothingClaimed(t, h)
	}
}

// A RESTORE ATTACHES NO CHECKOUT: a workspace spec naming one is refused by Restore,
// which only LaunchWorkspace's restore, its volume cleared, gets past.
func TestARestoreIsNeverAskedToAttachACheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aCheckoutSpec(t), want); err == nil ||
		!strings.Contains(err.Error(), "only LaunchWorkspace attaches") {
		t.Errorf("Restore of a workspace with a volume = %v, want it refused", err)
	}

	assertNothingClaimed(t, h)
}

// A WORKSPACE'S DESTROY LETS GO OF ITS CHECKOUT ONLY ONCE ITS VMM IS GONE, AND KEEPS IT:
// nothing is discarded, and a mapping that will not go keeps the jail, which names it,
// and is no proof the microVM is gone.
func TestDestroyingAWorkspaceLetsGoOfItsCheckoutAfterItsVMM(t *testing.T) {
	t.Parallel()

	h, w := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// THE VETH GOES ONLY PAST THE STOP'S PROOF (Destroy), so one deleted by the time of
	// the unmap says the unmap came after it too.
	var vmmGoneFirst bool

	h.disk.mu.Lock()
	h.disk.unmapErr = errors.New("rbd: unmap failed: (16) Device or resource busy")
	h.disk.onUnmap = func() { vmmGoneFirst = w.at("del bw-0") >= 0 }
	h.disk.mu.Unlock()

	teardown, err := h.p.Destroy(t.Context(), theInstance)
	if err == nil || teardown != provider.TeardownRequested {
		t.Fatalf("Destroy with a mapping that will not go = %v, %v, want no proof", teardown, err)
	}

	if !vmmGoneFirst {
		t.Error("the checkout was unmapped before its VMM was proved gone")
	}

	if _, statErr := os.Stat(h.p.jailFor(theInstance).dir()); statErr != nil {
		t.Errorf("the jail that names the checkout was removed: %v", statErr)
	}

	h.disk.mu.Lock()
	h.disk.unmapErr = nil
	h.disk.mu.Unlock()

	if teardown, err := h.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("Destroy asked again = %v, %v, want it stopped", teardown, err)
	}

	// THE RETRY ASKED THE UNMAP AGAIN, rather than finding its jail gone and nothing to do.
	unmaps := 0
	for _, call := range h.disk.calledVolumes() {
		if call == "unmap "+theCheckout+" "+h.p.owner {
			unmaps++
		}
	}

	if unmaps != 2 {
		t.Errorf("two destroys asked %d unmaps of the checkout, want 2", unmaps)
	}

	for _, call := range h.disk.calledVolumes() {
		if strings.HasPrefix(call, "discard") {
			t.Errorf("a destroy discarded the workspace's volume: %q", call)
		}
	}

	assertNothingClaimed(t, h)
}

// A DISCARD REMOVES ONLY THE WORKSPACE'S OWN VOLUME, FOR THIS DEPLOYMENT, AND REFUSES
// GENERATIONS IT CANNOT YET KEEP rather than leave them. It lets go of this host's
// mappings of the volume first, which a map the kernel finished after the teardown's
// unmap leaves, and one that will not let go stops it.
func TestDiscardingAWorkspaceRemovesOnlyItsOwnVolume(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, nil); err != nil {
		t.Fatalf("DiscardWorkspace: %v", err)
	}

	if got := h.disk.calledVolumes(); !slices.Equal(got, []string{
		"unmap " + theCheckout + " " + h.p.owner, "discard " + theCheckout + " " + h.p.owner,
	}) {
		t.Errorf("the store was asked %q", got)
	}

	stuck, _ := checkoutHarness(t)

	stuck.disk.mu.Lock()
	stuck.disk.unmapErr = errors.New("ceph: the device is busy")
	stuck.disk.mu.Unlock()

	if err := stuck.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, nil); err == nil {
		t.Error("a discard whose mapping would not let go succeeded")
	}

	if got := stuck.disk.calledVolumes(); slices.ContainsFunc(got, func(c string) bool {
		return strings.HasPrefix(c, "discard ")
	}) {
		t.Errorf("a discard went on past a mapping that would not let go: %q", got)
	}

	for name, call := range map[string]func() error{
		"another's volume": func() error {
			return h.p.DiscardWorkspace(t.Context(), theWorkspaceID, workspaceVolumePrefix+"ffff", nil)
		},
		"an id that is not one": func() error {
			return h.p.DiscardWorkspace(t.Context(), "ws-1", workspaceVolumePrefix+"ws-1", nil)
		},
		"a generation": func() error {
			return h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{"g1"})
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: DiscardWorkspace succeeded", name)
		}
	}

	if got := h.disk.calledVolumes(); len(got) != 2 {
		t.Errorf("a refused discard reached the store: %q", got)
	}
}

// A NODE THAT CANNOT RUN A WORKSPACE SAYS WHY, AS ErrWorkspaceNotReady: no range for its
// veths, or a disk that keeps no checkout volumes. One that can answers nil.
func TestAWorkspaceIsReadyOnlyWhereEverythingItNeedsIs(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	if err := h.p.WorkspaceReady(t.Context()); err != nil {
		t.Fatalf("WorkspaceReady on a node with everything: %v", err)
	}

	noPool, _ := checkoutHarness(t)
	noPool.p.pool = netip.Prefix{}

	noVolumes, _ := checkoutHarness(t)
	noVolumes.p.disk = struct {
		RootDisk
		GoldenRootDisk
	}{noVolumes.disk, noVolumes.disk}

	for name, h := range map[string]*harness{"no range": noPool, "no volumes": noVolumes} {
		if err := h.p.WorkspaceReady(t.Context()); !errors.Is(err, provider.ErrWorkspaceNotReady) {
			t.Errorf("%s: WorkspaceReady = %v, want ErrWorkspaceNotReady", name, err)
		}
	}
}

// THIS BACKEND TAKES VIEWS AND FORKS (#1150) AND SUSPENDS AND RESUMES NOTHING YET (#514),
// so it is a WorkspaceForker and no WorkspaceSuspender: its node says it forks and never
// that it suspends, and no suspend is ever placed here (#1070). The day it suspends, it
// answers RestoredReleased too, which that interface carries, and this test changes with it.
func TestThisBackendForksAndIsNoWorkspaceSuspender(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)

	if _, suspends := any(h.p).(provider.WorkspaceSuspender); suspends {
		t.Error("the Firecracker provider is a WorkspaceSuspender before it suspends anything (#514)")
	}

	if _, forks := any(h.p).(provider.WorkspaceForker); !forks {
		t.Error("the Firecracker provider is no WorkspaceForker (#1150)")
	}
}

// A SWAP WHOSE PATCH WAS NEVER ANSWERED IS MADE AGAIN: the device node is renamed into
// the slot before the PATCH, so a node that died between them leaves a slot that holds
// the device while the VMM still has the placeholder open. Only the attachment recorded
// after the VMM's answer lets a re-asked launch skip the PATCH.
func TestASwapWhosePatchWasNeverAnsweredIsMadeAgain(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// THE CRASH'S STATE: the slot holds the device, and no answer was recorded.
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.CheckoutDevice = ""
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	before := len(patched(vmm))

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	swaps := 0
	for _, p := range patched(vmm)[before:] {
		if p.path == "/drives/cache0" {
			swaps++
		}
	}

	if swaps != 1 {
		t.Fatalf("a re-asked launch whose PATCH was never answered swapped the slot %d times, want 1", swaps)
	}

	if got, err := resourcesOf(j); err != nil || got.CheckoutDevice != theCheckoutDevice {
		t.Fatalf("after the swap was made again the attachment recorded is %q (%v)", got.CheckoutDevice, err)
	}
}

// A RE-ASKED LAUNCH OF A WORKSPACE WHOSE CHECKOUT IS ATTACHED NEVER ENDS IT: its guest may
// have written to its checkout, so a failure finishing the launch is answered and the
// VMM keeps running. It asks the store nothing.
func TestARelaunchOfAnAttachedWorkspaceLeavesItRunning(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	calls := len(h.disk.calledVolumes())

	vmm.mu.Lock()
	vmm.refuse = map[string]string{"/mmds": "the metadata service is busy"}
	vmm.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "left running") {
		t.Fatalf("a re-asked launch that could not tell the guest = %v, want it left running", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("after the failed re-ask the workspace is found %t (%v)", found, err)
	}

	if got := h.disk.calledVolumes(); len(got) != calls {
		t.Errorf("a re-asked launch of an attached workspace asked the store %q", got[calls:])
	}
}

// A CHECKOUT ANOTHER JAIL ON THIS HOST NAMES IS NEVER ATTACHED: one kernel mapping is one
// device whichever VMM opens it, so the store's watchers cannot show the second writer.
func TestACheckoutAnotherJailHoldsIsRefused(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	other := h.p.jailFor(provider.InstanceName("fedcba9876543210fedcba9876543210"))
	if err := os.MkdirAll(other.dir(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := h.p.writeResources(other, resources{UID: 1, GID: 1, Checkout: theCheckout}); err != nil {
		t.Fatal(err)
	}

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err == nil ||
		!strings.Contains(err.Error(), "still held by") {
		t.Fatalf("a launch of a checkout another jail names = %v, want it refused", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("after the refusal the fork is found %t (%v), want it ended", found, err)
	}
}

// A CHECKOUT WHOSE DEVICE MOVED BETWEEN ITS MAP AND THE SWAP IS NEVER SWAPPED IN: the
// kernel is asked again with the device held open, and a number now another's is
// refused, the fork ended, rather than a node made of whatever holds that number.
func TestACheckoutWhoseDeviceMovedIsNeverSwappedIn(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	h.disk.mu.Lock()
	h.disk.mapAnswers = []string{theCheckoutDevice, "/dev/rbd5"}
	h.disk.mu.Unlock()

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err == nil || !strings.Contains(err.Error(), "is now at") {
		t.Fatalf("a launch whose checkout moved = %v, want it refused", err)
	}

	if vmm != nil {
		for _, p := range patched(vmm) {
			if p.path == "/drives/cache0" {
				t.Errorf("the slot was swapped to a device that had moved")
			}
		}
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("after the refusal the fork is found %t (%v), want it ended", found, err)
	}
}

// A RE-ASKED LAUNCH WHOSE RECORD CANNOT BE READ ENDS NOTHING: whether its checkout is
// attached is not known, so its guest may have written to it, and the fork is left
// running with an error answered, wherever the unreadable record stopped it.
func TestARelaunchWhoseRecordCannotBeReadLeavesItRunning(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	j := h.p.jailFor(theInstance)

	saved, err := os.ReadFile(j.resourceFile())
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(j.resourceFile(), []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want)

	if restoreErr := os.WriteFile(j.resourceFile(), saved, 0o600); restoreErr != nil {
		t.Fatal(restoreErr)
	}

	if err == nil || !strings.Contains(err.Error(), "resource record") {
		t.Fatalf("a re-ask whose record could not be read = %v, want an error naming the record", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("after the re-ask the workspace is found %t (%v), want it running", found, err)
	}
}

// A RE-ASKED LAUNCH ON A CONTEXT THAT ENDED ENDS NOTHING: the lease's lock is not had, so
// the record that would prove the checkout never attached is never read, and an
// attached workspace is left running.
func TestARelaunchWhoseContextEndedLeavesItRunning(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := h.p.LaunchWorkspace(ended, aCheckoutSpec(t), "gold-1", want); err == nil {
		t.Fatal("a re-ask on a context that ended succeeded")
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("after the re-ask the workspace is found %t (%v), want it running", found, err)
	}
}

// A FORK ENDED ON A STALE PROOF NEVER ENDS ONE ATTACHED SINCE: the record that it was
// never attached is read again under the teardown's own hold of the lease's lock, so a
// launch asked twice at once that attached in one while the other failed keeps it.
func TestAFailedLaunchNeverEndsAForkAnotherAttachedSince(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	j := h.p.jailFor(theInstance)

	// WHAT THE CONCURRENT LAUNCH LEAVES, between this one's read and its teardown.
	h.disk.mu.Lock()
	h.disk.claimErr = errors.New("ceph: the pool did not answer")
	h.disk.onClaim = func() {
		res, err := resourcesOf(j)
		if err != nil {
			t.Errorf("read the record: %v", err)

			return
		}

		res.Checkout, res.CheckoutDevice, res.CheckoutMarked = theCheckout, theCheckoutDevice, true
		if err := h.p.writeResources(j, res); err != nil {
			t.Errorf("record the concurrent attachment: %v", err)
		}
	}
	h.disk.mu.Unlock()

	_, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if !errors.Is(err, errAttachedSince) {
		t.Fatalf("a failed launch of a fork another attached since = %v, want errAttachedSince", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("after the failed launch the fork is found %t (%v), want it running", found, err)
	}
}

// A FORK FOUND NOT EXECUTING THAT NO GUEST WAS EVER GIVEN ITS CHECKOUT IS RESTORED AFRESH
// in the same call (#1070): answered as an error, the plane would destroy a workspace
// still being created.
func TestAForkFoundNotExecutingBeforeItsCheckoutIsRestoredAfresh(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	// RESTORED, NEVER GIVEN ITS CHECKOUT, AND ITS VMM ENDED.
	vmm, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	vmm.stop()

	proofs := countEvents(h.hold.events(), "unique "+theInstance)

	inst, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil || inst == nil {
		t.Fatalf("a launch of a fork found not executing before its checkout = %v, want it restored afresh", err)
	}

	if got := countEvents(h.hold.events(), "unique "+theInstance); got != proofs+1 {
		t.Errorf("the launch asked %d proofs, want the fresh fork's one", got-proofs)
	}

	if found, ok, err := h.p.Find(t.Context(), theInstance); err != nil || !ok || !found.Running {
		t.Fatalf("after the launch the fork is found %t (%v), want it running", ok, err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.CheckoutDevice == "" {
		t.Errorf("the fresh fork holds no checkout: %q (%v)", res.CheckoutDevice, err)
	}
}

// A RESTORE CUT OFF BEFORE IT RECORDED ITS WORKSPACE IS ITS OWN, NOT ANOTHER GUEST'S
// (#1001): a node killed between claiming the jail's uid and tap and recording the
// workspace's network leaves a jail whose record names no workspace and no VMM, and the
// launch asked again tears it down and restores afresh rather than refusing it for ever.
func TestARestoreCutOffBeforeItsWorkspaceWasRecordedIsRestoredAfresh(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	vmm.stop()

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	// WHAT claimResources HAS WRITTEN BY THEN, and nothing after it.
	if err := h.p.writeResources(j, resources{UID: res.UID, GID: res.GID, Tap: res.Tap}); err != nil {
		t.Fatal(err)
	}

	if inst, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil || inst == nil {
		t.Fatalf("a launch over a restore cut off before its workspace was recorded = %v, want it restored afresh",
			err)
	}

	if found, ok, err := h.p.Find(t.Context(), theInstance); err != nil || !ok || !found.Running {
		t.Fatalf("after the launch the fork is found %t (%v), want it running", ok, err)
	}
}

// A FORK FOUND NOT EXECUTING IS TORN DOWN, ITS CHECKOUT KEPT, rather than asked to launch
// for ever: its end is proved, so the next ask finds nothing and nothing started.
func TestAForkFoundNotExecutingIsTornDown(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	vmm.stop()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "was not executing, and was torn down") {
		t.Fatalf("a launch of a fork whose VMM ended = %v, want it torn down", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("after the teardown the fork is found %t (%v), want it gone", found, err)
	}

	for _, call := range h.disk.calledVolumes() {
		if strings.HasPrefix(call, "discard") {
			t.Errorf("the ended fork's checkout was discarded: %q", call)
		}
	}
}

// THE CHECKOUT'S DEVICE IS HELD OPEN FROM BEFORE THE KERNEL IS ASKED AGAIN UNTIL THE VMM
// HAS IT, and let go of afterwards: held, it cannot be unmapped, so its number cannot
// be another image's by the time the slot is made of it.
func TestTheCheckoutsDeviceIsHeldThroughTheSwap(t *testing.T) {
	t.Parallel()

	h, _, held := checkoutHarnessHolding(t)
	want := publishWorkspaceGolden(t, h)

	maps := 0

	var atSecondMap, atPatch bool

	h.disk.mu.Lock()
	h.disk.onMap = func() {
		maps++
		if maps == 2 {
			atSecondMap = held.holding(theCheckoutDevice)
		}
	}
	h.disk.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm := h.serveVMM(t, id)

		vmm.mu.Lock()
		vmm.onPatch = func() {
			if held.holding(theCheckoutDevice) {
				atPatch = true
			}
		}
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if !atSecondMap || !atPatch {
		t.Errorf("the device was held at the second map %t and at the PATCH %t, want both", atSecondMap, atPatch)
	}

	if held.holding(theCheckoutDevice) {
		t.Error("the device is still held after the launch")
	}
}

// A FAILED LAUNCH WHOSE FORK'S RECORD WILL NOT READ ENDS NOTHING: the teardown's guard
// cannot prove the checkout never attached, so the fork is left running with the error.
func TestAFailedLaunchWhoseRecordWillNotReadEndsNothing(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	j := h.p.jailFor(theInstance)

	var saved []byte

	h.disk.mu.Lock()
	h.disk.claimErr = errors.New("ceph: the pool did not answer")
	h.disk.onClaim = func() {
		var err error
		if saved, err = os.ReadFile(j.resourceFile()); err != nil {
			t.Errorf("read the record: %v", err)
		}

		if err := os.WriteFile(j.resourceFile(), []byte("not a record"), 0o600); err != nil {
			t.Errorf("spoil the record: %v", err)
		}
	}
	h.disk.mu.Unlock()

	_, err := launchWorkspace(t, h, aCheckoutSpec(t), want)

	if err == nil || !strings.Contains(err.Error(), "left running") {
		t.Errorf("a failed launch whose record will not read = %v, want it left running", err)
	}

	if _, statErr := os.Stat(j.dir()); statErr != nil {
		t.Errorf("the fork's jail was removed: %v", statErr)
	}

	// NO TEARDOWN BEGAN: one that had stopped the VMM would have let its namespace go.
	if h.p.workspaces.get(theInstance) == nil {
		t.Error("the fork's network namespace was let go, so a teardown began on an unread record")
	}

	if err := os.WriteFile(j.resourceFile(), saved, 0o600); err != nil {
		t.Fatal(err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("after the failed launch the fork is found %t (%v), want it running", found, err)
	}
}

// A FORK FOUND NOT EXECUTING IS JUDGED AGAIN UNDER THE TEARDOWN'S HOLD OF THE LOCK: one
// paused then is torn down, and one a launch elsewhere resumed in between is finished,
// never ended, since its guest may already be writing its checkout.
func TestAForkFoundNotExecutingIsJudgedAgainUnderTheLock(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		resumed bool
		// state is what the VMM answers, "Paused" when empty; unknown is a state that
		// proves nothing, so the fork is left.
		state   string
		unknown bool
	}{
		{name: "still paused"},
		{name: "not started", state: "Not started"},
		{name: "resumed in between", resumed: true},
		{name: "a state the API does not document", state: "Halted", unknown: true},
		{name: "no state", state: " ", unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
			if err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			lease := stripePath(filepath.Join(h.p.cfg.ChrootBase, ".billet-lifecycle-leases"), theInstance)

			// infos counts the VMM's state asked, and lockedAtResume is whether the lease's lock
			// was held when the teardown asked it, both under vmm.mu.
			var (
				infos          int
				lockedAtResume bool
			)

			vmm.mu.Lock()
			vmm.state = "Paused"
			if tc.state != "" {
				vmm.state = strings.TrimSpace(tc.state)
			}
			if tc.resumed {
				// FIND'S QUESTION, THE FIRST, IS ANSWERED PAUSED, AND THE TEARDOWN'S, THE
				// SECOND, RUNNING, as a launch elsewhere resumed it in between: the second must
				// be asked under the lease's lock, or a guard that asked before taking it would
				// tear down what had resumed. The two are told apart by their order, and the lock
				// is probed only at the second, where it must be held: a probe answers held
				// whenever it is, and the first's answer is not what this test is about.
				vmm.beforeInfo = func() {
					infos++

					if infos < 2 {
						return
					}

					lockedAtResume = lockedElsewhere(t, lease)
					vmm.state = "Running"
					vmm.beforeInfo = nil
				}
			}
			vmm.mu.Unlock()

			_, err = h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want)

			_, found, ferr := h.p.Find(t.Context(), theInstance)
			if ferr != nil {
				t.Fatalf("Find: %v", ferr)
			}

			if tc.unknown {
				if err == nil || !strings.Contains(err.Error(), "not one billet knows to be stopped") || !found {
					t.Fatalf("a fork answering %q = %v, found %t, want it left with could-not-tell", tc.state,
						err, found)
				}

				return
			}

			if !tc.resumed {
				if err == nil || !strings.Contains(err.Error(), "was not executing, and was torn down") || found {
					t.Fatalf("a fork paused under the lock = %v, found %t, want it torn down", err, found)
				}

				return
			}

			vmm.mu.Lock()
			asked, locked := infos, lockedAtResume
			vmm.mu.Unlock()

			if err != nil || !found || asked != 2 || !locked {
				t.Fatalf("a fork resumed before the teardown's lock = %v, found %t (its state asked %d times, the "+
					"teardown's under the lease's lock %t), want it finished, asked twice, the second under the lock",
					err, found, asked, locked)
			}
		})
	}
}

// A FORK NEVER RECORDED RELEASED FROM ITS HOLD, OR NEVER RECORDED PROVED UNIQUE, IS NEVER
// FINISHED: a node that died between the resume and the release leaves a VMM that runs
// and a guest that waits at its hold for ever, and one an earlier billet released holds
// no proof. A launch ends it, never given its checkout, and restores afresh in the same
// call (#1070): answered as an error, the plane would destroy a workspace being created.
func TestAForkNeverRecordedReleasedIsRestoredAfresh(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*resources){
		"never recorded released": func(res *resources) { res.Released = false },
		"no proof":                func(res *resources) { res.Unique = nil },
		"an empty proof":          func(res *resources) { res.Unique = &uniqueRecord{} },
	} {
		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)
		j := h.p.jailFor(theInstance)

		// RESTORED, NEVER GIVEN ITS CHECKOUT: no volume marked, no checkout told.
		if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
			t.Fatalf("%s: Restore: %v", name, err)
		}

		res, err := resourcesOf(j)
		if err != nil || !res.Released || !res.Unique.proved() || res.CheckoutDevice != "" {
			t.Fatalf("%s: the restored fork's record says released %t, proved %t, checkout %q (%v)", name,
				res.Released, res.Unique.proved(), res.CheckoutDevice, err)
		}

		if held, err := h.p.CheckoutMayHoldData(t.Context(), aCheckoutSpec(t).Workspace.Volume); err != nil || held {
			t.Fatalf("%s: the checkout may hold data %t (%v) before any guest was given it", name, held, err)
		}

		change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		proofs := countEvents(h.hold.events(), "unique "+theInstance)

		vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
		if err != nil || vmm == nil {
			t.Fatalf("%s: a launch = %v, want the fork restored afresh", name, err)
		}

		if got := countEvents(h.hold.events(), "unique "+theInstance); got != proofs+1 {
			t.Errorf("%s: the launch asked %d proofs, want the fresh fork's one", name, got-proofs)
		}

		after, err := resourcesOf(j)
		if err != nil || !after.Released || !after.Unique.proved() || after.CheckoutDevice == "" {
			t.Errorf("%s: the fresh fork's record says released %t, proved %t, checkout %q (%v), want all",
				name, after.Released, after.Unique.proved(), after.CheckoutDevice, err)
		}

		// ONLY THE FRESH FORK WAS TOLD ITS CHECKOUT.
		told := 0

		for _, put := range patched(vmm) {
			if checkoutSignal(put) != "" {
				told++
			}
		}

		if told != 1 {
			t.Errorf("%s: the fresh fork was told its checkout %d times, want once", name, told)
		}
	}
}

// A FORK ENDED FOR ITS MISSING PROOF IS ENDED ONLY WHILE IT STILL LACKS ONE: a launch
// beside this one may have restored a proved, released fork under the same name since.
func TestAForkProvedSinceIsNotEndedForItsMissingProof(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if err := h.p.destroyNeverAttached(t.Context(), theInstance, true); !errors.Is(err, errProvedSince) {
		t.Fatalf("ending a proved, released fork for its missing proof = %v, want errProvedSince", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("the proved fork is found %t (%v), want it running", found, err)
	}

	// ENDED FOR ANOTHER REASON, never given its checkout, it is.
	if err := h.p.destroyNeverAttached(t.Context(), theInstance, false); err != nil {
		t.Fatalf("ending a fork never given its checkout: %v", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("the ended fork is found %t (%v), want it gone", found, err)
	}
}

// A FORK FOUND NOT EXECUTING WHOSE CHECKOUT CANNOT BE TOLD IS TORN DOWN NOT AT ALL: the
// start is asked again, and a fork a guest may have written to is never answered as one
// that started nothing.
func TestAForkWhoseCheckoutCannotBeToldIsKept(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	vmm.stop()

	h.disk.mu.Lock()
	h.disk.attachedErr = errors.New("ceph: the metadata read did not answer")
	h.disk.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Fatalf("a launch whose checkout cannot be told = %v, want it refused", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found {
		t.Fatalf("the fork is found %t (%v), want it kept", found, err)
	}
}

// A FORK ALREADY GIVEN ITS CHECKOUT AND NEVER RECORDED PROVED UNIQUE, as an earlier
// billet left one, is refused its checkout again, and left running for recovery, since
// its guest may have written to it.
func TestAnAttachedForkNeverProvedIsRefusedAndLeftRunning(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	j := h.p.jailFor(theInstance)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if res, err := resourcesOf(j); err != nil || res.CheckoutDevice == "" {
		t.Fatalf("a launched fork's record holds no attachment (%v)", err)
	}

	for name, change := range map[string]func(*resources){
		"never recorded proved":   func(res *resources) { res.Unique = nil },
		"never recorded released": func(res *resources) { res.Released = false },
	} {
		res, err := resourcesOf(j)
		if err != nil {
			t.Fatal(err)
		}

		kept := res
		change(&res)

		if err := h.p.writeResources(j, res); err != nil {
			t.Fatal(err)
		}

		if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); !errors.Is(err, errNeverProved) {
			t.Fatalf("a re-ask of an attached fork %s = %v, want it refused", name, err)
		}

		if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
			t.Fatalf("after the re-ask the attached fork %s is found %t (%v), want it left running", name, found, err)
		}

		if err := h.p.writeResources(j, kept); err != nil {
			t.Fatal(err)
		}
	}
}

// EVERY MAP AND UNMAP OF A CHECKOUT IS MADE UNDER ITS HOST-WIDE LOCK, so two leases'
// unmaps of one image never both read one device number.
func TestEveryMapAndUnmapOfACheckoutHoldsItsLock(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	path := stripePath(filepath.Join(h.p.cfg.ChrootBase, ".billet-checkout-locks"),
		aCheckoutSpec(t).Workspace.Volume)

	held := func(at string) func() {
		return func() {
			if !lockedElsewhere(t, path) {
				t.Errorf("at the %s the checkout's lock was free", at)
			}
		}
	}

	var maps, unmaps, discards int

	h.disk.mu.Lock()
	check := held("map")
	h.disk.onMap = func() { maps++; check() }
	checkUnmap := held("unmap")
	h.disk.onUnmap = func() { unmaps++; checkUnmap() }
	checkDiscard := held("discard")
	h.disk.onDiscardVolume = func() { discards++; checkDiscard() }
	h.disk.mu.Unlock()

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, aCheckoutSpec(t).Workspace.Volume, nil); err != nil {
		t.Fatalf("DiscardWorkspace: %v", err)
	}

	if maps == 0 || unmaps == 0 || discards == 0 {
		t.Fatalf("the checkout was mapped %d, unmapped %d and discarded %d times, want each", maps, unmaps,
			discards)
	}
}

// lockedElsewhere is whether another open of path holds its flock now.
func lockedElsewhere(t *testing.T, path string) bool {
	t.Helper()

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Errorf("the lock %s is not there: %v", path, err)

		return false
	}
	defer f.Close()

	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		// THE DEFERRED CLOSE LETS GO OF IT, whatever this unlock answers.
		if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
			t.Errorf("let go of the lock %s: %v", path, err)
		}

		return false
	}

	if !errors.Is(err, unix.EWOULDBLOCK) {
		t.Errorf("try the lock %s: %v", path, err)
	}

	return true
}

// A JAIL NO VMM EVER STARTED IN IS TORN DOWN, as stopVMM proves it: a start that ended
// before its jailer ran leaves its record, no pid file and no socket, which Find answers
// as there and not running, and which would otherwise be re-asked for ever.
func TestAJailNoVMMEverStartedInIsTornDown(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	j := h.p.jailFor(theInstance)

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	vmm.stop()

	if err := os.Remove(j.pidFile()); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(j.socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stopped VMM left its socket (%v)", err)
	}

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "was not executing, and was torn down") {
		t.Fatalf("a launch of a jail no VMM started in = %v, want it torn down", err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Fatalf("after the teardown the fork is found %t (%v), want it gone", found, err)
	}
}

// A CHECKOUT EVER ATTACHED MAY HOLD DATA, whatever is left on the host: its volume is
// marked before the VMM is asked to open it, so a fork torn down after its answer was
// lost is still known by the volume. One never attached says it holds nothing, and one
// whose mark cannot be read, or a name that is not a workspace's, answers an error.
func TestACheckoutEverAttachedMayHoldData(t *testing.T) {
	t.Parallel()

	t.Run("attached, then torn down", func(t *testing.T) {
		t.Parallel()

		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)

		var markedWhenTold, told bool

		h.mu.Lock()
		h.onJailer = func(id string) {
			vmm := h.serveVMM(t, id)

			vmm.mu.Lock()
			vmm.onPatch = func() {
				h.disk.mu.Lock()
				defer h.disk.mu.Unlock()

				// THE PATCH THAT TELLS THE GUEST ITS CHECKOUT'S SIZE FINDS IT MARKED ALREADY;
				// onPatch runs holding the VMM's lock, after the request was recorded.
				last := vmm.puts[len(vmm.puts)-1]
				if body, err := json.Marshal(last.body); err == nil && !told &&
					strings.Contains(string(body), checkoutBytesKey) {
					told, markedWhenTold = true, h.disk.attached
				}
			}
			vmm.mu.Unlock()
		}
		h.mu.Unlock()

		if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err != nil {
			t.Fatalf("LaunchWorkspace: %v", err)
		}

		if !told || !markedWhenTold {
			t.Fatalf("the guest was told its checkout (%t) before it was marked attached", told)
		}

		if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
			t.Fatalf("Destroy: %v", err)
		}

		if held, err := h.p.CheckoutMayHoldData(t.Context(), theCheckout); err != nil || !held {
			t.Fatalf("a checkout attached and then torn down may hold data %t (%v), want true", held, err)
		}
	})

	t.Run("never attached", func(t *testing.T) {
		t.Parallel()

		h, _ := checkoutHarness(t)
		want := publishWorkspaceGolden(t, h)

		h.disk.mu.Lock()
		h.disk.claimErr = errors.New("ceph: the pool did not answer")
		h.disk.mu.Unlock()

		if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err == nil {
			t.Fatal("a launch whose claim failed succeeded")
		}

		if held, err := h.p.CheckoutMayHoldData(t.Context(), theCheckout); err != nil || held {
			t.Fatalf("a checkout never attached may hold data %t (%v), want false", held, err)
		}
	})

	t.Run("could not tell", func(t *testing.T) {
		t.Parallel()

		h, _ := checkoutHarness(t)

		h.disk.mu.Lock()
		h.disk.attachedErr = errors.New("ceph: the metadata did not answer")
		h.disk.mu.Unlock()

		if _, err := h.p.CheckoutMayHoldData(t.Context(), theCheckout); err == nil {
			t.Fatal("a mark that could not be read was answered")
		}

		if _, err := h.p.CheckoutMayHoldData(t.Context(), "golden-"+theWorkspaceID); err == nil {
			t.Fatal("a volume that is not a workspace's was answered for")
		}
	})
}

// A CHECKOUT WHOSE MARK FAILED IS NEVER TOLD THE GUEST: unmarked, a guest's writes to it
// would be invisible to every later question.
func TestACheckoutWhoseMarkFailedIsNeverAttached(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	h.disk.mu.Lock()
	h.disk.markErr = errors.New("ceph: the metadata write did not answer")
	h.disk.mu.Unlock()

	vmm, err := launchWorkspace(t, h, aCheckoutSpec(t), want)
	if err == nil || !strings.Contains(err.Error(), "was ended") {
		t.Fatalf("a launch whose mark failed = %v, want the fork ended, its guest never told", err)
	}

	// ENDED THOUGH ITS DRIVE WAS ATTACHED: what says a guest may have written is the
	// mark, never the device in the slot.
	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("the fork whose mark failed is found %t (%v), want it ended", found, err)
	}

	vmm.mu.Lock()
	defer vmm.mu.Unlock()

	for _, put := range vmm.puts {
		if body, err := json.Marshal(put.body); err != nil || strings.Contains(string(body), checkoutBytesKey) {
			t.Errorf("the guest was told the checkout's size after the mark failed: %s %s", put.method, put.path)
		}
	}
}

// A FORK WHOSE DRIVE WAS REFUSED IS ENDED, ITS CHECKOUT NEVER MARKED: the guest is told
// nothing until the drive is attached, so nothing of it can be on the volume, which
// answers that it holds nothing, and the workspace is asked again rather than sent to
// recovery.
func TestAForkWhoseDriveWasRefusedLeavesNoMark(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm := h.serveVMM(t, id)

		vmm.mu.Lock()
		vmm.refuse["/drives/"+provider.VolumeSlotID(checkoutSlot)] = "the drive is busy"
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "was ended") {
		t.Fatalf("a launch whose drive was refused = %v, want the fork ended", err)
	}

	if calls := h.disk.calledVolumes(); slices.ContainsFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "mark ")
	}) {
		t.Errorf("a checkout whose drive was refused was marked: %q", calls)
	}

	if held, err := h.p.CheckoutMayHoldData(t.Context(), theCheckout); err != nil || held {
		t.Errorf("a checkout no guest was told may hold data %t (%v), want false", held, err)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("the fork whose drive was refused is found %t (%v), want it ended", found, err)
	}
}

// countEvents counts the events that are want.
func countEvents(events []string, want string) int {
	n := 0

	for _, e := range events {
		if e == want {
			n++
		}
	}

	return n
}

// A RELEASED FORK LEFT HELD IS OPENED BY THE LAUNCH ASKED AGAIN, before it is given its
// checkout (#1070): a launch whose open failed after the release, and whose unwind could
// not end the fork, left it running held with its checkout never attached, and nothing
// else opens it while its DHCP is served. The namespace is opened before the checkout's
// first map.
func TestALaunchAskedAgainOpensAReleasedForkLeftHeld(t *testing.T) {
	t.Parallel()

	h, host := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	spec := aCheckoutSpec(t)

	// RELEASED, ITS CHECKOUT NEVER ATTACHED, ITS NAMESPACE HELD: restored as a launch
	// restores it, before it is given its checkout.
	restored := spec
	bare := *spec.Workspace
	bare.Volume = ""
	restored.Workspace = &bare

	if _, err := restoreWorkspace(t, h, restored, want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	j, res, n, err := h.p.workspaceJail(spec.Name)
	if err != nil {
		t.Fatal(err)
	}

	if !res.Released || res.CheckoutDevice != "" {
		t.Fatalf("the fork is recorded released %t with the checkout %q, want released and none", res.Released,
			res.CheckoutDevice)
	}

	unreleased := res
	unreleased.Released = false
	ns := h.p.workspaces.get(spec.Name).ns

	if err := h.p.applyNamespaceRules(t.Context(), j, unreleased, n, []string{"--net=" + ns.Path(), "--"}); err != nil {
		t.Fatalf("hold the released fork's namespace: %v", err)
	}

	var (
		mu    sync.Mutex
		order []string
	)

	host.mu.Lock()
	host.onInside = func(script string) {
		mu.Lock()
		defer mu.Unlock()

		if wayOut(script) {
			order = append(order, "open")
		}
	}
	host.mu.Unlock()

	h.disk.onMap = func() {
		mu.Lock()
		defer mu.Unlock()

		order = append(order, "map")
	}

	if _, err := h.p.LaunchWorkspace(t.Context(), spec, "gold-1", want); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(order) < 2 || order[0] != "open" || !slices.Contains(order, "map") {
		t.Errorf("the launch asked again did %v, want the namespace opened before the checkout's first map", order)
	}
}

// A WORKSPACE'S GUEST IS TOLD ITS PREVIEW URLS, one string of JSON as registry-mirrors is,
// and nothing when it has none.
func TestAWorkspacesMetadataNamesItsPreviewURLs(t *testing.T) {
	t.Parallel()

	spec := provider.Spec{Name: "billet-ws", Workload: provider.WorkloadWorkspace,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: theWorkspaceID, Repository: "acme/widgets",
			PreviewPorts: []uint16{3000}}}

	billetOf := func(t *testing.T) map[string]any {
		t.Helper()

		md, err := metadata(spec)
		if err != nil {
			t.Fatal(err)
		}

		latest, _ := md["latest"].(map[string]any)      //nolint:errcheck // a missing level fails below
		meta, _ := latest["meta-data"].(map[string]any) //nolint:errcheck // a missing level fails below
		billet, _ := meta["billet"].(map[string]any)    //nolint:errcheck // a missing level fails below

		if billet == nil {
			t.Fatalf("the metadata has no latest/meta-data/billet: %v", md)
		}

		return billet
	}

	if _, has := billetOf(t)["previews"]; has {
		t.Error("a workspace with no preview URLs was told some")
	}

	spec.Workspace.PreviewURLs = []provider.PreviewURL{{Port: 3000, URL: "https://p3000-ws.previews.example"}}

	raw, ok := billetOf(t)["previews"].(string)
	if !ok {
		t.Fatalf("the preview URLs are %v, want one string", billetOf(t)["previews"])
	}

	var got []provider.PreviewURL
	if err := json.Unmarshal([]byte(raw), &got); err != nil || !slices.Equal(got, spec.Workspace.PreviewURLs) {
		t.Errorf("the preview URLs read %+v (%v), want %+v", got, err, spec.Workspace.PreviewURLs)
	}
}
