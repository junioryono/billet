//go:build linux

package realsandbox

import (
	"bufio"
	"bytes"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// sleepEnv makes this test binary a stand-in that sleeps, for a process rooted in a jail.
const sleepEnv = "REALSANDBOX_TEST_SLEEP"

func init() {
	if os.Getenv(sleepEnv) == "1" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

// standIn starts cmd and ends it with the test.
func standIn(t *testing.T, cmd *exec.Cmd) {
	t.Helper()

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Errorf("end the stand-in: %v", err)
		}

		if err := cmd.Wait(); err == nil {
			t.Error("the stand-in ended on its own, so it may have been another process when judged")
		}
	})
}

// A PROCESS IS THE SANDBOX'S BY THE KERNEL'S IDENTITIES, never its arguments nor a link:
// its network namespace the one the sandbox holds, or its root a jail's root directory under
// the sandbox's base. A process that carries a jail's id, or names the base, and is rooted
// elsewhere is left, and so is one a link at a jail's root points at.
func TestAProcessIsTheSandboxsOnlyByTheKernelsIdentities(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	id := "billet-0123456789abcdef0123456789abcdef"
	jail := filepath.Join(base, "firecracker-v1.16.1", id)

	if err := os.MkdirAll(jail, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30; :", "sh", "--id", id, "--chroot-base-dir", base)
	standIn(t, cmd)

	s := Sandbox{Name: "billet-selftest-000000", ChrootBase: base}

	// A LINK AT THE JAIL'S ROOT TO THE HOST'S /, where the stand-in is rooted: not the
	// sandbox's, whatever its arguments say.
	if err := os.Symlink("/", filepath.Join(jail, "root")); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != notOurs {
		t.Fatalf("a process rooted where a link at a jail's root points = %d, want it left", got)
	}

	// AND BY ITS NETWORK NAMESPACE, the one the sandbox holds.
	var own syscall.Stat_t
	if err := syscall.Stat("/proc/self/ns/net", &own); err != nil {
		t.Fatal(err)
	}

	if got := belongs(cmd.Process.Pid, s, &made{netns: true, ns: own}); got != isOurs {
		t.Fatalf("a process in the sandbox's namespace = %d, want it the sandbox's", got)
	}

	// A PROCESS GONE IS NOT THE SANDBOX'S.
	if got := belongs(1<<22+12345, s, &made{chroot: true, netns: true, ns: own}); got != notOurs {
		t.Fatalf("a process that is not there = %d, want it left", got)
	}

	// A JAIL WHOSE ROOT CANNOT BE READ IS COULD-NOT-TELL, never an inventory without it.
	if os.Geteuid() != 0 {
		locked := filepath.Join(base, "firecracker-v1.17.0")
		if err := os.MkdirAll(filepath.Join(locked, id), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := os.Chmod(locked, 0o700); err != nil {
				t.Errorf("restore %s: %v", locked, err)
			}
		})

		if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != cannotTell {
			t.Fatalf("a process judged against jails that could not all be read = %d, want could-not-tell", got)
		}
	}
}

