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

	"github.com/junioryono/billet/internal/guestbrowser"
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
	// appear is units that run once the clock is read, after the second mark, and
	// startedAt when systemd
	// says each was started, in microseconds since boot; during is units that run once
	// the barrier has judged what runs until each is stopped, unless endless.
	appear    []string
	startedAt map[string]uint64
	during    []string
	endless   bool
	judged    bool
	stepped   bool
	// sockets is each on-demand socket's state, stopped unless named, and jobsLeft how
	// many commands systemd's jobs go on for; a unit of during runs only once they end.
	sockets  map[string]string
	jobsLeft int
	// holdJobs keeps a job queued until a unit of during is stopped, as a oneshot's start
	// job lasts as long as it does; stopped is every golden unit stopped and not started
	// again, which runs no more.
	holdJobs bool
	stopped  map[string]bool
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

// cgroup makes a cgroup of the guest's, and every one above it, each with its control
// files, as the kernel does.
func (g *aGuest) cgroup(t *testing.T, group string) {
	t.Helper()

	dir := g.b.path(cgroupRoot)

	for _, part := range append([]string{""}, strings.Split(group, "/")...) {
		dir = filepath.Join(dir, part)

		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		for control, content := range map[string]string{"cgroup.procs": "", "cgroup.kill": "",
			"cgroup.events": "populated 1\n"} {
			if _, err := os.Stat(filepath.Join(dir, control)); errors.Is(err, os.ErrNotExist) {
				if err := os.WriteFile(filepath.Join(dir, control), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// process puts a process with the start given in a cgroup of the guest's.
func (g *aGuest) process(t *testing.T, group string, pid int, start uint64) {
	t.Helper()

	dir := g.b.path(cgroupRoot + "/" + group)
	g.cgroup(t, group)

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
var goldenUnits = []string{"init.scope", "system.slice/billet-agent.service", "system.slice/cron.service",
	"system.slice/dbus.service", "system.slice/rsyslog.service", "system.slice/snapd.service",
	"system.slice/systemd-journald.service", "system.slice/systemd-networkd.service",
	"system.slice/systemd-timesyncd.service"}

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
		"/usr/sbin/sshd":                    "",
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
		for _, dir := range []string{filepath.Dir(filepath.Join(root, cgroupRoot, unit)), filepath.Join(root, cgroupRoot, unit)} {
			if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "cgroup.kill"), nil, 0o644),
				os.WriteFile(filepath.Join(dir, "cgroup.procs"), nil, 0o644),
				os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated 1\n"), 0o644)); err != nil {
				t.Fatal(err)
			}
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
		// THE CLOCK IS READ ONLY ONCE THE SECOND MARK IS TAKEN (clockCurrent).
		now: func() time.Time {
			g.mu.Lock()
			defer g.mu.Unlock()

			g.stepped = true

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
		random: bytes.NewReader(bytes.Repeat([]byte{0xa5, 0x3c, 0x17, 0x99}, 64)),
		output: g.output,
		running: func(context.Context) ([]string, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			if !g.judged {
				g.judged = true

				return slices.Clone(goldenUnits), nil
			}

			now := slices.DeleteFunc(slices.Clone(goldenUnits), func(p string) bool { return g.stopped[filepath.Base(p)] })
			if g.jobsLeft == 0 {
				now = append(now, g.during...)
			}

			if g.stepped {
				now = append(now, g.appear...)
			}

			return now, nil
		},
		// A KILLED PROCESS IS GONE: its stat is removed, as the kernel's is.
		kill: func(pid int, same func() bool) error {
			if !same() {
				return nil
			}

			g.killed = append(g.killed, pid)

			return os.Remove(g.b.path("/proc/" + strconv.Itoa(pid) + "/stat"))
		},
		// A SLEEP PASSES ON THE GUEST'S UPTIME, as it does in a guest.
		sleep: func(d time.Duration) {
			g.slept += d

			if err := g.advance(d); err != nil {
				t.Error(err)
			}
		},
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
	jobs := g.jobsLeft
	g.jobsLeft = max(0, g.jobsLeft-1)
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
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=ControlGroup":
		unit := args[len(args)-1]

		g.mu.Lock()
		defer g.mu.Unlock()

		for _, p := range slices.Concat(g.appear, g.during) {
			if filepath.Base(p) == unit {
				return "/" + p + "\n", nil
			}
		}

		return "/system.slice/" + unit + "\n", nil
	case line == "systemctl show --property=ExecStart --value docker.service":
		return "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// " +
			"--containerd=/run/containerd/containerd.sock ; ignore_errors=no }\n", nil
	case line == "systemctl show --property=ExecStart --value ssh.service":
		return "{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D $SSHD_OPTS ; ignore_errors=no }\n", nil
	case line == "systemctl show --property=EnvironmentFiles --value ssh.service":
		return "/etc/default/ssh (ignore_errors=yes)\n", nil
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=ActiveState":
		g.mu.Lock()
		defer g.mu.Unlock()

		if state, ok := g.sockets[args[3]]; ok {
			return state + "\n", nil
		}

		return "inactive\n", nil
	case name == "systemctl" && len(args) == 2 && strings.HasSuffix(args[1], ".socket") &&
		(args[0] == "stop" || args[0] == "start"):
		g.mu.Lock()
		defer g.mu.Unlock()

		if g.sockets == nil {
			g.sockets = map[string]string{}
		}

		g.sockets[args[1]] = map[string]string{"stop": "inactive", "start": "active"}[args[0]]
	case line == "systemctl show --property=Accept --property=Triggers ssh.socket":
		return "Accept=no\nTriggers=ssh.service\n", nil
	case name == "systemctl" && len(args) > 8 && args[0] == "show" && args[1] == "--property=Id":
		// EVERY UNIT ASKED, every property empty, as systemd answers a unit with no files
		// of its own.
		blocks := make([]string, 0, len(args)-8)
		for _, unit := range args[8:] {
			blocks = append(blocks, "Id="+unit+"\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\n"+
				"TemporaryFileSystem=\nMountImages=\n")
		}

		return strings.Join(blocks, "\n"), nil
	case line == "systemctl list-jobs --no-legend --no-pager":
		g.mu.Lock()
		held := g.holdJobs
		g.mu.Unlock()

		if jobs > 0 || held {
			return "7 systemd-networkd-wait-online.service start running\n", nil
		}
	case name == "systemctl" && len(args) == 3 && args[0] == "stop" && args[1] == "--no-block":
		g.mu.Lock()
		if slices.ContainsFunc(g.during, func(p string) bool { return filepath.Base(p) == args[2] }) {
			g.holdJobs = false
		}
		g.mu.Unlock()
	case line == "/usr/sbin/sshd -T":
		// THE KEYS IT WOULD LOAD, its defaults: those under /etc/ssh, as the guest names
		// them.
		keys, err := filepath.Glob(g.b.path("/etc/ssh/ssh_host_*_key"))
		if err != nil {
			return "", err
		}

		var shown strings.Builder

		for _, key := range keys {
			shown.WriteString("hostkey " + strings.TrimPrefix(key, g.b.root) + "\n")
		}

		return "port 22\n" + shown.String(), nil
	case line == "systemctl show --property=TriggeredBy --value snapd.service":
		return "snapd.socket\n", nil
	case name == "systemctl" && args[0] == "show" && args[1] == "--property=InactiveExitTimestampMonotonic":
		g.mu.Lock()
		defer g.mu.Unlock()

		return strconv.FormatUint(g.startedAt[args[3]], 10) + "\n", nil
	case name == "systemctl" && args[0] == "restart":
		// A UNIT IS KILLED WHOLE BEFORE IT STARTS AGAIN, where it holds anything.
		dir := g.b.path(cgroupRoot + "/system.slice/" + args[1])
		killed, kerr := os.ReadFile(filepath.Join(dir, "cgroup.kill"))
		events, eerr := os.ReadFile(filepath.Join(dir, "cgroup.events"))

		if kerr == nil && eerr == nil && strings.Contains(string(events), "populated 1") && string(killed) != "1" {
			return "", errors.New("restarted before it was killed")
		}
	case name == "busctl":
		id, err := os.ReadFile(g.b.path("/etc/machine-id"))

		return `s "` + strings.TrimSpace(string(id)) + `"` + "\n", err
	case name == "systemctl" && args[0] == "stop" && len(args) == 2:
		g.mu.Lock()
		if !g.endless {
			g.during = slices.DeleteFunc(g.during, func(p string) bool { return filepath.Base(p) == args[1] })
		}

		if g.stopped == nil {
			g.stopped = map[string]bool{}
		}

		g.stopped[args[1]] = true
		g.mu.Unlock()

		// THE WAITED STOP IS WHAT HANGS on the golden's work, so the kill comes first.
		killed, err := os.ReadFile(g.b.path(cgroupRoot + "/system.slice/" + args[1] + "/cgroup.kill"))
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

// advance moves the guest's uptime on by d.
func (g *aGuest) advance(d time.Duration) error {
	raw, err := os.ReadFile(g.b.path("/proc/uptime"))
	if err != nil {
		return err
	}

	first, rest, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
	whole, frac, _ := strings.Cut(first, ".")

	seconds, serr := strconv.ParseUint(whole, 10, 64)
	hundredths, herr := strconv.ParseUint(frac, 10, 64)

	if err := errors.Join(serr, herr); err != nil {
		return err
	}

	ticks := seconds*clockTicks + hundredths + uint64(d/tick)

	return os.WriteFile(g.b.path("/proc/uptime"),
		[]byte(fmt.Sprintf("%d.%02d %s\n", ticks/clockTicks, ticks%clockTicks, rest)), 0o644)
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

	keygen := func(short string) string { return "ssh-keygen -y -f " + g.b.path("/etc/ssh/ssh_host_"+short+"_key") }
	show := func(unit string) string { return "systemctl show --property=ControlGroup --value " + unit }
	again := func(unit string) []string {
		return []string{show(unit), "systemctl restart " + unit, "systemctl is-active --quiet " + unit}
	}

	// IN THIS ORDER: the SSH server's and Docker engine's units judged, the golden's keys
	// read, the new ones made and proved; every service started again, the bus and systemd
	// first, each killed whole first and snapd ended; then the clock; every one still
	// running, each on its own; the layouts, the keys the SSH server would load,
	// systemd's machine id and the keys proved again.
	busctl := "busctl call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.DBus.Peer GetMachineId"
	execStart := func(unit string) string { return "systemctl show --property=ExecStart --value " + unit }
	active := func(unit string) string { return "systemctl is-active --quiet " + unit }

	files := func(unit string) string {
		return "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths " +
			"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value " + unit
	}
	sshUnit := func(unit string) []string {
		return []string{execStart(unit), "systemctl show --property=Environment --property=PassEnvironment --value " + unit,
			files(unit), "systemctl show --property=EnvironmentFiles --value " + unit}
	}
	layouts := slices.Concat(sshUnit("ssh.service"), sshUnit("sshd.service"),
		[]string{"systemctl show-environment", "/usr/sbin/sshd -T", "systemctl show --property=Accept --property=Triggers ssh.socket",
			execStart("docker.service"), files("docker.service")})

	wantRan := slices.Concat(
		layouts,
		[]string{keygen("ecdsa"), keygen("ed25519"), "ssh-keygen -A", keygen("ecdsa"), keygen("ed25519")},
		again("dbus.service"),
		[]string{"systemctl daemon-reexec", busctl},
		again("cron.service"), again("rsyslog.service"),
		[]string{"systemctl stop --no-block snapd.service", show("snapd.service"), "systemctl stop snapd.service",
			"systemctl reset-failed snapd.service"},
		again("systemd-journald.service"), again("systemd-networkd.service"), again("systemd-timesyncd.service"),
		[]string{"systemctl list-jobs --no-legend --no-pager",
			"systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths " +
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service " +
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service " +
				"systemd-timesyncd.service"},
		[]string{"set the clock", active("cron.service"), active("dbus.service"), active("rsyslog.service"),
			active("systemd-journald.service"), active("systemd-networkd.service"), active("systemd-timesyncd.service")},
		layouts,
		[]string{"/usr/sbin/sshd -T", busctl, keygen("ecdsa"), keygen("ed25519"),
			"systemctl show --property=ActiveState --value podman.socket",
			"systemctl show --property=ActiveState --value snapd.socket"},
	)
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

	// A HIERARCHY THAT IS READ, then one cgroup in it that says neither 0 nor 1.
	g = newGuest(t)

	events := g.b.path(cgroupRoot + "/init.scope/cgroup.events")
	if err := os.WriteFile(events, []byte("populated 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if units, err := Units(t.Context(), g.b.root); err != nil || !slices.Contains(units, systemdScope) {
		t.Fatalf("a hierarchy that says what it holds: Units = %v, %v", units, err)
	}

	if err := os.WriteFile(events, []byte("populated maybe\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if units, err := Units(t.Context(), g.b.root); err == nil {
		t.Errorf("a cgroup that says neither 0 nor 1: Units = %v, want it refused", units)
	}
}

// UPTIME IS COUNTED IN EXACT HUNDREDTHS, as the kernel writes it, never through a float
// that puts 256.03 at 25602.
func TestUptimeIsCountedInExactHundredths(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	for raw, want := range map[string]uint64{"256.03 1.00\n": 25603, "1000.00 3900.00\n": 100000, "0.29 0.01\n": 29} {
		if err := os.WriteFile(g.b.path("/proc/uptime"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := g.b.uptimeTicks(); err != nil || got != want {
			t.Errorf("uptime %q = %d, %v; want %d", raw, got, err, want)
		}
	}

	for _, raw := range []string{"256.3 1.00\n", "256 1.00\n", "x.03 1\n"} {
		if err := os.WriteFile(g.b.path("/proc/uptime"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		if got, err := g.b.uptimeTicks(); err == nil {
			t.Errorf("uptime %q = %d, want it refused", raw, got)
		}
	}
}

// WHAT STARTED WHILE THE BUS AND SYSTEMD WERE STILL THE GOLDEN'S IS REFUSED: a unit a
// timer started between the mark and the bus's and systemd's start, outside the units
// started again, was told the golden's; one started after them is the fork's.
func TestWhatStartedBeforeTheBusWasTheForksIsRefused(t *testing.T) {
	t.Parallel()

	// SYSTEMD'S RE-EXECUTION TAKES FIVE TICKS; a process started during it, and one
	// started as the units after the clock start again.
	for name, c := range map[string]struct {
		at   string
		back uint64
		want string
	}{
		"while systemd re-executed":  {"systemctl daemon-reexec", 2, guesthold.RefusedServices},
		"while the services started": {"systemctl restart cron.service", 0, guesthold.RefusedServices},
		"after the second mark":      {"set the clock", 0, ""},
	} {
		g := newGuest(t)

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			line := strings.Join(append([]string{cmd}, args...), " ")

			if line == "systemctl daemon-reexec" {
				if err := g.advance(5 * tick); err != nil {
					return "", err
				}
			}

			if line == c.at {
				now, err := g.b.uptimeTicks()
				if err != nil {
					return "", err
				}

				g.process(t, "system.slice/apt-daily.service", 980, now-c.back)
			}

			return output(ctx, bound, cmd, args...)
		}

		// THE CLOCK'S STEP, after the second mark, fires a timer.
		setClock := g.b.setClock
		g.b.setClock = func(to time.Time) error {
			if c.at == "set the clock" {
				now, err := g.b.uptimeTicks()
				if err != nil {
					return err
				}

				g.process(t, "system.slice/apt-daily.service", 980, now)
			}

			return setClock(to)
		}

		if _, refusal := g.b.Prove(t.Context(), g.clock.Add(time.Minute), time.Now()); refusal != c.want {
			t.Errorf("a unit a timer started %s: Prove = %q, want %q", name, refusal, c.want)
		}
	}
}

// A UNIT THAT CAME WHILE THE BARRIER RAN IS THE FORK'S ONLY IF SYSTEMD SAYS IT CAME
// AFTER THE BUS AND SYSTEMD WERE: one started before, whose process may have left only
// a child, one systemd cannot date, and a cgroup no unit names, are refused.
func TestAUnitThatCameWhileTheBarrierRanIsDated(t *testing.T) {
	t.Parallel()

	// THE SECOND MARK IS 100001 TICKS, 1000.01 s: started after it, 1000.5 s.
	for name, c := range map[string]struct {
		unit    string
		started uint64
		want    string
	}{
		"after the bus and systemd": {"system.slice/apt-daily.service", 1_000_500_000, ""},
		"before them":               {"system.slice/apt-daily.service", 1_000_000_000, guesthold.RefusedServices},
		"when systemd cannot say":   {"system.slice/apt-daily.service", 0, guesthold.RefusedServices},
		"in a cgroup no unit names": {"a-container", 1_000_500_000, guesthold.RefusedServices},
		"a scope":                   {"user.slice/user-1000.slice/session-9.scope", 1_000_500_000, guesthold.RefusedServices},
		// THE SECOND MARK'S OWN TICK, 1000.01 s to 1000.02 s: in it is not after it.
		"in the second mark's tick": {"system.slice/apt-daily.service", 1_000_015_000, guesthold.RefusedServices},
	} {
		g := newGuest(t)
		g.appear = []string{c.unit}
		g.startedAt = map[string]uint64{filepath.Base(c.unit): c.started}

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("a unit that came %s: Prove = %q, want %q", name, refusal, c.want)
		}
	}

	// ONE WITH FILES OF ITS OWN sees an identity the barrier did not make.
	g := newGuest(t)
	g.appear = []string{"system.slice/apt-daily.service"}
	g.startedAt = map[string]uint64{"apt-daily.service": 1_000_500_000}

	own := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if len(args) > 8 && args[1] == "--property=Id" && args[8] == "apt-daily.service" {
			return "Id=apt-daily.service\nRootDirectory=\nRootImage=\nBindPaths=/srv/id:/etc/machine-id\n" +
				"BindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n", nil
		}

		return own(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that came with files of its own: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	// ONE SYSTEMD PLACES ELSEWHERE is not the unit the barrier found.
	g = newGuest(t)
	g.appear = []string{"system.slice/apt-daily.service"}
	g.startedAt = map[string]uint64{"apt-daily.service": 1_000_500_000}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value apt-daily.service" {
			return "/other.slice/apt-daily.service\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that came whose cgroup systemd places elsewhere: Prove = %q, want %q", refusal,
			guesthold.RefusedServices)
	}
}

// WHAT SYSTEMD STARTED WHILE THE SERVICES STARTED AGAIN IS ENDED WHOLE before the
// second mark, round by round: it started before every service was the fork's. One the
// barrier does not know, a scope, a cgroup no unit names and units that keep coming are
// refused.
func TestWhatCameWhileTheServicesStartedIsEnded(t *testing.T) {
	t.Parallel()

	const came = "system.slice/systemd-networkd-wait-online.service"

	g := newGuest(t)
	g.during = []string{came}
	g.cgroup(t, came)

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a fork whose networkd brought its wait-online back: Prove refused %q", refusal)
	}

	ended := slices.Index(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service")
	last := slices.Index(g.ran, "systemctl restart systemd-timesyncd.service")

	if ended < 0 || ended < last || !slices.Contains(g.ran, "systemctl reset-failed systemd-networkd-wait-online.service") {
		t.Errorf("the barrier ran %v, want what came ended after the last restart", g.ran)
	}

	if killed, err := os.ReadFile(g.b.path(cgroupRoot + "/" + came + "/cgroup.kill")); err != nil || string(killed) != "1" {
		t.Errorf("what came was not killed whole: cgroup.kill holds %q (%v)", killed, err)
	}

	// A ONESHOT THAT CAME, ITS START JOB LASTING AS LONG AS IT DOES, is ended while the
	// job runs rather than waited for.
	g = newGuest(t)
	g.during = []string{came}
	g.holdJobs = true

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a oneshot that came, its job running: Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service") {
		t.Errorf("a oneshot that came, its job running, was not ended: the barrier ran %v", g.ran)
	}

	// A UNIT THE BARRIER ENDED THAT A LATER RESTART BRINGS BACK is ended again.
	g = newGuest(t)

	again := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart systemd-timesyncd.service" {
			g.mu.Lock()
			delete(g.stopped, "snapd.service")
			g.mu.Unlock()
		}

		return again(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a fork whose ended snapd came back: Prove refused %q", refusal)
	}

	ends := 0

	for _, line := range g.ran {
		if line == "systemctl stop --no-block snapd.service" {
			ends++
		}
	}

	if ends != 2 {
		t.Errorf("an ended unit that came back was ended %d times, want 2", ends)
	}

	// A SERVICE THE BARRIER DOES NOT KNOW, a timer's, is ended as any other.
	g = newGuest(t)
	g.during = []string{"system.slice/podman-auto-update.service"}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a timer's service that came: Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl stop --no-block podman-auto-update.service") {
		t.Errorf("a timer's service that came was not ended: the barrier ran %v", g.ran)
	}

	for name, unit := range map[string]string{
		"a scope":                    "user.slice/user-1000.slice/session-9.scope",
		"a cgroup no unit names":     "a-container",
		"a scope in system.slice":    "system.slice/run-r1.scope",
		"a service in another slice": "system.slice/system-getty.slice/getty@tty1.service",
	} {
		g := newGuest(t)
		g.during = []string{unit}

		if refusal := g.prove(t); refusal != guesthold.RefusedServices {
			t.Errorf("%s came while the services started again: Prove = %q, want %q", name, refusal,
				guesthold.RefusedServices)
		}

		if slices.ContainsFunc(g.ran, func(line string) bool {
			return strings.HasPrefix(line, "systemctl stop --no-block "+filepath.Base(unit))
		}) {
			t.Errorf("%s was ended rather than refused", name)
		}
	}

	// A UNIT SYSTEMD STARTS WITH A JOB IT GOES ON WITH after the restart that asked for it
	// returned is waited for, and ended.
	g = newGuest(t)
	g.during = []string{came}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart systemd-timesyncd.service" {
			g.mu.Lock()
			g.jobsLeft = 3
			g.mu.Unlock()
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("a unit whose job ran on past its restart: Prove refused %q", refusal)
	}

	if !slices.Contains(g.ran, "systemctl stop --no-block systemd-networkd-wait-online.service") {
		t.Errorf("a unit whose job ran on past its restart was not ended: the barrier ran %v", g.ran)
	}

	// JOBS THAT DO NOT END are a refusal at the wait's bound.
	g = newGuest(t)

	output = g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl list-jobs --no-legend --no-pager" {
			return "7 apt-daily.service start waiting\n", nil
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("jobs that do not end: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	if g.slept < jobsWait || g.slept > jobsWait+time.Second {
		t.Errorf("jobs that do not end were waited on for %s, want %s", g.slept, jobsWait)
	}

	// STARTED AFTER THE SECOND MARK by systemd's account, so nothing but the rounds'
	// bound refuses it.
	g = newGuest(t)
	g.during = []string{came}
	g.endless = true
	g.startedAt = map[string]uint64{filepath.Base(came): 1_000_500_000}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a unit that keeps coming: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	stops := 0

	for _, line := range g.ran {
		if line == "systemctl stop --no-block systemd-networkd-wait-online.service" {
			stops++
		}
	}

	if stops != cameRounds {
		t.Errorf("a unit that keeps coming was ended %d times, want %d", stops, cameRounds)
	}
}

// THE GOLDEN QUIETS THE ON-DEMAND SOCKETS ONCE IT SETTLES, and a fork opens them only
// once it is proved: nothing the golden queued on one is served in a fork. A socket not
// listening is left alone, and one in a state the barrier cannot tell makes the golden
// unfit.
func TestTheGoldenQuietsTheOnDemandSockets(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.b.settled = false
	g.sockets = map[string]string{"podman.socket": "inactive", "snapd.socket": "active"}

	g.b.Settle(t.Context())

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("a golden that quieted its sockets: Unfit = %q", why)
	}

	// STARTED AGAIN SINCE, by anything: a golden captured listening is unfit.
	g.mu.Lock()
	g.sockets["snapd.socket"] = "active"
	g.mu.Unlock()

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a golden whose quieted socket listens again: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}

	g.mu.Lock()
	g.sockets["snapd.socket"] = "inactive"
	g.mu.Unlock()

	if !slices.Contains(g.ran, "systemctl stop snapd.socket") || slices.Contains(g.ran, "systemctl stop podman.socket") {
		t.Errorf("the golden stopped %v, want only the socket that was listening", g.ran)
	}

	g.ran = nil

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	start := slices.Index(g.ran, "systemctl start snapd.socket")
	if start < 0 || slices.Contains(g.ran, "systemctl start podman.socket") {
		t.Fatalf("the fork opened %v, want only the socket the golden quieted", g.ran)
	}

	// OPENED LAST, the fork proved: nothing the barrier runs after it.
	if rest := g.ran[start:]; len(rest) != 2 || rest[1] != "systemctl is-active --quiet snapd.socket" {
		t.Errorf("after the socket was opened the barrier ran %v, want only its proof", rest)
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); err != nil {
		t.Fatalf("the fork was not marked unique: %v", err)
	}

	// A SOCKET SOMETHING STARTS WHILE THE BARRIER RUNS refuses the fork: it would listen
	// with nothing proved behind it.
	g = newGuest(t)

	listen := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart cron.service" {
			g.mu.Lock()
			g.sockets = map[string]string{"snapd.socket": "active"}
			g.mu.Unlock()
		}

		return listen(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("a socket started while the barrier ran: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}

	g = newGuest(t)
	g.b.settled = false
	g.sockets = map[string]string{"snapd.socket": "deactivating"}

	g.b.Settle(t.Context())

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a socket in a state the barrier cannot tell: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}
}

// THE SSH SERVER'S AND DOCKER ENGINE'S CONFIGURATION ARE READ AS THEY READ THEM: a
// directive's "=", every Include operand, its options and its unit's arguments; and the
// engine started directly with only arguments the barrier knows.
func TestTheConfigurationIsReadAsTheServerReadsIt(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, nil
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	write := func(g *aGuest, file, content string) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(g.b.path(file)), 0o755),
			os.WriteFile(g.b.path(file), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	for name, change := range map[string]func(g *aGuest){
		"a host key given with =":        func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "HostKey=/srv/key\n") },
		"a host key given with = spaced": func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "HostKey = /srv/key\n") },
		"an Include's second operand": func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf /srv/more.conf\n")
		},
		"a host certificate elsewhere": func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "HostCertificate /srv/cert.pub\n")
		},
		"options in /etc/default/ssh": func(g *aGuest) {
			write(g, "/etc/default/ssh", "SSHD_OPTS=\"-h /srv/key\"\n")
		},
		"an argument in the SSH server's unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D -f /srv/sshd_config ; }\n")
		},
		"a wrapper for the Docker engine": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/local/bin/dockerd ; argv[]=/usr/local/bin/dockerd -H fd:// ; }\n")
		},
		"a variable for the Docker engine": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// $DOCKER_OPTS ; }\n")
		},
	} {
		g := newGuest(t)
		change(g)

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedIdentity)
		}
	}

	// UBUNTU'S OWN PASS: its options empty, its unit's arguments, a comment naming a key.
	g := newGuest(t)
	write(g, "/etc/default/ssh", "# Default settings for openssh-server.\nSSHD_OPTS=\n")
	write(g, "/etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\n#HostKey /srv/key\nPort 22\n")

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("Ubuntu's own configuration: Prove refused %q", refusal)
	}
}

