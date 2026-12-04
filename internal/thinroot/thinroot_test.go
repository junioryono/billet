package thinroot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	nameC      = "billet-5555aaaa5555aaaa5555aaaa5555aaaa"
	nameD      = "billet-7777bbbb7777bbbb7777bbbb7777bbbb"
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
	// onPurge runs as the store's trash is purged.
	onPurge func()
	// cloned is the root disks made as RBD clones, by name; cloneErr fails them.
	// recorded is the store each launch recorded before its clone, and unrecorded the
	// clones asked before any was.
	cloned     []string
	cloneErr   error
	recorded   map[string]string
	unrecorded []string
}

func (s *fakeStore) CloneRoot(_ context.Context, image, name string, _ config.ByteSize) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.recorded[name] == "" {
		s.unrecorded = append(s.unrecorded, name)
	}

	if s.cloneErr != nil {
		return "", s.cloneErr
	}

	s.cloned = append(s.cloned, name+"@"+image)

	return "/dev/rbd-clone-" + name, nil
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

func (s *fakeStore) PurgeTrash(context.Context) (int, error) {
	if s.onPurge != nil {
		s.onPurge()
	}

	return 0, nil
}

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
	// createErr fails every `dmsetup create`, deleteErr every id deletion, trimErr
	// every blkdiscard.
	createErr error
	deleteErr error
	trimErr   error
	// open is each device's open count, "0" when unset; trims is the blkdiscard of
	// each device, its offset and length; onTrim runs after each, under the host's
	// lock.
	open   map[string]string
	trims  []string
	onTrim func(name string)
	// onRemove runs as a device is removed, onDelete as an id is deleted.
	onRemove func(name string)
	onDelete func(id uint32)
	// onStatus runs as the pool's status is read, under the host's lock.
	onStatus func()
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

		if h.onDelete != nil {
			h.onDelete(uint32(id))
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
	case bin == "dmsetup" && args[0] == "info" && args[len(args)-2] == "open":
		if count, ok := h.open[args[len(args)-1]]; ok {
			return []byte(count + "\n"), nil
		}

		return []byte("0\n"), nil
	case bin == "dmsetup" && args[0] == "info":
		return []byte("252:0\n"), nil
	case bin == "stat":
		if _, ok := h.devices[strings.TrimPrefix(args[len(args)-1], "/dev/mapper/")]; !ok {
			return nil, errors.New("stat: cannot statx '" + args[len(args)-1] + "': No such file or directory")
		}

		return []byte("fc:0\n"), nil
	case bin == "dmsetup" && args[0] == "status":
		if h.onStatus != nil {
			h.onStatus()
		}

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
		if h.onRemove != nil {
			h.onRemove(name)
		}

		if count, ok := h.open[name]; ok && count != "0" {
			return nil, errors.New("device-mapper: remove ioctl on " + name + " failed: Device or resource busy")
		}

		if _, ok := h.devices[name]; !ok {
			return nil, errors.New("device-mapper: remove ioctl on " + name + " failed: No such device or address")
		}
		delete(h.devices, name)

		return nil, nil
	}

	return nil, fmt.Errorf("the fake host does not answer %s %v", bin, args)
}

// discard is the host's BLKDISCARD as the pool's Discarder: the device must exist and
// be the number its name has (252:0, which the fake's dmsetup info answers), and each
// discard is recorded as blkdiscard's arguments would have named it.
func (h *fakeHost) discard(_ context.Context, path, want string, offset, length int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.trimErr != nil {
		return h.trimErr
	}

	name := strings.TrimPrefix(path, "/dev/mapper/")
	if _, ok := h.devices[name]; !ok {
		return errors.New("thinpool: open " + path + ": no such file or directory")
	}

	if want != "252:0" {
		return errors.New("thinpool: " + path + " opened device 252:0, not " + want)
	}

	h.calls = append(h.calls, "blkdiscard "+path)
	h.trims = append(h.trims, fmt.Sprintf("%s --offset %d --length %d", name, offset, length))

	if h.onTrim != nil {
		h.onTrim(name)
	}

	return nil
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

	disk, err := New(slog.New(slog.DiscardHandler), h.store, pool.WithDiscarder(h.host.discard), h.dir, testPrefix, 85)
	if err != nil {
		h.t.Fatal(err)
	}

	// THE TESTS DRIVE THE PURGE THEMSELVES, so a discard starts none; and the host's IO
	// pressure paces none of them.
	disk.autoPurge = false
	disk.ioPressure = nil

	return disk
}

// degraded is a Disk over the harness's store and directory whose pool could not be
// proved, reopen its way back.
func (h *harness) degraded(t *testing.T, reopen func(context.Context) (*thinpool.Pool, error)) *Disk {
	t.Helper()

	named, err := thinpool.New("billet-roots", "/dev/disk/by-partlabel/billet-thin-meta",
		"/dev/disk/by-partlabel/billet-thin-data", h.host.run)
	if err != nil {
		t.Fatal(err)
	}

	disk, err := NewDegraded(slog.New(slog.DiscardHandler), h.store, named, h.dir, testPrefix, 85, reopen)
	if err != nil {
		t.Fatal(err)
	}

	disk.autoPurge = false
	disk.ioPressure = nil

	return disk
}

// recorder is a launch's record of where its root disk is made, as a jail's is: kept
// in the fake store, which refuses a clone asked before it.
func (h *harness) recorder(name string) func(string) error {
	return func(store string) error {
		h.store.mu.Lock()
		defer h.store.mu.Unlock()

		if h.store.recorded == nil {
			h.store.recorded = map[string]string{}
		}

		h.store.recorded[name] = store

		return nil
	}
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

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 20*config.GiB, h.recorder(nameA))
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
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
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

		if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, tc.capacity, h.recorder(nameA)); err != nil {
			t.Fatal(err)
		}

		if got := h.host.devices[nameA]; !strings.HasPrefix(got, fmt.Sprintf("0 %d thin ", tc.sectors)) {
			t.Errorf("capacity %s over an origin of %d bytes made %q, want %d sectors", tc.capacity, tc.origin, got,
				tc.sectors)
		}
	}
}

