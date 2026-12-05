package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/provider"
)

const (
	theView         = "00112233445566778899aabbccddeeff"
	theSource       = "fedcba9876543210fedcba9876543210"
	theSourceVolume = workspaceVolumePrefix + theSource
	theViewSnap     = theSourceVolume + viewSnapPrefix + theView
	theViewDevice   = "/dev/rbd11"
	theOwnerID      = int64(4242)
	anotherOwnersID = int64(7)
	theForkBranch   = "billet/fork"
)

func (d *fakeDisk) viewCall(call string) {
	d.mu.Lock()
	d.viewCalls = append(d.viewCalls, call)
	hook := d.onViewCall
	d.mu.Unlock()

	if hook != nil {
		hook(call)
	}
}

func (d *fakeDisk) calledViews() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.viewCalls)
}

func (d *fakeDisk) SnapshotWorkspaceView(_ context.Context, volume, deployment, view string, owner int64) error {
	d.viewCall(fmt.Sprintf("snapshot %s %s %s %d", volume, deployment, view, owner))

	d.mu.Lock()
	hook := d.onSnapshot
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stamps == nil {
		d.stamps = map[string]int64{}
	}

	if _, ok := d.stamps[volume+"@"+view]; ok {
		return errors.New("rbd: failed to create snapshot: (17) File exists")
	}

	d.stamps[volume+"@"+view] = owner

	return nil
}

func (d *fakeDisk) WorkspaceView(_ context.Context, volume, _, view string) (int64, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	owner, ok := d.stamps[volume+"@"+view]

	return owner, ok, nil
}

func (d *fakeDisk) RemoveWorkspaceView(_ context.Context, volume, deployment, view string) error {
	d.viewCall(fmt.Sprintf("remove %s %s %s", volume, deployment, view))

	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.stamps, volume+"@"+view)

	return nil
}

func (d *fakeDisk) CloneWorkspaceView(_ context.Context, volume, deployment, view, clone string) (string, error) {
	d.viewCall(fmt.Sprintf("clone %s %s %s %s", volume, deployment, view, clone))

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.cloneViewErr != nil {
		return "", d.cloneViewErr
	}

	if d.forkViews == nil {
		d.forkViews = map[string]bool{}
	}

	d.forkViews[clone] = true

	return "image-" + clone, nil
}

func (d *fakeDisk) MapForkView(_ context.Context, clone, deployment string) (string, error) {
	d.viewCall("map " + clone + " " + deployment)

	return theViewDevice, nil
}

func (d *fakeDisk) ReleaseForkView(_ context.Context, clone, deployment, imageID, _, _ string) error {
	d.viewCall("release " + clone + " " + deployment)

	if imageID != "image-"+clone {
		return fmt.Errorf("the release named the image %q, not the clone's", imageID)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.forkViews, clone)

	return nil
}

// theForkView is the fork's clone of its view, named for the harness's lease.
func theForkView() string {
	lease, _ := provider.LeaseOf(theInstance)

	return forkViewPrefix + lease
}

// syncedDevices records each device a test's disk was synced on.
type syncedDevices struct {
	mu     sync.Mutex
	synced []string
	// onSync, when set, is called at each sync, before it is recorded.
	onSync func(device string)
}

type recordingDisk struct {
	diskHandle
	device string
	s      *syncedDevices
}

func (d recordingDisk) Sync() error {
	if d.s.onSync != nil {
		d.s.onSync(d.device)
	}

	d.s.mu.Lock()
	d.s.synced = append(d.s.synced, d.device)
	d.s.mu.Unlock()

	return d.diskHandle.Sync()
}

func (s *syncedDevices) has(device string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Contains(s.synced, device)
}

// aSourceSpec is a workspace launch whose owner's id is recorded, a view's source.
func aSourceSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	spec.Workspace.OwnerID = theOwnerID

	return spec
}

// aForkSpec is a fork's launch of theView, of the same owner.
func aForkSpec(t *testing.T) provider.Spec {
	t.Helper()

	spec := aSourceSpec(t)
	spec.Workspace.Fork = &provider.CheckoutFork{
		View:   provider.CheckoutView{ID: theView, Workspace: theSource, Snap: theViewSnap},
		Branch: theForkBranch,
	}

	return spec
}

// viewSourceHarness is a source launched and released, its guest's checkout service g.
func viewSourceHarness(t *testing.T, spec provider.Spec) (*harness, *fakeCheckoutGuest) {
	t.Helper()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	g := &fakeCheckoutGuest{report: guestcheckout.Report{State: guestcheckout.Unsaved, Uncommitted: []string{"a"}},
		thawed: make(chan bool, 4), jailDir: h.p.jailFor(theInstance).dir()}
	h.p.checkoutDialer = g.dial

	return h, g
}

