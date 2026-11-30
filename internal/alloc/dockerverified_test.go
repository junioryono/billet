package alloc

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A DOCKER TIER NAMING `@verified` IS NOT PLACED ON A DOCKER HOST TOO OLD TO READ IT
// (ADR-037), or placement keeps choosing a host the plane then refuses to launch on
// while a newer one sits idle. A registry reference still uses the old host, and so does
// a Firecracker tier, whose `@verified` names a generation.
func TestAVerifiedDockerTierIsPlacedOnlyOnAHostThatReadsIt(t *testing.T) {
	t.Parallel()

	onDocker := func(label, image string) config.Tier {
		return config.Tier{
			Label: label, Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
			VCPU: 2, Memory: 4 * config.GiB, Image: image, Arch: config.ArchX64,
		}
	}

	verified := onDocker("verified", "ubuntu-2404-x64@verified")
	plain := onDocker("plain", "ghcr.io/actions/actions-runner:latest")
	generation := tier("generation", 2, 4*config.GiB)
	generation.Image = "ubuntu-2404-x64@verified"
	generation.Arch = config.ArchX64

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{verified, plain, generation})

	older := DockerVerifiedWireVersion - 1

	for _, kind := range []config.ProviderKind{config.ProviderDocker, config.ProviderFirecracker} {
		reg := testRegistration("a-old-"+string(kind), kind)
		reg.WireMin, reg.WireVersion, reg.WireMax = 12, older, older
		reg.Architectures = []config.Arch{config.ArchX64}

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", reg.Name, err)
		}
	}

	if got := headroom(t, a, "verified"); got != 0 {
		t.Fatalf("verified headroom with only a Docker host at wire %d = %d, want 0", older, got)
	}

	if got := headroom(t, a, "plain"); got == 0 {
		t.Fatal("a Docker tier naming a registry image could not use the older Docker host")
	}

	if got := headroom(t, a, "generation"); got == 0 {
		t.Fatal("a Firecracker tier's @verified generation could not use the older Firecracker host")
	}

	// NAMED TO SORT AFTER THE OLD ONE, so a placement that still counted the old host
	// would choose it first.
	current := testRegistration("b-new-docker", config.ProviderDocker)
	current.WireMin, current.WireVersion, current.WireMax = 12, DockerVerifiedWireVersion, DockerVerifiedWireVersion
	current.Architectures = []config.Arch{config.ArchX64}

	if _, err := a.RegisterNode(t.Context(), current); err != nil {
		t.Fatalf("RegisterNode(new): %v", err)
	}

	leases, err := a.Escrow(t.Context(), "verified", 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("Escrow = %v, %v", leases, err)
	}

	if leases[0].TargetNode != "b-new-docker" {
		t.Fatalf("verified lease placed on %q, want b-new-docker", leases[0].TargetNode)
	}
}

// A TIER SPANNING BACKENDS IS JUDGED BY THE HOST'S: its Docker image names `@verified`
// and its Firecracker image does not, so an older Firecracker host still serves it and
// only the older Docker host is passed over.
func TestAVerifiedDockerImageExcludesOnlyTheOlderDockerHostOfAMixedTier(t *testing.T) {
	t.Parallel()

	mixed := config.Tier{
		Label: "mixed", Providers: []config.ProviderKind{config.ProviderDocker, config.ProviderFirecracker},
		GuestOS: config.GuestLinux, VCPU: 2, Memory: 4 * config.GiB, Arch: config.ArchX64,
		Launch: map[config.ProviderKind]config.TierLaunch{
			config.ProviderDocker:      {Image: "ubuntu-2404-x64@verified"},
			config.ProviderFirecracker: {Image: "ubuntu-2404-x64@20261106"},
		},
	}

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{mixed})

	host := func(name string, kind config.ProviderKind, wire int) nodeRow {
		return nodeRow{name: name, provider: kind, vcpu: 64, memory: 128 * config.GiB, wire: wire,
			architectures: []config.Arch{config.ArchX64}}
	}

	rows := []nodeRow{
		host("a-old-docker", config.ProviderDocker, DockerVerifiedWireVersion-1),
		host("a-old-firecracker", config.ProviderFirecracker, DockerVerifiedWireVersion-1),
		host("b-new-docker", config.ProviderDocker, DockerVerifiedWireVersion),
	}

	var got []string
	for _, n := range a.eligibleFrom(rows, mixed, 0) {
		got = append(got, n.name)
	}

	if want := []string{"a-old-firecracker", "b-new-docker"}; !slices.Equal(got, want) {
		t.Fatalf("a mixed tier is eligible on %v, want %v", got, want)
	}
}