// A DISCARD MOVES THE VOLUME OUT OF USE AND TOUCHES NO STORAGE (#223); THE PURGE
// DISCARDS ITS BLOCKS, REMOVES IT AND ITS RECORD, AND RELEASES ITS ORIGIN ONLY ONCE NO
// VOLUME READS IT.
func TestADiscardReleasesTheOriginWithItsLastVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	origin := h.registry().Origins()[0].Name
	calls := len(h.host.calls)

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || !v.Discarded || len(h.host.calls) != calls {
		t.Fatalf("the discard left %+v (%v) and ran %v", v, ok, h.host.calls[calls:])
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, ok := h.host.devices[nameA]; ok || len(h.store.released) != 0 {
		t.Fatalf("after the first purge the device stays (%v) or origins were released (%v)", ok, h.store.released)
	}

	// ITS BLOCKS DISCARDED BEFORE IT WAS REMOVED, so the pool told its drive.
	trim, remove := slices.Index(h.host.calls, "blkdiscard /dev/mapper/"+nameA),
		slices.Index(h.host.calls, "dmsetup remove --retry "+nameA)
	if trim < 0 || remove < 0 || trim > remove {
		t.Errorf("the purge ran %v, want the volume's blocks discarded before it was removed", h.host.calls[calls:])
	}

	if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.store.releaseErr = errors.New("rbd: unmap failed: (16) Device or resource busy")

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatalf("a discard whose origin stayed failed: %v", err)
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("a purge whose origin stayed failed: %v", err)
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil {
		t.Fatal("a volume that could not be made was answered")
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("a failed volume left its record (%v) or ids %v", ok, h.host.ids)
	}

	h.host.deleteErr = errors.New("device-mapper: message ioctl failed: Input/output error")

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err == nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err == nil {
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

	_, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err == nil || !h.disk.GenerationGone(err) {
		t.Errorf("CloneRoot of a gone generation answered %v, which GenerationGone does not recognise", err)
	}
}

// THE RECLAIM RELEASES EVERY ORIGIN OF THIS NODE NO VOLUME READS, RECORDED OR NOT,
// AND KEEPS THE ONES VOLUMES READ.
func TestTheReclaimReleasesTheOriginsNoVolumeReads(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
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
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, -1, h.recorder(nameA)); err == nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil {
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

// A LAUNCH THE POOL CANNOT TAKE IS MADE IN THE STORE (#707): past its fill limit, out
// of space, read-only, asking for a check, failed, or its fill unreadable, before
// anything is made or mapped on the pool, and recorded with its reason.
func TestALaunchThePoolCannotTakeIsMadeInTheStore(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ status, reason string }{
		"data past the limit": {"0 2097152 thin-pool 1 10/4096 14000000/16384000 - rw discard_passdown error_if_no_space - 1024",
			FallbackFull},
		"metadata past the limit": {"0 2097152 thin-pool 1 3600/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024",
			FallbackFull},
		"out of data space": {"0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024",
			FallbackFull},
		"read-only": {"0 2097152 thin-pool 1 10/4096 10000/16384000 - ro discard_passdown error_if_no_space - 1024",
			FallbackFull},
		"asking for a check": {"0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space needs_check 1024",
			FallbackFull},
		"failed":              {"0 1 thin-pool Fail", FallbackFull},
		"a status unreadable": {"not a status", FallbackUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.host.status = tc.status

			device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
			if err != nil || device != "/dev/rbd-clone-"+nameA || !slices.Equal(h.store.cloned, []string{nameA + "@" + generation}) {
				t.Fatalf("a launch on a pool with %s answered %q, %v; the store made %v", name, device, err, h.store.cloned)
			}

			if h.store.created != 0 || len(h.store.mapped) != 0 || len(h.host.ids) != 0 {
				t.Errorf("a launch made in the store made or mapped something on the pool: %d %v %v", h.store.created,
					h.store.mapped, h.host.ids)
			}

			f, ok, err := ReadFallback(h.dir)
			if err != nil || !ok || f.Reason != tc.reason || f.Count != 1 {
				t.Errorf("the record reads %+v, %v, %v; want one launch for %s", f, ok, err, tc.reason)
			}

			if h.store.recorded[nameA] != "ceph:fake/billet-cache" || len(h.store.unrecorded) != 0 {
				t.Errorf("the launch recorded %v, and the store was asked %v before any record", h.store.recorded,
					h.store.unrecorded)
			}
		})
	}

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 13000000/16384000 - rw discard_passdown error_if_no_space - 1024"
	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil || device != "/dev/mapper/"+nameA {
		t.Errorf("a launch on a pool under its limit answered %q, %v", device, err)
	}

	if _, ok, err := ReadFallback(h.dir); ok || err != nil || len(h.store.cloned) != 0 {
		t.Errorf("a launch the pool took recorded a fallback (%v, %v) or a clone (%v)", ok, err, h.store.cloned)
	}
}

// A POOL THAT FILLS WHILE A ROOT DISK IS MADE GIVES NO VOLUME, whether it filled while
// the origin was made or while the volume was: the launch is made in the store, and
// leaves nothing on the pool.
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

			if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil ||
				device != "/dev/rbd-clone-"+nameA {
				t.Fatalf("a launch on a pool that filled %s answered %q, %v", name, device, err)
			}

			if _, ok := h.host.devices[nameA]; ok || len(h.host.ids) != 0 {
				t.Errorf("the launch left its volume: %v %v", h.host.devices, h.host.ids)
			}

			if _, ok := h.registry().Lookup(nameA); ok {
				t.Error("the launch left its record")
			}

			// THE ORIGIN ITS ATTEMPT MADE, which no volume reads, is released.
			if origins := h.registry().Origins(); len(origins) != 0 || len(h.store.released) != 1 {
				t.Errorf("the launch left origins %v and released %v", origins, h.store.released)
			}
		})
	}
}

// A LAUNCH THAT FAILS ON THE POOL FOR ANY OTHER REASON FAILS: the store is the pool's
// stand-in for room, not for a volume or an origin that could not be made.
func TestALaunchThatFailsOnThePoolIsNotMadeInTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.createErr = errors.New("device-mapper: reload ioctl failed: Invalid argument")

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil || len(h.store.cloned) != 0 {
		t.Errorf("a volume that could not be made answered %v, and the store made %v", err, h.store.cloned)
	}

	if _, ok, err := ReadFallback(h.dir); ok || err != nil {
		t.Errorf("a failed launch recorded a fallback: %v, %v", ok, err)
	}
}

// THE RECORD COUNTS THE LAUNCHES MADE IN THE STORE SINCE THE POOL LAST TOOK ONE, keeps
// when the first was, and ends with the next launch the pool takes.
func TestTheFallbackRecordEndsWithTheNextLaunchOnThePool(t *testing.T) {
	t.Parallel()

	const (
		roomy = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
		full  = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	)

	h := newHarness(t)
	h.host.status = full

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	f, ok, err := ReadFallback(h.dir)
	if err != nil || !ok || f.Count != 2 || f.Reason != FallbackFull || f.Last.Before(f.Since) {
		t.Fatalf("after two launches in the store the record reads %+v, %v, %v", f, ok, err)
	}

	h.host.status = roomy

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, "billet-33333333333333333333333333333333", 0, h.recorder("billet-33333333333333333333333333333333")); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := ReadFallback(h.dir); ok || err != nil {
		t.Errorf("a launch on the pool left the record: %v, %v", ok, err)
	}

	// A RECORD THAT CANNOT BE READ IS COULD NOT TELL, never none.
	if err := os.WriteFile(h.dir+"/"+fallbackFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := ReadFallback(h.dir); ok || err == nil {
		t.Errorf("a record that is not one read %v, %v", ok, err)
	}
}

