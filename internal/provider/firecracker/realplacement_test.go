package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/usage"
)

// THE PLACEMENT EXPERIMENT: a set of real microVMs, each running a workload
// that needs no network, launched together under one cpu placement, measured
// by the node's own sampler from launch to the moment the guest powers itself
// off. One run writes one JSON line per guest to the results file; a series of
// runs, interleaved across placements and loads with the wall meter logging
// beside them, is the comparison docs/reference/records/cpu-placement.md
// records.
//
// It skips unless BILLET_PLACEMENT_EXPERIMENT_OUT names a results file, on top
// of everything requireRealHost needs, and it is meant for a drained node: its
// guests are this test's own deployment's, which the node's sweeps leave alone,
// but the host's cpus are shared with whatever else runs.
//
// Settings, all from the environment:
//   - BILLET_PLACEMENT_EXPERIMENT_PLACEMENT: none, compact, spread or packed.
//   - BILLET_PLACEMENT_EXPERIMENT_VMS and _VCPU: how many guests, of how many vCPUs.
//   - BILLET_PLACEMENT_EXPERIMENT_WORKLOAD: gostd (`go build -a std`, a parallel
//     compile), memory (every vCPU copying a buffer far larger than an L3) or noop
//     (nothing but the boot and the clean exit, for a probe of the harness).
//   - BILLET_PLACEMENT_EXPERIMENT_RUN: a label written on every line.
//   - BILLET_PLACEMENT_EXPERIMENT_IDLE_WATTS: the package's idle power, so each
//     guest's share of the energy above it is what the node would attribute.
func TestRealPlacementExperiment(t *testing.T) {
	out := os.Getenv("BILLET_PLACEMENT_EXPERIMENT_OUT")
	if out == "" {
		t.Skip("set BILLET_PLACEMENT_EXPERIMENT_OUT to a results file to run the placement experiment")
	}
	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	placement := os.Getenv("BILLET_PLACEMENT_EXPERIMENT_PLACEMENT")
	if placement == "none" {
		placement = ""
	}
	vms := experimentInt(t, "BILLET_PLACEMENT_EXPERIMENT_VMS", 4)
	vcpu := experimentInt(t, "BILLET_PLACEMENT_EXPERIMENT_VCPU", 8)
	workload := os.Getenv("BILLET_PLACEMENT_EXPERIMENT_WORKLOAD")
	command, ok := experimentWorkloads[workload]
	if !ok {
		t.Fatalf("BILLET_PLACEMENT_EXPERIMENT_WORKLOAD is %q; expected gostd, memory or noop", workload)
	}
	idle, err := strconv.ParseFloat(os.Getenv("BILLET_PLACEMENT_EXPERIMENT_IDLE_WATTS"), 64)
	if err != nil {
		t.Fatalf("BILLET_PLACEMENT_EXPERIMENT_IDLE_WATTS: %v", err)
	}

	cfg := env.cfg
	cfg.CPUPlacement = placement
	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(60*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// WHAT AN EARLIER RUN LEFT is this test's own deployment's, and goes first, so
	// its claims hold no cpu this run's placement needs.
	left, err := p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, inst := range left {
		if _, err := p.Destroy(t.Context(), inst.ID); err != nil {
			t.Fatalf("destroy %s, left by an earlier run: %v", inst.ID, err)
		}
		t.Logf("destroyed %s, left by an earlier run", inst.ID)
	}
	counters, err := usage.HardwareCounters()
	if err == nil {
		err = usage.ProveCounting(counters)
	}
	if err != nil {
		counters = nil
		t.Logf("counting no hardware events on this host: %v", err)
	}
	monitor := usage.NewMonitor("/", usage.Options{Interval: time.Second, RAPL: true, IdleWatts: idle,
		Counters: counters})
	// THE SAMPLER STOPS WITH THE TEST'S CONTEXT, which ends before the cleanups
	// run, so the wait below joins it.
	done := make(chan struct{})
	ctx := t.Context()
	go func() {
		defer close(done)
		monitor.Run(ctx)
	}()
	t.Cleanup(func() { <-done })

	type guest struct {
		name       string
		launchedAt time.Time
		launched   time.Time
		exited     time.Time
		cpus       string
		summary    usage.Summary
		// final says the sampler answered for the guest's last point.
		final bool
		err   error
	}
	guests := make([]*guest, vms)
	disk := env.disk.growthCapacity(t, env.image)
	hostBusyBefore := hostBusyJiffies(t)
	started := time.Now()
	// THE WAIT ENDS WELL BEFORE THE TEST DOES, so the cleanups that destroy the
	// guests run before the test binary's own timeout kills it and leaves them.
	// The launches are held to it too, so a launch stuck in its disk clone cannot
	// keep the test running past it.
	waitUntil := started.Add(30 * time.Minute)
	if deadline, ok := t.Deadline(); ok && deadline.Add(-5*time.Minute).Before(waitUntil) {
		waitUntil = deadline.Add(-5 * time.Minute)
	}
	runCtx, cancelRun := context.WithDeadline(ctx, waitUntil)
	defer cancelRun()

	// EVERY GUEST IS DESTROYED AT ONCE, each within its own bound, so one slow
	// disk teardown cannot leave another guest's VMM running.
	t.Cleanup(func() {
		var teardown sync.WaitGroup
		for _, g := range guests {
			if g == nil {
				continue
			}
			teardown.Add(1)
			go func() {
				defer teardown.Done()
				destroyCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
				defer cancel()
				if _, err := p.Destroy(destroyCtx, g.name); err != nil {
					t.Errorf("destroy %s: %v", g.name, err)
				}
			}()
		}
		teardown.Wait()
	})

	// EVERY NAME FIRST, since minting one can skip the test, and a skip after
	// the first worker started would leave it running.
	for i := range vms {
		guests[i] = &guest{name: provider.InstanceName(freshLease(t))}
	}

	var wg sync.WaitGroup
	for _, g := range guests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.launchedAt = time.Now()
			inst, err := p.Launch(runCtx, provider.Spec{
				Name: g.name, Image: env.image, VCPU: vcpu, Memory: config.ByteSize(vcpu) * config.GiB,
				Disk: disk, Command: command, Trust: provider.TrustTrusted,
				JITConfig: "not-a-real-registration",
			})
			if err != nil {
				g.err = fmt.Errorf("launch: %w", err)

				return
			}
			g.launched = time.Now()
			target, err := p.UsageTarget(runCtx, inst.ID)
			if err != nil {
				g.err = fmt.Errorf("usage target: %w", err)

				return
			}
			monitor.Start(g.name, usage.Target{CgroupDir: target.CgroupDir, PID: target.PID,
				PIDStart: target.PIDStart, VCPUThreadPrefix: target.VCPUThreadPrefix,
				NetDevice: target.NetDevice, NetHostView: target.NetHostView}, vcpu)
			if res, err := resourcesOf(p.jailFor(g.name)); err == nil {
				g.cpus = res.CPUs
			}

			if placement != "" && g.cpus == "" {
				g.err = fmt.Errorf("the guest was placed on no cpus under %s", placement)

				return
			}
			// THE KERNEL'S PLACEMENT, NOT ONLY BILLET'S RECORD of it: what the
			// guest's cgroup actually confines it to, so a claim that never reached
			// the jailer is not measured as the placement it names.
			if placement != "" {
				cgroupRoot, err := cgroup2Mount(defaultProcMountsPath)
				if err == nil {
					err = cgroupConfines("/proc", cgroupRoot, target.PID, target.CgroupDir, g.cpus)
				}
				if err != nil {
					g.err = err

					return
				}
			}

			// THE GUEST REBOOTS ONLY WHEN ITS WORKLOAD SUCCEEDED, and the VMM exits
			// with it: that moment is the run's end. A workload that failed halts the
			// guest instead, which leaves the VMM running, so it is never read as a
			// finished run.
			for {
				pid, err := p.vmmPID(p.jailFor(g.name))
				if err == nil && pid == 0 {
					g.exited = time.Now()
					g.summary, g.final = monitor.Final(g.name)
					// A VMM THAT WAS KILLED OR CRASHED ALSO EXITS: only its own log
					// says it ended because the guest rebooted.
					if err := cleanExit(p.jailFor(g.name)); err != nil {
						g.err = err
					}

					return
				}
				select {
				case <-runCtx.Done():
					g.err = fmt.Errorf("the guest did not power off by %s: its workload failed or "+
						"never finished", waitUntil.Format(time.TimeOnly))

					return
				case <-time.After(250 * time.Millisecond):
				}
			}
		}()
	}
	wg.Wait()
	finished := time.Now()
	// NO CPU IS HELD BY TWO GUESTS AT ONCE, which is what a placement promises;
	// a run that broke it is written as failed on every guest, since its energy
	// is the whole host's and its load is every guest's.
	if placement != "" {
		cpus := make([]string, len(guests))
		errs := make([]error, len(guests))
		for i, g := range guests {
			cpus[i], errs[i] = g.cpus, g.err
		}
		for i, err := range failRunOnSharedCPUs(cpus, errs) {
			guests[i].err = err
		}
	}
	// THE WHOLE HOST'S BUSY CPU OVER THE RUN, so what no guest's cgroup was
	// charged with is a number beside the energy no guest was charged with.
	hostBusySeconds := float64(hostBusyJiffies(t)-hostBusyBefore) / userHZ

	file, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open the results file: %v", err)
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	for i, g := range guests {
		line := map[string]any{
			"run": os.Getenv("BILLET_PLACEMENT_EXPERIMENT_RUN"), "placement": placementName(placement),
			"workload": workload, "vms": vms, "vcpu": vcpu, "guest": i, "cpus": g.cpus,
			"run_started_epoch": started.Unix(), "run_finished_epoch": finished.Unix(),
			"host_busy_cpu_seconds": hostBusySeconds,
		}
		if g.err != nil {
			line["error"] = g.err.Error()
		} else {
			s := g.summary
			line["launch_seconds"] = g.launched.Sub(g.launchedAt).Seconds()
			line["launched_epoch_ms"] = g.launched.UnixMilli()
			line["exited_epoch_ms"] = g.exited.UnixMilli()
			line["run_seconds"] = g.exited.Sub(g.launched).Seconds()
			// WHAT WAS NOT MEASURED IS LEFT OUT, never written as zero: a reading
			// the sampler could not take would otherwise compare as a fast, cheap
			// run.
			// SAMPLER_KNOWN IS WHETHER THE MONITOR KNEW THE GUEST AT ALL; how its
			// last interval was seen, a stuck final read included, is in gaps.
			line["sampler_known"] = g.final
			gaps := map[string]bool{}
			for _, point := range s.Points {
				if point.Gap != usage.GapNone {
					gaps[point.Gap.String()] = true
				}
			}
			line["gaps"] = slices.Sorted(maps.Keys(gaps))
			if s.Measured.Threads {
				line["guest_cpu_seconds"] = float64(s.Latest.GuestCPU) / 1e6
				line["vmm_cpu_seconds"] = float64(s.Latest.VMMCPU) / 1e6
			}
			if s.Measured.CPU {
				line["cgroup_cpu_seconds"] = float64(s.Latest.CPUUsage) / 1e6
			}
			if s.Measured.Memory {
				line["memory_peak_bytes"] = s.MemoryPeak
			}
			if s.Measured.Energy {
				line["energy_active_joules"] = float64(s.EnergyActive) / 1e6
				line["energy_idle_joules"] = float64(s.EnergyIdle) / 1e6
			}
			if c := s.Counters; c != nil {
				for name, event := range map[string]usage.Event{
					"cycles": usage.Cycles, "instructions": usage.Instructions,
					"cache_references": usage.CacheReferences, "cache_misses": usage.CacheMisses,
					"frontend_stalls": usage.FrontendStalls,
				} {
					if c.Measured[event] {
						line[name] = c.Values[event]
					}
				}
			}
		}
		if err := encoder.Encode(line); err != nil {
			t.Fatalf("write the results: %v", err)
		}
		if g.err != nil {
			t.Errorf("guest %d: %v", i, g.err)
		}
	}
	t.Logf("%d guests under %s ran %s in all; results in %s", vms, placementName(placement),
		finished.Sub(started).Round(time.Second), filepath.Clean(out))
}

