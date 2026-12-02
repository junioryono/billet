package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	testWorkspaceID     = "0123456789abcdef0123456789abcdef"
	testWorkspaceVolume = WorkspaceVolumePrefix + testWorkspaceID
	// testKernelClient is this host's kernel client, the one that holds its mappings.
	testKernelClient = 4152
)

// wsFake is a cache pool with at most one workspace volume, and this host's kernel
// table of rbd devices under a sysfs of its own, answering the rbd verbs a workspace
// volume's life uses and recording every call.
type wsFake struct {
	// attached is the volume's attachment mark, and forgetsMark a set of it that does
	// not take.
	attached    bool
	forgetsMark bool
	mu          sync.Mutex
	t           *testing.T

	sysfs string
	calls [][]string

	exists bool   // the pool lists the volume
	opens  bool   // and it opens
	label  string // its deployment label
	// stolen is a label another deployment's write leaves after this one's.
	stolen string
	// others are watchers on other hosts, as `rbd status` names them.
	others   []string
	next     int
	failVerb string // a verb that fails with a timeout
	created  string // the size the create asked for
	// stuck is an unmap the kernel answers and does not carry out.
	stuck bool
	// imageID is the volume's immutable id, which a map records in the kernel's table.
	imageID string
	// snaps are the volume's snapshots by name, and held those a clone still reads, whose
	// removal rbd refuses.
	snaps []string
	held  map[string]bool
}

func newWSFake(t *testing.T) *wsFake {
	t.Helper()

	sysfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sysfs, "bus", "rbd", "devices"), 0o755); err != nil {
		t.Fatal(err)
	}

	return &wsFake{t: t, sysfs: sysfs, next: 7, imageID: "5f1e2d3c4b5a"}
}

var errWSTimeout = errors.New("rbd: (110) Connection timed out")

// mapDevice records a kernel mapping of name as device id, as the kernel would.
func (f *wsFake) mapDevice(id, name string) {
	f.mapDeviceOf(id, name, f.imageID)
}

// mapDeviceOf records a kernel mapping of name as device id, of the image imageID.
func (f *wsFake) mapDeviceOf(id, name, imageID string) {
	dir := filepath.Join(f.sysfs, "bus", "rbd", "devices", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Errorf("record the mapping %s: %v", id, err)
	}

	for attr, value := range map[string]string{
		"pool": "billet-cache", "pool_ns": "", "name": name, "current_snap": "-",
		"client_id": fmt.Sprintf("client%d", testKernelClient), "image_id": imageID,
	} {
		if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0o644); err != nil {
			f.t.Errorf("record the mapping %s's %s: %v", id, attr, err)
		}
	}
}

// breakRecord makes one attribute of a device's kernel record unreadable: a directory
// where the kernel would have a file.
func (f *wsFake) breakRecord(id, attr string) {
	path := filepath.Join(f.sysfs, "bus", "rbd", "devices", id, attr)
	if err := os.Remove(path); err != nil {
		f.t.Errorf("remove %s: %v", path, err)
	}

	if err := os.Mkdir(path, 0o755); err != nil {
		f.t.Errorf("break %s: %v", path, err)
	}
}

func (f *wsFake) mappedHere() []string {
	entries, err := os.ReadDir(filepath.Join(f.sysfs, "bus", "rbd", "devices"))
	if err != nil {
		f.t.Errorf("read the fake kernel table: %v", err)
	}

	var ids []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", e.Name(), "name"))
		if err == nil && strings.TrimSpace(string(raw)) == testWorkspaceVolume {
			ids = append(ids, e.Name())
		}
	}

	return ids
}