// A VIEW IS TAKEN WHILE ITS SOURCE'S GUEST HOLDS EVERY WRITE TO ITS CHECKOUT, WHATEVER IT
// HOLDS (#1150): an earlier view of the name removed, the guest asked to hold (never to
// freeze, which an unsaved checkout would let go at once), the checkout written back, the
// snapshot stamped with the owner the host recorded, and only then the hold let go.
func TestAViewIsTakenWhileItsSourcesGuestHoldsItsCheckout(t *testing.T) {
	t.Parallel()

	h, g := viewSourceHarness(t, aSourceSpec(t))

	var heldAtSnapshot, flushedAtSnapshot, heldAtSync bool

	// WHETHER THE LAST WRITE-BACK OF THE CHECKOUT CAME WHILE IT WAS HELD: one before the
	// hold proves nothing of what its guest wrote after.
	synced := &syncedDevices{onSync: func(device string) {
		if device == theCheckoutDevice {
			_, frozen := g.asked()
			heldAtSync = frozen == 1 && len(g.thawed) == 0
		}
	}}
	open := h.p.openDisk
	h.p.openDisk = func(device string) (diskHandle, error) {
		d, err := open(device)

		return recordingDisk{diskHandle: d, device: device, s: synced}, err
	}

	h.disk.mu.Lock()
	h.disk.onSnapshot = func() {
		_, frozen := g.asked()
		heldAtSnapshot = frozen == 1 && len(g.thawed) == 0
		flushedAtSnapshot = synced.has(theCheckoutDevice)
	}
	h.disk.mu.Unlock()

	snap, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
	if err != nil || snap != theCheckout+viewSnapPrefix+theView {
		t.Fatalf("TakeView = %q, %v; want %s", snap, err, theCheckout+viewSnapPrefix+theView)
	}

	if !heldAtSnapshot || !flushedAtSnapshot || !heldAtSync {
		t.Errorf("at the snapshot the checkout was held %t and written back %t (the last time while held %t), "+
			"want all three", heldAtSnapshot, flushedAtSnapshot, heldAtSync)
	}

	if requests, frozen := g.asked(); !slices.Equal(requests, []string{guestcheckout.RequestHold}) || frozen != 1 {
		t.Errorf("the guest was asked %v and held %d times, want one hold", requests, frozen)
	}

	// THE HOLD PROVED BY THE GUEST'S OWN ANSWER, asked once the snapshot was taken.
	g.mu.Lock()
	read := string(g.read)
	g.mu.Unlock()

	if read != guestcheckout.RequestHold+"\n?" {
		t.Errorf("the guest read %q, want the hold and then one confirmation", read)
	}

	select {
	case <-g.thawed:
	case <-time.After(10 * time.Second):
		t.Fatal("the hold was never let go")
	}

	if got, want := h.disk.calledViews(), []string{
		"remove " + theCheckout + " " + h.p.owner + " " + theView,
		fmt.Sprintf("snapshot %s %s %s %d", theCheckout, h.p.owner, theView, theOwnerID),
	}; !slices.Equal(got, want) {
		t.Errorf("the store was asked %q, want %q", got, want)
	}
}

// A VIEW NOT PROVED TAKEN WHILE THE HOLD HELD IS REMOVED, AND ASKED AGAIN, never answered
// and never a refusal: its snapshot was confirmed past the bound inside which the guest
// cannot have let go.
func TestAViewNotProvedTakenWhileHeldIsRemoved(t *testing.T) {
	t.Parallel()

	h, _ := viewSourceHarness(t, aSourceSpec(t))
	h.p.checkoutStopWithin = 2 * time.Second

	// THE SNAPSHOT CONFIRMED PAST THE WINDOW, the write-back well inside it however loaded
	// the run: the window is counted from the hold's request, so sleeping all of it at the
	// snapshot is always past it.
	h.disk.mu.Lock()
	h.disk.onSnapshot = func() { time.Sleep(2*time.Second + 200*time.Millisecond) }
	h.disk.mu.Unlock()

	snap, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
	if err == nil || snap != "" || errors.Is(err, provider.ErrForkRefused) {
		t.Fatalf("a view taken past the bound = %q, %v; want could-not-tell", snap, err)
	}

	if calls := h.disk.calledViews(); len(calls) < 3 || !strings.HasPrefix(calls[len(calls)-1], "remove ") {
		t.Errorf("the store was asked %q, want the view removed last", calls)
	}

	if _, held, err := h.disk.WorkspaceView(t.Context(), theCheckout, h.p.owner, theView); err != nil || held {
		t.Errorf("a view not proved taken while held was left: %t, %v", held, err)
	}
}

