package firecracker

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

const (
	testDeployment      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherTestDeployment = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// The whole package is tested against a FAKE VMM rather than a hypervisor, and
// the fake is a real unix socket serving real HTTP — because the thing worth
// testing is what billet says to a VMM and what it concludes from the answer,
// and a hand-written stub of that conversation would agree with billet's own
// mistakes. The two backends before this one each shipped a defect of exactly
// that shape.
//
// What no test here can reach is /dev/kvm and the jailer's chroot; those were
// measured on the reference host and the findings are recorded in the comments
// they justify.

// fakeVMM is a microVM's API socket, as firecracker actually answers it.
type fakeVMM struct {
	mu sync.Mutex

	id    string
	state string
	// puts records every configuration call IN ORDER, which is what proves the
	// credential was placed before the guest could ask for it.
	puts []recordedPut
	// refuse makes one path answer as firecracker does when it rejects a request.
	refuse map[string]string
	// dieOnStart makes the VMM stop answering when it is told to start, which is
	// the measured shape of a boot that fails after the jailer has already exited 0.
	dieOnStart bool
	// ignoreResumeFlag makes a snapshot load leave the guest running even when it
	// was asked to load it paused, which is the shape a restore must refuse.
	ignoreResumeFlag bool
	// stayPausedOnResume makes a resume answer success and leave the guest paused.
	stayPausedOnResume bool
	// losePauseAnswer pauses the guest and answers the pause with a failure, as a VMM
	// whose answer was lost; ignorePause answers a pause with success and leaves the guest
	// running.
	losePauseAnswer, ignorePause bool
	// dropPauseAnswer pauses the guest and closes the connection unanswered, as a VMM
	// whose answer never arrived: whether the pause was handled is unknown.
	dropPauseAnswer bool
	// onLoad runs as a snapshot is loaded, holding mu: the guest it loads is at its hold.
	onLoad func()
	// createTakes is how long writing a snapshot holds its call open.
	createTakes time.Duration
	// root is the jail root the VMM is chrooted in, where a snapshot it is asked to
	// write lands, and onCreate runs after it has written one, so a test can do what
	// a VMM that has been taken over could do to its own files.
	root     string
	onCreate func(root string)
	// onPatch runs as each PATCH is answered, holding mu, and failDrivePatches is how
	// many PATCHes of a drive still to come fail.
	onPatch          func()
	failDrivePatches int
	// failMetadataKey refuses every PATCH of /mmds that names this key under
	// latest/meta-data/billet, and no other.
	failMetadataKey string
	// beforeInfo runs as GET / is asked, before it is answered, holding mu, so a test
	// can choose the state each question is answered with.
	beforeInfo func()
	// vcpus and memMiB are the guest shape it reports, as a loaded snapshot set it.
	vcpus  int
	memMiB int64

	listener net.Listener
	server   *http.Server
	stopped  bool
}

type recordedPut struct {
	method string
	path   string
	body   map[string]any
}

// startFakeVMM serves a VMM's API on the socket path a jail would put it at.
func startFakeVMM(t *testing.T, socket, id string) *fakeVMM {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatalf("make the socket directory: %v", err)
	}

	// THE SHAPE aSpec ASKS FOR, which is what a snapshot of one of its guests loads as.
	v := &fakeVMM{id: id, state: "Not started", refuse: map[string]string{}, vcpus: 2, memMiB: 2048}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatalf("listen on %s: %v", socket, err)
	}

	v.listener = ln
	v.server = &http.Server{Handler: v, ReadHeaderTimeout: time.Second}

	go func() {
		if err := v.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Not t.Errorf: this runs after the test may have finished.
			_ = err
		}
	}()

	t.Cleanup(v.stop)

	return v
}

// billetKeys is a metadata body's latest/meta-data/billet, nil for none.
func billetKeys(body map[string]any) map[string]any {
	latest, ok := body["latest"].(map[string]any)
	if !ok {
		return nil
	}

	meta, ok := latest["meta-data"].(map[string]any)
	if !ok {
		return nil
	}

	billet, ok := meta["billet"].(map[string]any)
	if !ok {
		return nil
	}

	return billet
}

// namesMetadataKey reports whether a metadata body names key under latest/meta-data/billet.
func namesMetadataKey(body map[string]any, key string) bool {
	_, ok := billetKeys(body)[key]

	return ok
}

// metadataValue is the string a metadata body holds under latest/meta-data/billet/key,
// "" for none.
func metadataValue(body map[string]any, key string) string {
	value, ok := billetKeys(body)[key].(string)
	if !ok {
		return ""
	}

	return value
}

func (v *fakeVMM) stop() {
	v.mu.Lock()
	already := v.stopped
	v.stopped = true
	v.mu.Unlock()

	if already {
		return
	}

	if err := v.server.Close(); err != nil {
		panic("closing a test vmm: " + err.Error())
	}
}

func (v *fakeVMM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Path == "/machine-config" {
		w.Header().Set("Content-Type", "application/json")
		writeJSON(w, map[string]any{"vcpu_count": v.vcpus, "mem_size_mib": v.memMiB, "smt": false})

		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/" {
		if v.beforeInfo != nil {
			v.beforeInfo()
		}

		w.Header().Set("Content-Type", "application/json")
		writeJSON(w, map[string]string{
			"id": v.id, "state": v.state, "vmm_version": "1.16.1", "app_name": "Firecracker",
		})

		return
	}

	if message, refused := v.refuse[r.URL.Path]; refused {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"fault_message": message})

		return
	}

	// A body that does not decode is recorded as nil, which every assertion on it
	// then fails on — which is the right outcome for a request billet built wrong.
	var body map[string]any

	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		body = nil
	}

	v.puts = append(v.puts, recordedPut{method: r.Method, path: r.URL.Path, body: body})
	if r.Method == http.MethodPatch && v.onPatch != nil {
		v.onPatch()
	}
	if r.Method == http.MethodPatch && r.URL.Path == "/mmds" && v.failMetadataKey != "" &&
		namesMetadataKey(body, v.failMetadataKey) {
		http.Error(w, `{"fault_message":"the metadata store is busy"}`, http.StatusBadRequest)

		return
	}
	if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drives/") && v.failDrivePatches > 0 {
		v.failDrivePatches--
		http.Error(w, `{"fault_message":"the drive is busy"}`, http.StatusBadRequest)

		return
	}

	// THE RUN STATE A REAL VMM KEEPS, measured on v1.16.1: a paused load reports
	// Paused, PATCH /vm moves between Paused and Running, and GET / says which.
	//
	// LITERALS, NOT billet's CONSTANTS: a fake that shared them would agree with a
	// wrong one. And only the method the real API takes for each path moves the state.
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == "/vm":
		switch body["state"] {
		case "Paused":
			if !v.ignorePause {
				v.state = "Paused"
			}

			if v.losePauseAnswer {
				http.Error(w, `{"fault_message":"the answer was lost"}`, http.StatusBadRequest)

				return
			}

			if v.dropPauseAnswer {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						if err := conn.Close(); err != nil {
							return
						}
					}
				}

				return
			}
		case "Resumed":
			if !v.stayPausedOnResume {
				v.state = "Running"
			}
		}
	case r.Method == http.MethodPut && r.URL.Path == "/snapshot/load":
		if v.onLoad != nil {
			v.onLoad()
		}

		if resume, isBool := body["resume_vm"].(bool); (isBool && resume) || v.ignoreResumeFlag {
			v.state = "Running"
		} else {
			v.state = "Paused"
		}
	case r.Method == http.MethodPut && r.URL.Path == "/snapshot/create":
		// THE WRITE HOLDS THE CALL, as Firecracker's does while it fsyncs memory.
		if v.createTakes > 0 {
			v.mu.Unlock()
			time.Sleep(v.createTakes)
			v.mu.Lock()
		}

		// AND LANDS IN THE CHROOT, at the paths it was given, as the jailed account.
		if v.root != "" {
			if err := v.writeSnapshot(body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)

				return
			}
		}
	}

	if r.URL.Path == "/actions" {
		action, isString := body["action_type"].(string)

		switch {
		case isString && action == "InstanceStart" && v.dieOnStart:
			// EXACTLY WHAT A FAILED BOOT LOOKS LIKE: the calls before this all
			// succeeded, the jailer has already exited 0, and the VMM is gone.
			go v.stop()

		case isString && action == "InstanceStart":
			v.state = stateRunning
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// currentState is the run state the VMM would report now.
func (v *fakeVMM) currentState() string {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.state
}

// calls lists the calls in the order they arrived, as "METHOD /path".
func (v *fakeVMM) calls() []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	out := make([]string, 0, len(v.puts))
	for _, p := range v.puts {
		out = append(out, p.method+" "+p.path)
	}

	return out
}

// pathsPut lists the configuration calls in the order they arrived.
func (v *fakeVMM) pathsPut() []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	out := make([]string, 0, len(v.puts))
	for _, p := range v.puts {
		out = append(out, p.path)
	}

	return out
}