// WHAT THE SSH SERVER AND DOCKER ENGINE WOULD LOAD IS ACCOUNTED FOR, as each would load
// it and as their units start them: a quoted directive, a program other than the one
// its arguments name, options from the unit or another file or in another form, a host
// key sshd itself would load from elsewhere, a start that cannot be read; and, last, a
// layout a service changed while it started again, or a key the barrier did not make.
func TestWhatTheDaemonsWouldLoadIsAccountedFor(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, nil
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	write := func(g *aGuest, file, content string) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(g.b.path(file)), 0o755),
			os.WriteFile(g.b.path(file), []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	during := func(g *aGuest, do func()) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart cron.service" {
				do()
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	for name, c := range map[string]struct {
		change func(g *aGuest)
		want   string
	}{
		"a quoted keyword": {func(g *aGuest) { write(g, "/etc/ssh/sshd_config", "\"HostKey\" /srv/key\n") }, guesthold.RefusedIdentity},
		"a quoted argument": {func(g *aGuest) {
			write(g, "/etc/ssh/sshd_config", "Include \"/srv/more.conf\"\n")
		}, guesthold.RefusedIdentity},
		"a program other than its argv[0]": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/srv/wrapper ; argv[]=/usr/sbin/sshd -D $SSHD_OPTS ; }\n")
		}, guesthold.RefusedIdentity},
		"a Docker program other than its argv[0]": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/srv/wrapper ; argv[]=/usr/bin/dockerd -H fd:// ; }\n")
		}, guesthold.RefusedIdentity},
		"a start that cannot be read": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service", "{ argv[]=/usr/bin/dockerd ; }\n")
		}, guesthold.RefusedIdentity},
		"options in the unit": {func(g *aGuest) {
			answer(g, "systemctl show --property=Environment --property=PassEnvironment --value ssh.service",
				"SSHD_OPTS=-h/srv/key\n")
		}, guesthold.RefusedIdentity},
		"options from another file": {func(g *aGuest) {
			answer(g, "systemctl show --property=EnvironmentFiles --value ssh.service",
				"/etc/default/ssh (ignore_errors=yes)\n/srv/ssh.env (ignore_errors=no)\n")
		}, guesthold.RefusedIdentity},
		"options given with a space": {func(g *aGuest) { write(g, sshdOptions, "SSHD_OPTS =\"-h /srv/key\"\n") }, guesthold.RefusedIdentity},
		"a key sshd would load from elsewhere": {func(g *aGuest) {
			answer(g, "/usr/sbin/sshd -T", "hostkey /srv/key\n")
		}, guesthold.RefusedIdentity},
		"a layout changed while the services started": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/ssh/sshd_config", "HostKey /srv/key\n") })
		}, guesthold.RefusedIdentity},
		"a key the barrier did not make": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/ssh/ssh_host_dsa_key", "ssh-dss GOLDEN-DSA") })
		}, guesthold.RefusedIdentity},
		"a root of the SSH server's own": {func(g *aGuest) {
			answer(g, "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value ssh.service",
				"/srv/root\n")
		}, guesthold.RefusedIdentity},
		"paths bound over the Docker engine's": {func(g *aGuest) {
			answer(g, "systemctl show --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages --value docker.service",
				"/srv/docker:/var/lib/docker\n")
		}, guesthold.RefusedIdentity},
		"options passed from systemd": {func(g *aGuest) {
			answer(g, "systemctl show --property=Environment --property=PassEnvironment --value ssh.service",
				"\nSSHD_OPTS\n")
		}, guesthold.RefusedIdentity},
		"options in systemd's environment": {func(g *aGuest) {
			answer(g, "systemctl show-environment", "PATH=/usr/bin\nSSHD_OPTS=-h /srv/key\n")
		}, guesthold.RefusedIdentity},
		"a path in one record and its arguments in the next": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value ssh.service",
				"{ path=/usr/sbin/sshd ; ignore_errors=no } { argv[]=/usr/sbin/sshd -D ; }\n")
		}, guesthold.RefusedIdentity},
		"a start outside a record": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// }\n")
		}, guesthold.RefusedIdentity},
		"a start that is no record": {func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service", "/srv/wrapper\n")
		}, guesthold.RefusedIdentity},
		"Docker's older key put back": {func(g *aGuest) {
			during(g, func() { write(g, dockerKey, "{}") })
		}, guesthold.RefusedIdentity},
		"the golden's name put back in /etc/hosts": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/hosts", "127.0.1.1 billet-guest\n") })
		}, guesthold.RefusedIdentity},
		"an SSH server started for each connection": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket",
				"Accept=yes\nTriggers=ssh.service\n")
		}, guesthold.RefusedIdentity},
		"an SSH socket that starts another unit": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket",
				"Accept=no\nTriggers=other-ssh.service\n")
		}, guesthold.RefusedIdentity},
		"no SSH socket": {func(g *aGuest) {
			answer(g, "systemctl show --property=Accept --property=Triggers ssh.socket", "Accept=no\nTriggers=\n")
		}, ""},
		"a unit started again with paths bound of its own": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=/srv/id:/etc/machine-id\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-timesyncd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"a unit started again that systemd does not answer for": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"an answer missing a property": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "Id=cron.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=dbus.service\nRootDirectory=\nRootImage=\nDescription=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=rsyslog.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=snapd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-journald.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-networkd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n\nId=systemd-timesyncd.service\nRootDirectory=\nRootImage=\nBindPaths=\nBindReadOnlyPaths=\nTemporaryFileSystem=\nMountImages=\n")
		}, guesthold.RefusedIdentity},
		"an answer the barrier cannot read": {func(g *aGuest) {
			answer(g, "systemctl show --property=Id --property=RootDirectory --property=RootImage --property=BindPaths "+
				"--property=BindReadOnlyPaths --property=TemporaryFileSystem --property=MountImages cron.service "+
				"dbus.service rsyslog.service snapd.service systemd-journald.service systemd-networkd.service "+
				"systemd-timesyncd.service", "a line\n")
		}, guesthold.RefusedIdentity},
		"Docker's older key a link to another": {func(g *aGuest) {
			write(g, "/srv/key.json", "{}")

			if err := os.Symlink(g.b.path("/srv/key.json"), g.b.path(dockerKey)); err != nil {
				t.Fatal(err)
			}
		}, guesthold.RefusedIdentity},
		"Docker's older key one of two names": {func(g *aGuest) {
			write(g, dockerKey, "{}")

			if err := os.Link(g.b.path(dockerKey), g.b.path("/etc/docker/kept.json")); err != nil {
				t.Fatal(err)
			}
		}, guesthold.RefusedIdentity},
		"Docker's older key a file of its own": {func(g *aGuest) { write(g, dockerKey, "{}") }, ""},
		"the golden's name in another case put back in /etc/hosts": {func(g *aGuest) {
			during(g, func() { write(g, "/etc/hosts", "127.0.1.1 BILLET-GUEST\n") })
		}, guesthold.RefusedIdentity},
		"an empty option and a comment": {func(g *aGuest) {
			write(g, sshdOptions, "# SSHD_OPTS=-h /srv/key\nSSHD_OPTS=\"\"\n")
		}, ""},
	} {
		g := newGuest(t)
		c.change(g)

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, c.want)
		}
	}
}

