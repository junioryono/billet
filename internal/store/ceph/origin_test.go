package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// imageParent is a clone's parent, as the fake records it.
type imageParent struct {
	Pool, Image, Snapshot string
}

// originFake is the cache pool, this host's kernel table, the kernel's sysfs
// record of each device and who holds each device open, changed by the commands
// that change them.
type originFake struct {
	t     *testing.T
	calls [][]string
	// images is what the cache pool lists, by name.
	images map[string]fakeImage
	// meta is each image's origin generation metadata, by image id.
	meta map[string]string
	// rows is the kernel's mapping table.
	rows []mappedDevice
	// held counts the open descriptors of each device.
	held map[string]int
	// sysfs is the root the client reads the kernel's records under.
	sysfs  string
	nextID int
	nextDv int
	// writable maps the next device read-write whatever was asked.
	writable bool
	// mapErr fails every map, after mapping when mapAnyway is set.
	mapErr    error
	mapAnyway bool
	// afterMap runs once a map has succeeded, before its answer.
	afterMap func()
	// mapAnswer, when set, is what a map prints instead of the device it made.
	mapAnswer string
	// cloneErr fails every clone, after cloning when cloneAnyway is set.
	cloneErr    error
	cloneAnyway bool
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

	return &originFake{t: t, images: map[string]fakeImage{}, meta: map[string]string{}, held: map[string]int{},
		sysfs: t.TempDir(), size: 80 << 30}
}

// add puts an image in the pool and answers its id.
func (f *originFake) add(name string, parent imageParent) string {
	f.nextID++
	id := fmt.Sprintf("img%04d", f.nextID)
	f.images[name] = fakeImage{id: id, parent: parent}

	return id
}

// recorded puts an origin CreateOrigin finished in the pool.
func (f *originFake) recorded(name string) {
	f.meta[f.add(name, testParent)] = testGeneration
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
		f.write(file, value)
	}

	return device
}

func (f *originFake) write(file, value string) {
	f.t.Helper()

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(value+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// fakeHold is one open descriptor of a device.
type fakeHold struct {
	f      *originFake
	device string
}

func (h *fakeHold) Close() error {
	h.f.held[h.device]--

	return nil
}

func (f *originFake) open(path string) (io.Closer, error) {
	for _, r := range f.rows {
		if r.Device == path {
			f.held[path]++

			return &fakeHold{f: f, device: path}, nil
		}
	}

	return nil, fmt.Errorf("open %s: no such device", path)
}

// holds is how many descriptors are open on any device.
func (f *originFake) holds() int {
	n := 0
	for _, count := range f.held {
		n += count
	}

	return n
}

func (f *originFake) run(ctx context.Context, _ string, args []string) ([]byte, error) {
	// A CANCELLED CONTEXT KILLS THE COMMAND, as exec.CommandContext does.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("rbd did not answer: %w", err)
	}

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
		if f.afterMap != nil {
			f.afterMap()
		}
		if f.mapAnswer != "" {
			device = f.mapAnswer
		}

		return []byte(device + "\n"), nil

	case strings.HasPrefix(verb, "device unmap "):
		target := words[2]
		for i, r := range f.rows {
			if r.Device == target || (!strings.HasPrefix(target, "/dev/") && r.Pool+"/"+r.Name == target) {
				if f.held[r.Device] > 0 {
					return nil, errors.New("rbd: sysfs write failed\nrbd: unmap failed: (16) Device or resource busy")
				}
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
		if f.cloneErr == nil || f.cloneAnyway {
			f.add(nameOf(words[2]), imageParent{Pool: pool, Image: image, Snapshot: snap})
		}

		return nil, f.cloneErr

	case strings.HasPrefix(verb, "info "):
		image, ok := f.images[nameOf(words[1])]
		if !ok {
			return nil, errors.New("rbd: error opening image: (2) No such file or directory")
		}

		return json.Marshal(map[string]any{"id": image.id, "size": f.size})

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
		withSysfs(f.sysfs), withDeviceOpener(f.open))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

const (
	testGeneration = "ubuntu-2404-x64@g1"
	testOrigin     = "billet-origin-0123456789abcdef-0123456789abcdef01234567"
)

var (
	testPrefix = OriginPrefixFor("deployment", "n1")
	testParent = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
)

// A NEW ORIGIN IS A CLONE OF THE GENERATION, IN THE CACHE POOL, UNDER THE NODE'S
// PREFIX, RECORDING WHICH GENERATION; it is not mapped until asked.
func TestANewOriginIsACloneRecordingItsGeneration(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)

	name, err := originClient(t, f).CreateOrigin(t.Context(), testPrefix, testGeneration)
	if err != nil {
		t.Fatalf("CreateOrigin: %v", err)
	}

	if !strings.HasPrefix(name, testPrefix) || checkOriginName(name) != nil {
		t.Errorf("CreateOrigin answered %q, not an origin's name under %s", name, testPrefix)
	}

	image, ok := f.images[name]
	if !ok || image.parent != testParent {
		t.Errorf("the origin is %+v (listed %v), not a clone of billet-images/%s", image, ok, testGeneration)
	}

	if f.meta[image.id] != testGeneration {
		t.Errorf("the origin records %q as its generation", f.meta[image.id])
	}

	if f.count("device map") != 0 {
		t.Errorf("creating an origin mapped it: %v", f.calls)
	}
}

// A NAME IS MADE ONCE: every origin gets a name no origin had.
func TestCreateOriginNeverMakesANameTwice(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	c := originClient(t, f)
	seen := map[string]bool{}

	for range 100 {
		name, err := c.CreateOrigin(t.Context(), testPrefix, testGeneration)
		if err != nil || seen[name] {
			t.Fatalf("CreateOrigin answered %q, %v", name, err)
		}
		seen[name] = true
	}
}

// A CLONE CREATEORIGIN MAY HAVE MADE IS REMOVED WHEN IT FAILS: a record it could not
// write, or a clone command cut short.
func TestACreatedOriginThatFailsIsRemoved(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"its record not written": func(f *originFake) { f.metaErr = errors.New("rbd: timed out") },
		"its clone cut short": func(f *originFake) {
			f.cloneErr = errors.New("rbd did not answer: context deadline exceeded")
			f.cloneAnyway = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)

			if got, err := originClient(t, f).CreateOrigin(t.Context(), testPrefix, testGeneration); err == nil {
				t.Fatalf("an origin with %s was answered as %s", name, got)
			}

			if len(f.images) != 0 {
				t.Errorf("an origin with %s was left: %v", name, f.images)
			}
		})
	}
}