func (f *wsFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, args)
	words := dropFlags(args)
	verb := strings.Join(words[:min(2, len(words))], " ")

	if f.failVerb != "" && strings.HasPrefix(verb, f.failVerb) {
		return nil, errWSTimeout
	}

	enoent := errors.New("rbd: error opening image " + testWorkspaceVolume + ": (2) No such file or directory")

	switch {
	case verb == "image-meta list":
		if !f.exists || !f.opens {
			return nil, enoent
		}

		meta := map[string]string{}
		if f.label != "" {
			meta[workspaceDeploymentKey] = f.label
		}

		if f.attached {
			meta[workspaceAttachedKey] = "1"
		}

		return json.Marshal(meta)
	case verb == "image-meta set" && slices.Contains(words, workspaceAttachedKey):
		if !f.exists || !f.opens {
			return nil, enoent
		}

		f.attached = !f.forgetsMark

		return nil, nil
	case verb == "image-meta set":
		f.label = words[len(words)-1]
		if f.stolen != "" {
			f.label = f.stolen
		}

		return nil, nil
	case words[0] == "info":
		if !f.exists || !f.opens {
			return nil, enoent
		}

		return fmt.Appendf(nil, `{"id":%q,"size":34359738368}`, f.imageID), nil
	case words[0] == "ls":
		if f.exists {
			return fmt.Appendf(nil, `[%q]`, testWorkspaceVolume), nil
		}

		return []byte(`[]`), nil
	case words[0] == "create":
		if f.exists {
			return nil, cacheExitError{code: 17, message: "rbd: create error: (17) File exists"}
		}

		f.exists, f.opens = true, true
		f.created = args[slices.Index(args, "--size")+1]

		return nil, nil
	case verb == "device map":
		id := fmt.Sprint(f.next)
		f.next++
		f.mapDevice(id, testWorkspaceVolume)

		return []byte("/dev/rbd" + id + "\n"), nil
	case verb == "device unmap":
		// BY NAME, ONE MAPPING OF THAT IMAGE, as the kernel resolves it; a number is
		// refused, so an unmap that named one fails here.
		if !slices.Contains(args, "billet-cache/"+testWorkspaceVolume) {
			return nil, fmt.Errorf("unmap of %v, which is not the workspace volume by name", args)
		}

		mapped := f.mappedHere()
		if len(mapped) == 0 {
			return nil, errors.New("rbd: sysfs write failed\nrbd: unmap failed: (22) Invalid argument")
		}

		if !f.stuck {
			_ = os.RemoveAll(filepath.Join(f.sysfs, "bus", "rbd", "devices", mapped[0]))
		}

		return nil, nil
	case words[0] == "status":
		watchers := slices.Clone(f.others)
		if len(f.mappedHere()) > 0 {
			watchers = append(watchers, fmt.Sprintf(`{"address":"192.0.2.1:0/7","client":%d}`, testKernelClient))
		}

		return []byte(`{"watchers":[` + strings.Join(watchers, ",") + `]}`), nil
	case verb == "trash mv":
		if !f.exists {
			return nil, enoent
		}

		// THE TRASH KEEPS NO IMAGE THAT STILL HAS A SNAPSHOT.
		if len(f.snaps) > 0 {
			return nil, errors.New("rbd: image has snapshots - these must be deleted with 'rbd snap purge'")
		}

		f.exists = false

		return nil, nil
	case verb == "snap ls":
		if !f.exists || !f.opens {
			return nil, enoent
		}

		listed := []map[string]any{}
		for i, name := range f.snaps {
			listed = append(listed, map[string]any{"name": name, "id": i + 1})
		}

		return json.Marshal(listed)
	case verb == "snap rm":
		_, name, _ := strings.Cut(words[len(words)-1], "@")
		if f.held[name] {
			return nil, errors.New("rbd: snapshot '" + name + "' is protected from removal")
		}

		f.snaps = slices.DeleteFunc(f.snaps, func(s string) bool { return s == name })

		return nil, nil
	case verb == "image-meta remove":
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected rbd %v", args)
	}
}

func (f *wsFake) ran(verb string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.ContainsFunc(f.calls, func(call []string) bool {
		return strings.HasPrefix(strings.Join(dropFlags(call), " "), verb)
	})
}

