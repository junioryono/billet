package thinpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// exitErr is a command that exited with a status, as exec.ExitError reports it.
type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// machine is a host's block devices as sysfs, /dev and proc show them, and what
// blkid finds on each.
type machine struct {
	t     *testing.T
	sys   string
	proc  string
	dev   string
	blkid map[string]string // kernel name -> blkid's export output; absent exits 2
	fail  map[string]error  // kernel name -> blkid's failure
	// numbers is each device node's number by kernel name, as stat reads it; a
	// node is the kernel's device only when this agrees with sysfs.
	numbers map[string]string
	mount   []string // major:minor of each mounted device
	swap    []string // kernel names used as swap
	minor   int
	size    int64 // what blockdev answers for a drive's size
	ran     []string
	// unreadable makes blkid's probe fail to read a device, as it answers one with
	// an I/O error: exit 2 and silence but for its log; nolog drops the log.
	unreadable map[string]bool
	nolog      map[string]bool
	// unopened is a device blkid could not open: its log starts and no probe ends.
	unopened map[string]bool
}

func newMachine(t *testing.T) *machine {
	t.Helper()

	// THE ROOT BY ITS RESOLVED PATH: the proofs resolve every link, and macOS's
	// temporary directory is under /var, a link to /private/var, so a machine rooted at
	// the unresolved path would refuse its own devices as outside its /dev (#1499).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	m := &machine{t: t, sys: filepath.Join(root, "sys"), proc: filepath.Join(root, "proc"),
		dev: filepath.Join(root, "dev"), blkid: map[string]string{}, fail: map[string]error{},
		numbers: map[string]string{}, unreadable: map[string]bool{}, nolog: map[string]bool{},
		unopened: map[string]bool{}}

	for _, dir := range []string{filepath.Join(m.sys, "class", "block"), filepath.Join(m.sys, "devices"),
		filepath.Join(m.proc, "self"), m.dev} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return m
}

// disk adds a whole drive and its partitions, linked as the kernel links them.
func (m *machine) disk(name string, parts ...string) {
	m.t.Helper()

	m.device(filepath.Join(m.sys, "devices", name), name, false)
	for _, p := range parts {
		m.addPart(name, p)
	}
}

// addPart adds a partition to a drive already on the machine.
func (m *machine) addPart(disk, part string) {
	m.t.Helper()

	m.device(filepath.Join(m.sys, "devices", disk, part), part, true)
}

func (m *machine) device(dir, name string, partition bool) {
	m.t.Helper()

	m.minor++
	if err := os.MkdirAll(filepath.Join(dir, "holders"), 0o755); err != nil {
		m.t.Fatal(err)
	}

	number := fmt.Sprintf("259:%d", m.minor)
	files := map[string]string{"dev": number, "size": "1024"}
	if partition {
		files["partition"] = "1"
	} else {
		files["diskseq"] = strconv.Itoa(100 + m.minor)
	}

	for file, value := range files {
		m.write(filepath.Join(dir, file), value)
	}

	if err := os.Symlink(dir, filepath.Join(m.sys, "class", "block", name)); err != nil {
		m.t.Fatal(err)
	}

	// A NODE AS LARGE AS SYSFS SAYS, so it reads at both ends.
	node := filepath.Join(m.dev, name)
	m.write(node, "")
	if err := os.Truncate(node, 1024*512); err != nil {
		m.t.Fatal(err)
	}

	m.numbers[name] = number
}

