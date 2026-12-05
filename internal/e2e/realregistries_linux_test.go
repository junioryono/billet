package e2e

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// registryPulls is the small image each registry's measurement pulls: under 10 MB each, since
// the host's link is shared.
var registryPulls = map[config.Registry]string{
	config.RegistryDockerHub: "hello-world",
	config.RegistryGHCR:      "ghcr.io/linuxcontainers/alpine:latest",
	config.RegistryQuay:      "quay.io/prometheus/busybox:latest",
	config.RegistryECRPublic: "public.ecr.aws/docker/library/hello-world:latest",
}

// freshPull is a guest's line that starts its Docker daemon, removes image and every layer no
// other image holds, and pulls it again, exiting absentStatus when its golden carries no docker.
func freshPull(image string) string {
	return fmt.Sprintf("sudo -n sh -c 'command -v docker >/dev/null || exit %d; systemctl start docker && "+
		"{ docker image rm -f %s >/dev/null 2>&1; docker image prune -af >/dev/null 2>&1; true; } && docker pull %s'",
		absentStatus, image, image)
}

// EACH REGISTRY'S HOSTS ARE WHAT A PULL FROM IT REACHES (#1513), the measurement
// config.RegistryHosts is pinned to: on a real Firecracker host, a limited workspace whose list
// is one registry's hosts and nothing else pulls a small image from it through the Docker
// daemon in its guest, the client that was sent to a CDN no list named. Each registry passes
// or fails by its name, and a pull that fails says which name its resolver could not resolve.
//
// It skips wherever requireRealWorkspaceHost does, and every image, volume and jail it makes is
// named for it and removed.
func TestRealFirecrackerEachRegistryPresetPulls(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	var every []string

	for _, r := range config.Registries() {
		if _, ok := registryPulls[r]; !ok {
			t.Fatalf("registry %s has no image to pull", r)
		}

		hosts, _ := config.RegistryHosts(r)
		every = append(every, hosts...)
	}

	stack := newRealWorkspaceStack(t, env, &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: every},
		Level: config.EgressLimited}, alloc.GoldenBuildRequest{Scope: "acme/test", Network: &workspace.Network{
		Allow: []string{}, PreviewPorts: []uint16{}, Level: config.EgressLimited,
	}})

	for _, r := range config.Registries() {
		hosts, _ := config.RegistryHosts(r)

		ws, err := stack.s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "s0-" + string(r),
			GoldenID: stack.golden.ID, By: "octocat",
			Network: &workspace.Network{Allow: hosts, PreviewPorts: []uint16{}, Level: config.EgressLimited},
		})
		if err != nil {
			t.Fatalf("%s: Create: %v", r, err)
		}

		*stack.computes, *stack.volumes = append(*stack.computes, ws.CurrentCompute), append(*stack.volumes, ws.Volume)

		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to run", func() bool {
			return workspaceIn(t, stack.s, ws.ID).State == workspace.StateRunning
		})

		sh := openGuestShell(t, stack.s, workspaceIn(t, stack.s, ws.ID).CurrentCompute)

		// ITS LIST IS ITS REGISTRY'S ALONE: a host of another registry is refused by its resolver
		// at once, never reached and never timed out, so a pull below is its own hosts' doing.
		other := "ghcr.io"
		if r == config.RegistryGHCR {
			other = "registry-1.docker.io"
		}

		// REFUSED BY ITS OWN RESOLVER, as its node's record of it says: a lookup that failed for any
		// other reason, or a tool missing from the guest, is no proof of its list.
		if out, status := sh.output("timeout 15 getent hosts " + other); status == 0 || status == 124 {
			t.Fatalf("%s: a guest listing only its hosts resolved %s, or waited for it (status %d):\n%s", r, other,
				status, out)
		}

		fc, ok := (*stack.provider).(interface{ EgressHost() *egress.Host })
		if !ok || fc.EgressHost() == nil {
			t.Fatalf("%s: the stack's provider keeps no record of its guests' networks", r)
		}

		refused, _, read := fc.EgressHost().Refused(provider.InstanceName(workspaceIn(t, stack.s, ws.ID).CurrentCompute))
		if !read || !slices.ContainsFunc(refused, func(f egress.Refused) bool { return f.Name == other }) {
			t.Fatalf("%s: its node's record of its guest (%v, read %v) names no refusal of %s", r, refused, read, other)
		}

		// THE IMAGE GONE FIRST, its daemon started, so the pull downloads its layers from where
		// the registry sends them; and IN A SUBSHELL OF ITS OWN, whose exit ends it and never the
		// terminal's shell.
		began := time.Now()
		out, status := sh.output("((" + freshPull(registryPulls[r]) + ") 2>&1 | tail -20; exit ${PIPESTATUS[0]})")

		switch {
		case status == absentStatus:
			t.Fatalf("%s: its golden carries no docker, which a registry's measurement needs", r)
		case status != 0:
			t.Errorf("%s: a pull with only its hosts listed failed (%v):\n%s", r, hosts, out)
		case !strings.Contains(out, "Pull complete") || !strings.Contains(out, "Downloaded newer image"):
			// A PULL THAT DOWNLOADED NO LAYER REACHED NO CDN, and measures nothing.
			t.Errorf("%s: the pull downloaded no layer, so it measured nothing:\n%s", r, out)
		default:
			t.Logf("MEASURED: %s's hosts %v pulled %s in %s (%s)", r, hosts, registryPulls[r],
				time.Since(began).Round(time.Second), time.Now().UTC().Format(time.DateOnly))
		}

		if err := stack.s.scheduler.Workspaces().Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
			t.Fatalf("%s: request destroy: %v", r, err)
		}

		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
			return workspaceIn(t, stack.s, ws.ID).State == workspace.StateDestroyed
		})
	}
}