// A COMMENT IN /etc/hosts BEGINS AT ANY "#", one against a name among them: the name
// before it is replaced and the comment kept.
func TestACommentInHostsIsTheCommentsOwn(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if err := os.WriteFile(g.b.path("/etc/hosts"), []byte("127.0.1.1 billet-guest#the guest\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if hosts, want := g.read(t, "/etc/hosts"), "127.0.1.1 "+g.hostname+" #the guest\n"; hosts != want {
		t.Errorf("/etc/hosts is %q, want %q", hosts, want)
	}

	// A NAME IN ANOTHER CASE IS THE NAME: a lookup in /etc/hosts ignores case.
	g = newGuest(t)

	if err := os.WriteFile(g.b.path("/etc/hosts"), []byte("127.0.1.1 Billet-Guest localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Fatalf("Prove refused %q", refusal)
	}

	if hosts, want := g.read(t, "/etc/hosts"), "127.0.1.1 "+g.hostname+" localhost\n"; hosts != want {
		t.Errorf("/etc/hosts is %q, want %q", hosts, want)
	}
}

// THE LAST VIEW OF WHAT RUNS MUST BE THE GUEST'S TOO: one that shows neither systemd
// nor the agent says nothing of what came while the barrier ran.
func TestTheLastViewIsTheGuestsToo(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	running := g.b.running

	// EMPTY ONLY ONCE THE CLOCK IS READ, after the second mark: the view newcomers reads.
	g.b.running = func(ctx context.Context) ([]string, error) {
		g.mu.Lock()
		last := g.stepped
		g.mu.Unlock()

		if !last {
			return running(ctx)
		}

		return nil, nil
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("an empty last view: Prove = %q, want %q", refusal, guesthold.RefusedServices)
	}
}

// THE MARKER IS WHERE THE BROWSER ENGINE LOOKS FOR IT: the engine names the path itself,
// importing nothing of the barrier's, so the two are held equal here.
func TestTheMarkerIsWhereTheBrowserEngineReadsIt(t *testing.T) {
	t.Parallel()

	if MarkerPath != guestbrowser.UniqueMarker {
		t.Errorf("the barrier marks %s and the browser engine reads %s", MarkerPath, guestbrowser.UniqueMarker)
	}
}

// A GOLDEN'S JUDGEMENT PAST ITS BOUND JUDGED NOTHING.
func TestAJudgementPastItsBoundIsUnfit(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("a fit golden: Unfit = %q", why)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if why := g.b.Unfit(ctx); why != guesthold.RefusedServices {
		t.Errorf("a judgement past its bound: Unfit = %q, want %q", why, guesthold.RefusedServices)
	}
}

// A WALK OF THE CGROUPS ENDS WITH THE BARRIER'S BOUND.
func TestAWalkOfTheCgroupsEndsWithTheBound(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if units, err := Units(ctx, g.b.root); !errors.Is(err, context.Canceled) {
		t.Errorf("Units past its bound = %v, %v; want the bound", units, err)
	}

	if found, err := g.b.survivors(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("survivors past its bound = %v, %v; want the bound", found, err)
	}
}

// SYSTEMD IS PROVED TO HOLD THE MACHINE ID THE BARRIER MADE, not whatever the file says
// when it is asked: a file that held the golden's id while systemd re-executed, and was
// put back after, leaves systemd with the golden's.
func TestSystemdHoldsTheIDTheBarrierMade(t *testing.T) {
	t.Parallel()

	g := newGuest(t)

	var made string

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		switch strings.Join(append([]string{cmd}, args...), " ") {
		case "systemctl daemon-reexec":
			raw, err := os.ReadFile(g.b.path("/etc/machine-id"))
			if err != nil {
				return "", err
			}

			made = string(raw)

			// REPLACED, as a read-only file is: written over it would fail.
			if err := writeFile(g.b.path("/etc/machine-id"), goldenMachineID+"\n", 0o444); err != nil {
				return "", err
			}
		case "systemctl show --property=ControlGroup --value cron.service":
			if err := writeFile(g.b.path("/etc/machine-id"), made, 0o444); err != nil {
				return "", err
			}
		}

		return output(ctx, bound, cmd, args...)
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedServices {
		t.Errorf("systemd re-executed on the golden's machine id: Prove = %q, want %q", refusal,
			guesthold.RefusedServices)
	}
}

// A UNIT SYSTEMD GIVES NO CGROUP IS PASSED ONLY IF THE ONE FOUND IS GONE OR EMPTY.
func TestAUnitWithNoCgroupOfSystemdsIsProvedEmpty(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		events string
		gone   bool
		want   string
	}{
		"its cgroup gone":   {"", true, ""},
		"its cgroup empty":  {"populated 0\n", false, ""},
		"its cgroup in use": {"populated 1\n", false, guesthold.RefusedServices},
	} {
		g := newGuest(t)
		dir := g.b.path(cgroupRoot + "/system.slice/cron.service")

		if c.gone {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte(c.events), 0o644); err != nil {
			t.Fatal(err)
		}

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == "systemctl show --property=ControlGroup --value cron.service" {
				return "\n", nil
			}

			return output(ctx, bound, cmd, args...)
		}

		if refusal := g.prove(t); refusal != c.want {
			t.Errorf("a unit systemd gives no cgroup, %s: Prove = %q, want %q", name, refusal, c.want)
		}

		// REFUSED BEFORE IT IS STARTED AGAIN, not by what a restart then found.
		if c.want != "" && slices.Contains(g.ran, "systemctl restart cron.service") {
			t.Errorf("a unit systemd gives no cgroup, %s: it was started again", name)
		}
	}
}