func wsClient(t *testing.T, f *wsFake, opts ...Option) *Client {
	t.Helper()

	c, err := New(valid(), append([]Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
		withRunner(f.run), withSysfs(f.sysfs)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

const otherHost = `{"address":"192.0.2.9:0/1","client":42}`

// A WORKSPACE'S FIRST LAUNCH CLAIMS ITS VOLUME, CREATED AT THE SIZE ASKED AND LABELLED FOR
// ITS DEPLOYMENT, AND MAPS NOTHING; THE MAP THAT FOLLOWS MAPS IT ONCE, and asked again
// answers the same device from the kernel's own table.
func TestAWorkspaceVolumeIsClaimedThenMappedOnce(t *testing.T) {
	t.Parallel()

	f := newWSFake(t)
	c := wsClient(t, f)

	if err := c.ClaimWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 32<<30); err != nil {
		t.Fatalf("ClaimWorkspaceVolume: %v", err)
	}

	if f.created != "32768M" || f.label != "dep-1" || f.ran("device map") {
		t.Fatalf("the claim created %q, labelled %q, mapped %t; want 32768M for dep-1 and nothing mapped",
			f.created, f.label, f.ran("device map"))
	}

	if err := c.ClaimWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 32<<30); err != nil {
		t.Fatalf("a claim asked again: %v", err)
	}

	device, err := c.MapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1")
	if err != nil || device != "/dev/rbd7" {
		t.Fatalf("MapWorkspaceVolume = %q, %v, want /dev/rbd7", device, err)
	}

	again, err := c.MapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1")
	if err != nil || again != device || len(f.mappedHere()) != 1 {
		t.Fatalf("a map asked again = %q, %v, mapped as %v; want the one device", again, err, f.mappedHere())
	}
}

// A VOLUME THIS HOST MAY NOT MAP IS REFUSED, AND NOTHING IS MAPPED: another deployment's;
// one another host has open, whether or not this host maps it too; one whose watchers,
// or this host's kernel table, cannot be read; and one mapped here twice.
func TestAWorkspaceVolumeNotThisHostsToMapIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		stage  func(*wsFake)
		inUse  bool
		saying string
	}{
		"another deployment's": {stage: func(f *wsFake) { f.label = "dep-2" }, saying: `"dep-2"`},
		"open on another host": {stage: func(f *wsFake) { f.others = []string{otherHost} }, inUse: true,
			saying: "client.42"},
		"mapped here and open on another host": {stage: func(f *wsFake) {
			f.mapDevice("3", testWorkspaceVolume)
			f.others = []string{otherHost}
		}, inUse: true, saying: "client.42"},
		"watchers unreadable": {stage: func(f *wsFake) { f.failVerb = "status" }, saying: "could not tell"},
		"a kernel record unreadable": {stage: func(f *wsFake) {
			f.mapDevice("3", testWorkspaceVolume)
			f.breakRecord("3", "name")
		}, saying: "kernel's record"},
		"mapped here twice": {stage: func(f *wsFake) {
			f.mapDevice("3", testWorkspaceVolume)
			f.mapDevice("4", testWorkspaceVolume)
		}, saying: "more than once"},
	} {
		f := newWSFake(t)
		f.exists, f.opens, f.label = true, true, "dep-1"
		tc.stage(f)

		_, err := wsClient(t, f).MapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1")
		if err == nil || errors.Is(err, ErrWorkspaceVolumeInUse) != tc.inUse || !strings.Contains(err.Error(),
			tc.saying) {
			t.Errorf("MapWorkspaceVolume of a volume %s = %v, want %q", name, err, tc.saying)
		}

		if f.ran("device map") {
			t.Errorf("a refused volume %s was mapped", name)
		}
	}
}

// A CLAIM TAKES AN UNLABELLED VOLUME, since only this ledger mints its id, and refuses one
// another deployment labelled, one listed that will not open, and one whose label read
// back as another's after this claim wrote its own.
func TestAWorkspaceVolumeIsClaimedOnlyWhenItIsThisDeployments(t *testing.T) {
	t.Parallel()

	unlabelled := newWSFake(t)
	unlabelled.exists, unlabelled.opens = true, true

	if err := wsClient(t, unlabelled).ClaimWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1",
		1<<30); err != nil || unlabelled.label != "dep-1" || unlabelled.ran("create") {
		t.Fatalf("claim of an unlabelled volume = %v, labelled %q, created %t", err, unlabelled.label,
			unlabelled.ran("create"))
	}

	for name, tc := range map[string]struct {
		stage  func(*wsFake)
		saying string
	}{
		"another deployment's":  {func(f *wsFake) { f.exists, f.opens, f.label = true, true, "dep-2" }, `"dep-2"`},
		"listed but unopenable": {func(f *wsFake) { f.exists = true }, "cannot be opened"},
		"a label overwritten":   {func(f *wsFake) { f.stolen = "dep-2" }, `"dep-2"`},
	} {
		f := newWSFake(t)
		tc.stage(f)

		err := wsClient(t, f).ClaimWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 1<<30)
		if err == nil || !strings.Contains(err.Error(), tc.saying) {
			t.Errorf("claim of a volume %s = %v, want %q", name, err, tc.saying)
		}
	}
}