// A BUILD WHOSE PULL IS REFUSED AT ITS RESOLVER FAILS NAMING THE HOST (#1513), on a real
// Firecracker host through the control plane: a repository whose build.egress lists Docker
// Hub's API and token service and neither of its CDNs has its golden fail, the failure naming
// the CDN its guest's dockerd was sent to, read from its node's record of the build's guest,
// and the registry that reaches it.
//
// It builds BILLET_TEST_APPLICATION_REPOSITORY at BILLET_TEST_APPLICATION_REFUSED_REF, a branch
// whose declaration pulls from Docker Hub that way, and skips without them or wherever
// requireRealWorkspaceHost does. Its golden generation's agent and billet must be this
// branch's. Every image, volume, jail and snapshot it makes is named for it and removed.
func TestRealFirecrackerApplicationBuildNamesTheHostItsResolverRefused(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	repository, ref := os.Getenv("BILLET_TEST_APPLICATION_REPOSITORY"), os.Getenv("BILLET_TEST_APPLICATION_REFUSED_REF")
	if repository == "" || ref == "" {
		t.Skip("BILLET_TEST_APPLICATION_REPOSITORY and BILLET_TEST_APPLICATION_REFUSED_REF name a public repository " +
			"declaring an application, and a branch of it whose build lists Docker Hub without its CDNs")
	}

	owner, _, _ := strings.Cut(repository, "/")
	head := lsRemote(t, repository, ref)
	declaration := rawFile(t, repository, head, goldenspec.Path)

	spec, err := goldenspec.Parse(declaration)
	if err != nil {
		t.Fatalf("the repository's declaration: %v", err)
	}

	// WHAT ITS BUILD REACHES AS ITS NODE COMPILES IT, wildcards and registries included.
	reach, err := egress.Compile(spec.Build.Hosts())
	if err != nil {
		t.Fatalf("the declaration's build.egress: %v", err)
	}

	for _, cdn := range []string{"production.cloudfront.docker.com", "production.cloudflare.docker.com"} {
		if reach.AllowsName(cdn) {
			t.Fatalf("the declaration at %s reaches %s, and this test needs a build that reaches no CDN of Docker Hub's",
				ref, cdn)
		}
	}

	access := &publicApplicationAccess{repository: repository, commit: head, declaration: declaration}

	var (
		current provider.Provider
		golden  workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		if golden.BuilderCompute != "" {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(golden.BuilderCompute)); err != nil {
					t.Logf("cleanup: destroy the builder: %v", err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(golden.BuilderCompute))
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withConfigure(func(c *config.Config) {
			c.GitHub = &config.GitHubConfig{Org: owner, AppID: 12345, InstallationID: 67890}
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 4, MaxMemory: 4 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: spec.Build.Hosts()},
					PreviewPorts: previewPortsOf(spec)},
			}
		}))
	stop := s.run(t)
	defer stop()

	began := time.Now()

	g, err := s.scheduler.Workspaces().BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: repository, Image: env.image, VCPU: 4, Memory: 4 * config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{Ref: ref})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, spec.Build.Timeout+10*time.Minute, "golden "+g.ID+" to fail", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		if got.State == workspace.GoldenPublished {
			t.Fatalf("the golden of a build reaching no CDN of Docker Hub's was published")
		}

		return got.State == workspace.GoldenFailed
	})

	t.Logf("MEASURED: the build failed in %s: %s", time.Since(began).Round(time.Second), golden.Detail)

	if !strings.Contains(golden.Detail, `its build's resolver refused "production.`) ||
		!strings.Contains(golden.Detail, `.docker.com" (build.registries' docker-hub reaches it)`) {
		t.Errorf("the golden failed saying %q, want it to name Docker Hub's CDN and the registry that reaches it",
			golden.Detail)
	}
}

// previewPortsOf is a declaration's default network's preview ports, none for no network.
func previewPortsOf(spec goldenspec.Spec) []uint16 {
	if spec.Network == nil {
		return []uint16{}
	}

	return spec.Network.PreviewPorts
}