// A GENERATION THAT IS NOT THERE IS ErrNoSuchImage, which a launch reads as gone.
func TestAnOriginOfAMissingGenerationIsNoSuchImage(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.cloneErr = errors.New("rbd: clone error: (2) No such file or directory")

	if _, err := originClient(t, f).CreateOrigin(t.Context(), testPrefix, testGeneration); !errors.Is(err, ErrNoSuchImage) {
		t.Errorf("CreateOrigin of a missing generation answered %v", err)
	}
}

// A MAPPED ORIGIN IS READ-ONLY, HELD OPEN UNTIL CLOSED, AND ITS SIZE THE IMAGE'S.
func TestMapOriginMapsReadOnlyAndHoldsTheDevice(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)

	origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil {
		t.Fatalf("MapOrigin: %v", err)
	}

	if origin.Path != "/dev/rbd0" || origin.Size != 80<<30 {
		t.Errorf("MapOrigin answered %s and %d bytes", origin.Path, origin.Size)
	}

	if strings.Count(fmt.Sprint(f.calls), "--read-only") != 1 {
		t.Errorf("the origin was not mapped read-only once: %v", f.calls)
	}

	if f.held["/dev/rbd0"] != 1 {
		t.Errorf("the answered device is held %d times", f.held["/dev/rbd0"])
	}

	if err := origin.Close(); err != nil || f.holds() != 0 {
		t.Errorf("Close: %v, %d holds left", err, f.holds())
	}

	if err := origin.Close(); err != nil || f.holds() != 0 {
		t.Errorf("a second Close: %v, %d holds", err, f.holds())
	}
}

// AN ORIGIN THIS HOST ALREADY MAPS IS ANSWERED, NEVER MAPPED AGAIN: a second map
// gives the image a second device.
func TestAMappedOriginIsAnsweredAndNotMappedAgain(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	mapped := f.mapImage(testOrigin, true)

	origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil || origin.Path != mapped {
		t.Fatalf("MapOrigin answered %+v, %v; want the mapped %s", origin, err, mapped)
	}
	defer origin.Close()

	if f.count("device map") != 0 {
		t.Errorf("a mapped origin was mapped again: %v", f.calls)
	}
}

// MAPORIGIN NEVER CLONES: a name is made once, by CreateOrigin.
func TestMapOriginNeverMakesAnOrigin(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)

	if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatalf("an origin the pool does not hold was answered as %+v", origin)
	}

	if f.count("clone")+f.count("device map") != 0 || len(f.images) != 0 {
		t.Errorf("MapOrigin made an origin: %v", f.calls)
	}
}