// A ROOT DISK THAT COULD FILL THE POOL ALONE IS MADE IN THE STORE: written in full, it
// would fill the pool, and a re-run would fill it again.
func TestARootDiskThatCouldFillThePoolAloneIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	// An empty 10 GiB pool (163,840 blocks of 64 KiB), under its fill limit, and a
	// 20 GiB root disk.
	h.host.status = "0 2097152 thin-pool 1 10/4096 0/163840 - rw discard_passdown error_if_no_space - 1024"

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 20*config.GiB, h.recorder(nameA)); err != nil ||
		device != "/dev/rbd-clone-"+nameA {
		t.Fatalf("a root disk larger than the pool's free data answered %q, %v", device, err)
	}

	if len(h.host.ids) != 0 {
		t.Errorf("the root disk made in the store left ids %v", h.host.ids)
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
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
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
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, third, 0, h.recorder(third)); err != nil {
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
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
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

// A STATUS THAT CANNOT BE READ HIDES NO MARK: the guests already marked are still
// answered, since a mark is an obligation whatever the pool says now.
func TestAnUnreadableStatusHidesNoMark(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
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

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.store.mu.Lock()
	h.store.storeIDErr = errors.New("ceph: timed out")
	before := h.store.storeIDs
	h.store.mu.Unlock()

	if id, err := h.disk.RootStoreID(t.Context()); err != nil || id != RootStore {
		t.Fatalf("RootStoreID = %q, %v, want this node's pool", id, err)
	}

	// NEITHER ASKS THE STORE, which does not answer.
	for _, name := range []string{nameA, nameB} {
		if err := h.disk.RootStoreHolds(t.Context(), name, RootStore); err != nil {
			t.Errorf("a thin launch's %s did not hold: %v", name, err)
		}
	}

	// A DISK RECORDED AS MADE IN A STORE IS JUDGED BY THAT STORE, even where the pool
	// also holds a volume of its name (a launch whose first try made a clone there).
	for _, name := range []string{nameA, nameB} {
		if err := h.disk.RootStoreHolds(t.Context(), name, "ceph:fake/billet-cache"); err == nil {
			t.Errorf("%s recorded in a store held when the store could not be told", name)
		}
	}

	h.store.mu.Lock()
	asked := h.store.storeIDs
	h.store.storeIDErr = nil
	h.store.mu.Unlock()

	if asked-before != 2 {
		t.Fatalf("the store was asked %d times, want once for each disk recorded in it", asked-before)
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameA, "ceph:other/pool"); err == nil {
		t.Error("a volume the pool holds, recorded as made in another store, held")
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameB, "ceph:fake/billet-cache"); err != nil {
		t.Errorf("a root disk in the store it was made in did not hold: %v", err)
	}

	if err := h.disk.RootStoreHolds(t.Context(), nameB, "ceph:other/pool"); err == nil {
		t.Error("a root disk made in another store held")
	}
}

// A DISK WHOSE POOL COULD NOT BE PROVED MAKES EVERY LAUNCH IN THE STORE, MARKS NOTHING
// IT CANNOT TELL, KEEPS ITS VOLUMES FOR THE POOL, AND ASKS FOR THE POOL AGAIN ONLY
// WHEN DUE; once the pool is back, launches and the purge go to it.
func TestADegradedDiskKeepsItsCapacityAndWaitsForItsPool(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A VOLUME FROM BEFORE, marked, beside one made after the mark and not marked.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.status = ""
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	// THE POOL'S DEVICE IS GONE, as after a reboot without its drive; the volumes'
	// devices with it.
	h.host.mu.Lock()
	h.host.devices = map[string]string{}
	h.host.mu.Unlock()

	pool, err := thinpool.New("billet-roots", "/dev/disk/by-partlabel/billet-thin-meta",
		"/dev/disk/by-partlabel/billet-thin-data", h.host.run)
	if err != nil {
		t.Fatal(err)
	}

	asked := 0
	reopen := func(context.Context) (*thinpool.Pool, error) {
		asked++
		if asked == 1 {
			return nil, errors.New("thinpool: the drive is gone")
		}

		return pool.WithDiscarder(h.host.discard), nil
	}

	disk := h.degraded(t, reopen)

	third := "billet-33333333333333333333333333333333"
	if device, err := disk.CloneRootRecording(t.Context(), generation, third, 0, h.recorder(third)); err != nil || device != "/dev/rbd-clone-"+third {
		t.Fatalf("a launch on a disk without its pool answered %q, %v", device, err)
	}

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Reason != FallbackUnavailable {
		t.Errorf("the record reads %+v, %v, %v", f, ok, err)
	}

	// THE MARK MADE BEFORE IS ANSWERED, and nothing new is marked or failed.
	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("a disk without its pool answered marks %v, %v", lost, err)
	}

	// A VOLUME OF THE POOL IS DISCARDED BY ITS MARK, and the purge leaves it for the pool.
	if err := disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// A DISCARDED VOLUME HAS NO GUEST LEFT TO STOP, so its mark is no longer answered.
	if lost, err := disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Errorf("after its discard the marks are %v, %v", lost, err)
	}

	if removed, err := disk.PurgeTrash(t.Context()); err != nil || removed != 0 || asked != 0 {
		t.Fatalf("a purge before the pool was due removed %d (%v) and asked for the pool %d times", removed, err, asked)
	}

	// DUE: the first try fails and the volume waits; the next, due again, brings the
	// pool back, and the purge removes the volume on it.
	disk.reopenEvery = 0

	if removed, err := disk.PurgeTrash(t.Context()); err == nil || !strings.Contains(err.Error(), "still cannot be proved") ||
		removed != 0 || asked != 1 {
		t.Fatalf("a purge whose pool could not be had removed %d (%v), asked %d", removed, err, asked)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"

	if removed, err := disk.PurgeTrash(t.Context()); err != nil || removed != 1 || asked != 2 {
		t.Fatalf("a purge with the pool back removed %d (%v), asked %d", removed, err, asked)
	}

	if _, ok := h.registry().Lookup(nameA); ok {
		t.Error("the discarded volume is still recorded once its pool came back")
	}

	if device, err := disk.CloneRootRecording(t.Context(), generation, "billet-44444444444444444444444444444444", 0, h.recorder("billet-44444444444444444444444444444444")); err != nil ||
		!strings.HasPrefix(device, "/dev/mapper/") {
		t.Errorf("a launch once the pool came back answered %q, %v", device, err)
	}
}

// A RECORD OF THE NAME IS REMOVED BY ANY POOL THAT CAN STILL REMOVE ONE, and the launch
// then goes where there is room (one out of data space can remove, and has none); a
// record no pool can remove refuses the launch rather than make it in the store, whose
// clone a later discard, finding the record, would mark rather than reach.
func TestALaunchCutShortWaitsForThePoolThatHasItsRecord(t *testing.T) {
	t.Parallel()

	const full = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.host.status = full

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil ||
		device != "/dev/rbd-clone-"+nameA {
		t.Fatalf("a launch whose record a full pool could remove answered %q, %v", device, err)
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("the record or its id stayed: %v", h.host.ids)
	}

	// A FAILED POOL REMOVES NOTHING.
	h = newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.host.status = "0 1 thin-pool Fail"

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil ||
		!strings.Contains(err.Error(), "cannot be removed") || len(h.store.cloned) != 0 {
		t.Errorf("a launch whose record a failed pool holds answered %v, and the store made %v", err, h.store.cloned)
	}

	// NOR DOES A DISK WITHOUT ITS POOL.
	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	if _, err := disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil ||
		!strings.Contains(err.Error(), "waits on the pool") || len(h.store.cloned) != 0 {
		t.Errorf("a launch whose record waits on an absent pool answered %v, and the store made %v", err,
			h.store.cloned)
	}
}

// A LAUNCH WITHOUT A RECORD IS NEVER MADE IN THE STORE: plain CloneRoot answers the
// pool's refusal, since a clone its jail does not name is one a teardown could not
// find.
func TestALaunchWithoutARecordIsNeverMadeInTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if _, err := h.disk.CloneRoot(t.Context(), generation, nameA, 0); !errors.Is(err, ErrPoolFull) ||
		len(h.store.cloned) != 0 {
		t.Errorf("a launch without a record on a full pool answered %v, and the store made %v", err, h.store.cloned)
	}

	if _, ok, err := ReadFallback(h.dir); ok || err != nil {
		t.Errorf("a launch made nowhere was counted: %v, %v", ok, err)
	}
}

// A TRIM THAT FAILS STOPS NO REMOVAL: it costs the drive's wear, never a guest's data.
func TestATrimThatFailsStopsNoRemoval(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.host.trimErr = errors.New("blkdiscard: Operation not supported")

	if removed, err := h.disk.PurgeTrash(t.Context()); err != nil || removed != 1 {
		t.Errorf("a purge whose trim failed removed %d, %v", removed, err)
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("the volume whose trim failed stayed: %v %v", ok, h.host.ids)
	}
}

