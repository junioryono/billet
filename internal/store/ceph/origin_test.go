package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeImage is one image in the fake cache pool.
type fakeImage struct {
	id     string
	parent imageParent
}

// originFake is the cache pool, this host's kernel table and the kernel's sysfs
// record of each device, changed by the commands that change them.
type originFake struct {
	t     *testing.T
	calls [][]string
	// images is what the cache pool lists, by name.
	images map[string]fakeImage
	// meta is each image's origin generation metadata, by image id.
	meta map[string]string
	// rows is the kernel's mapping table.
	rows []mappedDevice
	// sysfs is the root the client reads the kernel's records under.
	sysfs  string
	nextID int
	nextDv int
	// writable maps the next device read-write whatever was asked.
	writable bool
	// mapErr fails every map, after mapping when mapAnyway is set.
	mapErr    error
	mapAnyway bool
	// metaErr fails every metadata write.
	metaErr error
	// listErr fails `rbd ls`.
	listErr error
	// duringMeta runs while a metadata read is answering, before its answer.
	duringMeta func()
	// incomplete adds a row that does not say whose it is.
	incomplete bool
	size       int64
}

func newOriginFake(t *testing.T) *originFake {
	t.Helper()

	return &originFake{t: t, images: map[string]fakeImage{}, meta: map[string]string{}, sysfs: t.TempDir(),
		size: 80 << 30}
}

// add puts an image in the pool and answers its id.
func (f *originFake) add(name string, parent imageParent) string {
	f.nextID++
	id := fmt.Sprintf("img%04d", f.nextID)
	f.images[name] = fakeImage{id: id, parent: parent}

	return id
}

// mapImage maps an image as the kernel does, recording it in sysfs.
func (f *originFake) mapImage(name string, readOnly bool) string {
	f.t.Helper()

	n := strconv.Itoa(f.nextDv)
	f.nextDv++
	device := "/dev/rbd" + n
	f.rows = append(f.rows, mappedDevice{ID: n, Pool: "billet-cache", Name: name, Device: device, Snap: "-"})

	ro := "0"
	if readOnly {
		ro = "1"
	}

	dir := filepath.Join(f.sysfs, "bus", "rbd", "devices", n)
	for file, value := range map[string]string{
		filepath.Join(dir, "image_id"):                          f.images[name].id,
		filepath.Join(dir, "pool"):                              "billet-cache",
		filepath.Join(dir, "pool_ns"):                           "",
		filepath.Join(dir, "current_snap"):                      "-",
		filepath.Join(f.sysfs, "class", "block", "rbd"+n, "ro"): ro,
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value+"\n"), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}

	return device
}

func (f *originFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.calls = append(f.calls, args)
	words := positional(args)
	verb := strings.Join(words, " ")
	nameOf := func(spec string) string { _, name, _ := strings.Cut(spec, "/"); return name }

	switch {
	case strings.HasPrefix(verb, "device list"):
		rows := make([]any, 0, len(f.rows)+1)
		for _, r := range f.rows {
			rows = append(rows, r)
		}
		if f.incomplete {
			rows = append(rows, map[string]string{"device": "/dev/rbd9"})
		}

		return json.Marshal(rows)

	case strings.HasPrefix(verb, "device map "):
		var device string
		if f.mapErr == nil || f.mapAnyway {
			device = f.mapImage(nameOf(words[2]), !f.writable && strings.Contains(strings.Join(args, " "), "--read-only"))
		}
		if f.mapErr != nil {
			return nil, f.mapErr
		}

		return []byte(device + "\n"), nil

	case strings.HasPrefix(verb, "device unmap "):
		for i, r := range f.rows {
			if r.Device == words[2] {
				f.rows = append(f.rows[:i], f.rows[i+1:]...)

				return nil, nil
			}
		}

		return nil, errors.New("rbd: unmap failed: (22) Invalid argument")

	case verb == "ls":
		if f.listErr != nil {
			return nil, f.listErr
		}

		names := []string{}
		for name := range f.images {
			names = append(names, name)
		}

		return json.Marshal(names)

	case strings.HasPrefix(verb, "clone "):
		pool, gen, _ := strings.Cut(words[1], "/")
		image, snap, _ := strings.Cut(gen, "@")
		f.add(nameOf(words[2]), imageParent{Pool: pool, Image: image, Snapshot: snap})

		return nil, nil

	case strings.HasPrefix(verb, "info "):
		image, ok := f.images[nameOf(words[1])]
		if !ok {
			return nil, errors.New("rbd: error opening image: (2) No such file or directory")
		}

		return json.Marshal(map[string]any{"id": image.id, "size": f.size, "parent": image.parent})

	case strings.HasPrefix(verb, "image-meta get "):
		if f.duringMeta != nil {
			f.duringMeta()
		}
		value, ok := f.meta[f.images[nameOf(words[2])].id]
		if !ok {
			return nil, errors.New("rbd: failed to get metadata: (2) No such file or directory")
		}

		return []byte(value + "\n"), nil

	case strings.HasPrefix(verb, "image-meta set "):
		if f.metaErr != nil {
			return nil, f.metaErr
		}
		f.meta[f.images[nameOf(words[2])].id] = words[4]

		return nil, nil

	case strings.HasPrefix(verb, "trash mv "):
		if _, ok := f.images[nameOf(words[2])]; !ok {
			return nil, errors.New("rbd: (2) No such file or directory")
		}
		delete(f.images, nameOf(words[2]))

		return nil, nil
	}

	return nil, fmt.Errorf("the fake does not answer %v", args)
}

