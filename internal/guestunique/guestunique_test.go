package guestunique

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
)

// aGuest is a fork's guest under a directory of its own, as the reference image holds
// it at its hold: the golden's machine id, host keys, hostname and Docker identity,
// and the services it runs, with every outside effect recorded.
type aGuest struct {
	b *Barrier

	mu       sync.Mutex
	ran      []string
	clock    time.Time
	setTo    []time.Time
	hostname string
	slept    time.Duration
}

const goldenMachineID = "c013a321eb004c4b8c75472e12f28d93"

func newGuest(t *testing.T) *aGuest {
	t.Helper()

	root := t.TempDir()

	for path, content := range map[string]string{
		"/etc/machine-id":                   goldenMachineID + "\n",
		"/etc/hostname":                     "billet-guest\n",
		"/etc/hosts":                        "127.0.0.1 localhost\n127.0.1.1 billet-guest\n",
		"/etc/ssh/ssh_host_ed25519_key":     "golden private",
		"/etc/ssh/ssh_host_ed25519_key.pub": "ssh-ed25519 GOLDEN",
		"/var/lib/docker/engine-id":         "d52c27d7-5785-4951-b241-bc877981adea",
		"/etc/docker/daemon.json":           "{}",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	g := &aGuest{clock: time.Unix(1_800_000_000, 0), hostname: "billet-guest"}

	// EVERY CALL OF ssh-keygen -A MAKES A KEY OF ITS OWN, as the real one does.
	keygens := 0

	g.b = &Barrier{
		root:    root,
		heldSeq: 373,
		held:    true,
		log: func() ([]Record, error) {
			return []Record{{Seq: 372, Message: "earlier"}, {Seq: 373, Message: "at the hold"},
				{Seq: 374, Message: reseedMessage}}, nil
		},
		now: func() time.Time {
			g.mu.Lock()
			defer g.mu.Unlock()

			return g.clock
		},
		since: func(time.Time) time.Duration { return 0 },
		setClock: func(t time.Time) error {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.setTo = append(g.setTo, t)
			g.clock = t

			return nil
		},
		hostname: func() (string, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			return g.hostname, nil
		},
		setHost: func(name string) error {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.hostname = name

			return nil
		},
		random: bytes.NewReader(bytes.Repeat([]byte{0xa5, 0x3c, 0x17, 0x99}, 64)),
		run: func(_ context.Context, name string, args ...string) error {
			g.mu.Lock()
			g.ran = append(g.ran, strings.Join(append([]string{name}, args...), " "))
			g.mu.Unlock()

			if name == "ssh-keygen" {
				keygens++

				return os.WriteFile(filepath.Join(root, filepath.FromSlash("/etc/ssh/ssh_host_ed25519_key.pub")),
					[]byte("ssh-ed25519 FORK-"+strings.Repeat("x", keygens)), 0o644)
			}

			return nil
		},
		running: func(context.Context) ([]string, error) {
			return []string{"billet-agent.service", "cron.service", "dbus.service", "rsyslog.service",
				"systemd-journald.service", "systemd-timesyncd.service", "systemd-networkd.service"}, nil
		},
		sleep:  func(d time.Duration) { g.slept += d },
		logger: slog.New(slog.DiscardHandler),
	}

	return g
}

func (g *aGuest) read(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(g.b.root, path))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// A FORK THAT PASSES IS ITS OWN: a new machine id, host keys, hostname and Docker
// identity, each differing from the golden's, the services that read the old ones
// restarted, and the marker written last.
func TestAForkThatPassesHoldsNothingOfItsGoldens(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	id, refusal := g.b.Prove(t.Context(), g.clock, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused: %s", refusal)
	}

	for what, pair := range map[string][2]string{
		"machine id": {before.MachineID, id.MachineID}, "host keys": {before.HostKeys, id.HostKeys},
		"hostname": {before.Hostname, id.Hostname}, "Docker identity": {before.Docker, id.Docker},
	} {
		if pair[0] == pair[1] {
			t.Errorf("the %s is still the golden's", what)
		}
	}

	machineID := strings.TrimSpace(g.read(t, "/etc/machine-id"))
	if machineID == goldenMachineID || len(machineID) != 32 {
		t.Errorf("the machine id is %q", machineID)
	}

	if want := "billet-" + machineID[:12]; g.hostname != want || strings.TrimSpace(g.read(t, "/etc/hostname")) != want ||
		!strings.Contains(g.read(t, "/etc/hosts"), "127.0.1.1 "+want) {
		t.Errorf("the hostname is %q, /etc/hostname %q, /etc/hosts %q; want %s everywhere", g.hostname,
			g.read(t, "/etc/hostname"), g.read(t, "/etc/hosts"), want)
	}

	if engine := g.read(t, "/var/lib/docker/engine-id"); engine == "d52c27d7-5785-4951-b241-bc877981adea" ||
		len(engine) != 36 || engine[14] != '4' {
		t.Errorf("Docker's engine id is %q, want a fresh version 4 UUID", engine)
	}

	if _, err := os.Stat(g.b.path("/etc/ssh/ssh_host_ed25519_key")); err == nil {
		t.Error("the golden's private host key is still there")
	}

	want := []string{"ssh-keygen -A", "systemctl restart rsyslog.service", "systemctl is-active --quiet rsyslog.service",
		"systemctl restart systemd-journald.service", "systemctl is-active --quiet systemd-journald.service",
		"systemctl restart systemd-timesyncd.service", "systemctl is-active --quiet systemd-timesyncd.service"}
	if !slices.Equal(g.ran, want) {
		t.Errorf("ran %v, want %v", g.ran, want)
	}

	if marker := g.read(t, MarkerPath); marker != id.String()+"\n" {
		t.Errorf("the marker holds %q, want the identity", marker)
	}
}

// A RESEED NOT SEEN SINCE THE HOLD IS A REFUSAL, and nothing of the guest is touched:
// a record before the hold's is not one, and a hold that read no record has no point to
// be after.
func TestAReseedNotSeenSinceTheHoldIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(b *Barrier){
		"no reseed": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }
		},
		"a reseed before the hold": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 300, Message: reseedMessage}}, nil }
		},
		"no record at the hold": func(b *Barrier) { b.held = false },
		"an unreadable log": func(b *Barrier) {
			b.log = func() ([]Record, error) { return nil, errors.New("EIO") }
		},
	} {
		g := newGuest(t)
		change(g.b)

		if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedReseed {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedReseed)
		}

		if got := strings.TrimSpace(g.read(t, "/etc/machine-id")); got != goldenMachineID {
			t.Errorf("%s: a refused fork's machine id was changed", name)
		}

		if name == "no reseed" && g.slept < reseedWait {
			t.Errorf("%s: waited %s for the reseed, want %s", name, g.slept, reseedWait)
		}
	}
}

