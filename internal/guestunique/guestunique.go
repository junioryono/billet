// Package guestunique is the barrier a restored fork passes before it is released
// (ADR-017, #938): every fork of one golden comes back holding the golden's machine id,
// host keys, hostname, Docker identity and userspace random state, and every service
// that read them, so a fork still held at its hold proves the kernel reseeded from the
// VMGenID notification, regenerates its identity, makes its clock current from its
// node's time and starts again every service it runs, and only then may be released. It
// runs inside `billet guest hold`, which answers the node with what it proved
// (internal/guesthold).
//
// EVERY STEP PROVES OR REFUSES. A reseed not seen, an identity that came back the
// golden's, a clock that cannot be set, a service the barrier does not know or one that
// did not come back: each is a refusal, the fork stays held, and its node unwinds it.
// Could-not-tell is a refusal.
//
// A leaf: the standard library, x/sys/unix for the guest's kernel, and guesthold for
// the words it answers in.
package guestunique

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
)

const (
	// reseedMessage is what the guest kernel logs when its VMGenID driver reseeds the
	// RNG on a fork: random.c's add_vmfork_randomness, measured on the 6.1.155 guest
	// kernel on ubuntu-01 on 2026-12-01 as the first record after the hold's, in every
	// fork.
	reseedMessage = "random: crng reseeded due to virtual machine fork"
	// reseedWait bounds waiting for that record. The notification arrives as the VMM
	// resumes, before the node can even connect, so this only covers a log read racing
	// the kernel.
	reseedWait = 5 * time.Second
	// reseedPoll is how often the log is read again while waiting.
	reseedPoll = 100 * time.Millisecond
	// clockTolerance is how far the guest's clock may be from its node's and count as
	// current. The node judges the clock again as the proof arrives
	// (guesthold.ClockTolerance), so this is the guest's own check of its step.
	clockTolerance = time.Second
	// barrierBound bounds the whole barrier, inside guesthold.ProveBound, which the hold
	// gives the connection that asked and a node waits for: a fork that cannot be made
	// unique in it is refused, not left half done.
	barrierBound = 90 * time.Second
	// settleBound bounds waiting for the guest's boot to finish before a golden is
	// judged.
	settleBound = 5 * time.Minute
	// MarkerPath is the proof a fork passed the barrier, written last, for what starts
	// after the release to read: present only on a fork that is unique. It is in the
	// guest's memory, which a capture keeps, so the hold removes it when it begins
	// (Begin), before anything can capture the guest it holds, and only this restore's
	// barrier writes it again.
	MarkerPath = "/run/billet/unique"
	// absent is the digest of an identity the guest does not hold at all, before or
	// after: a guest with no Docker or no SSH host keys shares none.
	absent = "0000000000000000"
)

// The services the barrier knows by name and treats apart from the rest.
const (
	// agentService is billet's own agent, the parent of the hold this barrier runs in,
	// blocked on it: it read nothing of the machine's, and stopping it would end the
	// hold.
	agentService = "billet-agent.service"
	// systemdScope is systemd itself, which read the machine id at boot and serves it
	// on the bus: re-executed, never restarted.
	systemdScope = "init.scope"
	// busService is the system bus, whose server id every client is told and every fork
	// would share: restarted first, so every other service starts again on the fork's
	// own bus.
	busService = "dbus.service"
)

// made is the identity regenerate gave the fork: its machine id and hostname, the SSH
// private keys it made new, and the golden's key material none of them may be.
type made struct {
	machineID string
	hostname  string
	keys      []string
	golden    map[string]bool
}

// Record is one record of the kernel's log.
type Record struct {
	Seq     uint64
	Message string
}

// Barrier makes a fork unique. Its fields are the guest it acts on, which a test
// replaces.
type Barrier struct {
	// root is the guest's filesystem, "/" in a guest.
	root string
	// heldSeq is the kernel log's last record when the hold began, and held whether
	// one was read: a reseed proved is a record after it.
	heldSeq uint64
	held    bool
	// settled is whether the guest's boot was proved finished (Settle).
	settled bool
	// made is what regenerate made the fork, which the barrier proves again last.
	made made
	// quieted is the on-demand sockets the golden stopped once it settled, which the fork
	// opens again once it is proved (quiet, reopen).
	quieted  []string
	quietErr error
	// goldenName is the hostname the golden had, which the fork's must replace everywhere.
	goldenName string
	// stackPath is where an application's build recorded its warm stack, which this
	// barrier carries across a fork (CarryStack); empty for any other golden's.
	stackPath string
	// probe asks a warm service's declared check (CarryStack).
	probe Prober
	// captured is each kept warm container's init as its golden was captured (KeepWarm),
	// nil while none was recorded.
	captured map[string]heldInit

	log      func() ([]Record, error)
	now      func() time.Time
	since    func(time.Time) time.Duration
	setClock func(time.Time) error
	hostname func() (string, error)
	setHost  func(string) error
	random   io.Reader
	// output runs a command, bounded, and answers what it printed, refusing unless it
	// succeeds; run is output for a command whose words do not matter.
	output  func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error)
	running func(ctx context.Context) ([]string, error)
	// kill sends SIGKILL to pid if same still says it is the process found, which the
	// guest checks with the process pinned so a reused pid is never signalled.
	kill   func(pid int, same func() bool) error
	sleep  func(time.Duration)
	logger *slog.Logger
}

// run runs a command the barrier needs, refusing unless it succeeds.
func (b *Barrier) run(ctx context.Context, name string, args ...string) error {
	_, err := b.output(ctx, commandBound, name, args...)

	return err
}

// commandBound bounds one command the barrier runs: a key generation or a service's
// restart, seconds each.
const commandBound = 30 * time.Second