// A VIEW WHOSE GUEST LET GO OF ITS HOLD BEFORE THE SNAPSHOT WAS CONFIRMED IS REMOVED, AND
// ASKED AGAIN, however soon it was confirmed: a guest whose service ended, or whose freeze
// ended early, held nothing the snapshot can be said to have caught.
func TestAViewWhoseHoldWasLetGoIsRemoved(t *testing.T) {
	t.Parallel()

	h, g := viewSourceHarness(t, aSourceSpec(t))

	h.disk.mu.Lock()
	h.disk.onSnapshot = g.letGoNow
	h.disk.mu.Unlock()

	snap, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
	if err == nil || snap != "" || errors.Is(err, provider.ErrForkRefused) {
		t.Fatalf("a view whose hold was let go = %q, %v; want could-not-tell", snap, err)
	}

	if calls := h.disk.calledViews(); len(calls) < 3 || !strings.HasPrefix(calls[len(calls)-1], "remove ") {
		t.Errorf("the store was asked %q, want the view removed last", calls)
	}

	if _, held, err := h.disk.WorkspaceView(t.Context(), theCheckout, h.p.owner, theView); err != nil || held {
		t.Errorf("a view whose hold was let go was left: %t, %v", held, err)
	}
}

// A CHECKOUT THAT COULD NOT BE WRITTEN BACK IS NEVER VIEWED, and asked again: a device
// that would not open, or that would not close once written back, proves nothing reached
// its storage, and neither is a refusal for good, which only a loss the kernel told is.
func TestAViewOfACheckoutNotWrittenBackIsNotTaken(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		openErr, closeErr error
		says              string
	}{
		"a device that would not open":  {openErr: errors.New("busy"), says: "to write it back"},
		"a device that would not close": {closeErr: errors.New("io"), says: "after writing it back"},
	} {
		h, _ := viewSourceHarness(t, aSourceSpec(t))

		open := h.p.openDisk
		h.p.openDisk = func(device string) (diskHandle, error) {
			if device == theCheckoutDevice && c.openErr != nil {
				return nil, c.openErr
			}

			d, err := open(device)
			if device == theCheckoutDevice && c.closeErr != nil {
				return closeFails{diskHandle: d, err: c.closeErr}, err
			}

			return d, err
		}

		snap, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
		if err == nil || snap != "" || errors.Is(err, provider.ErrForkRefused) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: TakeView = %q, %v; want could-not-tell saying %q", name, snap, err, c.says)
		}

		for _, call := range h.disk.calledViews() {
			if strings.HasPrefix(call, "snapshot ") {
				t.Errorf("%s: a view was snapshotted over a checkout not written back: %q", name, call)
			}
		}
	}
}

// closeFails is a disk whose close fails, its writes synced.
type closeFails struct {
	diskHandle

	err error
}

func (d closeFails) Close() error {
	_ = d.diskHandle.Close()

	return d.err
}

// A LOSS IS KEPT FOR THE DISK THAT LOST IT, never for the next one given its name: a view
// of the disk mapped there since is taken.
func TestALossIsKeptForItsDiskAlone(t *testing.T) {
	t.Parallel()

	h, _ := viewSourceHarness(t, aSourceSpec(t))

	var seq atomic.Pointer[string]

	seven, eight := "7", "8"
	seq.Store(&seven)
	h.p.diskSeq = func(string) (string, bool) { return *seq.Load(), true }

	h.p.keepLostWrites(theCheckoutDevice)

	if !h.p.lostWrites(theCheckoutDevice) {
		t.Fatal("a disk that lost writes is not kept as having lost them")
	}

	seq.Store(&eight)

	if h.p.lostWrites(theCheckoutDevice) {
		t.Error("the next disk given the name is kept as having lost the last one's writes")
	}

	if _, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView); err != nil {
		t.Errorf("a view of the disk mapped since a loss = %v, want it taken", err)
	}
}

// A SOURCE THAT HOLDS NOTHING FOR A VIEW IS REFUSED FOR GOOD, its guest never asked: one
// started with no owner's id recorded, one whose golden predates the hold, and one whose
// guest does not know the request.
func TestAViewOfASourceThatHoldsNothingIsRefusedForGood(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		spec     func(t *testing.T) provider.Spec
		revision int
		unknown  bool
	}{
		"no owner's id recorded":              {spec: aCheckoutSpec},
		"a golden before the hold":            {spec: aSourceSpec, revision: 4},
		"a guest that does not know the hold": {spec: aSourceSpec, unknown: true},
	} {
		h, _ := checkoutHarness(t)

		if c.revision != 0 {
			h.hold.mu.Lock()
			h.hold.revision = c.revision
			h.hold.mu.Unlock()
		}

		want := publishWorkspaceGolden(t, h)

		if _, err := launchWorkspace(t, h, c.spec(t), want); err != nil {
			t.Fatalf("%s: LaunchWorkspace: %v", name, err)
		}

		asked := 0
		h.p.checkoutDialer = func(context.Context, string) (io.ReadWriteCloser, error) {
			asked++

			node, guest := net.Pipe()

			go func() {
				defer guest.Close()

				if _, err := io.ReadAll(io.LimitReader(guest, int64(len(guestcheckout.RequestHold)+1))); err != nil {
					return
				}

				line, err := guestcheckout.Encode(guestcheckout.Report{State: guestcheckout.Unread,
					Why: guestcheckout.WhyRequest})
				if err != nil {
					panic(err)
				}

				if _, err := guest.Write(line); err != nil {
					return
				}
			}()

			return node, nil
		}

		_, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)

		refusal, ok := errors.AsType[*provider.ForkRefused](err)
		if !ok || refusal.Reason != forkSourcePredates {
			t.Errorf("%s: TakeView = %v, want refused for good as %s", name, err, forkSourcePredates)
		}

		if (asked > 0) != c.unknown {
			t.Errorf("%s: the guest was asked %d times", name, asked)
		}

		for _, call := range h.disk.calledViews() {
			if strings.HasPrefix(call, "snapshot") {
				t.Errorf("%s: a source that holds nothing was snapshotted: %q", name, call)
			}
		}
	}
}

