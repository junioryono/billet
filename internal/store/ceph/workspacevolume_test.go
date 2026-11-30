package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testWorkspaceID     = "0123456789abcdef0123456789abcdef"
	testWorkspaceVolume = WorkspaceVolumePrefix + testWorkspaceID
	testWorkspaceHandle = "billet-cache/" + testWorkspaceVolume
)

// wsFake is a cache pool with at most one workspace volume, answering the rbd verbs a
// workspace volume's life uses and recording every call.
type wsFake struct {
	mu sync.Mutex

	calls [][]string

	exists   bool   // the pool lists the volume
	opens    bool   // and it opens
	label    string // its deployment label
	devices  []string
	watchers string // what `rbd status` answers, json
	failVerb string // a verb that fails with a timeout
	created  string // the size the create asked for
}

func newWSFake() *wsFake { return &wsFake{watchers: `{"watchers":[]}`} }

var errWSTimeout = errors.New("rbd: (110) Connection timed out")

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

		if f.label == "" {
			return []byte(`{}`), nil
		}

		return fmt.Appendf(nil, `{%q:%q}`, workspaceDeploymentKey, f.label), nil
	case verb == "image-meta set":
		f.label = words[len(words)-1]

		return nil, nil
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
	case verb == "device list":
		rows := make([]string, 0, len(f.devices))
		for _, d := range f.devices {
			rows = append(rows, fmt.Sprintf(`{"pool":"billet-cache","namespace":"","name":%q,"snap":"-","device":%q}`,
				testWorkspaceVolume, d))
		}

		return []byte("[" + strings.Join(rows, ",") + "]"), nil
	case verb == "device map":
		f.devices = append(f.devices, "/dev/rbd7")

		return []byte("/dev/rbd7\n"), nil
	case verb == "device unmap":
		f.devices = slices.DeleteFunc(f.devices, func(d string) bool { return slices.Contains(args, d) })

		return nil, nil
	case words[0] == "status":
		return []byte(f.watchers), nil
	case verb == "trash mv":
		if !f.exists {
			return nil, enoent
		}

		f.exists = false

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

func wsClient(t *testing.T, f *wsFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// A WORKSPACE'S FIRST LAUNCH CREATES ITS VOLUME AT THE SIZE ASKED, LABELS IT FOR ITS
// DEPLOYMENT AND MAPS IT; A LAUNCH ASKED AGAIN FINDS THE SAME DEVICE AND MAPS NOTHING.
func TestAWorkspaceVolumeIsCreatedLabelledAndMappedOnce(t *testing.T) {
	t.Parallel()

	f := newWSFake()
	c := wsClient(t, f)

	device, err := c.EnsureWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 32<<30)
	if err != nil || device != "/dev/rbd7" {
		t.Fatalf("EnsureWorkspaceVolume = %q, %v, want it mapped", device, err)
	}

	if f.created != "32768M" || f.label != "dep-1" {
		t.Errorf("the volume was created at %q and labelled %q, want 32768M for dep-1", f.created, f.label)
	}

	again, err := c.EnsureWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 32<<30)
	if err != nil || again != device || len(f.devices) != 1 {
		t.Errorf("a launch asked again = %q, %v, and the volume is mapped at %v, want the one device", again, err,
			f.devices)
	}
}

// A VOLUME ANOTHER DEPLOYMENT LABELLED IS NEITHER MAPPED NOR DISCARDED; ONE ANOTHER
// CLIENT HAS OPEN IS NOT MAPPED A SECOND TIME; ONE LISTED THAT WILL NOT OPEN, OR ONE
// WHOSE WATCHERS CANNOT BE READ, IS REFUSED AS COULD-NOT-TELL.
func TestAWorkspaceVolumeNotThisHostsToMapIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		stage  func(*wsFake)
		inUse  bool
		saying string
	}{
		"another deployment's": {stage: func(f *wsFake) { f.exists, f.opens, f.label = true, true, "dep-2" },
			saying: `deployment "dep-2"'s`},
		"open on another host": {stage: func(f *wsFake) {
			f.exists, f.opens, f.label = true, true, "dep-1"
			f.watchers = `{"watchers":[{"address":"192.0.2.9:0/1","client":42}]}`
		}, inUse: true, saying: "client.42"},
		"listed but unopenable": {stage: func(f *wsFake) { f.exists = true }, saying: "cannot be opened"},
		"watchers unreadable": {stage: func(f *wsFake) {
			f.exists, f.opens, f.label, f.failVerb = true, true, "dep-1", "status"
		}, saying: "could not tell"},
	} {
		f := newWSFake()
		tc.stage(f)

		_, err := wsClient(t, f).EnsureWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 1<<30)
		if err == nil || errors.Is(err, ErrWorkspaceVolumeInUse) != tc.inUse || !strings.Contains(err.Error(),
			tc.saying) {
			t.Errorf("EnsureWorkspaceVolume of a volume %s = %v, want %q", name, err, tc.saying)
		}

		if f.ran("device map") || f.ran("create") {
			t.Errorf("a refused volume %s was created or mapped", name)
		}
	}
}