// A NAME THAT IS NOT workspace-<id>, OR NO DEPLOYMENT, IS REFUSED BEFORE RBD IS ASKED
// ANYTHING.
func TestOnlyAWorkspaceVolumesNameIsTaken(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, deployment string }{
		{"workspace-x", "dep-1"}, {"golden-" + testWorkspaceID, "dep-1"}, {"billet-" + testWorkspaceID, "dep-1"},
		{WorkspaceVolumePrefix + strings.ToUpper(testWorkspaceID), "dep-1"}, {"", "dep-1"},
		{testWorkspaceVolume, ""}, {testWorkspaceVolume, " "},
	} {
		f := newWSFake(t)
		c := wsClient(t, f)

		for verb, call := range map[string]func() error{
			"claim": func() error {
				return c.ClaimWorkspaceVolume(t.Context(), tc.name, tc.deployment, 1<<30)
			},
			"map": func() error {
				_, err := c.MapWorkspaceVolume(t.Context(), tc.name, tc.deployment)

				return err
			},
			"unmap":   func() error { return c.UnmapWorkspaceVolume(t.Context(), tc.name, tc.deployment) },
			"discard": func() error { return c.DiscardWorkspaceVolume(t.Context(), tc.name, tc.deployment) },
		} {
			if err := call(); err == nil {
				t.Errorf("%s of %q for %q succeeded", verb, tc.name, tc.deployment)
			}
		}

		if len(f.calls) != 0 {
			t.Errorf("%q for %q reached rbd: %v", tc.name, tc.deployment, f.calls)
		}
	}
}

// AN UNMAP LETS GO OF EVERY MAPPING HERE AND KEEPS THE VOLUME, AND IS PROVED BY THE
// KERNEL'S OWN TABLE: one the kernel did not carry out, one whose table cannot be read,
// and another deployment's volume are each an error, the last never unmapped.
func TestAWorkspaceVolumeIsUnmappedOnlyOnTheKernelsProof(t *testing.T) {
	t.Parallel()

	f := newWSFake(t)
	f.exists, f.opens, f.label = true, true, "dep-1"
	f.mapDevice("7", testWorkspaceVolume)
	f.mapDevice("8", "billet-some-job")

	if err := wsClient(t, f).UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1"); err != nil {
		t.Fatal(err)
	}

	if len(f.mappedHere()) != 0 || !f.exists || f.ran("trash") {
		t.Errorf("after the unmap the volume is mapped as %v, exists %t, trashed %t", f.mappedHere(), f.exists,
			f.ran("trash"))
	}

	if _, err := os.Stat(filepath.Join(f.sysfs, "bus", "rbd", "devices", "8")); err != nil {
		t.Errorf("another image's mapping was let go of: %v", err)
	}

	// A DEVICE THAT WENT WHILE THE TABLE WAS READ IS GONE, and an unlabelled volume is
	// still this deployment's to unmap.
	gone := newWSFake(t)
	gone.exists, gone.opens = true, true
	gone.mapDevice("7", testWorkspaceVolume)

	if err := os.Symlink(filepath.Join(gone.sysfs, "nowhere"), filepath.Join(gone.sysfs, "bus", "rbd", "devices",
		"9")); err != nil {
		t.Fatal(err)
	}

	// KERNFS ANSWERS ENODEV FOR A NODE IT IS REMOVING, which is gone as ENOENT is.
	vanishing := withSysfsReader(func(path string) ([]byte, error) {
		if strings.Contains(path, filepath.Join("devices", "9")+string(filepath.Separator)) {
			return nil, syscall.ENODEV
		}

		return os.ReadFile(path)
	})

	if err := wsClient(t, gone, vanishing).UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume,
		"dep-1"); err != nil || len(gone.mappedHere()) != 0 {
		t.Errorf("an unmap beside a device that went = %v, still mapped as %v", err, gone.mappedHere())
	}

	for name, stage := range map[string]func(*wsFake){
		"an unmap the kernel did not carry out": func(f *wsFake) { f.stuck = true },
		"a kernel record unreadable":            func(f *wsFake) { f.breakRecord("7", "pool") },
		"another deployment's":                  func(f *wsFake) { f.label = "dep-2" },
	} {
		f := newWSFake(t)
		f.exists, f.opens, f.label = true, true, "dep-1"
		f.mapDevice("7", testWorkspaceVolume)
		stage(f)

		if err := wsClient(t, f).UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1"); err == nil {
			t.Errorf("%s: the unmap succeeded", name)
		}

		if name == "another deployment's" && f.ran("device unmap") {
			t.Errorf("another deployment's volume was unmapped")
		}
	}
}

