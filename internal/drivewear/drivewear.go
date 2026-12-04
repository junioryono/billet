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
	"io"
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

// Bounds: the controllers one reading reads, what one smartctl answer may be, how
// long it may take, and how long its output is drained once it has exited.
//
// WITHIN A SCRAPE'S: the node's metrics read every source under five seconds, and a
// drive that cannot answer in smartctlBound is its own could-not-tell, never the end
// of every drive's reading. smartctl reads an NVMe health log in milliseconds.
const (
	maxControllers = 64
	maxAnswer      = 1 << 20
	smartctlBound  = 3 * time.Second
	drainBound     = 500 * time.Millisecond
)

// Runner runs a command and answers what it wrote to its standard output and its
// exit status, or an error when it could not run, did not exit on its own, or wrote
// more than maxAnswer.
type Runner func(ctx context.Context, bin string, args ...string) (out []byte, status int, err error)

// Drive is one NVMe controller's reading.
type Drive struct {
	// Controller is the kernel's name for it (nvme0).
	Controller string
	// ID names it as Ceph names a device, its model with spaces made underscores and
	// its serial, so one drive is one name in both readings; Model and Serial are
	// the controller's own, from sysfs. All three are empty for a controller whose
	// identity could not be read.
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
	// Failing is the drive saying it is failing: a critical warning other than its
	// temperature's.
	Failing bool
}

// TemperatureWarning is the critical warning bit a drive sets while it is above or
// below its temperature threshold (NVMe base specification, SMART / Health
// Information log, byte 0 bit 1): the drive is hot, which passes, and is not failing.
// smartctl's exit status bit 3 is set for any warning, this one too, so it is not read.
const TemperatureWarning = 0x02

// reader reads the kernel's tables under root; a test stands a tree in.
type reader struct{ root string }

// host is the host's own sysfs.
var host = reader{root: "/sys"}

// Read reads every NVMe controller the kernel lists, each through run, at once. It
// answers none for a host whose kernel lists no NVMe class, and an error only when
// the listing itself cannot be read; a drive that cannot be read carries its Err.
func Read(ctx context.Context, run Runner) ([]Drive, error) { return host.read(ctx, run) }

// Controllers lists the NVMe controllers the kernel names, sorted; none when it has
// no NVMe class at all.
func Controllers() ([]string, error) { return host.controllers() }

// IdentityOf names the drive the controller carries now, as Read names it, from its
// identity in sysfs: what a caller that placed a device on a controller compares with
// a reading taken before, since a controller's name is the kernel's to give again.
func IdentityOf(controller string) (string, error) { return host.identityOf(controller) }

// DriveOf answers the NVMe controller that carries the block device name (a whole
// disk or one of its partitions), from where the kernel places it: a disk of a
// controller is the controller's child (measured on kernel 7.0, 2026-12-04:
// /sys/class/block/nvme1n1 resolves to .../nvme/nvme1/nvme1n1). Anything else, a
// device-mapper or a multipath disk included, is an error.
func DriveOf(name string) (string, error) { return host.driveOf(name) }

func (r reader) read(ctx context.Context, run Runner) ([]Drive, error) {
	controllers, err := r.controllers()
	if err != nil || len(controllers) == 0 {
		return nil, err
	}

	drives := make([]Drive, len(controllers))

	var wg sync.WaitGroup

	for i, name := range controllers {
		wg.Go(func() {
			drives[i] = r.readDrive(ctx, run, name)
		})
	}

	wg.Wait()

	return drives, nil
}

// controllerName is the kernel's name for an NVMe controller.
var controllerName = regexp.MustCompile(`^nvme\d+$`)

func (r reader) controllers() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(r.root, "class", "nvme"))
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
func (r reader) readDrive(ctx context.Context, run Runner, controller string) Drive {
	d := Drive{Controller: controller}

	model, err := r.sysfsField(controller, "model")
	if err != nil {
		d.Err = err

		return d
	}

	serial, err := r.sysfsField(controller, "serial")
	if err != nil {
		d.Err = err

		return d
	}

	d.Model, d.Serial, d.ID = model, serial, ID(model, serial)

	if err := d.readLog(ctx, run); err != nil {
		d.Err = err
	}

	return d
}

// sysfsField reads one of a controller's identity files, which the kernel pads with
// spaces; an empty one, or one holding a control character, is no identity.
func (r reader) sysfsField(controller, field string) (string, error) {
	b, err := os.ReadFile(filepath.Join(r.root, "class", "nvme", controller, field))
	if err != nil {
		return "", fmt.Errorf("drivewear: read %s's %s: %w", controller, field, err)
	}

	value := strings.TrimSpace(string(b))
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("drivewear: %s's %s is not one the kernel names a drive by", controller, field)
	}

	return value, nil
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
// device it could not use, and the rest are informational. The status the process
// exited with must be the one its answer records, or the answer is not smartctl's
// whole.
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

	// EACH FIELD AS WIDE AS THE LOG HOLDS IT: the warning, the spare and the wear are a
	// byte each, and the data units a whole count, which may not fit 64 bits on a
	// drive no one has made.
	units, err := strconv.ParseUint(a.Log.DataUnitsWritten.String(), 10, 64)
	if err != nil || !isByte(*a.Log.PercentageUsed) || !isByte(*a.Log.CriticalWarning) ||
		!isByte(*a.Log.AvailableSpare) {
		return fmt.Errorf("drivewear: smartctl's health log for %s holds a value no drive reports", d.Controller)
	}

	d.PercentageUsed = *a.Log.PercentageUsed
	d.AvailableSpare = *a.Log.AvailableSpare
	d.CriticalWarning = *a.Log.CriticalWarning
	d.WrittenBytes = float64(units) * dataUnit
	d.Failing = d.CriticalWarning&^TemperatureWarning != 0

	return nil
}

