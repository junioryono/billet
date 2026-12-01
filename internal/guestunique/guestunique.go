// Package guestunique is the barrier a restored fork passes before it is released
// (ADR-017, #938): every fork of one golden comes back holding the golden's machine id,
// host keys, hostname, Docker identity and userspace random state, so a fork still held
// at its hold proves the kernel reseeded from the VMGenID notification, makes its clock
// current from its node's time, regenerates its identity and restarts what read the old
// one, and only then may be released. It runs inside `billet guest hold`, which answers
// the node with what it proved (internal/guesthold).
//
// EVERY STEP PROVES OR REFUSES. A reseed not seen, a clock not current, an identity that
// came back the golden's, a service the barrier cannot classify or one that did not come
// back: each is a refusal, the fork stays held, and its node unwinds it. Could-not-tell
// is a refusal.
//
// A leaf: the standard library, x/sys/unix for the guest's kernel, and guesthold for the
// words it answers in.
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
	"strings"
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
	// current. The node's time arrives over vsock within microseconds of being read,
	// and a step lands within one; a second covers both with room.
	clockTolerance = time.Second
	// MarkerPath is the proof a fork passed the barrier, written last, for what starts
	// after the release to read: present only on a fork that is unique.
	MarkerPath = "/run/billet/unique"
	// absent is the digest of an identity the guest does not hold at all, before or
	// after: a guest with no Docker or no SSH host keys shares none.
	absent = "0000000000000000"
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

	log      func() ([]Record, error)
	now      func() time.Time
	since    func(time.Time) time.Duration
	setClock func(time.Time) error
	hostname func() (string, error)
	setHost  func(string) error
	random   io.Reader
	run      func(ctx context.Context, name string, args ...string) error
	running  func(ctx context.Context) ([]string, error)
	sleep    func(time.Duration)
	logger   *slog.Logger
}

// class is what the barrier does with a service running at the hold.
type class int

const (
	// cloneSafe is a service that holds nothing a fork must not share: no identity of
	// the machine's, no secret and no random state handed to anything.
	cloneSafe class = iota + 1
	// restartAfter is a service that read the machine id, the hostname or the clock
	// when it started, and is restarted once they are the fork's own.
	restartAfter
)

// services is every service the barrier knows, and what it does with each: what the
// reference runner image runs at its hold once its boot has finished, measured on
// ubuntu-01 on 2026-12-01 (docs/reference/records/workspace-snapshots.md). Any other
// running service refuses: a golden is never published, and a fork never released, with
// one the barrier has not classified (ADR-017, "No guess").
var services = map[string]class{
	// billet's own agent, waiting on this hold.
	"billet-agent.service": cloneSafe,
	// Hold nothing of the machine's: no identity, no secret, no random state they hand
	// to anything. haveged only mixes into the kernel's pool, which mixing cannot make
	// less random; containerd runs no container until the agent starts Docker after the
	// release; timedated and hostnamed-like services read what they report afresh.
	"cron.service":              cloneSafe,
	"polkit.service":            cloneSafe,
	"udisks2.service":           cloneSafe,
	"podman.service":            cloneSafe,
	"dbus.service":              cloneSafe,
	"haveged.service":           cloneSafe,
	"containerd.service":        cloneSafe,
	"ModemManager.service":      cloneSafe,
	"systemd-logind.service":    cloneSafe,
	"systemd-udevd.service":     cloneSafe,
	"systemd-resolved.service":  cloneSafe,
	"systemd-timedated.service": cloneSafe,
	// Each fork has a network namespace of its own and leases its address by MAC
	// (ADR-017), so networkd's DUID, from the machine id, names nothing it uses.
	"systemd-networkd.service": cloneSafe,
	// Name the machine in what they write, and the journal files it by machine id.
	"systemd-journald.service":  restartAfter,
	"rsyslog.service":           restartAfter,
	"systemd-hostnamed.service": restartAfter,
	// Keeps the clock's state, which the barrier just stepped.
	"systemd-timesyncd.service": restartAfter,
	// An application server the image enables: its workers started in the golden, so
	// they are started again in the fork, and nothing it serves comes of the golden's.
	"php8.3-fpm.service": restartAfter,
	// Started at boot or on demand, so at a hold or not by chance (measured both ways):
	// restarted in the fork, and a golden whose snapd made a key of the device's own,
	// which no restart replaces, is refused (snapdKey).
	"snapd.service": restartAfter,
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

// settleBound bounds waiting for the guest's boot to finish before a golden is judged.
const settleBound = 5 * time.Minute

// Settle waits for the guest's boot to finish, so what a golden is judged by, and
// captured with, is what it runs once booted and not the moment a node asked: services
// the image enables go on starting after the agent is at its hold (measured: the
// reference image's containerd, ModemManager and php-fpm). A boot that ends degraded
// has still finished; one still starting at the bound has not, and is judged as it is.
func (b *Barrier) Settle(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, settleBound)
	defer cancel()

	// ITS EXIT STATUS SAYS WHAT STATE THE BOOT ENDED IN, not whether it ended: a degraded
	// boot exits 1 and has finished.
	if err := b.run(ctx, "systemctl", "is-system-running", "--wait"); err != nil && ctx.Err() != nil {
		b.logger.Warn("the guest's boot had not finished at the bound; judging it as it is", "error", err)
	}
}