// A KEY TYPE `ssh-keygen -A` ADDED IS PROVED TOO: its private half must be its
// public's.
func TestAKeyTypeAddedIsProvedToo(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.keyTypes = append(g.keyTypes, "ssh-rsa:rsa")

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
		out, err := output(ctx, bound, cmd, args...)
		if cmd == "ssh-keygen" && args[0] == "-y" && strings.HasSuffix(args[2], "ssh_host_rsa_key") {
			return "ssh-rsa SOMETHING-ELSE\n", err
		}

		return out, err
	}

	if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
		t.Errorf("an added key whose private half is not its public's: Prove = %q, want %q", refusal,
			guesthold.RefusedIdentity)
	}
}

// THE RESEED IS WAITED FOR NO LONGER THAN ITS BOUND, by what passed or by the barrier's
// own, however long each read of the log takes.
func TestTheReseedIsWaitedForNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(g *aGuest) context.Context{
		"reads that took its bound": func(g *aGuest) context.Context {
			g.b.since = func(time.Time) time.Duration { return reseedWait }

			return t.Context()
		},
		"a barrier past its own": func(*aGuest) context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			return ctx
		},
	} {
		g := newGuest(t)
		g.b.log = func() ([]Record, error) { return []Record{{Seq: 374, Message: "something else"}}, nil }
		ctx := change(g)

		if _, refusal := g.b.Prove(ctx, g.clock, time.Now()); refusal != guesthold.RefusedReseed {
			t.Errorf("%s: Prove = %q, want %q", name, refusal, guesthold.RefusedReseed)
		}

		if g.slept != 0 {
			t.Errorf("%s: waited %s more for the reseed", name, g.slept)
		}
	}
}

