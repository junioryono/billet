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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// teardownMargin is what the outer run keeps of its deadline for the sandbox's teardown
// after the inner run's own.
const teardownMargin = 2 * time.Minute

// netnsEtc is where `ip netns exec` finds the files it binds over /etc for a namespace.
const netnsEtc = "/etc/netns"

// command is one command a sandbox is built, run or taken down with: its program and
// arguments are this package's own or the test's environment, an operator's.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: the sandbox's own commands
}

// Enter answers the sandbox this test runs in. In the machine's first network namespace
// it builds one, runs this test again inside it, fails this run if that one failed, and
// ends this run either way; a namespace that is neither the machine's first nor a
// sandbox's is refused, since nothing says what else it holds. The caller is root and
// has decided the test can run here.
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

	t.SkipNow()

	return Sandbox{}
}

// inside is the sandbox named name, read from the environment the outer run gave, once
// this process proves it is not in the machine's first network namespace.
func inside(t *testing.T, name string) Sandbox {
	t.Helper()

	first, err := inFirstNamespace()
	if err != nil || first {
		t.Fatalf("realsandbox: %s=%s, and this process runs in the machine's own network namespace (%v)", EnvName,
			name, err)
	}

	s := Sandbox{
		Name: name, Bridge: os.Getenv(EnvBridge), RBD: os.Getenv(EnvRBD), ChrootBase: chrootBase(),
		JailUIDMin: jailUIDMin(t), JailUIDCount: DefaultJailUIDCount,
	}

	if s.Bridge == "" || s.RBD == "" {
		t.Fatalf("realsandbox: inside %s with no bridge (%q) or rbd (%q)", name, s.Bridge, s.RBD)
	}

	return s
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
	own, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		return false, err
	}

	first, err := os.Readlink("/proc/1/ns/net")
	if err != nil {
		return false, err
	}

	return own == first, nil
}