// bodyPut returns the body sent to a path, and whether it was ever called.
func (v *fakeVMM) bodyPut(path string) (map[string]any, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	for _, p := range v.puts {
		if p.path == path {
			return p.body, true
		}
	}

	return nil, false
}

// fakeDisk stands in for the ceph store.
type fakeDisk struct {
	mu sync.Mutex

	// components is what each generation carries (#1230), none when unset; componentsErr
	// fails reading it, componentsUnrecorded answers a ref naming no generation billet
	// published, and componentsAsked is each ref asked.
	components           []string
	componentsErr        error
	componentsUnrecorded bool
	componentsAsked      []string

	// rootStore is the store a new clone is made in, and rootStoreNow the one a clone is kept in
	// now, each "ceph:fake/billet-cache" when empty; rootStoreErr fails reading either.
	rootStore, rootStoreNow string
	rootStoreErr            error
	// rootStoreLocal says a clone holds wherever it was recorded, as a thin volume does; and
	// rootStoreAsked is each name a teardown asked about.
	rootStoreLocal bool
	rootStoreAsked []string

	// stamps are the views the store holds, each "volume@view" to the owner it is stamped
	// with; forkViews are the forks' clones it holds; viewCalls is every view call, in
	// order; onSnapshot runs as a view's snapshot is taken.
	stamps     map[string]int64
	forkViews  map[string]bool
	viewCalls  []string
	onSnapshot func()
	// onViewCall runs as each view call is recorded, and cloneViewErr fails a view's clone.
	onViewCall   func(call string)
	cloneViewErr error

	device string
	// resolved is what ResolveGeneration answers, and resolveErr is what it refuses
	// with — the two halves of a tier naming `@verified`.
	resolved         string
	resolvedContract string
	resolveErr       error
	cloneErr         error

	// kernel is what a generation records as its paired kernel, and kernelErr is
	// what the lookup refuses with. An empty kernel means the generation records
	// none, which is the ordinary case for an image built by hand.
	kernel    string
	kernelErr error
	// kernelAsked is every generation whose kernel was looked up.
	kernelAsked []string

	// cloneGone makes the next N clones fail as though the generation had been
	// removed, which is the race the launch re-resolves around.
	cloneGone int
	// resolvedAfter is what ResolveGeneration answers once cloneGone has fired.
	resolvedAfter string
	discarded     []string
	cloned        []string
	cloneSizes    []config.ByteSize
	discardErr    error
	// onClone runs inside CloneRoot, so a test can observe what the host looked
	// like at the moment the disk was cloned rather than afterwards.
	onClone func()
	// onDiscard runs inside DiscardRoot, so a test can change the host between the
	// discard and the releases a teardown makes after it.
	onDiscard func()

	// published, withdrawn and goldenClones record the golden disk calls, each as
	// "from -> to"; publishErr, withdrawErr and cloneGoldenErr fail them.
	published    []string
	withdrawn    []string
	goldenClones []string
	publishErr   error
	// nameErr is what GoldenNameFree answers, sourceErr GoldenSourceLive, and
	// publishRefErr an error PublishRoot answers beside the generation it published.
	nameErr        error
	sourceErr      error
	publishRefErr  error
	withdrawErr    error
	cloneGoldenErr error
	// onCloneGolden runs inside CloneGolden, after the restore read the snapshot's
	// record and before it links the snapshot, so a test can change it in between.
	onCloneGolden func()
	// goldens are the golden disk names published and not withdrawn.
	goldens map[string]bool
	// snapshots are the generations left on builders' clones, as "clone@generation":
	// what a `snap create` whose answer was lost leaves (snapshotLost). generations are
	// the names PublishRoot was asked to create, removedGenerations the removals asked
	// for by name, removeGenerationErr fails each, and discardedHolding every clone a
	// discard moved while it still carried one, which the store's trash then refuses.
	snapshots           map[string]bool
	snapshotLost        bool
	generations         []string
	removedGenerations  []string
	removeGenerationErr error
	discardedHolding    []string
	// carried are the snapshots a successful publication carried into its golden from
	// the clone beside the one it created.
	carried []string
	// generationTaken has PublishRoot find its generation already on the clone.
	generationTaken bool
	// nextGeneration is what NameGeneration answers, fakeGeneration when empty.
	nextGeneration string
	// publishedMeta is what each publication labelled its golden with.
	publishedMeta []map[string]string

	// shares are the goldens' files the store holds, by builder; storeCalls records
	// every store call as "verb builder"; storeErr fails every one.
	shares     map[string]fakeShare
	storeCalls []string
	storeErr   error
	// goldenList is what GoldenDisks answers.
	goldenList []provider.GoldenDisk
	// trashedClones is what TrashedGoldenClones answers, by builder.
	trashedClones map[string][]string
	// onShared runs inside SharedGolden, so a test can hold a fetch between reading a
	// share and taking the store's lock, and onShare inside ShareGoldenFiles, before it
	// reads, so a test can change the published golden under a share.
	onShared func()
	onShare  func()
	// fetchErr fails FetchGoldenFiles after it is recorded.
	fetchErr error

	// volumeCalls records every workspace volume call as "verb name [deployment size]";
	// claimErr, mapErr, unmapErr and discardVolumeErr fail them, and onClaim, onMap and
	// onUnmap run inside one, so a test can see what the host held at that moment.
	volumeCalls      []string
	claimErr         error
	mapErr           error
	unmapErr         error
	discardVolumeErr error
	onClaim          func()
	onMap            func()
	onUnmap          func()
	onDiscardVolume  func()
	// attached is the checkout's attachment mark, markErr fails a mark and
	// attachedErr a read of it.
	attached    bool
	markErr     error
	attachedErr error
	// mapAnswers are the devices successive maps answer, theCheckoutDevice once spent.
	mapAnswers []string
}