// WHAT REGENERATE MADE IS PROVED AGAIN LAST, where each part is kept: a service started
// again that put back the golden's private key behind the fork's public half, the
// golden's id in D-Bus's own copy, or the golden's name in /etc/hostname, is caught.
func TestWhatRegenerateMadeIsProvedAgainLast(t *testing.T) {
	t.Parallel()

	for name, put := range map[string]func(g *aGuest) error{
		"the golden's private key": func(g *aGuest) error {
			return os.WriteFile(g.b.path("/etc/ssh/ssh_host_ed25519_key"), []byte("ssh-ed25519 GOLDEN-ED"), 0o600)
		},
		"the golden's machine id in D-Bus's copy": func(g *aGuest) error {
			return errors.Join(os.Remove(g.b.path(dbusMachineID)),
				os.WriteFile(g.b.path(dbusMachineID), []byte(goldenMachineID+"\n"), 0o444))
		},
		"the golden's name in /etc/hostname": func(g *aGuest) error {
			return os.WriteFile(g.b.path("/etc/hostname"), []byte("billet-guest\n"), 0o644)
		},
	} {
		g := newGuest(t)

		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == "systemctl restart cron.service" {
				if err := put(g); err != nil {
					return "", err
				}
			}

			return output(ctx, bound, cmd, args...)
		}

		if refusal := g.prove(t); refusal != guesthold.RefusedIdentity {
			t.Errorf("%s put back while the services started: Prove = %q, want %q", name, refusal,
				guesthold.RefusedIdentity)
		}
	}
}

