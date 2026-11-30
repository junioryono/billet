package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// originFake is the cache pool and this host's kernel table as rbd describes them,
// changed by the commands that change them.
type originFake struct {
	calls [][]string
	// images is what the cache pool lists, with each one's parent.
	images map[string]imageParent
	// meta is each image's origin generation metadata.
	meta map[string]string
	// rows is the kernel's mapping table.
	rows []mappedDevice
	// next is the device the next map answers.
	next int
	// mapErr fails every map, after mapping when mapAnyway is set.
	mapErr    error
	mapAnyway bool
	// listErr fails `rbd ls`.
	listErr error
	// incomplete adds a row that does not say whose it is.
	incomplete bool
	size       int64
}

func newOriginFake() *originFake {
	return &originFake{images: map[string]imageParent{}, meta: map[string]string{}, size: 80 << 30}
}

func (f *originFake) run(_ context.Context, _ string, args []string) ([]byte, error) {
	f.calls = append(f.calls, args)
	words := positional(args)

	switch {
	case len(words) >= 2 && words[0] == "device" && words[1] == "list":
		rows := make([]any, 0, len(f.rows)+1)
		for _, r := range f.rows {
			rows = append(rows, r)
		}
		if f.incomplete {
			rows = append(rows, map[string]string{"device": "/dev/rbd9"})
		}

		return json.Marshal(rows)

	case len(words) >= 3 && words[0] == "device" && words[1] == "map":
		pool, name, _ := strings.Cut(words[2], "/")
		device := fmt.Sprintf("/dev/rbd%d", f.next)
		if f.mapErr == nil || f.mapAnyway {
			f.rows = append(f.rows, mappedDevice{Pool: pool, Name: name, Device: device, Snap: "-"})
			f.next++
		}
		if f.mapErr != nil {
			return nil, f.mapErr
		}

		return []byte(device + "\n"), nil

	case len(words) >= 3 && words[0] == "device" && words[1] == "unmap":
		for i, r := range f.rows {
			if r.Device == words[2] {
				f.rows = append(f.rows[:i], f.rows[i+1:]...)

				return nil, nil
			}
		}

		return nil, errors.New("rbd: unmap failed: (22) Invalid argument")

	case len(words) >= 1 && words[0] == "ls":
		if f.listErr != nil {
			return nil, f.listErr
		}

		names := []string{}
		for name := range f.images {
			names = append(names, name)
		}

		return json.Marshal(names)

	case len(words) >= 3 && words[0] == "clone":
		_, name, _ := strings.Cut(words[2], "/")
		pool, gen, _ := strings.Cut(words[1], "/")
		image, snap, _ := strings.Cut(gen, "@")
		f.images[name] = imageParent{Pool: pool, Image: image, Snapshot: snap}

		return nil, nil

	case len(words) >= 2 && words[0] == "info":
		_, name, _ := strings.Cut(words[1], "/")
		parent, ok := f.images[name]
		if !ok {
			return nil, errors.New("rbd: error opening image: (2) No such file or directory")
		}

		return json.Marshal(map[string]any{"size": f.size, "parent": parent})

	case len(words) >= 4 && words[0] == "image-meta" && words[1] == "get":
		_, name, _ := strings.Cut(words[2], "/")
		value, ok := f.meta[name]
		if !ok {
			return nil, errors.New("rbd: failed to get metadata: (2) No such file or directory")
		}

		return []byte(value + "\n"), nil

	case len(words) >= 5 && words[0] == "image-meta" && words[1] == "set":
		_, name, _ := strings.Cut(words[2], "/")
		f.meta[name] = words[4]

		return nil, nil

	case len(words) >= 3 && words[0] == "trash" && words[1] == "mv":
		_, name, _ := strings.Cut(words[2], "/")
		if _, ok := f.images[name]; !ok {
			return nil, errors.New("rbd: (2) No such file or directory")
		}
		delete(f.images, name)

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
		if strings.Join(positional(call), " ") == verb || strings.HasPrefix(strings.Join(positional(call), " "), verb+" ") {
			n++
		}
	}

	return n
}

