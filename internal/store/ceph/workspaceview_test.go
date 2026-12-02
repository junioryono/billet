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
	"testing"
)

const (
	testView     = "fedcba9876543210fedcba9876543210"
	testForkView = ForkViewPrefix + "00112233445566778899aabbccddeeff"
)

// viewImage is one image of viewFake's pool.
type viewImage struct {
	id     string
	meta   map[string]string
	snaps  []string
	parent string
}

// viewFake is a cache pool of several images, with snapshots and clones, and this host's
// kernel table of rbd devices, answering the rbd verbs a view's life uses and recording
// every call.
type viewFake struct {
	mu     sync.Mutex
	t      *testing.T
	sysfs  string
	images map[string]*viewImage
	calls  [][]string
	next   int
	// stealStamp is an owner another write leaves on a view's stamp after this one's.
	stealStamp string
	// ambiguousRm answers a snapshot's removal as rbd answers a parent it could not open,
	// removing nothing, and nameless lists one snapshot with no name.
	ambiguousRm, nameless bool
}

func newViewFake(t *testing.T, deployment string) *viewFake {
	t.Helper()

	sysfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sysfs, "bus", "rbd", "devices"), 0o755); err != nil {
		t.Fatal(err)
	}

	return &viewFake{t: t, sysfs: sysfs, next: 3, images: map[string]*viewImage{
		testWorkspaceVolume: {id: "a1", meta: map[string]string{workspaceDeploymentKey: deployment}},
	}}
}

func (f *viewFake) image(spec string) (*viewImage, string, bool) {
	name := strings.TrimPrefix(spec, "billet-cache/")
	name, _, _ = strings.Cut(name, "@")
	img, ok := f.images[name]

	return img, name, ok
}

func (f *viewFake) mapped(name string) []string {
	entries, err := os.ReadDir(filepath.Join(f.sysfs, "bus", "rbd", "devices"))
	if err != nil {
		f.t.Errorf("read the fake kernel table: %v", err)
	}

	var ids []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", e.Name(), "name"))
		if err == nil && strings.TrimSpace(string(raw)) == name {
			ids = append(ids, e.Name())
		}
	}

	return ids
}

