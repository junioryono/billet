//go:build linux

package realsandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// teardownMargin is what the outer run keeps of its deadline for the sandbox's teardown
// after the inner run's own; minInner is the least an inner run is started with.
const (
	teardownMargin = 4 * time.Minute
	minInner       = time.Minute
)

// netnsEtc is where `ip netns exec` finds the files it binds over /etc for a namespace,
// and netnsRun where `ip netns add` pins a named one.
const (
	netnsEtc = "/etc/netns"
	netnsRun = "/run/netns"
)

// sandboxName is a sandbox's namespace name, whole: nothing a path could escape through.
var sandboxName = regexp.MustCompile(`^billet-selftest-[0-9a-f]{6}$`)

// instanceName is a microVM's name, as the provider makes it: what a jail is named for.
var instanceName = regexp.MustCompile(`^billet-[0-9a-f]{32}$`)

// plainPath is a path that is safe to write into a shell script as it is.
var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._+-]+$`)

// command is one command a sandbox is built, run or taken down with: its program and
// arguments are this package's own or the test's environment, an operator's.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: the sandbox's own commands
}

// Enter answers the sandbox this test runs in. In the machine's first network namespace
// it builds one, runs this test again inside it, fails this run if that one failed, and
// ends this run either way; a namespace that is neither the machine's first nor the
// sandbox the environment names is refused, since nothing says what else it holds. The
// caller is root and has decided the test can run here.
func Enter(t *testing.T) Sandbox {
	t.Helper()

	if name := os.Getenv(EnvName); name != "" {
		return inside(t, name)
	}

	first, err := inFirstNamespace()
	if err != nil {
		t.Fatalf("realsandbox: could not tell which network namespace this test runs in: %v", err)
	}

	if !first {
		t.Fatal("realsandbox: this test runs in a network namespace that is neither the machine's own nor a " +
			"sandbox's; run it in the machine's, and it runs itself in a sandbox of its own")
	}

	// TIME FOR THE RUN AND THE TEARDOWN BEFORE ANYTHING IS MADE.
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < teardownMargin+minInner {
		t.Fatalf("realsandbox: %s is left before the test's deadline, less than a sandbox's run and teardown",
			time.Until(deadline))
	}

	s := Build(t)

	runInside(t, s)

	// THE OUTER RUN HAS NO BODY OF ITS OWN: the inner run's result is the test's, above.
	t.SkipNow()

	return Sandbox{}
}

// inside is the sandbox named name, read from the environment the outer run gave, once
// this process proves its network namespace is that one, by the device and inode of the
// namespace `ip netns add` pinned under its name.
func inside(t *testing.T, name string) Sandbox {
	t.Helper()

	if !sandboxName.MatchString(name) {
		t.Fatalf("realsandbox: %s=%q does not name a sandbox", EnvName, name)
	}

	same, err := sameNamespace("/proc/thread-self/ns/net", filepath.Join(netnsRun, name))
	if err != nil || !same {
		t.Fatalf("realsandbox: %s=%s, and this process does not run in that namespace (%v)", EnvName, name, err)
	}

	// AND NOT THE MACHINE'S, whatever name was pinned to it.
	if first, err := inFirstNamespace(); err != nil || first {
		t.Fatalf("realsandbox: %s=%s names the machine's own network namespace, or that could not be told (%v)",
			EnvName, name, err)
	}

	s := Sandbox{
		Name: name, Bridge: os.Getenv(EnvBridge), RBD: os.Getenv(EnvRBD), ChrootBase: os.Getenv(EnvChrootBase),
		JailUIDMin: jailUIDMin(t), JailUIDCount: DefaultJailUIDCount,
	}

	if s.Bridge == "" || s.ChrootBase == "" {
		t.Fatalf("realsandbox: inside %s with no bridge (%q) or chroot base (%q)", name, s.Bridge, s.ChrootBase)
	}

	return s
}

// sameNamespace says whether two namespace files name one namespace.
func sameNamespace(a, b string) (bool, error) {
	var sa, sb syscall.Stat_t

	if err := syscall.Stat(a, &sa); err != nil {
		return false, err
	}

	if err := syscall.Stat(b, &sb); err != nil {
		return false, err
	}

	return sa.Dev == sb.Dev && sa.Ino == sb.Ino, nil
}

// chrootBase is the sandbox's own, under DefaultChrootPrefix: never one an operator
// names, since what its teardown ends is judged by a jail under it.
func chrootBase(tag string) string {
	return DefaultChrootPrefix + tag
}

func jailUIDMin(t *testing.T) int {
	t.Helper()

	raw := os.Getenv(EnvJailUIDMin)
	if raw == "" {
		return DefaultJailUIDMin
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n < 1000 {
		t.Fatalf("%s=%q is not a uid above the system's", EnvJailUIDMin, raw)
	}

	return n
}

// inFirstNamespace says whether this process shares the network namespace of the
// machine's first process.
func inFirstNamespace() (bool, error) {
	return sameNamespace("/proc/thread-self/ns/net", "/proc/1/ns/net")
}

// runInside runs t's test again inside s, its output this run's, and fails t if it did.
// It is ended at the outer run's deadline less half the teardown's margin, whatever the
// inner run's own timeout made of it.
func runInside(t *testing.T, s Sandbox) {
	t.Helper()

	args := []string{"netns", "exec", s.Name, "sh", "-c", `mount -t cgroup2 cgroup2 /sys/fs/cgroup && exec "$@"`,
		"sh", os.Args[0], "-test.run", runPattern(t.Name()), "-test.v", "-test.count", "1"}

	// NOT THE TEST'S CONTEXT: the inner run's cleanups must run before the sandbox they
	// need is taken down, so it ends at its own deadline, and this one only after.
	ctx := context.WithoutCancel(t.Context())

	if deadline, ok := t.Deadline(); ok {
		left := time.Until(deadline) - teardownMargin
		if left < minInner {
			t.Fatalf("realsandbox: %s is left for the test inside its sandbox, less than %s", left, minInner)
		}

		args = append(args, "-test.timeout", left.Truncate(time.Second).String())

		var cancel context.CancelFunc

		// THREE MINUTES OF THE MARGIN ARE THE TEARDOWN'S, whatever became of the inner run.
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-3*time.Minute))
		defer cancel()
	}

	cmd := command(ctx, "ip", args...)
	cmd.Env = append(os.Environ(), EnvName+"="+s.Name, EnvBridge+"="+s.Bridge, EnvRBD+"="+s.RBD,
		EnvChrootBase+"="+s.ChrootBase, fmt.Sprintf("%s=%d", EnvJailUIDMin, s.JailUIDMin))
	cmd.Stdout, cmd.Stderr = t.Output(), t.Output()

	// A PROCESS THE INNER RUN LEFT HOLDING ITS OUTPUT does not hold this run past its end.
	cmd.WaitDelay = 10 * time.Second

	t.Logf("realsandbox: running %s inside %s", t.Name(), s.Name)

	if err := cmd.Run(); err != nil {
		t.Fatalf("realsandbox: %s failed inside %s: %v", t.Name(), s.Name, err)
	}

	t.Logf("realsandbox: %s ended inside %s, as its own output above says", t.Name(), s.Name)
}

// sandboxNet is the names and addresses a sandbox's network is made of.
type sandboxNet struct {
	uplink, table, hostEnd, inside, subnet string
}

// made is what a Build has made, each recorded once it is made and taken down by name.
type made struct {
	netns, uplink, table, etc, leases, chroot bool
	dnsmasq                                   *exec.Cmd
	// ns is the namespace `ip netns add` made, by device and inode, read once it was made:
	// what teardown judges processes by, and what the name must still pin to be removed.
	ns syscall.Stat_t
}

// Build makes a sandbox for t, removed by name when t ends, whatever made it end. Each
// piece is made only where its name is free, and only what this Build made is taken down:
// a sandbox another run holds under the same tag is never this one's to remove.
func Build(t *testing.T) Sandbox {
	t.Helper()

	raw := make([]byte, 3)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}

	if fixed := os.Getenv(EnvTag); fixed != "" {
		decoded, err := hex.DecodeString(fixed)
		if err != nil || len(decoded) != 3 {
			t.Fatalf("realsandbox: %s=%q is not six hex digits", EnvTag, fixed)
		}

		raw = decoded
	}

	tag := hex.EncodeToString(raw)

	// A TEST OF HOMES GETS THE ROLE'S OWN GUARD, rendered from network.nft.j2 for this
	// sandbox's bridge, never a copy of its shape: what a deployment's workspace reaches
	// its storage network through is what this one does.
	guard := os.Getenv(EnvGuard)
	if os.Getenv(EnvCephFSNetwork) != "" && guard == "" {
		t.Fatalf("realsandbox: %s is set, so the sandbox needs the host role's guard rendered from network.nft.j2 "+
			"for its bridge bst<%s> in %s", EnvCephFSNetwork, EnvTag, EnvGuard)
	}

	// ITS OWN BLOCK OF JAIL UIDS, from its tag unless an operator named one, apart from a
	// production node's and, but for a chance of 1 in 16384, another sandbox's.
	uidMin := DefaultJailUIDMin + (int(raw[1]&0x3f)<<8|int(raw[2]))*DefaultJailUIDCount
	if os.Getenv(EnvJailUIDMin) != "" {
		uidMin = jailUIDMin(t)
	}

	s := Sandbox{
		Name: "billet-selftest-" + tag, Bridge: "bst" + tag, ChrootBase: chrootBase(tag), JailUIDMin: uidMin,
		JailUIDCount: DefaultJailUIDCount,
	}

	n := sandboxNet{uplink: "bsu" + tag, table: "billet_selftest_" + tag,
		hostEnd: fmt.Sprintf("198.19.%d.%d", raw[0], raw[1]&0xfc|1),
		inside:  fmt.Sprintf("198.19.%d.%d", raw[0], raw[1]&0xfc|2),
		subnet:  fmt.Sprintf("10.250.%d", raw[2])}

	var m made

	t.Cleanup(func() { teardown(t, s, n, &m) })

	if out, err := command(t.Context(), "ip", "-4", "-o", "addr", "show", "to", n.hostEnd+"/30").Output(); err != nil ||
		strings.TrimSpace(string(out)) != "" {
		t.Fatalf("realsandbox: the uplink's range %s/30 is in use on this host or could not be read (%v): %s",
			n.hostEnd, err, out)
	}

	inNS := func(args ...string) []string { return append([]string{"netns", "exec", s.Name}, args...) }

	// EACH REFUSED WHERE ITS NAME IS TAKEN: `ip netns add`, a link's add and `nft create`
	// fail on a name that exists, and a directory is made only where none is.
	run(t, "ip", "netns", "add", s.Name)
	m.netns = true

	if err := syscall.Stat(filepath.Join(netnsRun, s.Name), &m.ns); err != nil {
		t.Fatalf("realsandbox: read the namespace %s just made: %v", s.Name, err)
	}

	// ITS OWN CHROOT BASE, made exclusively: the jails, claims and locks of this sandbox's
	// runs and no other's, and what its teardown knows its VMMs by.
	if err := os.Mkdir(s.ChrootBase, 0o700); err != nil { //nolint:gosec // G703: the prefix and a tag of six hex digits
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", s.ChrootBase, err)
	}

	m.chroot = true

	run(t, "ip", "link", "add", n.uplink, "type", "veth", "peer", "name", "eth0", "netns", s.Name)
	m.uplink = true

	for _, step := range [][]string{
		{"ip", "addr", "add", n.hostEnd + "/30", "dev", n.uplink},
		{"ip", "link", "set", n.uplink, "up"},
		{"ip", "-n", s.Name, "link", "set", "lo", "up"},
		{"ip", "-n", s.Name, "addr", "add", n.inside + "/30", "dev", "eth0"},
		{"ip", "-n", s.Name, "link", "set", "eth0", "up"},
		{"ip", "-n", s.Name, "route", "add", "default", "via", n.hostEnd},
		append([]string{"ip"}, inNS("sysctl", "-qw", "net.ipv4.ip_forward=1")...),
		{"ip", "-n", s.Name, "link", "add", s.Bridge, "type", "bridge"},
		{"ip", "-n", s.Name, "addr", "add", n.subnet + ".1/24", "dev", s.Bridge},
		{"ip", "-n", s.Name, "link", "set", s.Bridge, "up"},
	} {
		run(t, step...)
	}

	nft(t, nil, fmt.Sprintf("create table ip %s\n", n.table))
	m.table = true

	nft(t, nil, fmt.Sprintf("table ip %s {\n\tchain postrouting {\n\t\ttype nat hook postrouting priority srcnat; "+
		"policy accept;\n\t\tip saddr %s/30 oifname != %q masquerade\n\t}\n}\n", n.table, n.inside, n.uplink))

	// INSIDE: the bridge's guests masqueraded out of the uplink, and the host role's guard:
	// rendered (EnvGuard), or as far as a node's egress host asks it (egress.GuardRuleComment).
	nft(t, inNS(), fmt.Sprintf("table ip sandbox_nat {\n\tchain postrouting {\n\t\ttype nat hook postrouting "+
		"priority srcnat; policy accept;\n\t\tip saddr %s.0/24 oifname \"eth0\" masquerade\n\t}\n}\n", n.subnet))

	if guard != "" {
		rendered, err := os.ReadFile(guard) //nolint:gosec // G304: the operator's rendering of the role's guard
		if err != nil {
			t.Fatalf("realsandbox: read the rendered guard %s: %v", guard, err)
		}

		nft(t, inNS(), string(rendered))
	} else {
		nft(t, inNS(), fmt.Sprintf("table inet billet_guard {\n\tchain input {\n\t\ttype filter hook input "+
			"priority filter; policy accept;\n\t\tiifname %q ct status dnat ct original proto-dst 53 accept "+
			"comment %q\n\t}\n}\n", s.Bridge, egress.GuardRuleComment))
	}

	// THE TEST'S OWN PROCESS RESOLVES THROUGH THE SANDBOX: `ip netns exec` binds this over
	// /etc/resolv.conf, whose stub listens in the host's namespace alone.
	etc := filepath.Join(netnsEtc, s.Name)
	if err := os.MkdirAll(netnsEtc, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(etc, 0o755); err != nil { //nolint:gosec // G301: read by every process in the sandbox
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", etc, err)
	}

	m.etc = true

	if err := os.WriteFile(filepath.Join(etc, "resolv.conf"), []byte("nameserver "+n.subnet+".1\n"), //nolint:gosec // G306: read by every process in the sandbox
		0o644); err != nil {
		t.Fatal(err)
	}

	leases := filepath.Join(config.DHCPLeaseDir, s.Bridge)
	if err := os.MkdirAll(config.DHCPLeaseDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(leases, 0o755); err != nil { //nolint:gosec // G301: dnsmasq's, as a node's bridge's is
		t.Fatalf("realsandbox: %s is another sandbox's or could not be made: %v", leases, err)
	}

	m.leases = true

	dnsmasq := command(context.WithoutCancel(t.Context()), "ip", inNS("dnsmasq", "--keep-in-foreground",
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+s.Bridge, "--except-interface=lo",
		fmt.Sprintf("--dhcp-range=%s.10,%s.250,12h", n.subnet, n.subnet), "--server=1.1.1.1", "--server=8.8.8.8",
		"--no-resolv", "--dhcp-leasefile="+filepath.Join(leases, "dnsmasq.leases"), "--log-facility=-",
		// NO PID FILE: its default is the host's dnsmasq's, in the /run the sandbox shares.
		"--pid-file=")...)

	if err := dnsmasq.Start(); err != nil {
		t.Fatalf("realsandbox: start the sandbox's dnsmasq: %v", err)
	}

	m.dnsmasq = dnsmasq

	s.RBD = rbdThroughTheHost(t)

	waitForResolver(t, s, n)

	return s
}

// rbdThroughTheHost writes an rbd that runs the host's in the host's network and mount
// namespaces, so it maps where udev answers and resolves as the host does; none where the
// host has no rbd. Written under ForkLock, since an executable written while another
// goroutine forks can be held open by that child and refuse to exec.
func rbdThroughTheHost(t *testing.T) string {
	t.Helper()

	hostRBD, err := exec.LookPath("rbd")
	if err != nil {
		t.Logf("realsandbox: no rbd on this host, so the sandbox has none: %v", err)

		return ""
	}

	if !plainPath.MatchString(hostRBD) {
		t.Fatalf("realsandbox: the host's rbd at %q cannot be written into a script as it is", hostRBD)
	}

	path := filepath.Join(t.TempDir(), "rbd")
	script := "#!/bin/sh\nexec nsenter --net=/proc/1/ns/net --mount=/proc/1/ns/mnt -- " + hostRBD + " \"$@\"\n"

	syscall.ForkLock.Lock()
	err = os.WriteFile(path, []byte(script), 0o755) //nolint:gosec // G306: an executable the inner run execs
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	return path
}

// waitForResolver waits, within a bound, for the sandbox's dnsmasq to answer a name from
// the internet through the uplink, which a guest's resolver will ask.
func waitForResolver(t *testing.T, s Sandbox, n sandboxNet) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	for {
		out, err := command(ctx, "ip", "netns", "exec", s.Name, "getent", "ahostsv4", "example.com").CombinedOutput()
		if err == nil {
			return
		}

		if ctx.Err() != nil {
			t.Fatalf("realsandbox: the sandbox's resolver on %s.1 answered nothing within 30s (%v): %s", n.subnet,
				err, out)
		}

		time.Sleep(time.Second)
	}
}

// teardown removes what Build made, by name, and says what it could not.
func teardown(t *testing.T, s Sandbox, n sandboxNet, m *made) {
	t.Helper()

	if m.dnsmasq != nil && m.dnsmasq.Process != nil {
		if err := m.dnsmasq.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("realsandbox: end the sandbox's dnsmasq: %v", err)
		}

		// REAPED WITHIN A BOUND, so the rest of the teardown runs whatever it does.
		reaped := make(chan error, 1)

		go func() { reaped <- m.dnsmasq.Wait() }()

		wait := time.NewTimer(10 * time.Second)

		select {
		case err := <-reaped:
			if err != nil && !isKilled(err) {
				t.Logf("realsandbox: the sandbox's dnsmasq ended: %v", err)
			}
		case <-wait.C:
			t.Errorf("realsandbox: the sandbox's dnsmasq was not reaped within 10s")
		}

		wait.Stop()
	}

	// EACH STEP ITS OWN BOUND, so one that hangs (a process in D state) leaves the rest to
	// be removed rather than failing them all at once.
	bounded := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
	}

	// NOTHING LEFT RUNNING IN IT: a process an inner run that timed out left behind, in the
	// sandbox's namespace or jailed under its chroot base (a workspace's VMM is in a
	// namespace of its own; jailedUnder), would keep its devices, jails and maps once its
	// name is gone.
	ended := true

	if m.netns || m.chroot {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		ended = endEveryProcessOf(ctx, t, s, m)
		cancel()
	}

	// THE NAME STILL PINS WHAT WAS MADE, or nothing under it is this sandbox's to remove.
	if m.netns {
		var now syscall.Stat_t
		if err := syscall.Stat(filepath.Join(netnsRun, s.Name), &now); err != nil || now.Dev != m.ns.Dev ||
			now.Ino != m.ns.Ino {
			t.Errorf("realsandbox: %s no longer names the namespace this sandbox made (%v), so it and the uplink "+
				"are left", s.Name, err)

			// THE NAME AND THE UPLINK MAY BE ANOTHER RUN'S BY NOW, since the namespace's end took
			// the uplink with it; the table, chroot base and directories this run made exclusively
			// are still its own, since a run under the same tag could not make them again.
			m.netns, m.uplink = false, false
		}
	}

	// THE SANDBOX'S OWN EXCLUSION, named for its namespace, in the host's /run, once
	// nothing that could hold it is left.
	if m.netns && ended {
		removeExclusionOf(t, m.ns)
	}

	var steps [][]string

	if m.table {
		steps = append(steps, []string{"nft", "delete", "table", "ip", n.table})
	}

	if m.uplink {
		steps = append(steps, []string{"ip", "link", "del", n.uplink})
	}

	if m.netns {
		steps = append(steps, []string{"ip", "netns", "del", s.Name})
	}

	for _, step := range steps {
		ctx, cancel := bounded()
		out, err := command(ctx, step[0], step[1:]...).CombinedOutput()

		cancel()

		if err != nil && !absent(string(out)) {
			t.Errorf("realsandbox: %v: %v: %s", step, err, out)
		}
	}

	ctx, cancel := bounded()
	defer cancel()

	// THE CHROOT BASE, only once no jail is left in it.
	if m.chroot {
		// ANY EXECUTABLE'S DIRECTORY, as the provider finds them, and only once nothing
		// rooted in the base is left running.
		jails, err := filepath.Glob(filepath.Join(s.ChrootBase, "*firecracker*", "*"))

		switch {
		case !ended:
			t.Errorf("realsandbox: %s is left, since what ran in it could not all be ended", s.ChrootBase)
		case err != nil || len(jails) > 0:
			t.Errorf("realsandbox: %s still holds jails, so it is left: %v (%v)", s.ChrootBase, jails, err)
		default:
			if err := os.RemoveAll(s.ChrootBase); err != nil {
				t.Errorf("realsandbox: remove %s: %v", s.ChrootBase, err)
			}
		}
	}

	for dir, ok := range map[string]bool{
		filepath.Join(netnsEtc, s.Name): m.etc, filepath.Join(config.DHCPLeaseDir, s.Bridge): m.leases,
	} {
		if ok {
			if err := os.RemoveAll(dir); err != nil {
				t.Errorf("realsandbox: remove %s: %v", dir, err)
			}
		}
	}

	// WHAT IT MADE IS GONE, read back from listings that succeeded.
	if m.netns {
		if out, err := command(ctx, "ip", "netns", "list").Output(); err != nil || strings.Contains(string(out), s.Name) {
			t.Errorf("realsandbox: the namespace %s is still there, or could not be told (%v)", s.Name, err)
		}
	}

	if m.uplink {
		if out, err := command(ctx, "ip", "-o", "link", "show").Output(); err != nil ||
			strings.Contains(string(out), " "+n.uplink+"@") || strings.Contains(string(out), " "+n.uplink+":") {
			t.Errorf("realsandbox: the uplink %s is still there, or could not be told (%v)", n.uplink, err)
		}
	}

	if m.table {
		if out, err := command(ctx, "nft", "list", "tables").Output(); err != nil ||
			strings.Contains(string(out), n.table) {
			t.Errorf("realsandbox: the table %s is still there, or could not be told (%v)", n.table, err)
		}
	}
}

// endEveryProcessOf kills every process in the sandbox's namespace or jailed under its
// chroot base (jailedUnder), and waits, within ctx, until none is left, answering whether none is. Each is
// signalled through a pidfd opened before it is judged, so a pid reused since it was read
// is never signalled.
func endEveryProcessOf(ctx context.Context, t *testing.T, s Sandbox, m *made) bool {
	t.Helper()

	// THE NAMESPACE IT MADE, by the identity read when it was made, never by its name now;
	// and a jailed VMM, in a namespace of its own and pivoted into its jail, by a jail under
	// the chroot base this run made (jailedUnder).
	ours := func(pid int) bool {
		var ns syscall.Stat_t
		if m.netns && syscall.Stat(fmt.Sprintf("/proc/%d/ns/net", pid), &ns) == nil &&
			ns.Dev == m.ns.Dev && ns.Ino == m.ns.Ino {
			return true
		}

		// A JAILED VMM, in a namespace of its own and pivoted into its jail, by a jail under
		// the chroot base this run made exclusively: its jailer names the base, and the VMM's
		// --id a jail there (jailedUnder). Never by a uid alone, nor a base it did not make.
		return m.chroot && jailedUnder(pid, s.ChrootBase)
	}

	for {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			t.Errorf("realsandbox: list the host's processes: %v", err)

			return false
		}

		var left []int

		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 1 || pid == os.Getpid() || !ours(pid) {
				continue
			}

			left = append(left, pid)

			fd, err := unix.PidfdOpen(pid, 0)
			if err != nil {
				continue
			}

			// JUDGED AGAIN THROUGH THE PIDFD'S PROCESS, so a pid reused between the read and
			// the open is not this sandbox's.
			if ours(pid) {
				if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
					t.Errorf("realsandbox: end process %d of %s: %v", pid, s.Name, err)
				}
			}

			_ = unix.Close(fd)
		}

		if len(left) == 0 {
			return true
		}

		t.Logf("realsandbox: ending what is left of %s: %v", s.Name, left)

		wait := time.NewTimer(200 * time.Millisecond)

		select {
		case <-ctx.Done():
			wait.Stop()
			t.Errorf("realsandbox: processes of %s are still running: %v", s.Name, left)

			return false
		case <-wait.C:
		}
	}
}

// jailedUnder says whether pid is a microVM, or its jailer, whose jail is under base: the
// jailer's command line names base (--chroot-base-dir), and once it has exec'd the VMM,
// pivoted into the jail so its root link need not show base, the VMM's --id names a jail
// directory that is there under base. A production node's jails are under its own base.
func jailedUnder(pid int, base string) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}

	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")

	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--chroot-base-dir":
			if args[i+1] == base {
				return true
			}
		case "--id":
			// AN INSTANCE'S NAME, AND NOTHING A PATH COULD MAKE MORE OF: never "." or "..".
			id := args[i+1]
			if !instanceName.MatchString(id) {
				continue
			}

			dirs, err := os.ReadDir(base)
			if err != nil {
				continue
			}

			for _, d := range dirs {
				if !d.IsDir() || !strings.Contains(d.Name(), "firecracker") {
					continue
				}

				if _, err := os.Lstat(filepath.Join(base, d.Name(), id)); err == nil { //nolint:gosec // G703: an id held to instanceName
					return true
				}
			}
		}
	}

	return false
}

// removeExclusionOf removes the egress exclusion a node in the namespace st names took,
// named by the namespace's device and inode.
func removeExclusionOf(t *testing.T, st syscall.Stat_t) {
	t.Helper()

	lock := filepath.Join(egress.ExclusionDir, fmt.Sprintf("egress-%d-%d.lock", uint64(st.Dev), st.Ino)) //nolint:unconvert // Dev's width differs by architecture

	for _, file := range []string{egress.HolderPath(lock), lock} {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("realsandbox: remove the sandbox's egress exclusion %s: %v", file, err)
		}
	}
}

// isKilled says a process's end was the kill teardown sent it.
func isKilled(err error) bool {
	exit, found := errors.AsType[*exec.ExitError](err)
	if !found {
		return false
	}

	status, ok := exit.Sys().(syscall.WaitStatus)

	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

// absent says a removal failed because the thing was not there.
func absent(out string) bool {
	return strings.Contains(out, "No such file or directory") || strings.Contains(out, "Cannot find device") ||
		strings.Contains(out, "does not exist")
}

// run runs one command of a sandbox's build, failing t if it fails.
func run(t *testing.T, args ...string) {
	t.Helper()

	if out, err := command(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("realsandbox: %v: %v: %s", args, err, out)
	}
}

// nft loads script, in the namespace prefix runs in (none for the host's).
func nft(t *testing.T, prefix []string, script string) {
	t.Helper()

	args := []string{"nft", "-f", "-"}
	if prefix != nil {
		args = append(append([]string{"ip"}, prefix...), args...)
	}

	cmd := command(t.Context(), args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(script)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("realsandbox: load %q: %v: %s", script, err, out)
	}
}