func originClient(t *testing.T, f *originFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

const (
	testGeneration = "ubuntu-2404-x64@g1"
	testOrigin     = "billet-origin-n1-0123456789abcdef"
)

// A NEW ORIGIN IS A CLONE OF THE GENERATION, IN THE CACHE POOL, RECORDING WHICH, AND
// MAPPED READ-ONLY.
func TestANewOriginIsAReadOnlyCloneThatRecordsItsGeneration(t *testing.T) {
	t.Parallel()

	f := newOriginFake()

	device, size, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil {
		t.Fatalf("EnsureOrigin: %v", err)
	}

	if device != "/dev/rbd0" || size != 80<<30 {
		t.Errorf("EnsureOrigin answered %s and %d bytes", device, size)
	}

	if parent, ok := f.images[testOrigin]; !ok || parent.Pool != "billet-images" || parent.Image != "ubuntu-2404-x64" ||
		parent.Snapshot != "g1" {
		t.Errorf("the origin is %+v (listed %v), not a clone of billet-images/%s", parent, ok, testGeneration)
	}

	if f.meta[testOrigin] != testGeneration {
		t.Errorf("the origin records %q as its generation", f.meta[testOrigin])
	}

	readOnly := false
	for _, call := range f.calls {
		if strings.Contains(strings.Join(call, " "), "device map") {
			readOnly = strings.Contains(strings.Join(call, " "), "--read-only")
		}
	}
	if !readOnly {
		t.Errorf("the origin was not mapped read-only: %v", f.calls)
	}
}

// AN ORIGIN THIS HOST ALREADY MAPS IS ANSWERED, NEVER MAPPED AGAIN: a second map
// gives the image a second device.
func TestAMappedOriginIsAnsweredAndNotMappedAgain(t *testing.T) {
	t.Parallel()

	f := newOriginFake()
	f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
	f.meta[testOrigin] = testGeneration
	f.rows = []mappedDevice{{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd7", Snap: "-"}}

	device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil || device != "/dev/rbd7" {
		t.Fatalf("EnsureOrigin answered %q, %v; want the mapped /dev/rbd7", device, err)
	}

	if n := f.count("device map") + f.count("clone"); n != 0 {
		t.Errorf("a mapped origin was cloned or mapped again: %v", f.calls)
	}
}

// AN UNMAPPED ORIGIN THE POOL HOLDS IS MAPPED, NOT CLONED AGAIN.
func TestAnOriginThePoolHoldsIsMappedNotClonedAgain(t *testing.T) {
	t.Parallel()

	f := newOriginFake()
	f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "renamed-by-a-reap"}
	f.meta[testOrigin] = testGeneration

	device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin)
	if err != nil || device != "/dev/rbd0" {
		t.Fatalf("EnsureOrigin answered %q, %v", device, err)
	}

	if f.count("clone") != 0 {
		t.Errorf("an origin the pool holds was cloned again: %v", f.calls)
	}
}

// AN EXISTING ORIGIN IS BOOTED FROM ONLY ON PROOF IT IS THIS GENERATION'S.
func TestAnOriginNotProvedThisGenerationsIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"recording another generation": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
			f.meta[testOrigin] = "ubuntu-2404-x64@g0"
		},
		"mapped and recording another generation": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
			f.meta[testOrigin] = "ubuntu-2404-x64@g0"
			f.rows = []mappedDevice{{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd7", Snap: "-"}}
		},
		"recording nothing, its parent's snapshot renamed by a reap": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "ae829724"}
		},
		"recording nothing, another image's clone": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "debian", Snapshot: "g1"}
		},
		"recording nothing, in another pool": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "elsewhere", Image: "ubuntu-2404-x64", Snapshot: "g1"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake()
			set(f)
			mapped := len(f.rows)

			if device, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
				t.Fatalf("an origin %s was answered as %s", name, device)
			}

			if len(f.rows) != mapped || f.count("clone") != 0 {
				t.Errorf("a refused origin was cloned or mapped: %v", f.calls)
			}
		})
	}
}

