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
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	// killed is every pid the barrier killed, and kill a test's own kill, if it has one.
	killed []int
	kill   func(pid int, same func() bool) error
}

// stat is a process's /proc stat with the start given, its name holding the ')' and
// spaces a real one may.
func stat(pid int, start uint64) string {
	return statWith(pid, start, 0x400040)
}

// statWith is a process's /proc stat with its start and flags.
func statWith(pid int, start, flags uint64) string {
	fields := []string{strconv.Itoa(pid), "(a) (b c)", "S"}
	for i := 4; i <= 52; i++ {
		fields = append(fields, "0")
	}

	fields[8] = strconv.FormatUint(flags, 10)
	fields[21] = strconv.FormatUint(start, 10)

	return strings.Join(fields, " ") + "\n"
}

// process puts a process with the start given in a cgroup of the guest's.
func (g *aGuest) process(t *testing.T, group string, pid int, start uint64) {
	t.Helper()

	dir := g.b.path(cgroupRoot + "/" + group)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if err := errors.Join(
		os.WriteFile(filepath.Join(dir, "cgroup.procs"), append(procs, []byte(strconv.Itoa(pid)+"\n")...), 0o644),
		os.MkdirAll(g.b.path("/proc/"+strconv.Itoa(pid)), 0o755),
		os.WriteFile(g.b.path("/proc/"+strconv.Itoa(pid)+"/stat"), []byte(stat(pid, start)), 0o644),
	); err != nil {
		t.Fatal(err)
	}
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
		"/proc/uptime":                      "1000.00 3900.00\n",
		"/etc/docker/daemon.json":           "{}",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// EVERY UNIT'S CGROUP, which the barrier kills by writing its cgroup.kill, and the
	// root's, which holds a thread of the kernel's.
	for _, unit := range goldenUnits {
		if unit == systemdScope || unit == agentService {
			continue
		}

		dir := filepath.Join(root, cgroupRoot, "system.slice", unit)
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "cgroup.kill"), nil, 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	if err := errors.Join(
		os.WriteFile(filepath.Join(root, cgroupRoot, "cgroup.procs"), []byte("2\n"), 0o644),
		os.MkdirAll(filepath.Join(root, "proc", "2"), 0o755),
		os.WriteFile(filepath.Join(root, "proc", "2", "stat"), []byte(statWith(2, 0, kernelThread|0x8040)), 0o644),
	); err != nil {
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
		// A KILLED PROCESS IS GONE: its stat is removed, as the kernel's is.
		kill: func(pid int, same func() bool) error {
			if !same() {
				return nil
			}

			g.killed = append(g.killed, pid)

			return os.Remove(g.b.path("/proc/" + strconv.Itoa(pid) + "/stat"))
		},
		sleep:  func(d time.Duration) { g.slept += d },
		logger: slog.New(slog.DiscardHandler),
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
	case name == "systemctl" && args[0] == "show":
		return "/system.slice/" + args[len(args)-1] + "\n", nil
	case name == "systemctl" && args[0] == "restart":
		// A UNIT IS KILLED WHOLE BEFORE IT STARTS AGAIN.
		killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + args[1] + "/cgroup.kill"))
		if err == nil && string(killed) != "1" {
			return "", errors.New("restarted before it was killed")
		}
	case name == "busctl":
		id, err := os.ReadFile(g.b.path("/etc/machine-id"))

		return `s "` + strings.TrimSpace(string(id)) + `"` + "\n", err
	case line == "systemctl stop snapd.service":
		// THE WAITED STOP IS WHAT HANGS on the golden's work, so the kill comes first.
		killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/snapd.service/cgroup.kill"))
		if err == nil && string(killed) != "1" {
			return "", errors.New("the stop was waited for before the kill")
		}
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

