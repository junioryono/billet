package thinpool

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeHost answers dmsetup and blockdev as a host with the given devices would.
type fakeHost struct {
	calls   [][]string
	devices map[string]string // dm name -> table, devices named by number as the kernel prints them
	fail    map[string]error  // first argument after the command -> error
	size    string
	// status is what `dmsetup status` of the pool answers.
	status string
	// open is each device's open count, "0" when unset; openSeq, when set, is what
	// each read of a count answers first, in turn.
	open    map[string]string
	openSeq []string
	// discardErr fails every discard.
	discardErr error
}

// healthyStatus is a pool in read-write mode.
const healthyStatus = "0 2097152 thin-pool 1 10/4096 0/16384 - rw discard_passdown error_if_no_space - 1024"

func newFakeHost() *fakeHost {
	return &fakeHost{devices: map[string]string{}, fail: map[string]error{}, size: "209715200\n",
		status: healthyStatus}
}

// kernelTable is a table as the kernel prints it back: every device by number,
// the pool at 252:0 and any other device at 7:7.
func kernelTable(table string) string {
	lines := strings.Split(table, "\n")
	for n, line := range lines {
		fields := strings.Fields(line)
		for i, f := range fields {
			switch {
			case strings.HasPrefix(f, "/dev/mapper/"):
				fields[i] = "252:0"
			case strings.HasPrefix(f, "/dev/"):
				fields[i] = "7:7"
			}
		}

		lines[n] = strings.Join(fields, " ")
	}

	return strings.Join(lines, "\n")
}

func (h *fakeHost) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	h.calls = append(h.calls, append([]string{bin}, args...))

	if err := h.fail[bin+" "+args[0]]; err != nil {
		return nil, err
	}

	switch {
	case bin == "blockdev":
		return []byte(h.size), nil
	case bin == "dmsetup" && args[0] == "table":
		table, ok := h.devices[args[1]]
		if !ok {
			return nil, errors.New("device-mapper: table ioctl on " + args[1] + " failed: No such device or address")
		}

		if strings.Contains(table, " thin ") {
			table = kernelTable(table)
		}

		return []byte(table + "\n"), nil
	case bin == "dmsetup" && args[0] == "create":
		h.devices[args[1]] = args[3]

		return nil, nil
	case bin == "dmsetup" && args[0] == "info" && args[len(args)-2] == "open":
		if err := h.fail["dmsetup info open"]; err != nil {
			return nil, err
		}

		if len(h.openSeq) > 0 {
			count := h.openSeq[0]
			h.openSeq = h.openSeq[1:]

			return []byte(count + "\n"), nil
		}

		if count, ok := h.open[args[len(args)-1]]; ok {
			return []byte(count + "\n"), nil
		}

		return []byte("0\n"), nil
	case bin == "dmsetup" && args[0] == "info":
		return []byte("252:0\n"), nil
	case bin == "dmsetup" && args[0] == "status":
		return []byte(h.status + "\n"), nil
	case bin == "dmsetup" && args[0] == "remove":
		name := args[len(args)-1]
		if _, ok := h.devices[name]; !ok {
			return nil, errors.New("device-mapper: remove ioctl on " + name + " failed: No such device or address")
		}

		delete(h.devices, name)

		return nil, nil
	case bin == "dmsetup" && args[0] == "message":
		return nil, nil
	}

	return nil, errors.New("unexpected command")
}

// discard is the host's BLKDISCARD, recorded among the commands as blkdiscard would be,
// with the device number it was asked to require of the descriptor it opens.
func (h *fakeHost) discard(_ context.Context, path, want string, offset, length int64) error {
	h.calls = append(h.calls, []string{"blkdiscard", "--offset", strconv.FormatInt(offset, 10), "--length",
		strconv.FormatInt(length, 10), path, "want", want})

	return h.discardErr
}

func (h *fakeHost) commands() string {
	var lines []string
	for _, c := range h.calls {
		lines = append(lines, strings.Join(c, " "))
	}

	return strings.Join(lines, "\n")
}

// withHeader stands in a metadata device whose first block is header.
func withHeader(t *testing.T, header []byte) {
	t.Helper()

	read := readHeader
	readHeader = func(string) ([]byte, error) { return header, nil }
	t.Cleanup(func() { readHeader = read })
}

// withDeviceNumbers stands in the pool devices' major:minor numbers.
func withDeviceNumbers(t *testing.T) {
	t.Helper()

	number := deviceNumber
	deviceNumber = func(path string) (string, error) {
		switch path {
		case "/dev/disk/by-partlabel/billet-thin-meta":
			return "259:5", nil
		case "/dev/disk/by-partlabel/billet-thin-data":
			return "259:6", nil
		}

		return "", errors.New("no such device")
	}
	t.Cleanup(func() { deviceNumber = number })
}

