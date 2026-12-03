package thinroot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
)

const (
	testPrefix = "billet-origin-0123456789abcdef-"
	generation = "ubuntu-2404-x64@g1"
	nameA      = "billet-0123456789abcdef0123456789abcdef"
	nameB      = "billet-fedcba9876543210fedcba9876543210"
)

// fakeStore is the site's Ceph store as a Disk sees it.
type fakeStore struct {
	mu sync.Mutex
	// origins is each origin in the pool and its generation.
	origins map[string]string
	created int
	mapped  []string
	// released and discarded are the origins released and the names discarded.
	released  []string
	discarded []string
	// generationsRemoved are the capture generations removed, as "name@generation".
	generationsRemoved []string
	// createName, when set, is the name the next CreateOrigin answers.
	createName string
	createErr  error
	mapErr     error
	releaseErr error
	listErr    error
	// storeIDErr fails StoreID, and storeIDs counts it.
	storeIDErr error
	storeIDs   int
	size       int64
}

func newFakeStore() *fakeStore {
	return &fakeStore{origins: map[string]string{}, size: 10 << 30}
}

func (s *fakeStore) ResolveGeneration(_ context.Context, image, _ string) (string, error) {
	return image, nil
}

func (s *fakeStore) KernelFor(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

func (s *fakeStore) GenerationGone(err error) bool { return errors.Is(err, ceph.ErrNoSuchImage) }

func (s *fakeStore) CreateOrigin(_ context.Context, prefix, generation string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.createErr != nil {
		return "", s.createErr
	}

	s.created++
	name := fmt.Sprintf("%s%024d", prefix, s.created)
	if s.createName != "" {
		name, s.createName = s.createName, ""
	}
	s.origins[name] = generation

	return name, nil
}

func (s *fakeStore) MapOrigin(_ context.Context, generation, name string) (*ceph.OriginDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mapErr != nil {
		return nil, s.mapErr
	}

	if s.origins[name] != generation {
		return nil, fmt.Errorf("origin %s is not %s's", name, generation)
	}

	s.mapped = append(s.mapped, name)

	return &ceph.OriginDevice{Path: "/dev/rbd" + strconv.Itoa(len(s.mapped)), Size: s.size}, nil
}

func (s *fakeStore) ReleaseOrigin(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.releaseErr != nil {
		return s.releaseErr
	}

	delete(s.origins, name)
	s.released = append(s.released, name)

	return nil
}

func (s *fakeStore) Origins(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listErr != nil {
		return nil, s.listErr
	}

	var names []string
	for name := range s.origins {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	return names, nil
}

func (s *fakeStore) DiscardRoot(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.discarded = append(s.discarded, name)

	return nil
}

func (s *fakeStore) PurgeTrash(context.Context) (int, error) { return 0, nil }

func (s *fakeStore) StoreID(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.storeIDs++

	if s.storeIDErr != nil {
		return "", s.storeIDErr
	}

	return "ceph:fake/billet-cache", nil
}

func (s *fakeStore) RemoveRootGeneration(_ context.Context, name, generation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.generationsRemoved = append(s.generationsRemoved, name+"@"+generation)

	return nil
}

// fakeHost is the device-mapper commands a pool's volumes need.
type fakeHost struct {
	mu sync.Mutex
	// ids is the pool's thin ids, devices its volumes' tables.
	ids     map[uint32]bool
	devices map[string]string
	calls   []string
	// createErr fails every `dmsetup create`, deleteErr every id deletion.
	createErr error
	deleteErr error
	// status, when set, is what `dmsetup status` of the pool answers; statuses, when
	// set, is what each read answers in turn, the last repeated.
	status   string
	statuses []string
}

func newFakeHost() *fakeHost {
	return &fakeHost{ids: map[uint32]bool{}, devices: map[string]string{}}
}

func (h *fakeHost) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.calls = append(h.calls, bin+" "+strings.Join(args, " "))

	switch {
	case bin == "dmsetup" && args[0] == "message" && strings.HasPrefix(args[3], "create_thin "):
		id, err := strconv.ParseUint(strings.TrimPrefix(args[3], "create_thin "), 10, 32)
		if err != nil {
			return nil, err
		}
		h.ids[uint32(id)] = true

		return nil, nil
	case bin == "dmsetup" && args[0] == "message" && strings.HasPrefix(args[3], "delete "):
		if h.deleteErr != nil {
			return nil, h.deleteErr
		}
		id, err := strconv.ParseUint(strings.TrimPrefix(args[3], "delete "), 10, 32)
		if err != nil {
			return nil, err
		}
		if !h.ids[uint32(id)] {
			return nil, errors.New("device-mapper: message ioctl failed: No data available")
		}
		delete(h.ids, uint32(id))

		return nil, nil
	case bin == "dmsetup" && args[0] == "create":
		if h.createErr != nil {
			return nil, h.createErr
		}
		h.devices[args[1]] = args[3]

		return nil, nil
	case bin == "dmsetup" && args[0] == "table":
		table, ok := h.devices[args[1]]
		if !ok {
			return nil, errors.New("device-mapper: table ioctl on " + args[1] + " failed: No such device or address")
		}

		// AS THE KERNEL PRINTS IT: devices by number, the pool at 252:0.
		fields := strings.Fields(table)
		for i, f := range fields {
			switch {
			case strings.HasPrefix(f, "/dev/mapper/"):
				fields[i] = "252:0"
			case strings.HasPrefix(f, "/dev/"):
				fields[i] = "7:7"
			}
		}

		return []byte(strings.Join(fields, " ") + "\n"), nil
	case bin == "dmsetup" && args[0] == "info":
		return []byte("252:0\n"), nil
	case bin == "dmsetup" && args[0] == "status":
		if len(h.statuses) > 0 {
			status := h.statuses[0]
			if len(h.statuses) > 1 {
				h.statuses = h.statuses[1:]
			}

			return []byte(status + "\n"), nil
		}

		if h.status != "" {
			return []byte(h.status + "\n"), nil
		}

		return []byte("0 2097152 thin-pool 1 10/4096 0/16384000 - rw discard_passdown error_if_no_space - 1024\n"), nil
	case bin == "dmsetup" && args[0] == "remove":
		name := args[len(args)-1]
		if _, ok := h.devices[name]; !ok {
			return nil, errors.New("device-mapper: remove ioctl on " + name + " failed: No such device or address")
		}
		delete(h.devices, name)

		return nil, nil
	}

	return nil, fmt.Errorf("the fake host does not answer %s %v", bin, args)
}

type harness struct {
	t     *testing.T
	store *fakeStore
	host  *fakeHost
	dir   string
	disk  *Disk
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	h := &harness{t: t, store: newFakeStore(), host: newFakeHost(), dir: t.TempDir()}
	h.disk = h.newDisk()

	return h
}

// newDisk is another Disk over the same pool and directory, as a second process.
func (h *harness) newDisk() *Disk {
	h.t.Helper()

	pool, err := thinpool.New("billet-roots", "/dev/disk/by-partlabel/billet-thin-meta",
		"/dev/disk/by-partlabel/billet-thin-data", h.host.run)
	if err != nil {
		h.t.Fatal(err)
	}

	disk, err := New(slog.New(slog.DiscardHandler), h.store, pool, h.dir, testPrefix, 85)
	if err != nil {
		h.t.Fatal(err)
	}

	return disk
}

func (h *harness) registry() *thinpool.Registry {
	h.t.Helper()

	reg, err := thinpool.OpenRegistry(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}

	return reg
}

// A ROOT DISK IS A THIN VOLUME OVER THE GENERATION'S ORIGIN, MADE AND RECORDED ONCE,
// RECORDED BEFORE IT IS MADE, AND NAMED AS ITS DEVICE.
func TestARootDiskIsAThinVolumeOverItsGenerationsOrigin(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	device, err := h.disk.CloneRoot(t.Context(), generation, nameA, 20*config.GiB)
	if err != nil {
		t.Fatalf("CloneRoot: %v", err)
	}

	if device != "/dev/mapper/"+nameA {
		t.Errorf("CloneRoot answered %s", device)
	}

	reg := h.registry()
	origins := reg.Origins()
	if len(origins) != 1 || origins[0].Generation != generation || !strings.HasPrefix(origins[0].Name, testPrefix) {
		t.Fatalf("the registry records origins %+v", origins)
	}

	volume, ok := reg.Lookup(nameA)
	if !ok || volume.Origin != origins[0].Name {
		t.Fatalf("the registry records %+v (%v) for the root disk", volume, ok)
	}

	want := fmt.Sprintf("0 %d thin /dev/mapper/billet-roots %d /dev/rbd1", int64(20*config.GiB)/512, volume.ID)
	if got := h.host.devices[nameA]; got != want {
		t.Errorf("the volume's table is %q, want %q", got, want)
	}

	if !h.host.ids[volume.ID] {
		t.Errorf("thin id %d is not in the pool", volume.ID)
	}
}

// A SECOND ROOT DISK OF THE SAME GENERATION READS THE SAME ORIGIN; ONE OF ANOTHER
// GENERATION GETS ITS OWN.
func TestRootDisksShareTheirGenerationsOrigin(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRoot(t.Context(), generation, name, 0); err != nil {
			t.Fatal(err)
		}
	}

	if h.store.created != 1 {
		t.Errorf("two root disks of one generation made %d origins", h.store.created)
	}

	if _, err := h.disk.CloneRoot(t.Context(), "ubuntu-2404-x64@g2", "billet-22222222222222222222222222222222", 0); err != nil {
		t.Fatal(err)
	}

	if got := h.registry().Origins(); len(got) != 2 {
		t.Errorf("two generations have origins %+v", got)
	}
}