// positional is an invocation's words without its flags, every one of which takes
// a value except the boolean ones billet passes.
func positional(args []string) []string {
	var words []string

	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--read-only" || args[i] == "--no-progress":
		case strings.HasPrefix(args[i], "-"):
			i++
		default:
			words = append(words, args[i])
		}
	}

	return words
}

func (f *originFake) count(verb string) int {
	n := 0

	for _, call := range f.calls {
		if got := strings.Join(positional(call), " "); got == verb || strings.HasPrefix(got, verb+" ") {
			n++
		}
	}

	return n
}

func originClient(t *testing.T, f *originFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
		withSysfs(f.sysfs))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

const (
	testGeneration = "ubuntu-2404-x64@g1"
	testOrigin     = "billet-origin-0123456789abcdef-0123456789abcdef01234567"
)

var testParent = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}

// a recorded origin, as a node left one.
func (f *originFake) recorded(name string) {
	f.meta[f.add(name, testParent)] = testGeneration
}

// A NEW ORIGIN IS A CLONE OF THE GENERATION, IN THE CACHE POOL, RECORDING WHICH, AND
// MAPPED READ-ONLY.
func TestANewOriginIsAReadOnlyCloneThatRecordsItsGeneration(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)

	device, size, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil {
		t.Fatalf("EnsureOrigin: %v", err)
	}

	if device != "/dev/rbd0" || size != 80<<30 {
		t.Errorf("EnsureOrigin answered %s and %d bytes", device, size)
	}

	image, ok := f.images[testOrigin]
	if !ok || image.parent != testParent {
		t.Errorf("the origin is %+v (listed %v), not a clone of billet-images/%s", image, ok, testGeneration)
	}

	if f.meta[image.id] != testGeneration {
		t.Errorf("the origin records %q as its generation", f.meta[image.id])
	}

	if strings.Count(fmt.Sprint(f.calls), "--read-only") != 1 {
		t.Errorf("the origin was not mapped read-only once: %v", f.calls)
	}
}

// AN ORIGIN THIS HOST ALREADY MAPS IS ANSWERED, NEVER MAPPED AGAIN: a second map
// gives the image a second device.
func TestAMappedOriginIsAnsweredAndNotMappedAgain(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	mapped := f.mapImage(testOrigin, true)

	device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil || device != mapped {
		t.Fatalf("EnsureOrigin answered %q, %v; want the mapped %s", device, err, mapped)
	}

	if n := f.count("device map") + f.count("clone"); n != 0 {
		t.Errorf("a mapped origin was cloned or mapped again: %v", f.calls)
	}
}