// AN ORIGIN IS BOOTED FROM ONLY ON ITS RECORD OF THIS GENERATION, AND IS LEFT IN
// PLACE WHEN IT HAS NONE: the node's reclaim knows whether a volume reads it.
func TestAnOriginNotRecordingThisGenerationIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"recording another generation": func(f *originFake) {
			f.meta[f.add(testOrigin, testParent)] = "ubuntu-2404-x64@g0"
		},
		"mapped and recording another generation": func(f *originFake) {
			f.meta[f.add(testOrigin, testParent)] = "ubuntu-2404-x64@g0"
			f.mapImage(testOrigin, true)
		},
		// Its parent still names the generation, which is not a record: only
		// CreateOrigin writes one, and a crash between its clone and its record
		// leaves an origin nothing may boot from.
		"recording nothing, its parent the generation": func(f *originFake) {
			f.add(testOrigin, testParent)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)
			mapped := len(f.rows)

			if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin %s was answered as %+v", name, origin)
			}

			if len(f.rows) != mapped || f.count("image-meta set") != 0 {
				t.Errorf("a refused origin was mapped or recorded: %v", f.calls)
			}

			if _, ok := f.images[testOrigin]; !ok {
				t.Error("a refused origin was removed")
			}
		})
	}
}

// A MAPPED ORIGIN IS ANSWERED ONLY IF THE KERNEL SAYS THE DEVICE IS THAT IMAGE,
// READ-ONLY: a name alone proves neither. Nothing is left held.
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
			f.write(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0", "pool"), "x")
		},
		"its device in a namespace": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.write(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0", "pool_ns"), "ns")
		},
		"its device a snapshot": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.write(filepath.Join(f.sysfs, "bus", "rbd", "devices", "0", "current_snap"), "g1")
		},
		// A row whose id climbs out of the devices directory, with a complete record
		// where it lands, so that only the id's shape refuses it.
		"a device id that is no number": func(f *originFake) {
			f.recorded(testOrigin)
			f.mapImage(testOrigin, true)
			f.rows[0].ID = "../devices/0"
			f.rows[0].Device = "/dev/rbd../devices/0"
			f.write(filepath.Join(f.sysfs, "class", "block", "rbd..", "devices", "0", "ro"), "1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			set(f)

			if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin %s was answered as %+v", name, origin)
			}

			if f.count("device map") != 0 || f.holds() != 0 {
				t.Errorf("an origin %s was mapped (%d) or left held (%d)", name, f.count("device map"), f.holds())
			}
		})
	}
}

// A NEW MAPPING THE KERNEL DOES NOT PROVE IS UNMAPPED, its hold closed first (the
// kernel refuses to unmap a held device), and the origin itself kept.
func TestANewOriginMappingTheKernelDoesNotProveIsUndone(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	f.writable = true

	if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatalf("a writable mapping was answered as %+v", origin)
	}

	if len(f.rows) != 0 || f.holds() != 0 {
		t.Errorf("the unproved mapping is still there (%v) or held (%d)", f.rows, f.holds())
	}

	if _, ok := f.images[testOrigin]; !ok {
		t.Error("an origin was removed because its mapping was refused")
	}
}

// A MAPPING MADE AS THE CALLER GIVES UP IS UNDONE ALL THE SAME, on a context of its
// own.
func TestAnOriginMappingMadeAsTheCallerGivesUpIsUndone(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)

	ctx, cancel := context.WithCancel(t.Context())
	f.afterMap = cancel

	if origin, err := originClient(t, f).MapOrigin(ctx, testGeneration, testOrigin); err == nil {
		t.Fatalf("a map whose caller gave up was answered as %+v", origin)
	}

	if len(f.rows) != 0 || f.holds() != 0 {
		t.Errorf("a cancelled map left %v mapped, %d held", f.rows, f.holds())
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

	if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil ||
		!strings.Contains(err.Error(), "while its generation was read") {
		t.Fatalf("an origin replaced mid-read answered %+v, %v", origin, err)
	}
}

// A TABLE THAT CANNOT SAY WHETHER THE ORIGIN IS MAPPED, OR SAYS IT TWICE, IS COULD
// NOT TELL, never "not mapped".
func TestAnOriginWhoseMappingCannotBeToldIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"a row naming no image": func(f *originFake) { f.incomplete = true },
		"mapped twice": func(f *originFake) {
			f.mapImage(testOrigin, true)
			f.mapImage(testOrigin, true)
		},
		"a row without its device": func(f *originFake) {
			f.mapImage(testOrigin, true)
			f.rows[0].Device = ""
		},
		"a snapshot of it mapped": func(f *originFake) {
			f.mapImage(testOrigin, true)
			f.rows[0].Snap = "g1"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake(t)
			f.recorded(testOrigin)
			set(f)

			if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin with %s was answered as %+v", name, origin)
			}

			if f.count("device map") != 0 {
				t.Errorf("an origin whose mapping could not be told was mapped: %v", f.calls)
			}
		})
	}
}

