package guestunique

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
// it at its hold: the golden's machine id, host keys of two types, hostname and Docker
// identity, and the units it runs, with every outside effect recorded in one sequence.
type aGuest struct {
	b *Barrier

	mu       sync.Mutex
	ran      []string
	bounds   map[string]time.Duration
	clock    time.Time
	setTo    []time.Time
	hostname string
	slept    time.Duration
	// keyTypes is what `ssh-keygen -A` makes, and keygens how often it ran.
	keyTypes []string
	keygens  int
	// state is what `systemctl is-system-running --wait` prints, and stateErr its error.
	state    string
	stateErr error
}

const goldenMachineID = "c013a321eb004c4b8c75472e12f28d93"

// goldenUnits is what the reference image runs at its hold, as the cgroup walk finds
// it.
var goldenUnits = []string{"billet-agent.service", "cron.service", "dbus.service", "init.scope",
	"rsyslog.service", "snapd.service", "systemd-journald.service", "systemd-networkd.service",
	"systemd-timesyncd.service"}

func newGuest(t *testing.T) *aGuest {
	t.Helper()

	root := t.TempDir()

	for path, content := range map[string]string{
		"/etc/machine-id":                   goldenMachineID + "\n",
		"/etc/hostname":                     "billet-guest\n",
		"/etc/hosts":                        "127.0.0.1 localhost\n127.0.1.1 billet-guest billet-guest.local\n# billet-guest\n",
		"/etc/ssh/ssh_host_ed25519_key":     "ssh-ed25519 GOLDEN-ED",
		"/etc/ssh/ssh_host_ed25519_key.pub": "ssh-ed25519 GOLDEN-ED root@billet-guest",
		"/etc/ssh/ssh_host_ecdsa_key":       "ecdsa-sha2-nistp256 GOLDEN-EC",
		"/etc/ssh/ssh_host_ecdsa_key.pub":   "ecdsa-sha2-nistp256 GOLDEN-EC root@billet-guest",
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

	// snapd's cgroup, which the barrier kills by writing its cgroup.kill.
	if err := os.MkdirAll(filepath.Join(root, cgroupRoot, "system.slice", "snapd.service"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, cgroupRoot, "system.slice", "snapd.service", "cgroup.kill"), nil,
		0o644); err != nil {
		t.Fatal(err)
	}

	// THE REFERENCE IMAGE'S LAYOUT: D-Bus's machine id a link to /etc/machine-id, here
	// relative, so it stays under the test's root.
	if err := os.MkdirAll(filepath.Join(root, "var", "lib", "dbus"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../../../etc/machine-id", filepath.Join(root, dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	g := &aGuest{
		clock:    time.Unix(1_800_000_000, 0),
		hostname: "billet-guest",
		keyTypes: []string{"ecdsa-sha2-nistp256:ecdsa", "ssh-ed25519:ed25519"},
		state:    "running\n",
		bounds:   map[string]time.Duration{},
	}

	g.b = &Barrier{
		root:    root,
		heldSeq: 373,
		held:    true,
		settled: true,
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

			g.ran = append(g.ran, "set the clock")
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
		random:  bytes.NewReader(bytes.Repeat([]byte{0xa5, 0x3c, 0x17, 0x99}, 64)),
		output:  g.output,
		running: func(context.Context) ([]string, error) { return slices.Clone(goldenUnits), nil },
		sleep:   func(d time.Duration) { g.slept += d },
		logger:  slog.New(slog.DiscardHandler),
	}

	return g
}

// output is the guest's commands: `ssh-keygen -A` makes a key pair of each of its
// types, new every time as the real one's are; `ssh-keygen -y` derives a public key
// from a private one, which here holds it; and the boot's state is what the test set.
func (g *aGuest) output(_ context.Context, bound time.Duration, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")

	g.mu.Lock()
	g.ran = append(g.ran, line)
	g.bounds[line] = bound
	g.mu.Unlock()

	switch {
	case line == "ssh-keygen -A":
		g.keygens++

		for _, kt := range g.keyTypes {
			algorithm, short, _ := strings.Cut(kt, ":")
			key := fmt.Sprintf("%s FORK-%s-%d", algorithm, short, g.keygens)
			private := g.b.path("/etc/ssh/ssh_host_" + short + "_key")

			if err := os.WriteFile(private, []byte(key), 0o600); err != nil {
				return "", err
			}

			if err := os.WriteFile(private+".pub", []byte(key+" root@fork"), 0o644); err != nil {
				return "", err
			}
		}

		return "", nil
	case name == "ssh-keygen" && args[0] == "-y":
		raw, err := os.ReadFile(args[2])
		if err != nil {
			return "", err
		}

		return string(raw) + "\n", nil
	case line == "systemctl is-system-running --wait":
		return g.state, g.stateErr
	case line == "systemctl show --property=ControlGroup --value snapd.service":
		return "/system.slice/snapd.service\n", nil
	}

	return "", nil
}

func (g *aGuest) read(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(g.b.path(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// prove runs the barrier against a node whose time is the guest's own.
func (g *aGuest) prove(t *testing.T) string {
	t.Helper()

	_, refusal := g.b.Prove(t.Context(), g.clock, time.Now())

	return refusal
}

func (g *aGuest) assertUntouched(t *testing.T, what string) {
	t.Helper()

	if got := strings.TrimSpace(g.read(t, "/etc/machine-id")); got != goldenMachineID {
		t.Errorf("%s: a refused fork's machine id was changed", what)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
		t.Errorf("%s: a refused fork was marked unique", what)
	}
}

// A FORK THAT PASSES IS ITS OWN: a new machine id wherever it is read, host keys of
// every type it held, each a whole pair, a hostname, a Docker identity, each differing
// from the golden's; then the clock; then every unit but the agent started again, the
// bus first and systemd re-executed next; and the marker last.
func TestAForkThatPassesHoldsNothingOfItsGoldens(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	host := g.clock.Add(34 * time.Second)

	id, refusal := g.b.Prove(t.Context(), host, time.Now())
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

	if got := strings.TrimSpace(g.read(t, dbusMachineID)); got != machineID {
		t.Errorf("D-Bus reads the machine id %q, want %q", got, machineID)
	}

	want := "billet-" + machineID[:12]
	if g.hostname != want || strings.TrimSpace(g.read(t, "/etc/hostname")) != want {
		t.Errorf("the hostname is %q, /etc/hostname %q; want %s", g.hostname, g.read(t, "/etc/hostname"), want)
	}

	if hosts, wantHosts := g.read(t, "/etc/hosts"),
		"127.0.0.1 localhost\n127.0.1.1 "+want+" billet-guest.local\n# billet-guest\n"; hosts != wantHosts {
		t.Errorf("/etc/hosts is %q, want %q: the old name replaced, every other name and comment kept", hosts,
			wantHosts)
	}

	if engine := g.read(t, "/var/lib/docker/engine-id"); engine == "d52c27d7-5785-4951-b241-bc877981adea" ||
		len(engine) != 36 || engine[14] != '4' {
		t.Errorf("Docker's engine id is %q, want a fresh version 4 UUID", engine)
	}

	for _, short := range []string{"ed25519", "ecdsa"} {
		if private := g.read(t, "/etc/ssh/ssh_host_"+short+"_key"); strings.Contains(private, "GOLDEN") {
			t.Errorf("the golden's private %s host key is still there", short)
		}
	}

	wantRan := []string{
		"ssh-keygen -A",
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ecdsa_key"),
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ed25519_key"),
		"set the clock",
		"systemctl restart dbus.service", "systemctl is-active --quiet dbus.service",
		"systemctl daemon-reexec",
		"systemctl restart cron.service", "systemctl is-active --quiet cron.service",
		"systemctl restart rsyslog.service", "systemctl is-active --quiet rsyslog.service",
		"systemctl stop --no-block snapd.service",
		"systemctl show --property=ControlGroup --value snapd.service",
		"systemctl stop snapd.service", "systemctl reset-failed snapd.service",
		"systemctl restart systemd-journald.service", "systemctl is-active --quiet systemd-journald.service",
		"systemctl restart systemd-networkd.service", "systemctl is-active --quiet systemd-networkd.service",
		"systemctl restart systemd-timesyncd.service", "systemctl is-active --quiet systemd-timesyncd.service",
	}
	if !slices.Equal(g.ran, wantRan) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(g.ran, "\n"), strings.Join(wantRan, "\n"))
	}

	if killed := g.read(t, cgroupRoot+"/system.slice/snapd.service/cgroup.kill"); killed != "1" {
		t.Errorf("snapd's cgroup.kill holds %q, want it written, every process in it killed", killed)
	}

	if marker := g.read(t, MarkerPath); marker != id.String()+"\n" {
		t.Errorf("the marker holds %q, want the identity", marker)
	}
}

// A MARKER FROM A BARRIER PASSED BEFORE IS GONE WHEN THE HOLD BEGINS: a guest captured
// after a release carries it in its memory, and a restore of that capture must find it
// only once its own barrier passed.
func TestAMarkerFromBeforeIsGoneWhenTheHoldBegins(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if err := g.b.Begin(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker after the hold began: %v, want it gone", err)
	}

	if err := g.b.Begin(); err != nil {
		t.Errorf("a hold with no marker to remove: %v", err)
	}
}

// A SERVICE STARTED ON DEMAND IS ENDED, whatever its cgroup says: one already gone
// holds nothing to kill, and one whose cgroup cannot be killed is a refusal.
func TestAServiceStartedOnDemandIsEnded(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.RemoveAll(g.b.path(cgroupRoot + "/system.slice/snapd.service")); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("snapd's cgroup already gone: Prove refused %q", refusal)
	}

	g = newGuest(t)

	kill := g.b.path(cgroupRoot + "/system.slice/snapd.service/cgroup.kill")
	if err := os.Remove(kill); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(kill, 0o755); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("snapd's cgroup cannot be killed: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}
}

// A RESEED NOT SEEN SINCE THE HOLD IS A REFUSAL, and nothing of the guest is touched:
// a record at or before the hold's is not one, and a hold that read no record has no
// point to be after.
func TestAReseedNotSeenSinceTheHoldIsRefused(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(b *Barrier){
		"no reseed": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }
		},
		"a reseed before the hold": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 300, Message: reseedMessage}}, nil }
		},
		"a reseed that is the hold's own record": func(b *Barrier) {
			b.log = func() ([]Record, error) { return []Record{{Seq: 373, Message: reseedMessage}}, nil }
		},
		"no record at the hold": func(b *Barrier) { b.held = false },
		"an unreadable log": func(b *Barrier) {
			b.log = func() ([]Record, error) { return nil, errors.New("EIO") }
		},
	} {
		g := newGuest(t)
		change(g.b)

		if refusal := g.prove(t); refusal != guesthold.RefusedReseed {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedReseed)
		}

		g.assertUntouched(t, name)

		if name == "no reseed" && g.slept < reseedWait {
			t.Errorf("%s: waited %s for the reseed, want %s", name, g.slept, reseedWait)
		}
	}
}

