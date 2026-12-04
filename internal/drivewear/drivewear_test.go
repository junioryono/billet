package drivewear

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The serials of the drives the measured answers were read from.
const (
	samsungSerial = "S7KGNU0X940607E"
	ebsSerial     = "vol098d801fd14f75f26"
)

// fakeSysfs stands a sysfs tree in with the controllers given, each with its model,
// serial and a namespace, and answers a reader of it and its root.
func fakeSysfs(t *testing.T, controllers map[string][3]string) (reader, string) {
	t.Helper()

	root := t.TempDir()

	for name, c := range controllers {
		dir := filepath.Join(root, "class", "nvme", name)
		if err := os.MkdirAll(filepath.Join(dir, c[2]), 0o755); err != nil {
			t.Fatal(err)
		}

		for field, value := range map[string]string{"model": c[0], "serial": c[1]} {
			// THE KERNEL PADS BOTH WITH SPACES, as it does on the reference node.
			if err := os.WriteFile(filepath.Join(dir, field), []byte(value+"        \n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	return reader{root: root}, root
}

// answers is a Runner answering each controller from a fixture with a status, and
// recording what it was asked.
type answers struct {
	by    map[string]reply
	mu    sync.Mutex
	asked []string
}

type reply struct {
	file   string
	status int
	err    error
}

func (a *answers) run(t *testing.T) Runner {
	t.Helper()

	return func(_ context.Context, bin string, args ...string) ([]byte, int, error) {
		a.mu.Lock()
		a.asked = append(a.asked, bin+" "+strings.Join(args, " "))
		a.mu.Unlock()

		r, ok := a.by[args[len(args)-1]]
		if !ok {
			t.Errorf("asked about %v", args)

			return nil, 0, errors.New("unexpected")
		}

		if r.err != nil {
			return nil, 0, r.err
		}

		b, err := os.ReadFile(filepath.Join("testdata", r.file))
		if err != nil {
			t.Fatal(err)
		}

		return b, r.status, nil
	}
}

// THE MEASURED ANSWERS READ AS THE DRIVES GAVE THEM: the reference node's OSD drive,
// as Ceph kept smartctl 7.2's answer at 00:07 UTC on 2026-12-04 (44%), and as the
// host's own smartctl 7.5 answered at 06:17 (45%); and an EBS volume, smartctl 7.5's
// on the shared host, whose health log is all zeros and is still a reading.
func TestTheMeasuredAnswersReadAsTheDrivesGaveThem(t *testing.T) {
	t.Parallel()

	r, _ := fakeSysfs(t, map[string][3]string{
		"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"},
		"nvme1": {"Amazon Elastic Block Store", ebsSerial, "nvme1n1"},
		"nvme2": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme2n1"},
	})

	a := &answers{by: map[string]reply{
		"/dev/nvme0": {file: "990pro-smartctl-7.2.json"},
		"/dev/nvme1": {file: "ebs-smartctl-7.5.json"},
		"/dev/nvme2": {file: "990pro-smartctl-7.5.json"},
	}}

	drives, err := r.read(t.Context(), a.run(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(drives) != 3 {
		t.Fatalf("read %d drives, want 3: %+v", len(drives), drives)
	}

	samsung, ebs, host := drives[0], drives[1], drives[2]

	if host.Err != nil || host.ID != "Samsung_SSD_990_PRO_4TB_S7KGNU0X940607E" || host.PercentageUsed != 45 ||
		host.AvailableSpare != 100 || host.Failing || host.WrittenBytes < 8e14 {
		t.Errorf("the OSD drive, read by the host's smartctl, read %+v", host)
	}

	if samsung.Err != nil || samsung.ID != "Samsung_SSD_990_PRO_4TB_S7KGNU0X940607E" ||
		samsung.PercentageUsed != 44 || samsung.AvailableSpare != 100 || samsung.CriticalWarning != 0 ||
		samsung.WrittenBytes != 1590055095*512000 || samsung.Failing || samsung.Controller != "nvme0" {
		t.Errorf("the OSD drive read %+v", samsung)
	}

	if ebs.Err != nil || ebs.ID != "Amazon_Elastic_Block_Store_"+ebsSerial || ebs.PercentageUsed != 0 ||
		ebs.WrittenBytes != 0 || ebs.Failing {
		t.Errorf("the EBS volume read %+v", ebs)
	}

	for _, asked := range a.asked {
		if !strings.HasPrefix(asked, "smartctl --json=c -a /dev/nvme") {
			t.Errorf("smartctl was asked %q", asked)
		}
	}
}

// THE ID IS CEPH'S DEVID, so the alert's state and Ceph's list name one drive once.
func TestTheIDIsCephsDevid(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ model, serial, want string }{
		{"Samsung SSD 990 PRO 4TB", "S7KGNU0X940607E", "Samsung_SSD_990_PRO_4TB_S7KGNU0X940607E"},
		{"  Odd   Model ", " SER ", "Odd_Model_SER"},
		{"Model/With*Glob", "S\nX", "Model_With_Glob_S_X"},
	} {
		if got := ID(tc.model, tc.serial); got != tc.want {
			t.Errorf("ID(%q, %q) = %q, want %q", tc.model, tc.serial, got, tc.want)
		}
	}
}

// COULD NOT TELL IS NEVER A READING OF ZERO: each way smartctl's answer can fail to
// be the drive's whole health log leaves the drive unread, with its identity, and
// reads the others.
func TestAnAnswerThatIsNotTheDrivesWholeLogIsNoReading(t *testing.T) {
	t.Parallel()

	samsung := readFixture(t, "990pro-smartctl-7.2.json")

	for _, tc := range []struct {
		name   string
		body   string
		status int
		err    error
		reason string
	}{
		{name: "smartctl could not open it", body: readFixture(t, "absent-smartctl-7.5.json"), status: 2,
			reason: "could not use"},
		{name: "a command line it refused", body: samsung, status: 1, reason: "could not use"},
		{name: "it did not run", err: errors.New("exec: \"smartctl\": executable file not found in $PATH"),
			reason: "could not read"},
		{name: "not JSON", body: "smartctl 7.5\n", reason: "not its JSON"},
		{name: "an exit status its answer does not record", body: samsung, status: 4,
			reason: "does not record the status"},
		{name: "another drive's answer", body: strings.Replace(samsung, samsungSerial, "OTHER", 1),
			reason: "names another drive"},
		{name: "no health log", body: strings.Replace(samsung, `"nvme_smart_health_information_log"`, `"x"`, 1),
			reason: "no whole health log"},
		{name: "no percentage used", body: strings.Replace(samsung, `"percentage_used"`, `"x"`, 1),
			reason: "no whole health log"},
		{name: "a percentage that is no number", body: strings.Replace(samsung, `"percentage_used": 44`,
			`"percentage_used": true`, 1), reason: "not its JSON"},
		{name: "a negative wear", body: strings.Replace(samsung, `"percentage_used": 44`,
			`"percentage_used": -1`, 1), reason: "no drive reports"},
		{name: "a wear past a byte", body: strings.Replace(samsung, `"percentage_used": 44`,
			`"percentage_used": 300`, 1), reason: "no drive reports"},
		{name: "a warning past a byte", body: strings.Replace(samsung, `"critical_warning": 0`,
			`"critical_warning": 256`, 1), reason: "no drive reports"},
		{name: "a fraction of a data unit", body: strings.Replace(samsung, `"data_units_written": 1590055095`,
			`"data_units_written": 1.5`, 1), reason: "no drive reports"},
		{name: "data units past any drive", body: strings.Replace(samsung, `"data_units_written": 1590055095`,
			`"data_units_written": 1e308`, 1), reason: "no drive reports"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, _ := fakeSysfs(t, map[string][3]string{
				"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"},
			})

			run := func(context.Context, string, ...string) ([]byte, int, error) {
				return []byte(tc.body), tc.status, tc.err
			}

			drives, err := r.read(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}

			d := drives[0]
			if d.Err == nil || !strings.Contains(d.Err.Error(), tc.reason) {
				t.Fatalf("the drive read %+v, want an error saying %q", d, tc.reason)
			}

			if d.ID != "Samsung_SSD_990_PRO_4TB_S7KGNU0X940607E" || d.PercentageUsed != 0 || d.Failing {
				t.Errorf("an unread drive carries %+v", d)
			}

			// NOTHING SMARTCTL WROTE IS QUOTED.
			if strings.Contains(d.Err.Error(), "Smartctl open device") || strings.Contains(d.Err.Error(), "OTHER") {
				t.Errorf("the error quotes smartctl: %v", d.Err)
			}
		})
	}
}

// A DRIVE THAT SAYS IT IS FAILING IS READ AS FAILING, by a critical warning other
// than its temperature's, and its wear is still read; a drive only hot is not
// failing, and smartctl's status bit 3, which it sets for any warning, says nothing
// the warning does not.
func TestADriveSayingItIsFailingIsReadAsFailing(t *testing.T) {
	t.Parallel()

	samsung := readFixture(t, "990pro-smartctl-7.2.json")
	warning := func(bits string) string {
		return strings.Replace(samsung, `"critical_warning": 0`, `"critical_warning": `+bits, 1)
	}

	for _, tc := range []struct {
		name    string
		body    string
		status  int
		failing bool
	}{
		{"its spare below its threshold", warning("1"), 0, true},
		{"its reliability degraded", warning("4"), 0, true},
		{"read-only, and hot", warning("10"), 0, true},
		{"hot alone", warning("2"), 0, false},
		{"status bit 3 with no warning", strings.Replace(samsung, `"exit_status": 0`, `"exit_status": 8`, 1), 8,
			false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, _ := fakeSysfs(t, map[string][3]string{"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"}})

			drives, err := r.read(t.Context(), func(context.Context, string, ...string) ([]byte, int, error) {
				return []byte(tc.body), tc.status, nil
			})
			if err != nil {
				t.Fatal(err)
			}

			if d := drives[0]; d.Err != nil || d.Failing != tc.failing || d.PercentageUsed != 44 {
				t.Errorf("the drive read %+v, want failing %v", d, tc.failing)
			}
		})
	}
}

