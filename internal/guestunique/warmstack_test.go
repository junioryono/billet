package guestunique

import (
	"context"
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

	"github.com/junioryono/billet/internal/guesthold"
)

const (
	dbID    = "1111111111111111111111111111111111111111111111111111111111111111"
	cacheID = "2222222222222222222222222222222222222222222222222222222222222222"
	stackAt = "/var/lib/billet/golden-stack.json"
)

// warmContainerAt is a container a fake dockerd holds: its labels, whether it runs, its
// init's pid and its health.
type warmContainerAt struct {
	project, service string
	running          bool
	pid              int
	health           string
	// paused is a container dockerd paused, which it reports Running.
	paused bool
}

// aWarmGuest is aGuest running an application's warm stack: dockerd and containerd, a db
// container whose process is restarted at a fork and a cache whose process is kept, and a
// fake dockerd that restarts a container as the real one was measured to, with a new
// init and a new shim.
type aWarmGuest struct {
	*aGuest

	wmu        sync.Mutex
	containers map[string]*warmContainerAt
	nextPid    int
	restarts   []string
	// healthAfter is what a restarted container's health reads; golden leaves a process
	// of the golden's in a restarted container's scope.
	healthAfter string
	golden      bool
	// keepShim restarts a container under the shim it had, as an engine that did not
	// replace it would.
	keepShim bool
	events   []string
	// mainPid is containerd's main process.
	mainPid int
	// tcpDown fails the cache's declared tcp check from the probe numbered tcpDownFrom on,
	// counted from one, and probes is every check the barrier asked.
	tcpDown     bool
	tcpDownFrom int
	probes      []Probe
	// replaceKept has dockerd start the kept cache's container again in a new init as its
	// engine restarts, as a restart policy would after its process ended: the same id, the
	// same check passing, none of what its process held.
	replaceKept bool
	// reusePid gives the replacing init the pid the kept one had, started since.
	reusePid bool
	// uncaptured is a golden whose claim never recorded what it keeps (KeepWarm), and
	// replaceRestored replaces the kept init between the capture and the fork's first look.
	uncaptured, replaceRestored bool
}

// prove captures the golden as its claim does, then proves its fork.
func (g *aWarmGuest) prove(t *testing.T) string {
	t.Helper()

	if !g.uncaptured {
		if err := g.b.KeepWarm(t.Context()); err != nil {
			t.Logf("KeepWarm: %v", err)
		}
	}

	if g.replaceRestored {
		g.replace(t)
	}

	return g.aGuest.prove(t)
}

// replace starts the kept cache's container again under a new init, its id and its shim
// the same.
func (g *aWarmGuest) replace(t *testing.T) {
	t.Helper()

	g.wmu.Lock()
	defer g.wmu.Unlock()

	c := g.containers[cacheID]

	old, _, err := g.b.statOf(c.pid)
	if err != nil {
		t.Error(err)

		return
	}

	if !g.reusePid {
		c.pid = g.nextPid
		g.nextPid++
	}

	g.put(t, scopeOf(cacheID), c.pid, old.ppid, g.now(t)+1, true)
}

// probe is the guest's loopback as the barrier asks a declared check of it.
func (g *aWarmGuest) probe(_ context.Context, p Probe) bool {
	g.wmu.Lock()
	defer g.wmu.Unlock()

	g.probes = append(g.probes, p)

	return p == (Probe{Kind: "tcp", Port: 6379}) && (!g.tcpDown || len(g.probes) < g.tcpDownFrom)
}

// procWith is a process's /proc stat with its parent and its start.
func procWith(pid, ppid int, start uint64) string {
	fields := strings.Fields(stat(pid, start))
	// THE PID, THE NAME'S THREE WORDS ("(a) (b c)"), THE STATE, THEN THE PARENT.
	fields[5] = strconv.Itoa(ppid)

	return strings.Join(fields, " ") + "\n"
}