// remake makes `ssh-keygen -A` write the keys given, by type, each commented with the
// fork's hostname.
func (g *aGuest) remake(t *testing.T, keys map[string]string) {
	t.Helper()

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		if strings.Join(append([]string{name}, args...), " ") != "ssh-keygen -A" {
			return output(ctx, bound, name, args...)
		}

		for short, key := range keys {
			private := g.b.path("/etc/ssh/ssh_host_" + short + "_key")
			if err := errors.Join(os.WriteFile(private, []byte(key), 0o600),
				os.WriteFile(private+".pub", []byte(key+" root@"+g.hostname), 0o644)); err != nil {
				return "", err
			}
		}

		return "", nil
	}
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
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ecdsa_key"),
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ed25519_key"),
		"ssh-keygen -A",
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ecdsa_key"),
		"ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_ed25519_key"),
		"set the clock",
		"systemctl show --property=ControlGroup --value dbus.service",
		"systemctl restart dbus.service", "systemctl is-active --quiet dbus.service",
		"systemctl daemon-reexec",
		"busctl call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.DBus.Peer GetMachineId",
		"systemctl show --property=ControlGroup --value cron.service",
		"systemctl restart cron.service", "systemctl is-active --quiet cron.service",
		"systemctl show --property=ControlGroup --value rsyslog.service",
		"systemctl restart rsyslog.service", "systemctl is-active --quiet rsyslog.service",
		"systemctl stop --no-block snapd.service",
		"systemctl show --property=ControlGroup --value snapd.service",
		"systemctl stop snapd.service", "systemctl reset-failed snapd.service",
		"systemctl show --property=ControlGroup --value systemd-journald.service",
		"systemctl restart systemd-journald.service", "systemctl is-active --quiet systemd-journald.service",
		"systemctl show --property=ControlGroup --value systemd-networkd.service",
		"systemctl restart systemd-networkd.service", "systemctl is-active --quiet systemd-networkd.service",
		"systemctl show --property=ControlGroup --value systemd-timesyncd.service",
		"systemctl restart systemd-timesyncd.service", "systemctl is-active --quiet systemd-timesyncd.service",
	}
	if !slices.Equal(g.ran, wantRan) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(g.ran, "\n"), strings.Join(wantRan, "\n"))
	}

	for _, unit := range []string{"cron.service", "dbus.service", "snapd.service", "systemd-journald.service"} {
		if killed := g.read(t, cgroupRoot+"/system.slice/"+unit+"/cgroup.kill"); killed != "1" {
			t.Errorf("%s's cgroup.kill holds %q, want it written, every process in it killed", unit, killed)
		}
	}

	if marker := g.read(t, MarkerPath); marker != id.String()+"\n" {
		t.Errorf("the marker holds %q, want the identity", marker)
	}
}