// A VOLUME IS THE TIER'S CAPACITY OR THE ORIGIN'S SIZE, WHICHEVER IS LARGER, IN
// WHOLE SECTORS.
func TestAVolumeIsTheLargerOfItsCapacityAndItsOrigin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		capacity config.ByteSize
		origin   int64
		sectors  int64
	}{
		{0, 10 << 30, (10 << 30) / 512},
		{20 * config.GiB, 10 << 30, (20 << 30) / 512},
		{5 * config.GiB, 10 << 30, (10 << 30) / 512},
		{0, 10<<30 + 1, (10<<30)/512 + 1},
	} {
		h := newHarness(t)
		h.store.size = tc.origin

		if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, tc.capacity); err != nil {
			t.Fatal(err)
		}

		if got := h.host.devices[nameA]; !strings.HasPrefix(got, fmt.Sprintf("0 %d thin ", tc.sectors)) {
			t.Errorf("capacity %s over an origin of %d bytes made %q, want %d sectors", tc.capacity, tc.origin, got,
				tc.sectors)
		}
	}
}

// A DISCARD REMOVES THE VOLUME AND ITS RECORD, AND RELEASES ITS ORIGIN ONLY ONCE NO
// VOLUME READS IT.
func TestADiscardReleasesTheOriginWithItsLastVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRoot(t.Context(), generation, name, 0); err != nil {
			t.Fatal(err)
		}
	}

	origin := h.registry().Origins()[0].Name

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if _, ok := h.host.devices[nameA]; ok || len(h.store.released) != 0 {
		t.Fatalf("after the first discard the device stays (%v) or origins were released (%v)", ok, h.store.released)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(h.store.released, []string{origin}) {
		t.Errorf("after the last discard the released origins are %v, want %s", h.store.released, origin)
	}

	reg := h.registry()
	if len(reg.Volumes()) != 0 || len(reg.Origins()) != 0 || len(h.host.ids) != 0 {
		t.Errorf("after both discards the registry holds %+v and %+v, the pool %v", reg.Volumes(), reg.Origins(),
			h.host.ids)
	}

	if len(h.store.discarded) != 0 {
		t.Errorf("a thin volume's discard asked the store to discard %v", h.store.discarded)
	}
}