func (m *machine) write(file, value string) {
	m.t.Helper()

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(value+"\n"), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// label gives a partition the label blkid reads, and what else it finds there.
func (m *machine) label(part, label, more string) {
	m.blkid[part] = "PART_ENTRY_NAME=" + label + "\n" + more
}

// hold makes holder (a device-mapper target named dmName) hold name.
func (m *machine) hold(name, holder, dmName string) {
	m.t.Helper()

	if err := os.MkdirAll(filepath.Join(m.sys, "class", "block", name, "holders", holder), 0o755); err != nil {
		m.t.Fatal(err)
	}

	dir := filepath.Join(m.sys, "devices", "virtual", holder)
	m.write(filepath.Join(dir, "dm", "name"), dmName)

	if _, err := os.Lstat(filepath.Join(m.sys, "class", "block", holder)); err != nil {
		if err := os.Symlink(dir, filepath.Join(m.sys, "class", "block", holder)); err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *machine) number(name string) string { return m.numbers[name] }

func (m *machine) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	m.ran = append(m.ran, bin+" "+strings.Join(args, " "))

	switch bin {
	case "blockdev":
		return []byte(strconv.FormatInt(m.size, 10) + "\n"), nil
	case "udevadm":
		return nil, nil
	case "parted":
		// A GPT of two labelled partitions, and udev's links to them unless another
		// drive's partition already holds the label.
		disk := filepath.Base(args[1])
		for i, label := range []string{MetadataLabel, DataLabel} {
			part := disk + "p" + strconv.Itoa(i+1)
			m.addPart(disk, part)
			m.label(part, label, "")

			link := filepath.Join(m.dev, "by-partlabel", label)
			if _, err := os.Lstat(link); err == nil {
				continue
			}

			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				return nil, err
			}

			if err := os.Symlink(filepath.Join(m.dev, part), link); err != nil {
				return nil, err
			}
		}

		return nil, nil
	case "sh":
		if len(args) != 4 || args[1] != blkidScript {
			return nil, fmt.Errorf("unexpected sh %v", args)
		}
	default:
		return nil, fmt.Errorf("unexpected %s", bin)
	}

	// blkid with its probe log, as libblkid writes one: a failed read where the
	// machine says, and otherwise the loop's ordinary ending.
	name := filepath.Base(args[len(args)-1])
	if err := m.fail[name]; err != nil {
		return nil, err
	}

	log := "4242: libblkid:     INIT: library version: 2.39.3 [04-Dec-2023]\n" +
		"4242: libblkid: LOWPROBE: <-- leaving probing loop (failed=1) [PARTS idx=12]\n" +
		"4242: libblkid: LOWPROBE: <-- leaving probing loop (failed=1) [SUBLKS idx=78]\n"
	if m.unreadable[name] {
		log = "4242: libblkid: LOWPROBE: \tread failed: Input/output error\n" +
			"4242: libblkid: LOWPROBE: <-- leaving probing loop (failed=-25) [SUBLKS idx=1]\n"
	}
	if m.unopened[name] {
		log = "4242: libblkid:     INIT: library version: 2.39.3 [04-Dec-2023]\n"
	}
	if m.nolog[name] {
		log = ""
	}

	out, ok := m.blkid[name]
	if !ok || m.unreadable[name] || m.unopened[name] {
		return []byte(log), fmt.Errorf("blkid: %w", exitErr(2))
	}

	return []byte(log + out), nil
}

// install points the package at the machine's tables. Not parallel: the roots are
// the package's.
func (m *machine) install() {
	m.t.Helper()

	var mountinfo strings.Builder
	for i, n := range m.mount {
		fmt.Fprintf(&mountinfo, "%d 1 %s / /mnt%d rw - ext4 /dev/x rw\n", i+30, n, i)
	}

	swaps := "Filename Type Size Used Priority\n"
	for _, s := range m.swap {
		swaps += filepath.Join(m.dev, s) + " partition 1 0 -2\n"
	}

	m.write(filepath.Join(m.proc, "self", "mountinfo"), mountinfo.String())
	m.write(filepath.Join(m.proc, "swaps"), swaps)

	sys, proc, dev, links, number := sysfsRoot, procRoot, devRoot, byPartLabel, deviceNumber
	sysfsRoot, procRoot, devRoot, byPartLabel = m.sys, m.proc, m.dev, filepath.Join(m.dev, "by-partlabel")
	deviceNumber = func(path string) (string, error) {
		if _, err := os.Stat(path); err != nil {
			return "", err
		}

		n, ok := m.numbers[filepath.Base(path)]
		if !ok || filepath.Dir(path) != m.dev {
			return "", fmt.Errorf("%s is not a block device", path)
		}

		return n, nil
	}
	m.t.Cleanup(func() { sysfsRoot, procRoot, devRoot, byPartLabel, deviceNumber = sys, proc, dev, links, number })
}