// put places a process with a parent in a cgroup, replacing what the cgroup held when
// replace says so.
func (g *aWarmGuest) put(t *testing.T, group string, pid, ppid int, start uint64, replace bool) {
	t.Helper()

	dir := g.b.path(cgroupRoot + "/" + group)
	g.cgroup(t, group)

	procs := []byte(nil)

	if !replace {
		var err error

		procs, err = os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := errors.Join(
		os.WriteFile(filepath.Join(dir, "cgroup.procs"), append(procs, []byte(strconv.Itoa(pid)+"\n")...), 0o644),
		os.MkdirAll(g.b.path("/proc/"+strconv.Itoa(pid)), 0o755),
		os.WriteFile(g.b.path("/proc/"+strconv.Itoa(pid)+"/stat"), []byte(procWith(pid, ppid, start)), 0o644),
	); err != nil {
		t.Fatal(err)
	}
}

// drop removes a process from containerd's cgroup.
func (g *aWarmGuest) drop(t *testing.T, pid int) {
	t.Helper()

	path := g.b.path(cgroupRoot + "/" + containerdService + "/cgroup.procs")

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := slices.DeleteFunc(strings.Fields(string(raw)), func(l string) bool { return l == strconv.Itoa(pid) })

	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (g *aWarmGuest) now(t *testing.T) uint64 {
	t.Helper()

	ticks, err := g.b.uptimeTicks()
	if err != nil {
		t.Fatal(err)
	}

	return ticks
}

func newWarmGuest(t *testing.T) *aWarmGuest {
	t.Helper()

	g := &aWarmGuest{aGuest: newGuest(t), nextPid: 600, healthAfter: "healthy"}

	// THE GOLDEN'S: containerd's two shims, one a container each, and each container's init
	// in its scope, all started long before any mark.
	g.cgroup(t, dockerService)
	g.put(t, containerdService, 500, 1, 50, true)
	g.mainPid = 500
	g.put(t, containerdService, 510, 1, 60, false)
	g.put(t, containerdService, 511, 1, 60, false)
	g.put(t, scopeOf(dbID), 520, 510, 70, true)
	g.put(t, scopeOf(cacheID), 521, 511, 70, true)

	g.containers = map[string]*warmContainerAt{
		dbID:    {project: "app", service: "db", running: true, pid: 520, health: "healthy"},
		cacheID: {project: "app", service: "cache", running: true, pid: 521, health: "none"},
	}

	record := `{"project":"app","services":{"db":{"containers":["` + dbID + `"],"health":{"kind":"compose"}},` +
		`"cache":{"containers":["` + cacheID + `"],"health":{"kind":"tcp","port":6379},"keep_process":true}}}`
	if err := errors.Join(os.MkdirAll(filepath.Dir(g.b.path(stackAt)), 0o700),
		os.WriteFile(g.b.path(stackAt), []byte(record), 0o600)); err != nil {
		t.Fatal(err)
	}

	running := g.b.running
	g.b.running = func(ctx context.Context) ([]string, error) {
		names, err := running(ctx)

		return append(names, dockerService, containerdService, scopeOf(dbID), scopeOf(cacheID)), err
	}

	output := g.b.output
	g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		line := strings.Join(append([]string{name}, args...), " ")

		switch {
		case name == "docker" && args[0] == "inspect":
			return g.inspect(args[3:]), nil
		case line == "systemctl show --property=MainPID --value containerd.service":
			g.wmu.Lock()
			defer g.wmu.Unlock()

			return strconv.Itoa(g.mainPid) + "\n", nil
		case name == "docker" && args[0] == "restart":
			g.restart(t, args[3:])

			return "", nil
		case line == "systemctl restart containerd.service":
			g.wmu.Lock()
			g.events = append(g.events, "restart containerd")
			now := g.now(t) + 1
			old := g.mainPid
			g.mainPid = g.nextPid
			g.nextPid++
			g.wmu.Unlock()

			// ITS MAIN PROCESS ALONE, as KillMode=process restarts it: its shims stay.
			g.drop(t, old)
			g.put(t, containerdService, g.mainPid, 1, now, false)

			return "", nil
		case line == "systemctl restart docker.service":
			g.wmu.Lock()
			g.events = append(g.events, "restart docker")
			replace := g.replaceKept
			g.wmu.Unlock()

			if replace {
				g.replace(t)
			}
		}

		return output(ctx, bound, name, args...)
	}

	return g
}

// inspect is dockerd's JSON for each container, as the real one writes it: no Health in
// the state of a container with no check of its own.
func (g *aWarmGuest) inspect(ids []string) string {
	g.wmu.Lock()
	defer g.wmu.Unlock()

	var objects []string

	for _, id := range ids {
		c := g.containers[id]

		health := ""
		if c.health != "none" {
			health = fmt.Sprintf(`,"Health":{"Status":%q}`, c.health)
		}

		status := "exited"

		switch {
		case c.paused:
			status = "paused"
		case c.running:
			status = "running"
		}

		objects = append(objects, fmt.Sprintf(`{"Id":%q,"Config":{"Labels":{"com.docker.compose.project":%q,`+
			`"com.docker.compose.service":%q}},"State":{"Status":%q,"Running":%t,"Pid":%d%s}}`, id, c.project,
			c.service, status, c.running || c.paused, c.pid, health))
	}

	return "[" + strings.Join(objects, ",") + "]\n"
}

// restart is dockerd's: each container's init and shim replaced by new ones, started now.
func (g *aWarmGuest) restart(t *testing.T, ids []string) {
	t.Helper()

	g.wmu.Lock()
	defer g.wmu.Unlock()

	g.events = append(g.events, "docker restart "+strings.Join(ids, ","))
	g.restarts = append(g.restarts, ids...)
	now := g.now(t) + 1

	for _, id := range ids {
		c := g.containers[id]

		old, _, err := g.b.statOf(c.pid)
		if err != nil {
			t.Error(err)

			return
		}

		shim, init := g.nextPid, g.nextPid+1
		g.nextPid += 2

		if g.keepShim {
			shim = old.ppid
		} else {
			g.drop(t, old.ppid)
			g.put(t, containerdService, shim, 1, now, false)
		}

		g.put(t, scopeOf(id), init, shim, now, !g.golden)

		c.pid, c.health = init, g.healthAfter
	}
}

// A BARRIER NOT TOLD OF A WARM STACK REFUSES A GUEST RUNNING DOCKER, as every barrier before
// it did (ADR-017, nnjhfi-b0's ruling 2026-12-04): this is the gate that keeps an
// application's golden from being captured or released under an older barrier. A record
// on disk alone widens nothing; one naming other containers admits none of these.
func TestABarrierNotToldOfAStackRefusesDocker(t *testing.T) {
	t.Parallel()

	if known["docker.service"] || knownPath(dockerService) || knownPath(scopeOf(dbID)) {
		t.Fatal("the barrier's own table knows Docker's units, which only a stack it was told of may")
	}

	for name, setup := range map[string]func(*aWarmGuest){
		"never told, its record on disk": func(*aWarmGuest) {},
		"told of a record naming other containers": func(g *aWarmGuest) {
			g.b.CarryStack(stackAt, g.probe)

			record := `{"project":"app","services":{"db":{"containers":["` + strings.Repeat("3", 64) + `"],` +
				`"health":{"kind":"compose"}}}}`
			if err := os.WriteFile(g.b.path(stackAt), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"told of a record that cannot be read": func(g *aWarmGuest) {
			g.b.CarryStack(stackAt, g.probe)

			if err := os.WriteFile(g.b.path(stackAt), []byte(`{"project":"app"`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		g := newWarmGuest(t)
		setup(g)

		if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
			t.Errorf("%s: Unfit = %q, want refused for its services", name, why)
		}

		if why := g.prove(t); why != guesthold.RefusedServices {
			t.Errorf("%s: Prove = %q, want refused for its services", name, why)
		}

		g.assertUntouched(t, name)
	}
}

// A WARM STACK IS CARRIED ACROSS A FORK (#518): told of its build's record, the barrier
// restarts containerd by its main process (never its cgroup, which would end every shim),
// then dockerd, then the db's container through dockerd, whose process is the golden's to
// replace; it keeps the cache's, whose service keeps its process, and the sweep leaves
// that process and its shim; and the fork passes with every warm container running on it.
func TestAWarmStackIsCarriedAcrossAFork(t *testing.T) {
	t.Parallel()

	g := newWarmGuest(t)
	g.b.CarryStack(stackAt, g.probe)

	if why := g.b.Unfit(t.Context()); why != "" {
		t.Fatalf("Unfit = %q, want an application's golden fit", why)
	}

	if why := g.prove(t); why != "" {
		t.Fatalf("Prove = %q, want the fork passed", why)
	}

	if want := []string{"restart containerd", "restart docker", "docker restart " + dbID}; !slices.Equal(g.events, want) {
		t.Errorf("the engine came back as %q, want %q", g.events, want)
	}

	if kill, err := os.ReadFile(g.b.path(cgroupRoot + "/" + containerdService + "/cgroup.kill")); err != nil ||
		string(kill) == "1" {
		t.Errorf("containerd's cgroup was killed (%q, %v), which ends every container's shim", kill, err)
	}

	if kill, err := os.ReadFile(g.b.path(cgroupRoot + "/" + dockerService + "/cgroup.kill")); err != nil ||
		string(kill) != "1" {
		t.Errorf("dockerd's cgroup was not killed before its restart (%q, %v)", kill, err)
	}

	for _, pid := range []int{511, 521} {
		if slices.Contains(g.killed, pid) {
			t.Errorf("the sweep killed %d, the kept cache's process or its shim", pid)
		}
	}

	if !slices.Contains(g.restarts, dbID) || slices.Contains(g.restarts, cacheID) {
		t.Errorf("dockerd restarted %q, want the db's container alone", g.restarts)
	}
}

// A WARM SERVICE THAT DOES NOT COME BACK HOLDS THE RELEASE, NAMING ITSELF (nnjhfi-b0's
// ruling 2026-12-04): one whose own check never passes in the barrier's bound, and one
// whose scope still holds a process of the golden's, are named with their last state.
func TestAWarmServiceThatDoesNotComeBackIsNamed(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		mutate func(*aWarmGuest)
		says   string
	}{
		"never healthy":              {func(g *aWarmGuest) { g.healthAfter = "starting" }, "db (starting)"},
		"its golden process lives":   {func(g *aWarmGuest) { g.golden = true }, "db (a process of the golden's still runs in it)"},
		"its shim the golden's":      {func(g *aWarmGuest) { g.keepShim = true }, "db (its shim is the golden's)"},
		"its declared check failing": {func(g *aWarmGuest) { g.tcpDown = true }, "cache (its tcp check failing)"},
		"compose's with no check":    {func(g *aWarmGuest) { g.healthAfter = "none" }, "db (no check of its own)"},
	} {
		g := newWarmGuest(t)
		g.b.CarryStack(stackAt, g.probe)
		c.mutate(g)

		stack, err := g.b.readStack()
		if err != nil {
			t.Fatal(err)
		}

		if err := g.b.KeepWarm(t.Context()); err != nil {
			t.Fatal(err)
		}

		if err := g.b.stackLabels(t.Context(), stack); err != nil {
			t.Fatal(err)
		}

		// THE RESERVE THE WAIT LEAVES THE BARRIER, and 300 ms of its own.
		ctx, cancel := context.WithTimeout(t.Context(), warmReserve+300*time.Millisecond)

		_, err = g.b.warmUp(ctx, stack, g.now(t))
		cancel()

		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: warmUp = %v, want it naming %q", name, err, c.says)
		}
	}
}

// A WARM STACK THAT IS NOT THE ONE RECORDED IS REFUSED before anything of the fork's is
// made: a container dockerd labels another project's or another service's, or one not
// running.
func TestAWarmStackNotTheOneRecordedIsRefused(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*warmContainerAt){
		"another project's": func(c *warmContainerAt) { c.project = "other" },
		"another service's": func(c *warmContainerAt) { c.service = "cache" },
		"not running":       func(c *warmContainerAt) { c.running = false },
	} {
		g := newWarmGuest(t)
		g.b.CarryStack(stackAt, g.probe)
		mutate(g.containers[dbID])

		if why := g.prove(t); why != guesthold.RefusedServices {
			t.Errorf("%s: Prove = %q, want refused for its services", name, why)
		}

		g.assertUntouched(t, name)
	}

	// AND A RECORDED CONTAINER WHOSE SCOPE RUNS NOTHING is a warm service the fork would not
	// have.
	g := newWarmGuest(t)
	g.b.CarryStack(stackAt, g.probe)

	running := g.b.running
	g.b.running = func(ctx context.Context) ([]string, error) {
		names, err := running(ctx)

		return slices.DeleteFunc(names, func(p string) bool { return p == scopeOf(cacheID) }), err
	}

	if why := g.b.Unfit(t.Context()); why != guesthold.RefusedServices {
		t.Errorf("a warm container not running: Unfit = %q, want refused for its services", why)
	}
}

// A WARM STACK'S RECORD IS READ STRICTLY: one that is there and cannot be read whole is an
// error, never no stack; only one that is not there, or a barrier never told of one, is.
func TestAWarmStacksRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	g := newWarmGuest(t)

	if s, err := g.b.readStack(); s != nil || !errors.Is(err, errNoStack) {
		t.Errorf("a barrier never told of a stack read %+v, %v, want none", s, err)
	}

	g.b.CarryStack(stackAt, g.probe)

	const compose = `,"health":{"kind":"compose"}`

	if s, err := g.b.readStack(); err != nil || len(s.containers()) != 2 {
		t.Fatalf("the warm guest's own record: readStack = %+v, %v, want its two containers", s, err)
	}

	for name, record := range map[string]string{
		"cut short":           `{"project":"app"`,
		"a field unknown":     `{"project":"app","services":{},"more":1}`,
		"no project":          `{"services":{"db":{"containers":["` + dbID + `"]` + compose + `}}}`,
		"a short id":          `{"project":"app","services":{"db":{"containers":["abc"]` + compose + `}}}`,
		"two records":         `{"project":"app","services":{}}{"project":"app","services":{}}`,
		"a service with none": `{"project":"app","services":{"db":{"containers":[]}}}`,
		"a container twice": `{"project":"app","services":{"db":{"containers":["` + dbID + `","` + dbID + `"]` +
			compose + `}}}`,
		"a stray brace": `{"project":"app","services":{}}}`,
		"an id not lowered": `{"project":"app","services":{"db":{"containers":["` + strings.Repeat("A", 64) + `"]` +
			compose + `}}}`,
		"a service with no check": `{"project":"app","services":{"db":{"containers":["` + dbID + `"]}}}`,
		"a check no fork asks": `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
			`"health":{"kind":"exited"}}}}`,
		"an http check with no url": `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
			`"health":{"kind":"http"}}}}`,
		"a tcp check with no port": `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
			`"health":{"kind":"tcp"}}}}`,
		"compose's check with a port": `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
			`"health":{"kind":"compose","port":1}}}}`,
		"a check with a field unknown": `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
			`"health":{"kind":"compose","every":1}}}}`,
		"compose's check with a port written zero": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"compose","port":0}}}}`,
		"a tcp check with an exit code written zero": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"tcp","port":6379,"code":0}}}}`,
		"an http check with a url written empty": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"http","url":""}}}}`,
		"a service's field unknown": `{"project":"app","services":{"db":{"containers":["` + dbID + `"]` + compose +
			`,"extra":1}}}`,
		"a service named twice": `{"project":"app","services":{"db":{"containers":["` + dbID + `"]` + compose +
			`},"db":{"containers":["` + dbID + `"]` + compose + `,"keep_process":true}}}`,
		"the project in another case": `{"Project":"app","services":{"db":{"containers":["` + dbID + `"]` +
			compose + `}}}`,
		"the services in another case": `{"project":"app","Services":{"db":{"containers":["` + dbID + `"]` +
			compose + `}}}`,
		"a check's field in another case": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"tcp","Kind":"compose"}}}}`,
		"a service's field in another case": `{"project":"app","services":{"db":{"Containers":["` + dbID + `"]` +
			compose + `}}}`,
		"a check's field named twice, the first null": `{"project":"app","services":{"db":{"containers":["` +
			dbID + `"],"health":{"kind":null,"kind":"compose"}}}}`,
		"a check's field written null": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"compose","code":null}}}}`,
		"an http check off the loopback": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"http","url":"http://example.com/healthz"}}}}`,
		"an http check on a host past the loopback's name": `{"project":"app","services":{"db":{"containers":["` +
			dbID + `"],"health":{"kind":"http","url":"http://localhost.example.com/healthz"}}}}`,
		"an http check not http": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"http","url":"https://127.0.0.1/healthz"}}}}`,
		"an http check past its bound": `{"project":"app","services":{"db":{"containers":["` + dbID +
			`"],"health":{"kind":"http","url":"http://127.0.0.1/` + strings.Repeat("a", 512) + `"}}}}`,
	} {
		if err := os.WriteFile(g.b.path(stackAt), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}

		if s, err := g.b.readStack(); err == nil || errors.Is(err, errNoStack) {
			t.Errorf("%s: readStack = %+v, %v, want an error that is not no stack", name, s, err)
		}
	}

	if err := os.Remove(g.b.path(stackAt)); err != nil {
		t.Fatal(err)
	}

	// A DECLARED CHECK AND NO WAY TO ASK IT: told of a stack with no prober, a record whose
	// warm service is judged by an http or tcp check is refused, and one judged by compose's
	// own alone is read.
	unasked := newWarmGuest(t)
	unasked.b.CarryStack(stackAt, nil)

	if s, err := unasked.b.readStack(); err == nil || errors.Is(err, errNoStack) {
		t.Errorf("a tcp check and no prober: readStack = %+v, %v, want an error that is not no stack", s, err)
	}

	composeOnly := `{"project":"app","services":{"db":{"containers":["` + dbID + `"]` + compose + `}}}`
	if err := os.WriteFile(unasked.b.path(stackAt), []byte(composeOnly), 0o600); err != nil {
		t.Fatal(err)
	}

	if s, err := unasked.b.readStack(); err != nil || len(s.containers()) != 1 {
		t.Errorf("compose's check alone and no prober: readStack = %+v, %v, want it read", s, err)
	}

	// AND AN HTTP CHECK AS A BUILD WRITES IT is read, and asked as it was written.
	httpChecked := `{"project":"app","services":{"db":{"containers":["` + dbID + `"],` +
		`"health":{"kind":"http","url":"http://127.0.0.1:3000/healthz"}}}}`
	if err := os.WriteFile(g.b.path(stackAt), []byte(httpChecked), 0o600); err != nil {
		t.Fatal(err)
	}

	if s, err := g.b.readStack(); err != nil || len(s.containers()) != 1 ||
		s.containers()[0].health.probe() != (Probe{Kind: "http", URL: "http://127.0.0.1:3000/healthz"}) {
		t.Errorf("an http check as a build writes it: readStack = %+v, %v, want it read whole", s, err)
	}

	if err := os.Remove(g.b.path(stackAt)); err != nil {
		t.Fatal(err)
	}

	// TOLD TO CARRY ONE AND NONE THERE is no stack that may be judged as none.
	if s, err := g.b.readStack(); err == nil || errors.Is(err, errNoStack) {
		t.Errorf("told of a stack with no record: readStack = %+v, %v, want an error that is not no stack", s, err)
	}
}

// A WARM STACK IS LOOKED AT AGAIN AS THE FORK IS PROVED, its mark the last thing written
// after (#518): a container that turned
// unhealthy after the barrier's wait, and a process in containerd's unit that is neither its
// main process nor a warm container's shim, each hold the release.
func TestAWarmStackIsLookedAtAgainAsTheForkIsProved(t *testing.T) {
	t.Parallel()

	// THE LAST LOOK DECIDES, AND NOTHING LOOKS AFTER IT: a fork that passes is looked at four
	// times (its golden's claim, the labels, the wait, the release), and a db that reads
	// healthy until the fourth and unhealthy from it holds the release.
	looked := func(turn int) (int, string) {
		g := newWarmGuest(t)
		g.b.CarryStack(stackAt, g.probe)

		looks := 0
		output := g.b.output
		g.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
			if name == "docker" && args[0] == "inspect" {
				g.wmu.Lock()
				looks++
				if turn > 0 && looks >= turn {
					g.containers[dbID].health = "unhealthy"
				}
				g.wmu.Unlock()
			}

			return output(ctx, bound, name, args...)
		}

		why := g.prove(t)

		return looks, why
	}

	if looks, why := looked(0); why != "" || looks != 4 {
		t.Fatalf("a fork that passes: Prove = %q after %d looks, want it passed after 4", why, looks)
	}

	if _, why := looked(4); why != guesthold.RefusedServices {
		t.Errorf("a warm container unhealthy by the last look: Prove = %q, want refused for its services", why)
	}

	// THE DECLARED CHECK IS ASKED AGAIN BY THE LAST LOOK: a cache whose tcp check passes
	// until the last time it is asked holds the release.
	asked := newWarmGuest(t)
	asked.b.CarryStack(stackAt, asked.probe)

	if why := asked.prove(t); why != "" || len(asked.probes) < 2 {
		t.Fatalf("a fork that passes: Prove = %q after %d probes, want it passed after at least 2", why,
			len(asked.probes))
	}

	failing := newWarmGuest(t)
	failing.b.CarryStack(stackAt, failing.probe)
	failing.tcpDown, failing.tcpDownFrom = true, len(asked.probes)

	if why := failing.prove(t); why != guesthold.RefusedServices || len(failing.probes) != len(asked.probes) {
		t.Errorf("a declared check failing by the last look: Prove = %q after %d probes, want refused after %d",
			why, len(failing.probes), len(asked.probes))
	}

	// A PROCESS IN containerd's UNIT THAT IS NONE OF THESE: dated after the mark, so the sweep
	// does not end it, a child of a process that is neither containerd's main nor a shim (one
	// the golden left, forking after the mark).
	stray := newWarmGuest(t)
	stray.b.CarryStack(stackAt, stray.probe)

	strayOutput := stray.b.output
	stray.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := strayOutput(ctx, bound, name, args...)
		if strings.Join(append([]string{name}, args...), " ") == "systemctl restart containerd.service" {
			stray.put(t, containerdService, 999, 4242, stray.now(t)+1, false)
		}

		return out, err
	}

	if why := stray.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a stray process in containerd's unit: Prove = %q, want refused for its services", why)
	}

	if slices.Contains(stray.killed, 999) {
		t.Error("the stray was killed, not refused")
	}

	// AND A HEALTHCHECK'S EXEC, which a shim runs in containerd's unit for a moment: a child of
	// a warm container's shim, started since, is the fork's.
	probing := newWarmGuest(t)
	probing.b.CarryStack(stackAt, probing.probe)

	mains := 0
	probingOutput := probing.b.output
	probing.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		out, err := probingOutput(ctx, bound, name, args...)

		switch line {
		case "docker restart --timeout 10 " + dbID:
			probing.put(t, containerdService, 998, 1, probing.now(t)+1, false)
		case "systemctl show --property=MainPID --value containerd.service":
			// GONE BY THE SECOND LOOK: an exec that ends in a moment, after the first saw it.
			mains++

			if mains == 2 {
				probing.drop(t, 998)
			}
		}

		return out, err
	}

	if why := probing.prove(t); why != "" {
		t.Errorf("a healthcheck's exec that leaves: Prove = %q, want the fork passed", why)
	}

	// IN A CGROUP BELOW containerd's, which a look at its own alone would miss.
	nested := newWarmGuest(t)
	nested.b.CarryStack(stackAt, nested.probe)

	nestedOutput := nested.b.output
	nested.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := nestedOutput(ctx, bound, name, args...)
		if strings.Join(append([]string{name}, args...), " ") == "systemctl restart containerd.service" {
			nested.put(t, containerdService+"/below", 997, 1, nested.now(t)+1, true)
		}

		return out, err
	}

	if why := nested.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a stray in a cgroup below containerd's: Prove = %q, want refused for its services", why)
	}

	// A HELPER LISTED AND GONE BY ITS READ, which forked first: its child, which that listing
	// never named, is in the unit's next listing and holds the release.
	forked := newWarmGuest(t)
	forked.b.CarryStack(stackAt, forked.probe)

	forkedMains := 0
	forkedOutput := forked.b.output
	forked.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := forkedOutput(ctx, bound, name, args...)
		if strings.Join(append([]string{name}, args...), " ") != "systemctl show --property=MainPID --value containerd.service" {
			return out, err
		}

		forkedMains++
		listing := forked.b.path(cgroupRoot + "/" + containerdService + "/cgroup.procs")

		switch forkedMains {
		case 1:
			raw, rerr := os.ReadFile(listing)
			if rerr == nil {
				rerr = os.WriteFile(listing, append(raw, "995\n"...), 0o644)
			}

			if rerr != nil {
				t.Error(rerr)
			}
		case 2:
			forked.drop(t, 995)
			forked.put(t, containerdService, 994, 1, forked.now(t)+1, false)
		}

		return out, err
	}

	if why := forked.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a helper gone by its read, its child left: Prove = %q, want refused for its services", why)
	}

	// REFUSED FOR THE CHILD, which only the looks after the first could see: one refusal at
	// the first look, the helper's, would never have looked again.
	if forkedMains < 3 {
		t.Errorf("containerd's unit was looked at %d times, want it looked at again while the child stayed",
			forkedMains)
	}

	// A CGROUP BELOW containerd's GONE WHILE IT IS WALKED: the look is not clean, and the next
	// one, which finds it gone, is.
	transient := newWarmGuest(t)
	transient.b.CarryStack(stackAt, transient.probe)

	transientMains := 0
	below := transient.b.path(cgroupRoot + "/" + containerdService + "/transient")
	transientOutput := transient.b.output
	transient.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := transientOutput(ctx, bound, name, args...)
		if strings.Join(append([]string{name}, args...), " ") != "systemctl show --property=MainPID --value containerd.service" {
			return out, err
		}

		transientMains++

		var werr error

		switch transientMains {
		case 1:
			// LISTED BY ITS PARENT, ITS cgroup.procs GONE BEFORE IT IS READ.
			werr = os.MkdirAll(below, 0o755)
		case 2:
			werr = os.Remove(below)
		}

		if werr != nil {
			t.Error(werr)
		}

		return out, err
	}

	if why := transient.prove(t); why != "" {
		t.Errorf("a cgroup below gone while it was walked: Prove = %q, want the fork passed", why)
	}

	if transientMains < 2 {
		t.Errorf("containerd's unit was looked at %d times, want it looked at again", transientMains)
	}

	// A KEPT CONTAINER'S PROCESS REPLACED AS ITS ENGINE CAME BACK, its id and its check the
	// same: the fork would not have what keep_process keeps.
	replaced := newWarmGuest(t)
	replaced.b.CarryStack(stackAt, replaced.probe)
	replaced.replaceKept = true

	begun := time.Now()

	if why := replaced.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a kept process replaced: Prove = %q, want refused for its services", why)
	}

	// AT ONCE, never at the bound: nothing brings the process kept back.
	if waited := time.Since(begun); waited > warmReserve {
		t.Errorf("a kept process replaced was refused after %v, want it refused at once", waited)
	}

	if slices.Contains(replaced.restarts, cacheID) {
		t.Errorf("dockerd restarted %q, and the kept cache was never its to restart", replaced.restarts)
	}

	// REPLACED BEFORE THE FORK FIRST LOOKED, between its capture and its barrier: the process
	// its golden captured is the one held to, never the first the fork found.
	restored := newWarmGuest(t)
	restored.b.CarryStack(stackAt, restored.probe)
	restored.replaceRestored = true

	if why := restored.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a kept process replaced before the fork's first look: Prove = %q, want refused", why)
	}

	// A GOLDEN WHOSE CLAIM NEVER RECORDED WHAT IT KEEPS has no process a fork could hold to.
	uncaptured := newWarmGuest(t)
	uncaptured.b.CarryStack(stackAt, uncaptured.probe)
	uncaptured.uncaptured = true

	if why := uncaptured.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a golden that recorded nothing it keeps: Prove = %q, want refused", why)
	}

	// EXITED, which dockerd says of a kept container whose process ended: refused at once,
	// where one paused (which may resume the very process) is waited for to its bound.
	exited := newWarmGuest(t)
	exited.b.CarryStack(stackAt, exited.probe)
	exitedOutput := exited.b.output
	exited.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
		out, err := exitedOutput(ctx, bound, name, args...)
		if strings.Join(append([]string{name}, args...), " ") == "systemctl restart docker.service" {
			exited.wmu.Lock()
			exited.containers[cacheID].running = false
			exited.wmu.Unlock()
		}

		return out, err
	}

	exitedAt := time.Now()

	if why := exited.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a kept container exited: Prove = %q, want refused for its services", why)
	}

	if waited := time.Since(exitedAt); waited > warmReserve {
		t.Errorf("a kept container exited was refused after %v, want it refused at once", waited)
	}

	// AND UNDER THE PID IT HAD, which a pid alone would take for the process kept.
	reused := newWarmGuest(t)
	reused.b.CarryStack(stackAt, reused.probe)
	reused.replaceKept, reused.reusePid = true, true

	if why := reused.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a kept process replaced under its pid: Prove = %q, want refused for its services", why)
	}

	// A KEPT CONTAINER dockerd PAUSED, which it reports running: frozen is not running.
	paused := newWarmGuest(t)
	paused.b.CarryStack(stackAt, paused.probe)

	// CAPTURED RUNNING, AND PAUSED SINCE: the refusal is the pause's, not a capture's.
	if err := paused.b.KeepWarm(t.Context()); err != nil {
		t.Fatal(err)
	}

	paused.uncaptured = true
	paused.containers[cacheID].paused = true
	paused.containers[cacheID].running = false

	if why := paused.prove(t); why != guesthold.RefusedServices {
		t.Errorf("a paused kept container: Prove = %q, want refused for its services", why)
	}
}

