package e2e

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// output runs line in the guest's shell and answers what it wrote and its exit status,
// failing the test only when the terminal itself does.
func (g *guestShell) output(line string) (string, int) {
	g.t.Helper()

	g.n++
	marker := fmt.Sprintf("BILLET-DONE-%d-", g.n)
	ended := regexp.MustCompile(regexp.QuoteMeta(marker) + `(\d+)`)

	if err := relay.WriteFrame(g.stream, relay.KindData, []byte(line+"; echo "+marker+"$?\n")); err != nil {
		g.t.Fatalf("type into the guest's terminal: %v", err)
	}

	var seen strings.Builder

	deadline := time.After(10 * time.Minute)

	for {
		select {
		case f, ok := <-g.frames:
			if !ok {
				g.t.Fatalf("the guest's terminal ended while it ran %q:\n%s", line, seen.String())
			}

			if f.Kind != relay.KindData {
				continue
			}

			seen.Write(f.Payload)

			if m := ended.FindStringSubmatch(seen.String()); m != nil {
				status := 0
				_, _ = fmt.Sscanf(m[1], "%d", &status) //nolint:errcheck // the pattern matched digits

				return seen.String(), status
			}
		case <-deadline:
			g.t.Fatalf("%q did not finish in the guest:\n%s", line, seen.String())
		}
	}
}

// absentStatus is the status a guest's line exits with when the program it runs is absent, one
// no tool the measurement runs answers with.
const absentStatus = 97

// dockerPull is a guest's line that pulls image through a Docker daemon it starts first,
// exiting absentStatus when its golden carries no docker.
func dockerPull(image string) string {
	return fmt.Sprintf("sudo -n sh -c 'command -v docker >/dev/null || exit %d; systemctl start docker && docker pull %s'",
		absentStatus, image)
}

// refusedFast is a shell line that succeeds only when a TCP connect to addr:port is refused
// at once, by the workspace's own chain's reset, rather than timing out or connecting.
func refusedFast(addr string, port int) string {
	return fmt.Sprintf(`out=$(timeout 5 bash -c 'exec 3<>/dev/tcp/%s/%d' 2>&1); rc=$?; `+
		`echo "$out"; test $rc -ne 0 && test $rc -ne 124 && echo "$out" | grep -q "Connection refused"`, addr, port)
}

// realWorkspaceStack is a stack over env's real Firecracker host with networks configured, its
// golden built and published from request, and a cleanup that removes what it made.
type realWorkspaceStack struct {
	s        *stack
	stop     func()
	opts     []stackOpt
	golden   workspace.Golden
	computes *[]string
	volumes  *[]string
	// provider is the stack's provider as its node runs it now, its host's record of each guest's
	// network read through it.
	provider *provider.Provider
}

func newRealWorkspaceStack(t *testing.T, env realWorkspaceHost, network *config.WorkspaceNetwork,
	request alloc.GoldenBuildRequest,
) *realWorkspaceStack {
	t.Helper()

	var (
		current  provider.Provider
		computes []string
		volumes  []string
	)

	r := &realWorkspaceStack{computes: &computes, volumes: &volumes, provider: &current}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, compute := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(compute)); err != nil {
					t.Logf("cleanup: destroy a workspace's VMM: %v", err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		for _, volume := range volumes {
			env.tidy(t, ctx, "snap", "purge", env.ceph.CachePool+"/"+volume)
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
		}

		if r.golden.ID != "" {
			env.removeGolden(t, r.golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	r.opts = []stackOpt{overTheWire, withBackend(config.ProviderFirecracker, build),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB, Network: network,
			}
		})}

	r.s = newStack(t, r.opts...)
	r.stop = r.s.run(t)

	request.Image, request.VCPU, request.Memory, request.RequestedBy = env.image, 2, config.GiB, "e2e"

	g, err := r.s.scheduler.Workspaces().BuildGolden(t.Context(), request, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	r.golden = g

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := r.s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		r.golden = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+r.golden.Image, func() bool {
		known, err := r.s.alloc.NodeFingerprints(t.Context(), r.golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[r.s.node] == r.golden.Evidence.Fingerprint
	})

	return r
}

// running creates a workspace from the stack's golden and waits for it to run.
func (r *realWorkspaceStack) running(t *testing.T, name string) workspace.Workspace {
	t.Helper()

	ws, err := r.s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name, GoldenID: r.golden.ID,
		By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	*r.computes, *r.volumes = append(*r.computes, ws.CurrentCompute), append(*r.volumes, ws.Volume)

	waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to run", func() bool {
		return workspaceIn(t, r.s, ws.ID).State == workspace.StateRunning
	})

	return workspaceIn(t, r.s, ws.ID)
}