// A DISCARD MOVES ONLY THIS DEPLOYMENT'S VOLUME, AND ONLY ONE NOTHING HAS OPEN, TO THE
// TRASH; ONE ALREADY GONE IS SUCCESS ONLY AS THE LISTING SAYS.
func TestAWorkspaceVolumeIsDiscardedOnlyWhenItIsThisDeploymentsAndClosed(t *testing.T) {
	t.Parallel()

	ok := newWSFake(t)
	ok.exists, ok.opens, ok.label = true, true, "dep-1"

	if err := wsClient(t, ok).DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1"); err != nil ||
		ok.exists {
		t.Fatalf("DiscardWorkspaceVolume = %v, volume still listed: %t", err, ok.exists)
	}

	for name, tc := range map[string]struct {
		stage   func(*wsFake)
		refused bool
	}{
		"another deployment's": {stage: func(f *wsFake) { f.exists, f.opens, f.label = true, true, "dep-2" },
			refused: true},
		"open": {stage: func(f *wsFake) {
			f.exists, f.opens, f.label = true, true, "dep-1"
			f.others = []string{otherHost}
		}, refused: true},
		"mapped here": {stage: func(f *wsFake) {
			f.exists, f.opens, f.label = true, true, "dep-1"
			f.mapDevice("7", testWorkspaceVolume)
		}, refused: true},
		"listed but unopenable": {stage: func(f *wsFake) { f.exists = true }, refused: true},
		"unlabelled":            {stage: func(f *wsFake) { f.exists, f.opens = true, true }},
		"already gone":          {stage: func(*wsFake) {}},
	} {
		f := newWSFake(t)
		tc.stage(f)

		err := wsClient(t, f).DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1")
		if (err != nil) != tc.refused {
			t.Errorf("DiscardWorkspaceVolume of a volume %s = %v, want refused %t", name, err, tc.refused)
		}

		if tc.refused && f.ran("trash mv") {
			t.Errorf("a refused discard of a volume %s moved it to the trash", name)
		}
	}
}

// A DISCARDED WORKSPACE VOLUME IS THE TRASH PURGE'S TO DELETE, AND A MAPPING OF A
// RUNNING ONE IS NEVER THE KERNEL-MAPPING SWEEP'S TO TAKE.
func TestAWorkspaceVolumeIsPurgedButNeverSweptWhileMapped(t *testing.T) {
	t.Parallel()

	if !workspaceTrashName(testWorkspaceVolume) || workspaceTrashName("workspace-x") {
		t.Error("the purge's filter does not take exactly workspace-<id>")
	}

	c := wsClient(t, newWSFake(t))
	state := c.mappingState(&mappedDevice{Pool: "billet-cache", Name: testWorkspaceVolume, Snap: "-",
		Device: "/dev/rbd7"}, time.Now().Add(time.Hour), func(string) bool { return false })

	if state != MappingOther {
		t.Errorf("a workspace volume's mapping is judged %v, want one the sweep leaves alone", state)
	}

	f := newCacheFake()
	f.trash["id-ws"] = testWorkspaceVolume

	if n, err := cacheClient(t, f, withSysfs(t.TempDir())).PurgeTrash(t.Context()); err != nil || n != 1 {
		t.Errorf("PurgeTrash of a discarded workspace volume = %d, %v, want it deleted", n, err)
	}
}

