package thinpool

import (
	"context"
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

// machine is a host's block devices as sysfs and proc show them, and what blkid
// finds on each.
type machine struct {
	t     *testing.T
	sys   string
	proc  string
	dev   string
	blkid map[string]string // kernel name -> blkid's export output; absent exits 2
	fail  map[string]error  // kernel name -> blkid's failure
	mount []string          // major:minor of each mounted device
	swap  []string          // kernel names used as swap
	minor int
	size  int64 // what blockdev answers for a drive's size
	ran   []string
}

func newMachine(t *testing.T) *machine {
	t.Helper()

	root := t.TempDir()
	m := &machine{t: t, sys: filepath.Join(root, "sys"), proc: filepath.Join(root, "proc"),
		dev: filepath.Join(root, "dev"), blkid: map[string]string{}, fail: map[string]error{}}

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
		m.device(filepath.Join(m.sys, "devices", name, p), p, true)
	}
}

func (m *machine) device(dir, name string, partition bool) {
	m.t.Helper()

	m.minor++
	for _, sub := range []string{"holders", ""} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			m.t.Fatal(err)
		}
	}

	files := map[string]string{"dev": fmt.Sprintf("259:%d", m.minor)}
	if partition {
		files["partition"] = "1"
	}

	for file, value := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(value+"\n"), 0o600); err != nil {
			m.t.Fatal(err)
		}
	}

	if err := os.Symlink(dir, filepath.Join(m.sys, "class", "block", name)); err != nil {
		m.t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(m.dev, name), nil, 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// hold makes holder (a device-mapper target named dmName) hold name.
func (m *machine) hold(name, holder, dmName string) {
	m.t.Helper()

	if err := os.MkdirAll(filepath.Join(m.sys, "class", "block", name, "holders", holder), 0o755); err != nil {
		m.t.Fatal(err)
	}

	dir := filepath.Join(m.sys, "devices", "virtual", holder)
	if err := os.MkdirAll(filepath.Join(dir, "dm"), 0o755); err != nil {
		m.t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "dm", "name"), []byte(dmName+"\n"), 0o600); err != nil {
		m.t.Fatal(err)
	}

	if _, err := os.Lstat(filepath.Join(m.sys, "class", "block", holder)); err != nil {
		if err := os.Symlink(dir, filepath.Join(m.sys, "class", "block", holder)); err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *machine) number(name string) string {
	m.t.Helper()

	b, err := os.ReadFile(filepath.Join(m.sys, "class", "block", name, "dev"))
	if err != nil {
		m.t.Fatal(err)
	}

	return strings.TrimSpace(string(b))
}

func (m *machine) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	m.ran = append(m.ran, bin+" "+strings.Join(args, " "))

	switch bin {
	case "blockdev":
		return []byte(strconv.FormatInt(m.size, 10) + "\n"), nil
	case "udevadm":
		return nil, nil
	case "parted":
		// A GPT of two partitions, and udev's links to them unless another drive's
		// partition already holds the label.
		disk := filepath.Base(args[1])
		for i, label := range []string{MetadataLabel, DataLabel} {
			part := disk + "p" + strconv.Itoa(i+1)
			m.addPart(disk, part)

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
	case "blkid":
	default:
		return nil, fmt.Errorf("unexpected %s", bin)
	}

	name := filepath.Base(args[len(args)-1])
	if err := m.fail[name]; err != nil {
		return nil, err
	}

	out, ok := m.blkid[name]
	if !ok {
		return nil, fmt.Errorf("blkid: %w", exitErr(2))
	}

	return []byte(out), nil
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

	for file, body := range map[string]string{"self/mountinfo": mountinfo.String(), "swaps": swaps} {
		if err := os.WriteFile(filepath.Join(m.proc, file), []byte(body), 0o600); err != nil {
			m.t.Fatal(err)
		}
	}

	sys, proc, links := sysfsRoot, procRoot, byPartLabel
	sysfsRoot, procRoot, byPartLabel = m.sys, m.proc, filepath.Join(m.dev, "by-partlabel")
	m.t.Cleanup(func() { sysfsRoot, procRoot, byPartLabel = sys, proc, links })
}

// pool is a pool over the machine's nvme1n1p1 and nvme1n1p2, named through a
// by-partlabel link for its metadata.
func (m *machine) pool() *Pool {
	m.t.Helper()

	link := filepath.Join(m.dev, "billet-thin-metadata")
	if err := os.Symlink(filepath.Join(m.dev, "nvme1n1p1"), link); err != nil {
		m.t.Fatal(err)
	}

	// BUILT DIRECTLY, since New requires paths under /dev and these are a test's.
	return &Pool{Name: "billet-roots", Metadata: link, Data: filepath.Join(m.dev, "nvme1n1p2"), run: m.run}
}

// dedicatedDrive is a drive given over to a pool, as `thin-pool init` leaves one
// and an active pool holds it.
func dedicatedDrive(t *testing.T) *machine {
	t.Helper()

	m := newMachine(t)
	m.disk("nvme0n1", "nvme0n1p1", "nvme0n1p2")
	m.disk("nvme1n1", "nvme1n1p1", "nvme1n1p2")
	m.blkid["nvme1n1"] = "DEVNAME=/dev/nvme1n1\nPTTYPE=gpt\n"
	m.blkid["nvme1n1p1"] = "PART_ENTRY_NAME=billet-thin-metadata\n"
	m.blkid["nvme1n1p2"] = "PART_ENTRY_NAME=billet-thin-data\nTYPE=ext4\n"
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

	if err := ProveDedicated(t.Context(), m.run, m.pool()); err != nil {
		t.Fatalf("a dedicated drive was refused: %v", err)
	}
}

// ANYTHING ELSE ON THE POOL'S DRIVE REFUSES IT, AND SO DOES COULD NOT TELL.
func TestADriveThatIsNotThePoolsAloneIsRefused(t *testing.T) {
	for name, change := range map[string]func(*machine){
		"a filesystem beside the pool": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.blkid["nvme1n1p3"] = "TYPE=ext4\n"
		},
		"a BlueStore OSD beside the pool": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.blkid["nvme1n1p3"] = "TYPE=ceph_bluestore\n"
		},
		"an LVM label on the drive": func(m *machine) { m.blkid["nvme1n1"] = "TYPE=LVM2_member\n" },
		"a RAID member beside the pool": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.hold("nvme1n1p3", "md127", "")
		},
		"a mount beside the pool": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.mount = append(m.mount, m.number("nvme1n1p3"))
		},
		"swap beside the pool": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.swap = append(m.swap, "nvme1n1p3")
		},
		"a nested partition table": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.blkid["nvme1n1p3"] = "PTTYPE=dos\n"
		},
		"the pool's metadata held by another target": func(m *machine) { m.hold("nvme1n1p1", "dm-7", "vg0-lv") },
		"the pool's data mounted":                    func(m *machine) { m.mount = append(m.mount, m.number("nvme1n1p2")) },
		"the drive held whole":                       func(m *machine) { m.hold("nvme1n1", "dm-8", "crypt") },
		"blkid failing": func(m *machine) {
			m.addPart("nvme1n1", "nvme1n1p3")
			m.fail["nvme1n1p3"] = fmt.Errorf("blkid: %w", exitErr(4))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := dedicatedDrive(t)
			change(m)
			m.install()

			if err := ProveDedicated(t.Context(), m.run, m.pool()); err == nil {
				t.Errorf("a drive with %s was proved dedicated", name)
			}
		})
	}
}

