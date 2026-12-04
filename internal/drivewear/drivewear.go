// Package drivewear reads how worn a host's NVMe drives are, as each drive's own
// health log says through smartctl (#707, #949): its percentage of rated endurance
// used, its spare, its critical warning and what it has written. A node's root pool
// is a consumer drive treated as a consumable, and no Ceph list names it, so the node
// reads its drives itself, for a metric and `billet check`; the host role's health
// alert reads the same log through the same tool.
//
// A drive is three answers: read, its fields as the drive gave them; could not tell,
// with Err and no fields; and absent, a host with no NVMe controller (a Mac, a VM
// without one), which is no drive at all and never an unreadable one.
package drivewear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// sysfsRoot is where the kernel's tables are read; a test stands a tree in.
var sysfsRoot = "/sys"

// Bounds: the controllers one reading reads, what one smartctl answer may be, and
// how long it may take.
const (
	maxControllers = 64
	maxAnswer      = 1 << 20
	smartctlBound  = 10 * time.Second
)

// Runner runs a command and answers what it wrote to its standard output and its
// exit status, or an error when it could not run, did not exit on its own, or wrote
// more than maxAnswer.
type Runner func(ctx context.Context, bin string, args ...string) (out []byte, status int, err error)

// Drive is one NVMe controller's reading.
type Drive struct {
	// Controller is the kernel's name for it (nvme0), and Disks the whole disks it
	// carries (nvme0n1).
	Controller string
	Disks      []string
	// ID names it as Ceph names a device, its model with spaces made underscores and
	// its serial, so one drive is one name in both readings; Model and Serial are
	// the controller's own, from sysfs.
	ID            string
	Model, Serial string

	// Err is the reason this drive could not be read; the fields below are then
	// zero and mean nothing.
	Err error

	// PercentageUsed is the drive's estimate of its rated endurance used, which may
	// pass 100.
	PercentageUsed int
	// AvailableSpare is the spare capacity left, a percentage.
	AvailableSpare int
	// CriticalWarning is the health log's critical warning bits.
	CriticalWarning int
	// WrittenBytes is what the host has written to it, from its data units of 512,000
	// bytes.
	WrittenBytes float64
	// Failing is the drive saying it is failing: a critical warning, or smartctl's
	// status bit 3.
	Failing bool
}

// Read reads every NVMe controller the kernel lists, each through run, at once. It
// answers none for a host whose kernel lists no NVMe class, and an error only when
// the listing itself cannot be read; a drive that cannot be read carries its Err.
func Read(ctx context.Context, run Runner) ([]Drive, error) {
	controllers, err := Controllers()
	if err != nil || len(controllers) == 0 {
		return nil, err
	}

	drives := make([]Drive, len(controllers))

	var wg sync.WaitGroup

	for i, name := range controllers {
		wg.Go(func() {
			drives[i] = readDrive(ctx, run, name)
		})
	}

	wg.Wait()

	return drives, nil
}

// controllerName is the kernel's name for an NVMe controller.
var controllerName = regexp.MustCompile(`^nvme\d+$`)

// Controllers lists the NVMe controllers the kernel names, sorted; none when it has
// no NVMe class at all.
func Controllers() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "nvme"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("drivewear: list the NVMe controllers: %w", err)
	}

	var names []string

	for _, e := range entries {
		if controllerName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}

	if len(names) > maxControllers {
		return nil, fmt.Errorf("drivewear: the kernel lists %d NVMe controllers, more than the %d one reading reads",
			len(names), maxControllers)
	}

	return names, nil
}

// readDrive reads one controller: who it is from sysfs, then its health log.
func readDrive(ctx context.Context, run Runner, controller string) Drive {
	d := Drive{Controller: controller}

	model, err := sysfsField(controller, "model")
	if err == nil {
		d.Model = model
		d.Serial, err = sysfsField(controller, "serial")
	}

	if err == nil {
		d.Disks, err = disksOf(controller)
	}

	if err != nil {
		d.Err = err

		return d
	}

	d.ID = ID(d.Model, d.Serial)

	if err := d.readLog(ctx, run); err != nil {
		d.Err = err
	}

	return d
}

// sysfsField reads one of a controller's identity files, which the kernel pads with
// spaces; an empty one, or one holding a control character, is no identity.
func sysfsField(controller, field string) (string, error) {
	b, err := os.ReadFile(filepath.Join(sysfsRoot, "class", "nvme", controller, field))
	if err != nil {
		return "", fmt.Errorf("drivewear: read %s's %s: %w", controller, field, err)
	}

	value := strings.TrimSpace(string(b))
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("drivewear: %s's %s is not one the kernel names a drive by", controller, field)
	}

	return value, nil
}

// diskName is the kernel's name for a controller's namespace.
var diskName = regexp.MustCompile(`^nvme\d+n\d+$`)

// disksOf lists the whole disks a controller carries.
func disksOf(controller string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "nvme", controller))
	if err != nil {
		return nil, fmt.Errorf("drivewear: list %s's namespaces: %w", controller, err)
	}

	var disks []string

	for _, e := range entries {
		if diskName.MatchString(e.Name()) {
			disks = append(disks, e.Name())
		}
	}

	return disks, nil
}

// unsafeID is what Ceph's devid shape leaves out.
var unsafeID = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// ID names a drive as Ceph names a device: its model with each run of spaces made
// one underscore, an underscore, and its serial, anything outside [A-Za-z0-9_.-]
// made an underscore (as the host role's health alert names it).
func ID(model, serial string) string {
	return unsafeID.ReplaceAllString(strings.Join(strings.Fields(model), "_")+"_"+strings.TrimSpace(serial), "_")
}