// A NAME THE REGISTRY DOES NOT HOLD IS AN RBD CLONE FROM BEFORE THE POOL, OR
// NOTHING, AND THE STORE DISCARDS IT; A SECOND DISCARD OF A VOLUME IS DONE.
func TestADiscardOfANameTheRegistryDoesNotHoldGoesToTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(h.store.discarded, []string{nameA}) {
		t.Errorf("the store discarded %v", h.store.discarded)
	}

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameB, 0); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
			t.Errorf("discarding %s: %v", nameB, err)
		}
	}
}

// A CAPTURE'S GENERATION ON A CLONE MADE BEFORE THE NODE MOVED TO A ROOT POOL GOES TO THE
// STORE (#1267), as the clone's discard does, by the name and generation it was given.
func TestACapturesGenerationIsRemovedByTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.disk.RemoveRootGeneration(t.Context(), nameA, "g20261202092212"); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(h.store.generationsRemoved, []string{nameA + "@g20261202092212"}) {
		t.Errorf("the store removed %v", h.store.generationsRemoved)
	}
}

// AN ORIGIN THAT CANNOT BE RELEASED DOES NOT FAIL THE DISCARD: THE VOLUME IS GONE,
// AND THE ORIGIN STAYS RECORDED FOR THE RECLAIM.
func TestAnOriginThatCannotBeReleasedIsLeftForTheReclaim(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatal(err)
	}

	h.store.releaseErr = errors.New("rbd: unmap failed: (16) Device or resource busy")

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatalf("a discard whose origin stayed failed: %v", err)
	}

	if reg := h.registry(); len(reg.Volumes()) != 0 || len(reg.Origins()) != 1 {
		t.Errorf("the registry holds %+v and %+v", reg.Volumes(), reg.Origins())
	}

	h.store.releaseErr = nil

	reclaimed, err := h.disk.Reclaim(t.Context())
	if err != nil || len(reclaimed.Unread) != 1 || len(h.registry().Origins()) != 0 {
		t.Errorf("the reclaim answered %+v, %v; the registry holds %+v", reclaimed, err, h.registry().Origins())
	}
}