// A MAP THAT FAILED CAN STILL HAVE MAPPED, and whatever it left is unmapped.
func TestAFailedOriginMapLeavesNothingMapped(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	f.mapErr = errors.New("rbd: map failed: (110) Connection timed out")
	f.mapAnyway = true

	if _, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatal("a failed map was answered")
	}

	if len(f.rows) != 0 {
		t.Errorf("a failed map left %v mapped", f.rows)
	}
}

// ONLY AN ORIGIN'S NAME IS TOUCHED, and a generation must be one.
func TestOriginCallsRefuseWhatIsNotAnOriginOrAGeneration(t *testing.T) {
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
		c := originClient(t, f)

		if _, err := c.MapOrigin(t.Context(), tc.generation, tc.name); err == nil {
			t.Errorf("MapOrigin(%q, %q) was accepted", tc.generation, tc.name)
		}

		if tc.generation == testGeneration {
			if err := c.ReleaseOrigin(t.Context(), tc.name); err == nil {
				t.Errorf("ReleaseOrigin(%q) was accepted", tc.name)
			}
		}

		if len(f.calls) != 0 {
			t.Errorf("(%q, %q) ran %v", tc.generation, tc.name, f.calls)
		}
	}

	for _, tc := range []struct{ prefix, generation string }{
		{"billet-", testGeneration},
		{OriginPrefix, testGeneration},
		{testPrefix, "ubuntu-2404-x64"},
	} {
		f := newOriginFake(t)
		if name, err := originClient(t, f).CreateOrigin(t.Context(), tc.prefix, tc.generation); err == nil {
			t.Errorf("CreateOrigin(%q, %q) made %s", tc.prefix, tc.generation, name)
		}

		if len(f.calls) != 0 {
			t.Errorf("CreateOrigin(%q, %q) ran %v", tc.prefix, tc.generation, f.calls)
		}
	}
}

// A RELEASE UNMAPS EVERY MAPPING BY THE IMAGE, NEVER A DEVICE NUMBER, TRASHES THE
// ORIGIN, AND IS IDEMPOTENT.
func TestReleasingAnOriginUnmapsByImageAndTrashesItIdempotently(t *testing.T) {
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

	for _, call := range f.calls {
		if words := positional(call); len(words) >= 3 && words[1] == "unmap" && words[2] != "billet-cache/"+testOrigin {
			t.Errorf("a release unmapped %s, not the image", words[2])
		}
	}

	if _, ok := f.images[testOrigin]; ok {
		t.Error("the released origin is still listed")
	}

	if err := c.ReleaseOrigin(t.Context(), testOrigin); err != nil {
		t.Errorf("a second release: %v", err)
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

	mine := []string{testPrefix + "000000000000000000000000", testPrefix + "111111111111111111111111"}

	f := newOriginFake(t)
	for _, name := range append([]string{
		OriginPrefixFor("deployment", "n2") + "000000000000000000000000",
		OriginPrefixFor("another", "n1") + "000000000000000000000000",
		testPrefix + "not-an-origin",
		"billet-abc",
		"cache-v-1-x",
	}, mine...) {
		f.add(name, imageParent{})
	}
	c := originClient(t, f)

	got, err := c.Origins(t.Context(), testPrefix)
	if err != nil || strings.Join(got, ",") != strings.Join(mine, ",") {
		t.Errorf("Origins answered %v, %v; want %v", got, err, mine)
	}

	if _, err := c.Origins(t.Context(), OriginPrefix); err == nil {
		t.Error("a prefix wider than one node's was listed")
	}

	f.listErr = errors.New("rbd: timed out")
	if got, err := c.Origins(t.Context(), testPrefix); err == nil {
		t.Errorf("a failed listing answered %v", got)
	}
}

// A MAP WHOSE ANSWER THE KERNEL'S TABLE DOES NOT SHOW IS UNDONE: which device the
// volumes would read cannot be told.
func TestAnOriginMapTheTableDoesNotShowIsUndone(t *testing.T) {
	t.Parallel()

	f := newOriginFake(t)
	f.recorded(testOrigin)
	f.mapAnswer = "/dev/rbd5"

	if origin, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatalf("a map the table does not show was answered as %+v", origin)
	}

	if len(f.rows) != 0 || f.holds() != 0 {
		t.Errorf("the map is still there (%v) or held (%d)", f.rows, f.holds())
	}
}