// A CONTROLLER IS NAMED AS SOON AS ITS IDENTITY IS READ, and one whose identity
// cannot be read is unread without asking smartctl, and with no name.
func TestADriveIsNamedByItsIdentityAlone(t *testing.T) {
	t.Parallel()

	r, root := fakeSysfs(t, map[string][3]string{
		"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"},
		"nvme1": {"Samsung SSD 990 PRO 4TB", "OTHER", "nvme1n1"},
	})

	if err := os.Remove(filepath.Join(root, "class", "nvme", "nvme1", "serial")); err != nil {
		t.Fatal(err)
	}

	// A NAMESPACE THAT CANNOT BE LISTED IS NOTHING A READING NEEDS.
	if err := os.Remove(filepath.Join(root, "class", "nvme", "nvme0", "nvme0n1")); err != nil {
		t.Fatal(err)
	}

	a := &answers{by: map[string]reply{"/dev/nvme0": {file: "990pro-smartctl-7.5.json"}}}

	drives, err := r.read(t.Context(), a.run(t))
	if err != nil {
		t.Fatal(err)
	}

	if d := drives[0]; d.Err != nil || d.ID != "Samsung_SSD_990_PRO_4TB_"+samsungSerial || d.PercentageUsed != 45 {
		t.Errorf("a drive with its identity read %+v", d)
	}

	if d := drives[1]; d.Err == nil || d.ID != "" || d.Controller != "nvme1" {
		t.Errorf("a drive without its serial read %+v", d)
	}

	if len(a.asked) != 1 {
		t.Errorf("smartctl was asked %v", a.asked)
	}
}