// runInside runs t's test again inside s, its output this run's, and fails t if it did.
func runInside(t *testing.T, s Sandbox) {
	t.Helper()

	args := []string{"netns", "exec", s.Name, "sh", "-c", `mount -t cgroup2 cgroup2 /sys/fs/cgroup && exec "$@"`,
		"sh", os.Args[0], "-test.run", runPattern(t.Name()), "-test.v", "-test.count", "1"}

	if deadline, ok := t.Deadline(); ok {
		left := time.Until(deadline) - teardownMargin
		if left <= 0 {
			t.Fatal("realsandbox: no time is left for the test inside its sandbox")
		}

		args = append(args, "-test.timeout", left.Truncate(time.Second).String())
	}

	// NOT THE TEST'S CONTEXT: the inner run ends at its own -test.timeout, and its
	// cleanups must run before the sandbox they need is taken down.
	cmd := command(context.WithoutCancel(t.Context()), "ip", args...)
	cmd.Env = append(os.Environ(), EnvName+"="+s.Name, EnvBridge+"="+s.Bridge, EnvRBD+"="+s.RBD,
		EnvChrootBase+"="+s.ChrootBase, fmt.Sprintf("%s=%d", EnvJailUIDMin, s.JailUIDMin))
	cmd.Stdout, cmd.Stderr = t.Output(), t.Output()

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

// Build makes a sandbox for t, removed by name when t ends, whatever made it end.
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

	// REGISTERED BEFORE ANYTHING IS MADE, so a build that stops partway leaves nothing.
	var dnsmasq *exec.Cmd

	t.Cleanup(func() { teardown(t, s, n, dnsmasq) })

	if out, err := command(t.Context(), "ip", "-4", "-o", "addr", "show", "to", n.hostEnd+"/30").Output(); err != nil ||
		strings.TrimSpace(string(out)) != "" {
		t.Fatalf("realsandbox: the uplink's range %s/30 is in use on this host or could not be read (%v): %s",
			n.hostEnd, err, out)
	}

	inNS := func(args ...string) []string { return append([]string{"netns", "exec", s.Name}, args...) }

	for _, step := range [][]string{
		{"ip", "netns", "add", s.Name},
		{"ip", "link", "add", n.uplink, "type", "veth", "peer", "name", "eth0", "netns", s.Name},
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
	if err := os.MkdirAll(etc, 0o755); err != nil { //nolint:gosec // G301: read by every process in the sandbox
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(etc, "resolv.conf"), []byte("nameserver "+n.subnet+".1\n"), //nolint:gosec // G306: read by every process in the sandbox
		0o644); err != nil {
		t.Fatal(err)
	}

	leases := filepath.Join(config.DHCPLeaseDir, s.Bridge)
	if err := os.MkdirAll(leases, 0o755); err != nil { //nolint:gosec // G301: dnsmasq's, as a node's bridge's is
		t.Fatal(err)
	}

	dnsmasq = command(context.WithoutCancel(t.Context()), "ip", inNS("dnsmasq", "--keep-in-foreground",
		"--conf-file=/dev/null", "--bind-interfaces", "--interface="+s.Bridge, "--except-interface=lo",
		fmt.Sprintf("--dhcp-range=%s.10,%s.250,12h", n.subnet, n.subnet), "--server=1.1.1.1", "--server=8.8.8.8",
		"--no-resolv", "--dhcp-leasefile="+filepath.Join(leases, "dnsmasq.leases"), "--log-facility=-")...)

	if err := dnsmasq.Start(); err != nil {
		dnsmasq = nil
		t.Fatalf("realsandbox: start the sandbox's dnsmasq: %v", err)
	}

	s.RBD = rbdThroughTheHost(t)

	waitForResolver(t, s, n)

	return s
}

// rbdThroughTheHost writes an rbd that runs the host's in the host's network namespace,
// under ForkLock, since an executable written while another goroutine forks can be held
// open by that child and refuse to exec.
func rbdThroughTheHost(t *testing.T) string {
	t.Helper()

	hostRBD, err := exec.LookPath("rbd")
	if err != nil {
		t.Fatalf("realsandbox: no rbd on this host: %v", err)
	}

	path := filepath.Join(t.TempDir(), "rbd")
	script := "#!/bin/sh\nexec nsenter --net=/proc/1/ns/net -- " + hostRBD + " \"$@\"\n"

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

	deadline := time.Now().Add(30 * time.Second)

	for {
		out, err := command(t.Context(), "ip", "netns", "exec", s.Name, "getent", "ahostsv4", "example.com").
			CombinedOutput()
		if err == nil {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("realsandbox: the sandbox's resolver on %s.1 answered nothing within 30s (%v): %s", n.subnet,
				err, out)
		}

		time.Sleep(time.Second)
	}
}

// teardown removes what Build made, by name, and says what it could not.
func teardown(t *testing.T, s Sandbox, n sandboxNet, dnsmasq *exec.Cmd) {
	t.Helper()

	if dnsmasq != nil && dnsmasq.Process != nil {
		if err := dnsmasq.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("realsandbox: end the sandbox's dnsmasq: %v", err)
		}

		if err := dnsmasq.Wait(); err != nil && !isKilled(err) {
			t.Logf("realsandbox: the sandbox's dnsmasq ended: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()

	for _, step := range [][]string{
		{"nft", "delete", "table", "ip", n.table},
		{"ip", "link", "del", n.uplink},
		{"ip", "netns", "del", s.Name},
	} {
		if out, err := command(ctx, step[0], step[1:]...).CombinedOutput(); err != nil && !absent(string(out)) {
			t.Errorf("realsandbox: %v: %v: %s", step, err, out)
		}
	}

	for _, dir := range []string{filepath.Join(netnsEtc, s.Name), filepath.Join(config.DHCPLeaseDir, s.Bridge)} {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("realsandbox: remove %s: %v", dir, err)
		}
	}

	// WHAT IT MADE IS GONE, read back from the host.
	if out, err := command(ctx, "ip", "netns", "list").Output(); err != nil || strings.Contains(string(out), s.Name) {
		t.Errorf("realsandbox: the namespace %s is still there, or could not be told (%v)", s.Name, err)
	}

	if err := command(ctx, "ip", "link", "show", n.uplink).Run(); err == nil {
		t.Errorf("realsandbox: the uplink %s is still there", n.uplink)
	}

	if out, err := command(ctx, "nft", "list", "tables").Output(); err != nil || strings.Contains(string(out), n.table) {
		t.Errorf("realsandbox: the table %s is still there, or could not be told (%v)", n.table, err)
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