// answer is the part of smartctl's JSON a reading takes; a pointer is a field that
// must be there.
type answer struct {
	Smartctl struct {
		ExitStatus *int `json:"exit_status"`
	} `json:"smartctl"`
	Serial *string `json:"serial_number"`
	Log    *struct {
		CriticalWarning  *int         `json:"critical_warning"`
		AvailableSpare   *int         `json:"available_spare"`
		PercentageUsed   *int         `json:"percentage_used"`
		DataUnitsWritten *json.Number `json:"data_units_written"`
	} `json:"nvme_smart_health_information_log"`
}

// dataUnit is the size of the health log's data unit: a thousand 512-byte blocks.
const dataUnit = 512_000

// readLog reads the controller's health log through smartctl.
//
// MEASURED with smartmontools 7.5 on Ubuntu 26.04 (2026-12-04): a drive it reads
// exits 0 with nvme_smart_health_information_log in its JSON, a virtual one (EBS)
// included, whose log reads all zeros; a device it cannot open exits 2 and its JSON
// carries no log. Its exit status is a bit mask: bits 0 and 1 are a command line or a
// device it could not use, bit 3 the drive failing, and the rest are informational.
// The status the process exited with must be the one its answer records, or the
// answer is not smartctl's whole.
func (d *Drive) readLog(ctx context.Context, run Runner) error {
	ctx, cancel := context.WithTimeout(ctx, smartctlBound)
	defer cancel()

	out, status, err := run(ctx, "smartctl", "--json=c", "-a", "/dev/"+d.Controller)
	if err != nil {
		return fmt.Errorf("drivewear: smartctl could not read %s: %w", d.Controller, err)
	}

	if status&3 != 0 {
		return fmt.Errorf("drivewear: smartctl could not use %s (exit status %d)", d.Controller, status)
	}

	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		return fmt.Errorf("drivewear: smartctl's answer for %s is not its JSON", d.Controller)
	}

	switch {
	case a.Smartctl.ExitStatus == nil || *a.Smartctl.ExitStatus != status:
		return fmt.Errorf("drivewear: smartctl's answer for %s does not record the status it exited with (%d)",
			d.Controller, status)
	case a.Serial == nil || strings.TrimSpace(*a.Serial) != d.Serial:
		return fmt.Errorf("drivewear: smartctl's answer for %s names another drive", d.Controller)
	case a.Log == nil || a.Log.CriticalWarning == nil || a.Log.AvailableSpare == nil ||
		a.Log.PercentageUsed == nil || a.Log.DataUnitsWritten == nil:
		return fmt.Errorf("drivewear: smartctl's answer for %s carries no whole health log", d.Controller)
	}

	units, err := strconv.ParseFloat(a.Log.DataUnitsWritten.String(), 64)
	if err != nil || units < 0 || *a.Log.PercentageUsed < 0 || *a.Log.CriticalWarning < 0 ||
		*a.Log.AvailableSpare < 0 {
		return fmt.Errorf("drivewear: smartctl's health log for %s holds a value no drive reports", d.Controller)
	}

	d.PercentageUsed = *a.Log.PercentageUsed
	d.AvailableSpare = *a.Log.AvailableSpare
	d.CriticalWarning = *a.Log.CriticalWarning
	d.WrittenBytes = units * dataUnit
	d.Failing = d.CriticalWarning != 0 || status&8 != 0

	return nil
}

// DriveOf answers the NVMe controller that carries the block device name (a whole
// disk or one of its partitions), from where the kernel places it: a disk of a
// controller is the controller's child (measured on kernel 7.0, 2026-12-04:
// /sys/class/block/nvme1n1 resolves to .../nvme/nvme1/nvme1n1). Anything else, a
// device-mapper or a multipath disk included, is an error.
func DriveOf(name string) (string, error) {
	entry, err := filepath.EvalSymlinks(filepath.Join(sysfsRoot, "class", "block", name))
	if err != nil {
		return "", fmt.Errorf("drivewear: resolve the kernel's entry for %s: %w", name, err)
	}

	if _, err := os.Stat(filepath.Join(entry, "partition")); err == nil {
		entry = filepath.Dir(entry)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("drivewear: whether %s is a partition cannot be told: %w", name, err)
	}

	controller := filepath.Base(filepath.Dir(entry))
	if !controllerName.MatchString(controller) || filepath.Base(filepath.Dir(filepath.Dir(entry))) != "nvme" {
		return "", fmt.Errorf("drivewear: %s is on no NVMe controller's disk", name)
	}

	return controller, nil
}

// Exec is the Runner a node and its commands use: the command's standard output, at
// most maxAnswer of it, and its exit status. A command that could not start, or
// ended on a signal or its context, is an error.
func Exec(ctx context.Context, bin string, args ...string) ([]byte, int, error) {
	out := &boundedBuffer{max: maxAnswer}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = out

	err := cmd.Run()
	if out.over {
		return nil, 0, fmt.Errorf("%s wrote more than %d bytes", bin, maxAnswer)
	}

	if err == nil {
		return out.buf.Bytes(), 0, nil
	}

	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || ctx.Err() != nil {
		return nil, 0, err
	}

	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return nil, 0, fmt.Errorf("%s ended on %s", bin, ws.Signal())
	}

	return out.buf.Bytes(), exit.ExitCode(), nil
}

// boundedBuffer keeps at most max bytes and says whether more came.
//
// NOT AN EMBEDDED bytes.Buffer, whose ReadFrom io.Copy would call in place of Write,
// reading past the bound.
type boundedBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.over = true

		return 0, errors.New("too much output")
	}

	return b.buf.Write(p)
}
