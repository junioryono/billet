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
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	sleep   func(time.Duration)
	logger  *slog.Logger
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

	if _, why := b.judge(ctx); why != "" {
		return why
	}

	if b.heldDeviceKey() {
		b.logger.Warn("snapd holds a key of the device's own, which every fork would share, so this guest " +
			"cannot be a golden")

		return guesthold.RefusedIdentity
	}

	return ""
}

// judge answers what runs in the guest, or refuses one running a unit the barrier does
// not know, or whose units it could not list.
func (b *Barrier) judge(ctx context.Context) ([]string, string) {
	names, err := b.running(ctx)
	if err != nil {
		b.logger.Warn("could not list what runs in the guest", "error", err)

		return nil, guesthold.RefusedServices
	}

	if unknown := unknownServices(names); len(unknown) > 0 {
		b.logger.Warn("the guest runs services the barrier does not know", "services", unknown)

		return nil, guesthold.RefusedServices
	}

	return names, ""
}

// Prove makes this fork unique against its node's time, host, read at received on this
// guest's monotonic clock, and answers its new identity, or the closed reason it could
// not. It is run until it passes (guesthold.Fork).
//
// IN THIS ORDER: the reseed before anything is drawn from the kernel's random; what
// runs judged before anything is changed; the identity before the clock, because a step
// of the wall clock fires every timer that came due while the golden waited, and what
// they start must start as the fork; every service started again last, on the fork's
// identity and clock.
func (b *Barrier) Prove(ctx context.Context, host, received time.Time) (guesthold.Identity, string) {
	ctx, cancel := context.WithTimeout(ctx, barrierBound)
	defer cancel()

	if !b.reseeded() {
		return guesthold.Identity{}, guesthold.RefusedReseed
	}

	names, why := b.judge(ctx)
	if why != "" {
		return guesthold.Identity{}, why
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

	if !b.clockCurrent(host, received) {
		return guesthold.Identity{}, guesthold.RefusedClock
	}

	if err := b.restart(ctx, names); err != nil {
		b.logger.Warn("a service did not come back on the fork's identity", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	if err := writeFile(b.path(MarkerPath), id.String()+"\n", 0o644); err != nil {
		b.logger.Warn("could not mark this fork unique", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	return id, ""
}

// unknownServices is what runs that the barrier does not know: every service is started
// again by it, so it knows each by whether it may be (internal), and refuses one it has
// not been measured against.
func unknownServices(names []string) []string {
	var unknown []string

	for _, name := range names {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}

	return unknown
}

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
	"systemd-resolved.service":  true,
	"systemd-timedated.service": true,
	"systemd-timesyncd.service": true,
	"systemd-udevd.service":     true,
	"udisks2.service":           true,
}

// ended is every known service whose work in the golden means nothing in a fork and
// which a booted guest is often found without: one started on demand, from a socket,
// that stops on its own when idle, or a boot's job that ends on its own. Each is ended
// rather than started again (end), and any next start is the fork's. podman's API
// service ends itself five seconds after its last request; snapd's restart, and its
// stop, were measured waiting past commandBound on what the golden had begun, with five
// and ten forks restored at once on ubuntu-01 (2026-12-01); dmesg copies the boot's
// kernel log to /var/log/dmesg and exits, and was found still copying at one golden's
// hold in 24.
var ended = map[string]bool{"dmesg.service": true, "podman.service": true, "snapd.service": true}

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
func (b *Barrier) reseeded() bool {
	if !b.held {
		b.logger.Warn("the hold read no record of the kernel's log, so a reseed cannot be proved")

		return false
	}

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

		if waited >= reseedWait {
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

	// ONE ID WHEREVER IT IS READ, each file read back: a link is to /etc/machine-id, read
	// back already, and is read no further, for it names a path in the guest's root.
	written := []string{"/etc/machine-id"}

	info, err := os.Lstat(b.path(dbusMachineID))

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read D-Bus's machine id: %w", err)
	case info.Mode().IsRegular():
		if err := writeFile(b.path(dbusMachineID), id+"\n", 0o444); err != nil {
			return fmt.Errorf("write D-Bus's machine id: %w", err)
		}

		written = append(written, dbusMachineID)
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(b.path(dbusMachineID))
		if err != nil {
			return fmt.Errorf("read D-Bus's machine id: %w", err)
		}

		if target != "/etc/machine-id" && target != "../../../etc/machine-id" {
			return errors.New("D-Bus's machine id is a link somewhere other than /etc/machine-id")
		}
	default:
		return errors.New("D-Bus's machine id is neither a file nor a link")
	}

	for _, path := range written {
		raw, err := os.ReadFile(b.path(path))
		if err != nil || strings.TrimSpace(string(raw)) != id {
			return fmt.Errorf("%s is not the fork's machine id", path)
		}
	}

	return nil
}

// hostKeys replaces the SSH host keys the image carried with new ones of the same
// types, and makes none where it carried none. Each type it removed must come back as
// a private key whose public half is the one beside it.
func (b *Barrier) hostKeys(ctx context.Context) error {
	keys, err := filepath.Glob(b.path("/etc/ssh/ssh_host_*_key"))
	if err != nil {
		return fmt.Errorf("list the SSH host keys: %w", err)
	}

	if len(keys) == 0 {
		return nil
	}

	all, err := filepath.Glob(b.path("/etc/ssh/ssh_host_*"))
	if err != nil {
		return fmt.Errorf("list the SSH host keys: %w", err)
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

	for _, private := range keys {
		pub, err := os.ReadFile(private + ".pub")
		if err != nil {
			return fmt.Errorf("the SSH host key %s did not come back: %w", filepath.Base(private), err)
		}

		derived, err := b.output(ctx, commandBound, "ssh-keygen", "-y", "-f", private)
		if err != nil {
			return fmt.Errorf("the SSH host key %s did not come back whole: %w", filepath.Base(private), err)
		}

		if keyOf(derived) == "" || keyOf(derived) != keyOf(string(pub)) {
			return fmt.Errorf("the SSH host key %s is not the one beside it", filepath.Base(private))
		}
	}

	return nil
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

	if err := b.setHost(name); err != nil {
		return fmt.Errorf("set the hostname: %w", err)
	}

	if err := writeFile(b.path("/etc/hostname"), name+"\n", 0o644); err != nil {
		return fmt.Errorf("write /etc/hostname: %w", err)
	}

	hosts, err := os.ReadFile(b.path("/etc/hosts"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read /etc/hosts: %w", err)
	}

	lines := strings.Split(string(hosts), "\n")
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") || !slices.Contains(fields[1:], old) {
			continue
		}

		for j := 1; j < len(fields); j++ {
			if fields[j] == old {
				fields[j] = name
			}
		}

		lines[i] = strings.Join(fields, " ")
	}

	if err := writeFile(b.path("/etc/hosts"), strings.Join(lines, "\n"), 0o644); err != nil {
		return fmt.Errorf("write /etc/hosts: %w", err)
	}

	return nil
}

// dockerIdentity gives the Docker engine a new identity before it first starts in the
// fork: the engine-id it keeps under its root, which the image carried and every guest
// of it shared (measured), and the key older engines kept.
func (b *Barrier) dockerIdentity() error {
	if _, err := os.Stat(b.path("/var/lib/docker")); errors.Is(err, fs.ErrNotExist) {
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

	if err := writeFile(b.path("/var/lib/docker/engine-id"), uuid, 0o600); err != nil {
		return fmt.Errorf("write Docker's engine id: %w", err)
	}

	if err := os.Remove(b.path("/etc/docker/key.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove Docker's key: %w", err)
	}

	return nil
}

// identity is the digests of what makes this guest itself.
func (b *Barrier) identity() (guesthold.Identity, error) {
	machineID, err := b.digestOf(b.path("/etc/machine-id"))
	if err != nil {
		return guesthold.Identity{}, err
	}

	pubs, err := filepath.Glob(b.path("/etc/ssh/ssh_host_*_key.pub"))
	if err != nil {
		return guesthold.Identity{}, err
	}

	slices.Sort(pubs)

	keys := absent

	if len(pubs) > 0 {
		h := sha256.New()

		for _, pub := range pubs {
			raw, err := os.ReadFile(pub)
			if err != nil {
				return guesthold.Identity{}, err
			}

			h.Write(raw)
		}

		keys = hex.EncodeToString(h.Sum(nil))[:16]
	}

	name, err := b.hostname()
	if err != nil {
		return guesthold.Identity{}, err
	}

	docker, err := b.digestOf(b.path("/var/lib/docker/engine-id"))
	if err != nil {
		return guesthold.Identity{}, err
	}

	return guesthold.Identity{MachineID: machineID, HostKeys: keys, Hostname: digest(name), Docker: docker}, nil
}

// digestOf is a file's digest, trimmed, or absent where there is no file.
func (b *Barrier) digestOf(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return absent, nil
	}

	if err != nil {
		return "", err
	}

	return digest(strings.TrimSpace(string(raw))), nil
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])[:16]
}

// restart starts again every running service but the agent, on the fork's identity and
// clock, and refuses unless each is running again, or for one ended, gone: the bus
// first, so the rest start again on the fork's own bus, then systemd
// re-executed, then the rest.
func (b *Barrier) restart(ctx context.Context, running []string) error {
	order := slices.Clone(running)
	slices.SortStableFunc(order, func(x, y string) int { return rank(x) - rank(y) })

	for _, name := range order {
		switch name {
		case agentService:
			continue
		case systemdScope:
			if err := b.run(ctx, "systemctl", "daemon-reexec"); err != nil {
				return fmt.Errorf("re-execute systemd: %w", err)
			}

			continue
		}

		if ended[name] {
			if err := b.end(ctx, name); err != nil {
				return err
			}

			continue
		}

		if err := b.run(ctx, "systemctl", "restart", name); err != nil {
			return fmt.Errorf("restart %s: %w", name, err)
		}

		if err := b.run(ctx, "systemctl", "is-active", "--quiet", name); err != nil {
			return fmt.Errorf("%s is not running after its restart: %w", name, err)
		}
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
func (b *Barrier) end(ctx context.Context, name string) error {
	if err := b.run(ctx, "systemctl", "stop", "--no-block", name); err != nil {
		return fmt.Errorf("end %s: %w", name, err)
	}

	group, err := b.output(ctx, commandBound, "systemctl", "show", "--property=ControlGroup", "--value", name)
	if err != nil {
		return fmt.Errorf("end %s: %w", name, err)
	}

	// A UNIT WITH NO CGROUP has no process left to kill: its stop already ended it.
	if group = strings.TrimSpace(group); group != "" {
		if err := killGroup(b.path(filepath.Join(cgroupRoot, group))); err != nil {
			return fmt.Errorf("end %s: %w", name, err)
		}
	}

	for _, step := range [][]string{{"stop", name}, {"reset-failed", name}} {
		if err := b.run(ctx, "systemctl", step...); err != nil {
			return fmt.Errorf("end %s: %w", name, err)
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
		return nil
	}

	if err != nil {
		return fmt.Errorf("open its cgroup: %w", err)
	}

	// A CGROUP REMOVED BETWEEN THE OPEN AND THE WRITE answers ENOENT to the write
	// (measured on ubuntu-01's 6.1 guest, 2026-12-01): its stop ended it first.
	_, werr := f.WriteString("1")
	if errors.Is(werr, fs.ErrNotExist) || errors.Is(werr, syscall.ENODEV) {
		werr = nil
	}

	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("kill its cgroup: %w", err)
	}

	return nil
}

// rank orders the restarts: the bus, then systemd, then the rest.
func rank(name string) int {
	switch name {
	case busService:
		return 0
	case systemdScope:
		return 1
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

	seq, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return Record{}, false
	}

	message, _, _ := strings.Cut(rest, "\n")

	return Record{Seq: seq, Message: message}, true
}

// Units is every service and scope with a process in it, by name, read from the cgroup
// hierarchy mounted at dir: what runs, whatever state systemd gives its unit, a oneshot
// that left a daemon behind and a unit still starting among them. A unit's own cgroups
// below it are its own, and a slice is only the units in it.
func Units(dir string) ([]string, error) {
	var units []string

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() {
			return nil
		}

		name := d.Name()
		if !strings.HasSuffix(name, ".service") && !strings.HasSuffix(name, ".scope") {
			return nil
		}

		events, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
		if err != nil {
			return fmt.Errorf("read %s's cgroup: %w", name, err)
		}

		populated, ok := cgroupField(string(events), "populated")
		if !ok {
			return fmt.Errorf("%s's cgroup does not say whether it holds a process", name)
		}

		if populated == "1" {
			units = append(units, name)
		}

		return fs.SkipDir
	})
	if err != nil {
		return nil, err
	}

	slices.Sort(units)

	return units, nil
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