// pool is a pool over the machine's nvme1n1p1 and nvme1n1p2, its metadata named
// through a by-partlabel link as a configuration names it.
func (m *machine) pool() *Pool {
	m.t.Helper()

	link := filepath.Join(m.dev, "by-partlabel", MetadataLabel)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(m.dev, "nvme1n1p1"), link); err != nil {
		m.t.Fatal(err)
	}

	// BUILT DIRECTLY, since New requires paths under /dev and these are a test's.
	return &Pool{Name: "billet-roots", Metadata: link, Data: filepath.Join(m.dev, "nvme1n1p2"), run: m.run}
}

// dedicatedDrive is a drive as `thin-pool init` leaves it and an active pool holds
// it, beside a system drive with a mounted filesystem.
func dedicatedDrive(t *testing.T) *machine {
	t.Helper()

	m := newMachine(t)
	m.disk("nvme0n1", "nvme0n1p1", "nvme0n1p2")
	m.disk("nvme1n1", "nvme1n1p1", "nvme1n1p2")
	m.blkid["nvme1n1"] = "DEVNAME=/dev/nvme1n1\nPTTYPE=gpt\n"
	m.label("nvme1n1p1", MetadataLabel, "")
	m.label("nvme1n1p2", DataLabel, "TYPE=ext4\n")
	m.hold("nvme1n1p1", "dm-0", "billet-roots")
	m.hold("nvme1n1p2", "dm-0", "billet-roots")
	m.blkid["nvme0n1p2"] = "TYPE=ext4\n"
	m.mount = []string{m.number("nvme0n1p2")}

	return m
}

// A DRIVE GIVEN OVER TO THE POOL IS PROVED DEDICATED, whatever the pool's own data
// partition happens to hold; the system drive beside it is not asked about.
func TestADriveGivenOverToThePoolIsDedicated(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	proved, err := ProveDedicated(t.Context(), m.run, m.pool())
	if err != nil {
		t.Fatalf("a dedicated drive was refused: %v", err)
	}

	want := Proved{Metadata: filepath.Join(m.dev, "nvme1n1p1"), Data: filepath.Join(m.dev, "nvme1n1p2"),
		DiskSeq: readFile(t, filepath.Join(m.sys, "devices", "nvme1n1", "diskseq"))}
	if proved != want {
		t.Errorf("ProveDedicated answered %+v, want the kernel paths and the drive's diskseq %+v", proved, want)
	}
}

