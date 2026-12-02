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

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// teardownMargin is what the outer run keeps of its deadline for the sandbox's teardown
// after the inner run's own; minInner is the least an inner run is started with.
const (
	teardownMargin = 2 * time.Minute
	minInner       = time.Minute
)

// netnsEtc is where `ip netns exec` finds the files it binds over /etc for a namespace,
// and netnsRun where `ip netns add` pins a named one.
const (
	netnsEtc = "/etc/netns"
	netnsRun = "/run/netns"
)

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

	if !strings.HasPrefix(name, "billet-selftest-") {
		t.Fatalf("realsandbox: %s=%q does not name a sandbox", EnvName, name)
	}

	same, err := sameNamespace("/proc/thread-self/ns/net", filepath.Join(netnsRun, name))
	if err != nil || !same {
		t.Fatalf("realsandbox: %s=%s, and this process does not run in that namespace (%v)", EnvName, name, err)
	}

	s := Sandbox{
		Name: name, Bridge: os.Getenv(EnvBridge), RBD: os.Getenv(EnvRBD), ChrootBase: chrootBase(),
		JailUIDMin: jailUIDMin(t), JailUIDCount: DefaultJailUIDCount,
	}

	if s.Bridge == "" {
		t.Fatalf("realsandbox: inside %s with no bridge", name)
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

// chrootBase and jailUIDMin are the sandbox's, from the environment or the defaults.
func chrootBase() string {
	if base := os.Getenv(EnvChrootBase); base != "" {
		return base
	}

	return DefaultChrootBase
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

		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-teardownMargin/2))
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
	netns, uplink, table, etc, leases bool
	dnsmasq                           *exec.Cmd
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

	s := Sandbox{
		Name: "billet-selftest-" + tag, Bridge: "bst" + tag, ChrootBase: chrootBase(), JailUIDMin: jailUIDMin(t),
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
		"--no-resolv", "--dhcp-leasefile="+filepath.Join(leases, "dnsmasq.leases"), "--log-facility=-")...)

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

		if err := m.dnsmasq.Wait(); err != nil && !isKilled(err) {
			t.Logf("realsandbox: the sandbox's dnsmasq ended: %v", err)
		}
	}

	// EACH STEP ITS OWN BOUND, so one that hangs (a process in D state) leaves the rest to
	// be removed rather than failing them all at once.
	bounded := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	}

	if m.netns {
		// NOTHING LEFT RUNNING IN IT: a process an inner run that timed out left behind
		// would keep the namespace, its devices and its maps alive once its name is gone.
		ctx, cancel := bounded()
		endEveryProcessIn(ctx, t, s.Name)
		cancel()

		// THE SANDBOX'S OWN EXCLUSION, named for its namespace, in the host's /run.
		removeExclusionOf(t, s.Name)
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

// endEveryProcessIn kills every process in the named namespace and waits, within ctx,
// for the namespace to hold none, failing t on any it could not end.
func endEveryProcessIn(ctx context.Context, t *testing.T, name string) {
	t.Helper()

	for {
		out, err := command(ctx, "ip", "netns", "pids", name).Output()
		if err != nil {
			t.Errorf("realsandbox: list the processes in %s: %v", name, err)

			return
		}

		pids := strings.Fields(string(out))
		if len(pids) == 0 {
			return
		}

		t.Logf("realsandbox: ending what is left running in %s: %v", name, pids)

		for _, raw := range pids {
			pid, err := strconv.Atoi(raw)
			if err != nil || pid <= 1 {
				continue
			}

			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("realsandbox: end process %d in %s: %v", pid, name, err)
			}
		}

		wait := time.NewTimer(200 * time.Millisecond)

		select {
		case <-ctx.Done():
			wait.Stop()
			t.Errorf("realsandbox: processes are still running in %s: %v", name, pids)

			return
		case <-wait.C:
		}
	}
}

// removeExclusionOf removes the egress exclusion a node in the named namespace took,
// named by the namespace's device and inode.
func removeExclusionOf(t *testing.T, name string) {
	t.Helper()

	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(netnsRun, name), &st); err != nil {
		t.Errorf("realsandbox: read the namespace %s: %v", name, err)

		return
	}

	lock := filepath.Join(egress.ExclusionDir, fmt.Sprintf("egress-%d-%d.lock", uint64(st.Dev), st.Ino)) //nolint:unconvert // Dev's width differs by architecture
	if err := os.Remove(lock); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("realsandbox: remove the sandbox's egress exclusion %s: %v", lock, err)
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