// A RECORD OF THE NAME IS A LAUNCH A CRASH CUT SHORT: ITS VOLUME IS REMOVED AND MADE
// AGAIN, UNDER A NEW THIN ID.
func TestARootDiskACrashLeftIsMadeAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatal(err)
	}

	first, _ := h.registry().Lookup(nameA)

	if _, err := h.newDisk().CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatalf("making a root disk a crash left again: %v", err)
	}

	second, _ := h.registry().Lookup(nameA)
	if second.ID == first.ID || h.host.ids[first.ID] || !h.host.ids[second.ID] {
		t.Errorf("the second volume is id %d over the first's %d; the pool holds %v", second.ID, first.ID, h.host.ids)
	}
}

// A VOLUME THAT CANNOT BE MADE LEAVES NO RECORD AND NO THIN ID; ONE WHOSE ID CANNOT
// BE DELETED EITHER KEEPS ITS RECORD, FOR THE JAIL'S TEARDOWN.
func TestAVolumeThatCannotBeMadeLeavesNothingToNobody(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.createErr = errors.New("device-mapper: reload ioctl failed: Invalid argument")

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err == nil {
		t.Fatal("a volume that could not be made was answered")
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("a failed volume left its record (%v) or ids %v", ok, h.host.ids)
	}

	h.host.deleteErr = errors.New("device-mapper: message ioctl failed: Input/output error")

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameB, 0); err == nil {
		t.Fatal("a volume that could not be made was answered")
	}

	if _, ok := h.registry().Lookup(nameB); !ok {
		t.Error("a volume whose thin id may still be in the pool lost its record")
	}
}

// AN ORIGIN THE REGISTRY CANNOT RECORD IS RELEASED, NOT LEFT TO NOBODY.
func TestAnOriginThatCannotBeRecordedIsReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRoot(t.Context(), "ubuntu-2404-x64@g0", nameA, 0); err != nil {
		t.Fatal(err)
	}

	clash := h.registry().Origins()[0].Name
	h.store.createName = clash

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameB, 0); err == nil {
		t.Fatal("a root disk over an origin the registry refused was answered")
	}

	if !slices.Contains(h.store.released, clash) {
		t.Errorf("the unrecorded origin was not released: %v", h.store.released)
	}
}

// A GENERATION THAT IS GONE IS SAID SO, so the provider re-resolves an alias.
func TestAGoneGenerationIsSaidSo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.store.createErr = fmt.Errorf("%w: billet-images/%s", ceph.ErrNoSuchImage, generation)

	_, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0)
	if err == nil || !h.disk.GenerationGone(err) {
		t.Errorf("CloneRoot of a gone generation answered %v, which GenerationGone does not recognise", err)
	}
}