// forkSignal is the checkout-fork a PATCH of /mmds carried, "" for none.
func forkSignal(p recordedPut) string {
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

	value, ok := billet[checkoutForkKey].(string)
	if !ok {
		return ""
	}

	return value
}

// stampTheView puts theView in h's store, stamped with owner.
func stampTheView(h *harness, owner int64) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()

	h.disk.stamps = map[string]int64{theSourceVolume + "@" + theView: owner}
}

// A FORK IS GIVEN ITS VIEW BEFORE IT IS TOLD ITS CHECKOUT (#1150): its own clone of the
// view, recorded before it is made, mapped, held and swapped into the view's slot, and
// only then the guest asked to copy it, on its branch, before its checkout is said.
func TestAForkIsGivenItsViewBeforeItIsToldItsCheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	stampTheView(h, theOwnerID)

	// RECORDED BEFORE IT IS MADE, so a teardown after a crash lets go of it.
	var recordedAtClone string

	h.disk.mu.Lock()
	h.disk.onViewCall = func(call string) {
		if strings.HasPrefix(call, "clone ") {
			if res, err := resourcesOf(h.p.jailFor(theInstance)); err == nil {
				recordedAtClone = res.ForkView
			}
		}
	}
	h.disk.mu.Unlock()

	vmm, err := launchWorkspace(t, h, aForkSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	if recordedAtClone != theForkView() {
		t.Errorf("at the clone the jail named the view %q, want %s", recordedAtClone, theForkView())
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.ForkView != theForkView() || res.ForkViewDevice != theViewDevice {
		t.Fatalf("the fork's record holds the view %q at %q (%v), want %s at %s", res.ForkView, res.ForkViewDevice,
			err, theForkView(), theViewDevice)
	}

	if got, want := h.disk.calledViews(), []string{
		"clone " + theSourceVolume + " " + h.p.owner + " " + theView + " " + theForkView(),
		"map " + theForkView() + " " + h.p.owner,
		"map " + theForkView() + " " + h.p.owner,
	}; !slices.Equal(got, want) {
		t.Errorf("the store was asked %q, want %q", got, want)
	}

	var order []string

	for _, p := range patched(vmm) {
		switch {
		case p.path == "/drives/cache1":
			order = append(order, "view")
		case p.path == "/mmds" && forkSignal(p) != "":
			order = append(order, "fork "+forkSignal(p))
		case p.path == "/mmds" && checkoutSignal(p) != "":
			order = append(order, "checkout")
		}
	}

	if want := []string{"view", `fork {"branch":"billet/fork"}`, "checkout"}; !slices.Equal(order, want) {
		t.Errorf("the fork was given %q, want %q", order, want)
	}

	// A LAUNCH ASKED AGAIN, ITS CHECKOUT MARKED, NEVER GIVES THE VIEW AGAIN: its guest may
	// have copied it, and the view been let go of since.
	h.p.cloneDialer = statusService{line: func() string {
		return `{"state":"cloned","commit":"` + strings.Repeat("ab", 20) + `"}`
	}}.dial

	if err := h.p.ForkCheckout(t.Context(), theInstance, aForkSpec(t).Workspace.Fork.View, theForkBranch); err != nil {
		t.Fatalf("ForkCheckout: %v", err)
	}

	before := len(h.disk.calledViews())

	if _, err := h.p.LaunchWorkspace(t.Context(), aForkSpec(t), "gold-1", want); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	if calls := h.disk.calledViews(); len(calls) != before {
		t.Errorf("a launch asked again asked the store %q of the view", calls[before:])
	}
}

// A FORK IS NEVER GIVEN A VIEW IT MAY NOT HAVE, AND IS ENDED, REFUSED FOR GOOD SAYING WHY:
// a view of another owner's checkout, one gone, and one a guest of a golden before forks
// would never copy; nothing of the view is cloned.
func TestAForkIsRefusedAViewItMayNotHave(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		stamp    int64
		stamped  bool
		revision int
		want     string
	}{
		"another owner's view":  {stamp: anotherOwnersID, stamped: true, want: forkNotSameOwner},
		"a view not stamped":    {stamp: 0, stamped: true, want: forkNotSameOwner},
		"a view gone":           {want: forkViewGone},
		"a golden before forks": {stamp: theOwnerID, stamped: true, revision: 4, want: forkGoldenPredates},
	} {
		h, _ := checkoutHarness(t)

		if c.revision != 0 {
			h.hold.mu.Lock()
			h.hold.revision = c.revision
			h.hold.mu.Unlock()
		}

		want := publishWorkspaceGolden(t, h)

		if c.stamped {
			stampTheView(h, c.stamp)
		}

		_, err := launchWorkspace(t, h, aForkSpec(t), want)

		refusal, ok := errors.AsType[*provider.ForkRefused](err)
		if !ok || refusal.Reason != c.want {
			t.Errorf("%s: LaunchWorkspace = %v, want refused for good as %s", name, err, c.want)
		}

		if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
			t.Errorf("%s: a fork refused its view was left running (%v)", name, err)
		}

		for _, call := range h.disk.calledViews() {
			if strings.HasPrefix(call, "clone") {
				t.Errorf("%s: a view the fork may not have was cloned: %q", name, call)
			}
		}
	}
}