// AN UNMAPPED ORIGIN THE POOL HOLDS IS MAPPED, NOT CLONED AGAIN, even after a reap
// renamed its parent's snapshot.
func TestAnOriginThePoolHoldsIsMappedNotClonedAgain(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	id := f.add(testOrigin, imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "renamed-by-a-reap"})
	f.meta[id] = testGeneration

	device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil || device != "/dev/rbd0" {
		t.Fatalf("EnsureOrigin answered %q, %v", device, err)
	}

	if f.count("clone") != 0 {
		t.Errorf("an origin the pool holds was cloned again: %v", f.calls)
	}
}

// AN EXISTING ORIGIN IS BOOTED FROM ONLY ON PROOF IT IS THIS GENERATION'S, AND IS
// LEFT IN PLACE WHEN IT IS NOT: this call did not make it.
func TestAnOriginNotProvedThisGenerationsIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"recording another generation": func(f *originFake) {
			f.meta[f.add(testOrigin, testParent)] = "ubuntu-2404-x64@g0"
		},
		"mapped and recording another generation": func(f *originFake) {
			f.meta[f.add(testOrigin, testParent)] = "ubuntu-2404-x64@g0"
			f.mapImage(testOrigin, true)
		},
		"recording nothing, its parent's snapshot renamed by a reap": func(f *originFake) {
			f.add(testOrigin, imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "ae829724"})
		},
		"recording nothing, another image's clone": func(f *originFake) {
			f.add(testOrigin, imageParent{Pool: "billet-images", Image: "debian", Snapshot: "g1"})
		},
		"recording nothing, in another pool": func(f *originFake) {
			f.add(testOrigin, imageParent{Pool: "elsewhere", Image: "ubuntu-2404-x64", Snapshot: "g1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)
			mapped := len(f.rows)

			if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin %s was answered as %s", name, device)
			}

			if len(f.rows) != mapped || f.count("clone") != 0 {
				t.Errorf("a refused origin was cloned or mapped: %v", f.calls)
			}

			if _, ok := f.images[testOrigin]; !ok {
				t.Error("an origin this call did not make was removed")
			}
		})
	}
}

// A MAPPED ORIGIN IS ANSWERED ONLY IF THE KERNEL SAYS THE DEVICE IS THAT IMAGE,
// READ-ONLY: a name alone proves neither.
func TestAnOriginMappingTheKernelDoesNotProveIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		// The kernel keeps a renamed image's old name in its table and sysfs, so the
		// name now resolves to another image while the table still names the device.
		"renamed and replaced under its name": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.recorded(testOrigin)
		},
		"mapped writable": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, false)
		},
		"its device record gone": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			if err := os.RemoveAll(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0")); err != nil {
				f.t.Fatal(err)
			}
		},
		"its device in another pool": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			if err := os.WriteFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0", "pool"), []byte("x\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		"its device a snapshot": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			if err := os.WriteFile(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0", "current_snap"), []byte("g1\n"),
				0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		// A row whose id climbs out of the devices directory, with a complete record
		// where it lands, so that only the id's shape refuses it.
		"a device id that is no number": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.rows[0].ID = "../devices/0"
			f.rows[0].Device = "/dev/rbd../devices/0"
			ro := filepath.Join(f.sysfs, "class", "block", "rbd..", "devices", "0", "ro")
			if err := os.MkdirAll(filepath.Dir(ro), 0o755); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(ro, []byte("1\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)

			if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin %s was answered as %s", name, device)
			}

			if f.count("device map")+f.count("clone") != 0 {
				t.Errorf("an origin %s was cloned or mapped: %v", name, f.calls)
			}
		})
	}
}

// A NEW MAPPING THE KERNEL DOES NOT PROVE IS UNMAPPED, and the clone this call made
// is removed with it.
func TestANewOriginMappingTheKernelDoesNotProveIsUndone(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.writable = true

	if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatalf("a writable mapping was answered as %s", device)
	}

	if len(f.rows) != 0 {
		t.Errorf("the unproved mapping is still there: %v", f.rows)
	}

	if _, ok := f.images[testOrigin]; ok {
		t.Error("the clone this call made was left")
	}
}