// THE RECLAIM RELEASES EVERY ORIGIN OF THIS NODE NO VOLUME READS, RECORDED OR NOT,
// AND KEEPS THE ONES VOLUMES READ.
func TestTheReclaimReleasesTheOriginsNoVolumeReads(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatal(err)
	}

	read := h.registry().Origins()[0].Name

	reg := h.registry()
	if err := reg.RecordOrigin(testPrefix+"unread000000000000000000", "ubuntu-2404-x64@g0"); err != nil {
		t.Fatal(err)
	}
	h.store.origins[testPrefix+"unread000000000000000000"] = "ubuntu-2404-x64@g0"
	h.store.origins[testPrefix+"unrecorded00000000000000"] = "ubuntu-2404-x64@g2"
	h.store.origins["billet-origin-ffffffffffffffff-another-nodes-origin00"] = generation

	reclaimed, err := h.disk.Reclaim(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(reclaimed.Unread, []string{testPrefix + "unread000000000000000000"}) ||
		!slices.Equal(reclaimed.Unrecorded, []string{testPrefix + "unrecorded00000000000000"}) {
		t.Errorf("the reclaim answered %+v", reclaimed)
	}

	if slices.Contains(h.store.released, read) || slices.Contains(h.store.released, "billet-origin-ffffffffffffffff-another-nodes-origin00") {
		t.Errorf("the reclaim released %v, including an origin a volume reads or another node's", h.store.released)
	}
}

// A LISTING THAT FAILS RELEASES NOTHING JUDGED BY IT, AND SAYS SO.
func TestAReclaimWhoseListingFailsSaysSo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.store.origins[testPrefix+"unrecorded00000000000000"] = generation
	h.store.listErr = errors.New("rbd: timed out")

	if _, err := h.disk.Reclaim(t.Context()); err == nil {
		t.Error("a reclaim whose listing failed answered nothing wrong")
	}

	if len(h.store.released) != 0 {
		t.Errorf("a reclaim with no listing released %v", h.store.released)
	}
}

// ONE PROCESS AT A TIME: A SECOND PROCESS WAITS FOR THE FIRST'S LOCK, AND GIVES UP
// WHEN ITS CALLER DOES.
func TestASecondProcessWaitsForTheLock(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	unlock, err := h.disk.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if _, err := h.newDisk().CloneRoot(ctx, generation, nameA, 0); err == nil {
		t.Fatal("a second process made a root disk while the first held the lock")
	}

	if len(h.store.mapped) != 0 || len(h.host.calls) != 0 {
		t.Errorf("a second process acted without the lock: %v %v", h.store.mapped, h.host.calls)
	}

	unlock()

	if _, err := h.newDisk().CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Errorf("once the lock was let go: %v", err)
	}
}

// A NEGATIVE CAPACITY, AND A DISK WITHOUT ITS PARTS, ARE REFUSED.
func TestWhatADiskCannotBeIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, -1); err == nil {
		t.Error("a negative capacity was accepted")
	}

	log := slog.New(slog.DiscardHandler)
	pool, err := thinpool.New("billet-roots", "/dev/a", "/dev/b", h.host.run)
	if err != nil {
		t.Fatal(err)
	}

	for name, build := range map[string]func() (*Disk, error){
		"no store":             func() (*Disk, error) { return New(log, nil, pool, h.dir, testPrefix, 85) },
		"no pool":              func() (*Disk, error) { return New(log, h.store, nil, h.dir, testPrefix, 85) },
		"a relative directory": func() (*Disk, error) { return New(log, h.store, pool, "state", testPrefix, 85) },
		"no prefix":            func() (*Disk, error) { return New(log, h.store, pool, h.dir, "", 85) },
		"no fill limit":        func() (*Disk, error) { return New(log, h.store, pool, h.dir, testPrefix, 0) },
		"a full fill limit":    func() (*Disk, error) { return New(log, h.store, pool, h.dir, testPrefix, 100) },
		"no logger":            func() (*Disk, error) { return New(nil, h.store, pool, h.dir, testPrefix, 85) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("a disk with %s was made", name)
		}
	}
}

// A FAILED CREATE NEVER REMOVES A DEVICE OF THE NAME IT DID NOT MAKE: a create can
// fail because another mapping holds the name.
func TestAFailedRootDiskLeavesAnotherDeviceOfItsNameAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.devices[nameA] = "0 2048 linear /dev/sdz 0"
	h.host.createErr = errors.New("device-mapper: create ioctl on " + nameA + " failed: Device or resource busy")

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err == nil {
		t.Fatal("a root disk whose name another device holds was answered")
	}

	if got := h.host.devices[nameA]; got != "0 2048 linear /dev/sdz 0" {
		t.Errorf("the other device of the name is now %q", got)
	}
}