// fakeShare is one golden's files in the fake store.
type fakeShare struct {
	record, state, memory []byte
	deployment            string
}

func (d *fakeDisk) storeCall(verb, builder string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.storeCalls = append(d.storeCalls, verb+" "+builder)

	return d.storeErr
}

// calledStore is the store calls made, in order.
func (d *fakeDisk) calledStore() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]string(nil), d.storeCalls...)
}

func (d *fakeDisk) RootStoreID(context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.rootStoreErr != nil {
		return "", d.rootStoreErr
	}

	return cmp.Or(d.rootStore, "ceph:fake/billet-cache"), nil
}

func (d *fakeDisk) RootStoreHolds(_ context.Context, name, recorded string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.rootStoreAsked = append(d.rootStoreAsked, name)

	if d.rootStoreErr != nil {
		return d.rootStoreErr
	}

	if d.rootStoreLocal {
		return nil
	}

	if now := cmp.Or(d.rootStoreNow, d.rootStore, "ceph:fake/billet-cache"); now != recorded {
		return fmt.Errorf("fake: %s was made in %s, and the store is %s now", name, recorded, now)
	}

	return nil
}

func (d *fakeDisk) StoreID(context.Context) (string, error) {
	if err := d.storeCall("id", ""); err != nil {
		return "", err
	}

	return "ceph:fake/billet-cache", nil
}

func (d *fakeDisk) ShareGoldenFiles(
	_ context.Context, builder, deployment string, stateR io.Reader, stateSize int64, memoryR io.Reader,
	memorySize int64, record []byte,
) error {
	if err := d.storeCall("share", builder); err != nil {
		return err
	}

	d.mu.Lock()
	hook := d.onShare
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	state, err := io.ReadAll(io.LimitReader(stateR, stateSize))
	if err != nil {
		return err
	}

	memory, err := io.ReadAll(io.LimitReader(memoryR, memorySize))
	if err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.shares == nil {
		d.shares = map[string]fakeShare{}
	}

	d.shares[builder] = fakeShare{record: record, state: state, memory: memory, deployment: deployment}

	return nil
}

func (d *fakeDisk) SharedGolden(_ context.Context, builder string) ([]byte, string, int64, int64, error) {
	if err := d.storeCall("shared", builder); err != nil {
		return nil, "", 0, 0, err
	}

	d.mu.Lock()
	hook := d.onShared
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	share, ok := d.shares[builder]
	if !ok {
		return nil, "", 0, 0, fmt.Errorf("no share of %s", builder)
	}

	return share.record, share.deployment, int64(len(share.state)), int64(len(share.memory)), nil
}

func (d *fakeDisk) FetchGoldenFiles(
	_ context.Context, builder string, state, memory io.Writer, stateSize, memorySize int64,
) error {
	if err := d.storeCall("fetch", builder); err != nil {
		return err
	}

	d.mu.Lock()
	share, ok := d.shares[builder]
	fetchErr := d.fetchErr
	d.mu.Unlock()

	if fetchErr != nil {
		return fetchErr
	}

	if !ok {
		return fmt.Errorf("no share of %s", builder)
	}

	// AS THE STORE DOES: a byte past the size given is refused before it is written,
	// and fewer than it is refused after.
	for _, f := range []struct {
		w       io.Writer
		content []byte
		size    int64
	}{{state, share.state, stateSize}, {memory, share.memory, memorySize}} {
		if int64(len(f.content)) > f.size {
			return fmt.Errorf("the share is larger than its %d bytes", f.size)
		}

		if _, err := f.w.Write(f.content); err != nil {
			return err
		}

		if int64(len(f.content)) != f.size {
			return fmt.Errorf("the share gave %d bytes of %d", len(f.content), f.size)
		}
	}

	return nil
}

func (d *fakeDisk) TrashedGoldenClones(_ context.Context, builder string) ([]string, error) {
	if err := d.storeCall("trashed", builder); err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]string(nil), d.trashedClones[builder]...), nil
}

func (d *fakeDisk) GoldenDisks(context.Context) ([]provider.GoldenDisk, error) {
	if err := d.storeCall("list", ""); err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]provider.GoldenDisk(nil), d.goldenList...), nil
}

func (d *fakeDisk) ReclaimGolden(_ context.Context, builder, deployment string) error {
	return d.storeCall("reclaim "+deployment, builder)
}

// fakeGeneration is the generation every fake publication answers.
const fakeGeneration = "g20261021000000"

func (d *fakeDisk) GoldenSourceLive(context.Context, string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.sourceErr
}

func (d *fakeDisk) GenerationComponents(_ context.Context, ref string) ([]string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.componentsAsked = append(d.componentsAsked, ref)

	switch {
	case d.componentsErr != nil:
		return nil, false, d.componentsErr
	case d.componentsUnrecorded:
		return nil, false, nil
	}

	return append([]string{}, d.components...), true, nil
}

func (d *fakeDisk) GoldenNameFree(context.Context, string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.nameErr
}

func (d *fakeDisk) FreeGeneration(context.Context, string, time.Time) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.nextGeneration != "" {
		return d.nextGeneration, nil
	}

	return fakeGeneration, nil
}

func (d *fakeDisk) PublishRoot(_ context.Context, name, golden, generation string, meta map[string]string) (string,
	error,
) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.generations = append(d.generations, name+"@"+generation)

	if d.generationTaken {
		if d.snapshots == nil {
			d.snapshots = map[string]bool{}
		}

		d.snapshots[name+"@"+generation] = true

		return "", fmt.Errorf("%w: rbd: failed to create snapshot: (17) File exists", ErrGenerationTaken)
	}

	// THE CLUSTER APPLIED THE SNAPSHOT AND ITS ANSWER WAS LOST: the clone carries it, and
	// the publication answers an error (#1267).
	if d.snapshotLost {
		if d.snapshots == nil {
			d.snapshots = map[string]bool{}
		}

		d.snapshots[name+"@"+generation] = true

		return "", errors.New("ceph: snapshot the root disk: rbd did not answer: context deadline exceeded")
	}

	if d.publishErr != nil {
		return "", d.publishErr
	}

	// A RENAME CARRIES EVERY SNAPSHOT THE CLONE HAS INTO THE GOLDEN: one an earlier
	// attempt left, unsettled, rides into the published golden.
	for s := range d.snapshots {
		if strings.HasPrefix(s, name+"@") {
			d.carried = append(d.carried, s)
			delete(d.snapshots, s)
		}
	}

	d.publishedMeta = append(d.publishedMeta, meta)

	// A NAME ALREADY TAKEN IS REFUSED, as Ceph refuses a rename onto an image that
	// exists, so a test cannot pass by publishing two goldens under one disk.
	if d.goldens[golden] {
		return "", fmt.Errorf("rbd: rename %s: (17) File exists", golden)
	}

	if d.goldens == nil {
		d.goldens = map[string]bool{}
	}

	d.goldens[golden] = true

	ref := golden + "@" + generation
	d.published = append(d.published, name+" -> "+ref)

	return ref, d.publishRefErr
}