// A VOLUME WITH NO LABEL IS CLAIMED: the label follows the create, and one cut short
// between them is still this deployment's, its id being one this ledger minted.
func TestAnUnlabelledWorkspaceVolumeIsClaimed(t *testing.T) {
	t.Parallel()

	f := newWSFake()
	f.exists, f.opens = true, true

	if _, err := wsClient(t, f).EnsureWorkspaceVolume(t.Context(), testWorkspaceVolume, "dep-1", 1<<30); err != nil {
		t.Fatal(err)
	}

	if f.label != "dep-1" || f.ran("create") {
		t.Errorf("the unlabelled volume was labelled %q (create ran: %t), want dep-1 and no create", f.label,
			f.ran("create"))
	}
}

// A NAME THAT IS NOT workspace-<id> IS REFUSED BEFORE RBD IS ASKED ANYTHING.
func TestOnlyAWorkspaceVolumesNameIsTaken(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"workspace-x", "golden-" + testWorkspaceID, "billet-" + testWorkspaceID,
		WorkspaceVolumePrefix + strings.ToUpper(testWorkspaceID), ""} {
		f := newWSFake()
		c := wsClient(t, f)

		if _, err := c.EnsureWorkspaceVolume(t.Context(), name, "dep-1", 1<<30); err == nil {
			t.Errorf("EnsureWorkspaceVolume(%q) succeeded", name)
		}

		if err := c.UnmapWorkspaceVolume(t.Context(), name); err == nil {
			t.Errorf("UnmapWorkspaceVolume(%q) succeeded", name)
		}

		if err := c.DiscardWorkspaceVolume(t.Context(), name, "dep-1"); err == nil {
			t.Errorf("DiscardWorkspaceVolume(%q) succeeded", name)
		}

		if len(f.calls) != 0 {
			t.Errorf("a bad name %q reached rbd: %v", name, f.calls)
		}
	}
}

// AN UNMAP LETS GO OF EVERY MAPPING HERE AND KEEPS THE VOLUME; A TABLE THAT CANNOT BE
// READ IS AN ERROR.
func TestAWorkspaceVolumeIsUnmappedAndKept(t *testing.T) {
	t.Parallel()

	f := newWSFake()
	f.exists, f.opens, f.label, f.devices = true, true, "dep-1", []string{"/dev/rbd7"}

	if err := wsClient(t, f).UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume); err != nil {
		t.Fatal(err)
	}

	if len(f.devices) != 0 || !f.exists || f.ran("trash") {
		t.Errorf("after the unmap the volume is mapped at %v, exists %t, trashed %t", f.devices, f.exists,
			f.ran("trash"))
	}

	failing := newWSFake()
	failing.failVerb = "device list"

	if err := wsClient(t, failing).UnmapWorkspaceVolume(t.Context(), testWorkspaceVolume); err == nil {
		t.Error("an unmap whose mapping table could not be read succeeded")
	}
}

// A DISCARD MOVES ONLY THIS DEPLOYMENT'S VOLUME, AND ONLY ONE NOTHING HAS OPEN, TO THE
// TRASH; ONE ALREADY GONE IS SUCCESS ONLY AS THE LISTING SAYS.
func TestAWorkspaceVolumeIsDiscardedOnlyWhenItIsThisDeploymentsAndClosed(t *testing.T) {
	t.Parallel()

	ok := newWSFake()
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
			f.watchers = `{"watchers":[{"address":"192.0.2.9:0/1","client":42}]}`
		}, refused: true},
		"listed but unopenable": {stage: func(f *wsFake) { f.exists = true }, refused: true},
		"already gone":          {stage: func(*wsFake) {}},
	} {
		f := newWSFake()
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

	c := wsClient(t, newWSFake())
	state := c.mappingState(&mappedDevice{Pool: "billet-cache", Name: testWorkspaceVolume, Snap: "-",
		Device: "/dev/rbd7"}, time.Now().Add(time.Hour), func(string) bool { return false })

	if state != MappingOther {
		t.Errorf("a workspace volume's mapping is judged %v, want one the sweep leaves alone", state)
	}

	f := newCacheFake()
	f.trash["id-ws"] = testWorkspaceVolume

	if n, err := cacheClient(t, f).PurgeTrash(t.Context()); err != nil || n != 1 {
		t.Errorf("PurgeTrash of a discarded workspace volume = %d, %v, want it deleted", n, err)
	}
}