// AN IDENTITY KEPT WHERE THE BARRIER DOES NOT MAKE IT NEW IS REFUSED: an SSH server
// told of a host key elsewhere or reading a configuration the barrier does not, a
// Docker engine whose unit names a root or configuration of its own, a unit whose
// cgroup systemd places elsewhere, a cgroup there without its control files, a service
// started again that is not running after the sweep, and a configuration too large to
// be one.
func TestAnIdentityKeptElsewhereIsRefused(t *testing.T) {
	t.Parallel()

	answer := func(g *aGuest, line, out string, err error) {
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			if strings.Join(append([]string{cmd}, args...), " ") == line {
				return out, err
			}

			return output(ctx, bound, cmd, args...)
		}
	}

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	for name, change := range map[string]func(g *aGuest){
		"a host key elsewhere": func(g *aGuest) {
			must(os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Port 22\nHostKey /srv/keys/host\n"), 0o644))
		},
		"a host key elsewhere, in an included file": func(g *aGuest) {
			must(errors.Join(os.MkdirAll(g.b.path(sshdConfigDir), 0o755),
				os.WriteFile(g.b.path(sshdConfigDir+"/50-keys.conf"), []byte("hostkey /etc/ssh/keys/one\n"), 0o644)))
		},
		"a configuration the barrier does not read": func(g *aGuest) {
			must(os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Include /srv/ssh/*.conf\n"), 0o644))
		},
		"a Docker root in its unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --data-root=/srv/docker ; }\n", nil)
		},
		"a Docker configuration in its unit": func(g *aGuest) {
			answer(g, "systemctl show --property=ExecStart --value docker.service",
				"{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --config-file /srv/daemon.json ; }\n", nil)
		},
		"a unit systemd places elsewhere": func(g *aGuest) {
			answer(g, "systemctl show --property=ControlGroup --value cron.service", "/other.slice/cron.service\n", nil)
		},
		"a cgroup there without its kill": func(g *aGuest) {
			must(os.Remove(g.b.path(cgroupRoot + "/system.slice/cron.service/cgroup.kill")))
		},
		"a cgroup there without its processes": func(g *aGuest) {
			must(os.Remove(g.b.path(cgroupRoot + "/system.slice/rsyslog.service/cgroup.procs")))
		},
		// RUNNING AFTER ITS RESTART, AND NOT AFTER THE SWEEP: the second time it is asked.
		"a service not running after the sweep": func(g *aGuest) {
			asked := 0
			output := g.b.output
			g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
				if strings.Join(append([]string{cmd}, args...), " ") == "systemctl is-active --quiet rsyslog.service" {
					asked++
					if asked == 2 {
						return "", errors.New("exit status 3")
					}
				}

				return output(ctx, bound, cmd, args...)
			}
		},
		// VALID AS FAR AS IT IS READ, so only its size refuses it.
		"a configuration too large to be one": func(g *aGuest) {
			must(os.WriteFile(g.b.path(dockerConfig),
				append([]byte(`{"data-root": "/var/lib/docker"}`), bytes.Repeat([]byte(" "), maxFile)...), 0o644))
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

		// A UNIT SYSTEMD PLACES ELSEWHERE IS NEVER STARTED AGAIN: the barrier would kill
		// one cgroup and start another.
		if name == "a unit systemd places elsewhere" && slices.Contains(g.ran, "systemctl restart cron.service") {
			t.Errorf("%s: cron was started again", name)
		}
	}

	// THE DEFAULTS PASS: the keys `ssh-keygen -A` makes, and the configuration
	// directory Ubuntu includes.
	g := newGuest(t)

	if err := errors.Join(os.MkdirAll(g.b.path(sshdConfigDir), 0o755),
		os.WriteFile(g.b.path("/etc/ssh/sshd_config"), []byte("Include /etc/ssh/sshd_config.d/*.conf\n"+
			"#HostKey /srv/not-read\nHostKey /etc/ssh/ssh_host_ed25519_key\n"), 0o644)); err != nil {
		t.Fatal(err)
	}

	if refusal := g.prove(t); refusal != "" {
		t.Errorf("an SSH server told of the default keys: Prove refused %q", refusal)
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

	// A HOLD THAT CANNOT READ THE KERNEL'S LOG has removed the marker all the same.
	if err := writeFile(g.b.path(MarkerPath), "an earlier barrier's\n", 0o644); err != nil {
		t.Fatal(err)
	}

	err := g.b.start(func() ([]Record, error) { return nil, errors.New("no /dev/kmsg") })
	if err == nil {
		t.Fatal("a hold that could not read the kernel's log began")
	}

	if _, err := os.Stat(g.b.path(MarkerPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker after a hold that could not read the kernel's log: %v, want it gone", err)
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

	for _, unknown := range []string{"system.slice/docker.service", "user.slice/user-1000.slice/session-1.scope",
		"user.slice/user-1000.slice/user@1000.service", "user.slice/cron.service", "cron.service"} {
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

	got, err := Units(t.Context(), guest)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"a-container", "init.scope", "system.slice/containerd.service", "system.slice/dbus.service",
		"system.slice/oneshot-left-a-daemon.service", "system.slice/system-getty.slice/getty@tty1.service",
		"user.slice/user-1000.slice/session-3.scope"}
	if !slices.Equal(got, want) {
		t.Errorf("Units = %v, want %v", got, want)
	}

	group("system.slice", "1", "42\n")

	if got, err := Units(t.Context(), guest); err != nil || !slices.Contains(got, "system.slice") {
		t.Errorf("a process in a slice itself: Units = %v, %v; want the slice reported", got, err)
	}

	// A USERSPACE PROCESS IN THE ROOT CGROUP is reported, as "/".
	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("2\n77\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := Units(t.Context(), guest); err != nil || !slices.Contains(got, "/") {
		t.Errorf("a process in the root cgroup: Units = %v, %v; want the root reported", got, err)
	}

	if err := os.Remove(filepath.Join(root, "system.slice", "dbus.service", "cgroup.events")); err != nil {
		t.Fatal(err)
	}

	if _, err := Units(t.Context(), guest); err == nil {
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

		// THE TWO MARKS' TICKS are waited out whatever the sweep does.
		if g.slept > 2*tick+sweepWait+sweepPoll {
			t.Errorf("%s: waited %s for what was killed to be gone, want at most %s", name, g.slept, sweepWait)
		}

		if name == "a kill that fails" && g.slept > 2*tick {
			t.Errorf("a kill that fails: waited %s before refusing, want it refused at once", g.slept-2*tick)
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

// A TIME SPAN IS READ AS SYSTEMCTL SHOW PRINTS IT, and one it does not print is refused,
// never read as no time at all.
func TestATimeSpanIsReadAsSystemctlPrintsIt(t *testing.T) {
	t.Parallel()

	for span, want := range map[string]time.Duration{
		"1min 30s": 90 * time.Second, "90s": 90 * time.Second, "100ms": 100 * time.Millisecond,
		"500us": 500 * time.Microsecond, "2d 3h": 51 * time.Hour, "0": 0, "1w": 7 * 24 * time.Hour,
	} {
		if got, bounded, err := systemdSpan(span); err != nil || !bounded || got != want {
			t.Errorf("systemdSpan(%q) = %s, %t, %v; want %s", span, got, bounded, err, want)
		}
	}

	if _, bounded, err := systemdSpan("infinity"); err != nil || bounded {
		t.Errorf("systemdSpan(infinity) = %t, %v; want unbounded", bounded, err)
	}

	for _, bad := range []string{"", "abc", "5x", "1min x", "-3s"} {
		if _, _, err := systemdSpan(bad); err == nil {
			t.Errorf("systemdSpan(%q) read as a time span", bad)
		}
	}
}

// A SOCKET'S STOP IS GIVEN WHAT SYSTEMD ITSELF GUARANTEES OF WHAT IT STARTS (#1110): twice
// the stop timeout of every unit it triggers, which systemd ends by its kill signal once
// that passes, so a stop slowed by load is waited for rather than refused at a bound of
// its own; a unit systemd never ends is given what is left of the quiet's bound, and one
// whose timeout cannot be read, or a stop that does not end in its bound, leaves the
// golden unfit, never assumed quiet.
func TestASocketsStopIsGivenWhatSystemdGuaranteesOfWhatItStarts(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		timeout   string
		timeoutOK bool
		stopFails bool
		bound     time.Duration
		fit       bool
	}{
		"ninety seconds":    {"1min 30s", true, false, commandBound + 3*time.Minute, true},
		"never ended":       {"infinity", true, false, quietBound, true},
		"unread":            {"", false, false, 0, false},
		"a stop that hangs": {"1min 30s", true, true, commandBound + 3*time.Minute, false},
	} {
		g := newGuest(t)
		g.b.settled = false
		g.sockets = map[string]string{"snapd.socket": "active"}

		var stopBound time.Duration

		inner := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, cmd string, args ...string) (string, error) {
			switch strings.Join(append([]string{cmd}, args...), " ") {
			case "systemctl show --property=Triggers --value snapd.socket":
				return "snapd.service\n", nil
			case "systemctl show --property=TimeoutStopUSec --value snapd.service":
				if !c.timeoutOK {
					return "", errors.New("the bus did not answer")
				}

				return c.timeout + "\n", nil
			case "systemctl stop snapd.socket":
				stopBound = bound

				if c.stopFails {
					return "", errors.New("signal: killed")
				}
			}

			return inner(ctx, bound, cmd, args...)
		}

		g.b.Settle(t.Context())

		why := g.b.Unfit(t.Context())

		switch {
		case c.fit && why != "":
			t.Errorf("%s: Unfit = %q, want fit", name, why)
		case !c.fit && why != guesthold.RefusedServices:
			t.Errorf("%s: Unfit = %q, want %q", name, why, guesthold.RefusedServices)
		}

		if stopBound != c.bound {
			t.Errorf("%s: the stop was given %s, want %s", name, stopBound, c.bound)
		}
	}
}