func (d *fakeDisk) RemoveRootGeneration(_ context.Context, name, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.removedGenerations = append(d.removedGenerations, name+"@"+generation)

	if d.removeGenerationErr != nil {
		return d.removeGenerationErr
	}

	delete(d.snapshots, name+"@"+generation)

	return nil
}

// captureState is what the disk holds and was asked of a capture's generations.
type captureState struct {
	snapshots, generations, removed, discardedHolding, carried []string
}

func (d *fakeDisk) captureState() captureState {
	d.mu.Lock()
	defer d.mu.Unlock()

	state := captureState{
		generations: slices.Clone(d.generations), removed: slices.Clone(d.removedGenerations),
		discardedHolding: slices.Clone(d.discardedHolding), carried: slices.Clone(d.carried),
	}

	for s := range d.snapshots {
		state.snapshots = append(state.snapshots, s)
	}

	slices.Sort(state.snapshots)

	return state
}

func (d *fakeDisk) WithdrawRoot(_ context.Context, ref, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.withdrawn = append(d.withdrawn, ref+" -> "+name)

	if d.withdrawErr == nil {
		golden, _, _ := strings.Cut(ref, "@")
		delete(d.goldens, golden)
	}

	return d.withdrawErr
}

func (d *fakeDisk) CloneGolden(_ context.Context, ref, name string) (string, error) {
	d.mu.Lock()
	hook := d.onCloneGolden
	d.mu.Unlock()

	if hook != nil {
		hook()
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.cloneGoldenErr != nil {
		return "", d.cloneGoldenErr
	}

	d.goldenClones = append(d.goldenClones, ref+" -> "+name)

	return d.device, nil
}

// goldenCalls is what the disk was asked to publish, withdraw and clone.
func (d *fakeDisk) goldenCalls() (published, withdrawn, cloned []string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]string(nil), d.published...), append([]string(nil), d.withdrawn...),
		append([]string(nil), d.goldenClones...)
}

// resolve stands in for the store turning `@verified` into a generation. The fake
// answers with whatever it is given unless a test says otherwise, because almost
// every test is about something else.
func (d *fakeDisk) ResolveGeneration(_ context.Context, image, contract string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resolvedContract = contract

	if d.resolveErr != nil {
		return "", d.resolveErr
	}

	if d.resolved != "" {
		return d.resolved, nil
	}

	return image, nil
}

func (d *fakeDisk) CloneRoot(
	_ context.Context, image, name string, capacity config.ByteSize,
) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.onClone != nil {
		d.onClone()
	}

	if d.cloneErr != nil {
		return "", d.cloneErr
	}

	// THE GENERATION WAS REMOVED BETWEEN RESOLVING IT AND CLONING IT, which is the
	// race the launch re-resolves around.
	if d.cloneGone > 0 {
		d.cloneGone--

		if d.resolvedAfter != "" {
			d.resolved = d.resolvedAfter
		}

		return "", errGenerationGone
	}

	d.cloned = append(d.cloned, image+" -> "+name)
	d.cloneSizes = append(d.cloneSizes, capacity)

	return d.device, nil
}

func (d *fakeDisk) DiscardRoot(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.discarded = append(d.discarded, name)

	for s := range d.snapshots {
		if strings.HasPrefix(s, name+"@") {
			d.discardedHolding = append(d.discardedHolding, s)
		}
	}

	if d.onDiscard != nil {
		d.onDiscard()
	}

	return d.discardErr
}

func (d *fakeDisk) KernelFor(_ context.Context, image, generation string) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.kernelAsked = append(d.kernelAsked, image+"@"+generation)

	if d.kernelErr != nil {
		return "", false, d.kernelErr
	}

	if d.kernel == "" {
		return "", false, nil
	}

	return d.kernel, true, nil
}

// errGenerationGone stands in for the store's missing-snapshot error.
var errGenerationGone = errors.New("no such image")

func (d *fakeDisk) GenerationGone(err error) bool { return errors.Is(err, errGenerationGone) }

// clonedFrom is the image reference the last clone was made from, which is how a
// test tells a resolved generation from the alias that named it.
func (d *fakeDisk) clonedFrom() string {
	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.cloned) == 0 {
		return ""
	}

	return d.cloned[len(d.cloned)-1]
}

func (d *fakeDisk) discards() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]string(nil), d.discarded...)
}

// recordedRun is one command billet ran.
type recordedRun struct {
	bin  string
	args []string
}

// harness is a provider wired to fakes, plus what they recorded.
type harness struct {
	p    *Provider
	disk *fakeDisk
	// cgroups is each jail's cgroup on the fake host, by jail id; none unless a test made one.
	cgroups map[string]*fakeCgroup
	// receiver is every guest's secrets' receiver in a checkout harness, which a
	// workspace's repository token is pushed to (#1191); receiverOn replaces it with one
	// that reads what each guest had been told.
	receiver *fakeReceiver

	mu   sync.Mutex
	runs []recordedRun
	// onJailer runs when the jailer is invoked, which is where a test starts the
	// fake VMM — the same ordering the real thing has.
	onJailer func(id string)
	refuse   func(bin string, args []string) error
	// answer is what a command other than the jailer prints, when a test says.
	answer func(bin string, args []string) []byte
	// jailerErr makes the jailer fail.
	jailerErr error
	// chowned is every path billet asked to chown, in order.
	chowned []string
	// devices is the host's network devices by name, and the uid the kernel reports
	// as each one's owner (-1 for a device that is not a tap). `ip tuntap add` and
	// `ip link del` change it as they would change the kernel's, and a test puts a
	// device billet did not make here to see what teardown does with it.
	devices map[string]int
	// aliases is each device's alias, as `ip link set dev <name> alias` leaves it; none
	// for a device never given one.
	aliases map[string]string
	// ownerErr makes asking the kernel whose a device is fail.
	ownerErr error
	// flushed is every root device a capture flushed, and flushErr fails the flush.
	flushed  []string
	flushErr error
	// hold is the guests' hold, which every microVM here answers.
	hold *fakeHold
}