// A TRIM IS CUT INTO CHUNKS, EACH UNDER THE LOCK AND ONLY WHILE THE VOLUME IS STILL THE
// ONE DISCARDED: a launch of its name between two chunks, which removes the record and
// makes a new volume under the name, is never trimmed (#707).
func TestATrimStopsAtALaunchOfItsName(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A 20 GiB root disk, five chunks.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 20*config.GiB, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// EACH CHUNK UNDER THE VOLUMES' LOCK, which another process cannot take meanwhile.
	var unlocked []string

	h.host.onTrim = func(string) {
		f, err := os.OpenFile(filepath.Join(h.dir, lockFile), os.O_RDWR, 0)
		if err != nil {
			t.Error(err)

			return
		}
		defer f.Close()

		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			unlocked = append(unlocked, "free")
		}
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(unlocked) != 0 {
		t.Errorf("chunks were trimmed with the volumes' lock free: %v", unlocked)
	}

	if len(h.host.trims) != 5 || !strings.HasPrefix(h.host.trims[4], nameA+" --offset 17179869184 --length 4294967296") {
		t.Fatalf("a 20 GiB volume was trimmed as %v", h.host.trims)
	}

	h = newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 20*config.GiB, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// AFTER THE FIRST CHUNK, the name is launched again: its record goes and a new
	// volume is recorded under it, as cloneOnPool does with a record it finds.
	h.host.onTrim = func(string) {
		h.host.onTrim = nil

		reg, err := thinpool.OpenRegistry(h.dir)
		if err != nil {
			t.Error(err)

			return
		}

		old, _ := reg.Lookup(nameA)
		if err := reg.Forget(nameA); err != nil {
			t.Error(err)
		}

		if _, err := reg.Reserve(nameA, old.Origin); err != nil {
			t.Error(err)
		}
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(h.host.trims) != 1 {
		t.Errorf("the trim went on past a launch of its name: %v", h.host.trims)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || v.Discarded {
		t.Errorf("the purge touched the new volume's record: %+v, %v", v, ok)
	}
}

// A VOLUME HELD OPEN IS NEVER TRIMMED NOR REMOVED: a guest a teardown wrongly believed
// gone keeps its blocks, its record and its origin until it lets go.
func TestAVolumeHeldOpenIsNeverTrimmed(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.host.mu.Lock()
	h.host.open = map[string]string{nameA: "1"}
	h.host.mu.Unlock()

	if removed, err := h.disk.PurgeTrash(t.Context()); err == nil || removed != 0 {
		t.Errorf("a purge of a volume held open removed %d, %v", removed, err)
	}

	if _, ok := h.host.devices[nameA]; !ok || len(h.host.trims) != 0 || len(h.store.released) != 0 {
		t.Errorf("a volume held open was trimmed (%v), removed (%v) or its origin released (%v)", h.host.trims, !ok,
			h.store.released)
	}

	if _, ok := h.registry().Lookup(nameA); !ok {
		t.Error("a volume held open was forgotten")
	}
}

// EVERY FREE JUDGES THE POOL'S GUESTS FIRST: a pool out of space gets blocks back from
// a trim and goes back to writing, so its guests are marked before the first block is
// freed, as the pool says so then; and a status that cannot be read frees nothing.
func TestAPurgeMarksThePoolsGuestsBeforeItFreesRoom(t *testing.T) {
	t.Parallel()

	const full = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// A STATUS THAT CANNOT BE READ FREES NOTHING: no block discarded, and the thin id,
	// which holds the volume's blocks, kept with its record.
	unread := newHarness(t)

	if _, err := unread.disk.CloneRootRecording(t.Context(), generation, nameA, 0, unread.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := unread.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	unread.host.status = "not a status"

	if removed, err := unread.disk.PurgeTrash(t.Context()); err == nil || removed != 0 ||
		len(unread.host.trims) != 0 || len(unread.host.ids) != 1 {
		t.Fatalf("a purge whose pool cannot be read removed %d, trimmed %v, left ids %v, answered %v", removed,
			unread.host.trims, unread.host.ids, err)
	}

	if _, ok := unread.registry().Lookup(nameA); !ok {
		t.Error("a purge whose pool cannot be read forgot the volume")
	}

	// FULL UNTIL THE FIRST BLOCK IS FREED, healthy after, as dm-thin goes back to
	// writing once it has room: the mark must be on disk when that block goes.
	h.host.status = full

	var markedAtFree bool

	h.host.onTrim = func(string) {
		h.host.onTrim = nil
		h.host.status = ""

		reg, err := thinpool.OpenRegistry(h.dir)
		if err != nil {
			t.Error(err)

			return
		}

		v, _ := reg.Lookup(nameB)
		markedAtFree = v.LostWrites
	}

	if removed, err := h.disk.PurgeTrash(t.Context()); err != nil || removed != 1 {
		t.Fatalf("a purge of a full pool removed %d, %v", removed, err)
	}

	if !markedAtFree {
		t.Error("the guest left on the full pool was not marked when the purge freed its first block")
	}
}

// A STALE RECORD'S REMOVAL AT A LAUNCH JUDGES THE POOL'S GUESTS FIRST, as the purge does.
func TestAStaleRecordsRemovalMarksThePoolsGuestsFirst(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	// THE LAUNCH OF nameA AGAIN, which removes its record's volume and so frees blocks.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if v, ok := h.registry().Lookup(nameB); !ok || !v.LostWrites {
		t.Errorf("the guest left on the full pool was not marked before a stale record's removal: %+v", v)
	}
}

// A ROOT DISK MADE IN THE STORE IS RECORDED BY ITS LAUNCH BEFORE IT IS ASKED; a record
// that fails makes nothing, a clone that fails is not counted, and a teardown discards
// it only in the store recorded, proved again by the discard itself.
func TestAClonInTheStoreIsRecordedWithItsStoreFirst(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, func(string) error {
		return errors.New("the jail's disk is full")
	}); err == nil || len(h.store.cloned)+len(h.store.unrecorded) != 0 {
		t.Fatalf("a launch whose record failed answered %v, and the store was asked %v %v", err, h.store.cloned,
			h.store.unrecorded)
	}

	h.store.cloneErr = errors.New("rbd: clone: timed out")

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil {
		t.Fatal("a clone the store failed was answered")
	}

	if _, ok, err := ReadFallback(h.dir); ok || err != nil {
		t.Errorf("a clone the store failed was counted: %v, %v", ok, err)
	}

	h.store.cloneErr = nil

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if len(h.store.unrecorded) != 0 || h.store.recorded[nameA] != "ceph:fake/billet-cache" {
		t.Fatalf("the store was asked %v before a record, and the launch recorded %v", h.store.unrecorded,
			h.store.recorded)
	}

	// A STORE CHANGED SINCE: the discard by the record refuses, and discards nothing.
	if err := h.disk.DiscardRootRecorded(t.Context(), nameA, "ceph:other/billet-cache"); err == nil ||
		len(h.store.discarded) != 0 {
		t.Errorf("a discard recorded in another store answered %v, and the store discarded %v", err,
			h.store.discarded)
	}

	if err := h.disk.DiscardRootRecorded(t.Context(), nameA, "ceph:fake/billet-cache"); err != nil ||
		!slices.Equal(h.store.discarded, []string{nameA}) {
		t.Errorf("a discard in the store recorded answered %v, and the store discarded %v", err, h.store.discarded)
	}
}

// A THIN DISK'S DISCARD NEVER REACHES THE STORE, however often it is asked, and asked
// again it flushes its mark; a disk recorded as made in the store whose launch also made
// a volume on the pool is discarded in both.
func TestAThinDiscardNeverReachesTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := h.disk.DiscardRootRecorded(t.Context(), nameA, RootStore); err != nil {
			t.Fatal(err)
		}

		if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
			t.Fatal(err)
		}
	}

	if len(h.store.discarded) != 0 {
		t.Fatalf("a thin volume's discards reached the store: %v", h.store.discarded)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || !v.Discarded {
		t.Errorf("the volume is %+v, %v", v, ok)
	}

	// A LAUNCH THAT MADE A CLONE IN THE STORE FIRST AND A VOLUME ON THE POOL NEXT.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRootRecorded(t.Context(), nameB, "ceph:fake/billet-cache"); err != nil {
		t.Fatal(err)
	}

	if v, ok := h.registry().Lookup(nameB); !ok || !v.Discarded || !slices.Equal(h.store.discarded, []string{nameB}) {
		t.Errorf("the volume is %+v, %v, and the store discarded %v", v, ok, h.store.discarded)
	}

	// A THIN RECORD WHOSE VOLUME IS GONE IS DONE.
	if err := h.disk.DiscardRootRecorded(t.Context(), "billet-55555555555555555555555555555555", RootStore); err != nil ||
		len(h.store.discarded) != 1 {
		t.Errorf("a thin record whose volume is gone answered %v, and the store discarded %v", err, h.store.discarded)
	}
}