func poolHeader() []byte {
	h := make([]byte, metadataHeaderBytes)
	binary.LittleEndian.PutUint64(h[thinSuperblockOffset:], thinSuperblockMagic)

	return h
}

func testPool(t *testing.T, h *fakeHost) *Pool {
	t.Helper()

	p, err := New("billet-roots", "/dev/disk/by-partlabel/billet-thin-meta", "/dev/disk/by-partlabel/billet-thin-data", h.run)
	if err != nil {
		t.Fatal(err)
	}

	return p.WithDiscarder(h.discard)
}

func TestNewRefusesWhatItCannotUseSafely(t *testing.T) {
	t.Parallel()

	run := newFakeHost().run
	for name, args := range map[string][3]string{
		"a name that needs quoting": {"billet roots", "/dev/a", "/dev/b"},
		"a device outside /dev":     {"billet-roots", "/tmp/a", "/dev/b"},
		"one device for both":       {"billet-roots", "/dev/a", "/dev/a"},
	} {
		if _, err := New(args[0], args[1], args[2], run); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// A START ACTIVATES A POOL THAT IS THERE, AND NEVER MAKES ONE.
func TestActivateLoadsAnExistingPoolAndRefusesABlankDevice(t *testing.T) {
	t.Run("an existing pool's metadata", func(t *testing.T) {
		h := newFakeHost()
		withHeader(t, poolHeader())

		if err := testPool(t, h).Activate(t.Context()); err != nil {
			t.Fatalf("Activate: %v", err)
		}

		table := h.devices["billet-roots"]
		want := "0 209715200 thin-pool /dev/disk/by-partlabel/billet-thin-meta /dev/disk/by-partlabel/billet-thin-data 128 32768 1 error_if_no_space"
		if table != want {
			t.Errorf("loaded %q, want %q", table, want)
		}

		if strings.Contains(table, "skip_block_zeroing") {
			t.Error("the pool skips zeroing new blocks, which shows a guest an earlier job's data")
		}
	})

	t.Run("a blank metadata device", func(t *testing.T) {
		h := newFakeHost()
		withHeader(t, make([]byte, metadataHeaderBytes))

		err := testPool(t, h).Activate(t.Context())
		if err == nil || !strings.Contains(err.Error(), "never initialises") {
			t.Fatalf("Activate over a blank device = %v, want a refusal", err)
		}

		if strings.Contains(h.commands(), "dmsetup create") {
			t.Errorf("a start loaded a pool over a blank device, which formats it:\n%s", h.commands())
		}
	})

	t.Run("already active over its own devices", func(t *testing.T) {
		h := newFakeHost()
		h.devices["billet-roots"] = "0 1 thin-pool 259:5 259:6 128 32768 1 error_if_no_space"
		withHeader(t, poolHeader())
		withDeviceNumbers(t)

		if err := testPool(t, h).Activate(t.Context()); err != nil {
			t.Fatalf("Activate: %v", err)
		}

		if strings.Contains(h.commands(), "dmsetup create") {
			t.Errorf("an active pool was loaded again:\n%s", h.commands())
		}
	})

	// AN ACTIVE POOL OF THE NAME IS USED ONLY IF IT IS THIS ONE, LOADED AS BILLET LOADS IT.
	for name, table := range map[string]string{
		"over other devices":     "0 1 thin-pool 8:1 8:2 128 32768 1 error_if_no_space",
		"with its data swapped":  "0 1 thin-pool 259:6 259:5 128 32768 1 error_if_no_space",
		"not zeroing new blocks": "0 1 thin-pool 259:5 259:6 128 32768 2 skip_block_zeroing error_if_no_space",
		"queuing when full":      "0 1 thin-pool 259:5 259:6 128 32768 0",
	} {
		t.Run("active "+name, func(t *testing.T) {
			h := newFakeHost()
			h.devices["billet-roots"] = table
			withHeader(t, poolHeader())
			withDeviceNumbers(t)

			err := testPool(t, h).Activate(t.Context())
			if err == nil {
				t.Fatalf("an active pool %s was accepted", name)
			}

			// ONLY A POOL OVER OTHER DEVICES IS ANOTHER'S, which a degraded node never
			// takes the word of; one loaded wrongly over this pool's devices is this one.
			if other := strings.Contains(table, "8:1") || strings.Contains(table, "259:6 259:5"); other !=
				errors.Is(err, ErrOtherDevices) {
				t.Errorf("an active pool %s answered %v", name, err)
			}
		})
	}

	t.Run("a device of the name that is no pool", func(t *testing.T) {
		h := newFakeHost()
		h.devices["billet-roots"] = "0 1 linear /dev/sda 0"

		if err := testPool(t, h).Activate(t.Context()); err == nil {
			t.Fatal("a device of the pool's name that is no thin pool was accepted")
		}
	})
}

// A FORMAT ERASES ONLY A DEVICE WITH NO POOL ON IT.
func TestFormatRefusesADeviceThatHoldsAPool(t *testing.T) {
	h := newFakeHost()
	withHeader(t, poolHeader())

	zero := zeroHeader
	zeroed := false
	zeroHeader = func(string) error { zeroed = true; return nil }
	t.Cleanup(func() { zeroHeader = zero })

	if err := testPool(t, h).Format(t.Context()); err == nil {
		t.Fatal("a metadata device holding a pool was formatted")
	}

	if zeroed {
		t.Error("the refusal came after the header was zeroed")
	}

	withHeader(t, make([]byte, metadataHeaderBytes))

	if err := testPool(t, h).Format(t.Context()); err != nil {
		t.Fatalf("Format of a blank device: %v", err)
	}

	if !zeroed || h.devices["billet-roots"] == "" {
		t.Error("a blank device was not zeroed and loaded")
	}
}

func TestAVolumeIsMadeOverItsOriginAndAFailedDeviceGivesItsIDBack(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	p := testPool(t, h)

	if err := p.CreateVolume(t.Context(), 7, "billet-root-abc", "/dev/rbd3", 41943040); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}

	if got := h.devices["billet-root-abc"]; got != "0 41943040 thin /dev/mapper/billet-roots 7 /dev/rbd3" {
		t.Errorf("volume table %q", got)
	}

	h.fail["dmsetup create"] = errors.New("device-mapper: reload ioctl failed: Invalid argument")
	before := len(h.calls)

	if err := p.CreateVolume(t.Context(), 8, "billet-root-def", "/dev/rbd3", 41943040); err == nil {
		t.Fatal("a volume whose device could not be made was reported made")
	}

	if !strings.Contains(strings.Join(h.calls[len(h.calls)-1], " "), "delete 8") || len(h.calls) != before+3 {
		t.Errorf("the thin id of a volume never made was not deleted:\n%s", h.commands())
	}
}

func TestRemovingAVolumeIsIdempotent(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	p := testPool(t, h)
	h.devices["billet-root-abc"] = "0 1 thin /dev/mapper/billet-roots 7 /dev/rbd3"

	for range 2 {
		if err := p.RemoveVolume(t.Context(), 7, "billet-root-abc"); err != nil {
			t.Fatalf("RemoveVolume: %v", err)
		}
	}

	h.fail["dmsetup message"] = errors.New("device-mapper: message ioctl failed: No data available")
	if err := p.RemoveVolume(t.Context(), 7, "billet-root-abc"); err != nil {
		t.Errorf("an id the pool no longer has was not done: %v", err)
	}

	h.fail["dmsetup message"] = errors.New("device-mapper: message ioctl failed: Input/output error")
	if err := p.RemoveVolume(t.Context(), 7, "billet-root-abc"); err == nil {
		t.Error("a deletion the pool refused for another reason was reported done")
	}

	if err := p.RemoveVolume(t.Context(), 7, "billet-roots"); err == nil {
		t.Error("removing the pool's own device as a volume was accepted")
	}
}

func TestParseStatus(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		line      string
		want      Status
		malformed bool
	}{
		"healthy": {line: "0 209715200 thin-pool 3 120/65536 4000/1638400 - rw no_discard_passdown error_if_no_space - 1024",
			want: Status{MetadataUsed: 120, MetadataTotal: 65536, DataUsed: 4000, DataTotal: 1638400}},
		"out of data space": {line: "0 1 thin-pool 3 120/65536 1638400/1638400 - out_of_data_space discard_passdown error_if_no_space - 1024",
			want: Status{MetadataUsed: 120, MetadataTotal: 65536, DataUsed: 1638400, DataTotal: 1638400, OutOfSpace: true}},
		"read-only and needing a check": {line: "0 1 thin-pool 3 65536/65536 10/20 - ro discard_passdown error_if_no_space needs_check 1024",
			want: Status{MetadataUsed: 65536, MetadataTotal: 65536, DataUsed: 10, DataTotal: 20, OutOfSpace: true, ReadOnly: true, NeedsCheck: true}},
		"failed":        {line: "0 1 thin-pool Fail", want: Status{Failed: true, OutOfSpace: true, ReadOnly: true, NeedsCheck: true}},
		"not a pool":    {line: "0 1 linear 8:0 0", malformed: true},
		"short":         {line: "0 1 thin-pool 3 1/2", malformed: true},
		"used past all": {line: "0 1 thin-pool 3 3/2 1/2 - rw x y - 1", malformed: true},
		"odd mode":      {line: "0 1 thin-pool 3 1/2 1/2 - maybe x y - 1", malformed: true},
	} {
		got, err := ParseStatus(tc.line)
		if tc.malformed {
			if err == nil {
				t.Errorf("%s: parsed %q as %+v", name, tc.line, got)
			}

			continue
		}

		if err != nil || got != tc.want {
			t.Errorf("%s: ParseStatus = %+v, %v; want %+v", name, got, err, tc.want)
		}
	}

	if f := (Status{DataUsed: 1, DataTotal: 4}).DataFill(); f != 0.25 {
		t.Errorf("DataFill = %v, want 0.25", f)
	}

	if f := (Status{}).MetadataFill(); f != 1 {
		t.Errorf("a pool reporting no size reads %v full, want full", f)
	}
}