// A CLOCK THAT IS NOT THE NODE'S IS MADE SO, the node's time carried forward by what
// passed on the guest's monotonic clock since it arrived; one that cannot be is a
// refusal.
func TestAClockIsMadeTheNodesOrRefused(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	host := g.clock.Add(34 * time.Second)
	received := time.Now()

	g.b.since = func(from time.Time) time.Duration {
		if !from.Equal(received) {
			t.Errorf("since was asked from %v, want the moment the node's time arrived", from)
		}

		return 3 * time.Second
	}

	if _, refusal := g.b.Prove(t.Context(), host, received); refusal != "" {
		t.Fatalf("a clock 37 s behind: Prove refused %q, want it set", refusal)
	}

	if want := host.Add(3 * time.Second); len(g.setTo) != 1 || !g.setTo[0].Equal(want) {
		t.Errorf("the clock was set to %v, want the node's carried forward, %v", g.setTo, want)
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

	if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
		t.Error("a fork whose clock could not be set was marked unique")
	}

	g = newGuest(t)
	g.b.setClock = func(time.Time) error { return nil }

	if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != guesthold.RefusedClock {
		t.Errorf("a clock still wrong after it was set: Prove = %q, want %q", refusal, guesthold.RefusedClock)
	}
}

// A UNIT THE BARRIER DOES NOT KNOW REFUSES: the golden is unfit, and a fork of one
// running it is never released; so does a list it cannot read, and a unit it starts
// again that does not come back.
func TestAUnitTheBarrierDoesNotKnowRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Errorf("the reference image's units are unfit: %q", why)
	}

	for _, unknown := range []string{"docker.service", "session-1.scope", "user@1000.service"} {
		g.b.running = func(context.Context) ([]string, error) {
			return append(slices.Clone(goldenUnits), unknown), nil
		}

		if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
			t.Errorf("a golden running %s: Unfit = %q, want %q", unknown, why, guesthold.RefusedServices)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("a fork running %s: Prove = %q, want %q", unknown, refusal, guesthold.RefusedServices)
		}

		g.assertUntouched(t, unknown)
	}

	g = newGuest(t)
	g.b.running = func(context.Context) ([]string, error) { return nil, errors.New("no cgroup") }

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("an unreadable list: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an unreadable list: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	for _, failing := range []string{"systemctl is-active --quiet systemd-journald.service",
		"systemctl restart dbus.service", "systemctl daemon-reexec", "systemctl stop --no-block snapd.service",
		"systemctl show --property=ControlGroup --value snapd.service", "systemctl stop snapd.service"} {
		g = newGuest(t)
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
			if strings.Join(append([]string{name}, args...), " ") == failing {
				return "", errors.New("failed")
			}

			return output(ctx, bound, name, args...)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s failing: Prove = %q, want %q", failing, refusal, guesthold.RefusedServices)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s failing: the fork was marked unique", failing)
		}
	}
}