// Begin removes a marker this guest holds from a barrier it passed before: a guest at
// its hold may be captured, and every restore of that capture must pass a barrier of
// its own before what starts in it finds the marker.
func (b *Barrier) Begin() error {
	if err := os.Remove(b.path(MarkerPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("guestunique: remove the marker of a barrier passed before: %w", err)
	}

	return nil
}

// start begins a hold: the marker of a barrier passed before removed first, before
// anything that can fail, so a hold that could not make a barrier leaves no earlier
// one's word that this guest is unique; then the kernel log's last record read, the
// point a fork's reseed must come after.
func (b *Barrier) start(read func() ([]Record, error)) error {
	if err := b.Begin(); err != nil {
		return err
	}

	records, err := read()
	if err != nil {
		return fmt.Errorf("guestunique: read the kernel's log: %w", err)
	}

	if len(records) > 0 {
		b.heldSeq, b.held = records[len(records)-1].Seq, true
	}

	return nil
}

// Settle waits for the guest's boot to finish and records whether it did, so what a
// golden is judged by, and captured with, is what it runs once booted and not the
// moment a node asked: services the image enables go on starting after the agent is at
// its hold (measured: the reference image's containerd, ModemManager and php-fpm).
// Only a boot systemd says ended "running" or "degraded" has finished; anything else,
// the bound among it, is a guest that cannot be judged, and is unfit.
func (b *Barrier) Settle(ctx context.Context) {
	// ITS EXIT STATUS SAYS WHAT STATE THE BOOT ENDED IN, not whether it ended: a degraded
	// boot exits 1 and has finished, so the state printed decides.
	state, err := b.output(ctx, settleBound, "systemctl", "is-system-running", "--wait")

	switch strings.TrimSpace(state) {
	case "running", "degraded":
		b.settled = true
		b.quieted, b.quietErr = b.quiet(ctx)
	default:
		b.logger.Warn("the guest's boot could not be proved finished, so it cannot be a golden",
			"state", strings.TrimSpace(state), "error", err)
	}
}

// Unfit says why this guest cannot be a golden: its boot not proved finished, a running
// service the barrier does not know, one it could not list, or a key of the device's
// own. Empty when it can be one.
func (b *Barrier) Unfit(ctx context.Context) string {
	if !b.settled {
		return guesthold.RefusedUnsettled
	}

	if b.quietErr != nil {
		b.logger.Warn("could not stop what starts a service on demand", "error", b.quietErr)

		return guesthold.RefusedServices
	}

	// QUIET NOW, not only when the boot settled: a socket something started again since
	// would be captured listening, with whatever was queued on it.
	if err := b.stillQuiet(ctx); err != nil {
		b.logger.Warn("what starts a service on demand is listening", "error", err)

		return guesthold.RefusedServices
	}

	// A HOLD THAT READ NO RECORD OF THE KERNEL'S has no point a fork's reseed could be
	// after, so no fork of this guest could ever be released.
	if !b.held {
		b.logger.Warn("the hold read no record of the kernel's log, so no fork of this guest could prove its reseed")

		return guesthold.RefusedReseed
	}

	if _, _, why := b.judge(ctx); why != "" {
		return why
	}

	if b.heldDeviceKey() {
		b.logger.Warn("snapd holds a key of the device's own, which every fork would share, so this guest " +
			"cannot be a golden")

		return guesthold.RefusedIdentity
	}

	// A JUDGEMENT PAST ITS BOUND judged nothing.
	if err := ctx.Err(); err != nil {
		b.logger.Warn("the guest could not be judged within its bound", "error", err)

		return guesthold.RefusedServices
	}

	return ""
}

// judge answers what runs in the guest, and the warm stack it carries, or refuses one
// running a unit the barrier does not know, or whose units or stack it could not read.
func (b *Barrier) judge(ctx context.Context) ([]string, *warmStack, string) {
	stack, err := b.readStack()

	switch {
	case errors.Is(err, errNoStack):
		stack = nil
	case err != nil:
		b.logger.Warn("could not read the warm stack this golden carries", "error", err)

		return nil, nil, guesthold.RefusedServices
	}

	names, err := b.running(ctx)
	if err != nil {
		b.logger.Warn("could not list what runs in the guest", "error", err)

		return nil, nil, guesthold.RefusedServices
	}

	if unknown := unknownServices(names, stack); len(unknown) > 0 {
		b.logger.Warn("the guest runs services the barrier does not know", "services", unknown)

		return nil, nil, guesthold.RefusedServices
	}

	// AN EMPTY VIEW IS NOT AN EMPTY GUEST: a hierarchy that does not show systemd and the
	// agent this barrier runs under is not the guest's, and says nothing of what runs.
	if !slices.Contains(names, systemdScope) || !slices.Contains(names, agentPath) {
		b.logger.Warn("the cgroup hierarchy shows neither systemd nor the agent, so what runs cannot be told")

		return nil, nil, guesthold.RefusedServices
	}

	// EVERY WARM CONTAINER RUNNING: one recorded and gone is a warm service the fork would
	// not have.
	for _, c := range stack.containers() {
		if !slices.Contains(names, c.scope) {
			b.logger.Warn("a warm service of the golden's is not running", "service", c.service)

			return nil, nil, guesthold.RefusedServices
		}
	}

	return names, stack, ""
}

// Prove makes this fork unique against its node's time, host, read at received on this
// guest's monotonic clock, and answers its new identity, or the closed reason it could
// not. It is run until it passes (guesthold.Fork).
//
// IN THIS ORDER: the reseed before anything is drawn from the kernel's random; what
// runs judged before anything is changed; the identity before the clock, because a step
// of the wall clock fires every timer that came due while the golden waited, and what
// they start must start as the fork; every service started again on the fork's
// identity and clock; then nothing started before the identity was the fork's left
// running (sweep); and what may have changed meanwhile judged again before the marker.
func (b *Barrier) Prove(ctx context.Context, host, received time.Time) (guesthold.Identity, string) {
	ctx, cancel := context.WithTimeout(ctx, barrierBound)
	defer cancel()

	if !b.reseeded(ctx) {
		return guesthold.Identity{}, guesthold.RefusedReseed
	}

	names, stack, why := b.judge(ctx)
	if why != "" {
		return guesthold.Identity{}, why
	}

	// THE WARM CONTAINERS ARE THE ONES RECORDED, by what dockerd says of each, before anything
	// of the fork's is made.
	if stack != nil {
		if err := b.stackLabels(ctx, stack); err != nil {
			b.logger.Warn("the warm stack is not the one its build recorded", "error", err)

			return guesthold.Identity{}, guesthold.RefusedServices
		}
	}

	if b.heldDeviceKey() {
		b.logger.Warn("snapd holds the golden's key of the device's own, which no restart replaces")

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	id, err := b.regenerate(ctx)
	if err != nil {
		b.logger.Warn("could not make this fork's identity its own", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	// THE MARK ONCE THE IDENTITY IS THE FORK'S: a process started before it, the golden's
	// or one a socket or timer started while the identity was still the golden's, read
	// what this fork must not hold, and does not run in it.
	mark, err := b.past()
	if err != nil {
		b.logger.Warn("could not read the guest's uptime", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// EVERY SERVICE STARTED AGAIN BEFORE THE CLOCK STEPS, the bus and systemd first: a
	// step fires every timer that came due, and a unit it starts must find nothing of the
	// golden's left to ask, no bus, no systemd and no service. What starts outside the
	// units started again before the second mark is refused (sweep, newcomers).
	kept, err := b.restart(ctx, names, stack, mark)
	if err != nil {
		b.logger.Warn("a service did not come back on the fork's identity", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// EVERY UNIT STARTED AGAIN SEES THE FILES THE BARRIER MADE, as systemd now holds them:
	// one with a root, bound paths or mounts of its own could read an identity kept
	// apart from the one proved (none in the reference image, measured 2026-12-01). A
	// warm container is left out on purpose: it sees its image's root by design, and what
	// forks of one golden share of it (its hostname, its addresses, its data's own ids) is
	// each VM's alone (ADR-017, measured 2026-12-03).
	if err := b.noOwnFiles(ctx, slices.DeleteFunc(slices.Clone(names), stack.scope)); err != nil {
		b.logger.Warn("a service started again may see an identity the barrier did not make", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	settled, err := b.past()
	if err != nil {
		b.logger.Warn("could not read the guest's uptime", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	if !b.clockCurrent(host, received) {
		return guesthold.Identity{}, guesthold.RefusedClock
	}

	if err := b.sweep(ctx, mark, settled, names, kept); err != nil {
		b.logger.Warn("a process the golden started is still running", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// WHAT CAME WHILE IT RAN came after the bus and systemd were the fork's, by systemd's
	// own account of when each was started: a unit started before, whose first process has
	// since left only a child the sweep cannot date, read what the fork must not hold.
	if err := b.newcomers(ctx, names, settled); err != nil {
		b.logger.Warn("a unit started while the barrier ran was started on the golden's", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// STILL RUNNING AFTER THE SWEEP: what it killed was the golden's, and what was started
	// again must not have been among it.
	if err := b.stillActive(ctx, names); err != nil {
		b.logger.Warn("a service started again is not running after the sweep", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// THE IDENTITY AS IT NOW IS, after every service started again: what is recorded is
	// what the fork holds, and each part of it proved again where it is kept.
	now, err := b.identity()
	if err == nil && now != id {
		err = errors.New("its digests are not the ones proved")
	}

	if err := errors.Join(err, b.reprove(ctx)); err != nil {
		b.logger.Warn("the fork's identity changed while its services started again", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	// WHAT MAY HAVE CHANGED WHILE THE BARRIER RAN is judged again, last, and a barrier
	// past its bound passes nothing.
	if b.heldDeviceKey() {
		b.logger.Warn("snapd made a key of the device's own while the barrier ran")

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	// STILL QUIET: a socket something started while the barrier ran would be listening
	// with nothing proved behind it, and a start of it later proves nothing.
	if err := b.stillQuiet(ctx); err != nil {
		b.logger.Warn("what starts a service on demand listened while the barrier ran", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// THE WARM STACK AS THE FORK IS RELEASED WITH IT, the last thing before the marker, from
	// one look at dockerd: every warm container running and healthy still, and containerd
	// running nothing but its main process and their shims.
	if stack != nil {
		if err := b.warmFinal(ctx, stack, mark); err != nil {
			b.logger.Warn("the warm stack is not the fork's as it would be released", "error", err)

			return guesthold.Identity{}, guesthold.RefusedServices
		}
	}

	if err := ctx.Err(); err != nil {
		b.logger.Warn("the barrier ran past its bound", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	if err := writeFile(b.path(MarkerPath), id.String()+"\n", 0o644); err != nil {
		b.logger.Warn("could not mark this fork unique", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	// THE SOCKETS THE GOLDEN QUIETED opened again only now, the fork proved: nothing the
	// golden queued on one was ever served (Settle).
	if err := b.reopen(ctx, b.quieted); err != nil {
		b.logger.Warn("what starts a service on demand did not come back", "error",
			errors.Join(err, os.Remove(b.path(MarkerPath))))

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	// A MARKER WRITTEN PAST THE BOUND is taken back: the node has stopped waiting.
	if err := ctx.Err(); err != nil {
		b.logger.Warn("the barrier ran past its bound", "error", errors.Join(err, os.Remove(b.path(MarkerPath))))

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	return id, ""
}

// unknownServices is what runs that the barrier does not know: every service is started
// again by it, so it knows each by whether it may be (internal), and refuses one it has
// not been measured against.
func unknownServices(paths []string, stack *warmStack) []string {
	var unknown []string

	for _, p := range paths {
		if !stack.known(p) {
			unknown = append(unknown, p)
		}
	}

	return unknown
}

// knownPath reports whether a cgroup's path is a unit the barrier knows, where systemd
// puts it: systemd's own scope at the root, a known service in system.slice. A known
// name anywhere else is not the unit the table was measured against.
func knownPath(p string) bool {
	if p == systemdScope {
		return true
	}

	dir, base := filepath.Split(p)

	return dir == "system.slice/" && base != systemdScope && known[base]
}

// cameService reports whether p is a service in system.slice that systemd started while
// the services started again, which the barrier ends whole: never the agent or systemd.
func cameService(p string) bool {
	dir, base := filepath.Split(p)

	return dir == "system.slice/" && strings.HasSuffix(base, ".service") && base != agentService
}

// agentPath is the agent's cgroup, where systemd puts its service.
const agentPath = "system.slice/" + agentService

// known is every service the barrier has been measured against: what the reference
// runner image runs at its hold once its boot has finished, measured on ubuntu-01 on
// 2026-12-01 (docs/reference/records/workspace-snapshots.md). Each is started again
// once the fork's identity and clock are its own, because each read the machine id, the
// hostname or the clock when it started, or may have (sd-bus answers GetMachineId from
// a copy it keeps, and the system bus tells every client its own id), except the agent,
// which this barrier runs under, and systemd itself, which is re-executed. Any other
// refuses: a golden is never published, and a fork never released, with one the barrier
// has not met (ADR-017, "No guess"). snapd is here and a golden whose snapd made a key
// of the device's own is refused (heldDeviceKey), since no restart replaces it.
var known = map[string]bool{
	agentService:                true,
	busService:                  true,
	systemdScope:                true,
	"containerd.service":        true,
	"cron.service":              true,
	"dmesg.service":             true,
	"haveged.service":           true,
	"ModemManager.service":      true,
	"php8.3-fpm.service":        true,
	"podman.service":            true,
	"polkit.service":            true,
	"rsyslog.service":           true,
	"snapd.service":             true,
	"systemd-hostnamed.service": true,
	"systemd-journald.service":  true,
	"systemd-logind.service":    true,
	"systemd-networkd.service":  true,
	// RESTARTED BY SYSTEMD WITH systemd-networkd, which it requires: found running in 2
	// of 10 forks restored at once on ubuntu-01, 2026-12-01.
	"systemd-networkd-wait-online.service": true,
	"systemd-resolved.service":             true,
	"systemd-timedated.service":            true,
	"systemd-timesyncd.service":            true,
	"systemd-udevd.service":                true,
	"udisks2.service":                      true,
}

// ended is every known service whose work in the golden means nothing in a fork and
// which a booted guest is often found without: one started on demand, from a socket,
// that stops on its own when idle, or a boot's job that ends on its own. Each is ended
// rather than started again (end), and any next start is the fork's. podman's API
// service ends itself five seconds after its last request; snapd's restart, and its
// stop, were measured waiting past commandBound on what the golden had begun, with five
// and ten forks restored at once on ubuntu-01 (2026-12-01); dmesg copies the boot's
// kernel log to /var/log/dmesg and exits, and was found still copying at one golden's
// hold in 24; systemd-networkd-wait-online waits for the network and exits.
var ended = map[string]bool{
	"dmesg.service":                        true,
	"podman.service":                       true,
	"snapd.service":                        true,
	"systemd-networkd-wait-online.service": true,
}

// snapdKeys is where snapd keeps the key it makes for the device when it registers: the
// reference image holds none (measured), so a golden that does registered as itself and
// every fork of it would share the key.
const snapdKeys = "/var/lib/snapd/device/private-keys-v1"

// heldDeviceKey reports whether the guest holds a key of the device's own that no
// restart replaces, or could not tell.
func (b *Barrier) heldDeviceKey() bool {
	entries, err := os.ReadDir(b.path(snapdKeys))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}

	if err != nil {
		b.logger.Warn("could not tell whether snapd holds a device key", "error", err)

		return true
	}

	return len(entries) > 0
}

// reseeded reports whether the kernel logged its reseed from a VMGenID notification
// after the hold began, waiting reseedWait for it. A hold that read no record has no
// point to be after, and proves nothing.
func (b *Barrier) reseeded(ctx context.Context) bool {
	if !b.held {
		b.logger.Warn("the hold read no record of the kernel's log, so a reseed cannot be proved")

		return false
	}

	begun := time.Now()

	for waited := time.Duration(0); ; waited += reseedPoll {
		records, err := b.log()
		if err != nil {
			b.logger.Warn("could not read the kernel's log", "error", err)
		}

		for _, r := range records {
			if r.Seq > b.heldSeq && r.Message == reseedMessage {
				return true
			}
		}

		// BOUNDED BY WHAT PASSED, the reads among it, and by the barrier's own bound.
		if waited >= reseedWait || b.since(begun) >= reseedWait || ctx.Err() != nil {
			b.logger.Warn("the kernel logged no reseed from a VMGenID notification since the hold")

			return false
		}

		b.sleep(reseedPoll)
	}
}

// clockCurrent makes the guest's clock its node's, if it is not within clockTolerance
// of it, and reports whether it then is. The node's time is carried forward by the
// guest's monotonic clock from the moment it arrived, which a step of the wall clock
// does not move; a delay before it arrived the node finds as the proof arrives.
func (b *Barrier) clockCurrent(host, received time.Time) bool {
	expected := func() time.Time { return host.Add(b.since(received)) }

	if within(b.now(), expected()) {
		return true
	}

	if err := b.setClock(expected()); err != nil {
		b.logger.Warn("could not set the clock to the node's", "error", err)

		return false
	}

	if !within(b.now(), expected()) {
		b.logger.Warn("the clock is not the node's after it was set")

		return false
	}

	return true
}

func within(got, want time.Time) bool {
	d := got.Sub(want)

	return d <= clockTolerance && d >= -clockTolerance
}

// regenerate gives this fork a machine id, SSH host keys, a hostname and a Docker
// identity of its own, from the kernel's reseeded random, and answers their digests,
// each refused if it is still the golden's.
func (b *Barrier) regenerate(ctx context.Context) (guesthold.Identity, error) {
	if err := b.layouts(ctx); err != nil {
		return guesthold.Identity{}, err
	}

	inherited, err := b.identity()
	if err != nil {
		return guesthold.Identity{}, fmt.Errorf("read the golden's identity: %w", err)
	}

	raw := make([]byte, 16)
	if _, err := io.ReadFull(b.random, raw); err != nil {
		return guesthold.Identity{}, fmt.Errorf("read the kernel's random: %w", err)
	}

	machineID := hex.EncodeToString(raw)

	if err := b.machineID(machineID); err != nil {
		return guesthold.Identity{}, err
	}

	// THE NAME BEFORE THE KEYS, which carry the hostname they were made under.
	if err := b.rename(machineID); err != nil {
		return guesthold.Identity{}, err
	}

	if err := b.hostKeys(ctx); err != nil {
		return guesthold.Identity{}, err
	}

	if err := b.dockerIdentity(); err != nil {
		return guesthold.Identity{}, err
	}

	now, err := b.identity()
	if err != nil {
		return guesthold.Identity{}, fmt.Errorf("read the fork's identity: %w", err)
	}

	for _, same := range []struct {
		what   string
		before string
		after  string
	}{
		{"machine id", inherited.MachineID, now.MachineID},
		{"SSH host keys", inherited.HostKeys, now.HostKeys},
		{"hostname", inherited.Hostname, now.Hostname},
		{"Docker identity", inherited.Docker, now.Docker},
	} {
		// AN IDENTITY THE GUEST NEVER HELD it shares with nothing; one it held and holds
		// no more, or holds still, is refused.
		if same.after == absent && same.before != absent {
			return guesthold.Identity{}, fmt.Errorf("the %s is gone", same.what)
		}

		if same.before == same.after && same.after != absent {
			return guesthold.Identity{}, fmt.Errorf("the %s is still the golden's", same.what)
		}
	}

	return now, nil
}

// dbusMachineID is the machine id D-Bus libraries read before /etc/machine-id, which
// GLib's does: one id in both, or a service reads the golden's.
const dbusMachineID = "/var/lib/dbus/machine-id"

// machineID makes id the guest's machine id wherever it is read, and refuses a layout
// it cannot make one: /etc/machine-id a file of its own, and D-Bus's either a link to
// it, absent, or a file that is written too.
func (b *Barrier) machineID(id string) error {
	if info, err := os.Lstat(b.path("/etc/machine-id")); err != nil {
		return fmt.Errorf("read the machine id: %w", err)
	} else if !info.Mode().IsRegular() {
		return errors.New("/etc/machine-id is not a file of its own")
	}

	if err := writeFile(b.path("/etc/machine-id"), id+"\n", 0o444); err != nil {
		return fmt.Errorf("write the machine id: %w", err)
	}

	// D-BUS'S OWN COPY, where it is a file rather than a link to /etc/machine-id.
	if info, err := os.Lstat(b.path(dbusMachineID)); err == nil && info.Mode().IsRegular() {
		if err := writeFile(b.path(dbusMachineID), id+"\n", 0o444); err != nil {
			return fmt.Errorf("write D-Bus's machine id: %w", err)
		}
	}

	b.made.machineID = id

	return b.proveMachineID(id)
}

// proveMachineID proves id the guest's machine id wherever it is read: /etc/machine-id,
// and D-Bus's copy, absent, a file holding it, or a link that leads to /etc/machine-id.
func (b *Barrier) proveMachineID(id string) error {
	raw, err := readRegular(b.path("/etc/machine-id"))
	if err != nil || strings.TrimSpace(raw) != id {
		return errors.New("/etc/machine-id is not the fork's machine id")
	}

	info, err := os.Lstat(b.path(dbusMachineID))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read D-Bus's machine id: %w", err)
	case info.Mode().IsRegular():
		raw, err := readRegular(b.path(dbusMachineID))
		if err != nil || strings.TrimSpace(raw) != id {
			return errors.New("D-Bus's machine id is not the fork's")
		}

		return nil
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(b.path(dbusMachineID))
		if err != nil {
			return fmt.Errorf("read D-Bus's machine id: %w", err)
		}

		if target != "/etc/machine-id" && target != "../../../etc/machine-id" {
			return errors.New("D-Bus's machine id is a link somewhere other than /etc/machine-id")
		}

		// WHERE THE LINK LEADS, as a reader opening it reaches it: its directory could be
		// a link of its own.
		linked, lerr := os.Stat(b.path(dbusMachineID))
		etc, eerr := os.Stat(b.path("/etc/machine-id"))

		if lerr != nil || eerr != nil || !os.SameFile(linked, etc) {
			return errors.New("D-Bus's machine id does not lead to /etc/machine-id")
		}

		return nil
	default:
		return errors.New("D-Bus's machine id is neither a file nor a link")
	}
}

// hostKeys replaces the SSH host keys the image carried with new ones of the same
// types, and makes none where it carried none. Each type it removed must come back as
// a private key whose public half is the one beside it.
func (b *Barrier) hostKeys(ctx context.Context) error {
	keys, all, err := b.sshFiles()
	if err != nil {
		return err
	}

	if len(keys) == 0 {
		return nil
	}

	// A KEY WITH ONE NAME, a regular file: a link, or a second name for it, would keep
	// the golden's key on the fork's disk when this one is removed.
	for _, private := range keys {
		if err := ownFile(private); err != nil {
			return err
		}
	}

	// THE GOLDEN'S KEY MATERIAL, each derived from its private key, which no key of the
	// fork's may be: a comment, the hostname among it, is not a key.
	golden := map[string]bool{}

	for _, private := range keys {
		derived, err := b.output(ctx, commandBound, "ssh-keygen", "-y", "-f", private)
		if err != nil || keyOf(derived) == "" {
			return fmt.Errorf("read the golden's SSH host key %s: %w", filepath.Base(private), err)
		}

		golden[keyOf(derived)] = true
	}

	for _, k := range all {
		if err := os.Remove(k); err != nil {
			return fmt.Errorf("remove an SSH host key: %w", err)
		}
	}

	// ONLY WHAT `ssh-keygen -A` MAKES: each type the server's defaults name, under
	// /etc/ssh.
	if err := b.run(ctx, "ssh-keygen", "-A"); err != nil {
		return fmt.Errorf("make new SSH host keys: %w", err)
	}

	// EVERY KEY THERE NOW, the types `ssh-keygen -A` added among them, and every one the
	// image carried.
	made, _, err := b.sshFiles()
	if err != nil {
		return err
	}

	for _, private := range keys {
		if !slices.Contains(made, private) {
			return fmt.Errorf("the SSH host key %s did not come back", filepath.Base(private))
		}
	}

	b.made.keys, b.made.golden = made, golden

	return b.proveKeys(ctx)
}

// proveKeys proves each SSH host key the barrier made a file of its own, a whole pair
// with the public half beside it, and none of the golden's.
func (b *Barrier) proveKeys(ctx context.Context) error {
	for _, private := range b.made.keys {
		if err := ownFile(private); err != nil {
			return err
		}

		pub, err := readRegular(private + ".pub")
		if err != nil {
			return fmt.Errorf("the SSH host key %s did not come back: %w", filepath.Base(private), err)
		}

		derived, err := b.output(ctx, commandBound, "ssh-keygen", "-y", "-f", private)
		if err != nil {
			return fmt.Errorf("the SSH host key %s did not come back whole: %w", filepath.Base(private), err)
		}

		if keyOf(derived) == "" || keyOf(derived) != keyOf(pub) {
			return fmt.Errorf("the SSH host key %s is not the one beside it", filepath.Base(private))
		}

		if b.made.golden[keyOf(derived)] {
			return fmt.Errorf("the SSH host key %s is still a key of the golden's", filepath.Base(private))
		}
	}

	return nil
}

// ownFile refuses an SSH private key that is not a regular file with one name.
func ownFile(private string) error {
	info, err := os.Lstat(private)
	if err != nil {
		return fmt.Errorf("read the SSH host key %s: %w", filepath.Base(private), err)
	}

	if !info.Mode().IsRegular() || !oneName(info) {
		return fmt.Errorf("the SSH host key %s is not a file of its own", filepath.Base(private))
	}

	return nil
}

// reprove proves again, last, what regenerate made, where each part is kept: the
// machine id wherever it is read and held by systemd, the hostname in the kernel and
// /etc/hostname, and each SSH host key, so a service started again that put back any of
// the golden's is caught.
func (b *Barrier) reprove(ctx context.Context) error {
	if err := b.proveMachineID(b.made.machineID); err != nil {
		return err
	}

	// THE LAYOUTS AS THE SERVICES LEFT THEM, and every key the SSH server would load one
	// the barrier made and proves below.
	if err := b.layouts(ctx); err != nil {
		return err
	}

	loaded, err := b.sshdHostKeys(ctx)
	if err != nil {
		return err
	}

	for _, key := range loaded {
		_, err := os.Lstat(b.path(key))

		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("could not tell whether the SSH server would load %s: %w", filepath.Base(key), err)
		case !slices.Contains(b.made.keys, b.path(key)):
			return fmt.Errorf("the SSH server would load %s, which the barrier did not make", filepath.Base(key))
		}
	}

	// DOCKER'S OLDER KEY, which no service started again may have put back.
	if _, err := os.Lstat(b.path(dockerKey)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the older Docker key is there, or cannot be told not to be: %w", err)
	}

	// THE GOLDEN'S NAME nowhere /etc/hosts gives a name.
	if err := b.hostsFree(); err != nil {
		return err
	}

	if err := b.systemdHolds(ctx); err != nil {
		return err
	}

	name, err := b.hostname()
	if err != nil {
		return err
	}

	file, err := readRegular(b.path("/etc/hostname"))
	if err != nil {
		return err
	}

	if name != b.made.hostname || strings.TrimSpace(file) != b.made.hostname {
		return errors.New("the hostname is not the fork's")
	}

	return b.proveKeys(ctx)
}

// sshFiles is the SSH host keys under /etc/ssh: each private key's path, and every file
// of theirs. A directory that cannot be read is not one without keys.
func (b *Barrier) sshFiles() ([]string, []string, error) {
	dir := b.path("/etc/ssh")

	var keys, all []string

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}

	if err != nil {
		return nil, nil, fmt.Errorf("list the SSH host keys: %w", err)
	}

	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "ssh_host_") {
			continue
		}

		all = append(all, filepath.Join(dir, name))

		if strings.HasSuffix(name, "_key") {
			keys = append(keys, filepath.Join(dir, name))
		}
	}

	return keys, all, nil
}

// oneName reports whether a file has one name and no other, where the platform says.
func oneName(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return ok && st.Nlink == 1
}

// keyOf is a public key's type and data, without its comment.
func keyOf(line string) string {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return ""
	}

	return fields[0] + " " + fields[1]
}

// rename gives the fork a hostname of its own, from its machine id, in the kernel,
// /etc/hostname and every name /etc/hosts gave the old one, keeping their other names.
func (b *Barrier) rename(machineID string) error {
	old, err := b.hostname()
	if err != nil {
		return fmt.Errorf("read the hostname: %w", err)
	}

	name := "billet-" + machineID[:12]
	b.made.hostname, b.goldenName = name, old

	if err := b.setHost(name); err != nil {
		return fmt.Errorf("set the hostname: %w", err)
	}

	if err := writeFile(b.path("/etc/hostname"), name+"\n", 0o644); err != nil {
		return fmt.Errorf("write /etc/hostname: %w", err)
	}

	hosts, err := readRegular(b.path("/etc/hosts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}

	lines := strings.Split(hosts, "\n")
	for i, line := range lines {
		// A COMMENT BEGINS AT ANY "#", even one against a name, and is kept as it was.
		entry, comment, commented := strings.Cut(line, "#")

		// A NAME IN ANY CASE IS THE NAME: a lookup in /etc/hosts ignores case.
		fields := strings.Fields(entry)
		if len(fields) < 2 || !slices.ContainsFunc(fields[1:], sameName(old)) {
			continue
		}

		for j := 1; j < len(fields); j++ {
			if strings.EqualFold(fields[j], old) {
				fields[j] = name
			}
		}

		lines[i] = strings.Join(fields, " ")
		if commented {
			lines[i] += " #" + comment
		}
	}

	if err := writeFile(b.path("/etc/hosts"), strings.Join(lines, "\n"), 0o644); err != nil {
		return fmt.Errorf("write /etc/hosts: %w", err)
	}

	return nil
}

// hostsFree refuses an /etc/hosts that still gives the golden's name, outside a
// comment.
func (b *Barrier) hostsFree() error {
	hosts, err := readRegular(b.path("/etc/hosts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}

	for _, line := range strings.Split(hosts, "\n") {
		entry, _, _ := strings.Cut(line, "#")

		if fields := strings.Fields(entry); len(fields) > 1 && slices.ContainsFunc(fields[1:], sameName(b.goldenName)) {
			return errors.New("/etc/hosts still gives the golden's name")
		}
	}

	return nil
}

// sameName reports whether a name in /etc/hosts is the one given, in any case.
func sameName(name string) func(string) bool {
	return func(field string) bool { return strings.EqualFold(field, name) }
}

// dockerIdentity gives the Docker engine a new identity before it first starts in the
// fork: the engine-id it keeps under its root, which the image carried and every guest
// of it shared (measured), and the key older engines kept.
func (b *Barrier) dockerIdentity() error {
	// THE KEY OLDER ENGINES KEPT, whether or not this guest has a root for one, and only
	// a file of its own: removing a link to it, or one of its names, leaves the key.
	if info, err := os.Lstat(b.path(dockerKey)); err == nil {
		if !info.Mode().IsRegular() || !oneName(info) {
			return errors.New("the older Docker key is not a file of its own")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the older Docker key: %w", err)
	}

	if err := os.Remove(b.path(dockerKey)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove Docker's key: %w", err)
	}

	root, err := b.dockerRoot()
	if err != nil {
		return err
	}

	if _, err := os.Stat(b.path(root)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("look for Docker's root: %w", err)
	}

	raw := make([]byte, 16)
	if _, err := io.ReadFull(b.random, raw); err != nil {
		return fmt.Errorf("read the kernel's random: %w", err)
	}

	// A VERSION 4 UUID, the form the engine writes for itself.
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	h := hex.EncodeToString(raw)
	uuid := h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]

	if err := writeFile(b.path(root+"/engine-id"), uuid, 0o600); err != nil {
		return fmt.Errorf("write Docker's engine id: %w", err)
	}

	return nil
}

// dockerKey is the identity older Docker engines kept.
const dockerKey = "/etc/docker/key.json"

// dockerConfig is where the Docker engine's configuration names its root.
const dockerConfig = "/etc/docker/daemon.json"

// dockerRoot is the Docker engine's root, where it keeps its engine-id: its
// configuration's data-root (graph in older engines), or its default. A configuration
// that cannot be read is not one that names none.
func (b *Barrier) dockerRoot() (string, error) {
	raw, err := readRegular(b.path(dockerConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return "/var/lib/docker", nil
	}

	if err != nil {
		return "", fmt.Errorf("read Docker's configuration: %w", err)
	}

	var config struct {
		DataRoot string `json:"data-root"`
		Graph    string `json:"graph"`
	}

	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return "", fmt.Errorf("read Docker's configuration: %w", err)
	}

	for _, root := range []string{config.DataRoot, config.Graph} {
		if root == "" {
			continue
		}

		if !filepath.IsAbs(root) {
			return "", errors.New("the root Docker's configuration names is not absolute")
		}

		return filepath.Clean(root), nil
	}

	return "/var/lib/docker", nil
}

// layouts refuses an identity kept where the barrier does not make it new: an SSH
// server told of a host key outside /etc/ssh's, or of a file of configuration it does
// not read, and a Docker engine whose unit names a root or a configuration of its own.
func (b *Barrier) layouts(ctx context.Context) error {
	if err := b.sshdLayout(ctx); err != nil {
		return err
	}

	// ONE SERVER STARTED FROM THE SOCKET, ssh.service, as the reference image's is
	// (Accept=no, Triggers=ssh.service, measured 2026-12-01): a socket that starts a
	// server for each connection, or another unit, starts one the barrier never reads. A
	// guest without the socket answers systemd's default, no, and triggers nothing.
	shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=Accept", "--property=Triggers",
		"ssh.socket")
	if err != nil {
		return fmt.Errorf("read ssh.socket: %w", err)
	}

	socket, err := properties(shown)
	if err != nil || len(socket) != 1 || socket[0]["Accept"] != "no" ||
		(socket[0]["Triggers"] != "" && socket[0]["Triggers"] != "ssh.service") {
		return errors.New("the SSH socket starts a server the barrier does not read")
	}

	starts, err := b.execStarts(ctx, "docker.service")
	if err != nil {
		return err
	}

	// A DIRECT START, every argument accounted for: a variable systemd expands, a wrapper
	// or a flag the barrier does not know could put the engine's root anywhere.
	if err := b.ownFiles(ctx, "docker.service"); err != nil {
		return err
	}

	for _, start := range starts {
		if start.path != dockerd || start.argv[0] != dockerd {
			return errors.New("the Docker engine's unit starts something the barrier does not know")
		}

		for _, arg := range start.argv[1:] {
			if !slices.Contains(dockerdArgs, arg) {
				return errors.New("the Docker engine's unit passes it an argument the barrier does not know")
			}
		}
	}

	return nil
}

// dockerd and sshd are the daemons whose units the barrier reads, by the executable
// systemd runs.
const (
	dockerd = "/usr/bin/dockerd"
	sshd    = "/usr/sbin/sshd"
)

// dockerdArgs is every argument the barrier accounts for in the Docker engine's unit:
// the reference image's, none of which moves its root or its configuration.
var dockerdArgs = []string{"-H", "fd://", "--containerd=/run/containerd/containerd.sock"}

// sshdLayout refuses an SSH server that would read a host key the barrier does not make
// new: one its configuration names, as OpenSSH reads a directive (a keyword, then
// whitespace or "=", then its arguments, every Include operand read), or one its unit
// or its options would point it at.
func (b *Barrier) sshdLayout(ctx context.Context) error {
	configs := []string{"/etc/ssh/sshd_config"}

	entries, err := os.ReadDir(b.path(sshdConfigDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("list the SSH server's configuration: %w", err)
	}

	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".conf") {
			configs = append(configs, sshdConfigDir+"/"+e.Name())
		}
	}

	for _, config := range configs {
		raw, err := readRegular(b.path(config))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("read the SSH server's configuration: %w", err)
		}

		for _, line := range strings.Split(raw, "\n") {
			keyword, args := sshdDirective(line)

			switch keyword {
			case "":
			case quoted:
				return errors.New("the SSH server's configuration quotes what the barrier does not read")
			case "hostkey", "hostcertificate":
				for _, arg := range args {
					if !defaultHostKey(arg) {
						return errors.New("the SSH server is told of a host key the barrier does not make new")
					}
				}
			case "include":
				for _, arg := range args {
					if arg != sshdConfigDir+"/*.conf" {
						return errors.New("the SSH server reads a configuration the barrier does not")
					}
				}
			}
		}
	}

	if err := b.sshdStart(ctx); err != nil {
		return err
	}

	// THE KEYS IT WOULD LOAD, as sshd itself reads its configuration.
	keys, err := b.sshdHostKeys(ctx)
	if err != nil {
		return err
	}

	for _, key := range keys {
		if !defaultHostKey(key) {
			return errors.New("the SSH server would load a host key the barrier does not make new")
		}
	}

	return nil
}

// sshdStart refuses an SSH server started any way but Ubuntu's: its own executable,
// with only -D, -i and $SSHD_OPTS, the variable from /etc/default/ssh alone and empty
// there.
func (b *Barrier) sshdStart(ctx context.Context) error {
	for _, unit := range []string{"ssh.service", "sshd.service"} {
		starts, err := b.execStarts(ctx, unit)
		if err != nil {
			return err
		}

		for _, start := range starts {
			if start.path != sshd || start.argv[0] != sshd {
				return errors.New("the SSH server's unit starts something the barrier does not know")
			}

			for _, arg := range start.argv[1:] {
				if !slices.Contains(sshdArgs, arg) {
					return errors.New("the SSH server's unit passes it an argument the barrier does not know")
				}
			}
		}

		environment, err := b.output(ctx, commandBound, "systemctl", "show", "--property=Environment",
			"--property=PassEnvironment", "--value", unit)
		if err != nil {
			return fmt.Errorf("read %s: %w", unit, err)
		}

		if strings.Contains(environment, "SSHD_OPTS") {
			return errors.New("the SSH server's unit sets its options itself")
		}

		if err := b.ownFiles(ctx, unit); err != nil {
			return err
		}

		files, err := b.output(ctx, commandBound, "systemctl", "show", "--property=EnvironmentFiles", "--value", unit)
		if err != nil {
			return fmt.Errorf("read %s: %w", unit, err)
		}

		for _, line := range strings.Split(strings.TrimSpace(files), "\n") {
			if file, _, _ := strings.Cut(strings.TrimSpace(line), " "); file != "" && file != sshdOptions {
				return errors.New("the SSH server's unit reads its environment from a file the barrier does not")
			}
		}
	}

	// NOR FROM SYSTEMD'S OWN ENVIRONMENT, which every unit it starts inherits.
	manager, err := b.output(ctx, commandBound, "systemctl", "show-environment")
	if err != nil {
		return fmt.Errorf("read systemd's environment: %w", err)
	}

	if strings.Contains(manager, "SSHD_OPTS") {
		return errors.New("systemd's environment sets the SSH server's options")
	}

	// ITS OPTIONS EMPTY, in the one form the barrier reads: anything else naming them, a
	// space before the "=" among it, is refused rather than read.
	options, err := readRegular(b.path(sshdOptions))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the SSH server's options: %w", err)
	}

	for _, line := range strings.Split(options, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "SSHD_OPTS") || strings.HasPrefix(line, "#") {
			continue
		}

		if line != "SSHD_OPTS=" && line != `SSHD_OPTS=""` && line != "SSHD_OPTS=''" {
			return errors.New("the SSH server is given options the barrier does not read")
		}
	}

	return nil
}

// ownFiles refuses a unit that would see other files at the paths the barrier makes
// new: a root of its own, or paths bound or mounted over the guest's.
func (b *Barrier) ownFiles(ctx context.Context, unit string) error {
	shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=RootDirectory",
		"--property=RootImage", "--property=BindPaths", "--property=BindReadOnlyPaths",
		"--property=TemporaryFileSystem", "--property=MountImages", "--value", unit)
	if err != nil {
		return fmt.Errorf("read %s: %w", unit, err)
	}

	if strings.TrimSpace(shown) != "" {
		return fmt.Errorf("%s sees files of its own where the barrier makes them new", unit)
	}

	return nil
}

// noOwnFiles refuses unless every unit among paths, but systemd and the agent, would
// see the guest's own files at every path, as ownFiles judges one, asked of systemd at
// once.
func (b *Barrier) noOwnFiles(ctx context.Context, paths []string) error {
	var units []string

	for _, p := range paths {
		if p != agentPath && p != systemdScope {
			units = append(units, filepath.Base(p))
		}
	}

	if len(units) == 0 {
		return nil
	}

	asked := []string{"RootDirectory", "RootImage", "BindPaths", "BindReadOnlyPaths", "TemporaryFileSystem",
		"MountImages"}

	args := []string{"show", "--property=Id"}
	for _, property := range asked {
		args = append(args, "--property="+property)
	}

	shown, err := b.output(ctx, commandBound, "systemctl", append(args, units...)...)
	if err != nil {
		return fmt.Errorf("read the units started again: %w", err)
	}

	blocks, err := properties(shown)
	if err != nil {
		return err
	}

	// EVERY UNIT ANSWERED, BY NAME, EVERY PROPERTY IN IT: a property or a unit missing is
	// not one without files of its own.
	if len(blocks) != len(units) {
		return errors.New("systemd did not answer for every unit started again")
	}

	for i, block := range blocks {
		if block["Id"] != units[i] || len(block) != len(asked)+1 {
			return fmt.Errorf("systemd's answer for %s is not whole", units[i])
		}

		for _, property := range asked {
			if value, ok := block[property]; !ok || value != "" {
				return fmt.Errorf("%s has a %s of its own, or cannot be told not to", units[i], property)
			}
		}
	}

	return nil
}

// properties reads `systemctl show` without --value: `Property=value` a line, a blank
// line between units, each unit's properties a map.
func properties(shown string) ([]map[string]string, error) {
	var (
		blocks []map[string]string
		block  map[string]string
	)

	for _, line := range strings.Split(strings.TrimRight(shown, "\n"), "\n") {
		if line == "" {
			block = nil

			continue
		}

		property, value, ok := strings.Cut(line, "=")
		if !ok || property == "" {
			return nil, errors.New("systemd answered what the barrier cannot read")
		}

		if block == nil {
			block = map[string]string{}
			blocks = append(blocks, block)
		}

		if _, twice := block[property]; twice {
			return nil, errors.New("systemd answered a property twice")
		}

		block[property] = value
	}

	return blocks, nil
}

// sshdOptions is the file Ubuntu's unit reads the SSH server's options from.
const sshdOptions = "/etc/default/ssh"

// sshdHostKeys is every host key the SSH server would load, as `sshd -T` reads its
// configuration, or none where the guest has no SSH server.
func (b *Barrier) sshdHostKeys(ctx context.Context) ([]string, error) {
	if _, err := os.Lstat(b.path(sshd)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	// ITS PRIVILEGE-SEPARATION DIRECTORY, which `sshd -T` requires and the unit's start
	// makes: the barrier makes it first.
	if err := os.MkdirAll(b.path("/run/sshd"), 0o755); err != nil {
		return nil, fmt.Errorf("make the SSH server's directory: %w", err)
	}

	shown, err := b.output(ctx, commandBound, sshd, "-T")
	if err != nil {
		return nil, fmt.Errorf("ask the SSH server for its configuration: %w", err)
	}

	var keys []string

	for _, line := range strings.Split(shown, "\n") {
		if keyword, args := sshdDirective(line); (keyword == "hostkey" || keyword == "hostcertificate") && len(args) > 0 {
			keys = append(keys, args...)
		}
	}

	return keys, nil
}

// sshdArgs is every argument the barrier accounts for in the SSH server's unit:
// Ubuntu's, and its options, which /etc/default/ssh must leave empty.
var sshdArgs = []string{"-D", "-i", "$SSHD_OPTS"}

// quoted is a directive the barrier does not read: one with a quote in it.
const quoted = "\x00quoted"

// sshdDirective is a line of the SSH server's configuration as OpenSSH reads it: its
// keyword, lowercased, ended by whitespace or "=", and its arguments. A comment or an
// empty line has none.
func sshdDirective(line string) (string, []string) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", nil
	}

	// A QUOTE, in a keyword or an argument, OpenSSH reads and the barrier does not.
	if strings.Contains(line, `"`) {
		return quoted, nil
	}

	end := strings.IndexAny(line, " \t=")
	if end < 0 {
		return strings.ToLower(line), nil
	}

	rest := strings.TrimLeft(line[end:], " \t")
	rest = strings.TrimLeft(strings.TrimPrefix(rest, "="), " \t")

	return strings.ToLower(line[:end]), strings.Fields(rest)
}

// execStarts is each command a unit starts, as systemd shows it: argv[]= of every
// ExecStart. A unit that is not loaded starts nothing.
func (b *Barrier) execStarts(ctx context.Context, unit string) ([]execStart, error) {
	shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ExecStart", "--value", unit)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", unit, err)
	}

	var starts []execStart

	// ONE RECORD A START, "{ path=... ; argv[]=... ; ... }", each read whole and on its
	// own: anything outside one, or a record without both, is a start the barrier cannot
	// read.
	for rest := strings.TrimSpace(shown); rest != ""; {
		record, tail, ok := strings.Cut(strings.TrimPrefix(rest, "{"), "}")
		if !strings.HasPrefix(rest, "{") || !ok {
			return nil, fmt.Errorf("%s starts a command the barrier cannot read", unit)
		}

		var start execStart

		for _, field := range strings.Split(record, " ; ") {
			field = strings.TrimSpace(field)

			if executable, isPath := strings.CutPrefix(field, "path="); isPath {
				start.path = executable
			} else if argv, isArgv := strings.CutPrefix(field, "argv[]="); isArgv {
				start.argv = strings.Fields(argv)
			}
		}

		if start.path == "" || len(start.argv) == 0 {
			return nil, fmt.Errorf("%s starts a command the barrier cannot read", unit)
		}

		starts = append(starts, start)
		rest = strings.TrimSpace(tail)
	}

	return starts, nil
}

// execStart is one command a unit starts: the executable systemd runs, which need not
// be its argv[0], and the arguments it passes.
type execStart struct {
	path string
	argv []string
}

// sshdConfigDir is where the SSH server's configuration includes more of it from.
const sshdConfigDir = "/etc/ssh/sshd_config.d"

// defaultHostKey reports whether a host key's path is one `ssh-keygen -A` makes.
func defaultHostKey(p string) bool {
	name, ok := strings.CutPrefix(p, "/etc/ssh/ssh_host_")

	return ok && strings.HasSuffix(name, "_key") && !strings.Contains(name, "/")
}

// identity is the digests of what makes this guest itself.
func (b *Barrier) identity() (guesthold.Identity, error) {
	machineID, err := b.digestOf(b.path("/etc/machine-id"))
	if err != nil {
		return guesthold.Identity{}, err
	}

	private, _, err := b.sshFiles()
	if err != nil {
		return guesthold.Identity{}, err
	}

	slices.Sort(private)

	keys := absent

	// THE KEYS' MATERIAL, not their comments: a key renamed is the same key.
	if len(private) > 0 {
		h := sha256.New()

		for _, k := range private {
			raw, err := readRegular(k + ".pub")
			if err != nil {
				return guesthold.Identity{}, err
			}

			h.Write([]byte(keyOf(raw) + "\n"))
		}

		keys = hex.EncodeToString(h.Sum(nil))[:16]
	}

	name, err := b.hostname()
	if err != nil {
		return guesthold.Identity{}, err
	}

	root, err := b.dockerRoot()
	if err != nil {
		return guesthold.Identity{}, err
	}

	docker, err := b.digestOf(b.path(root + "/engine-id"))
	if err != nil {
		return guesthold.Identity{}, err
	}

	return guesthold.Identity{MachineID: machineID, HostKeys: keys, Hostname: digest(name), Docker: docker}, nil
}

// digestOf is a file's digest, trimmed, or absent where there is no file.
func (b *Barrier) digestOf(path string) (string, error) {
	// A REGULAR FILE OR NONE: a FIFO or a device would hold the read, and the barrier
	// with it.
	raw, err := readRegular(path)
	if errors.Is(err, fs.ErrNotExist) {
		return absent, nil
	}

	if err != nil {
		return "", err
	}

	return digest(strings.TrimSpace(raw)), nil
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])[:16]
}

// restart starts again every running service but the agent, on the fork's identity and
// clock, and refuses unless each is running again, or for one ended, gone: the bus
// first, so the rest start again on the fork's own bus, then systemd
// re-executed, then the rest, then the engine's units (containerd, then dockerd), then
// the warm stack's containers through dockerd. It answers what of the warm stack the
// sweep is to leave.
func (b *Barrier) restart(ctx context.Context, paths []string, stack *warmStack, mark uint64) (warm, error) {
	order := slices.Clone(paths)
	slices.SortStableFunc(order, func(x, y string) int { return rank(x, stack) - rank(y, stack) })

	for _, p := range order {
		name := filepath.Base(p)

		switch {
		case p == agentPath:
			continue
		case p == systemdScope:
			if err := b.reexec(ctx); err != nil {
				return warm{}, err
			}

			continue
		case stack.scope(p):
			// A WARM CONTAINER COMES BACK THROUGH DOCKERD, below.
			continue
		}

		if ended[name] {
			if err := b.end(ctx, p); err != nil {
				return warm{}, err
			}

			continue
		}

		// THE WHOLE UNIT KILLED BEFORE IT STARTS AGAIN: a restart signals only the main
		// process where the unit says so (cron's and containerd's KillMode=process), and
		// what is left can fork children that start after any mark and hold what it held.
		// A cgroup's kill takes every process in it at once, children among them. But for
		// containerd under a warm stack: its children are the containers' shims, which its
		// cgroup's kill would end with every container; it is restarted by its main process,
		// and the sweep ends every shim of the golden's that is not a kept container's.
		if stack == nil || p != containerdService {
			if err := b.killUnit(ctx, p); err != nil {
				return warm{}, err
			}
		}

		if err := b.run(ctx, "systemctl", "restart", name); err != nil {
			return warm{}, fmt.Errorf("restart %s: %w", name, err)
		}

		if err := b.run(ctx, "systemctl", "is-active", "--quiet", name); err != nil {
			return warm{}, fmt.Errorf("%s is not running after its restart: %w", name, err)
		}
	}

	var kept warm

	if stack != nil {
		var err error
		if kept, err = b.warmUp(ctx, stack, mark); err != nil {
			return warm{}, err
		}
	}

	return kept, b.endWhatCame(ctx, paths)
}

// cameRounds is how many times the barrier ends what came while the services started
// again before it refuses: ending one unit can start another, and a chain longer than
// this is not the reference image's.
const cameRounds = 3

// endWhatCame ends whole every unit systemd started while the services started again, a
// round at a time until a round finds none: one restarted because a unit it requires
// was (systemd-networkd-wait-online with systemd-networkd, measured on the reference
// image 2026-12-01), a timer's, or one activated on the bus. It started before every
// service was the fork's and may have asked one still the golden's, so it is ended
// rather than started again, and what needs it starts it in a fork whose every service
// is its own. Anything but a service it can end is refused.
func (b *Barrier) endWhatCame(ctx context.Context, judged []string) error {
	for round := 0; ; round++ {
		came, err := b.cameSince(ctx, judged)
		if err != nil {
			return err
		}

		// NONE NOW: what systemd's jobs are still bringing is waited for, and looked for
		// once more. One already there is ended first, while its own job may still run:
		// a oneshot's start job lasts as long as it does.
		if len(came) == 0 {
			if err := b.drainJobs(ctx); err != nil {
				return err
			}

			if came, err = b.cameSince(ctx, judged); err != nil || len(came) == 0 {
				return err
			}
		}

		if round == cameRounds {
			return fmt.Errorf("units still came after %d rounds of ending them", cameRounds)
		}

		for _, p := range came {
			if err := b.end(ctx, p); err != nil {
				return err
			}
		}
	}
}

// cameSince is every unit that runs now and was not judged at the start, and every one
// the barrier ended that runs again, refusing one that is not a service it can end.
func (b *Barrier) cameSince(ctx context.Context, judged []string) ([]string, error) {
	now, err := b.running(ctx)
	if err != nil {
		return nil, err
	}

	// AN EMPTY VIEW IS NOT AN EMPTY GUEST (judge).
	if !slices.Contains(now, systemdScope) || !slices.Contains(now, agentPath) {
		return nil, errors.New("the cgroup hierarchy shows neither systemd nor the agent, so what runs cannot be told")
	}

	var came []string

	for _, p := range now {
		if slices.Contains(judged, p) && !ended[filepath.Base(p)] {
			continue
		}

		// A SERVICE, in system.slice, known or not: it is ended whole, so nothing of it
		// runs on, whatever it is. A timer's comes when systemd re-executes (measured:
		// podman-auto-update, in 1 of 48 forks). Never a scope or a cgroup no unit names,
		// which nothing ends whole.
		if !cameService(p) {
			return nil, fmt.Errorf("%s came while the services started again, and is no service the barrier can end", p)
		}

		came = append(came, p)
	}

	return came, nil
}

// UnfitBound bounds a golden's judgement at each greeting, well below the 10 s a node
// gives a greeting's exchange, the capture's locked one among them.
const UnfitBound = 5 * time.Second

// jobsWait bounds the wait for systemd's jobs to finish, and jobsPoll is how often they
// are asked for.
const (
	jobsWait = 15 * time.Second
	jobsPoll = 50 * time.Millisecond
)

// drainJobs waits until systemd has no job queued or running, or refuses at jobsWait.
func (b *Barrier) drainJobs(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, jobsWait)
	defer cancel()

	begun := time.Now()

	for waited := time.Duration(0); ; waited += jobsPoll {
		// NOTHING AT ALL WHEN THERE ARE NONE: "No jobs running." is the legend's.
		jobs, err := b.output(ctx, commandBound, "systemctl", "list-jobs", "--no-legend", "--no-pager")
		if err != nil {
			return fmt.Errorf("list systemd's jobs: %w", err)
		}

		if strings.TrimSpace(jobs) == "" {
			return nil
		}

		if waited >= jobsWait || b.since(begun) >= jobsWait || ctx.Err() != nil {
			return errors.New("systemd's jobs did not finish")
		}

		b.sleep(jobsPoll)
	}
}

// reexec re-executes systemd and proves it holds the fork's machine id: `systemctl
// daemon-reexec` succeeds on a bus connection it lost to the re-execution, which is not
// a re-execution proved, so systemd is asked over the bus, as any client would.
func (b *Barrier) reexec(ctx context.Context) error {
	if err := b.run(ctx, "systemctl", "daemon-reexec"); err != nil {
		return fmt.Errorf("re-execute systemd: %w", err)
	}

	return b.systemdHolds(ctx)
}

// systemdHolds proves systemd holds the machine id the barrier made, asked over the bus
// as any client asks it: not the file, which says what it was told, not what it holds.
func (b *Barrier) systemdHolds(ctx context.Context) error {
	answer, err := b.output(ctx, commandBound, "busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.DBus.Peer", "GetMachineId")
	if err != nil {
		return fmt.Errorf("ask systemd for its machine id: %w", err)
	}

	// `s "<id>"`, measured on the reference guest's busctl.
	fields := strings.Fields(answer)
	if len(fields) != 2 || fields[0] != "s" || strings.Trim(fields[1], `"`) != b.made.machineID {
		return errors.New("systemd does not hold the fork's machine id")
	}

	return nil
}

// killUnit kills every process in a unit's cgroup at once. A unit with no cgroup holds
// none.
func (b *Barrier) killUnit(ctx context.Context, p string) error {
	name := filepath.Base(p)

	group, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ControlGroup", "--value", name)
	if err != nil {
		return fmt.Errorf("find %s's cgroup: %w", name, err)
	}

	group = strings.TrimSpace(group)

	// A UNIT SYSTEMD GIVES NO CGROUP holds no process only if the cgroup the barrier found
	// is gone or empty: one systemd does not own is not one it ended.
	if group == "" {
		populated, err := cgroupPopulated(b.path(filepath.Join(cgroupRoot, p)))
		if errors.Is(err, fs.ErrNotExist) {
			if _, lerr := os.Lstat(b.path(filepath.Join(cgroupRoot, p))); errors.Is(lerr, fs.ErrNotExist) {
				return nil
			}
		}

		if err != nil || populated {
			return fmt.Errorf("%s holds processes in a cgroup systemd does not name as its own", name)
		}

		return nil
	}

	// THE CGROUP SYSTEMD NAMES IS THE ONE FOUND, or the barrier would kill one cgroup and
	// judge another.
	if group != "/"+p {
		return fmt.Errorf("systemd's cgroup for %s is not the one the barrier found", name)
	}

	if err := killGroup(b.path(filepath.Join(cgroupRoot, group))); err != nil {
		return fmt.Errorf("kill %s: %w", name, err)
	}

	return nil
}

// end ends a service without waiting on anything the golden had it doing: what it was
// doing is the golden's, on connections a fork does not have, and a graceful stop waits
// on it. Its stop is asked for first, so a Restart= setting does not start it again;
// then every process in its cgroup is killed, by the cgroup's own cgroup.kill
// (`systemctl kill` refuses a unit whose stop has begun, measured on systemd 255); then
// the stop is waited for, which proves none is left; and a failure the kill left is
// cleared, so the fork is not counted degraded for it.
func (b *Barrier) end(ctx context.Context, p string) error {
	name := filepath.Base(p)

	if err := b.run(ctx, "systemctl", "stop", "--no-block", name); err != nil {
		return fmt.Errorf("end %s: %w", name, err)
	}

	if err := b.killUnit(ctx, p); err != nil {
		return fmt.Errorf("end %s: %w", name, err)
	}

	for _, step := range [][]string{{"stop", name}, {"reset-failed", name}} {
		if err := b.run(ctx, "systemctl", step...); err != nil {
			return fmt.Errorf("end %s: %w", name, err)
		}
	}

	return nil
}

// onDemandSockets is the sockets the reference image starts a service from on demand
// (snapd's and podman's): what the golden left queued on one would start that service
// to serve the golden's request, in every fork.
var onDemandSockets = []string{"podman.socket", "snapd.socket"}

// quietBound bounds every stop the golden's quiet makes, together: with the boot's own
// settle it stays inside the time a node waits for a golden to reach its hold.
const quietBound = 4 * time.Minute

// quiet stops every on-demand socket that is listening, in the golden, once its boot
// has settled, and answers those it stopped: a fork resumes with none listening, so
// nothing queued on one is served before the barrier has proved the fork and opened it
// again. A socket in any state but listening or stopped cannot be told, and is not
// quieted. A stop not proved done in its bound is could-not-tell, never assumed done.
func (b *Barrier) quiet(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, quietBound)
	defer cancel()

	var stopped []string

	for _, socket := range onDemandSockets {
		state, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ActiveState", "--value", socket)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", socket, err)
		}

		switch strings.TrimSpace(state) {
		case "inactive":
			continue
		case "active":
		default:
			return nil, fmt.Errorf("%s is %s, which the barrier cannot quiet", socket, strings.TrimSpace(state))
		}

		bound, err := b.stopBound(ctx, socket)
		if err != nil {
			return nil, err
		}

		if _, err := b.output(ctx, bound, "systemctl", "stop", socket); err != nil {
			return nil, fmt.Errorf("stop %s in %s: %w", socket, bound, err)
		}

		stopped = append(stopped, socket)
	}

	return stopped, b.stillQuiet(ctx)
}

// stopBound is how long the stop of socket is given (#1110): commandBound, and twice the
// stop timeout of every unit it starts, which a socket's stop stops first and systemd
// ends by its kill signal once that timeout passes, waiting as long again for it to go.
// Measured on the reference node's guests at a host load average of 39 to 42
// (2026-12-01), snapd.socket's stop took 3 to 15 seconds with snapd.service running and
// a stop timeout of 90 seconds; under a golden build's own load it has passed 30. A unit
// whose stop systemd does not bound is given what is left of quietBound; one whose
// timeout cannot be read is could-not-tell.
func (b *Barrier) stopBound(ctx context.Context, socket string) (time.Duration, error) {
	triggers, err := b.output(ctx, commandBound, "systemctl", "show", "--property=Triggers", "--value", socket)
	if err != nil {
		return 0, fmt.Errorf("read what %s starts: %w", socket, err)
	}

	bound := commandBound

	for _, unit := range strings.Fields(triggers) {
		shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=TimeoutStopUSec", "--value", unit)
		if err != nil {
			return 0, fmt.Errorf("read how long %s may take to stop: %w", unit, err)
		}

		timeout, bounded, err := systemdSpan(strings.TrimSpace(shown))
		if err != nil {
			return 0, fmt.Errorf("read how long %s may take to stop: %w", unit, err)
		}

		if !bounded {
			return quietBound, nil
		}

		bound += 2 * timeout
	}

	return min(bound, quietBound), nil
}

// systemdSpan reads a time span as systemctl show prints one ("1min 30s", "90s", "100ms",
// "infinity"), and whether it is bounded at all.
func systemdSpan(s string) (time.Duration, bool, error) {
	if s == "infinity" {
		return 0, false, nil
	}

	if s == "" {
		return 0, false, errors.New("no time span")
	}

	units := []struct {
		suffix string
		unit   time.Duration
	}{
		{"month", 30*24*time.Hour + 10*time.Hour + 30*time.Minute}, {"min", time.Minute}, {"ms", time.Millisecond},
		{"us", time.Microsecond}, {"y", 365*24*time.Hour + 6*time.Hour}, {"w", 7 * 24 * time.Hour},
		{"d", 24 * time.Hour}, {"h", time.Hour}, {"s", time.Second},
	}

	var total time.Duration

	for _, field := range strings.Fields(s) {
		matched := false

		for _, u := range units {
			digits, ok := strings.CutSuffix(field, u.suffix)
			if !ok || digits == "" {
				continue
			}

			n, err := strconv.ParseUint(digits, 10, 32)
			if err != nil {
				continue
			}

			total += time.Duration(n) * u.unit
			matched = true

			break
		}

		if !matched {
			if s == "0" {
				return 0, true, nil
			}

			return 0, false, fmt.Errorf("%q is not a time span systemctl prints", s)
		}
	}

	return total, true, nil
}

// stillQuiet refuses unless every on-demand socket is stopped, or could not tell.
func (b *Barrier) stillQuiet(ctx context.Context) error {
	for _, socket := range onDemandSockets {
		state, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ActiveState", "--value", socket)
		if err != nil {
			return fmt.Errorf("read %s: %w", socket, err)
		}

		if strings.TrimSpace(state) != "inactive" {
			return fmt.Errorf("%s is %s", socket, strings.TrimSpace(state))
		}
	}

	return nil
}

// reopen starts each socket the golden quieted again, proved listening.
func (b *Barrier) reopen(ctx context.Context, sockets []string) error {
	for _, socket := range sockets {
		for _, step := range [][]string{{"start", socket}, {"is-active", "--quiet", socket}} {
			if err := b.run(ctx, "systemctl", step...); err != nil {
				return fmt.Errorf("open %s again: %w", socket, err)
			}
		}
	}

	return nil
}

// cgroupRoot is where the guest's cgroup hierarchy is mounted.
const cgroupRoot = "/sys/fs/cgroup"

// killGroup kills every process in the cgroup at dir, and in every cgroup below it, at
// once. A cgroup already gone holds nothing.
func killGroup(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return goneUnlessThere(dir)
	}

	if err != nil {
		return fmt.Errorf("open its cgroup: %w", err)
	}

	// A CGROUP REMOVED BETWEEN THE OPEN AND THE WRITE answers ENOENT to the write
	// (measured on ubuntu-01's 6.1 guest, 2026-12-01): its stop ended it first.
	_, werr := f.WriteString("1")
	if errors.Is(werr, fs.ErrNotExist) || errors.Is(werr, syscall.ENODEV) {
		werr = goneUnlessThere(dir)
	}

	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("kill its cgroup: %w", err)
	}

	return nil
}

// goneUnlessThere answers nil for a cgroup that is gone and refuses one still there: a
// control file that cannot be found says the cgroup is gone only once it is.
func goneUnlessThere(dir string) error {
	_, err := os.Lstat(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	default:
		return fmt.Errorf("the cgroup %s is there and its control file is not", filepath.Base(dir))
	}
}

// clockTicks is USER_HZ, the unit /proc gives a process's start in since boot: 100 on
// every architecture Linux runs a guest on.
const clockTicks = 100

// sweepWait bounds waiting for what the sweep killed to be gone, and sweepPoll is how
// often it looks.
const (
	sweepWait = 5 * time.Second
	sweepPoll = 100 * time.Millisecond
)

// uptimeTicks is the time since the guest booted, in the ticks /proc gives a process's
// start in. A restore does not move it: the guest's clocks go on from the capture.
func (b *Barrier) uptimeTicks() (uint64, error) {
	raw, err := readRegular(b.path("/proc/uptime"))
	if err != nil {
		return 0, err
	}

	// EXACT HUNDREDTHS, as the kernel writes them: a float would put 256.03 at 25602.
	first, _, _ := strings.Cut(strings.TrimSpace(raw), " ")
	whole, frac, _ := strings.Cut(first, ".")

	seconds, err := strconv.ParseUint(whole, 10, 64)
	if err != nil || len(frac) != 2 {
		return 0, errors.New("/proc/uptime is not an uptime")
	}

	hundredths, err := strconv.ParseUint(frac, 10, 64)
	if err != nil {
		return 0, errors.New("/proc/uptime is not an uptime")
	}

	return seconds*clockTicks + hundredths, nil
}

// startOf is when process pid started, in ticks since boot, and whether it is there to
// say: a process that ended has no start.
func (b *Barrier) startOf(pid int) (uint64, bool, error) {
	p, ok, err := b.statOf(pid)

	return p.start, ok, err
}

// kernelThread is PF_KTHREAD among a process's flags: a thread of the kernel's own,
// which no userspace program is.
const kernelThread = 0x00200000

// proc is what the barrier reads of a process: when it started, in ticks since boot,
// and its flags.
type proc struct {
	start uint64
	flags uint64
	ppid  int
}

// statOf is process pid's start and flags, and whether it is there to say: a process
// that ended has none.
func (b *Barrier) statOf(pid int) (proc, bool, error) {
	raw, err := os.ReadFile(b.path("/proc/" + strconv.Itoa(pid) + "/stat"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return proc{}, false, nil
	}

	if err != nil {
		return proc{}, false, err
	}

	// THE NAME IS THE PROCESS'S OWN, between the first '(' and the last ')', and may hold
	// either: the parent is the 4th field, the flags the 9th and the start the 22nd, the
	// 2nd, the 7th and the 20th after it.
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return proc{}, false, fmt.Errorf("process %d's stat has no name", pid)
	}

	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return proc{}, false, fmt.Errorf("process %d's stat is short", pid)
	}

	flags, ferr := strconv.ParseUint(fields[6], 10, 64)
	start, serr := strconv.ParseUint(fields[19], 10, 64)
	ppid, perr := strconv.Atoi(fields[1])

	if err := errors.Join(ferr, serr, perr); err != nil {
		return proc{}, false, fmt.Errorf("process %d's stat: %w", pid, err)
	}

	return proc{start: start, flags: flags, ppid: ppid}, true, nil
}

// userProcesses is every process in a cgroup's own cgroup.procs that is not a thread of
// the kernel's.
func (b *Barrier) userProcesses(ctx context.Context, group string) ([]process, error) {
	procs, err := os.ReadFile(filepath.Join(group, "cgroup.procs"))
	if err != nil {
		return nil, err
	}

	var user []process

	for _, line := range strings.Fields(string(procs)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		pid, err := strconv.Atoi(line)
		if err != nil {
			return nil, errors.New("a cgroup holds a process that is not a number")
		}

		p, ok, err := b.statOf(pid)
		if err != nil {
			return nil, err
		}

		if ok && p.flags&kernelThread == 0 {
			user = append(user, process{pid: pid, start: p.start})
		}
	}

	return user, nil
}

// process is a userspace process found in a cgroup, and when it started.
type process struct {
	pid   int
	start uint64
}

// survivor is a process the golden started, found in a cgroup, named by its path below
// the hierarchy's root.
type survivor struct {
	group string
	pid   int
	start uint64
}

// sweptAside is what may go on running from the golden: systemd itself, re-executed in
// place with the pid it booted with, and the agent this barrier runs under, which is
// blocked on it.
func sweptAside(group string) bool {
	return group == systemdScope || group == agentPath || strings.HasPrefix(group, agentPath+"/")
}

// survivors is every process in the guest's cgroups that started before mark, but those
// swept aside.
func (b *Barrier) survivors(ctx context.Context, mark uint64) ([]survivor, error) {
	root := b.path(cgroupRoot)

	var found []survivor

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		// A CGROUP REMOVED WHILE IT IS WALKED held nothing by then; the hierarchy itself
		// gone is a guest whose processes cannot be told.
		if errors.Is(err, fs.ErrNotExist) && path != root {
			return nil
		}

		if err != nil {
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		if !d.IsDir() {
			return nil
		}

		group := ""
		if path != root {
			group = strings.TrimPrefix(path, root+string(filepath.Separator))
		}

		if sweptAside(group) {
			return fs.SkipDir
		}

		// THE ROOT'S OWN are the kernel's threads, and any userspace process put there.
		pids, err := b.userProcesses(ctx, path)
		if errors.Is(err, fs.ErrNotExist) && path != root {
			return goneUnlessThere(path)
		}

		if err != nil {
			return fmt.Errorf("read the processes of %q: %w", group, err)
		}

		for _, p := range pids {
			// THE MARK'S OWN TICK IS THE GOLDEN'S: /proc counts in ticks, so a process
			// that started in it may have started before it.
			if p.start <= mark {
				found = append(found, survivor{group: group, pid: p.pid, start: p.start})
			}
		}

		return nil
	})

	return found, err
}

// unitOf is the path of the unit a cgroup is, or is below, or nothing for one no unit
// names.
func unitOf(group string) string {
	parts := strings.Split(group, "/")
	for i, part := range parts {
		if isUnit(part) {
			return strings.Join(parts[:i+1], "/")
		}
	}

	return ""
}

// sweep ends what the golden started that the barrier's restarts left running, and
// refuses unless nothing is left but what is swept aside: a restart signals only a
// unit's main process where it says so (cron's and containerd's KillMode=process), so
// what they had started goes on. A process the golden started anywhere but in a unit
// the barrier started again it does not know, and is refused, not killed. A unit
// started while the barrier ran, by a timer the clock's step fired among them, holds
// only processes started after the mark, which are the fork's.
func (b *Barrier) sweep(ctx context.Context, mark, settled uint64, restarted []string, kept warm) error {
	begun := time.Now()

	for waited := time.Duration(0); ; waited += sweepPoll {
		found, err := b.survivors(ctx, settled)
		if err != nil {
			return err
		}

		var golden []survivor

		for _, s := range found {
			unit := unitOf(s.group)

			switch {
			case kept.keptScopes[unit], s.group == containerdService && kept.keptShims[s.pid]:
				// A WARM CONTAINER WHOSE SERVICE KEEPS ITS PROCESS, and that process's shim.
			case unit != "" && slices.Contains(restarted, unit) && s.start > mark:
				// STARTED AGAIN BY THE BARRIER, on the fork's identity.
			case unit != "" && slices.Contains(restarted, unit):
				golden = append(golden, s)
			default:
				return fmt.Errorf("a process started before the bus and systemd were the fork's runs in %s, "+
					"which the barrier did not start again", s.group)
			}
		}

		if len(golden) == 0 {
			return nil
		}

		// BOUNDED BY WHAT PASSED, not only by what was slept.
		if waited >= sweepWait || b.since(begun) >= sweepWait {
			return fmt.Errorf("%d processes the golden started are still running after they were killed, in %s",
				len(golden), golden[0].group)
		}

		for _, s := range golden {
			same := func() bool {
				start, ok, err := b.startOf(s.pid)

				return err == nil && ok && start == s.start
			}

			if err := b.kill(s.pid, same); err != nil {
				return fmt.Errorf("kill a process the golden started in %s: %w", s.group, err)
			}
		}

		b.sleep(sweepPoll)
	}
}

// tick is one of the ticks /proc counts a process's start in.
const tick = time.Second / clockTicks

// past reads the guest's uptime in ticks, then waits out that tick, so every process
// started after it returns started in a later one.
func (b *Barrier) past() (uint64, error) {
	at, err := b.uptimeTicks()
	if err != nil {
		return 0, err
	}

	b.sleep(tick)

	return at, nil
}

// newcomers refuses a unit running now that the barrier did not start again, unless
// systemd says it was started after settled: a cgroup no unit names, a unit systemd
// cannot date, or one it started earlier.
func (b *Barrier) newcomers(ctx context.Context, names []string, settled uint64) error {
	now, err := b.running(ctx)
	if err != nil {
		return err
	}

	// AN EMPTY VIEW IS NOT AN EMPTY GUEST, at the end as at the start (judge).
	if !slices.Contains(now, systemdScope) || !slices.Contains(now, agentPath) {
		return errors.New("the cgroup hierarchy shows neither systemd nor the agent, so what runs cannot be told")
	}

	var came []string

	for _, p := range now {
		if slices.Contains(names, p) {
			continue
		}

		if unitOf(p) != p {
			return fmt.Errorf("a process runs in %s, which no unit names", p)
		}

		// A SCOPE IS PROCESSES SOMETHING ELSE STARTED and handed to systemd: a child of a
		// service of the golden's, forked before that service was started again, among
		// them, which its start says nothing about.
		if strings.HasSuffix(p, ".scope") {
			return fmt.Errorf("a scope, %s, came while the barrier ran", p)
		}

		name := filepath.Base(p)

		group, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ControlGroup", "--value", name)
		if err != nil || strings.TrimSpace(group) != "/"+p {
			return fmt.Errorf("systemd's cgroup for %s is not the one the barrier found", name)
		}

		shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=InactiveExitTimestampMonotonic",
			"--value", name)
		if err != nil {
			return fmt.Errorf("ask when %s was started: %w", name, err)
		}

		// MICROSECONDS SINCE BOOT, beside the mark's ticks: from the tick after the mark's,
		// since the mark says only which tick the bus and systemd became the fork's in.
		started, err := strconv.ParseUint(strings.TrimSpace(shown), 10, 64)
		if err != nil || started == 0 || started < (settled+1)*uint64(tick/time.Microsecond) {
			return fmt.Errorf("%s was started before the bus and systemd were the fork's, or when cannot be told", name)
		}

		came = append(came, p)
	}

	// A NEWCOMER SEES THE FILES THE BARRIER MADE, as every unit started again does.
	return b.noOwnFiles(ctx, came)
}

// stillActive refuses unless every unit started again, but those ended, is running.
func (b *Barrier) stillActive(ctx context.Context, paths []string) error {
	for _, p := range paths {
		// EACH ITS OWN: `systemctl is-active` succeeds when any one it is given is.
		if name := filepath.Base(p); p != agentPath && p != systemdScope && !ended[name] {
			if err := b.run(ctx, "systemctl", "is-active", "--quiet", name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}

	return nil
}

// rank orders the restarts by a unit's path: the bus, then systemd, then the rest, then,
// under a warm stack, containerd and dockerd, which start again on everything else of the
// fork's and keep its containers.
func rank(p string, stack *warmStack) int {
	switch {
	case p == "system.slice/"+busService:
		return 0
	case p == systemdScope:
		return 1
	case stack != nil && p == containerdService:
		return 3
	case stack != nil && p == dockerService:
		return 4
	default:
		return 2
	}
}

// parseRecord reads one record of /dev/kmsg:
// "PRIORITY,SEQUENCE,TIMESTAMP,FLAGS;MESSAGE", the message up to the first newline, and
// after it lines of the record's dictionary, which are not the message. The header
// holds no ';', so the first ends it; the kernel escapes a newline or anything
// unprintable in the message itself.
func parseRecord(raw []byte) (Record, bool) {
	head, rest, ok := strings.Cut(string(raw), ";")
	if !ok {
		return Record{}, false
	}

	fields := strings.Split(head, ",")
	if len(fields) < 4 {
		return Record{}, false
	}

	// THE KERNEL'S OWN, facility 0: a process with /dev/kmsg open for writing can log a
	// record with any message, under a facility of its own.
	priority, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || priority>>3 != 0 {
		return Record{}, false
	}

	seq, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return Record{}, false
	}

	message, _, _ := strings.Cut(rest, "\n")

	return Record{Seq: seq, Message: message}, true
}

// Units is every unit with a process in it, by name, read from the cgroup hierarchy of
// the guest whose root is guest: what runs, whatever state systemd gives its unit, a
// oneshot that left a daemon behind and a unit still starting among them. A unit's own
// cgroups below it are its own, and a slice is only the units in it. A process anywhere
// else, in a cgroup no unit names, in a slice itself or in the root cgroup but for the
// kernel's own threads, is reported by its cgroup's path, "/" for the root, which no
// table knows, so a guest running one is refused rather than judged by what it is not.
func Units(ctx context.Context, guest string) ([]string, error) {
	b := &Barrier{root: guest}
	dir := b.path(cgroupRoot)

	root, err := b.userProcesses(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("read the root cgroup's processes: %w", err)
	}

	var units []string

	if len(root) > 0 {
		units = append(units, "/")
	}

	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		if !d.IsDir() || path == dir {
			return nil
		}

		name := d.Name()

		switch {
		case strings.HasSuffix(name, ".slice"):
			procs, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
			if err != nil {
				return fmt.Errorf("read %s's cgroup: %w", name, err)
			}

			if strings.TrimSpace(string(procs)) != "" {
				units = append(units, strings.TrimPrefix(path, dir+string(filepath.Separator)))
			}

			return nil
		case isUnit(name):
			if populated, err := cgroupPopulated(path); err != nil {
				return err
			} else if populated {
				units = append(units, strings.TrimPrefix(path, dir+string(filepath.Separator)))
			}
		default:
			if populated, err := cgroupPopulated(path); err != nil {
				return err
			} else if populated {
				units = append(units, strings.TrimPrefix(path, dir+string(filepath.Separator)))
			}
		}

		return fs.SkipDir
	})
	if err != nil {
		return nil, err
	}

	slices.Sort(units)

	return units, nil
}

// isUnit reports whether a cgroup's name is a systemd unit's that runs processes.
func isUnit(name string) bool {
	for _, suffix := range []string{".service", ".scope", ".mount", ".socket", ".swap"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}

	return false
}

// cgroupPopulated reports whether the cgroup at path, or one below it, holds a process.
func cgroupPopulated(path string) (bool, error) {
	events, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
	if err != nil {
		return false, fmt.Errorf("read %s's cgroup: %w", filepath.Base(path), err)
	}

	switch populated, _ := cgroupField(string(events), "populated"); populated {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, fmt.Errorf("%s's cgroup does not say whether it holds a process", filepath.Base(path))
	}
}

// cgroupField is a key's value in a cgroup's flat keyed file.
func cgroupField(content, key string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == key {
			return v, true
		}
	}

	return "", false
}

// readRegular reads a file that must be a regular file, opened once without following a
// link and without waiting: a FIFO, a device or a link would hold the read or answer
// for another file.
func readRegular(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}

	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return "", err
	}

	if len(raw) > maxFile {
		return "", fmt.Errorf("%s is larger than any file the barrier reads", filepath.Base(path))
	}

	return string(raw), nil
}

// maxFile bounds a file the barrier reads: an identity, a key's public half, a
// configuration.
const maxFile = 1 << 20

// path is p under the guest's root.
func (b *Barrier) path(p string) string { return filepath.Join(b.root, p) }

// writeFile installs content at path with mode by a rename, so a reader never sees half
// of it.
func writeFile(path, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}

	_, werr := tmp.WriteString(content)

	if err := errors.Join(werr, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}

	if err := os.Rename(tmp.Name(), path); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}

	return nil
}