// A PROCESS GENUINELY ROOTED IN A JAIL UNDER THE BASE IS THE SANDBOX'S: a copy of this
// static test binary, chrooted into the jail's root, as the jailer roots a VMM. Root only.
func TestAProcessRootedInAJailIsTheSandboxs(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("not root: a process is rooted in a jail by chroot")
	}

	// A COPY OF THIS BINARY RUNS IN AN EMPTY JAIL ONLY IF IT NEEDS NO INTERPRETER.
	if exe, err := elf.Open(os.Args[0]); err != nil {
		t.Fatal(err)
	} else {
		dynamic := slices.ContainsFunc(exe.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP })

		_ = exe.Close()

		if dynamic {
			t.Skip("this test binary is dynamically linked, so it cannot run in an empty jail")
		}
	}

	base := t.TempDir()
	jailRoot := filepath.Join(base, "firecracker-v1.16.1", "billet-0123456789abcdef0123456789abcdef", "root")

	if err := os.MkdirAll(jailRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	self, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer self.Close()

	syscall.ForkLock.Lock()
	copied, err := os.OpenFile(filepath.Join(jailRoot, "standin"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)

	if err == nil {
		_, err = io.Copy(copied, self)
		err = errorsJoin(err, copied.Close())
	}

	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "/standin")
	cmd.Env = []string{sleepEnv + "=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: jailRoot}
	standIn(t, cmd)

	s := Sandbox{Name: "billet-selftest-000000", ChrootBase: base}

	if got := belongs(cmd.Process.Pid, s, &made{chroot: true}); got != isOurs {
		t.Fatalf("a process rooted in a jail under the base = %d, want it the sandbox's", got)
	}

	if got := belongs(cmd.Process.Pid, s, &made{}); got != notOurs {
		t.Fatalf("a process judged against a base this run did not make = %d, want it left", got)
	}
}

// errorsJoin keeps the first error of two.
func errorsJoin(first, second error) error {
	if first != nil {
		return first
	}

	return second
}

// matrixEnv names what TestRealSandboxCarriesItsOutcome's inner run does: pass, fail, skip,
// hang, or subtests; ackEnv names the file the driver makes once it has looked at what the
// hang named.
const (
	matrixEnv = "BILLET_TEST_SANDBOX_MATRIX"
	ackEnv    = "BILLET_TEST_SANDBOX_ACK"
)

// A SANDBOX CARRIES ITS TEST'S OUTCOME OUT (#1299), by hand, as root on a host whose machine
// namespace it may build in: the inner run does what BILLET_TEST_SANDBOX_MATRIX says, and the
// outer run is read for it. pass passes outside, fail fails, skip skips, hang (run with a
// -test.timeout that leaves the inner run two minutes or so) fails with nothing recorded and
// its sandbox still taken down, and subtests (run with -test.run naming one of a, b) runs only
// the subtest the outer run selected. The inner run also proves Inside agrees with Enter.
func TestRealSandboxCarriesItsOutcome(t *testing.T) {
	what := os.Getenv(matrixEnv)
	if what == "" {
		t.Skipf("set %s, as root, to see a sandbox carry its test's outcome out", matrixEnv)
	}

	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	s, ok := Enter(t)
	if !ok {
		return
	}

	t.Log("entered the body")

	if in := Inside(t); in != s {
		t.Fatalf("Inside answers %+v inside %+v", in, s)
	}

	switch what {
	case "pass":
		t.Logf("passing inside %s, as asked", s.Name)
	case "fail":
		t.Fatalf("failing inside %s, as asked", s.Name)
	case "skip":
		t.Skipf("skipping inside %s, as asked", s.Name)
	case "hang":
		// A NAMESPACE NAMED INSIDE, which its run's own /run/netns holds, so the host never sees it.
		named := "rs-hang-" + s.Tag()
		if out, err := exec.CommandContext(t.Context(), "ip", "netns", "add", named).CombinedOutput(); err != nil {
			t.Fatalf("name a namespace inside: %v: %s", err, out)
		}

		t.Logf("named %s, hanging inside %s, as asked", named, s.Name)

		// HELD WHILE THE DRIVER LOOKS: it says when it has, by a file it names, and this says it saw
		// that, so the driver knows it looked while the namespace was held.
		if ack := os.Getenv(ackEnv); ack != "" {
			for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				if _, err := os.Stat(ack); err == nil {
					t.Logf("acknowledged inside %s", s.Name)

					break
				}
			}
		}

		time.Sleep(time.Hour)
	case "norecord":
		// A CLEAN EXIT THAT RUNS NO CLEANUP, so nothing is recorded.
		os.Exit(0)
	case "subtests":
		for _, name := range []string{"a", "b"} {
			t.Run(name, func(t *testing.T) { t.Logf("subtest %s ran inside %s", name, s.Name) })
		}
	default:
		t.Fatalf("%s=%q is none of pass, fail, skip, hang, norecord or subtests", matrixEnv, what)
	}
}