// A CLONE WHOSE METADATA A CRASH KEPT FROM BEING WRITTEN IS ADOPTED WHILE ITS PARENT
// STILL NAMES THE GENERATION'S SNAPSHOT, and records it then.
func TestAnOriginMissingItsRecordIsAdoptedOnItsParent(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	id := f.add(testOrigin, testParent)

	if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err != nil {
		t.Fatalf("EnsureOrigin: %v", err)
	}

	if f.meta[id] != testGeneration || f.count("clone") != 0 {
		t.Errorf("the adopted origin records %q, cloned %d times", f.meta[id], f.count("clone"))
	}
}

// A TABLE THAT CANNOT SAY WHETHER THE ORIGIN IS MAPPED, OR SAYS IT TWICE, IS COULD
// NOT TELL, never "not mapped".
func TestAnOriginWhoseMappingCannotBeToldIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"a row naming no image": func(f *originFake) { f.incomplete = true },
		"mapped twice": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.mapImage(testOrigin, true)
		},
		"a row without its device": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.rows[0].Device = ""
		},
		"a snapshot of it mapped": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.rows[0].Snap = "g1"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)

			if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin with %s was answered as %s", name, device)
			}

			if f.count("clone")+f.count("device map") != 0 {
				t.Errorf("an origin whose mapping could not be told was cloned or mapped: %v", f.calls)
			}
		})
	}
}

// A MAP THAT FAILED CAN STILL HAVE MAPPED, and whatever it left is unmapped, and the
// clone this call made removed.
func TestAFailedOriginMapLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.mapErr = errors.New("rbd: map failed: (110) Connection timed out")
	f.mapAnyway = true

	if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatal("a failed map was answered")
	}

	if len(f.rows) != 0 {
		t.Errorf("a failed map left %v mapped", f.rows)
	}

	if _, ok := f.images[testOrigin]; ok {
		t.Error("a failed map left the clone this call made")
	}
}

// A CLONE WHOSE RECORD COULD NOT BE WRITTEN IS REMOVED, never left unrecorded.
func TestAnOriginWhoseRecordCannotBeWrittenIsRemoved(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.metaErr = errors.New("rbd: timed out")

	if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatal("an origin whose record could not be written was answered")
	}

	if _, ok := f.images[testOrigin]; ok || f.count("device map") != 0 {
		t.Errorf("an unrecorded origin was left (%v) or mapped: %v", ok, f.calls)
	}
}

// ONLY AN ORIGIN'S NAME IS TOUCHED, and a generation must be one.
func TestEnsureOriginRefusesWhatIsNotAnOriginOrAGeneration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ generation, name string }{
		{testGeneration, "billet-0123456789abcdef0123456789abcdef"},
		{testGeneration, "cache-v-1-0123456789abcdef01234567"},
		{testGeneration, OriginPrefix},
		{testGeneration, "billet-origin-0123456789abcdef-a/b"},
		{testGeneration, "billet-origin-n1-0123456789abcdef"},
		{testGeneration, testOrigin + "0"},
		{"ubuntu-2404-x64", testOrigin},
		{"-x@g1", testOrigin},
	} {
		f := newOriginFake(t)
		if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), tc.generation, tc.name); err == nil {
			t.Errorf("EnsureOrigin(%q, %q) was accepted", tc.generation, tc.name)
		}

		if len(f.calls) != 0 {
			t.Errorf("EnsureOrigin(%q, %q) ran %v", tc.generation, tc.name, f.calls)
		}
	}
}

// A RELEASE UNMAPS EVERY MAPPING AND TRASHES THE ORIGIN, AND IS IDEMPOTENT.
func TestReleasingAnOriginUnmapsAndTrashesItIdempotently(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	other := "billet-origin-0123456789abcdef-ffffffffffffffffffffffff"
	f.recorded(testOrigin)
	f.recorded(other)
	f.mapImage(testOrigin, true)
	f.mapImage(testOrigin, true)
	f.mapImage(other, true)
	c := originClient(t, f)

	if err := c.ReleaseOrigin(t.Context(), testOrigin); err != nil {
		t.Fatalf("ReleaseOrigin: %v", err)
	}

	if len(f.rows) != 1 || f.rows[0].Name != other {
		t.Errorf("after the release the table holds %v", f.rows)
	}

	if _, ok := f.images[testOrigin]; ok {
		t.Error("the released origin is still listed")
	}

	if err := c.ReleaseOrigin(t.Context(), testOrigin); err != nil {
		t.Errorf("a second release: %v", err)
	}

	if err := c.ReleaseOrigin(t.Context(), "billet-0123"); err == nil {
		t.Error("a root disk's name was released as an origin")
	}
}