// fakeHold is every guest's hold (guesthold), answered over a pipe: "held" to every
// connection, a proof of a unique identity to "unique", and released by "release" once
// it proved one, unless silent says no guest listens.
type fakeHold struct {
	mu sync.Mutex
	// silent makes every dial find nothing listening, as a guest whose agent cannot
	// hold, or that never reached its hold, does.
	silent bool
	// asked records each exchange as "held <instance>" or "released <instance>".
	asked []string
	// beforeRelease runs when a guest is asked to release, before it answers, and
	// beforeHeld before a guest answers "held", so a test can see what the microVM was
	// at that moment.
	beforeRelease func(instance string)
	beforeHeld    func(instance string)
	// loseReleased makes a released guest hang up without its "released", as one whose
	// answer was lost on the way; vanishOnRelease makes the guest read "release", hang
	// up without acting on it and listen no more, so nothing ever says it was released.
	loseReleased    bool
	vanishOnRelease bool
	// released and vanished are each fork's, by instance, since its last restore, and
	// slowReleased delays a guest's first "released".
	released     map[string]bool
	vanished     map[string]bool
	slowReleased time.Duration
	// notUnique is the reason a guest gives that it cannot make itself unique, and
	// neverProves makes it hang up on the question without an answer; proved is every
	// guest that proved itself, and hosts the node's time each was given.
	notUnique   string
	neverProves bool
	proved      map[string]bool
	hosts       []time.Time
	// blockDials makes every dial wait until its context ends, after running; onUnreachable
	// runs at a dial that finds nothing listening, and slowReleasedAgain delays a
	// released guest's answer to a later connection.
	blockDials        func(instance string)
	onUnreachable     func(instance string)
	slowReleasedAgain time.Duration
	// whileProving runs as a guest has proved itself, before it answers, and
	// silentUntilClosed makes it answer nothing until the node hangs up.
	whileProving      func(instance string)
	silentUntilClosed bool
	// revision is the barrier's revision a guest's proof names, this billet's when 0: an
	// older guest's is 1, which runs no receiver of secrets.
	revision int
	// claim is what a golden build's guest claims it built, "<commit> <digest>", answered to
	// "claim" with "starts" after it; empty, it hangs up, as a guest whose billet predates
	// the claim does. noStarts answers it without "starts", as a guest older than the
	// workspace's start does. unfit is
	// the reason a build's guest refuses at its hold, answered in place of "held".
	claim string
	unfit string
	// dropClaims is how many asks of the claim, from now, it hangs up on before a byte, as a
	// connection cut there is; nextClaims answers the asks from now in turn, in place of
	// claim, while any is left.
	dropClaims int
	nextClaims []string
	noStarts   bool
	// onClaim runs as a claim is asked, before it is answered.
	onClaim func(instance string)
}

// restored is a snapshot loaded into instance's VMM: a guest at its hold again, held
// and unproved, whatever a guest before it said.
func (f *fakeHold) restored(instance string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.released, instance)
	delete(f.vanished, instance)
	delete(f.proved, instance)
}

// provedIdentity is the identity a fake guest proves: its own, from its name.
func provedIdentity(instance string) guesthold.Identity {
	sum := sha256.Sum256([]byte(instance))
	h := hex.EncodeToString(sum[:])

	return guesthold.Identity{MachineID: h[0:16], HostKeys: h[16:32], Hostname: h[32:48], Docker: h[48:64]}
}

func (f *fakeHold) dial(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	blocked := f.blockDials
	f.mu.Unlock()

	// A DIAL THAT NEVER ANSWERS, until its caller gives up.
	if blocked != nil {
		blocked(instance)
		<-ctx.Done()

		return nil, ctx.Err()
	}

	f.mu.Lock()
	silent, released, unreachable := f.silent || f.vanished[instance], f.released[instance], f.onUnreachable
	f.mu.Unlock()

	if silent {
		if unreachable != nil {
			unreachable(instance)
		}

		return nil, provider.ErrNoGuestListener
	}

	node, guest := net.Pipe()

	// A RELEASED GUEST ANSWERS EVERY CONNECTION "released" (guesthold.ServeReleased).
	if released {
		go func() {
			defer guest.Close()

			// RECORDED BEFORE THE ANSWER, so a node that has read it has also been seen
			// asking.
			f.record("released again " + instance)

			f.mu.Lock()
			slow := f.slowReleasedAgain
			f.mu.Unlock()

			time.Sleep(slow)

			if err := guesthold.AnswerReleased(guest); err != nil {
				f.record("unanswered " + instance)
			}
		}()

		return node, nil
	}

	go func() {
		defer guest.Close()

		f.mu.Lock()
		held := f.beforeHeld
		f.mu.Unlock()

		if held != nil {
			held(instance)
		}

		f.mu.Lock()
		unfit, claim := f.unfit, f.claim
		f.mu.Unlock()

		if unfit != "" {
			f.record("unfit " + instance)

			if _, err := io.WriteString(guest, guesthold.Unfit+" "+unfit+"\n"); err != nil {
				f.record("unanswered " + instance)
			}

			return
		}

		// RECORDED BEFORE IT IS ANSWERED, as every other answer of this guest's is: an asker
		// that reads the answer may return, and its test read the record, before a write
		// made after the answer is.
		f.record("held " + instance)

		if _, err := io.WriteString(guest, guesthold.Held+"\n"); err != nil {
			f.record("unanswered " + instance)

			return
		}

		f.mu.Lock()
		vanish := f.vanishOnRelease
		f.mu.Unlock()

		r := bufio.NewReader(guest)
		line, err := guesthold.ReadLine(r)

		// A BUILD'S CLAIM, answered when it has one and this ask is not one it drops.
		if err == nil && line == guesthold.Claim {
			f.mu.Lock()
			drop := f.dropClaims > 0
			if drop {
				f.dropClaims--
			}

			if len(f.nextClaims) > 0 {
				claim, f.nextClaims = f.nextClaims[0], f.nextClaims[1:]
			}

			onClaim := f.onClaim
			f.mu.Unlock()

			if onClaim != nil {
				onClaim(instance)
			}

			f.record("claim " + instance)

			if drop || claim == "" {
				return
			}

			f.record("claimed " + instance)

			f.mu.Lock()
			line := guesthold.Claimed + " " + claim
			if !f.noStarts {
				line += " " + guesthold.Starts
			}
			f.mu.Unlock()

			if _, err := io.WriteString(guest, line+"\n"); err != nil {
				f.record("unanswered " + instance)
			}

			return
		}

		// THE PROOF, which leaves the guest held, as the real one does.
		if word, rest, _ := strings.Cut(line, " "); err == nil && word == guesthold.Unique {
			f.prove(r, guest, instance, rest)

			return
		}

		// THE RELEASE WRITTEN AND READ, AND NEVER ACTED ON: the guest hangs up without
		// an answer and listens no more, so nothing ever says it was released.
		if vanish {
			if err == nil && line == guesthold.Release {
				f.record("release unanswered " + instance)
			}

			f.mu.Lock()
			if f.vanished == nil {
				f.vanished = map[string]bool{}
			}

			f.vanished[instance] = true
			f.mu.Unlock()

			return
		}

		if err != nil || line != guesthold.Release {
			return
		}

		// NO RELEASE BEFORE A PROOF: the guest stays held (guesthold.Answer).
		f.mu.Lock()
		proved := f.proved[instance]
		f.mu.Unlock()

		if !proved {
			f.record("release refused " + instance)

			return
		}

		f.mu.Lock()
		hook := f.beforeRelease
		f.mu.Unlock()

		if hook != nil {
			hook(instance)
		}

		f.record("released " + instance)

		f.mu.Lock()
		if f.released == nil {
			f.released = map[string]bool{}
		}

		f.released[instance] = true
		lose, slow := f.loseReleased, f.slowReleased
		f.mu.Unlock()

		if lose {
			return
		}

		time.Sleep(slow)

		if _, err := io.WriteString(guest, guesthold.Released+"\n"); err != nil {
			f.record("unanswered " + instance)
		}
	}()

	return node, nil
}