// Unfit says why this guest cannot be a golden: a running service the barrier has not
// classified, or one it could not list. Empty when it can be one.
func (b *Barrier) Unfit(ctx context.Context) string {
	names, err := b.running(ctx)
	if err != nil {
		b.logger.Warn("could not list the running services, so this guest cannot be a golden", "error", err)

		return guesthold.RefusedServices
	}

	if unknown := unclassified(names); len(unknown) > 0 {
		b.logger.Warn("running services the barrier cannot classify, so this guest cannot be a golden",
			"services", unknown)

		return guesthold.RefusedServices
	}

	if b.heldDeviceKey() {
		b.logger.Warn("snapd holds a key of the device's own, which every fork would share, so this guest cannot be a golden")

		return guesthold.RefusedIdentity
	}

	return ""
}

func unclassified(names []string) []string {
	var unknown []string

	for _, name := range names {
		if services[name] == 0 {
			unknown = append(unknown, name)
		}
	}

	return unknown
}

// Prove makes this fork unique against its node's time, host, read at received on this
// guest's monotonic clock, and answers its new identity, or the closed reason it could
// not. It is run once (guesthold.Fork).
func (b *Barrier) Prove(ctx context.Context, host, received time.Time) (guesthold.Identity, string) {
	if !b.reseeded() {
		return guesthold.Identity{}, guesthold.RefusedReseed
	}

	if !b.clockCurrent(host, received) {
		return guesthold.Identity{}, guesthold.RefusedClock
	}

	names, err := b.running(ctx)
	if err != nil {
		b.logger.Warn("could not list the running services", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	if unknown := unclassified(names); len(unknown) > 0 {
		b.logger.Warn("running services the barrier cannot classify", "services", unknown)

		return guesthold.Identity{}, guesthold.RefusedServices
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

	if err := b.restart(ctx, names); err != nil {
		b.logger.Warn("a service that read the golden's identity did not come back", "error", err)

		return guesthold.Identity{}, guesthold.RefusedServices
	}

	if err := writeFile(b.path(MarkerPath), id.String()+"\n", 0o644); err != nil {
		b.logger.Warn("could not mark this fork unique", "error", err)

		return guesthold.Identity{}, guesthold.RefusedIdentity
	}

	return id, ""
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
// does not move.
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

	if err := writeFile(b.path("/etc/machine-id"), machineID+"\n", 0o444); err != nil {
		return guesthold.Identity{}, fmt.Errorf("write the machine id: %w", err)
	}

	if err := b.hostKeys(ctx); err != nil {
		return guesthold.Identity{}, err
	}

	if err := b.rename(machineID); err != nil {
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
		// AN IDENTITY THE GUEST NEVER HELD it shares with nothing.
		if same.before == same.after && same.after != absent {
			return guesthold.Identity{}, fmt.Errorf("the %s is still the golden's", same.what)
		}
	}

	return now, nil
}

// hostKeys replaces the SSH host keys the image carried with new ones, and makes none
// where it carried none.
func (b *Barrier) hostKeys(ctx context.Context) error {
	keys, err := filepath.Glob(b.path("/etc/ssh/ssh_host_*"))
	if err != nil {
		return fmt.Errorf("list the SSH host keys: %w", err)
	}

	if len(keys) == 0 {
		return nil
	}

	for _, k := range keys {
		if err := os.Remove(k); err != nil {
			return fmt.Errorf("remove an SSH host key: %w", err)
		}
	}

	// ONLY WHAT `ssh-keygen -A` MAKES: each type the server's defaults name, under /etc/ssh.
	if err := b.run(ctx, "ssh-keygen", "-A"); err != nil {
		return fmt.Errorf("make new SSH host keys: %w", err)
	}

	return nil
}

// rename gives the fork a hostname of its own, from its machine id, in the kernel,
// /etc/hostname and the line /etc/hosts names it on.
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
		if len(fields) >= 2 && fields[0] == "127.0.1.1" && slices.Contains(fields[1:], old) {
			lines[i] = "127.0.1.1 " + name
		}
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

// restart restarts every running service that read the golden's identity or clock,
// and refuses unless each is running again.
func (b *Barrier) restart(ctx context.Context, running []string) error {
	for _, name := range running {
		if services[name] != restartAfter {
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