// A CLOCK THAT IS NOT THE NODE'S IS MADE SO, and one that cannot be is a refusal.
func TestAClockIsMadeTheNodesOrRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	host := g.clock.Add(34 * time.Second)

	if _, refusal := g.b.Prove(t.Context(), host, time.Now()); refusal != "" {
		t.Fatalf("a clock 34 s behind: Prove refused %q, want it set", refusal)
	}

	if len(g.setTo) != 1 || !g.setTo[0].Equal(host) {
		t.Errorf("the clock was set to %v, want the node's %v", g.setTo, host)
	}

	g = newGuest(t)

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(500*time.Millisecond), time.Now()); refusal != "" ||
		len(g.setTo) != 0 {
		t.Errorf("a clock within a second: refused %q, set %v; want it left alone", refusal, g.setTo)
	}

	g = newGuest(t)
	g.b.setClock = func(time.Time) error { return errors.New("EPERM") }

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != guesthold.RefusedClock {
		t.Errorf("a clock that cannot be set: Prove = %q, want %q", refusal, guesthold.RefusedClock)
	}

	g = newGuest(t)
	g.b.setClock = func(time.Time) error { return nil }

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != guesthold.RefusedClock {
		t.Errorf("a clock still wrong after it was set: Prove = %q, want %q", refusal, guesthold.RefusedClock)
	}
}