// experimentBodies are the workloads themselves, which the runner image can run
// with no network: the same bytes run in a microVM, in a container and as a
// plain process (TestRealVirtualizationCost), so the three are compared on one
// workload.
//
// EVERY FALLIBLE STEP IS ITS OWN ASSIGNMENT, under pipefail: `export X=$(...)`
// answers with export's status and hides the substitution's, which set -e would
// then never see.
//
// THE CPUS ARE THE ONES THE WORKLOAD MAY RUN ON (nproc, sched_getaffinity), never
// the machine's: in a guest they are its vCPUs, and on the host the cpus its
// cgroup confines it to, where the machine has 128.
var experimentBodies = map[string]string{
	"gostd": `set -eo pipefail
gobin=$(ls -d /opt/hostedtoolcache/go/1.26*/x64/bin | tail -1)
test -x "$gobin/go"
procs=$(nproc)
export HOME=/tmp GOTOOLCHAIN=local GOFLAGS=-p=$procs PATH=$gobin:$PATH
for build in 1 2; do
	cache=$(mktemp -d)
	GOCACHE=$cache "$gobin/go" build -a std
done`,
	"noop": `true`,
	"memory": `set -eo pipefail
python3 -c '
import multiprocessing as m, os
def copy(_):
    a = bytearray(256 << 20)
    b = bytearray(256 << 20)
    for _ in range(600):
        b[:] = a
n = len(os.sched_getaffinity(0))
m.Pool(n).map(copy, range(n))
'`,
}