// statusService answers every status exchange with the line it holds now.
type statusService struct {
	line func() string
}

func (s statusService) dial(context.Context, string) (io.ReadWriteCloser, error) {
	node, guest := net.Pipe()

	go func() {
		defer guest.Close()

		if _, err := io.ReadAll(io.LimitReader(guest, 7)); err != nil {
			return
		}

		if _, err := io.WriteString(guest, s.line()+"\n"); err != nil {
			return
		}
	}()

	return node, nil
}

// forkWithItsView is a fork launched with its view, its guest's status service answering
// line.
// forkVMMs is each forkWithItsView harness's fork's VMM.
var forkVMMs sync.Map

// vmmPatchedSlot reports whether h's fork's VMM was asked to open what slot holds again,
// after the attach that gave it the view: two PATCHes of its drive.
func (h *harness) vmmPatchedSlot(slot int) bool {
	v, ok := forkVMMs.Load(h)
	if !ok {
		return false
	}

	vmm, ok := v.(*fakeVMM)
	if !ok {
		return false
	}

	id := provider.VolumeSlotID(slot)
	n := 0

	for _, p := range patched(vmm) {
		if p.path == "/drives/"+id && p.body["path_on_host"] == "/"+id {
			n++
		}
	}

	return n >= 2
}

func forkWithItsView(t *testing.T, line string) *harness {
	t.Helper()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	stampTheView(h, theOwnerID)

	vmm, err := launchWorkspace(t, h, aForkSpec(t), want)
	if err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	forkVMMs.Store(h, vmm)

	h.p.cloneDialer = statusService{line: func() string { return line }}.dial
	h.p.forkWait = 50 * time.Millisecond

	return h
}

// A FORK'S COPY IS ANSWERED AS ITS GUEST SAYS, AND ONE THAT ENDED LETS GO OF THE VIEW: a
// copy made is nil, one refused is refused for good for the guest's reason (a reason that
// is no fork's being failed), and the view's slot is given back its placeholder and its
// clone removed; a copy not yet made is could-not-tell, the view kept for the next ask.
func TestAForksCopyIsAnsweredAsItsGuestSaysAndLetsGoOfTheView(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		line     string
		refusal  string
		released bool
	}{
		"made":    {line: `{"state":"cloned","commit":"` + strings.Repeat("ab", 20) + `"}`, released: true},
		"refused": {line: `{"state":"refused","reason":"view_unsafe"}`, refusal: "view_unsafe", released: true},
		"refused for no fork's reason": {line: `{"state":"refused","reason":"ref_not_found"}`, refusal: "failed",
			released: true},
		"not yet made": {line: `{"state":"pending"}`},
	} {
		slotPatched := map[string]bool{}

		h := forkWithItsView(t, c.line)

		// A GUEST THAT ANSWERS IS GIVEN PRODUCTION'S WAIT, so the first poll that completes
		// decides it however slowly a loaded runner reaches the lease's lock: under the
		// helper's 50 ms, a poll that had not yet taken the lock when its bound passed was
		// answered not yet made, the view kept. Only the copy never made waits its bound out.
		if c.released {
			h.p.forkWait = ForkWait
		}

		// WHETHER THE VMM WAS ASKED TO OPEN THE PLACEHOLDER before the store let go of the clone.
		h.disk.mu.Lock()
		h.disk.onViewCall = func(call string) {
			if strings.HasPrefix(call, "release ") {
				slotPatched[name] = h.vmmPatchedSlot(viewSlot)
			}
		}
		h.disk.mu.Unlock()

		err := h.p.ForkCheckout(t.Context(), theInstance, provider.CheckoutView{ID: theView, Workspace: theSource,
			Snap: theViewSnap}, theForkBranch)

		refusal, refused := errors.AsType[*provider.ForkRefused](err)

		switch {
		case c.refusal != "" && (!refused || refusal.Reason != c.refusal):
			t.Errorf("%s: ForkCheckout = %v, want refused for good as %s", name, err, c.refusal)
		case c.refusal == "" && c.released && err != nil:
			t.Errorf("%s: ForkCheckout = %v, want the copy made", name, err)
		case !c.released && (err == nil || refused):
			t.Errorf("%s: ForkCheckout = %v, want could-not-tell", name, err)
		}

		res, err := resourcesOf(h.p.jailFor(theInstance))
		if err != nil {
			t.Fatal(err)
		}

		released := slices.Contains(h.disk.calledViews(), "release "+theForkView()+" "+h.p.owner)
		if released != c.released || (c.released && (res.ForkView != "" || res.ForkViewDevice != "")) {
			t.Errorf("%s: the view was released %t, the record left %q at %q", name, released, res.ForkView,
				res.ForkViewDevice)
		}

		// THE SLOT GIVEN BACK ITS PLACEHOLDER, which the VMM was asked to open, before the
		// clone it held is removed.
		raw, err := os.ReadFile(h.p.jailFor(theInstance).volumePath(viewSlot))
		if c.released && (err != nil || string(raw) == "device node" || !slotPatched[name]) {
			t.Errorf("%s: after the release slot 1 holds %q (%v), patched back %t", name, raw, err, slotPatched[name])
		}
	}
}