// EACH OUTCOME IS CARRIED OUT, AND EACH SANDBOX TAKEN DOWN, driven: TestRealSandboxCarriesItsOutcome
// run as its own process for each case, as root, and its outer result read from the line the
// outer run writes at its start, the subtests that ran, and the namespace it named gone after.
// Opt-in, as root: BILLET_TEST_SANDBOX_DRIVE=1. About five minutes, the hang's three of them.
func TestRealSandboxCarriesEachOutcomeOut(t *testing.T) {
	if os.Getenv("BILLET_TEST_SANDBOX_DRIVE") != "1" {
		t.Skip("set BILLET_TEST_SANDBOX_DRIVE=1, as root, to drive a sandbox through each outcome")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	const test = "TestRealSandboxCarriesItsOutcome"

	named := regexp.MustCompile(`running ` + test + ` inside (billet-selftest-[0-9a-f]{6})`)

	for _, tc := range []struct {
		what, run, skip, timeout string
		clean                    bool
		want, refuse             []string
	}{
		{"pass", "^" + test + "$", "", "10m", true,
			[]string{`(?m)^--- PASS: ` + test + ` `, "entered the body", "passing inside"}, nil},
		{"fail", "^" + test + "$", "", "10m", false, []string{`(?m)^--- FAIL: ` + test + ` `, "failing inside"}, nil},
		{"skip", "^" + test + "$", "", "10m", true, []string{`(?m)^--- SKIP: ` + test + ` `, "skipping inside"},
			[]string{`(?m)^--- PASS: ` + test + ` `}},
		{"subtests", test + "/b", "", "10m", true, []string{`(?m)^--- PASS: ` + test + ` `, "subtest b ran inside"},
			[]string{"subtest a ran inside"}},
		// WHAT THE OUTER RUN SKIPS BY FLAG, THE INNER RUN SKIPS.
		{"subtests", "^" + test + "$", test + "/a", "10m", true,
			[]string{`(?m)^--- PASS: ` + test + ` `, "subtest b ran inside"}, []string{"subtest a ran inside"}},
		{"norecord", "^" + test + "$", "", "10m", false, []string{`(?m)^--- FAIL: ` + test + ` `, "recorded no outcome"}, nil},
		// THE HANG REACHED, AND ENDED BY THE INNER RUN'S OWN TIMEOUT, not a start that failed.
		{"hang", "^" + test + "$", "", "6m", false,
			[]string{`(?m)^--- FAIL: ` + test + ` `, "named rs-hang-", "hanging inside", "acknowledged inside",
				"panic: test timed out"}, nil},
	} {
		args := []string{"-test.run", tc.run, "-test.v", "-test.timeout", tc.timeout}
		if tc.skip != "" {
			args = append(args, "-test.skip", tc.skip)
		}

		ack := filepath.Join(t.TempDir(), "looked")

		cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
		cmd.Env = append(os.Environ(), matrixEnv+"="+tc.what, "BILLET_TEST_SANDBOX_DRIVE=", ackEnv+"="+ack)

		out, looked, seenOnHost, err := runWatchingForNames(cmd, ack)
		if len(seenOnHost) > 0 {
			t.Errorf("%s: a namespace its run named inside was on the host's %s while it ran: %v", tc.what, netnsRun,
				seenOnHost)
		}

		// THE HANG LOOKED AT WHILE IT HELD WHAT IT NAMED, not only after.
		if tc.what == "hang" && looked == 0 {
			t.Errorf("%s: the driver never saw the hang name its namespace, so never looked while it was held", tc.what)
		}

		if (err == nil) != tc.clean {
			t.Errorf("%s: the outer run ended %v, want a clean exit %v:\n%s", tc.what, err, tc.clean, out)
		}

		for _, want := range tc.want {
			if !regexp.MustCompile(want).Match(out) {
				t.Errorf("%s: the outer run's output has no %q:\n%s", tc.what, want, out)
			}
		}

		for _, refuse := range tc.refuse {
			if regexp.MustCompile(refuse).Match(out) {
				t.Errorf("%s: the outer run's output has %q:\n%s", tc.what, refuse, out)
			}
		}

		match := named.FindSubmatch(out)
		if match == nil {
			t.Errorf("%s: the outer run named no sandbox it ran in:\n%s", tc.what, out)

			continue
		}

		// EACH PIECE GONE, by its own name: the namespace's pin, its /etc/netns, its chroot base,
		// its staging directory, its leases, its host table and its uplink, named for its /30 from
		// the tag's bytes and seen in what the outer run said it built, and what its run named
		// inside never on the host's /run/netns.
		name := string(match[1])
		tag := strings.TrimPrefix(name, "billet-selftest-")

		raw, err := hex.DecodeString(tag)
		if err != nil || len(raw) != 3 {
			t.Fatalf("%s: the sandbox %s has no tag of three bytes", tc.what, name)
		}

		uplink := fmt.Sprintf("bsu%02x%02x", raw[0], raw[1]&0xfc)

		built := regexp.MustCompile(`building ` + name + `, its uplink ` + uplink + ` \(index (\d+)\) and its host ` +
			`table billet_selftest_` + tag).FindSubmatch(out)
		if built == nil {
			t.Errorf("%s: the outer run did not say it built %s with the uplink %s:\n%s", tc.what, name, uplink, out)

			continue
		}

		for _, path := range []string{filepath.Join(netnsRun, name), filepath.Join(netnsEtc, name), chrootBase(tag),
			stagePrefix + name, filepath.Join(config.DHCPLeaseDir, "bst"+tag), filepath.Join(netnsRun, "rs-hang-"+tag)} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %s is still there after its run, or that could not be told: %v", tc.what, path, err)
			}
		}

		// THAT UPLINK, by its index: a later sandbox of the range may have one of its name.
		links, err := exec.CommandContext(t.Context(), "ip", "-o", "link", "show").Output()
		if err != nil || uplinkListed(string(links), uplink, string(built[1])) {
			t.Errorf("%s: the uplink %s (index %s) is still there after its run, or that could not be told: %v", tc.what,
				uplink, built[1], err)
		}

		tables, err := exec.CommandContext(t.Context(), "nft", "list", "tables").Output()
		if err != nil || strings.Contains(string(tables), "billet_selftest_"+tag) {
			t.Errorf("%s: the table billet_selftest_%s is still there after its run, or that could not be told: %v",
				tc.what, tag, err)
		}
	}
}