// A SERVICE THE BARRIER CANNOT CLASSIFY REFUSES: the golden is unfit, and a fork of one
// running it is never released; so does a list it cannot read, and a service it restarts
// that does not come back.
func TestAServiceTheBarrierCannotClassifyRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Errorf("the reference image's services are unfit: %q", why)
	}

	g.b.running = func(context.Context) ([]string, error) {
		return []string{"billet-agent.service", "docker.service"}, nil
	}

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a golden running Docker: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedServices {
		t.Errorf("a fork running Docker: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	g = newGuest(t)
	g.b.running = func(context.Context) ([]string, error) { return nil, errors.New("no bus") }

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("an unreadable list: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	g = newGuest(t)
	run := g.b.run
	g.b.run = func(ctx context.Context, name string, args ...string) error {
		if name == "systemctl" && args[0] == "is-active" && args[2] == "systemd-journald.service" {
			return errors.New("inactive")
		}

		return run(ctx, name, args...)
	}

	if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedServices {
		t.Errorf("journald not back after its restart: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	if _, err := os.Stat(filepath.Join(g.b.root, MarkerPath)); err == nil {
		t.Error("a refused fork was marked unique")
	}
}

// A DEVICE KEY SNAPD MADE IN THE GOLDEN IS A REFUSAL, which no restart replaces: the
// golden is unfit and a fork of it is never released.
func TestADeviceKeySnapdMadeInTheGoldenIsRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.MkdirAll(g.b.path(snapdKeys), 0o700); err != nil {
		t.Fatal(err)
	}

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Errorf("an empty key directory: Unfit = %q, want fit", why)
	}

	if err := os.WriteFile(g.b.path(snapdKeys+"/device-key"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedIdentity {
		t.Errorf("a golden with a device key: Unfit = %q, want %q", why, guesthold.RefusedIdentity)
	}

	if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedIdentity {
		t.Errorf("a fork of it: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}
}

// AN IDENTITY THAT COMES BACK THE GOLDEN'S IS A REFUSAL: here host keys made again equal
// to the ones they replaced.
func TestAnIdentityThatComesBackTheGoldensIsRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.run = func(_ context.Context, name string, _ ...string) error {
		if name == "ssh-keygen" {
			return os.WriteFile(g.b.path("/etc/ssh/ssh_host_ed25519_key.pub"),
				[]byte("ssh-ed25519 GOLDEN"), 0o644)
		}

		return nil
	}

	if _, refusal := g.b.Prove(t.Context(), g.clock, time.Now()); refusal != guesthold.RefusedIdentity {
		t.Errorf("host keys made again the golden's: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}
}

// WHAT A GUEST NEVER HELD IT SHARES WITH NOTHING: no Docker root and no host keys pass,
// and none is made where there was none.
func TestWhatTheGuestNeverHeldIsNotMade(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	for _, path := range []string{"/var/lib/docker", "/etc/ssh"} {
		if err := os.RemoveAll(filepath.Join(g.b.root, path)); err != nil {
			t.Fatal(err)
		}
	}

	id, refusal := g.b.Prove(t.Context(), g.clock, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if id.Docker != absent || id.HostKeys != absent {
		t.Errorf("proved %+v, want no Docker identity and no host keys", id)
	}

	if slices.Contains(g.ran, "ssh-keygen -A") {
		t.Error("host keys were made where there were none")
	}

	if _, err := os.Stat(g.b.path("/var/lib/docker/engine-id")); err == nil {
		t.Error("a Docker identity was made where there was no Docker")
	}
}