// ANYTHING BUT WHAT INIT MAKES REFUSES THE DRIVE, AND SO DOES COULD NOT TELL.
func TestADriveThatIsNotThePoolsAloneIsRefused(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"a third partition beside the pool": func(m *machine) { m.addPart("nvme1n1", "nvme1n1p3") },
		"the metadata labelled otherwise":   func(m *machine) { m.label("nvme1n1p1", "spare", "") },
		"the data labelled otherwise":       func(m *machine) { m.label("nvme1n1p2", "osd-data", "TYPE=ceph_bluestore\n") },
		"a filesystem in the metadata":      func(m *machine) { m.label("nvme1n1p1", MetadataLabel, "TYPE=xfs\n") },
		"an LVM label on the drive":         func(m *machine) { m.blkid["nvme1n1"] = "TYPE=LVM2_member\n" },
		"the metadata held by another target": func(m *machine) {
			m.hold("nvme1n1p1", "dm-7", "vg0-lv")
		},
		"the data held by an array": func(m *machine) { m.hold("nvme1n1p2", "md127", "") },
		"the data mounted":          func(m *machine) { m.mount = append(m.mount, m.number("nvme1n1p2")) },
		"the metadata used as swap": func(m *machine) { m.swap = append(m.swap, "nvme1n1p1") },
		"the drive held whole":      func(m *machine) { m.hold("nvme1n1", "dm-8", "crypt") },
		"the drive an array": func(m *machine) {
			if err := os.MkdirAll(filepath.Join(m.sys, "devices", "nvme1n1", "slaves", "sda"), 0o755); err != nil {
				m.t.Fatal(err)
			}
		},
		"blkid failing on the drive": func(m *machine) { m.fail["nvme1n1"] = fmt.Errorf("blkid: %w", exitErr(4)) },
		// A NODE THE KERNEL DOES NOT BACK: blkid exits 2, silently, for a missing
		// node, which is not a blank device.
		"the drive's node gone": func(m *machine) {
			if err := os.Remove(filepath.Join(m.dev, "nvme1n1")); err != nil {
				m.t.Fatal(err)
			}
		},
		"the data's node another device": func(m *machine) { m.numbers["nvme1n1p2"] = "8:16" },
		// BLKID'S SILENCE FOR A READ THAT FAILED, which its probe log names.
		"the drive's probe failing to read":    func(m *machine) { m.unreadable["nvme1n1"] = true },
		"the metadata's probe failing to read": func(m *machine) { m.unreadable["nvme1n1p1"] = true },
		"blkid printing no probe log":          func(m *machine) { m.nolog["nvme1n1"] = true },
		"an OSD on the data":                   func(m *machine) { m.label("nvme1n1p2", DataLabel, "TYPE=ceph_bluestore\n") },
		"an LVM group on the data":             func(m *machine) { m.label("nvme1n1p2", DataLabel, "TYPE=LVM2_member\n") },
		"no diskseq":                           func(m *machine) { m.remove(filepath.Join(m.sys, "devices", "nvme1n1", "diskseq")) },
		// AN UNREADABLE PARTITION MARKER COULD BE A PARTITION, so the listing refuses.
		"a partition marker that cannot be read": func(m *machine) {
			dir := filepath.Join(m.sys, "devices", "nvme1n1", "nvme1n1p3")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				m.t.Fatal(err)
			}
			if err := os.Symlink("partition", filepath.Join(dir, "partition")); err != nil {
				m.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := dedicatedDrive(t)
			change(m)
			m.install()

			if _, err := ProveDedicated(t.Context(), m.run, m.pool()); err == nil {
				t.Errorf("a drive with %s was proved dedicated", name)
			}
		})
	}
}

// A DATA DEVICE ON ANOTHER DRIVE IS REFUSED, EVEN LABELLED: nothing in the metadata
// names its data, so only one drive holding both binds them.
func TestADataDeviceOnAnotherDriveIsRefused(t *testing.T) {
	m := dedicatedDrive(t)
	m.disk("sdb", "sdb1")
	m.label("sdb1", DataLabel, "")
	m.install()

	p := m.pool()
	p.Data = filepath.Join(m.dev, "sdb1")

	if _, err := ProveDedicated(t.Context(), m.run, p); err == nil {
		t.Error("a pool whose data is another drive's partition was proved dedicated")
	}
}

// WHOLE DRIVES ARE NOT WHAT INIT MAKES, AND A WHOLE DRIVE'S PARTITIONS WOULD GO
// UNASKED, so a pool on them is refused.
func TestAPoolOnWholeDrivesIsRefused(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme5n1")
	m.disk("nvme6n1", "nvme6n1p1")
	m.blkid["nvme6n1p1"] = "TYPE=ext4\n"
	m.mount = []string{m.number("nvme6n1p1")}
	m.install()

	p := &Pool{Name: "billet-roots", Metadata: filepath.Join(m.dev, "nvme5n1"), Data: filepath.Join(m.dev, "nvme6n1"),
		run: m.run}
	if _, err := ProveDedicated(t.Context(), m.run, p); err == nil {
		t.Error("a pool on whole drives was proved dedicated")
	}
}