func isByte(v int) bool { return v >= 0 && v <= 255 }

func (r reader) identityOf(controller string) (string, error) {
	if !controllerName.MatchString(controller) {
		return "", fmt.Errorf("drivewear: %q is no NVMe controller's name", controller)
	}

	model, err := r.sysfsField(controller, "model")
	if err != nil {
		return "", err
	}

	serial, err := r.sysfsField(controller, "serial")
	if err != nil {
		return "", err
	}

	return ID(model, serial), nil
}

func (r reader) driveOf(name string) (string, error) {
	entry, err := filepath.EvalSymlinks(filepath.Join(r.root, "class", "block", name))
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
// most maxAnswer of it, and its exit status. A command that could not start, ended on
// a signal, or ran past its context is an error, whatever it wrote, and so is one
// whose output was not read to its end.
//
// ITS OUTPUT IS READ FROM A PIPE OF ITS OWN, TO ITS END, within drainBound of its
// exit: a child it left holding the pipe would otherwise hold the read past every
// deadline, and a read cut short is not its whole answer, whatever status it exited
// with (os/exec's WaitDelay reports a cut pipe only for an exit of 0).
//
// ONE RUN OF A COMMAND AT A TIME: a run given up on at its deadline (a smartctl the
// kernel holds) keeps its command until it is reaped, and a run asked for meanwhile is
// refused rather than started beside it, so a drive that has stopped answering holds
// one process, never one more at every reading.
func Exec(ctx context.Context, bin string, args ...string) ([]byte, int, error) {
	return execWith(ctx, nil, bin, args...)
}

// running is the commands Exec has started and not yet reaped, by their command line.
var running sync.Map

// execWith is Exec with how a run past its context is ended: nil is os/exec's kill; a
// test stands in a process that outlives it.
func execWith(ctx context.Context, cancel func(*exec.Cmd) error, bin string, args ...string) ([]byte, int, error) {
	key := strings.Join(append([]string{bin}, args...), "\x00")
	if _, busy := running.LoadOrStore(key, true); busy {
		return nil, 0, fmt.Errorf("%s's earlier run has not ended", bin)
	}

	r, w, err := os.Pipe()
	if err != nil {
		running.Delete(key)

		return nil, 0, err
	}
	defer r.Close()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = w

	if cancel != nil {
		cmd.Cancel = func() error { return cancel(cmd) }
	}

	if err := cmd.Start(); err != nil {
		w.Close()
		running.Delete(key)

		return nil, 0, err
	}

	// THE COMMAND HOLDS THE ONLY WRITE END NOW, so the read ends once it, and whatever
	// it left, has let go.
	w.Close()

	out := &boundedBuffer{max: maxAnswer}
	read := make(chan error, 1)

	go func() {
		_, err := io.Copy(out, r)
		if err != nil {
			// A WRITER PAST THE BOUND IS LET GO, by its pipe closing, not left blocked.
			r.Close()
		}
		read <- err
	}()

	// THE COMMAND IS LET GO WHEN ITS PROCESS IS REAPED, by the one goroutine that reaps
	// it, whether or not this call is still waiting.
	waited := make(chan error, 1)

	go func() {
		err := cmd.Wait()
		running.Delete(key)
		waited <- err
	}()

	var waitErr error

	select {
	case waitErr = <-waited:
	case <-ctx.Done():
		// THE CONTEXT HAS KILLED IT, and a process the kernel holds in an uninterruptible
		// wait (an admin command to a drive that stopped answering waits out the
		// driver's own timeout) outlives its KILL: it is given drainBound to go, and is
		// otherwise left to be reaped whenever it does, holding its command until then,
		// its reading could-not-tell.
		grace := time.NewTimer(drainBound)
		defer grace.Stop()

		select {
		case waitErr = <-waited:
		case <-grace.C:
			r.Close()

			return nil, 0, fmt.Errorf("%s did not end at its deadline: %w", bin, ctx.Err())
		}
	}

	drain := time.NewTimer(drainBound)
	defer drain.Stop()

	var readErr error

	select {
	case readErr = <-read:
	case <-drain.C:
		// A READ THAT ENDED AS THE BOUND DID is taken, never raced against it.
		select {
		case readErr = <-read:
		default:
			r.Close()
			<-read

			readErr = fmt.Errorf("%s left its output open past its exit", bin)
		}
	}

	switch {
	case out.over:
		return nil, 0, fmt.Errorf("%s wrote more than %d bytes", bin, maxAnswer)
	case ctx.Err() != nil:
		return nil, 0, fmt.Errorf("%s ran past its deadline: %w", bin, ctx.Err())
	case readErr != nil:
		return nil, 0, fmt.Errorf("read %s's output to its end: %w", bin, readErr)
	case waitErr == nil:
		return out.buf.Bytes(), 0, nil
	}

	exit, ok := errors.AsType[*exec.ExitError](waitErr)
	if !ok {
		return nil, 0, waitErr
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