// A FORK'S VIEW IS LET GO OF WITH ITS VMM: a teardown removes the clone its record names,
// only once the VMM is proved gone.
func TestDestroyingAForkLetsGoOfItsView(t *testing.T) {
	t.Parallel()

	h := forkWithItsView(t, `{"state":"pending"}`)

	if teardown, err := h.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("Destroy = %v, %v", teardown, err)
	}

	if !slices.Contains(h.disk.calledViews(), "release "+theForkView()+" "+h.p.owner) {
		t.Errorf("a destroyed fork's view was left: %q", h.disk.calledViews())
	}
}

// THE SPELLINGS A PROVIDER CANNOT IMPORT are the wire's and the guest's own.
func TestTheForksWordsAreSpelledAsTheWireAndTheGuestSpellThem(t *testing.T) {
	t.Parallel()

	for _, r := range guestclone.ForkReasons() {
		if !forkReason(r) {
			t.Errorf("the fork's reason %s is not one this provider answers", r)
		}
	}

	if checkoutForkKey != "checkout-fork" || forkViewPrefix != "forkview-" || viewSnapPrefix != "@view-" {
		t.Errorf("the fork's key is %q, its view's prefix %q and a view's snapshot %q", checkoutForkKey,
			forkViewPrefix, viewSnapPrefix)
	}

	// THE WIRE'S OWN WORDS (nodeapi.ForkRefusal), which its test pins as these.
	for got, want := range map[string]string{
		forkGoldenPredates: "golden_predates", forkSourcePredates: "source_predates",
		forkNotSameOwner: "not_same_owner", forkViewGone: "view_gone", forkSourceUnwritten: "source_unwritten",
	} {
		if got != want {
			t.Errorf("the host's reason is spelled %q, want %q", got, want)
		}
	}
}

// A WRITE-BACK THAT DOES NOT END INSIDE THE HOLD'S WINDOW TAKES NO VIEW, and holds the lease's
// lock no longer than the window: a store that has stopped answering is could-not-tell.
func TestAViewWhoseWriteBackDoesNotEndIsNotTaken(t *testing.T) {
	t.Parallel()

	h, _ := viewSourceHarness(t, aSourceSpec(t))
	h.p.checkoutStopWithin = 200 * time.Millisecond

	stuck := make(chan struct{})
	entered := make(chan struct{}, 4)
	t.Cleanup(func() { close(stuck) })

	open := h.p.openDisk
	h.p.openDisk = func(device string) (diskHandle, error) {
		if device == theCheckoutDevice {
			entered <- struct{}{}
			<-stuck
		}

		return open(device)
	}

	// A GUARD OF ITS OWN, so a regression that waits for ever fails here rather than at the
	// package's timeout.
	type answer struct {
		snap string
		err  error
	}

	answered := make(chan answer, 1)

	go func() {
		snap, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
		answered <- answer{snap, err}
	}()

	var got answer

	select {
	case got = <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("TakeView waited for ever on a write-back that never ended")
	}

	if got.err == nil || got.snap != "" || errors.Is(got.err, provider.ErrForkRefused) {
		t.Fatalf("a view whose write-back never ended = %q, %v; want could-not-tell", got.snap, got.err)
	}

	select {
	case <-entered:
	default:
		t.Fatal("the write-back was never asked of the device")
	}

	for _, call := range h.disk.calledViews() {
		if strings.HasPrefix(call, "snapshot") {
			t.Errorf("a view was snapshotted before its write-back ended: %q", call)
		}
	}
}