// A DISCARDED CHECKOUT THIS HOST STILL MAPS IS LET GO OF BEFORE ITS PURGE, by its image's
// id: a map the kernel finished after the discard leaves a mapping that would keep the
// image for ever. One of another image of the name is left, and its purge waits.
func TestATrashedCheckoutStillMappedHereIsLetGoOfBeforeItsPurge(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, imageID string
		// unlocked is a client given no checkout lock, and goneUnderLock a mapping a
		// discard asked again let go of while the purge waited for the lock.
		unlocked      bool
		goneUnderLock bool
		wantPurged    int
		wantUnmapped  bool
	}{
		{name: "the trashed image's own mapping", imageID: "id-ws", wantPurged: 1, wantUnmapped: true},
		{name: "another image's mapping of the name", imageID: "0ther", wantPurged: 0},
		{name: "a client without the checkout's lock", imageID: "id-ws", unlocked: true, wantPurged: 0},
		{name: "a mapping let go of while the purge waited", imageID: "id-ws", goneUnderLock: true,
			wantPurged: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ws := newWSFake(t)
			ws.mapDeviceOf("12", testWorkspaceVolume, tc.imageID)
			device := filepath.Join(ws.sysfs, "bus", "rbd", "devices", "12")

			f := newCacheFake()
			f.trash["id-ws"] = testWorkspaceVolume

			var (
				order    []string
				held     bool
				attempts int
			)

			run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
				switch {
				case slices.Contains(args, "device") && slices.Contains(args, "unmap"):
					if !slices.Contains(args, "billet-cache/"+testWorkspaceVolume) {
						return nil, fmt.Errorf("unmap of %v, which is not the trashed volume by name", args)
					}

					attempts++

					if !held {
						return nil, errors.New("an unmap of a trashed checkout outside its lock")
					}

					order = append(order, "unmap")

					return nil, os.RemoveAll(device)
				case slices.Contains(args, "trash") && slices.Contains(args, "rm"):
					order = append(order, "purge")
				}

				return f.run(ctx, bin, args)
			}

			opts := []Option{withSysfs(ws.sysfs), withRunner(run)}
			if !tc.unlocked {
				opts = append(opts, WithWorkspaceVolumeLock(func(_ context.Context, name string) (func(), error) {
					if name != testWorkspaceVolume {
						return nil, fmt.Errorf("the lock of %s, not the trashed checkout's", name)
					}

					held = true

					if tc.goneUnderLock {
						if err := os.RemoveAll(device); err != nil {
							t.Errorf("let go of the mapping: %v", err)
						}
					}

					return func() { held = false }, nil
				}))
			}

			n, err := cacheClient(t, f, opts...).PurgeTrash(t.Context())
			if n != tc.wantPurged {
				t.Fatalf("PurgeTrash purged %d (%v), want %d", n, err, tc.wantPurged)
			}

			if tc.goneUnderLock {
				if err != nil || attempts != 0 {
					t.Errorf("a mapping already let go of: %d unmaps attempted (%v), want none and the purge", attempts,
						err)
				}

				return
			}

			if tc.wantUnmapped {
				if err != nil || !slices.Equal(order, []string{"unmap", "purge"}) {
					t.Errorf("the purge asked %v (%v), want its mapping let go of first", order, err)
				}

				return
			}

			if attempts != 0 {
				t.Errorf("an unmap was attempted %d times", attempts)
			}

			if err == nil || slices.Contains(order, "unmap") {
				t.Errorf("another image's mapping of the name: %v asked, %v; want it left and the purge to wait",
					order, err)
			}

			if _, statErr := os.Stat(device); statErr != nil {
				t.Errorf("another image's mapping is gone: %v", statErr)
			}
		})
	}
}