// WHAT A GOLDEN KEEPS IS RECORDED AS ITS CLAIM IS ANSWERED (#518): each kept container's
// init by its pid and its start, none for a barrier carrying no stack, and an error, with
// nothing recorded, for a kept container whose process cannot be read.
func TestWhatAGoldenKeepsIsRecordedAsItIsClaimed(t *testing.T) {
	t.Parallel()

	g := newWarmGuest(t)
	g.b.CarryStack(stackAt, g.probe)

	if err := g.b.KeepWarm(t.Context()); err != nil {
		t.Fatalf("KeepWarm = %v, want the kept cache recorded", err)
	}

	init, ok, err := g.b.statOf(521)
	if err != nil || !ok {
		t.Fatal("the cache's init cannot be read")
	}

	if want := map[string]heldInit{cacheID: {pid: 521, start: init.start}}; !maps.Equal(g.b.captured, want) {
		t.Errorf("KeepWarm recorded %+v, want %+v, the kept cache alone", g.b.captured, want)
	}

	plain := newWarmGuest(t)
	if err := plain.b.KeepWarm(t.Context()); err != nil || plain.b.captured == nil || len(plain.b.captured) != 0 {
		t.Errorf("no stack: KeepWarm = %v recording %+v, want none kept, recorded", err, plain.b.captured)
	}

	// RECORDED ONCE, then asked again of a kept container that has no process to keep, or
	// one that is not running: what was recorded before is not left behind.
	for name, mutate := range map[string]func(*warmContainerAt){
		"its process gone": func(c *warmContainerAt) { c.pid = 9999 },
		"not running":      func(c *warmContainerAt) { c.running = false },
	} {
		// A READ DOCKERD WAS SLOW TO ANSWER is made again within the bound: the claim it decides
		// fails its build for good.
		slow := newWarmGuest(t)
		slow.b.CarryStack(stackAt, slow.probe)

		slowAsks := 0
		slowOutput := slow.b.output
		slow.b.output = func(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
			if name == "docker" && args[0] == "inspect" {
				slowAsks++

				if slowAsks == 1 {
					return "", errors.New("dockerd did not answer")
				}
			}

			return slowOutput(ctx, bound, name, args...)
		}

		if err := slow.b.KeepWarm(t.Context()); err != nil || slowAsks != 2 || len(slow.b.captured) != 1 {
			t.Errorf("a read dockerd was slow to answer: KeepWarm = %v after %d asks recording %+v, want it recorded "+
				"after 2", err, slowAsks, slow.b.captured)
		}

		gone := newWarmGuest(t)
		gone.b.CarryStack(stackAt, gone.probe)

		if err := gone.b.KeepWarm(t.Context()); err != nil {
			t.Fatal(err)
		}

		mutate(gone.containers[cacheID])

		if err := gone.b.KeepWarm(t.Context()); err == nil || gone.b.captured != nil {
			t.Errorf("a kept container %s: KeepWarm = %v recording %+v, want an error and nothing", name, err,
				gone.b.captured)
		}
	}
}

// A PLAIN GOLDEN'S CONTAINERD IS KILLED WHOLE BEFORE IT STARTS AGAIN, as it always was: only
// a warm stack's containerd is restarted by its main process.
func TestAPlainGoldensContainerdIsKilledWhole(t *testing.T) {
	t.Parallel()

	g := newGuest(t)
	g.cgroup(t, containerdService)

	running := g.b.running
	g.b.running = func(ctx context.Context) ([]string, error) {
		names, err := running(ctx)

		return append(names, containerdService), err
	}

	if why := g.prove(t); why != "" {
		t.Fatalf("Prove = %q, want the fork passed", why)
	}

	if kill, err := os.ReadFile(g.b.path(cgroupRoot + "/" + containerdService + "/cgroup.kill")); err != nil ||
		string(kill) != "1" {
		t.Errorf("a plain golden's containerd was not killed whole (%q, %v)", kill, err)
	}
}