// workloadEnd is how a guest's workload ends its VMM: it reboots the guest when
// the workload succeeds, which is what ends a Firecracker VMM, and halts it when
// it fails, which leaves the VMM running for the host to time out.
//
// NEVER ON THE HOST: in a container or a chroot this would reboot the machine.
const workloadEnd = `trap 'if [ $? -eq 0 ]; then sudo -n reboot -f; else sudo -n halt -f; fi' EXIT
`

// experimentWorkloads are experimentBodies as a guest runs them, each ended by
// workloadEnd.
var experimentWorkloads = func() map[string][]string {
	out := make(map[string][]string, len(experimentBodies))
	for name, body := range experimentBodies {
		out[name] = []string{"/bin/bash", "-c", workloadEnd + body}
	}

	return out
}()

// cgroupConfines refuses a guest whose VMM, and every thread of it, is not in
// cgroupDir, or whose cgroupDir does not confine it to exactly the cpus its
// placement claimed. procRoot is /proc and cgroupRoot the cgroup2 mount on a
// host.
//
// MEMBERSHIP FIRST: a cpuset proves nothing about a VMM that runs outside the
// cgroup it names.
func cgroupConfines(procRoot, cgroupRoot string, pid int, cgroupDir, claimed string) error {
	tasks, err := os.ReadDir(filepath.Join(procRoot, strconv.Itoa(pid), "task"))
	if err != nil {
		return fmt.Errorf("list the VMM's threads: %w", err)
	}
	for _, task := range tasks {
		path := filepath.Join(procRoot, strconv.Itoa(pid), "task", task.Name(), "cgroup")
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		member := ""
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if rel, ok := strings.CutPrefix(line, "0::"); ok {
				member = rel
			}
		}
		if member == "" || filepath.Join(cgroupRoot, member) != filepath.Clean(cgroupDir) {
			return fmt.Errorf("the VMM's thread %s is in cgroup %q, not %s", task.Name(), member, cgroupDir)
		}
	}

	raw, err := os.ReadFile(filepath.Join(cgroupDir, "cpuset.cpus.effective"))
	if err != nil {
		return fmt.Errorf("read the guest's cpuset: %w", err)
	}
	effective, err := parseCPUList(strings.TrimSpace(string(raw)))
	if err != nil {
		return fmt.Errorf("the guest's cpuset reads %q: %w", raw, err)
	}
	want, err := parseCPUList(claimed)
	if err != nil {
		return fmt.Errorf("the guest's claim %q: %w", claimed, err)
	}
	if formatCPUList(effective) != formatCPUList(want) {
		return fmt.Errorf("the guest's cgroup confines it to %s, not the %s it claimed", formatCPUList(effective),
			formatCPUList(want))
	}

	return nil
}