// WHAT ELSE THE IDENTITY IS READ FROM IS PROVED, or refused: Docker's older key goes
// whether or not there is a root for the engine; D-Bus's link to the machine id must
// lead to it, not only name it; and a machine id that is not a regular file is never
// read, so it cannot hold the barrier.
func TestWhatElseTheIdentityIsReadFromIsProved(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := errors.Join(os.RemoveAll(g.b.path("/var/lib/docker")),
		os.WriteFile(g.b.path("/etc/docker/key.json"), []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if _, err := os.Stat(g.b.path("/etc/docker/key.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker's older key with no engine root: %v, want it gone", err)
	}

	g = newGuest(t)

	// D-BUS'S DIRECTORY A LINK ELSEWHERE, so its relative link names /etc/machine-id and
	// leads to another file.
	elsewhere := g.b.path("/srv/a/b/c")
	if err := errors.Join(
		os.MkdirAll(elsewhere, 0o755),
		os.MkdirAll(g.b.path("/srv/etc"), 0o755),
		os.WriteFile(g.b.path("/srv/etc/machine-id"), []byte(goldenMachineID+"\n"), 0o444),
		os.Symlink("../../../etc/machine-id", filepath.Join(elsewhere, "machine-id")),
		os.RemoveAll(g.b.path("/var/lib/dbus")),
		os.Symlink(elsewhere, g.b.path("/var/lib/dbus")),
	); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("D-Bus's link leading elsewhere: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}

	g = newGuest(t)

	if err := errors.Join(os.Remove(g.b.path("/etc/machine-id")),
		syscall.Mkfifo(g.b.path("/etc/machine-id"), 0o644)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("a machine id that is a FIFO: Prove = %q, want %q", refusal, guesthold.RefusedIdentity)
	}
}

// WHAT CHANGED WHILE THE BARRIER RAN IS JUDGED BEFORE THE MARKER: a device key snapd
// made meanwhile, and a barrier past its bound, pass nothing.
func TestWhatChangedWhileTheBarrierRanIsJudged(t *testing.T) {
	t.Parallel()

	for name, during := range map[string]func(g *aGuest, cancel context.CancelFunc){
		"a device key made": func(g *aGuest, _ context.CancelFunc) {
			if err := errors.Join(os.MkdirAll(g.b.path(snapdKeys), 0o700),
				os.WriteFile(g.b.path(snapdKeys+"/device-key"), []byte("key"), 0o600)); err != nil {
				t.Error(err)
			}
		},
		"the bound passed": func(_ *aGuest, cancel context.CancelFunc) { cancel() },
	} {
		g := newGuest(t)
		ctx, cancel := context.WithCancel(t.Context())

		output := g.b.output
		g.b.output = func(c context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart cron.service" {
				during(g, cancel)
			}

			return output(c, bound, cmd, args...)
		}

		if _, refusal := g.b.Prove(ctx, g.clock, time.Now()); refusal == "" {
			t.Errorf("%s while the barrier ran: Prove passed", name)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s while the barrier ran: the fork was marked unique", name)
		}

		cancel()
	}
}

// THE BARRIER SEES THE GUEST OR REFUSES: a view of the cgroups that shows neither
// systemd nor the agent says nothing of what runs, and a hold that read no record of
// the kernel's makes a golden no fork of which could be released.
func TestTheBarrierSeesTheGuestOrRefuses(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.running = func(context.Context) ([]string, error) { return nil, nil }

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("an empty view: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an empty view: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	g = newGuest(t)
	g.b.held = false

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedReseed {
		t.Errorf("a hold that read no record: Unfit = %q, want %q", why, guesthold.RefusedReseed)
	}

	root := t.TempDir()

	if err := errors.Join(os.MkdirAll(filepath.Join(root, "init.scope"), 0o755),
		os.WriteFile(filepath.Join(root, "init.scope", "cgroup.events"), []byte("populated maybe\n"), 0o644),
	); err != nil {
		t.Fatal(err)
	}

	if units, err := Units(root); err == nil {
		t.Errorf("a cgroup that says neither 0 nor 1: Units = %v, want it refused", units)
	}
}

// A PROCESS STARTED WHILE THE IDENTITY WAS STILL THE GOLDEN'S IS THE GOLDEN'S: the mark
// is taken once the identity is the fork's, so one a socket started while the barrier
// made it is ended with what its unit's restart left.
func TestTheMarkIsTakenOnceTheIdentityIsTheForks(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.process(t, "system.slice/cron.service", 700, 100_050)

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		if strings.Join(append([]string{name}, args...), " ") == "ssh-keygen -A" {
			if err := os.WriteFile(g.b.path("/proc/uptime"), []byte("1001.00 3900.00\n"), 0o644); err != nil {
				return "", err
			}
		}

		return output(ctx, bound, name, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(g.killed, []int{700}) {
		t.Errorf("killed %v, want the process started while the identity was the golden's", g.killed)
	}
}

// WHAT THE BARRIER CANNOT MAKE NEW IT REFUSES, and what it records is what the fork
// holds once its services ran: an SSH key with a second name, a Docker root its
// configuration names that is not absolute or a configuration it cannot read, systemd
// still holding the golden's machine id after its re-execution, and an identity that
// changed while the services started again.
func TestWhatTheBarrierCannotMakeNewItRefuses(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest){
		"an SSH key with a second name": func(g *aGuest) {
			if err := os.Link(g.b.path("/etc/ssh/ssh_host_ed25519_key"), g.b.path("/etc/ed25519-copy")); err != nil {
				t.Fatal(err)
			}
		},
		"an SSH key that is a link": func(g *aGuest) {
			if err := errors.Join(os.Rename(g.b.path("/etc/ssh/ssh_host_ed25519_key"), g.b.path("/etc/ed25519")),
				os.Symlink(g.b.path("/etc/ed25519"), g.b.path("/etc/ssh/ssh_host_ed25519_key"))); err != nil {
				t.Fatal(err)
			}
		},
		"a Docker root that is not absolute": func(g *aGuest) {
			if err := os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": "docker"}`), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a Docker configuration that cannot be read": func(g *aGuest) {
			if err := os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": `), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"systemd still holding the golden's machine id": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if cmd == "busctl" {
					return `s "` + goldenMachineID + `"` + "\n", nil
				}

				return output(ctx, bound, cmd, args...)
			}
		},
		"an identity changed while the services started": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart cron.service" {
					g.mu.Lock()
					g.hostname = "billet-guest"
					g.mu.Unlock()
				}

				return output(ctx, bound, cmd, args...)
			}
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal == "" {
			t.Errorf("%s: Prove passed", name)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}
	}
}