// AN ABSENCE IS MADE DURABLE BEFORE IT IS ACTED ON: a discard of a name the registry
// does not hold flushes its directory first, and one that cannot is refused.
func TestADiscardOfAnAbsentNameNeedsADurableAbsence(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if err := os.Chmod(h.dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(h.dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err == nil {
		t.Error("a discard whose absence could not be made durable was answered")
	}

	if len(h.store.discarded) != 0 {
		t.Errorf("a discard acted on an absence it could not make durable: %v", h.store.discarded)
	}
}

// A LAUNCH IS REFUSED WHILE THE POOL IS PAST ITS FILL LIMIT, OUT OF SPACE, READ-ONLY
// OR ASKING FOR A CHECK, before anything is made or mapped; it is ErrPoolFull.
func TestALaunchIsRefusedOnAPoolTooFullForIt(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"data past the limit":     "0 2097152 thin-pool 1 10/4096 14000000/16384000 - rw discard_passdown error_if_no_space - 1024",
		"metadata past the limit": "0 2097152 thin-pool 1 3600/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024",
		"out of data space":       "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024",
		"read-only":               "0 2097152 thin-pool 1 10/4096 10000/16384000 - ro discard_passdown error_if_no_space - 1024",
		"asking for a check":      "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space needs_check 1024",
		"failed":                  "0 1 thin-pool Fail",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.host.status = status

			if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); !errors.Is(err, ErrPoolFull) {
				t.Fatalf("a launch on a pool with %s answered %v", name, err)
			}

			if h.store.created != 0 || len(h.store.mapped) != 0 || len(h.host.ids) != 0 {
				t.Errorf("a refused launch made or mapped something: %d %v %v", h.store.created, h.store.mapped, h.host.ids)
			}
		})
	}

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 13000000/16384000 - rw discard_passdown error_if_no_space - 1024"
	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Errorf("a launch on a pool under its limit was refused: %v", err)
	}
}

// A POOL THAT FILLS WHILE A ROOT DISK IS MADE GIVES NO ROOT DISK, whether it filled
// while the origin was made or while the volume was, and leaves no volume behind.
func TestAPoolThatFillsDuringALaunchGivesNoRootDisk(t *testing.T) {
	t.Parallel()

	const (
		healthy = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
		full    = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	)

	for name, statuses := range map[string][]string{
		"while the origin was made": {healthy, full},
		// The checks before the volume, the volume's own health check, then the
		// check after it, where the pool is full.
		"while the volume was made": {healthy, healthy, healthy, full},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.host.statuses = statuses

			if device, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); !errors.Is(err, ErrPoolFull) {
				t.Fatalf("a launch on a pool that filled %s answered %q, %v", name, device, err)
			}

			if _, ok := h.host.devices[nameA]; ok || len(h.host.ids) != 0 {
				t.Errorf("the refused launch left its volume: %v %v", h.host.devices, h.host.ids)
			}

			if _, ok := h.registry().Lookup(nameA); ok {
				t.Error("the refused launch left its record")
			}
		})
	}
}

// A FAILED POOL'S REFUSAL SAYS SO, and never reports a fill it does not know.
func TestAFailedPoolsRefusalSaysItFailed(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 1 thin-pool Fail"

	_, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0)
	if !errors.Is(err, ErrPoolFull) || !strings.Contains(err.Error(), "failed") || strings.Contains(err.Error(), "100%") {
		t.Errorf("a launch on a failed pool answered %v", err)
	}
}