// A FULL WORKSPACE ON A REAL FIRECRACKER HOST REACHES EVERY PUBLIC DESTINATION AND NOTHING ELSE
// (#1320), through the control plane: a public address and a public name it named no list for
// are reached; an internal range, an outside resolver, a special-purpose
// address and a public address the operator's deny list names are refused at once, by a reset,
// and IPv6 fails without waiting; and after its node's process is replaced the same holds, its
// rules put back.
//
// It skips wherever requireRealWorkspaceHost does, and every image, volume and jail it makes is
// named for it and removed.
func TestRealFirecrackerFullWorkspaceReachesEveryPublicDestination(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	// A PUBLIC ADDRESS DENIED BESIDE ONE REACHED: the deny list, not the address, refuses it.
	r := newRealWorkspaceStack(t, env, &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}},
		Level: config.EgressFull, Deny: []string{"1.0.0.1/32"}}, alloc.GoldenBuildRequest{Scope: "acme/test"})

	ws := r.running(t, "s0-full")

	if n, err := workspace.ParseNetwork(ws.Network); err != nil || n.Level != config.EgressFull {
		t.Fatalf("the workspace recorded %+v (%v), want full", n, err)
	}

	checks := func(when string) {
		t.Helper()

		sh := openGuestShell(t, r.s, ws.CurrentCompute)

		// REACHED: an address and a name nothing listed.
		sh.run(`timeout 20 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443'`)
		sh.run(`getent hosts www.wikipedia.org && timeout 20 bash -c 'exec 3<>/dev/tcp/www.wikipedia.org/443'`)
		sh.run(`timeout 30 curl -fsS -o /dev/null https://www.wikipedia.org/`)

		// REFUSED AT ONCE, by the chain's reset.
		for _, target := range []struct {
			addr string
			port int
		}{
			// NO LINK-LOCAL ADDRESS: 169.254.169.254 is the VMM's own metadata service, which the
			// guest reaches inside its microVM and no packet of leaves, and a guest may route the
			// rest of 169.254/16 on its own link, never to the chain. The kernel egress test proves
			// the chain refuses them.
			{"10.0.0.1", 80}, {"172.16.0.1", 80}, {"192.168.1.1", 80}, {"100.64.0.1", 80},
			{"8.8.8.8", 53}, {"198.51.100.7", 443}, {"1.0.0.1", 443},
		} {
			sh.run(refusedFast(target.addr, target.port))
		}

		// IPV6 FAILS AT ONCE, never by waiting out a timeout; whether the guest has a route at all
		// is logged, since without one the kernel answers before any rule (the chain's own IPv6
		// refusal is the egress package's kernel test's to prove).
		routes, _ := sh.output(`ip -6 route show default`)
		t.Logf("%s: the guest's IPv6 default routes:\n%s", when, routes)
		sh.run(`timeout 10 bash -c 'exec 3<>/dev/tcp/2606:4700:4700::1111/443'; rc=$?; test $rc -ne 0 && test $rc -ne 124`)

		t.Logf("%s: a public address and name reached; internal, an outside resolver, a "+
			"special-purpose address and a denied public address refused, and IPv6 failed", when)
	}

	checks("running")

	// THE NODE'S PROCESS REPLACED: a new node over a new provider and egress host, which puts the
	// workspace's rules back from its record.
	r.stop()
	r.s.closeDB()

	r.s = newStackIn(t, r.s.dir, r.s.plane, r.opts...)
	r.stop = r.s.run(t)

	if err := r.s.runner.Recover(t.Context()); err != nil {
		t.Fatalf("Recover after the restart: %v", err)
	}

	checks("after the node's process was replaced")

	if err := r.s.scheduler.Workspaces().Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
		return workspaceIn(t, r.s, ws.ID).State == workspace.StateDestroyed
	})
}