// DOCKER'S IDENTITY IS WHERE ITS CONFIGURATION PUTS ITS ROOT, made new there.
func TestDockersIdentityIsWhereItsRootIs(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := errors.Join(
		os.WriteFile(g.b.path(dockerConfig), []byte(`{"data-root": "/srv/docker"}`), 0o644),
		os.MkdirAll(g.b.path("/srv/docker"), 0o755),
		os.WriteFile(g.b.path("/srv/docker/engine-id"), []byte("d52c27d7-5785-4951-b241-bc877981adea"), 0o600),
	); err != nil {
		t.Fatal(err)
	}

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	id, refusal := g.b.Prove(t.Context(), g.clock, time.Now())
	if refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if id.Docker == before.Docker || id.Docker == absent {
		t.Errorf("Docker's identity %s, before %s: want it made new under its configured root", id.Docker, before.Docker)
	}

	if engine := g.read(t, "/srv/docker/engine-id"); engine == "d52c27d7-5785-4951-b241-bc877981adea" {
		t.Error("the engine id under the configured root is still the golden's")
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
				// THE NEW KEYS' ONLY: the golden's are read before any is made.
				if name == "ssh-keygen" && args[0] == "-y" && g.keygens > 0 {
					return "ssh-ed25519 SOMETHING-ELSE\n", err
				}

				return out, err
			}
		},
		"a private key that cannot be read": func(g *aGuest) {
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
				if name == "ssh-keygen" && args[0] == "-y" && g.keygens > 0 {
					return "", errors.New("exit status 255")
				}

				return output(ctx, bound, name, args...)
			}
		},
		"the golden's keys made again, under the fork's name": func(g *aGuest) {
			g.remake(t, map[string]string{"ed25519": "ssh-ed25519 GOLDEN-ED", "ecdsa": "ecdsa-sha2-nistp256 GOLDEN-EC"})
		},
		"one of the golden's keys made again": func(g *aGuest) {
			g.remake(t, map[string]string{"ed25519": "ssh-ed25519 FORK-NEW", "ecdsa": "ecdsa-sha2-nistp256 GOLDEN-EC"})
		},
		// A FILE WHERE THE DIRECTORY IS, which cannot be listed, even by root.
		"a key directory that cannot be listed": func(g *aGuest) {
			if err := errors.Join(os.RemoveAll(g.b.path("/etc/ssh")),
				os.WriteFile(g.b.path("/etc/ssh"), []byte("not a directory"), 0o644)); err != nil {
				t.Fatal(err)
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
		"0,377,1,-;y\n":      {Seq: 377, Message: "y"},
	} {
		if got, ok := parseRecord([]byte(raw)); !ok || got != want {
			t.Errorf("parseRecord(%q) = %+v, %v; want %+v", raw, got, ok, want)
		}
	}

	// A RECORD OF ANOTHER FACILITY'S, whatever it says, is not the kernel's: 14 is a
	// user process's (facility 1, level 6).
	for _, raw := range []string{"no header\n", "6,x,1,-;m\n", "6,1;m\n", "14,378,1,-;" + reseedMessage + "\n",
		"x,379,1,-;m\n"} {
		if got, ok := parseRecord([]byte(raw)); ok {
			t.Errorf("parseRecord(%q) = %+v, want no record", raw, got)
		}
	}
}