// A TABLE THAT CANNOT SAY WHOSE A ROW IS REFUSES THE RELEASE: the kernel refuses to
// unmap an origin a volume reads only if it is asked, and a mapped origin moved to
// the trash leaves the node's listing.
func TestAnOriginWhoseMappingCannotBeToldIsNotReleased(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"a row naming no image":    func(f *originFake) { f.incomplete = true },
		"a row without its device": func(f *originFake) { f.mapImage(testOrigin, true); f.rows[0].Device = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			f.recorded(testOrigin)
			set(f)

			if err := originClient(t, f).ReleaseOrigin(t.Context(), testOrigin); err == nil {
				t.Fatalf("an origin with %s was released", name)
			}

			if _, ok := f.images[testOrigin]; !ok || f.count("trash mv") != 0 {
				t.Errorf("an origin with %s was moved to the trash", name)
			}
		})
	}
}

// THE LISTING NAMES ONLY THIS NODE'S ORIGINS, AND A FAILED LISTING IS AN ERROR.
func TestOriginsListsOnlyOriginsUnderThePrefix(t *testing.T) {
	t.Parallel()

	prefix := OriginPrefixFor("deployment", "n1")
	mine := []string{prefix + "000000000000000000000000", prefix + "111111111111111111111111"}

	f := newOriginFake(t)
	for _, name := range append([]string{
		OriginPrefixFor("deployment", "n2") + "000000000000000000000000",
		OriginPrefixFor("another", "n1") + "000000000000000000000000",
		prefix + "not-an-origin",
		"billet-abc",
		"cache-v-1-x",
	}, mine...) {
		f.add(name, imageParent{})
	}
	c := originClient(t, f)

	got, err := c.Origins(t.Context(), prefix)
	if err != nil || strings.Join(got, ",") != strings.Join(mine, ",") {
		t.Errorf("Origins answered %v, %v; want %v", got, err, mine)
	}

	if _, err := c.Origins(t.Context(), OriginPrefix); err == nil {
		t.Error("a prefix wider than one node's was listed")
	}

	f.listErr = errors.New("rbd: timed out")
	if got, err := c.Origins(t.Context(), prefix); err == nil {
		t.Errorf("a failed listing answered %v", got)
	}
}

// A NEW NAME IS NEVER ONE BEFORE IT, AND IS AN ORIGIN'S.
func TestANewOriginNameIsAnOriginsAndNeverRepeats(t *testing.T) {
	t.Parallel()

	prefix := OriginPrefixFor("deployment", "n1")
	seen := map[string]bool{}

	for range 100 {
		name, err := NewOriginName(prefix)
		if err != nil || checkOriginName(name) != nil || !strings.HasPrefix(name, prefix) || seen[name] {
			t.Fatalf("NewOriginName answered %q, %v", name, err)
		}
		seen[name] = true
	}

	if _, err := NewOriginName("billet-"); err == nil {
		t.Error("a name was drawn under a prefix that is not an origin's")
	}
}

// AN IMAGE REPLACED UNDER THE NAME WHILE ITS GENERATION IS READ IS REFUSED: the
// record read may be either image's, so the id is read on both sides of it.
func TestAnOriginReplacedWhileItsGenerationIsReadIsRefused(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	f.mapImage(testOrigin, true)
	f.duringMeta = func() {
		f.duringMeta = nil
		f.recorded(testOrigin)
	}

	if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil ||
		!strings.Contains(err.Error(), "while its generation was read") {
		t.Fatalf("an origin replaced mid-read answered %q, %v", device, err)
	}
}