func (f *viewFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, args)
	words := dropFlags(args)
	verb := strings.Join(words[:min(2, len(words))], " ")
	last := words[len(words)-1]
	img, name, ok := f.image(last)
	enoent := errors.New("rbd: error opening image " + name + ": (2) No such file or directory")

	switch {
	case verb == "image-meta list":
		if !ok {
			return nil, enoent
		}

		return json.Marshal(img.meta)
	case verb == "image-meta set":
		img, _, ok = f.image(words[2])
		if !ok {
			return nil, enoent
		}

		img.meta[words[3]] = words[4]
		if f.stealStamp != "" && strings.HasPrefix(words[3], "billet.view.") {
			img.meta[words[3]] = f.stealStamp
		}

		return nil, nil
	case verb == "image-meta remove":
		img, _, ok = f.image(words[2])
		if ok {
			delete(img.meta, words[3])
		}

		return nil, nil
	case words[0] == "ls":
		var names []string
		for n := range f.images {
			names = append(names, n)
		}

		return json.Marshal(append([]string{}, names...))
	case verb == "snap ls":
		if !ok {
			return nil, enoent
		}

		listed := []map[string]any{}
		for i, s := range img.snaps {
			listed = append(listed, map[string]any{"name": s, "id": i + 1})
		}

		if f.nameless {
			listed = append(listed, map[string]any{"id": 99})
		}

		return json.Marshal(listed)
	case verb == "snap create":
		_, snap, _ := strings.Cut(last, "@")
		if !ok {
			return nil, enoent
		}

		if slices.Contains(img.snaps, snap) {
			return nil, cacheExitError{code: 17, message: "rbd: failed to create snapshot: (17) File exists"}
		}

		img.snaps = append(img.snaps, snap)

		return nil, nil
	case verb == "snap rm":
		_, snap, _ := strings.Cut(last, "@")
		if !ok || !slices.Contains(img.snaps, snap) || f.ambiguousRm {
			return nil, errors.New("rbd: failed to remove snapshot: (2) No such file or directory")
		}

		img.snaps = slices.DeleteFunc(img.snaps, func(s string) bool { return s == snap })

		return nil, nil
	case words[0] == "clone":
		source, dest := words[1], words[2]
		parent, _, ok := f.image(source)
		_, snap, _ := strings.Cut(source, "@")

		if !ok || !slices.Contains(parent.snaps, snap) {
			return nil, errors.New("rbd: error opening image: (2) No such file or directory")
		}

		if _, _, exists := f.image(dest); exists {
			return nil, cacheExitError{code: 17, message: "rbd: clone error: (17) File exists"}
		}

		_, destName, _ := f.image(dest)
		f.images[destName] = &viewImage{id: fmt.Sprintf("c%d", len(f.images)), meta: map[string]string{},
			parent: source}

		return nil, nil
	case words[0] == "info":
		if !ok {
			return nil, enoent
		}

		if pool, rest, found := strings.Cut(img.parent, "/"); found {
			image, snap, _ := strings.Cut(rest, "@")

			return fmt.Appendf(nil, `{"id":%q,"size":34359738368,"parent":{"pool":%q,"pool_namespace":"",`+
				`"image":%q,"snapshot":%q}}`, img.id, pool, image, snap), nil
		}

		return fmt.Appendf(nil, `{"id":%q,"size":34359738368}`, img.id), nil
	case verb == "device map":
		if !ok {
			return nil, enoent
		}

		id := fmt.Sprint(f.next)
		f.next++

		dir := filepath.Join(f.sysfs, "bus", "rbd", "devices", id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			f.t.Errorf("record the mapping %s: %v", id, err)
		}

		for attr, value := range map[string]string{
			"pool": "billet-cache", "pool_ns": "", "name": name, "current_snap": "-",
			"client_id": fmt.Sprintf("client%d", testKernelClient), "image_id": img.id,
		} {
			if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0o644); err != nil {
				f.t.Errorf("record the mapping %s's %s: %v", id, attr, err)
			}
		}

		return []byte("/dev/rbd" + id + "\n"), nil
	case verb == "device unmap":
		mapped := f.mapped(name)
		if len(mapped) == 0 {
			return nil, errors.New("rbd: sysfs write failed\nrbd: unmap failed: (22) Invalid argument")
		}

		_ = os.RemoveAll(filepath.Join(f.sysfs, "bus", "rbd", "devices", mapped[0]))

		return nil, nil
	case words[0] == "rm":
		if !ok {
			return nil, enoent
		}

		if len(f.mapped(name)) > 0 {
			return nil, errors.New("rbd: error: image still has watchers")
		}

		delete(f.images, name)

		return nil, nil
	}

	return nil, fmt.Errorf("unexpected rbd %v", args)
}

func (f *viewFake) ran(verb string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, call := range f.calls {
		if strings.HasPrefix(strings.Join(dropFlags(call), " "), verb) {
			n++
		}
	}

	return n
}

func viewClient(t *testing.T, f *viewFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
		withSysfs(f.sysfs))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// A VIEW IS STAMPED WITH ITS SOURCE'S OWNER BEFORE ITS SNAPSHOT IS TAKEN, AND READ BACK AS
// SO: a stamp that does not read back takes no snapshot, a view taken already is refused
// rather than answered, and none is taken of another deployment's volume.
func TestAViewIsStampedWithItsOwnerBeforeItIsTaken(t *testing.T) {
	t.Parallel()

	f := newViewFake(t, "deploy-a")
	c := viewClient(t, f)

	if err := c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err != nil {
		t.Fatalf("take the view: %v", err)
	}

	owner, held, err := c.WorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView)
	if err != nil || !held || owner != 4242 {
		t.Fatalf("the view reads as owner %d, held %t, %v; want 4242, held", owner, held, err)
	}

	if err := c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err == nil {
		t.Error("a view taken again over one already there was answered, not refused")
	}

	stolen := newViewFake(t, "deploy-a")
	stolen.stealStamp = "7"

	if err := viewClient(t, stolen).SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView,
		4242); err == nil || stolen.ran("snap create") != 0 {
		t.Errorf("a view whose stamp read back as another's was taken: %v", err)
	}

	// ANOTHER DEPLOYMENT'S VOLUME IS NEITHER STAMPED NOR VIEWED.
	theirs := newViewFake(t, "deploy-b")

	if err := viewClient(t, theirs).SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView,
		4242); err == nil || theirs.ran("snap create") != 0 || theirs.ran("image-meta set") != 0 {
		t.Errorf("another deployment's volume was stamped or viewed: %v", err)
	}

	for name, call := range map[string]func() error{
		"no owner": func() error {
			return c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 0)
		},
		"a view that is no id": func() error {
			return c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", "../x", 4242)
		},
	} {
		if err := call(); err == nil {
			t.Errorf("a view of %s was taken", name)
		}
	}
}