// WHAT RUNS IS EVERY UNIT WITH A PROCESS IN ITS CGROUP, whatever systemd calls its
// state: a oneshot's daemon left behind among them, an empty unit not, a unit's own
// cgroups below it its own, and a slice only what is in it. A process in a cgroup no
// unit names, in a slice itself or in the root cgroup but for the kernel's threads, is
// reported by its path, which no table knows.
func TestWhatRunsIsEveryUnitWithAProcess(t *testing.T) {
	t.Parallel()

	guest := t.TempDir()
	root := filepath.Join(guest, cgroupRoot)

	// THE ROOT CGROUP holds a thread of the kernel's, which is not reported.
	if err := errors.Join(
		os.MkdirAll(root, 0o755),
		os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("2\n"), 0o644),
		os.MkdirAll(filepath.Join(guest, "proc", "2"), 0o755),
		os.WriteFile(filepath.Join(guest, "proc", "2", "stat"), []byte(statWith(2, 0, kernelThread)), 0o644),
		os.MkdirAll(filepath.Join(guest, "proc", "77"), 0o755),
		os.WriteFile(filepath.Join(guest, "proc", "77", "stat"), []byte(stat(77, 900)), 0o644),
	); err != nil {
		t.Fatal(err)
	}

	group := func(dir, populated, procs string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := errors.Join(
			os.WriteFile(filepath.Join(root, dir, "cgroup.events"), []byte("populated "+populated+"\nfrozen 0\n"),
				0o644),
			os.WriteFile(filepath.Join(root, dir, "cgroup.procs"), []byte(procs), 0o644),
		); err != nil {
			t.Fatal(err)
		}
	}

	for dir, populated := range map[string]string{
		"init.scope":                                         "1",
		"system.slice/dbus.service":                          "1",
		"system.slice/oneshot-left-a-daemon.service":         "1",
		"system.slice/finished.service":                      "0",
		"system.slice/containerd.service":                    "1",
		"system.slice/containerd.service/nested.scope":       "1",
		"system.slice/system-getty.slice/getty@tty1.service": "1",
		"user.slice/user-1000.slice/session-3.scope":         "1",
		"a-container":    "1",
		"an-empty-group": "0",
	} {
		group(dir, populated, "")
	}

	for _, slice := range []string{"system.slice", "user.slice", "user.slice/user-1000.slice",
		"system.slice/system-getty.slice"} {
		group(slice, "1", "")
	}

	got, err := Units(guest)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"a-container", "containerd.service", "dbus.service", "getty@tty1.service", "init.scope",
		"oneshot-left-a-daemon.service", "session-3.scope"}
	if !slices.Equal(got, want) {
		t.Errorf("Units = %v, want %v", got, want)
	}

	group("system.slice", "1", "42\n")

	if got, err := Units(guest); err != nil || !slices.Contains(got, "system.slice") {
		t.Errorf("a process in a slice itself: Units = %v, %v; want the slice reported", got, err)
	}

	// A USERSPACE PROCESS IN THE ROOT CGROUP is reported, as "/".
	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("2\n77\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := Units(guest); err != nil || !slices.Contains(got, "/") {
		t.Errorf("a process in the root cgroup: Units = %v, %v; want the root reported", got, err)
	}

	if err := os.Remove(filepath.Join(root, "system.slice", "dbus.service", "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if _, err := Units(guest); err == nil {
		t.Error("a unit whose cgroup cannot be read was left out, want the list refused")
	}
}