// THE REGISTRY RECORDS BEFORE A VOLUME IS MADE, HANDS OUT AN ID ONCE, AND SURVIVES A
// RESTART.
func TestTheRegistryRecordsAndNeverReusesAnID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.Reserve("billet-root-a", "origin-1"); err == nil {
		t.Error("a volume was reserved over an origin not recorded")
	}

	for _, o := range []Origin{{Name: "origin-1", Generation: "ubuntu@g1"}, {Name: "origin-2", Generation: "ubuntu@g2"}} {
		if err := r.RecordOrigin(o.Name, o.Generation); err != nil {
			t.Fatal(err)
		}
	}

	a, err := r.Reserve("billet-root-a", "origin-1")
	if err != nil || a.ID != 1 {
		t.Fatalf("Reserve = %+v, %v", a, err)
	}

	again, err := r.Reserve("billet-root-a", "origin-1")
	if err != nil || again != a {
		t.Errorf("a retried reserve made %+v, %v; want the same volume %+v", again, err, a)
	}

	if _, err := r.Reserve("billet-root-a", "origin-2"); err == nil {
		t.Error("a name reserved over another origin was accepted")
	}

	if err := r.Forget("billet-root-a"); err != nil {
		t.Fatal(err)
	}

	b, err := r.Reserve("billet-root-b", "origin-1")
	if err != nil || b.ID != 2 {
		t.Errorf("after a forget the next id was %+v, %v; want 2, never 1 again", b, err)
	}

	reopened, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if vols := reopened.Volumes(); len(vols) != 1 || vols[0] != b {
		t.Errorf("after a restart the registry holds %+v, want only %+v", vols, b)
	}

	c, err := reopened.Reserve("billet-root-c", "origin-2")
	if err != nil || c.ID != 3 {
		t.Errorf("after a restart the next id was %+v, %v; want 3", c, err)
	}
}