// A POOL ON A DEVICE MADE OF OTHER DEVICES (an md array, a device-mapper target) IS
// REFUSED: a pool goes on a drive.
func TestAPoolOnAnArrayIsRefused(t *testing.T) {
	m := dedicatedDrive(t)
	if err := os.MkdirAll(filepath.Join(m.sys, "devices", "nvme1n1", "slaves", "sda"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.install()

	if err := ProveDedicated(t.Context(), m.run, m.pool()); err == nil {
		t.Error("a pool on a device made of others was proved dedicated")
	}
}

// AN INIT ACCEPTS ONLY A WHOLE DRIVE THAT HOLDS NOTHING.
func TestOnlyABlankWholeDriveIsProvedBlank(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.disk("nvme3n1", "nvme3n1p1")
	m.disk("nvme4n1", "nvme4n1p1")
	m.blkid["nvme3n1"] = "PTTYPE=gpt\n"
	m.blkid["nvme3n1p1"] = "PART_ENTRY_NAME=spare\n"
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

// addPart adds a partition to a drive already on the machine.
func (m *machine) addPart(disk, part string) {
	m.t.Helper()

	m.device(filepath.Join(m.sys, "devices", disk, part), part, true)
}

// A POOL ON WHOLE DRIVES IS JUDGED AS ONE ON PARTITIONS: the pool may hold them, and
// what the data holds is the guests'.
func TestAPoolOnWholeDrivesIsDedicated(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme5n1")
	m.disk("nvme6n1")
	m.hold("nvme5n1", "dm-0", "billet-roots")
	m.hold("nvme6n1", "dm-0", "billet-roots")
	m.blkid["nvme6n1"] = "TYPE=ext4\n"
	m.install()

	p := &Pool{Name: "billet-roots", Metadata: filepath.Join(m.dev, "nvme5n1"), Data: filepath.Join(m.dev, "nvme6n1"),
		run: m.run}
	if err := ProveDedicated(t.Context(), m.run, p); err != nil {
		t.Errorf("a pool on whole drives was refused: %v", err)
	}

	m.hold("nvme6n1", "md0", "")
	if err := ProveDedicated(t.Context(), m.run, p); err == nil {
		t.Error("a whole drive another device holds was proved the pool's")
	}
}

// A PREPARED DRIVE IS A BLANK WHOLE DRIVE GIVEN A GPT OF TWO LABELLED PARTITIONS,
// AND ITS ANSWER IS THE TWO STABLE PATHS, PROVED TO BE ITS OWN.
func TestPreparingADriveGivesItTwoLabelledPartitions(t *testing.T) {
	m := newMachine(t)
	m.disk("nvme2n1")
	m.size = 4 << 40
	m.install()

	metadata, data, err := PrepareDrive(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1"))
	if err != nil {
		t.Fatalf("PrepareDrive: %v", err)
	}

	if metadata != filepath.Join(m.dev, "by-partlabel", MetadataLabel) || data != filepath.Join(m.dev, "by-partlabel", DataLabel) {
		t.Errorf("PrepareDrive answered %s and %s", metadata, data)
	}

	// 1/256 of 4 TiB is past dm-thin's 16 GiB ceiling, so the metadata is 16 GiB.
	want := "parted --script /dev/nvme2n1 mklabel gpt mkpart billet-thin-metadata 1MiB 16385MiB mkpart billet-thin-data 16385MiB 100%"
	if !strings.Contains(strings.Join(m.ran, "\n"), want) {
		t.Errorf("the drive was partitioned with\n%s\nnot\n%s", strings.Join(m.ran, "\n"), want)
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

			if _, _, err := PrepareDrive(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1")); err == nil {
				t.Fatal("PrepareDrive answered")
			}

			if strings.Contains(strings.Join(m.ran, "\n"), "parted") {
				t.Errorf("a drive %s was partitioned", name)
			}
		})
	}
}

// A LABEL ANOTHER DRIVE ALREADY CARRIES IS REFUSED: udev's link would name that
// drive's partition, and formatting it would erase its pool.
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

	if _, _, err := PrepareDrive(t.Context(), m.run, filepath.Join(m.dev, "nvme2n1")); err == nil {
		t.Error("a drive whose label another drive carries was answered")
	}
}