// A RECORD OF LAUNCHES IN THE STORE THAT CANNOT BE READ IS LEFT AS IT IS, never begun
// again as one launch, and the launch it could not count fails.
func TestAnUnreadableFallbackRecordIsNotStartedAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if err := os.WriteFile(h.dir+"/"+fallbackFile, []byte(`{"reason":"bogus","count":3}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// THE LAUNCH FAILS, as one the node could not count, and its unwind discards the
	// clone where the jail recorded it.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil ||
		!strings.Contains(err.Error(), "count a root disk made in the store") {
		t.Fatalf("a launch the node could not count answered %v", err)
	}

	if data, err := os.ReadFile(h.dir + "/" + fallbackFile); err != nil || string(data) != `{"reason":"bogus","count":3}` {
		t.Errorf("the record that could not be read is now %q, %v", data, err)
	}
}

// A DISK WITHOUT ITS POOL JUDGES ITS GUESTS BY THE POOL OF ITS NAME ONCE IT IS PROVED
// THEIRS: none active is no guest on one; one whose devices cannot be read is the
// guests' pool when a recorded volume's own table says so, and its status is then
// believed either way; proved by nothing, it is could not tell while a guest may be on
// it, and only the marks made are answered.
func TestADegradedDiskJudgesItsGuestsByThePoolOfItsName(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	// A POOL OF THE NAME, whose devices this test host cannot prove.
	h.host.mu.Lock()
	h.host.devices["billet-roots"] = "0 2097152 thin-pool /dev/nvme9n1p1 /dev/nvme9n1p2 128 0 1 error_if_no_space"
	h.host.mu.Unlock()

	if lost, err := disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Errorf("a healthy pool a volume's table proves the guests' answered %v, %v", lost, err)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("a pool a volume's table proves the guests', out of space, marked %v, %v", lost, err)
	}

	// THE VOLUME'S DEVICE GONE, nothing proves the pool the guests': could not tell,
	// and the mark made is still answered.
	h.host.mu.Lock()
	delete(h.host.devices, nameA)
	h.host.mu.Unlock()

	other := newHarness(t)

	if _, err := other.disk.CloneRootRecording(t.Context(), generation, nameB, 0, other.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	unproved := other.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	other.host.mu.Lock()
	other.host.devices = map[string]string{
		"billet-roots": "0 2097152 thin-pool /dev/nvme9n1p1 /dev/nvme9n1p2 128 0 1 error_if_no_space",
	}
	other.host.status = h.host.status
	other.host.mu.Unlock()

	if lost, err := unproved.LostWrites(t.Context()); err == nil || len(lost) != 0 {
		t.Errorf("a pool proved by nothing, out of space, answered %v, %v", lost, err)
	}

	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("a mark made is no longer answered: %v, %v", lost, err)
	}
}

// degradedPool is the pool of the configured name as a degraded disk reads it; holds
// says whether a recorded volume's table proves it that volume's pool.
type degradedPool struct {
	activeErr error
	holds     bool
	// holdsOnly, when set, is the one name held; holdsErr fails the others.
	holdsOnly string
	holdsErr  error
	status    thinpool.Status
}

func (p degradedPool) Active(context.Context) (bool, error) { return p.activeErr == nil, p.activeErr }

func (p degradedPool) Holds(_ context.Context, _ uint32, name string) (bool, error) {
	if p.holdsOnly == "" {
		return p.holds, nil
	}

	if name == p.holdsOnly {
		return true, nil
	}

	return false, p.holdsErr
}

func (p degradedPool) Observe(context.Context) (thinpool.Status, error) { return p.status, nil }

// A POOL OF THE NAME PROVED OVER OTHER DEVICES IS NEVER THIS NODE'S WORD, whatever it
// says: its guests are not marked from it, and could not tell is said while a guest
// may be on this node's pool.
func TestADegradedDiskNeverBelievesAnotherPool(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	full, err := thinpool.ParseStatus("0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space " +
		"discard_passdown error_if_no_space - 1024")
	if err != nil {
		t.Fatal(err)
	}

	disk.named = degradedPool{activeErr: fmt.Errorf("thinpool: billet-roots is over 259:9: %w",
		thinpool.ErrOtherDevices), status: full}

	// NEITHER ITS DEVICES NOR A VOLUME'S TABLE PROVES IT THIS NODE'S, so its word is
	// could not tell, whatever it says.

	if lost, err := disk.LostWrites(t.Context()); err == nil || len(lost) != 0 {
		t.Errorf("another pool out of space answered %v, %v", lost, err)
	}

	if v, _ := h.registry().Lookup(nameA); v.LostWrites {
		t.Error("another pool's word marked this node's guest")
	}

	disk.named = degradedPool{activeErr: errors.New("thinpool: read the device number: no such file"), status: full}

	if lost, err := disk.LostWrites(t.Context()); err == nil || len(lost) != 0 {
		t.Errorf("a pool proved by nothing, out of space, answered %v, %v", lost, err)
	}

	// THE POOL UNDER THE GUESTS' VOLUMES, BY A VOLUME'S OWN TABLE, whose devices cannot
	// be read (a dead drive's links are gone), out of space, marks them.
	disk.named = degradedPool{activeErr: errors.New("thinpool: read the device number: no such file"), holds: true,
		status: full}

	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("an unprovable pool out of space answered %v, %v", lost, err)
	}
}

// A REMOVAL JUDGES THE POOL'S GUESTS FIRST, by its own reading: a pool that filled
// after the volume's trim is read again before its id is deleted.
func TestARemovalJudgesThePoolAgain(t *testing.T) {
	t.Parallel()

	const (
		healthy = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
		full    = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
			"error_if_no_space - 1024"
	)

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// HEALTHY FOR EVERY CHUNK'S READS; FULL ONCE THE DEVICE IS REMOVED, right before
	// its id goes, which only the removal's own judgement reads.
	h.host.status = healthy
	h.host.onRemove = func(string) { h.host.status = full }

	if removed, err := h.disk.PurgeTrash(t.Context()); err != nil || removed != 1 {
		t.Fatalf("the purge removed %d, %v", removed, err)
	}

	if v, ok := h.registry().Lookup(nameB); !ok || !v.LostWrites {
		t.Errorf("the guest left on a pool that filled before the removal was not marked: %+v", v)
	}
}

// A CLOCK STEPPED BACK NEVER MAKES THE RECORD OF LAUNCHES IN THE STORE ONE ITS READER
// REFUSES.
func TestTheFallbackRecordSurvivesAClockSteppedBack(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	record := `{"reason":"full","since":"` + future + `","last":"` + future + `","count":1}`

	if err := os.WriteFile(h.dir+"/"+fallbackFile, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Count != 2 {
		t.Errorf("after a launch on a clock behind the record it reads %+v, %v, %v", f, ok, err)
	}
}

// A LAUNCH THAT CANNOT END THE RECORD OF LAUNCHES IN THE STORE FAILS, and leaves no
// volume: the record would go on saying the pool takes nothing.
func TestALaunchThatCannotEndTheFallbackRecordFails(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A RECORD THAT CANNOT BE REMOVED: a directory holding a file.
	if err := os.MkdirAll(h.dir+"/"+fallbackFile+"/held", 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err == nil {
		t.Fatal("a launch that could not end the record was answered")
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("the failed launch left its record or ids: %v", h.host.ids)
	}
}

// THE LAST READING, AFTER THE VOLUME, COUNTS THE VOLUME'S SIZE TOO: a pool still under
// its fill limit whose free data fell below the volume while it was made gives no
// root disk, and the launch is made in the store.
func TestAVolumeThePoolNoLongerHasRoomForIsNotGiven(t *testing.T) {
	t.Parallel()

	const (
		// A 100 GiB pool (1,638,400 blocks of 64 KiB): nearly empty, then 81.7% full
		// with 18.3 GiB free, under the 85% limit and short of a 20 GiB root disk.
		roomy = "0 2097152 thin-pool 1 10/4096 10000/1638400 - rw discard_passdown error_if_no_space - 1024"
		short = "0 2097152 thin-pool 1 10/4096 1338400/1638400 - rw discard_passdown error_if_no_space - 1024"
	)

	h := newHarness(t)
	h.host.statuses = []string{roomy, roomy, roomy, short}

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 20*config.GiB, h.recorder(nameA))
	if err != nil || device != "/dev/rbd-clone-"+nameA {
		t.Fatalf("a launch whose pool fell short of it while it was made answered %q, %v", device, err)
	}

	if _, ok := h.registry().Lookup(nameA); ok || len(h.host.ids) != 0 {
		t.Errorf("the launch left its volume on the pool: %v", h.host.ids)
	}
}

// A REMOVAL JUDGES THE POOL RIGHT BEFORE THE ID GOES: a pool that filled while the
// volume's device was removed marks its guests before the id, which holds the volume's
// blocks, is deleted.
func TestARemovalJudgesThePoolRightBeforeTheIDGoes(t *testing.T) {
	t.Parallel()

	const full = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	// NO TRIM, so the removal's own judgement is the one asked; the pool fills as the
	// device goes.
	h.host.trimErr = errors.New("blkdiscard: Operation not supported")
	h.host.onRemove = func(string) { h.host.status = full }

	var markedAtDelete bool

	h.host.onDelete = func(uint32) {
		reg, err := thinpool.OpenRegistry(h.dir)
		if err != nil {
			t.Error(err)

			return
		}

		v, _ := reg.Lookup(nameB)
		markedAtDelete = v.LostWrites
	}

	if removed, err := h.disk.PurgeTrash(t.Context()); err != nil || removed != 1 {
		t.Fatalf("the purge removed %d, %v", removed, err)
	}

	if !markedAtDelete {
		t.Error("the guest left on a pool that filled while a device was removed was not marked when its id went")
	}
}

// A LAUNCH THAT READS ITS POOL OUT OF SPACE MARKS THE GUESTS ON IT BEFORE IT GOES TO THE
// STORE: the pool may have room again by the next reading.
func TestALaunchThatReadsThePoolFullMarksItsGuests(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil ||
		device != "/dev/rbd-clone-"+nameB {
		t.Fatalf("a launch on a full pool answered %q, %v", device, err)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || !v.LostWrites {
		t.Errorf("the guest on the full pool the launch read was not marked: %+v", v)
	}
}

// A LAUNCH THAT REMOVES A RECORD OF ITS NAME READING ANOTHER GENERATION LETS GO OF THAT
// GENERATION'S ORIGIN, which no volume reads any more.
func TestARelaunchReleasesTheOriginItsOldRecordRead(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	old := h.registry().Origins()[0].Name

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), "ubuntu-2404-x64@g2", nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(h.store.released, old) {
		t.Errorf("the origin the old record read was not released: %v", h.store.released)
	}
}

// ONE VOLUME WHOSE TABLE CANNOT BE READ HIDES NO OTHER'S PROOF: a later volume whose
// table proves the pool its guests' is found, and the pool believed.
func TestADegradedDiskLooksPastAnUnreadableTable(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	full, err := thinpool.ParseStatus("0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space " +
		"discard_passdown error_if_no_space - 1024")
	if err != nil {
		t.Fatal(err)
	}

	disk.named = degradedPool{activeErr: errors.New("thinpool: read the device number: no such file"), status: full,
		holdsOnly: nameB, holdsErr: errors.New("thinpool: the device is not thin id 1")}

	if lost, err := disk.LostWrites(t.Context()); err != nil || len(lost) != 2 {
		t.Errorf("a pool a later volume's table proves, out of space, answered %v, %v", lost, err)
	}
}

// A POOL OF THE NAME OVER OTHER DEVICES IS STILL THE GUESTS' POOL WHEN A VOLUME'S OWN
// TABLE SAYS SO, and its word is taken then.
func TestAPoolOverOtherDevicesIsTheGuestsWhenAVolumeSaysSo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	full, err := thinpool.ParseStatus("0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space " +
		"discard_passdown error_if_no_space - 1024")
	if err != nil {
		t.Fatal(err)
	}

	disk.named = degradedPool{activeErr: fmt.Errorf("thinpool: billet-roots is over 259:9: %w",
		thinpool.ErrOtherDevices), holds: true, status: full}

	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("a pool a volume's table proves the guests', over other devices, answered %v, %v", lost, err)
	}
}

// THE CHECK'S READ MAKES NO FILE: a node that never ran with a pool has no lock and no
// registry, a proved none.
func TestWaitingMakesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if discarded, live, err := Waiting(t.Context(), dir); err != nil || discarded+live != 0 {
		t.Errorf("an empty state directory answered %d, %d, %v", discarded, live, err)
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the read left %v (%v)", entries, err)
	}

	if _, _, err := Waiting(t.Context(), "relative"); err == nil {
		t.Error("a state directory that is not absolute was read")
	}

	// A STATE DIRECTORY THAT CANNOT BE READ IS COULD NOT TELL, never none.
	if _, _, err := Waiting(t.Context(), filepath.Join(dir, "missing")); err == nil {
		t.Error("a state directory that does not exist was read as holding nothing")
	}
}

// A DISCARD STARTS A PURGE OF THE POOL'S VOLUMES OFF ITS CALLER'S PATH, so the blocks
// of a guest that has gone come back without waiting for the node's next sweep: the
// discard returns while the purge it started is held, a second discard's purge asked
// meanwhile makes that pass go round again, and nothing of either is left running once
// it is done.
func TestADiscardStartsAPurgeOffItsCallersPath(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.autoPurge = true

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}

		if v, ok := h.registry().Lookup(name); !ok || v.ID == 0 {
			t.Fatalf("%s was not made on the pool: %+v", name, v)
		}
	}

	held := make(chan struct{})
	release := make(chan struct{})

	var holdOnce, releaseOnce sync.Once

	free := func() { releaseOnce.Do(func() { close(release) }) }

	var caller sync.WaitGroup

	// RELEASED AND JOINED ON EVERY PATH, IN ORDER: the pause, the discard's caller, then
	// the purges it started, so no purge outlives the test.
	t.Cleanup(func() {
		free()
		caller.Wait()
		h.disk.passes.Wait()
	})

	// HELD IN ITS WAIT FOR QUIET IO, which holds no lock, before its first chunk.
	h.disk.ioPressure = func() (float64, bool) { return 50, true }
	h.disk.pause = func(context.Context, time.Duration) bool {
		holdOnce.Do(func() {
			close(held)
			<-release
		})

		return true
	}

	discarded := make(chan error, 1)

	// THE DISCARD'S OWN CONTEXT, cancelled once it returns: the purge it started is
	// detached from it, and still removes the volume.
	discardCtx, cancelDiscard := context.WithCancel(t.Context())

	caller.Go(func() { discarded <- h.disk.DiscardRoot(discardCtx, nameA) })

	select {
	case err := <-discarded:
		cancelDiscard()

		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		cancelDiscard()
		t.Fatal("the discard waited for the purge it started")
	}

	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the discard started no purge")
	}

	// WHILE THE PASS IS HELD, knowing only nameA: nameB's discard starts a purge that
	// finds the pass running and asks it to go round again.
	if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(10 * time.Second); ; {
		h.disk.passMu.Lock()
		asked := h.disk.passAgain
		h.disk.passMu.Unlock()

		if asked {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the second discard's purge never asked the running pass to go round again")
		}

		time.Sleep(10 * time.Millisecond)
	}

	free()
	h.disk.passes.Wait()

	for _, name := range []string{nameA, nameB} {
		if _, recorded := h.registry().Lookup(name); recorded {
			t.Errorf("%s is still recorded once the purge it was discarded into is done", name)
		}
	}

	h.host.mu.Lock()
	defer h.host.mu.Unlock()

	if len(h.host.ids) != 0 {
		t.Errorf("the pool still holds ids %v", h.host.ids)
	}
}

// A SWEEP'S PASS HANDS A LATER ROUND TO A PURGE OF ITS OWN: one asked for while the
// sweep's pass runs is not done by the sweep, which returns, and is done all the same.
func TestASweepsPassHandsALaterRoundOn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.disk.autoPurge = true

	t.Cleanup(h.disk.passes.Wait)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	// MARKED WITHOUT A KICK, so the sweep's pass is the one that runs.
	h.disk.autoPurge = false

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.disk.autoPurge = true

	var once sync.Once

	h.disk.ioPressure = func() (float64, bool) { return 50, true }
	h.disk.pause = func(context.Context, time.Duration) bool {
		once.Do(func() {
			// ASKED WHILE THE SWEEP'S PASS RUNS, knowing only nameA.
			h.disk.autoPurge = false

			if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
				t.Error(err)
			}

			h.disk.autoPurge = true

			h.disk.passMu.Lock()
			h.disk.passAgain = true
			h.disk.passMu.Unlock()
		})

		return true
	}

	if removed, err := h.disk.purgeVolumes(t.Context(), true); removed != 1 || err != nil {
		t.Fatalf("the sweep's purge removed %d (%v), want nameA alone", removed, err)
	}

	h.disk.passes.Wait()

	if _, recorded := h.registry().Lookup(nameB); recorded {
		t.Error("the round the sweep handed on was never done")
	}
}

// ANOTHER PROCESS'S PURGE IS WAITED FOR, never left to it: a purge that finds the
// lock held waits, a volume discarded while it waits is read once it holds the lock,
// and that same pass removes both.
func TestAPurgeWaitsForAnotherProcesssPurge(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	for _, name := range []string{nameA, nameB} {
		if _, err := h.disk.CloneRootRecording(t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	other := holdPurgeLock(t, h.dir)

	busy := make(chan struct{})

	var once sync.Once

	h.disk.purgeBusy = func() { once.Do(func() { close(busy) }) }

	type result struct {
		removed int
		err     error
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan result, 1)
	starts := h.disk.passStarts.Load()

	var worker sync.WaitGroup

	t.Cleanup(func() {
		_ = other.Close()
		cancel()
		worker.Wait()
	})

	worker.Go(func() {
		removed, err := h.disk.purgeVolumes(ctx, false)
		done <- result{removed, err}
	})

	select {
	case <-busy:
	case <-time.After(10 * time.Second):
		t.Fatal("the purge never found the lock held")
	}

	// DISCARDED WHILE THE PURGE WAITS, after any registry read before the lock.
	if err := h.disk.DiscardRoot(t.Context(), nameB); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-done:
		t.Fatalf("a purge returned (%d, %v) while another process held the purge", r.removed, r.err)
	default:
	}

	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-done:
		if r.removed != 2 || r.err != nil {
			t.Fatalf("the pass that waited removed %d (%v), want both volumes", r.removed, r.err)
		}

		// ONE PASS, which waited, never one that went round again and again on a lock it
		// could not take.
		if passes := h.disk.passStarts.Load() - starts; passes != 1 {
			t.Errorf("the purge that waited for the lock ran %d passes, want 1", passes)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a purge never took the purge lock once it was free")
	}
}

// A SWEEP DOES NOT WAIT FOR ANOTHER PROCESS'S PURGE: it hands the pool's volumes to a
// purge of its own, which waits, and goes on to the store's trash.
func TestASweepGoesOnPastAnotherProcesssPurge(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	other := holdPurgeLock(t, h.dir)

	h.disk.autoPurge = true

	var sweep sync.WaitGroup

	// IN ORDER: the peer's lock released, the sweep joined, then the purges it started.
	t.Cleanup(func() {
		_ = other.Close()
		sweep.Wait()
		h.disk.passes.Wait()
	})

	purged := 0
	h.store.onPurge = func() { purged++ }

	swept := make(chan error, 1)

	sweep.Go(func() {
		_, err := h.disk.PurgeTrash(t.Context())
		swept <- err
	})

	select {
	case err := <-swept:
		if err != nil || purged != 1 {
			t.Fatalf("the sweep answered %v and purged the store's trash %d times", err, purged)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep waited for another process's purge")
	}

	if _, recorded := h.registry().Lookup(nameA); !recorded {
		t.Fatal("the volume was removed while another process held the purge")
	}

	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	h.disk.passes.Wait()

	if _, recorded := h.registry().Lookup(nameA); recorded {
		t.Error("the volumes the sweep handed on were never removed")
	}
}

// holdPurgeLock takes the purge lock under dir as another process would.
func holdPurgeLock(t *testing.T, dir string) *os.File {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, purgeLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	return f
}

// A POOL WHOSE GUESTS COULD NOT BE MARKED ENDS THE PURGE wherever the pool is seen losing
// writes (the pacing read, a chunk's own judgement, a removal's right before its id
// goes): the volume behind it is neither trimmed nor removed, even once the pool reads
// healthy again; and the mark is owed, so the next purge makes it before it frees
// anything.
func TestAPoolWhoseGuestsCouldNotBeMarkedEndsThePurge(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses")
	}

	const (
		healthy = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
		full    = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
			"error_if_no_space - 1024"
	)

	for name, losing := range map[string]func(h *harness){
		"at the pacing read": func(h *harness) { h.host.statuses = []string{full, healthy} },
		"at a chunk":         func(h *harness) { h.host.statuses = []string{healthy, full, healthy} },
		"at a removal": func(h *harness) {
			h.host.status = healthy
			h.host.onRemove = func(string) { h.host.status = full; h.host.onRemove = nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			// DISCARDED: nameA, then nameB behind it; LIVE: nameC, between them by name.
			for _, n := range []string{nameA, nameB, nameC} {
				if _, err := h.disk.CloneRootRecording(t.Context(), generation, n, 0, h.recorder(n)); err != nil {
					t.Fatal(err)
				}
			}

			// THE LOCK FILES MADE FIRST, so only the mark finds the directory unwritable.
			if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
				t.Fatal(err)
			}

			for _, n := range []string{nameA, nameB} {
				if err := h.disk.DiscardRoot(t.Context(), n); err != nil {
					t.Fatal(err)
				}
			}

			first, _ := h.registry().Lookup(nameA)
			second, _ := h.registry().Lookup(nameB)

			losing(h)

			// A ROUND ASKED FOR WHILE THE FAILING ONE RUNS, which must not follow it.
			h.disk.passMu.Lock()
			h.disk.passAgain = true
			h.disk.passMu.Unlock()

			starts := h.disk.passStarts.Load()

			if err := os.Chmod(h.dir, 0o500); err != nil {
				t.Fatal(err)
			}

			restored := false

			t.Cleanup(func() {
				if !restored {
					if err := os.Chmod(h.dir, 0o700); err != nil {
						t.Error(err)
					}
				}
			})

			removed, err := h.disk.purgeVolumes(t.Context(), false)
			if !errors.Is(err, errUnmarked) || removed != 0 {
				t.Fatalf("the purge of a pool whose guests could not be marked removed %d and answered %v", removed,
					err)
			}

			if passes := h.disk.passStarts.Load() - starts; passes != 1 {
				t.Errorf("a purge that ended on a failed mark ran %d passes, want 1", passes)
			}

			h.host.mu.Lock()
			trims := slices.Clone(h.host.trims)
			_, firstMapped := h.host.devices[nameA]
			firstID := h.host.ids[first.ID]
			_, secondMapped := h.host.devices[nameB]
			secondID := h.host.ids[second.ID]
			h.host.mu.Unlock()

			// THE FIRST VOLUME KEEPS ITS ID WHEREVER ITS JUDGEMENT FAILED, and its device
			// and blocks unless it was its removal's: nothing of it is freed.
			if !firstID || (name != "at a removal" && (!firstMapped || len(trims) != 0)) {
				t.Errorf("the volume whose judgement failed was freed: device %v, id %v, trims %v", firstMapped,
					firstID, trims)
			}

			for _, trim := range trims {
				if strings.HasPrefix(trim, nameB+" ") {
					t.Errorf("the volume behind the one whose judgement failed was trimmed: %v", trims)
				}
			}

			if !secondMapped || !secondID {
				t.Errorf("the volume behind the one whose judgement failed was removed: device %v, id %v",
					secondMapped, secondID)
			}

			// OWED: with the directory writable and the pool healthy, the next purge marks
			// the live guest before it frees anything.
			if err := os.Chmod(h.dir, 0o700); err != nil {
				t.Fatal(err)
			}

			restored = true

			h.host.mu.Lock()
			h.host.statuses = nil
			h.host.status = healthy
			h.host.onRemove = nil
			h.host.mu.Unlock()

			if _, err := h.disk.purgeVolumes(t.Context(), false); err != nil {
				t.Fatal(err)
			}

			if v, ok := h.registry().Lookup(nameC); !ok || !v.LostWrites {
				t.Errorf("the live guest was not marked by the purge that owed it: %+v", v)
			}

			// REPAID: a launch since, on a healthy pool, is not marked.
			if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameD, 0, h.recorder(nameD)); err != nil {
				t.Fatal(err)
			}

			if v, ok := h.registry().Lookup(nameD); !ok || v.LostWrites {
				t.Errorf("a launch after the owed mark was made is %+v", v)
			}
		})
	}
}

// THE PURGE LOCK IS A REGULAR FILE: a link or a FIFO where it would be is refused,
// never locked through or opened.
func TestThePurgeLockIsARegularFile(t *testing.T) {
	t.Parallel()

	for name, plant := range map[string]func(path string) error{
		// A LINK TO A REGULAR FILE, which a lock that followed it would take.
		"a link": func(path string) error {
			target := filepath.Join(filepath.Dir(path), "elsewhere")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				return err
			}

			return os.Symlink(target, path)
		},
		"a FIFO": func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			if err := plant(filepath.Join(h.dir, purgeLockFile)); err != nil {
				t.Fatal(err)
			}

			release, err := h.disk.purgeLock(t.Context(), true)
			if err == nil {
				release()
				t.Fatalf("the purge was locked through %s", name)
			}

			if !strings.Contains(err.Error(), "open the purge lock") {
				t.Errorf("the purge lock over %s was refused by something other than its open: %v", name, err)
			}

			// NOTHING LOCKED THROUGH IT: the link's target is free to lock.
			if target := filepath.Join(h.dir, "elsewhere"); name == "a link" {
				f, err := os.Open(target)
				if err != nil {
					t.Fatal(err)
				}

				defer func() { _ = f.Close() }()

				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Errorf("the link's target is locked: %v", err)
				}
			}
		})
	}
}

// THE POOL'S VOLUMES ARE PURGED BEFORE THE STORE'S TRASH: the store deletes an image at
// a time, for minutes each, and the pool's room must not wait behind it.
func TestThePoolsVolumesArePurgedBeforeTheStoresTrash(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	var purges, waited int

	h.store.onPurge = func() {
		purges++

		if _, recorded := h.registry().Lookup(nameA); recorded {
			waited++
		}
	}

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if purges != 1 || waited != 0 {
		t.Errorf("the store's trash was purged %d times, %d of them while the pool's discarded volume waited "+
			"behind it; want once, after it", purges, waited)
	}
}

// A TRIM YIELDS TO A HOST STARVED FOR IO (#394): while the pressure reads past the
// limit, each chunk waits a poll at a time, at most trimQuietMax, then trims anyway;
// a whole pass waits at most trimYieldMax; and a pressure that cannot be read waits
// for nothing.
func TestATrimYieldsToAHostStarvedForIO(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		pressure float64
		known    bool
		capacity config.ByteSize
		capped   bool
		// short is a pool read past its fill limit; gone is a volume whose device went
		// before the purge (another process's purge, or a reboot).
		short, gone bool
		// outOfSpace is a pool the pacing read sees out of space, whose guests it marks.
		outOfSpace bool
	}{
		"busy, a volume":              {pressure: 40, known: true},
		"busy, a pass past its cap":   {pressure: 40, known: true, capacity: config.ByteSize(40 * thinpool.DiscardChunk), capped: true},
		"quiet":                       {pressure: 2, known: true},
		"pressure unreadable":         {pressure: 99},
		"busy, the pool short":        {pressure: 40, known: true, short: true},
		"busy, the volume gone":       {pressure: 40, known: true, gone: true},
		"busy, the pool out of space": {pressure: 40, known: true, outOfSpace: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, tc.capacity, h.recorder(nameA)); err != nil {
				t.Fatal(err)
			}

			if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
				t.Fatal(err)
			}

			if tc.short {
				h.host.status = "0 2097152 thin-pool 1 10/4096 15000000/16384000 - rw discard_passdown " +
					"error_if_no_space - 1024"
			}

			if tc.outOfSpace {
				// A LIVE GUEST BESIDE THE DISCARDED ONE, which the pacing read must mark.
				if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
					t.Fatal(err)
				}

				// OUT OF SPACE AT THE PACING READ ALONE, room again by the chunk's own
				// judgement: only the pacing read can have marked the guest.
				// UNDER THE FILL LIMIT, so only its being out of space can skip the wait.
				h.host.statuses = []string{
					"0 2097152 thin-pool 1 10/4096 13000000/16384000 - out_of_data_space discard_passdown " +
						"error_if_no_space - 1024",
					"0 2097152 thin-pool 1 10/4096 13000000/16384000 - rw discard_passdown error_if_no_space - 1024",
				}
			}

			if tc.gone {
				h.host.mu.Lock()
				delete(h.host.devices, nameA)
				h.host.mu.Unlock()
			}

			var waited time.Duration

			h.disk.ioPressure = func() (float64, bool) { return tc.pressure, tc.known }
			h.disk.pause = func(_ context.Context, d time.Duration) bool {
				waited += d

				return true
			}

			removed, err := h.disk.PurgeTrash(t.Context())
			if err != nil || removed != 1 {
				t.Fatalf("the purge removed %d, %v", removed, err)
			}

			if _, recorded := h.registry().Lookup(nameA); recorded {
				t.Error("the purge left the volume recorded")
			}

			if tc.outOfSpace {
				// MARKED, and the chunk not held back from a pool out of space.
				if v, ok := h.registry().Lookup(nameB); !ok || !v.LostWrites {
					t.Errorf("the guest on a pool the pacing read saw out of space is %+v, not marked", v)
				}

				// THE FIRST CHUNK, read out of space, waited for nothing; the rest, read with
				// room again, waited as any busy host's.
				chunks := time.Duration(len(h.host.trims))
				if want := min((chunks-1)*trimQuietMax, trimYieldMax); chunks == 0 || waited != want {
					t.Errorf("a pool out of space at its first chunk waited %s over %d chunks, want %s", waited,
						chunks, want)
				}

				return
			}

			chunks := time.Duration(len(h.host.trims))
			if tc.gone {
				h.host.mu.Lock()
				ids := len(h.host.ids)
				h.host.mu.Unlock()

				if chunks != 0 || waited != 0 || ids != 0 {
					t.Errorf("a volume with no device waited %s, was trimmed %d times and left %d ids", waited, chunks,
						ids)
				}

				return
			}

			if chunks == 0 {
				t.Fatal("the purge trimmed nothing")
			}

			want := time.Duration(0)
			if tc.known && tc.pressure >= trimPressureLimit && !tc.short {
				want = min(chunks*trimQuietMax, trimYieldMax)
			}

			if tc.capped != (chunks*trimQuietMax > trimYieldMax) {
				t.Fatalf("%d chunks do not test the pass's cap as the case says", chunks)
			}

			if waited != want {
				t.Errorf("the purge waited %s over %d chunks, want %s", waited, chunks, want)
			}
		})
	}
}

// AN OWED MARK IS MADE BY THE POLL THOUGH THE POOL CANNOT BE READ: seen losing writes
// when the registry could not be written, then unreadable once it can, the guests are
// marked and answered.
func TestTheLostWritePollMakesAnOwedMarkOfAPoolItCannotRead(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses")
	}

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.LostWrites(t.Context()); !errors.Is(err, errUnmarked) {
		t.Fatalf("a poll of a pool out of space whose registry cannot be written answered %v", err)
	}

	if err := os.Chmod(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// UNREADABLE NOW: the fake answers a status that does not parse; and as it is read,
	// the registry on disk must already hold the mark, made before the pool was asked.
	var markedFirst bool

	h.host.mu.Lock()
	h.host.status = "0 2097152 thin-pool"
	h.host.onStatus = func() {
		if reg, err := thinpool.OpenRegistry(h.dir); err == nil {
			v, ok := reg.Lookup(nameA)
			markedFirst = ok && v.LostWrites
		}
	}
	h.host.mu.Unlock()

	lost, err := h.disk.LostWrites(t.Context())
	if err != nil || !slices.Contains(lost, nameA) || !markedFirst {
		t.Errorf("the poll after the registry came back answered %v, %v (marked on disk before the pool was "+
			"read: %v); want %s", lost, err, markedFirst, nameA)
	}
}

// AN OWED MARK THAT CANNOT BE MADE STILL ANSWERS THE GUESTS MARKED BEFORE: their stop
// is owed already, and the poll's error hides none of them.
func TestAnOwedMarkThatFailsStillAnswersTheMarksMadeBefore(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses")
	}

	h := newHarness(t)

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil {
		t.Fatal(err)
	}

	// nameA MARKED, durably, by a pool read out of space.
	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown " +
		"error_if_no_space - 1024"

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	// THEN A MARK THAT FAILS, owed, with the registry unwritable and the pool healthy.
	h.host.mu.Lock()
	h.host.status = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
	h.host.mu.Unlock()

	// AN UNMARKED GUEST, so the owed mark has something to write.
	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	h.disk.markOwed.Store(true)

	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(h.dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	lost, err := h.disk.LostWrites(t.Context())
	if !errors.Is(err, errUnmarked) || !slices.Contains(lost, nameA) {
		t.Errorf("a poll whose owed mark failed answered %v, %v; want %s with the failure", lost, err, nameA)
	}
}

// A DISK FROM New PURGES ON A DISCARD, PACED BY THE HOST'S IO: the production defaults
// the harness turns off for its own tests.
func TestADiskFromNewPurgesOnADiscardPacedByTheHostsIO(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	pool, err := thinpool.New("billet-roots", "/dev/disk/by-partlabel/billet-thin-meta",
		"/dev/disk/by-partlabel/billet-thin-data", h.host.run)
	if err != nil {
		t.Fatal(err)
	}

	disk, err := New(slog.New(slog.DiscardHandler), h.store, pool, t.TempDir(), testPrefix, 85)
	if err != nil {
		t.Fatal(err)
	}

	if !disk.autoPurge || disk.ioPressure == nil || disk.pause == nil {
		t.Errorf("a disk from New purges on a discard %v, reads IO pressure %v, pauses %v; want all",
			disk.autoPurge, disk.ioPressure != nil, disk.pause != nil)
	}
}