// A VIEW THAT IS GONE, OR OF A VOLUME THAT IS GONE, IS HELD BY NO ONE; A RELEASE REMOVES ITS
// SNAPSHOT AND ITS STAMP, AND ASKED AGAIN IS SUCCESS.
func TestAViewIsReleasedWithItsStampAndAgainIsNothing(t *testing.T) {
	t.Parallel()

	f := newViewFake(t, "deploy-a")
	c := viewClient(t, f)

	if _, held, err := c.WorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err != nil || held {
		t.Fatalf("a view never taken reads as held %t, %v", held, err)
	}

	if err := c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := c.RemoveWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err != nil {
			t.Fatalf("release the view: %v", err)
		}
	}

	img := f.images[testWorkspaceVolume]
	if len(img.snaps) != 0 || img.meta[viewOwnerKey(testView)] != "" {
		t.Fatalf("a released view left the snapshots %v and the stamp %q", img.snaps, img.meta[viewOwnerKey(testView)])
	}

	delete(f.images, testWorkspaceVolume)

	if err := c.RemoveWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err != nil {
		t.Errorf("a view of a volume that is gone was not released as nothing: %v", err)
	}

	if _, held, err := c.WorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err != nil || held {
		t.Errorf("a view of a volume that is gone reads as held %t, %v", held, err)
	}
}

// A VIEW IS RELEASED ONLY ON THE LISTING'S PROOF IT IS GONE, AND A LISTING PROVES AN
// ABSENCE ONLY WHOLE: a removal rbd answers as of nothing, while the view is still listed,
// is no release; and a listing holding a snapshot with no name proves no view absent.
func TestAViewIsReleasedOnlyOnProofItIsGone(t *testing.T) {
	t.Parallel()

	f := newViewFake(t, "deploy-a")
	c := viewClient(t, f)

	if err := c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.ambiguousRm = true
	f.mu.Unlock()

	if err := c.RemoveWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err == nil ||
		!strings.Contains(err.Error(), "still listed") {
		t.Errorf("a view still listed after a removal answered as of nothing was released: %v", err)
	}

	f.mu.Lock()
	f.ambiguousRm, f.nameless = false, true
	f.mu.Unlock()

	if err := c.RemoveWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err == nil ||
		!strings.Contains(err.Error(), "no name") {
		t.Errorf("a listing with a nameless snapshot proved the view gone: %v", err)
	}

	if _, held, err := c.WorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView); err == nil {
		t.Errorf("a listing with a nameless snapshot read the view as held %t, want could-not-tell", held)
	}
}