// prove answers a node's "unique" as a guest does: with its own identity and the
// barrier it ran, then its clock when asked; the refusal a test set; or nothing at all.
func (f *fakeHold) prove(r *bufio.Reader, guest io.Writer, instance, host string) {
	ns, err := strconv.ParseInt(host, 10, 64)
	if err != nil {
		f.record("unique unreadable " + instance)

		return
	}

	f.mu.Lock()
	reason, silent, revision := f.notUnique, f.neverProves, f.revision
	f.hosts = append(f.hosts, time.Unix(0, ns))
	f.mu.Unlock()

	if revision == 0 {
		revision = guesthold.BarrierRevision
	}

	if silent {
		f.record("unique unanswered " + instance)

		return
	}

	answer := guesthold.Unique + " " + provedIdentity(instance).String() + " barrier " + strconv.Itoa(revision)
	if reason != "" {
		answer = guesthold.NotUnique + " " + reason
	}

	f.record("unique " + instance)

	if reason == "" {
		f.mu.Lock()
		if f.proved == nil {
			f.proved = map[string]bool{}
		}

		f.proved[instance] = true
		f.mu.Unlock()
	}

	f.mu.Lock()
	hook, hush := f.whileProving, f.silentUntilClosed
	f.mu.Unlock()

	if hook != nil {
		hook(instance)
	}

	// SILENT UNTIL THE NODE HANGS UP: nothing is answered while the node still listens.
	if hush {
		if _, err := io.Copy(io.Discard, r); err != nil {
			f.record("unique unread " + instance)
		}

		f.record("unique cut " + instance)

		return
	}

	if _, err := io.WriteString(guest, answer+"\n"); err != nil {
		f.record("unanswered " + instance)

		return
	}

	if reason != "" {
		return
	}

	// THE CLOCK AS IT IS ASKED FOR (guesthold.Answer).
	if line, err := guesthold.ReadLine(r); err != nil || line != guesthold.Clock {
		return
	}

	if _, err := io.WriteString(guest, guesthold.Clock+" "+strconv.FormatInt(time.Now().UnixNano(), 10)+"\n"); err != nil {
		f.record("unanswered " + instance)
	}
}

func (f *fakeHold) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, event)
}

// events is what the guests were asked, in order.
func (f *fakeHold) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.asked...)
}

// tapOwner is the kernel's answer for the fake host.
func (h *harness) tapOwner(tap string) (int, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.ownerErr != nil {
		return 0, false, h.ownerErr
	}

	owner, ok := h.devices[tap]

	return owner, ok, nil
}

// tapAlias is the kernel's answer for a device's alias on the fake host.
// fakeCgroup is a microVM's cgroup on the fake host: populated or not, and, when stuck,
// one a kill leaves populated, as a process in D-state would.
type fakeCgroup struct {
	populated, stuck bool
	readErr          error
	kills            int
}

// cgroupState is the kernel's cgroup.events for a jail on the fake host: absent unless a
// test made one, as for a VMM no cgroup was made for.
func (h *harness) cgroupState(j jail) (cgroupState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	c := h.cgroups[j.id]

	switch {
	case c == nil:
		return cgroupAbsent, nil
	case c.readErr != nil:
		return 0, c.readErr
	case c.populated:
		return cgroupPopulated, nil
	}

	return cgroupEmpty, nil
}

// cgroupKill is a write of cgroup.kill on the fake host.
func (h *harness) cgroupKill(j jail) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	c := h.cgroups[j.id]
	if c == nil {
		return errors.New("no such cgroup")
	}

	c.kills++

	if !c.stuck {
		c.populated = false
	}

	return nil
}

// putCgroup gives a jail a cgroup on the fake host.
func (h *harness) putCgroup(id string, c *fakeCgroup) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.cgroups == nil {
		h.cgroups = map[string]*fakeCgroup{}
	}

	h.cgroups[id] = c
}

func (h *harness) tapAlias(tap string) (string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.ownerErr != nil {
		return "", false, h.ownerErr
	}

	if _, ok := h.devices[tap]; !ok {
		return "", false, nil
	}

	return h.aliases[tap], true, nil
}

// aliasOf is a device's alias on the fake host, empty for none.
func (h *harness) aliasOf(name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.aliases[name]
}

// putDevice places a network device on the fake host, as something other than this
// launch would.
func (h *harness) putDevice(name string, owner int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.devices[name] = owner
	delete(h.aliases, name)
}

// hasDevice reports whether the fake host still has a network device.
func (h *harness) hasDevice(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	_, ok := h.devices[name]

	return ok
}

// chownedPaths returns every path billet asked to chown.
func (h *harness) chownedPaths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]string(nil), h.chowned...)
}

// theLease is a lease id of the shape alloc mints: 32 hex characters.
const theLease = "9d7ab98c551bceec9a81e5da847f6837"

// theInstance is what billet names the compute for that lease.
var theInstance = provider.InstanceName(theLease)