// A GOLDEN WHOSE BOOT WAS NOT PROVED FINISHED IS UNFIT: only a boot systemd says ended
// running or degraded has, and Settle waits for it under its own bound, not a
// command's.
func TestOnlyABootProvedFinishedIsFit(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		state   string
		err     error
		settled bool
	}{
		{"running\n", nil, true},
		{"degraded\n", errors.New("exit status 1"), true},
		{"starting\n", errors.New("signal: killed"), false},
		{"", errors.New("signal: killed"), false},
		{"maintenance\n", errors.New("exit status 1"), false},
		{"stopping\n", errors.New("exit status 1"), false},
	} {
		g := newGuest(t)
		g.b.settled = false
		g.state, g.stateErr = c.state, c.err

		g.b.Settle(t.Context())

		if g.b.settled != c.settled {
			t.Errorf("a boot that ended %q (%v): settled = %v, want %v", c.state, c.err, g.b.settled, c.settled)
		}

		if bound := g.bounds["systemctl is-system-running --wait"]; bound != settleBound {
			t.Errorf("Settle waited under %s, want its own bound %s", bound, settleBound)
		}

		if why := g.b.Unfit(t.Context()); c.settled != (why == "") || (!c.settled && why != guesthold.RefusedUnsettled) {
			t.Errorf("a boot that ended %q: Unfit = %q", c.state, why)
		}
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

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("a fork of it: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}

	g.assertUntouched(t, "a device key")
}

// HOST KEYS ARE PROVED WHOLE: every type the golden held comes back as a private key
// whose public half is the one beside it, and not the golden's, or the fork is refused,
// whatever `ssh-keygen -A` exited with.
func TestHostKeysAreProvedWholeAndNew(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest){
		"a type not made again": func(g *aGuest) { g.keyTypes = g.keyTypes[1:] },
		"no type made again":    func(g *aGuest) { g.keyTypes = nil },
		"a private key that is not its public's": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				out, err := output(ctx, bound, name, args...)
				if name == "ssh-keygen" && args[0] == "-y" {
					return "ssh-ed25519 SOMETHING-ELSE\n", err
				}

				return out, err
			}
		},
		"a private key that cannot be read": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				if name == "ssh-keygen" && args[0] == "-y" {
					return "", errors.New("exit status 255")
				}

				return output(ctx, bound, name, args...)
			}
		},
		"the golden's keys made again": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				if strings.Join(append([]string{name}, args...), " ") != "ssh-keygen -A" {
					return output(ctx, bound, name, args...)
				}

				for _, k := range [][2]string{{"ed25519", "ssh-ed25519 GOLDEN-ED"},
					{"ecdsa", "ecdsa-sha2-nistp256 GOLDEN-EC"}} {
					private := g.b.path("/etc/ssh/ssh_host_" + k[0] + "_key")
					if err := errors.Join(os.WriteFile(private, []byte(k[1]), 0o600),
						os.WriteFile(private+".pub", []byte(k[1]+" root@billet-guest"), 0o644)); err != nil {
						return "", err
					}
				}

				return "", nil
			}
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// ONE MACHINE ID WHEREVER IT IS READ: D-Bus's own file is written too, and a layout the
// barrier cannot make one is refused.
func TestTheMachineIDIsTheForksWhereverItIsRead(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("D-Bus's machine id a file of its own: Prove refused %q", refusal)
	}

	if etc, dbus := g.read(t, "/etc/machine-id"), g.read(t, dbusMachineID); etc != dbus ||
		strings.TrimSpace(etc) == goldenMachineID {
		t.Errorf("/etc/machine-id holds %q and D-Bus's %q, want one new id in both", etc, dbus)
	}

	g = newGuest(t)

	if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("no D-Bus machine id: Prove refused %q", refusal)
	}

	for name, layout := range map[string]func(g *aGuest) error{
		"/etc/machine-id a link": func(g *aGuest) error {
			if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
				return err
			}

			if err := os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444); err != nil {
				return err
			}

			if err := os.Remove(g.b.path("/etc/machine-id")); err != nil {
				return err
			}

			return os.Symlink(dbusMachineID, g.b.path("/etc/machine-id"))
		},
		"D-Bus's a link elsewhere": func(g *aGuest) error {
			if err := os.Remove(g.b.path(dbusMachineID)); err != nil {
				return err
			}

			return os.Symlink("/run/machine-id", g.b.path(dbusMachineID))
		},
	} {
		g := newGuest(t)

		if err := layout(g); err != nil {
			t.Fatal(err)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// WHAT A GUEST NEVER HELD IT SHARES WITH NOTHING: no Docker root and no host keys pass,
// and none is made where there was none.
func TestWhatTheGuestNeverHeldIsNotMade(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	for _, path := range []string{"/var/lib/docker", "/etc/ssh"} {
		if err := os.RemoveAll(g.b.path(path)); err != nil {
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

// A RECORD OF THE KERNEL'S LOG is its sequence and its message alone: not its
// dictionary, and a ';' in the message is the message's.
func TestARecordOfTheKernelsLogIsItsSequenceAndMessage(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]Record{
		"6,374,12345678,-;" + reseedMessage + "\n":                       {Seq: 374, Message: reseedMessage},
		"6,375,12345679,-;a; b\n SUBSYSTEM=virtio\n DEVICE=+virtio:v0\n": {Seq: 375, Message: "a; b"},
		"6,376,1,c,more;x\n": {Seq: 376, Message: "x"},
	} {
		if got, ok := parseRecord([]byte(raw)); !ok || got != want {
			t.Errorf("parseRecord(%q) = %+v, %v; want %+v", raw, got, ok, want)
		}
	}

	for _, raw := range []string{"no header\n", "6,x,1,-;m\n", "6,1;m\n"} {
		if got, ok := parseRecord([]byte(raw)); ok {
			t.Errorf("parseRecord(%q) = %+v, want no record", raw, got)
		}
	}
}

// WHAT RUNS IS EVERY UNIT WITH A PROCESS IN ITS CGROUP, whatever systemd calls its
// state: a oneshot's daemon left behind among them, an empty unit not, a unit's own
// cgroups below it its own, and a slice only what is in it.
func TestWhatRunsIsEveryUnitWithAProcess(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	for dir, populated := range map[string]string{
		"init.scope":                                         "1",
		"system.slice/dbus.service":                          "1",
		"system.slice/oneshot-left-a-daemon.service":         "1",
		"system.slice/finished.service":                      "0",
		"system.slice/containerd.service":                    "1",
		"system.slice/containerd.service/nested.scope":       "1",
		"system.slice/system-getty.slice/getty@tty1.service": "1",
		"user.slice/user-1000.slice/session-3.scope":         "1",
	} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, dir, "cgroup.events"),
			[]byte("populated "+populated+"\nfrozen 0\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}

	for _, slice := range []string{"system.slice", "user.slice", "system.slice/system-getty.slice"} {
		if err := os.WriteFile(filepath.Join(root, slice, "cgroup.events"), []byte("populated 1\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}

	got, err := Units(root)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"containerd.service", "dbus.service", "getty@tty1.service", "init.scope",
		"oneshot-left-a-daemon.service", "session-3.scope"}
	if !slices.Equal(got, want) {
		t.Errorf("Units = %v, want %v", got, want)
	}

	if err := os.Remove(filepath.Join(root, "system.slice", "dbus.service", "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if _, err := Units(root); err == nil {
		t.Error("a unit whose cgroup cannot be read was left out, want the list refused")
	}
}