// A HOST WITH NO NVME CLASS HAS NO DRIVES, which is not a reading that failed; a
// class it cannot list is.
func TestNoNVMeClassIsNoDrives(t *testing.T) {
	t.Parallel()

	r, root := fakeSysfs(t, nil)

	drives, err := r.read(t.Context(), func(context.Context, string, ...string) ([]byte, int, error) {
		t.Error("smartctl was run on a host with no NVMe controller")

		return nil, 0, nil
	})
	if err != nil || drives != nil {
		t.Fatalf("a host with no NVMe class read %v, %v", drives, err)
	}

	if err := os.MkdirAll(filepath.Join(root, "class"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "class", "nvme"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := r.read(t.Context(), nil); err == nil {
		t.Fatal("a class that cannot be listed read as no drives")
	}
}

// ONLY THE KERNEL'S CONTROLLER NAMES ARE READ: nvme-fabrics and the like are not
// drives, and a controller with no identity is unread without asking smartctl.
func TestOnlyControllersAreRead(t *testing.T) {
	t.Parallel()

	r, root := fakeSysfs(t, map[string][3]string{
		"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"},
	})

	for _, dir := range []string{"nvme-fabrics", "nvme-subsystem", "nvme1"} {
		if err := os.MkdirAll(filepath.Join(root, "class", "nvme", dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	a := &answers{by: map[string]reply{"/dev/nvme0": {file: "990pro-smartctl-7.2.json"}}}

	drives, err := r.read(t.Context(), a.run(t))
	if err != nil {
		t.Fatal(err)
	}

	if len(drives) != 2 || drives[0].Controller != "nvme0" || drives[1].Controller != "nvme1" ||
		drives[0].Err != nil || drives[1].Err == nil {
		t.Fatalf("read %+v", drives)
	}

	if len(a.asked) != 1 {
		t.Errorf("smartctl was asked %v", a.asked)
	}
}

// DRIVEOF FINDS THE CONTROLLER OF A DISK OR A PARTITION BY WHERE THE KERNEL PLACES
// IT, and refuses anything that is not under one.
func TestDriveOfFindsTheController(t *testing.T) {
	t.Parallel()

	r, root := fakeSysfs(t, nil)

	devices := filepath.Join(root, "devices", "pci0000:80", "0000:82:00.0", "nvme", "nvme1", "nvme1n1")
	part := filepath.Join(devices, "nvme1n1p2")
	dm := filepath.Join(root, "devices", "virtual", "block", "dm-0")

	for _, dir := range []string{part, dm, filepath.Join(root, "class", "block")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(part, "partition"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for name, target := range map[string]string{"nvme1n1": devices, "nvme1n1p2": part, "dm-0": dm} {
		if err := os.Symlink(target, filepath.Join(root, "class", "block", name)); err != nil {
			t.Fatal(err)
		}
	}

	for name, want := range map[string]string{"nvme1n1": "nvme1", "nvme1n1p2": "nvme1"} {
		if got, err := r.driveOf(name); err != nil || got != want {
			t.Errorf("DriveOf(%s) = %q, %v; want %q", name, got, err, want)
		}
	}

	for _, name := range []string{"dm-0", "sda"} {
		if got, err := r.driveOf(name); err == nil {
			t.Errorf("DriveOf(%s) = %q, want an error", name, got)
		}
	}
}

// EXEC ANSWERS THE STATUS A COMMAND EXITED WITH AND WHAT IT WROTE, and refuses one
// that wrote more than an answer may be.
func TestExecAnswersTheStatusAndTheOutput(t *testing.T) {
	t.Parallel()

	out, status, err := Exec(t.Context(), "sh", "-c", "printf answer; exit 4")
	if err != nil || status != 4 || string(out) != "answer" {
		t.Errorf("Exec answered %q, %d, %v", out, status, err)
	}

	if _, _, err := Exec(t.Context(), "sh", "-c", "head -c 1048577 /dev/zero"); err == nil ||
		!strings.Contains(err.Error(), "wrote more than 1048576 bytes") {
		t.Errorf("an answer past the bound answered %v", err)
	}

	if _, _, err := Exec(t.Context(), "sh", "-c", "kill -9 $$"); err == nil {
		t.Error("a command killed by a signal answered a status")
	}

	// AND ONE THAT COULD NOT START HOLDS NOTHING: asked again, it fails to start again.
	for range 2 {
		if _, _, err := Exec(t.Context(), "/nonexistent/smartctl"); err == nil ||
			strings.Contains(err.Error(), "earlier run") {
			t.Errorf("a command that could not start answered %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, _, err := Exec(ctx, "sh", "-c", "sleep 5"); err == nil || !strings.Contains(err.Error(), "past its deadline") {
		t.Errorf("a command past its deadline answered %v", err)
	}
}

// A CHILD LEFT HOLDING THE OUTPUT HOLDS THE READ ONLY drainBound: the command exited,
// and what it left behind keeps the pipe open for ten seconds more.
func TestExecDrainsAChildsOutputForABoundOnly(t *testing.T) {
	t.Parallel()

	start := time.Now()

	// WHATEVER IT EXITED WITH: a status smartctl gives a drive it read (8, failing)
	// is no more an answer than 0 when its output was cut.
	for _, status := range []string{"0", "8"} {
		_, got, err := Exec(t.Context(), "sh", "-c", "printf partial; sleep 10 & exit "+status)
		if err == nil || !strings.Contains(err.Error(), "left its output open") {
			t.Errorf("a read cut short by a child holding the pipe, exit %s, answered %d, %v", status, got, err)
		}
	}

	// A FAILURE GUARD, NOT THE CONDITION: the read must end near drainBound, well
	// before the child does.
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("the read took %s, held by the child", took)
	}
}

// A RUN THE KERNEL WILL NOT LET GO IS GIVEN UP ON AT ITS DEADLINE, AND HOLDS ITS
// COMMAND UNTIL IT ENDS: a run asked for meanwhile is refused, never started beside it,
// and one asked for once it has ended runs. The process stands in for one in an
// uninterruptible wait by ignoring the context's kill.
func TestARunTheKernelWillNotLetGoHoldsItsCommand(t *testing.T) {
	t.Parallel()

	outlives := func(*exec.Cmd) error { return nil }
	dir := t.TempDir()
	release, marker := filepath.Join(dir, "release"), filepath.Join(dir, "ended")

	// THE PROCESS RUNS UNTIL THE TEST RELEASES IT, so every assertion while it is held
	// is made while it is held, however slowly anything runs.
	// Bounded in itself too, at about ten seconds: a regression that waits for its reap
	// fails the test rather than hanging it, and leaves no process behind.
	script := `n=0; while [ ! -e "$1" ] && [ "$n" -lt 200 ]; do sleep 0.05; n=$((n+1)); done; : >"$2"`
	args := []string{"-c", script, "sh", release, marker}

	// RELEASED HOWEVER THE TEST ENDS, so no process it made outlives it.
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()

	if _, _, err := execWith(ctx, outlives, "sh", args...); err == nil ||
		!strings.Contains(err.Error(), "did not end at its deadline") {
		t.Fatalf("a run past its deadline that outlived its kill answered %v", err)
	}

	// A FAILURE GUARD, NOT THE CONDITION: the answer comes at the deadline and its
	// grace, well before the process ends.
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the run was given up on after %s", took)
	}

	// ITS OWN DEADLINE, so a run started beside the first (the regression) ends rather
	// than waiting for a release that comes only after it.
	beside, cancelBeside := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelBeside()

	if _, _, err := execWith(beside, nil, "sh", args...); err == nil ||
		!strings.Contains(err.Error(), "earlier run has not ended") {
		t.Fatalf("a run asked for while the first is held answered %v", err)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// ONCE IT HAS ENDED, the command runs again: waited for by the marker it writes as it
	// ends, then by its command being let go.
	for deadline := time.Now().Add(10 * time.Second); ; {
		_, _, err := execWith(t.Context(), nil, "sh", "-c", "exit 0")
		if err != nil {
			t.Fatalf("another command was refused: %v", err)
		}

		if _, statErr := os.Stat(marker); statErr == nil {
			if _, _, err := execWith(t.Context(), nil, "sh", args...); err == nil {
				return
			}
		}

		if time.Now().After(deadline) {
			t.Fatal("the command was never let go once its run ended")
		}

		time.Sleep(50 * time.Millisecond)
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// IDENTITYOF NAMES THE DRIVE A CONTROLLER CARRIES NOW, as a reading names it, and
// refuses a name that is no controller's or an identity it cannot read.
func TestIdentityOfNamesTheDriveAControllerCarriesNow(t *testing.T) {
	t.Parallel()

	r, root := fakeSysfs(t, map[string][3]string{
		"nvme0": {"Samsung SSD 990 PRO 4TB", samsungSerial, "nvme0n1"},
		"nvme1": {"Samsung SSD 990 PRO 4TB", "OTHER", "nvme1n1"},
	})

	if id, err := r.identityOf("nvme0"); err != nil || id != "Samsung_SSD_990_PRO_4TB_"+samsungSerial {
		t.Errorf("identityOf(nvme0) = %q, %v", id, err)
	}

	if err := os.Remove(filepath.Join(root, "class", "nvme", "nvme1", "serial")); err != nil {
		t.Fatal(err)
	}

	// A DIRECTORY OF THE CLASS THAT IS NO CONTROLLER is refused by its name, whatever it
	// holds.
	fabrics := filepath.Join(root, "class", "nvme", "nvme-fabrics")
	if err := os.MkdirAll(fabrics, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{"model", "serial"} {
		if err := os.WriteFile(filepath.Join(fabrics, field), []byte("X\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range []string{"nvme1", "nvme-fabrics", "../nvme0", "nvme9"} {
		if id, err := r.identityOf(name); err == nil {
			t.Errorf("identityOf(%s) = %q, want an error", name, id)
		}
	}
}