func TestAnUnreadableRegistryIsRefused(t *testing.T) {
	t.Parallel()

	for name, contents := range map[string]string{
		"not JSON":                "{",
		"an empty object":         "{}",
		"null":                    "null",
		"no volume list":          `{"next_id":3,"origins":[]}`,
		"no origin list":          `{"next_id":3,"volumes":[]}`,
		"a zero next id":          `{"next_id":0,"volumes":[],"origins":[]}`,
		"a next id past 24 bits":  `{"next_id":16777217,"volumes":[],"origins":[]}`,
		"an id past next id":      `{"next_id":2,"volumes":[{"name":"x","id":5,"origin":"o"}],"origins":[{"name":"o","generation":"g"}]}`,
		"a volume with no id":     `{"next_id":9,"volumes":[{"name":"x","origin":"o"}],"origins":[{"name":"o","generation":"g"}]}`,
		"a thin id twice":         `{"next_id":9,"volumes":[{"name":"x","id":5,"origin":"o"},{"name":"y","id":5,"origin":"o"}],"origins":[{"name":"o","generation":"g"}]}`,
		"a volume over no origin": `{"next_id":9,"volumes":[{"name":"x","id":5,"origin":"o"}],"origins":[]}`,
		"a volume recorded twice": `{"next_id":9,"volumes":[{"name":"x","id":5,"origin":"o"},{"name":"x","id":6,"origin":"o"}],"origins":[{"name":"o","generation":"g"}]}`,
		"a generation twice":      `{"next_id":9,"volumes":[],"origins":[{"name":"o","generation":"g"},{"name":"p","generation":"g"}]}`,
		"an origin twice":         `{"next_id":9,"volumes":[],"origins":[{"name":"o","generation":"g"},{"name":"o","generation":"h"}]}`,
		"an unnamed origin":       `{"next_id":9,"volumes":[],"origins":[{"name":"","generation":"g"}]}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, registryFile), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := OpenRegistry(dir); err == nil {
			t.Errorf("%s: a registry billet cannot trust was opened", name)
		}
	}
}

// A THIN ID IS 24 BITS, AND THE REGISTRY STOPS AT THE LAST ONE dm-thin ACCEPTS.
func TestTheRegistryStopsAtTheLastThinID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, registryFile),
		[]byte(`{"next_id":16777215,"volumes":[],"origins":[{"name":"o","generation":"g"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	last, err := r.Reserve("billet-root-last", "o")
	if err != nil || last.ID != maxThinID {
		t.Fatalf("the last id was %+v, %v; want %d", last, err, maxThinID)
	}

	if v, err := r.Reserve("billet-root-past", "o"); err == nil {
		t.Errorf("an id past 24 bits was handed out: %+v", v)
	}
}

// AN ORIGIN IS RECORDED ONCE PER GENERATION, FOUND BY ITS GENERATION, AND FORGOTTEN
// ONLY WHEN NO VOLUME READS IT; THE RECORD SURVIVES A RESTART.
func TestTheRegistryRecordsOriginsAndKeepsTheOnesVolumesRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOrigin("origin-1", "ubuntu@g1"); err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOrigin("origin-1", "ubuntu@g1"); err != nil {
		t.Errorf("recording an origin again: %v", err)
	}

	for _, o := range []Origin{{Name: "origin-2", Generation: "ubuntu@g1"}, {Name: "origin-1", Generation: "ubuntu@g2"}} {
		if err := r.RecordOrigin(o.Name, o.Generation); err == nil {
			t.Errorf("origin %+v was recorded beside origin-1 of ubuntu@g1", o)
		}
	}

	if name, ok := r.OriginFor("ubuntu@g1"); !ok || name != "origin-1" {
		t.Errorf("OriginFor answered %q, %v", name, ok)
	}

	if _, ok := r.OriginFor("ubuntu@g2"); ok {
		t.Error("an unrecorded generation has an origin")
	}

	if _, err := r.Reserve("billet-root-a", "origin-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.ForgetOrigin("origin-1"); err == nil {
		t.Error("an origin a volume reads was forgotten")
	}

	reopened, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := reopened.Origins(); len(got) != 1 || got[0] != (Origin{Name: "origin-1", Generation: "ubuntu@g1"}) {
		t.Errorf("after a restart the origins are %+v", got)
	}

	if err := reopened.Forget("billet-root-a"); err != nil {
		t.Fatal(err)
	}

	if got := reopened.Origins(); len(got) != 1 {
		t.Errorf("forgetting a volume changed the origins to %+v", got)
	}

	if err := reopened.ForgetOrigin("origin-1"); err != nil {
		t.Fatal(err)
	}

	if err := reopened.ForgetOrigin("origin-1"); err != nil {
		t.Errorf("forgetting a forgotten origin: %v", err)
	}

	if got := reopened.Origins(); len(got) != 0 {
		t.Errorf("after forgetting it the origins are %+v", got)
	}
}

// A REMOVAL TOUCHES ONLY A DEVICE ITS TABLE PROVES THIS POOL'S THIN ID: another
// device of the name, another id or another pool's volume is refused and left.
func TestRemovingAVolumeRefusesADeviceThatIsNotIt(t *testing.T) {
	t.Parallel()

	for name, table := range map[string]string{
		"another thin id":      "0 2048 thin 252:0 8 7:7",
		"another pool's":       "0 2048 thin 252:9 7 7:7",
		"not a thin device":    "0 2048 linear 7:7 0",
		"a table of two lines": "0 2048 thin 252:0 7 7:7\n2048 2048 linear 7:7 0",
	} {
		h := newFakeHost()
		h.devices["billet-root-a"] = table

		if err := testPool(t, h).RemoveVolume(t.Context(), 7, "billet-root-a"); err == nil {
			t.Errorf("a device that is %s was removed", name)
		}

		if _, ok := h.devices["billet-root-a"]; !ok || strings.Contains(h.commands(), "dmsetup remove") ||
			strings.Contains(h.commands(), "delete 7") {
			t.Errorf("a device that is %s was touched:\n%s", name, h.commands())
		}
	}
}

// A CHANGE IS BELIEVED ONLY WHILE THE POOL STAYS HEALTHY AFTER IT: a delete or a
// create that answered success on a pool that went read-only is an error.
func TestAChangeOnAPoolThatWentReadOnlyIsAnError(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"read-only":   "0 2097152 thin-pool 1 10/4096 0/16384 - ro discard_passdown error_if_no_space - 1024",
		"needs check": "0 2097152 thin-pool 1 10/4096 0/16384 - rw discard_passdown error_if_no_space needs_check 1024",
		"failed":      "0 2097152 thin-pool Fail",
	} {
		h := newFakeHost()
		h.status = status
		pool := testPool(t, h)

		if err := pool.CreateVolume(t.Context(), 7, "billet-root-a", "/dev/rbd0", 2048); err == nil {
			t.Errorf("a volume made on a pool %s was answered", name)
		}

		if err := pool.RemoveVolume(t.Context(), 7, "billet-root-a"); err == nil {
			t.Errorf("a volume removed from a pool %s was answered", name)
		}
	}
}

// A POOL OUT OF DATA SPACE STILL COMMITS METADATA, so a removal there is done and
// its record may go: a teardown is not held for space it is itself freeing.
func TestARemovalOnAPoolOutOfDataSpaceIsDone(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	h.status = "0 2097152 thin-pool 1 10/4096 16384/16384 - out_of_data_space discard_passdown error_if_no_space - 1024"
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd0"

	if err := testPool(t, h).RemoveVolume(t.Context(), 7, "billet-root-a"); err != nil {
		t.Errorf("a removal on a pool out of data space: %v", err)
	}
}

// AN OBSERVATION COMMITS NOTHING: it reads with --noflush, where a judgement of a
// change reads after the commit.
func TestAnObservationReadsWithoutCommitting(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	pool := testPool(t, h)

	if _, err := pool.Observe(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Status(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := h.commands()
	if !strings.Contains(got, "dmsetup status --noflush billet-roots") || !strings.Contains(got, "dmsetup status billet-roots") {
		t.Errorf("the reads were\n%s", got)
	}
}

// A LOST-WRITES MARK IS DURABLE, MARKS EVERY VOLUME ONCE, AND GOES WITH ITS VOLUME.
func TestTheRegistryMarksLostWritesDurably(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOrigin("o", "g"); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"billet-root-a", "billet-root-b"} {
		if _, err := r.Reserve(name, "o"); err != nil {
			t.Fatal(err)
		}
	}

	if n, err := r.MarkLostWrites(); err != nil || n != 2 {
		t.Fatalf("MarkLostWrites marked %d, %v", n, err)
	}

	// READ BACK BEFORE ANY OTHER WRITE, so the marks are the mark's own write.
	if marked, err := OpenRegistry(dir); err != nil {
		t.Fatal(err)
	} else {
		for _, v := range marked.Volumes() {
			if !v.LostWrites {
				t.Errorf("%s is not marked on disk", v.Name)
			}
		}
	}

	if n, err := r.MarkLostWrites(); err != nil || n != 0 {
		t.Errorf("a second mark marked %d, %v", n, err)
	}

	if err := r.Forget("billet-root-a"); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	vols := reopened.Volumes()
	if len(vols) != 1 || vols[0].Name != "billet-root-b" || !vols[0].LostWrites {
		t.Errorf("after a forget and a restart the volumes are %+v", vols)
	}
}

// A VOLUME'S BLOCKS ARE DISCARDED A CHUNK AT A TIME, ONLY ON PROOF THE DEVICE IS IT,
// this pool's thin id by its table, as its removal is, and held open by nobody; an
// absent device is done, and a table or an open count that cannot be read discards
// nothing.
func TestDiscardingAVolumesBlocksNeedsItsTable(t *testing.T) {
	t.Parallel()

	const volume = "0 20971520 thin /dev/mapper/billet-roots 7 /dev/rbd3" // 10 GiB

	h := newFakeHost()
	h.devices["billet-root-a"] = volume
	p := testPool(t, h)

	var trims []string

	for offset, done := int64(0), false; !done; {
		next, finished, err := p.DiscardFrom(t.Context(), 7, "billet-root-a", offset, nil)
		if err != nil {
			t.Fatal(err)
		}

		trims = append(trims, fmt.Sprintf("%d-%d", offset, next))
		offset, done = next, finished
	}

	if strings.Join(trims, " ") != "0-4294967296 4294967296-8589934592 8589934592-10737418240" {
		t.Errorf("a 10 GiB volume was discarded as %v", trims)
	}

	if !strings.Contains(h.commands(), "blkdiscard --offset 8589934592 --length 2147483648 /dev/mapper/billet-root-a") {
		t.Errorf("the last chunk was not cut to the volume's end:\n%s", h.commands())
	}

	if _, ok := h.devices["billet-root-a"]; !ok {
		t.Error("a discard of the volume's blocks removed it")
	}

	for name, table := range map[string]string{
		"another thin id":   "0 2048 thin 252:0 8 7:7",
		"another pool's":    "0 2048 thin 252:9 7 7:7",
		"not a thin device": "0 2048 linear 7:7 0",
	} {
		h := newFakeHost()
		h.devices["billet-root-a"] = table

		if _, _, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err == nil ||
			strings.Contains(h.commands(), "blkdiscard") {
			t.Errorf("a device that is %s was discarded (%v):\n%s", name, err, h.commands())
		}
	}

	for name, open := range map[string]string{"held open": "1", "of a count unread": "?"} {
		h := newFakeHost()
		h.devices["billet-root-a"] = volume
		h.open = map[string]string{"billet-root-a": open}

		if _, done, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err == nil || done ||
			strings.Contains(h.commands(), "blkdiscard") {
			t.Errorf("a device %s was discarded (%v, %v):\n%s", name, done, err, h.commands())
		}
	}

	h = newFakeHost()
	h.devices["billet-root-a"] = volume
	h.fail["dmsetup info open"] = errors.New("device-mapper: info ioctl failed: Permission denied")

	if _, _, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err == nil ||
		strings.Contains(h.commands(), "blkdiscard") {
		t.Errorf("a device whose open count could not be read answered %v:\n%s", err, h.commands())
	}

	h = newFakeHost()
	if _, done, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err != nil || !done ||
		strings.Contains(h.commands(), "blkdiscard") {
		t.Errorf("an absent device answered %v, %v:\n%s", done, err, h.commands())
	}

	h = newFakeHost()
	h.devices["billet-root-a"] = volume
	h.fail["dmsetup table"] = errors.New("device-mapper: table ioctl failed: Permission denied")

	if _, _, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err == nil ||
		strings.Contains(h.commands(), "blkdiscard") {
		t.Errorf("a table that could not be read answered %v:\n%s", err, h.commands())
	}

	for _, offset := range []int64{-512, 7} {
		if _, _, err := testPool(t, newFakeHost()).DiscardFrom(t.Context(), 7, "billet-root-a", offset, nil); err == nil {
			t.Errorf("an offset of %d was accepted", offset)
		}
	}

	if _, _, err := testPool(t, newFakeHost()).DiscardFrom(t.Context(), 7, "billet-roots", 0, nil); err == nil {
		t.Error("discarding the pool's own device as a volume was accepted")
	}
}

// A DISCARD'S MARK IS DURABLE, IN A FILE OF ITS OWN, AND CHANGES ONLY ITS VOLUME;
// marking again, or a name not recorded, is done; and the volume file an older node
// rewrites carries none of it, so a rewrite drops no mark.
func TestTheRegistryMarksADiscardDurably(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOrigin("o", "g"); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"billet-root-a", "billet-root-b"} {
		if _, err := r.Reserve(name, "o"); err != nil {
			t.Fatal(err)
		}
	}

	for range 2 {
		if err := r.MarkDiscarded("billet-root-a"); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.MarkDiscarded("billet-root-c"); err != nil {
		t.Errorf("a name not recorded answered %v", err)
	}

	reopened, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	a, okA := reopened.Lookup("billet-root-a")
	b, okB := reopened.Lookup("billet-root-b")

	if !okA || !a.Discarded || !okB || b.Discarded || len(reopened.Volumes()) != 2 {
		t.Errorf("after a restart the volumes are %+v", reopened.Volumes())
	}

	// AN OLDER NODE'S REWRITE of the volume file, as it decoded it: the mark stays.
	volumes, err := os.ReadFile(filepath.Join(dir, registryFile))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(volumes), "discard") {
		t.Errorf("the volume file carries the mark:\n%s", volumes)
	}

	if err := os.WriteFile(filepath.Join(dir, registryFile), volumes, 0o600); err != nil {
		t.Fatal(err)
	}

	if again, err := OpenRegistry(dir); err != nil {
		t.Fatal(err)
	} else if v, _ := again.Lookup("billet-root-a"); !v.Discarded {
		t.Error("a rewrite of the volume file dropped the mark")
	}

	// A RECORD OF DISCARDS THAT CANNOT BE READ IS AN ERROR, never none.
	if err := os.WriteFile(filepath.Join(dir, discardedFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(dir); err == nil {
		t.Error("a record of discards with no ids was read as none")
	}
}

// A RECORD OF DISCARDS THE REGISTRY COULD NOT HAVE HANDED OUT IS REFUSED: one with no
// registry beside it, or naming an id past the registry's next, as a registry restored
// from before it would leave, would mark the next volume given that id.
func TestTheRecordOfDiscardsIsRefusedWhereTheRegistryDidNotHandItsIDsOut(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, discardedFile), []byte(`{"ids":[1]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(dir); err == nil {
		t.Error("discards with no registry beside them were read")
	}

	if err := os.Remove(filepath.Join(dir, discardedFile)); err != nil {
		t.Fatal(err)
	}

	r := newRegistryWith(t, dir, "billet-root-a")

	if err := r.MarkDiscarded("billet-root-a"); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(dir); err != nil {
		t.Fatalf("a registry with its own discard was refused: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, discardedFile), []byte(`{"ids":[1,2]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(dir); err == nil || !strings.Contains(err.Error(), "has not handed out") {
		t.Errorf("a discard of an id not handed out answered %v", err)
	}
}

// newRegistryWith is a registry under dir holding one volume per name over one origin.
func newRegistryWith(t *testing.T, dir string, names ...string) *Registry {
	t.Helper()

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOrigin("o", "g"); err != nil {
		t.Fatal(err)
	}

	for _, name := range names {
		if _, err := r.Reserve(name, "o"); err != nil {
			t.Fatal(err)
		}
	}

	return r
}

// AN OPEN COUNT THAT READS 1 FOR A MOMENT, AS UDEV'S PROBE AFTER EACH CLOSE MAKES IT,
// IS WAITED OUT: the chunk is discarded once it reads 0.
func TestADiscardWaitsOutAMomentaryOpen(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"
	h.openSeq = []string{"1", "1", "0"}

	if _, done, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err != nil || !done ||
		!strings.Contains(h.commands(), "blkdiscard") {
		t.Errorf("a momentary open answered %v, %v:\n%s", done, err, h.commands())
	}
}

// THE DISCARD IS ASKED OF THE DEVICE ITS NAME HAS NOW, by number, read after every
// other check and after the caller's judgement; a number that cannot be read discards
// nothing, and a refusing judgement discards nothing.
func TestADiscardIsAskedOfTheDeviceItsNameHasNow(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"

	var before string

	if _, _, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, func() error {
		before = h.commands()

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	after := strings.TrimPrefix(h.commands(), before)
	if !strings.Contains(before, "-o open billet-root-a") ||
		!strings.Contains(after, "dmsetup info -c --noheadings -o major,minor billet-root-a\nblkdiscard --offset 0 "+
			"--length 1048576 /dev/mapper/billet-root-a want 252:0") {
		t.Errorf("the judgement ran after\n%s\nand before\n%s", before, after)
	}

	h = newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"

	if _, _, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, func() error {
		return errors.New("the pool cannot be read")
	}); err == nil || strings.Contains(h.commands(), "blkdiscard") {
		t.Errorf("a refusing judgement answered %v:\n%s", err, h.commands())
	}

	h = newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"
	h.discardErr = errors.New("thinpool: /dev/mapper/billet-root-a opened device 252:9, not 252:0")

	if _, done, err := testPool(t, h).DiscardFrom(t.Context(), 7, "billet-root-a", 0, nil); err == nil || done {
		t.Errorf("a discard its device refused answered %v, %v", done, err)
	}
}

// AN ORIGIN'S STORE IS KEPT IN A FILE OF ITS OWN, so a node binary from before it that
// rewrites the registry whole drops none; a store of an origin no longer recorded is
// dropped at the next write.
func TestAnOriginsStoreOutlivesAnOlderWriter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	r, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.RecordOriginIn("origin-1", "ubuntu@g1", "ceph:aaaa/billet-cache"); err != nil {
		t.Fatal(err)
	}

	volumes, err := os.ReadFile(filepath.Join(dir, registryFile))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(volumes), "ceph:") {
		t.Errorf("the registry carries the store:\n%s", volumes)
	}

	// AN OLDER NODE'S REWRITE, as it decoded the registry.
	if err := os.WriteFile(filepath.Join(dir, registryFile), volumes, 0o600); err != nil {
		t.Fatal(err)
	}

	again, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if origins := again.Origins(); len(origins) != 1 || origins[0].Store != "ceph:aaaa/billet-cache" {
		t.Fatalf("after a rewrite the origins are %+v", origins)
	}

	if err := again.ForgetOrigin("origin-1"); err != nil {
		t.Fatal(err)
	}

	if err := again.RecordOriginIn("origin-2", "ubuntu@g2", "ceph:aaaa/billet-cache"); err != nil {
		t.Fatal(err)
	}

	stores, err := os.ReadFile(filepath.Join(dir, originStoresFile))
	if err != nil || strings.Contains(string(stores), "origin-1") {
		t.Errorf("the forgotten origin's store stayed: %s, %v", stores, err)
	}

	// A RECORD THAT CANNOT BE READ IS AN ERROR, never none; and so is a registry that
	// is a link.
	if err := os.WriteFile(filepath.Join(dir, originStoresFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(dir); err == nil {
		t.Error("a record of origins' stores with none was read")
	}

	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, registryFile), filepath.Join(linked, registryFile)); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenRegistry(linked); err == nil {
		t.Error("a registry that is a link was read")
	}
}

// A JUDGED REMOVAL RUNS ITS JUDGEMENT ONCE THE DEVICE IS GONE AND RIGHT BEFORE THE ID IS
// DELETED; a judgement that refuses deletes nothing.
func TestARemovalsJudgementComesRightBeforeTheID(t *testing.T) {
	t.Parallel()

	h := newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"

	var at string

	if err := testPool(t, h).RemoveVolumeJudged(t.Context(), 7, "billet-root-a", func() error {
		at = h.commands()

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if !strings.HasSuffix(at, "dmsetup remove --retry billet-root-a") ||
		!strings.Contains(strings.TrimPrefix(h.commands(), at), "delete 7") {
		t.Errorf("the judgement ran after\n%s", at)
	}

	h = newFakeHost()
	h.devices["billet-root-a"] = "0 2048 thin /dev/mapper/billet-roots 7 /dev/rbd3"

	if err := testPool(t, h).RemoveVolumeJudged(t.Context(), 7, "billet-root-a", func() error {
		return errors.New("the pool cannot be read")
	}); err == nil || strings.Contains(h.commands(), "delete 7") {
		t.Errorf("a refusing judgement answered %v:\n%s", err, h.commands())
	}
}