// sharedCPUs refuses a run in which a cpu is placed under two guests, or a
// guest's cpu list cannot be read.
func sharedCPUs(byGuest []string) error {
	owner := map[int]int{}
	var errs []error
	for i, list := range byGuest {
		cpus, err := parseCPUList(list)
		if err != nil {
			errs = append(errs, fmt.Errorf("guest %d's cpus %q: %w", i, list, err))

			continue
		}
		for _, cpu := range cpus {
			if j, held := owner[cpu]; held {
				errs = append(errs, fmt.Errorf("cpu %d is placed under guest %d and guest %d", cpu, j, i))
			}
			owner[cpu] = i
		}
	}

	return errors.Join(errs...)
}

// failRunOnSharedCPUs answers each guest's error with sharedCPUs' refusal
// joined into every one when any cpu is shared, and the errors unchanged
// otherwise.
func failRunOnSharedCPUs(byGuest []string, errs []error) []error {
	out := append([]error(nil), errs...)
	if err := sharedCPUs(byGuest); err != nil {
		for i := range out {
			out[i] = errors.Join(out[i], err)
		}
	}

	return out
}

// vmmCleanExit is the line a Firecracker VMM logs when it exits because its
// guest rebooted (measured on the reference host, Firecracker v1.16.1,
// 2026-10-23, with the noop workload); a VMM that is killed logs nothing more.
const vmmCleanExit = "Firecracker exiting successfully"