// WHAT THE GOLDEN STARTED DOES NOT RUN IN A RELEASED FORK: a process a unit's restart
// left behind is killed, and one anywhere else the barrier did not start again refuses
// the fork. systemd itself, the agent the barrier runs under, and anything started
// after the barrier began, are the fork's to keep.
func TestWhatTheGoldenStartedDoesNotRunInAFork(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	// THE MARK is 1000 s after boot: 100000 ticks.
	g.process(t, "system.slice/cron.service", 700, 5_000)
	g.process(t, "system.slice/cron.service", 900, 100_500)
	g.process(t, "init.scope", 1, 10)
	g.process(t, "system.slice/billet-agent.service", 650, 4_000)
	g.process(t, "system.slice/apt-daily.service", 950, 100_700)
	// THE MARK'S OWN TICK, which may have come before it.
	g.process(t, "system.slice/rsyslog.service", 960, 100_000)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(g.killed, []int{700, 960}) {
		t.Errorf("killed %v, want cron's process the golden started and rsyslog's in the mark's tick", g.killed)
	}

	for name, place := range map[string]func(g *aGuest){
		"a unit the barrier did not start again": func(g *aGuest) {
			g.process(t, "system.slice/unjudged.service", 800, 6_000)
		},
		"a cgroup no unit names": func(g *aGuest) { g.process(t, "default/a-container", 810, 6_000) },
		"a process a kill does not end": func(g *aGuest) {
			g.process(t, "system.slice/cron.service", 820, 6_000)
			g.kill = func(int, func() bool) error { return nil }
		},
		"a kill that fails": func(g *aGuest) {
			g.process(t, "system.slice/cron.service", 830, 6_000)
			g.kill = func(int, func() bool) error { return errors.New("EPERM") }
		},
		"a userspace process in the root cgroup": func(g *aGuest) { g.process(t, "", 840, 6_000) },
		"an unreadable uptime": func(g *aGuest) {
			if err := os.Remove(g.b.path("/proc/uptime")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		g := newGuest(t)
		place(g)

		if g.kill != nil {
			g.b.kill = g.kill
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedServices)
		}

		if _, err := os.Stat(g.b.path(MarkerPath)); err == nil {
			t.Errorf("%s: the fork was marked unique", name)
		}

		if g.slept > sweepWait+sweepPoll {
			t.Errorf("%s: waited %s for what was killed to be gone, want at most %s", name, g.slept, sweepWait)
		}

		if name == "a kill that fails" && g.slept != 0 {
			t.Errorf("a kill that fails: waited %s before refusing, want it refused at once", g.slept)
		}
	}
}

// A HOST KEY'S DIGEST IS ITS MATERIAL, not its comment: the same keys under another
// hostname are the same identity.
func TestAHostKeysDigestIsItsMaterial(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	before, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	for _, pub := range []string{"/etc/ssh/ssh_host_ed25519_key.pub", "/etc/ssh/ssh_host_ecdsa_key.pub"} {
		raw := g.read(t, pub)
		if err := os.WriteFile(g.b.path(pub), []byte(strings.Replace(raw, "root@billet-guest", "root@another", 1)),
			0o644); err != nil {
			t.Fatal(err)
		}
	}

	after, err := g.b.identity()
	if err != nil {
		t.Fatal(err)
	}

	if after.HostKeys != before.HostKeys {
		t.Errorf("the same keys under another comment digest %s, want %s", after.HostKeys, before.HostKeys)
	}
}

// A PROCESS IS KILLED ONLY WHILE IT IS THE ONE FOUND: the kill asks whether the pid
// still started when it did, and a pid that now names another process is not signalled.
func TestAProcessIsKilledOnlyWhileItIsTheOneFound(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.process(t, "system.slice/cron.service", 700, 5_000)

	var asked []bool

	g.b.kill = func(pid int, same func() bool) error {
		// THE PID REUSED between the finding and the kill: another process, with a start
		// of its own, which the barrier's own question must tell apart.
		if err := os.WriteFile(g.b.path("/proc/700/stat"), []byte(stat(700, 100_900)), 0o644); err != nil {
			return err
		}

		asked = append(asked, same())

		return nil
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if !slices.Equal(asked, []bool{false}) {
		t.Errorf("same answered %v for a pid that now names another process, want false", asked)
	}
}