// A LIMITED WORKSPACE WITH THE PACKAGE MANAGERS' HOSTS RUNS EACH PACKAGE MANAGER (#1320): the
// measurement config.PackageHosts is held to. Each tool its golden carries fetches from its
// registry with nothing on its own list, and what each wrote is logged; one that cannot reach a
// host it needs fails, naming it.
func TestRealFirecrackerLimitedWorkspaceRunsEachPackageManager(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	r := newRealWorkspaceStack(t, env, &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}},
		Level: config.EgressFull}, alloc.GoldenBuildRequest{Scope: "acme/test", Network: &workspace.Network{
		Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressLimited, PackageManagers: true,
	}})

	ws := r.running(t, "s0-packages")

	if n, err := workspace.ParseNetwork(ws.Network); err != nil || n.Level != config.EgressLimited || !n.PackageManagers {
		t.Fatalf("the workspace recorded %+v (%v), want limited with the package managers' hosts", n, err)
	}

	sh := openGuestShell(t, r.s, ws.CurrentCompute)

	// NOT ON ITS LIST: refused, so a pass below is the package managers' hosts' doing.
	sh.run(refusedFast("1.1.1.1", 443))

	failed := 0

	// EVERY GOLDEN CARRIES curl AND apt-get, so their absence is a failure, never a skip.
	required := map[string]bool{"curl": true, "apt-get": true}

	for _, tool := range []struct{ name, line string }{
		{"npm", `npm view left-pad version`},
		{"yarn", `cd $(mktemp -d) && npx --yes yarn@1 info left-pad version`},
		{"pip", `python3 -m pip download --no-deps --no-binary :all: --dest $(mktemp -d) six`},
		{"cargo", `cd $(mktemp -d) && cargo new --quiet m && cd m && echo 'itoa = "1"' >> Cargo.toml && cargo fetch`},
		{"go", `cd $(mktemp -d) && go mod init m && GOFLAGS=-mod=mod go get golang.org/x/text@v0.20.0`},
		// DOCKER'S DAEMON IS STARTED FIRST: a workspace's guest runs none until asked, and a pull
		// with no daemon reaches no registry. A golden with no docker says so by its status.
		{"docker hub", dockerPull("hello-world")},
		{"ghcr", dockerPull("ghcr.io/linuxcontainers/alpine:latest")},
		{"quay", dockerPull("quay.io/prometheus/busybox:latest")},
		{"maven", `curl -fsS -o /dev/null https://repo.maven.apache.org/maven2/junit/junit/maven-metadata.xml`},
		{"rubygems", `cd $(mktemp -d) && gem fetch rake`},
		{"node", `curl -fsS -o /dev/null https://nodejs.org/dist/index.json`},
		{"python", `curl -fsS -o /dev/null https://www.python.org/ftp/python/`},
		{"go downloads", `curl -fsSL -o /dev/null 'https://go.dev/dl/?mode=json'`},
		{"rust", `curl -fsS -o /dev/null https://static.rust-lang.org/dist/channel-rust-stable.toml.sha256`},
		// --error-on=any: apt-get update otherwise exits 0 after a download failed, keeping the
		// indexes it had.
		{"apt", `sudo -n apt-get update --error-on=any`},
	} {
		// THE PROGRAM THE LINE RUNS, past a scratch directory and sudo.
		program := strings.Fields(strings.TrimPrefix(strings.TrimPrefix(tool.line, "cd $(mktemp -d) && "), "sudo -n "))[0]

		// IN A SUBSHELL OF ITS OWN: an exit there ends it, never the terminal's shell. An absent
		// program is said by its status alone, since the terminal echoes every line typed into it.
		out, status := sh.output(fmt.Sprintf("(command -v %s >/dev/null || exit %d; "+
			"(%s) 2>&1 | tail -20; exit ${PIPESTATUS[0]})", program, absentStatus, tool.line))

		switch {
		case status == absentStatus && required[program]:
			failed++

			t.Errorf("%s: its golden carries no %s, which every golden does", tool.name, program)
		case status == absentStatus:
			t.Logf("%s: its golden carries no %s", tool.name, program)
		case status != 0:
			failed++

			t.Errorf("%s failed with the package managers' hosts:\n%s", tool.name, out)
		default:
			t.Logf("%s: fetched", tool.name)
		}
	}

	t.Logf("%d of the package managers failed", failed)
}