// newHarness builds a provider whose every external effect is recorded.
//
// The binary is a REAL file behind a REAL symlink, because resolveExecName follows
// one and that resolution decides the directory List reads.
func newHarness(t *testing.T, opts ...Option) *harness {
	t.Helper()

	h, err := tryHarness(t, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return h
}

// tryHarness is newHarness for a test about what the constructor refuses: it
// returns New's error rather than failing.
func tryHarness(t *testing.T, opts ...Option) (*harness, error) {
	t.Helper()

	base := t.TempDir()
	bin := filepath.Join(base, "firecracker-v1.16.1")

	if err := os.WriteFile(bin, []byte("#!/bin/true\n"), 0o600); err != nil {
		t.Fatalf("write the stub binary: %v", err)
	}

	link := filepath.Join(base, "firecracker")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatalf("link the stub binary: %v", err)
	}

	// 0644 BECAUSE THAT IS WHAT A REAL ONE MUST BE. The preflight requires the guest
	// kernel to be readable by the unprivileged account each microVM runs as, since
	// billet hard-links it into a jail it does not own and deliberately does not take
	// ownership of it. A fixture at 0600 is a kernel no microVM could boot.
	//
	// This mattered rather than being tidiness: these tests only run where /dev/kvm
	// exists, so a 0600 fixture was green on the machine this was written on and
	// failed on the one the backend actually runs on.
	kernel := filepath.Join(base, "vmlinux")
	if err := os.WriteFile(kernel, []byte("not really a kernel"), 0o644); err != nil {
		t.Fatalf("write the stub kernel: %v", err)
	}

	// CHMOD RATHER THAN TRUSTING THE MODE ABOVE, because os.WriteFile applies it
	// through the umask — so on a machine with a stricter one the fixture would come
	// out 0600 again and this would fail somewhere else entirely.
	if err := os.Chmod(kernel, 0o644); err != nil {
		t.Fatalf("make the stub kernel readable: %v", err)
	}

	h := &harness{disk: &fakeDisk{device: "/dev/rbd0"}, devices: map[string]int{}, aliases: map[string]string{},
		hold: &fakeHold{}}

	cfg := config.FirecrackerConfig{
		BinaryPath:   link,
		JailerPath:   filepath.Join(base, "jailer"),
		KernelImage:  kernel,
		ChrootBase:   shortDir(t),
		JailUIDMin:   900000,
		JailUIDCount: 8,
		Bridge:       "br0",
	}

	fixed := []Option{
		// QUIET, so a suite of two dozen launches does not bury a real failure in
		// its own success messages.
		WithLogger(slog.New(slog.DiscardHandler)),
		withRunner(h.record),
		withTapOwner(h.tapOwner),
		withTapAlias(h.tapAlias),
		withCgroups(h.cgroupState, h.cgroupKill),
		// mknod and chown need root and a real device; what matters for these tests
		// is that they were CALLED with the right arguments, which the jail
		// assertions check by the file the fake creates.
		withPrivileged(
			func(path, _ string, _, _ int) error {
				return os.WriteFile(path, []byte("device node"), 0o600)
			},
			// EVERY PATH IN THE TREE, as chownTree changes them, so a chown that
			// reached a snapshot link is seen even when it named the directory.
			func(path string, _, _ int) error {
				h.mu.Lock()
				defer h.mu.Unlock()

				return filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
					if err != nil {
						return err
					}

					h.chowned = append(h.chowned, p)

					return nil
				})
			},
		),
		// GENEROUS, because no test here waits for it to expire: every fake VMM
		// answers, and a failed start is asserted at the start action. At 2 seconds a
		// race-instrumented run on a loaded CI runner missed the fake's first answer
		// and failed a test that had nothing wrong with it.
		WithBootWait(30 * time.Second),
	}

	p, err := New(testDeployment, cfg, h.disk, append(fixed, opts...)...)
	if err != nil {
		return nil, err
	}

	h.p = p
	cgroupBase := t.TempDir()
	mounts := filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(mounts, []byte("cgroup2 "+cgroupBase+" cgroup2 rw 0 0\n"), 0o600); err != nil {
		t.Fatalf("write the stub cgroup mount table: %v", err)
	}
	h.p.procMountsPath = mounts

	// AND THE SAME AS THE HOST'S WHOLE HIERARCHY, in the host's cgroup namespace.
	mountinfo := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(mountinfo, []byte("47 44 0:30 / "+cgroupBase+" rw,nosuid shared:7 - cgroup2 cgroup2 rw\n"),
		0o600); err != nil {
		t.Fatalf("write the stub mountinfo: %v", err)
	}

	h.p.procMountInfoPath = mountinfo
	h.p.cgroupNS = func(string) (string, error) { return initCgroupNS, nil }
	h.p.mountIDFn = func(string) (uint64, error) { return 47, nil }

	// AND A BOOT, which a cgroup billet found is recorded in.
	bootID := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(bootID, []byte(thisBoot+"\n"), 0o600); err != nil {
		t.Fatalf("write the stub boot id: %v", err)
	}

	h.p.bootIDPath = bootID
	h.p.kernelRelease = func() (string, error) { return "7.0.0-38-generic", nil }

	// A CGROUP'S REMOVAL TAKES THE FAKE ONE TOO, refused while it holds a process, as rmdir is.
	removeCgroup := h.p.removeCgroupFn
	h.p.removeCgroupFn = func(j jail) error {
		h.mu.Lock()
		if c := h.cgroups[j.id]; c != nil && c.populated {
			h.mu.Unlock()

			return fmt.Errorf("remove the cgroup of %s: %w", j.id, unix.EBUSY)
		}
		h.mu.Unlock()

		if err := removeCgroup(j); err != nil {
			return err
		}

		h.mu.Lock()
		delete(h.cgroups, j.id)
		h.mu.Unlock()

		return nil
	}

	// A HOST OF ITS OWN, so a snapshot's compatibility record has something fixed to
	// match, and a test can stage a host it was not taken on.
	cpuinfo := filepath.Join(t.TempDir(), "cpuinfo")
	if err := os.WriteFile(cpuinfo, []byte(aCPUInfo), 0o600); err != nil {
		t.Fatalf("write the stub cpuinfo: %v", err)
	}

	h.p.cpuinfoPath = cpuinfo
	h.p.hostKernel = func() (string, error) { return "6.1.155 #1 SMP PREEMPT_DYNAMIC", nil }

	// THE TEST RUNS AS ITSELF, not as a jail uid only root can create files as, so a
	// file it writes into a jail stands in for one the VMM wrote. The real check is
	// held by jailWritten's own test and by the real-host capture.
	h.p.jailWrote = func(st unix.Stat_t, res resources) bool {
		return int(st.Uid) == os.Geteuid() || jailWritten(st, res)
	}

	// AND IT ANSWERS AS THE TEST'S ACCOUNT, not a jail uid, so the uid check on its
	// connections has its own test (vmmexe_linux_test.go).
	h.p.apiAs = answeringAsAnyone

	// THE FAKE VMM IS NO PROCESS, so the executable it "runs" is the configured one.
	h.p.runningVMM = func(context.Context, jail, resources) (*os.File, error) { return os.Open(h.p.execPath) }

	// AND ITS DISKS ARE NO DEVICES, so a slot is taken to hold the device it was given
	// and a flush is recorded rather than made.
	h.p.slotHolds = func(string, string) bool { return true }
	h.p.openDisk = func(string) (diskHandle, error) { return syncedDisk{}, nil }
	// A CLONE TO GROW unless a test says it already fills its device.
	h.p.rootFills = func(string) (bool, error) { return false, nil }
	// AND EVERY GUEST ANSWERS AT ITS HOLD over a pipe, since a fake VMM has no vsock.
	h.p.holdDialer = h.hold.dial
	h.p.flushDisk = func(device string) error {
		h.mu.Lock()
		defer h.mu.Unlock()

		h.flushed = append(h.flushed, device)

		return h.flushErr
	}

	return h, nil
}

// aCPUInfo is two identical x86 cores, as /proc/cpuinfo lists them.
const aCPUInfo = `processor	: 0
vendor_id	: AuthenticAMD
cpu family	: 25
model		: 1
model name	: AMD EPYC 7713 64-Core Processor
stepping	: 1
microcode	: 0xa0011d5
cpu MHz		: 2000.000
flags		: fpu vme de pse sse sse2 avx avx2

processor	: 1
vendor_id	: AuthenticAMD
cpu family	: 25
model		: 1
model name	: AMD EPYC 7713 64-Core Processor
stepping	: 1
microcode	: 0xa0011d5
cpu MHz		: 3100.000
flags		: avx2 avx sse2 sse pse de vme fpu
`