// A CLONE WHOSE METADATA A CRASH KEPT FROM BEING WRITTEN IS ADOPTED WHILE ITS PARENT
// STILL NAMES THE GENERATION'S SNAPSHOT, and records it then.
func TestAnOriginMissingItsRecordIsAdoptedOnItsParent(t *testing.T) {
	t.Parallel()

	f := newOriginFake()
	f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}

	if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err != nil {
		t.Fatalf("EnsureOrigin: %v", err)
	}

	if f.meta[testOrigin] != testGeneration || f.count("clone") != 0 {
		t.Errorf("the adopted origin records %q, cloned %d times", f.meta[testOrigin], f.count("clone"))
	}
}

// A TABLE THAT CANNOT SAY WHETHER THE ORIGIN IS MAPPED, OR SAYS IT TWICE, IS COULD
// NOT TELL, never "not mapped".
func TestAnOriginWhoseMappingCannotBeToldIsRefused(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*originFake){
		"a row naming no image": func(f *originFake) { f.incomplete = true },
		"mapped twice": func(f *originFake) {
			f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
			f.meta[testOrigin] = testGeneration
			f.rows = []mappedDevice{
				{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd1", Snap: "-"},
				{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd2", Snap: "-"},
			}
		},
		"a row without its device": func(f *originFake) {
			f.rows = []mappedDevice{{Pool: "billet-cache", Name: testOrigin, Snap: "-"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newOriginFake()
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

// A MAP THAT FAILED CAN STILL HAVE MAPPED, and whatever it left is unmapped.
func TestAFailedOriginMapLeavesNothingMapped(t *testing.T) {
	t.Parallel()

	f := newOriginFake()
	f.mapErr = errors.New("rbd: map failed: (110) Connection timed out")
	f.mapAnyway = true

	if _, _, err := originClient(t, f).EnsureOrigin(t.Context(), testGeneration, testOrigin); err == nil {
		t.Fatal("a failed map was answered")
	}

	if len(f.rows) != 0 {
		t.Errorf("a failed map left %v mapped", f.rows)
	}
}

// ONLY AN ORIGIN'S NAME IS TOUCHED, and a generation must be one.
func TestEnsureOriginRefusesWhatIsNotAnOriginOrAGeneration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ generation, name string }{
		{testGeneration, "billet-0123456789abcdef0123456789abcdef"},
		{testGeneration, "cache-v-1-0123456789abcdef01234567"},
		{testGeneration, OriginPrefix},
		{testGeneration, "billet-origin-a/b"},
		{"ubuntu-2404-x64", testOrigin},
		{"-x@g1", testOrigin},
	} {
		f := newOriginFake()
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

	f := newOriginFake()
	f.images[testOrigin] = imageParent{Pool: "billet-images", Image: "ubuntu-2404-x64", Snapshot: "g1"}
	f.rows = []mappedDevice{
		{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd1", Snap: "-"},
		{Pool: "billet-cache", Name: testOrigin, Device: "/dev/rbd2", Snap: "-"},
		{Pool: "billet-cache", Name: "billet-origin-other", Device: "/dev/rbd3", Snap: "-"},
	}
	c := originClient(t, f)

	if err := c.ReleaseOrigin(t.Context(), testOrigin); err != nil {
		t.Fatalf("ReleaseOrigin: %v", err)
	}

	if len(f.rows) != 1 || f.rows[0].Name != "billet-origin-other" {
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

// THE LISTING NAMES ONLY ORIGINS UNDER THE PREFIX, AND A FAILED LISTING IS AN ERROR.
func TestOriginsListsOnlyOriginsUnderThePrefix(t *testing.T) {
	t.Parallel()

	f := newOriginFake()
	for _, name := range []string{"billet-origin-n1-a", "billet-origin-n1-b", "billet-origin-n2-a", "billet-abc",
		"cache-v-1-x"} {
		f.images[name] = imageParent{}
	}
	c := originClient(t, f)

	got, err := c.Origins(t.Context(), "billet-origin-n1-")
	if err != nil || strings.Join(got, ",") != "billet-origin-n1-a,billet-origin-n1-b" {
		t.Errorf("Origins answered %v, %v", got, err)
	}

	if _, err := c.Origins(t.Context(), "billet-"); err == nil {
		t.Error("a prefix wider than the origins' was listed")
	}

	f.listErr = errors.New("rbd: timed out")
	if got, err := c.Origins(t.Context(), "billet-origin-n1-"); err == nil {
		t.Errorf("a failed listing answered %v", got)
	}
}