// cleanExit refuses a VMM that exited without logging a clean exit: one that
// was killed or crashed ends with no such line.
func cleanExit(j jail) error {
	raw, err := os.ReadFile(filepath.Join(j.root(), vmmLog))
	if err != nil {
		return fmt.Errorf("read the VMM's log to tell how it exited: %w", err)
	}
	if !strings.Contains(string(raw), vmmCleanExit) {
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")

		return fmt.Errorf("the VMM exited without logging %q; its log ends %q", vmmCleanExit,
			lines[max(0, len(lines)-3):])
	}

	return nil
}

func placementName(placement string) string {
	if placement == "" {
		return "none"
	}

	return placement
}

func experimentInt(t *testing.T, name string, fallback int) int {
	t.Helper()

	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("%s is %q; expected a positive number", name, raw)
	}

	return n
}

// userHZ is the kernel's clock tick for /proc/stat, 100 on every Linux billet
// runs on.
const userHZ = 100

// hostBusyJiffies is /proc/stat's cpu line less idle and iowait: everything
// the whole host's cpus did.
func hostBusyJiffies(t *testing.T) int64 {
	t.Helper()

	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		t.Fatalf("read /proc/stat: %v", err)
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	fields := strings.Fields(line)
	if len(fields) < 8 || fields[0] != "cpu" {
		t.Fatalf("/proc/stat begins %q", line)
	}
	var busy int64
	for i, field := range fields[1:] {
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			t.Fatalf("/proc/stat cpu field %d is %q", i, field)
		}
		// idle and iowait are the fourth and fifth; guest time is already in user.
		if i == 3 || i == 4 || i >= 8 {
			continue
		}
		busy += n
	}

	return busy
}