// record is the runner seam: it captures the argv and, for the jailer, lets the
// test decide what the VMM does next. A command on a context already done is not run, as
// exec.CommandContext starts none.
func (h *harness) record(ctx context.Context, bin string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	h.mu.Lock()
	h.runs = append(h.runs, recordedRun{bin: bin, args: append([]string(nil), args...)})
	jailer := h.onJailer
	err := h.jailerErr
	refuse := h.refuse
	answer := h.answer
	h.mu.Unlock()

	// A SEAM FOR "THE HOST SAID NO". Several teardown properties are only about what
	// billet does when a command it issued FAILS, and a fake that always succeeds
	// cannot express them.
	if refuse != nil {
		if err := refuse(bin, args); err != nil {
			return nil, err
		}
	}

	if bin == ipBinary {
		if err := h.changeDevices(args); err != nil {
			return nil, err
		}
	}

	if strings.HasSuffix(bin, "jailer") {
		if err != nil {
			return nil, err
		}

		// THE REAL JAILER WRITES A PID FILE, so the fake does too. Without one, a
		// jail with an API socket and no pid file is the state billet refuses to
		// act on — it cannot tell whether a VMM is running — and every teardown in
		// the suite would stop there. The default points at a process that has
		// already exited, which is what a stopped VMM looks like; a test that needs
		// a live one writes its own over the top.
		h.writeExitedPID(idOf(args))

		if jailer != nil {
			jailer(idOf(args))
		}

		return nil, nil
	}

	if answer != nil {
		return answer(bin, args), nil
	}

	return nil, nil
}

// changeDevices applies an `ip` command billet ran to the fake host's devices, and
// refuses a name the host already has, as the kernel does.
func (h *harness) changeDevices(args []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	switch {
	// tuntap add dev <name> mode tap user <uid>
	case len(args) == 8 && args[0] == "tuntap" && args[1] == "add":
		// WHAT THE KERNEL ANSWERS for a name any device holds (measured, kernel 7.0 and
		// iproute2 6.1.0, 2026-12-03; isTapTaken).
		if _, taken := h.devices[args[3]]; taken {
			return errors.New("ioctl(TUNSETIFF): Device or resource busy")
		}

		owner, err := strconv.Atoi(args[7])
		if err != nil {
			owner = -1
		}

		h.devices[args[3]] = owner
	// link set dev <name> alias <alias>
	// (a workspace's veth is not modelled here, so its alias is kept without one)
	case len(args) == 6 && args[0] == "link" && args[1] == "set" && args[4] == "alias":
		h.aliases[args[3]] = args[5]
	// link set dev <name> name <new>: a tap's rename; a workspace's veth is not modelled
	case len(args) == 6 && args[0] == "link" && args[1] == "set" && args[4] == "name":
		owner, ok := h.devices[args[3]]
		if !ok {
			return nil
		}

		if _, taken := h.devices[args[5]]; taken {
			return errors.New("RTNETLINK answers: File exists")
		}

		h.devices[args[5]], h.aliases[args[5]] = owner, h.aliases[args[3]]
		delete(h.devices, args[3])
		delete(h.aliases, args[3])
	// link del dev <name>
	case len(args) == 4 && args[0] == "link" && args[1] == "del":
		delete(h.devices, args[3])
		delete(h.aliases, args[3])
	}

	return nil
}

// writeExitedPID puts a pid that has certainly exited into a jail's pid file.
//
// The honest default: a VMM that has stopped. It is a REAL pid rather than a made-up
// one, so the check billet performs — is this pid still the microVM — runs against
// the kernel rather than against a number chosen to please it.
func (h *harness) writeExitedPID(id string) {
	if id == "" {
		return
	}

	pid := os.Getpid()

	//nolint:noctx // a process that exists only to exit needs no cancellation
	if cmd := exec.Command("true"); cmd.Run() == nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}

	j := h.p.jailFor(id)

	//nolint:errcheck // a jail that has not been built yet has nowhere for this to go
	_ = os.WriteFile(j.pidFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

// idOf reads the --id out of a recorded jailer invocation.
func idOf(args []string) string {
	for i, a := range args {
		if a == "--id" && i+1 < len(args) {
			return args[i+1]
		}
	}

	return ""
}

// commands returns every recorded invocation.
func (h *harness) commands() []recordedRun {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]recordedRun(nil), h.runs...)
}

// ranWith reports whether any recorded command carried that argument.
func (h *harness) ranWith(arg string) bool {
	for _, r := range h.commands() {
		for _, a := range r.args {
			if a == arg {
				return true
			}
		}
	}

	return false
}

// everyArgument flattens every command billet ran, for the assertion that a
// credential is nowhere among them.
func (h *harness) everyArgument() string {
	var b strings.Builder

	for _, r := range h.commands() {
		b.WriteString(r.bin)
		b.WriteByte(' ')
		b.WriteString(strings.Join(r.args, " "))
		b.WriteByte('\n')
	}

	return b.String()
}

// serveVMM starts a fake VMM at the jail path the provider will look for, and
// returns it. Called from onJailer so the ordering matches production.
func (h *harness) serveVMM(t *testing.T, id string) *fakeVMM {
	t.Helper()

	v := startFakeVMM(t, h.p.jailFor(id).socket(), id)

	v.mu.Lock()
	v.root = h.p.jailFor(id).root()
	v.onLoad = func() { h.hold.restored(id) }
	v.mu.Unlock()

	return v
}

// aSpec is a launch that should succeed.
func aSpec() provider.Spec {
	return provider.Spec{
		Name:      theInstance,
		Image:     "ubuntu-2404-x64@g1",
		VCPU:      2,
		Memory:    2 * config.GiB,
		Disk:      20 * config.GiB,
		Command:   []string{"./run.sh"},
		Trust:     provider.TrustTrusted,
		JITConfig: theCredential,
	}
}

// theCredential is a stand-in for a runner registration, distinctive enough to
// find anywhere it should not be.
const theCredential = "JIT-REGISTRATION-e4f19a7c-do-not-leak"

// launch runs a successful launch and returns the VMM that served it.
func (h *harness) launch(t *testing.T) (*provider.Instance, *fakeVMM) {
	t.Helper()

	return h.launchSpec(t, aSpec())
}

// launchGolden launches theInstance as a golden build, the one microVM Capture takes.
func (h *harness) launchGolden(t *testing.T) (*provider.Instance, *fakeVMM) {
	t.Helper()

	return h.launchSpec(t, aGoldenBuild())
}

// launchSpec runs a successful launch of spec and returns the VMM that served it.
func (h *harness) launchSpec(t *testing.T, spec provider.Spec) (*provider.Instance, *fakeVMM) {
	t.Helper()

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	inst, err := h.p.Launch(t.Context(), spec)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}

	return inst, vmm
}

// writeSnapshot writes what a snapshot/create body names, inside the VMM's chroot.
// The caller holds v.mu.
func (v *fakeVMM) writeSnapshot(body map[string]any) error {
	for _, field := range []string{"snapshot_path", "mem_file_path"} {
		name, ok := body[field].(string)
		if !ok {
			return errors.New("snapshot/create without " + field)
		}

		if err := os.WriteFile(filepath.Join(v.root, name), []byte("written by the VMM at "+name), 0o600); err != nil {
			return err
		}
	}

	if v.onCreate != nil {
		v.onCreate(v.root)
	}

	return nil
}

// answeringAsAnyone is the VMM client for fake VMMs, which answer as the test's own
// account rather than a jail uid.
func answeringAsAnyone(socket string, _ int) *vmmAPI { return newVMMAPI(socket) }

// thisBoot is the harness's boot id; anotherBoot is one from before a reboot.
const (
	thisBoot    = "6f1c2f0e-3d4b-4c8e-9a1b-2c3d4e5f6a7b"
	anotherBoot = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
)