// AN UPLINK IS WAITED OUT BY ITS OWN INDEX: a later sandbox of the same range may make a link of
// its name as soon as this one is gone, and that one is not this one still there.
func TestAnUplinkIsWaitedOutByItsOwnIndex(t *testing.T) {
	t.Parallel()

	listing := "1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536\n" +
		"412: bsu1200@if3: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500\n"

	for _, tc := range []struct {
		index string
		want  bool
	}{{"412", true}, {"398", false}, {"", true}} {
		if got := uplinkListed(listing, "bsu1200", tc.index); got != tc.want {
			t.Errorf("uplinkListed with index %q = %v, want %v", tc.index, got, tc.want)
		}
	}

	if uplinkListed("413: bsu12000@if3: <UP>\n", "bsu1200", "") {
		t.Error("a link whose name only begins with the uplink's was taken for it")
	}

	// RENAMED, it is still that link.
	if !uplinkListed("412: renamed@if3: <UP>\n", "bsu1200", "412") {
		t.Error("the uplink renamed was taken for gone")
	}
}

// runWatchingForNames runs cmd to its end, its output and standard error as one, read to their
// end whatever a line's length, and answers that output; how many "named <ns>," lines it looked
// at while the run held what it named, making ack after each look so the run goes on; each such
// namespace that was on the host's /run/netns as it looked; and how the run ended.
func runWatchingForNames(cmd *exec.Cmd, ack string) ([]byte, int, []string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, nil, err
	}

	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return nil, 0, nil, err
	}

	var (
		out    bytes.Buffer
		seen   []string
		looked int
	)

	named := regexp.MustCompile(`named (rs-hang-[0-9a-f]{6}),`)
	reader := bufio.NewReader(stdout)

	for {
		line, readErr := reader.ReadString('\n')
		out.WriteString(line)

		if m := named.FindStringSubmatch(line); m != nil {
			looked++

			if _, err := os.Lstat(filepath.Join(netnsRun, m[1])); !errors.Is(err, os.ErrNotExist) {
				seen = append(seen, m[1])
			}

			if err := os.WriteFile(ack, nil, 0o600); err != nil {
				seen = append(seen, "(the acknowledgement could not be made: "+err.Error()+")")
			}
		}

		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				out.WriteString("\n(reading the run's output: " + readErr.Error() + ")\n")
			}

			break
		}
	}

	return out.Bytes(), looked, seen, cmd.Wait()
}

// A RUN THAT DID NOT START THROUGH THE SANDBOX'S SETUP IS REFUSED before its test's body: in a
// sandbox built here, with the right namespace, pin, environment and outcome file, but started
// with `ip netns exec` alone, its /run/netns is the host's, and verified says so. Opt-in, as
// root, with the driver: BILLET_TEST_SANDBOX_DRIVE=1.
func TestRealSandboxRefusesARunWithoutItsSetup(t *testing.T) {
	if os.Getenv("BILLET_TEST_SANDBOX_DRIVE") != "1" {
		t.Skip("set BILLET_TEST_SANDBOX_DRIVE=1, as root, to see a run without the sandbox's setup refused")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	s := Build(t)

	cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", s.Name, os.Args[0], "-test.run",
		"^TestRealSandboxCarriesItsOutcome$", "-test.v", "-test.count", "1")
	// EVERYTHING BUT THE SETUP AS ENTER'S OUTER RUN GIVES IT, its outcome's directory root's alone.
	dir, err := os.MkdirTemp(t.TempDir(), "outcome-") //nolint:usetesting // a directory of 0700, which t.TempDir's own is not
	if err != nil {
		t.Fatal(err)
	}

	cmd.Env = append(os.Environ(), matrixEnv+"=pass", "BILLET_TEST_SANDBOX_DRIVE=", EnvName+"="+s.Name,
		EnvBridge+"="+s.Bridge, EnvRBD+"="+s.RBD, EnvChrootBase+"="+s.ChrootBase,
		fmt.Sprintf("%s=%d", EnvJailUIDMin, s.JailUIDMin), EnvResult+"="+filepath.Join(dir, "outcome"))

	// REFUSED BY ENTER ITSELF, before its caller's body: nothing logged after the entry.
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "is not "+s.Name+"'s own staging mount") ||
		strings.Contains(string(out), "entered the body") || strings.Contains(string(out), "passing inside") {
		t.Fatalf("a run without the sandbox's setup ended %v, want it refused before its body:\n%s", err, out)
	}
}