// A WORKSPACE VOLUME'S ATTACHMENT IS MARKED ON THE VOLUME, and read back: never marked
// or absent from the pool is not attached, and anything that cannot be read, or is
// another deployment's, is an error, never "not attached" (#976).
func TestAWorkspaceVolumesAttachmentIsMarkedOnTheVolume(t *testing.T) {
	t.Parallel()

	f := newWSFake(t)
	f.exists, f.opens, f.label = true, true, "dep-1"
	c := wsClient(t, f)

	if attached, err := c.WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-1"); err != nil || attached {
		t.Fatalf("an unmarked volume is attached %t (%v), want false", attached, err)
	}

	if err := c.MarkWorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-1"); err != nil {
		t.Fatalf("MarkWorkspaceVolumeAttached: %v", err)
	}

	if attached, err := c.WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-1"); err != nil || !attached {
		t.Fatalf("a marked volume is attached %t (%v), want true", attached, err)
	}

	forgets := newWSFake(t)
	forgets.exists, forgets.opens, forgets.label, forgets.forgetsMark = true, true, "dep-1", true

	if err := wsClient(t, forgets).MarkWorkspaceVolumeAttached(t.Context(), testWorkspaceVolume,
		"dep-1"); err == nil {
		t.Error("a mark that did not take was answered as made")
	}

	if err := wsClient(t, f).MarkWorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-2"); err == nil {
		t.Error("another deployment's volume was marked")
	}

	if _, err := c.WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-2"); err == nil {
		t.Error("another deployment's volume was answered for")
	}

	absent := newWSFake(t)
	if attached, err := wsClient(t, absent).WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume,
		"dep-1"); err != nil || attached {
		t.Errorf("an absent volume is attached %t (%v), want false", attached, err)
	}

	listed := newWSFake(t)
	listed.exists = true
	if _, err := wsClient(t, listed).WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-1"); err == nil {
		t.Error("a volume listed and not opening was answered as never attached")
	}

	unread := newWSFake(t)
	unread.exists, unread.opens, unread.failVerb = true, true, "image-meta"
	if _, err := wsClient(t, unread).WorkspaceVolumeAttached(t.Context(), testWorkspaceVolume, "dep-1"); err == nil {
		t.Error("a volume whose metadata would not read was answered as never attached")
	}
}

// A MAPPING OF ANOTHER IMAGE GIVEN THE VOLUME'S NAME IS NEVER THE VOLUME'S: the kernel
// keeps the name an image was mapped under through a rename, so the map and the unmap
// judge a mapping by the image's immutable id, and refuse one that is not this image's.
func TestAMappingOfAnotherImageOfTheVolumesNameIsRefused(t *testing.T) {
	t.Parallel()

	f := newWSFake(t)
	f.exists, f.opens, f.label = true, true, "dep-1"
	f.mapDeviceOf("3", testWorkspaceVolume, "0ld1mage")
	c := wsClient(t, f)

	if device, err := c.MapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1"); err == nil ||
		!strings.Contains(err.Error(), "not this volume's mapping") {
		t.Errorf("a map beside another image's mapping of the name = %q, %v; want it refused", device, err)
	}

	if err := c.UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1"); err == nil ||
		!strings.Contains(err.Error(), "not this volume's mapping") {
		t.Errorf("an unmap beside another image's mapping of the name = %v, want it refused", err)
	}

	if len(f.mappedHere()) != 1 || f.ran("device") {
		t.Errorf("the other image's mapping was touched: %v mapped, device commands run %t", f.mappedHere(),
			f.ran("device"))
	}
}

// A DISCARDED VOLUME'S VIEWS GO FIRST (#1150), since the trash keeps no image that still has
// a snapshot; only a view's snapshot is removed, and one a fork's clone still reads holds
// the discard, the volume kept, to be asked again once the clone is gone.
func TestAWorkspaceVolumesViewsAreRemovedBeforeItIsDiscarded(t *testing.T) {
	t.Parallel()

	view := "view-" + strings.Repeat("a", 32)
	held := "view-" + strings.Repeat("b", 32)

	f := newWSFake(t)
	f.exists, f.opens, f.label = true, true, "deploy-a"
	f.snaps = []string{view, "unrelated"}
	f.held = map[string]bool{}

	c := wsClient(t, f)

	// A SNAPSHOT THAT IS NO VIEW IS NOT BILLET'S TO REMOVE: it holds the discard as rbd does.
	if err := c.DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, "deploy-a"); err == nil || !f.exists {
		t.Fatalf("a volume holding a snapshot that is no view was discarded: %v", err)
	}

	if slices.Contains(f.snaps, view) || !slices.Contains(f.snaps, "unrelated") {
		t.Fatalf("the discard left the snapshots %v, want the view removed and nothing else", f.snaps)
	}

	f.snaps = []string{held}
	f.held[held] = true

	if err := c.DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, "deploy-a"); err == nil || !f.exists {
		t.Fatalf("a volume whose view a clone reads was discarded: %v", err)
	}

	f.held[held] = false

	if err := c.DiscardWorkspaceVolume(t.Context(), testWorkspaceVolume, "deploy-a"); err != nil || f.exists ||
		len(f.snaps) != 0 {
		t.Fatalf("a volume whose views are gone was discarded as %v, listed %t, snapshots %v", err, f.exists, f.snaps)
	}
}