// A FORK'S CLONE OF ITS VIEW IS MADE ONCE, LABELLED, MAPPED ONCE, AND RELEASED WHOLE: its
// mapping let go of by name and the clone removed, and a release asked again is nothing.
func TestAForksViewIsClonedMappedAndReleased(t *testing.T) {
	t.Parallel()

	f := newViewFake(t, "deploy-a")
	c := viewClient(t, f)

	if err := c.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err != nil {
		t.Fatal(err)
	}

	var imageID string

	for range 2 {
		id, err := c.CloneWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, testForkView)
		if err != nil || id == "" || (imageID != "" && id != imageID) {
			t.Fatalf("clone the view: %q, %v", id, err)
		}

		imageID = id
	}

	clone, ok := f.images[testForkView]
	if !ok || clone.parent != "billet-cache/"+testWorkspaceVolume+"@view-"+testView ||
		clone.meta[workspaceDeploymentKey] != "deploy-a" || f.ran("clone") != 1 {
		t.Fatalf("the fork's clone is %+v (%t) after %d clones, want one of the view, labelled", clone, ok,
			f.ran("clone"))
	}

	device, err := c.MapForkView(t.Context(), testForkView, "deploy-a")
	if err != nil || !strings.HasPrefix(device, "/dev/rbd") {
		t.Fatalf("map the fork's view: %q, %v", device, err)
	}

	if again, err := c.MapForkView(t.Context(), testForkView, "deploy-a"); err != nil || again != device ||
		f.ran("device map") != 1 {
		t.Fatalf("a map asked again answered %q, %v after %d maps, want %q once", again, err, f.ran("device map"),
			device)
	}

	for range 2 {
		if err := c.ReleaseForkView(t.Context(), testForkView, "deploy-a", imageID, testWorkspaceVolume,
			testView); err != nil {
			t.Fatalf("release the fork's view: %v", err)
		}
	}

	if _, ok := f.images[testForkView]; ok || len(f.mapped(testForkView)) != 0 {
		t.Fatalf("a released fork's view is still in the pool (%t) or mapped %v", ok, f.mapped(testForkView))
	}

	// A CLONE OF THE NAME THAT IS ANOTHER'S CLONE is never taken for this view's.
	other := newViewFake(t, "deploy-a")
	other.images[testForkView] = &viewImage{id: "o", meta: map[string]string{workspaceDeploymentKey: "deploy-a"},
		parent: "billet-cache/" + testWorkspaceVolume + "@view-" + strings.Repeat("9", 32)}

	if _, err := viewClient(t, other).CloneWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView,
		testForkView); err == nil {
		t.Error("a clone of another view was taken for this one")
	}

	// NOR RELEASED FOR IT: a teardown of the fork that recorded another image's id removes
	// nothing, and neither does one with no id recorded of a clone of another volume.
	if err := viewClient(t, other).ReleaseForkView(t.Context(), testForkView, "deploy-a", "recorded-id",
		testWorkspaceVolume, testView); err == nil {
		t.Error("a clone whose id is not the one recorded was released")
	}

	if err := viewClient(t, other).ReleaseForkView(t.Context(), testForkView, "deploy-a", "",
		WorkspaceVolumePrefix+strings.Repeat("7", 32), testView); err == nil {
		t.Error("a clone of another volume was released as this fork's")
	}

	if _, ok := other.images[testForkView]; !ok {
		t.Error("a clone of another view was removed")
	}

	for name, call := range map[string]func() error{
		"a clone that is no fork's view": func() error {
			_, err := c.CloneWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView,
				testWorkspaceVolume)

			return err
		},
		"another deployment's clone": func() error {
			f.images[testForkView] = &viewImage{id: "z", meta: map[string]string{workspaceDeploymentKey: "deploy-b"}}

			return c.ReleaseForkView(t.Context(), testForkView, "deploy-a", "z", testWorkspaceVolume, testView)
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s was taken", name)
		}
	}

	if _, ok := f.images[testForkView]; !ok {
		t.Error("another deployment's clone was removed")
	}
}

// THE NAMES A PROVIDER SPELLS AGAIN are these: the Firecracker provider imports no store,
// and its own test pins the same words.
func TestAForksViewIsNamedAsTheProviderNamesIt(t *testing.T) {
	t.Parallel()

	if ForkViewPrefix != "forkview-" || viewSnapPrefix != "view-" {
		t.Errorf("a fork's view is %q and a view's snapshot %q", ForkViewPrefix, viewSnapPrefix)
	}
}

// A FORK'S CLONE IS RELEASED BY ITS IMAGE ID ONCE ITS VIEW'S SNAPSHOT MAY HAVE MOVED: a clone
// whose parent the trash renamed is still the clone, and an image of the name with another
// id, or a mapping left of another, is not.
func TestAForksCloneIsReleasedByItsImageIDWhateverItsParentIsNamed(t *testing.T) {
	t.Parallel()

	// EACH ON A CLONE OF ITS OWN whose view's snapshot moved to the trash while it read it,
	// renamed: released by its own id, released with none recorded, and kept for another's.
	for name, c := range map[string]struct {
		recorded func(id string) string
		released bool
	}{
		"its own id":         {recorded: func(id string) string { return id }, released: true},
		"no id recorded":     {recorded: func(string) string { return "" }, released: true},
		"another image's id": {recorded: func(string) string { return "another-image" }},
	} {
		f := newViewFake(t, "deploy-a")
		client := viewClient(t, f)

		if err := client.SnapshotWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, 4242); err != nil {
			t.Fatal(err)
		}

		id, err := client.CloneWorkspaceView(t.Context(), testWorkspaceVolume, "deploy-a", testView, testForkView)
		if err != nil {
			t.Fatal(err)
		}

		f.images[testForkView].parent = "billet-cache/" + testWorkspaceVolume + "@a3b2c1-trashed"

		err = client.ReleaseForkView(t.Context(), testForkView, "deploy-a", c.recorded(id), testWorkspaceVolume, testView)
		_, left := f.images[testForkView]

		if c.released && (err != nil || left) {
			t.Errorf("%s: the clone was not released (%v, left %t)", name, err, left)
		}

		if !c.released && (err == nil || !left) {
			t.Errorf("%s: the clone was released (%v, left %t)", name, err, left)
		}
	}
}