// A PATH THAT IS NO BLOCK DEVICE IS REFUSED, WHATEVER ITS NAME: the kernel's name is
// read from the device's number, never from a basename.
func TestAPathThatIsNoBlockDeviceIsRefused(t *testing.T) {
	// A BLANK DRIVE OF THE NAME, holding nothing, which a proof by basename would prove
	// blank: the refusal can only be the impostor's own.
	m := newMachine(t)
	m.disk("nvme2n1")
	m.install()

	if _, err := ProveBlank(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1")); err != nil {
		t.Fatalf("the blank drive of the impostor's name was refused: %v", err)
	}

	impostor := filepath.Join(t.TempDir(), "nvme2n1")
	if err := os.WriteFile(impostor, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ProveBlank(t.Context(), m.run, impostor); err == nil ||
		!strings.Contains(err.Error(), "is not a block device") {
		t.Errorf("a regular file named like a blank drive answered %v", err)
	}
}

// AN INIT ACCEPTS ONLY A WHOLE DRIVE THAT HOLDS NOTHING.
func TestOnlyABlankWholeDriveIsProvedBlank(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.disk("nvme3n1", "nvme3n1p1")
	m.disk("nvme4n1", "nvme4n1p1")
	m.blkid["nvme3n1"] = "PTTYPE=gpt\n"
	m.label("nvme3n1p1", "spare", "")
	m.blkid["nvme4n1"] = "PTTYPE=gpt\n"
	m.blkid["nvme4n1p1"] = "TYPE=xfs\n"
	m.install()

	for device, blank := range map[string]bool{
		"nvme2n1":   true,
		"nvme3n1":   true,
		"nvme3n1p1": false,
		"nvme4n1":   false,
	} {
		name, err := ProveBlank(t.Context(), m.run, filepath.Join(m.dev, device))
		if blank && (err != nil || name != device) {
			t.Errorf("the blank drive %s was refused: %q, %v", device, name, err)
		}

		if !blank && err == nil {
			t.Errorf("%s was proved blank", device)
		}
	}
}

// A PREPARED DRIVE IS A BLANK WHOLE DRIVE GIVEN A GPT OF TWO LABELLED PARTITIONS; ITS
// ANSWER IS THE PARTITIONS BY KERNEL PATH AND THE LINKS, PROVED TO BE ITS OWN.
func TestPreparingADriveGivesItTwoLabelledPartitions(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.size = 4 << 40
	m.install()

	prepared, err := PrepareDrive(t.Context(), m.run, "nvme2n1")
	if err != nil {
		t.Fatalf("PrepareDrive: %v", err)
	}

	want := Prepared{
		Metadata: filepath.Join(m.dev, "nvme2n1p1"), Data: filepath.Join(m.dev, "nvme2n1p2"),
		MetadataLink: filepath.Join(m.dev, "by-partlabel", MetadataLabel),
		DataLink:     filepath.Join(m.dev, "by-partlabel", DataLabel),
		DiskSeq:      readFile(t, filepath.Join(m.sys, "devices", "nvme2n1", "diskseq")),
	}
	if prepared != want {
		t.Errorf("PrepareDrive answered %+v, want %+v", prepared, want)
	}

	// 1/256 of 4 TiB is past dm-thin's 16 GiB ceiling, so the metadata is 16 GiB.
	cmd := "parted --script " + filepath.Join(m.dev, "nvme2n1") +
		" mklabel gpt mkpart billet-thin-metadata 1MiB 16385MiB mkpart billet-thin-data 16385MiB 100%"
	if !strings.Contains(strings.Join(m.ran, "\n"), cmd) {
		t.Errorf("the drive was partitioned with\n%s\nnot\n%s", strings.Join(m.ran, "\n"), cmd)
	}
}

// A DRIVE THAT IS NOT BLANK IS NEVER PARTITIONED, NOR IS ONE TOO SMALL FOR A POOL.
func TestADriveThatIsNotBlankIsNeverPartitioned(t *testing.T) {
	for name, set := range map[string]func(*machine){
		"holding a filesystem": func(m *machine) { m.blkid["nvme2n1"] = "TYPE=xfs\n"; m.size = 1 << 40 },
		"mounted":              func(m *machine) { m.mount = []string{m.number("nvme2n1")}; m.size = 1 << 40 },
		"too small":            func(m *machine) { m.size = 512 << 20 },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.disk("nvme2n1")
			set(m)
			m.install()

			if _, err := PrepareDrive(t.Context(), m.run, "nvme2n1"); err == nil {
				t.Fatal("PrepareDrive answered")
			}

			if strings.Contains(strings.Join(m.ran, "\n"), "parted") {
				t.Errorf("a drive %s was partitioned", name)
			}
		})
	}
}