// A FULL POOL MARKS EVERY VOLUME ON IT, DURABLY: the marks outlast the pool's room
// coming back and a restart, a volume made once the pool has room again is not marked,
// and a discarded volume's mark goes with it. A status that cannot be read is an error.
func TestAFullPoolMarksEveryVolumeOnIt(t *testing.T) {
	t.Parallel()

	const (
		roomy = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
		full  = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	)

	h := newHarness(t)
	h.host.status = roomy

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRoot(t.Context(), generation, name, 0); err != nil {
			t.Fatal(err)
		}
	}

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Fatalf("a pool with room marked %v, %v", lost, err)
	}

	h.host.status = full
	if lost, err := h.disk.LostWrites(t.Context()); err != nil || strings.Join(lost, ",") != nameA+","+nameB {
		t.Fatalf("a full pool marked %v, %v; want both volumes", lost, err)
	}

	// THE ROOM COMES BACK, and a new process reads the same marks.
	h.host.status = roomy
	if lost, err := h.newDisk().LostWrites(t.Context()); err != nil || len(lost) != 2 {
		t.Errorf("after the room came back and a restart the marks are %v, %v", lost, err)
	}

	third := "billet-33333333333333333333333333333333"
	if _, err := h.disk.CloneRoot(t.Context(), generation, third, 0); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || strings.Join(lost, ",") != nameB {
		t.Errorf("after a discard and a launch on a pool with room the marks are %v, %v; want only %s", lost, err, nameB)
	}

	for _, status := range []string{
		"0 2097152 thin-pool 1 10/4096 10/16384000 - ro discard_passdown error_if_no_space - 1024",
		"0 1 thin-pool Fail",
	} {
		h := newHarness(t)
		h.host.status = roomy
		if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
			t.Fatal(err)
		}

		h.host.status = status
		if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
			t.Errorf("a pool reading %q marked %v, %v", status, lost, err)
		}
	}

	h = newHarness(t)
	h.host.status = "not a status"
	if lost, err := h.disk.LostWrites(t.Context()); err == nil {
		t.Errorf("an unreadable status answered %v", lost)
	}
}

// A ROOT DISK LARGER THAN THE POOL'S FREE DATA IS REFUSED: written in full, it would
// fill the pool alone, and a re-run would fill it again.
func TestARootDiskThatCouldFillThePoolAloneIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	// An empty 10 GiB pool (163,840 blocks of 64 KiB), under its fill limit, and a
	// 20 GiB root disk.
	h.host.status = "0 2097152 thin-pool 1 10/4096 0/163840 - rw discard_passdown error_if_no_space - 1024"

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 20*config.GiB); !errors.Is(err, ErrPoolFull) ||
		!strings.Contains(err.Error(), "alone") {
		t.Fatalf("a root disk larger than the pool's free data answered %v", err)
	}

	if len(h.host.ids) != 0 {
		t.Errorf("the refused root disk left ids %v", h.host.ids)
	}
}

// A STATUS THAT CANNOT BE READ HIDES NO MARK: the guests already marked are still
// answered, since a mark is an obligation whatever the pool says now.
func TestAnUnreadableStatusHidesNoMark(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatal(err)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
		t.Fatalf("a full pool marked %v, %v", lost, err)
	}

	h.host.status = "not a status"
	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 || lost[0] != nameA {
		t.Errorf("with the status unreadable the marks answered %v, %v; want %s", lost, err, nameA)
	}
}

// A THIN VOLUME IS WHERE IT WAS MADE, AND ANY OTHER ROOT DISK ONLY IN THE STORE IT WAS MADE IN
// (#1285): a thin launch records this node's pool, which holds whether or not its volume is
// still there and asks no store; a volume the pool holds is its own whatever was recorded;
// anything else holds only in the store recorded, and could-not-tell does not.
func TestARootDiskHoldsWhereItWasMade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.store.storeIDErr = errors.New("ceph: timed out")

	if id, err := h.disk.RootStoreID(t.Context()); err != nil || id != RootStore {
		t.Fatalf("RootStoreID = %q, %v, want this node's pool", id, err)
	}

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); err != nil {
		t.Fatal(err)
	}

	// NEITHER ASKS THE STORE, which does not answer.
	for _, name := range []string{nameA, nameB} {
		if err := h.disk.RootStoreHolds(t.Context(), name, RootStore); err != nil {
			t.Errorf("a thin launch's %s did not hold: %v", name, err)
		}
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameA, "ceph:other/pool"); err != nil {
		t.Errorf("a volume the pool holds did not hold: %v", err)
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameB, "ceph:fake/billet-cache"); err == nil {
		t.Error("a root disk the pool does not hold held when its store could not be told")
	}

	h.store.mu.Lock()
	asked := h.store.storeIDs
	h.store.storeIDErr = nil
	h.store.mu.Unlock()

	if asked != 1 {
		t.Fatalf("the store was asked %d times, want only for the disk the pool does not hold", asked)
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameB, "ceph:fake/billet-cache"); err != nil {
		t.Errorf("a root disk in the store it was made in did not hold: %v", err)
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameB, "ceph:other/pool"); err == nil {
		t.Error("a root disk made in another store held")
	}
}