// A VIEW IS TAKEN ONLY OF THE WORKSPACE THE COMMAND NAMES: a VMM the host recorded as
// another's is refused, its guest never asked to hold.
func TestAViewOfAnotherWorkspacesVMMIsRefused(t *testing.T) {
	t.Parallel()

	h, g := viewSourceHarness(t, aSourceSpec(t))

	if _, err := h.p.TakeView(t.Context(), theInstance, theSource, theView); !errors.Is(err, errNotThisWorkspace) {
		t.Fatalf("a view of another workspace's VMM = %v, want it refused as not that workspace's", err)
	}

	if requests, _ := g.asked(); len(requests) != 0 || len(h.disk.calledViews()) != 0 {
		t.Errorf("the guest was asked %v and the store %v", requests, h.disk.calledViews())
	}
}

// A VIEW NOT YET GIVEN FOR A REASON THAT MAY PASS KEEPS THE FORK, held at its checkout, and
// the launch asked again gives it; one asked again with another owner than the host
// recorded is refused for good.
func TestAForkWhoseViewCannotBeGivenYetIsKeptAndAskedAgain(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	stampTheView(h, theOwnerID)

	h.disk.mu.Lock()
	h.disk.cloneViewErr = errors.New("rbd: (110) Connection timed out")
	h.disk.mu.Unlock()

	if _, err := launchWorkspace(t, h, aForkSpec(t), want); !errors.Is(err, errViewUnattached) {
		t.Fatalf("a fork whose view's clone timed out = %v, want it kept for the launch asked again", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Fatalf("the fork was not kept running: %v, %v, %v", inst, found, err)
	}

	// ANOTHER OWNER THAN THE HOST RECORDED is refused for good, though the view's stamp is its.
	other := aForkSpec(t)
	other.Workspace.OwnerID = anotherOwnersID
	stampTheView(h, anotherOwnersID)

	h.disk.mu.Lock()
	h.disk.cloneViewErr = nil
	h.disk.mu.Unlock()

	_, err := h.p.LaunchWorkspace(t.Context(), other, "gold-1", want)
	if refusal, ok := errors.AsType[*provider.ForkRefused](err); !ok || refusal.Reason != forkNotSameOwner {
		t.Fatalf("a fork asked again with another owner = %v, want refused for good", err)
	}
}

// A FORK WHOSE VIEW CANNOT BE GIVEN YET IS FINISHED BY THE LAUNCH ASKED AGAIN.
func TestAForkWhoseViewFailedOnceIsFinishedByTheReask(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	stampTheView(h, theOwnerID)

	h.disk.mu.Lock()
	h.disk.cloneViewErr = errors.New("rbd: (110) Connection timed out")
	h.disk.mu.Unlock()

	if _, err := launchWorkspace(t, h, aForkSpec(t), want); !errors.Is(err, errViewUnattached) {
		t.Fatalf("a fork whose view's clone timed out = %v", err)
	}

	h.disk.mu.Lock()
	h.disk.cloneViewErr = nil
	h.disk.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aForkSpec(t), "gold-1", want); err != nil {
		t.Fatalf("the launch asked again = %v, want the fork finished", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.ForkViewDevice != theViewDevice || !res.CheckoutMarked {
		t.Fatalf("the fork asked again holds its view at %q, marked %t (%v)", res.ForkViewDevice, res.CheckoutMarked, err)
	}
}

// AN ASK ABOUT ANOTHER VIEW THAN THE FORK WAS GIVEN says nothing, and lets go of nothing.
func TestAForksCopyIsAnsweredOnlyForTheViewItWasGiven(t *testing.T) {
	t.Parallel()

	h := forkWithItsView(t, `{"state":"cloned","commit":"`+strings.Repeat("ab", 20)+`"}`)

	asked := 0
	dial := h.p.cloneDialer
	h.p.cloneDialer = func(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
		asked++

		return dial(ctx, instance)
	}

	err := h.p.ForkCheckout(t.Context(), theInstance, provider.CheckoutView{ID: strings.Repeat("9", 32),
		Workspace: theSource, Snap: theViewSnap}, theForkBranch)
	if err == nil || errors.Is(err, provider.ErrForkRefused) {
		t.Fatalf("an ask about another view = %v, want could-not-tell", err)
	}

	if slices.Contains(h.disk.calledViews(), "release "+theForkView()+" "+h.p.owner) || asked != 0 {
		t.Errorf("an ask about another view let go of the fork's own, or asked its guest %d times", asked)
	}
}

// failingSync is a disk whose write-back fails, as one whose writes were lost does.
type failingSync struct{ diskHandle }

func (failingSync) Sync() error { return errors.New("EIO") }

// A WRITE-BACK LEFT RUNNING PAST ONE VIEW'S WINDOW IS THE NEXT VIEW'S TO WAIT FOR, AND ITS
// LOSS THE NEXT VIEW'S TO BE TOLD: a later view never starts a write-back of its own beside
// it, and a loss refuses that view and every later one of the device for good. (One no view
// waits for when the device opens writes nothing back, and the next fresh one is told by
// the kernel what was lost, as an unseen error is.)
func TestAWriteBackLeftRunningIsWaitedForAndItsLossTold(t *testing.T) {
	t.Parallel()

	h, _ := viewSourceHarness(t, aSourceSpec(t))
	h.p.checkoutStopWithin = 300 * time.Millisecond

	release := make(chan struct{})

	var once sync.Once

	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)

	var opens atomic.Int64

	open := h.p.openDisk
	h.p.openDisk = func(device string) (diskHandle, error) {
		d, err := open(device)
		if device != theCheckoutDevice {
			return d, err
		}

		if opens.Add(1) == 1 {
			<-release

			return failingSync{d}, err
		}

		return d, err
	}

	if _, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView); err == nil {
		t.Fatal("a view whose write-back did not end inside its window was taken")
	}

	// THE NEXT VIEW JOINS THE WRITE-BACK STILL RUNNING rather than start one beside it, and
	// is told what it lost once it ends: it is released only once that view is waiting.
	h.p.checkoutStopWithin = 10 * time.Second

	next := make(chan error, 1)

	go func() {
		_, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
		next <- err
	}()

	deadline := time.Now().Add(5 * time.Second)

	for {
		h.p.flushMu.Lock()
		wb, running := h.p.flushing[theCheckoutDevice]
		joined := running && wb.waiting > 0
		h.p.flushMu.Unlock()

		if joined {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the next view never joined the write-back still running")
		}

		time.Sleep(10 * time.Millisecond)
	}

	letGo()

	select {
	case err := <-next:
		refusal, ok := errors.AsType[*provider.ForkRefused](err)
		if !ok || refusal.Reason != forkSourceUnwritten || !strings.Contains(err.Error(), "EIO") {
			t.Fatalf("the next view after a lost write-back = %v, want the loss told and refused for good", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the next view never answered")
	}

	// AND EVERY VIEW AFTER IT, though a fresh write-back would succeed: what was lost may be
	// clean by now.
	_, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
	if refusal, ok := errors.AsType[*provider.ForkRefused](err); !ok || refusal.Reason != forkSourceUnwritten {
		t.Fatalf("a view once the loss was told = %v, want refused for good", err)
	}

	if n := opens.Load(); n != 1 {
		t.Errorf("the device was opened %d times, want the lost write-back's alone", n)
	}

	for _, call := range h.disk.calledViews() {
		if strings.HasPrefix(call, "snapshot") {
			t.Errorf("a checkout that lost writes was snapshotted: %q", call)
		}
	}
}

// A VIEW THAT JOINS A WRITE-BACK ALREADY RUNNING WRITES BACK AGAIN once it ends: that one may
// have begun before the guest held its writes, so its success says nothing of them.
func TestAViewThatJoinsARunningWriteBackWritesBackAgain(t *testing.T) {
	t.Parallel()

	h, _ := viewSourceHarness(t, aSourceSpec(t))
	h.p.checkoutStopWithin = 300 * time.Millisecond

	release := make(chan struct{})

	var once sync.Once

	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)

	// THE FIRST WRITE-BACK HELD INSIDE ITS SYNC, where a view joins it; every sync counted.
	var syncs atomic.Int64

	open := h.p.openDisk
	h.p.openDisk = func(device string) (diskHandle, error) {
		d, err := open(device)
		if device != theCheckoutDevice || err != nil {
			return d, err
		}

		return countingSync{diskHandle: d, syncs: &syncs, release: release}, nil
	}

	if _, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView); err == nil {
		t.Fatal("a view whose write-back did not end inside its window was taken")
	}

	h.p.checkoutStopWithin = 10 * time.Second

	joined := make(chan struct{}, 1)
	h.p.onJoin = func() {
		select {
		case joined <- struct{}{}:
		default:
		}
	}

	next := make(chan error, 1)

	go func() {
		_, err := h.p.TakeView(t.Context(), theInstance, theWorkspaceID, theView)
		next <- err
	}()

	// RELEASED ONLY ONCE THE NEXT VIEW HAS JOINED IT, as the flush itself says.
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("the next view never joined the write-back still running")
	}

	letGo()

	select {
	case err := <-next:
		if err != nil {
			t.Fatalf("a view that joined a write-back that succeeded = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the next view never answered")
	}

	if n := syncs.Load(); n != 2 {
		t.Errorf("the device was synced %d times, want the joined write-back's and a fresh one after it", n)
	}
}

// countingSync counts every sync of a disk, and holds the first until release.
type countingSync struct {
	diskHandle
	syncs   *atomic.Int64
	release chan struct{}
}

func (d countingSync) Sync() error {
	if d.syncs.Add(1) == 1 {
		<-d.release
	}

	return d.diskHandle.Sync()
}