// A LABEL ANOTHER DRIVE ALREADY CARRIES IS REFUSED: udev's link would name that
// drive's partition, and a configuration naming it would point the node there.
func TestALabelAnotherDriveCarriesIsRefused(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.disk("nvme9n1", "nvme9n1p1")
	m.size = 1 << 40

	link := filepath.Join(m.dev, "by-partlabel", MetadataLabel)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(m.dev, "nvme9n1p1"), link); err != nil {
		t.Fatal(err)
	}
	m.install()

	if _, err := PrepareDrive(t.Context(), m.run, "nvme2n1"); err == nil {
		t.Error("a drive whose label another drive carries was answered")
	}
}

// exitStatus reads a wrapped exit status, and none from an error that has none.
func TestExitStatusReadsAWrappedExit(t *testing.T) {
	if got := exitStatus(fmt.Errorf("blkid: %w", exitErr(2))); got != 2 {
		t.Errorf("exitStatus = %d, want 2", got)
	}

	if got := exitStatus(errors.New("no exit here")); got != -1 {
		t.Errorf("exitStatus = %d, want -1", got)
	}
}

func (m *machine) remove(path string) {
	m.t.Helper()

	if err := os.Remove(path); err != nil {
		m.t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(b))
}

// A DRIVE ATTACHED AGAIN UNDER THE SAME NAME IS ANOTHER DRIVE: its diskseq is not the
// one read before, which SameAttachment refuses, and a prepare that saw it change
// before parted writes nothing.
func TestADriveAttachedAgainIsAnotherDrive(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.size = 1 << 40
	m.install()

	seq, err := DiskSeq("nvme2n1")
	if err != nil {
		t.Fatal(err)
	}

	if err := SameAttachment("nvme2n1", seq); err != nil {
		t.Errorf("the same attachment was refused: %v", err)
	}

	m.write(filepath.Join(m.sys, "devices", "nvme2n1", "diskseq"), "999")

	if err := SameAttachment("nvme2n1", seq); err == nil {
		t.Error("a drive attached again was taken for the one proved")
	}

	// THE PROOF READS blockdev AFTER IT; a drive attached again between them is
	// never partitioned.
	m.write(filepath.Join(m.sys, "devices", "nvme2n1", "diskseq"), seq)
	run := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin == "blockdev" {
			m.write(filepath.Join(m.sys, "devices", "nvme2n1", "diskseq"), "1000")
		}

		return m.run(ctx, bin, args...)
	}

	if _, err := PrepareDrive(t.Context(), run, "nvme2n1"); err == nil {
		t.Error("a drive attached again during its prepare was answered")
	}

	if strings.Contains(strings.Join(m.ran, "\n"), "parted") {
		t.Error("a drive attached again during its prepare was partitioned")
	}
}

// A DRIVE WHOSE PROBE FAILED TO READ IS NEVER BLANK, though blkid says nothing: an
// init would otherwise erase what it could not read.
func TestADriveWhoseProbeFailedIsNotBlank(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.unreadable["nvme2n1"] = true
	m.install()

	if _, err := ProveBlank(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1")); err == nil ||
		!strings.Contains(err.Error(), "read failed") {
		t.Errorf("a drive whose probe failed to read answered %v", err)
	}
}

// A LABEL THAT LOOKS LIKE THE LOG IS STILL AN ANSWER: only a line in the log's own
// shape is the log.
func TestALabelLikeTheLogIsAnAnswer(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.blkid["nvme2n1"] = "LABEL=libblkid:note\nTYPE=xfs\n"
	m.install()

	if _, err := ProveBlank(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1")); err == nil {
		t.Error("a drive holding a filesystem labelled like the log was proved blank")
	}
}
