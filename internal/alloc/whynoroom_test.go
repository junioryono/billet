package alloc

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// whyNoRoom asserts the read succeeded before returning the refusal.
func whyNoRoom(t *testing.T, a *Allocator, tier string) RoomRefusal {
	t.Helper()

	r, err := a.WhyNoRoom(t.Context(), tier)
	if err != nil {
		t.Fatalf("WhyNoRoom(%s): %v", tier, err)
	}

	return r
}

// A REFUSAL NAMES EVERY LIMIT THAT BINDS, AND ONLY THOSE (#248). Each case
// below is one limit, with the others left room, so a reason that named the
// wrong one, or named one that does not bind, is what fails.
func TestWhyNoRoomNamesTheLimitThatBinds(t *testing.T) {
	t.Run("hosts", func(t *testing.T) {
		pinned := tier("pinned", 8, 16*config.GiB)
		pinned.Node = "small-host"
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{pinned})
		mustRegister(t, a, NodeRegistration{
			Name: "small-host", Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
		})

		if got := whyNoRoom(t, a, "pinned"); got.Binds() {
			t.Fatalf("an empty host reports %+v; this case cannot tell a full host from an empty one", got)
		}

		reserve(t, a, "pinned")

		got := whyNoRoom(t, a, "pinned")
		if !slices.Equal(got.HostsFull, []string{"small-host"}) || got.CeilingBound || got.AtCap != 0 ||
			got.Sealed || got.NoHost {
			t.Errorf("a full host reports %+v, want only its host named", got)
		}

		if !strings.Contains(got.String(), "no room on its hosts (small-host)") {
			t.Errorf("the reason %q does not name the full host", got)
		}
	})

	t.Run("ceiling", func(t *testing.T) {
		a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 128 * config.GiB},
			[]config.Tier{tier("work", 4, 8*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "host", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		reserve(t, a, "work")
		reserve(t, a, "work")

		got := whyNoRoom(t, a, "work")
		if !got.CeilingBound || len(got.HostsFull) != 0 {
			t.Errorf("a spent ceiling over a roomy host reports %+v, want the ceiling and not the host", got)
		}

		if !strings.Contains(got.String(), "deployment ceiling") {
			t.Errorf("the reason %q does not name the ceiling", got)
		}
	})

	t.Run("cap", func(t *testing.T) {
		capped := tier("capped", 4, 8*config.GiB)
		capped.MaxConcurrent = 1
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{capped})
		mustRegister(t, a, NodeRegistration{
			Name: "host", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		reserve(t, a, "capped")

		got := whyNoRoom(t, a, "capped")
		if got.AtCap != 1 || got.CeilingBound || len(got.HostsFull) != 0 {
			t.Errorf("a tier at its cap on a roomy fleet reports %+v, want only its cap", got)
		}

		if !strings.Contains(got.String(), "max_concurrent of 1") {
			t.Errorf("the reason %q does not name the cap", got)
		}
	})

	t.Run("share", func(t *testing.T) {
		a := shareAllocator(t)

		reserve(t, a, "repo-16")
		reserve(t, a, "repo-8")

		got := whyNoRoom(t, a, "repo-8")
		if !got.ShareBound || got.CeilingBound || len(got.HostsFull) != 0 {
			t.Errorf("a spent share on a roomy fleet reports %+v, want only the share", got)
		}

		if !strings.Contains(got.String(), "target's share") {
			t.Errorf("the reason %q does not name the share", got)
		}
	})

	// A SPENT POT IS NAMED BESIDE FULL HOSTS OR NONE, because a refusal naming hosts
	// alone reads to a pool as a shortage more hosts would fill (ADR-030).
	t.Run("hosts full and the ceiling spent", func(t *testing.T) {
		a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 128 * config.GiB},
			[]config.Tier{tier("work", 8, 8*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "host", Provider: config.ProviderFirecracker, VCPU: 8, Memory: 128 * config.GiB,
		})

		reserve(t, a, "work")

		got := whyNoRoom(t, a, "work")
		if !slices.Equal(got.HostsFull, []string{"host"}) || !got.CeilingBound || got.ShareBound || got.HostOnly() {
			t.Errorf("a full host under a spent ceiling reports %+v, want both named and no host shortage", got)
		}
	})

	t.Run("no host and the ceiling spent", func(t *testing.T) {
		pinned := tier("pinned", 4, 8*config.GiB)
		pinned.Node = "gone"
		a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 128 * config.GiB},
			[]config.Tier{pinned, tier("half", 4, 120*config.GiB), tier("other", 1, 1*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "here", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		if got := whyNoRoom(t, a, "pinned"); !got.NoHost || got.CeilingBound || !got.HostOnly() {
			t.Fatalf("no host under a roomy ceiling reports %+v, want no host alone", got)
		}

		// ROOM FOR EXACTLY ONE MORE on both axes (4 vCPU and 8 GiB left) is room.
		reserve(t, a, "half")

		if got := whyNoRoom(t, a, "pinned"); !got.NoHost || got.CeilingBound || !got.HostOnly() {
			t.Fatalf("no host under a ceiling with room for exactly one reports %+v, want no host alone", got)
		}

		reserve(t, a, "other")

		if got := whyNoRoom(t, a, "pinned"); !got.NoHost || !got.CeilingBound || got.HostOnly() {
			t.Errorf("no host under a spent ceiling reports %+v, want both named and no host shortage", got)
		}
	})

	t.Run("no host and the share spent", func(t *testing.T) {
		pinned := targetTier("repo-8", "repo", 8, 16*config.GiB)
		pinned.Node = "gone"
		a := newBareAllocator(t, Limits{
			MaxVCPU: 64, MaxMemory: 256 * config.GiB,
			Shares: map[string]config.TargetShare{"repo": {VCPU: 16}},
		}, []config.Tier{pinned, targetTier("repo-16", "repo", 16, 32*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "here", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 256 * config.GiB,
		})

		reserve(t, a, "repo-16")

		if got := whyNoRoom(t, a, "repo-8"); !got.NoHost || !got.ShareBound || got.CeilingBound || got.HostOnly() {
			t.Errorf("no host under a spent share reports %+v, want both named and no host shortage", got)
		}
	})

	t.Run("hosts full and the ceiling's memory spent", func(t *testing.T) {
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 16 * config.GiB},
			[]config.Tier{tier("work", 2, 16*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "host", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 128 * config.GiB,
		})

		reserve(t, a, "work")

		got := whyNoRoom(t, a, "work")
		if !slices.Equal(got.HostsFull, []string{"host"}) || !got.CeilingBound || got.HostOnly() {
			t.Errorf("a full host under a ceiling whose memory is spent reports %+v, want both named", got)
		}
	})

	t.Run("no host and the ceiling held by another tier's floor", func(t *testing.T) {
		pinned := tier("pinned", 4, 8*config.GiB)
		pinned.Node = "gone"
		floored := tier("floored", 8, 8*config.GiB)
		floored.Reserved = 1
		a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 128 * config.GiB}, []config.Tier{pinned, floored})
		mustRegister(t, a, NodeRegistration{
			Name: "here", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		if got := whyNoRoom(t, a, "pinned"); !got.NoHost || !got.CeilingBound || got.HostOnly() {
			t.Errorf("no host under a ceiling another tier's floor holds reports %+v, want both named", got)
		}
	})

	t.Run("no host", func(t *testing.T) {
		pinned := tier("pinned", 4, 8*config.GiB)
		pinned.Node = "gone"
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{pinned})
		mustRegister(t, a, NodeRegistration{
			Name: "here", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		if got := whyNoRoom(t, a, "pinned"); !got.NoHost || len(got.HostsFull) != 0 {
			t.Errorf("a tier pinned to a host that is not here reports %+v, want no host", got)
		}
	})

	// A HOST TOO SMALL FOR THE SHAPE IS NO HOST, not a full one: eligibleNodes
	// keeps it as a candidate, and "full" would read as contention that ends.
	t.Run("undersized host", func(t *testing.T) {
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
			[]config.Tier{tier("large", 8, 16*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "small", Provider: config.ProviderFirecracker, VCPU: 4, Memory: 8 * config.GiB,
		})

		if got := whyNoRoom(t, a, "large"); !got.NoHost || len(got.HostsFull) != 0 {
			t.Errorf("an empty host smaller than the shape reports %+v, want no host and none full", got)
		}
	})

	// THE SHARE AND THE CEILING CAN REFUSE TOGETHER what neither refuses
	// alone: one host charges 4 vCPU and 32 GiB, another 8 vCPU and 16 GiB; the
	// share leaves 4 vCPU and bounds no memory, which fits the first, and the
	// ceiling 8 vCPU and 16 GiB, which fits the second. Together they leave 4
	// vCPU and 16 GiB, which fits neither.
	t.Run("budgets together", func(t *testing.T) {
		cloud := targetTier("cloud", "repo", 2, 8*config.GiB)
		cloud.Provider = config.ProviderEC2

		a := newBareAllocator(t, Limits{
			MaxVCPU: 8, MaxMemory: 16 * config.GiB,
			Shares: map[string]config.TargetShare{"repo": {VCPU: 4}},
		}, []config.Tier{cloud})

		mustRegister(t, a, NodeRegistration{
			Name: "wide", Provider: config.ProviderEC2, VCPU: 64, Memory: 256 * config.GiB,
			EC2Shapes: []config.EC2InstanceType{{Type: "memory", VCPU: 4, Memory: 32 * config.GiB}},
		})
		mustRegister(t, a, NodeRegistration{
			Name: "tall", Provider: config.ProviderEC2, VCPU: 64, Memory: 256 * config.GiB,
			EC2Shapes: []config.EC2InstanceType{{Type: "compute", VCPU: 8, Memory: 16 * config.GiB}},
		})

		noHeadroom(t, a, "cloud")

		got := whyNoRoom(t, a, "cloud")
		if got.ShareBound || got.CeilingBound {
			t.Fatalf("one of the two pots refuses alone (%+v); this case cannot show them refusing together", got)
		}

		if !got.Budgets || !strings.Contains(got.String(), "together") {
			t.Errorf("the ceiling and the share together refuse every shape, and the refusal says %+v (%q)", got, got)
		}
	})

	// AND A SHARE THAT FITS ONLY A FULL HOST'S SHAPE IS THE SHARE, not the two
	// pots together: the host selling 4 vCPU is full, the one with room sells
	// 8, the share has 4 left and the ceiling plenty, so raising the ceiling
	// would change nothing.
	t.Run("share on the hosts with room", func(t *testing.T) {
		cloud := targetTier("cloud", "repo", 2, 4*config.GiB)
		cloud.Provider = config.ProviderEC2

		a := newBareAllocator(t, Limits{
			MaxVCPU: 64, MaxMemory: 256 * config.GiB,
			Shares: map[string]config.TargetShare{"repo": {VCPU: 8}},
		}, []config.Tier{cloud})

		// The small-shape host alone first, so the first lease fills it.
		mustRegister(t, a, NodeRegistration{
			Name: "small-shape", Provider: config.ProviderEC2, VCPU: 4, Memory: 8 * config.GiB,
			EC2Shapes: []config.EC2InstanceType{{Type: "four", VCPU: 4, Memory: 8 * config.GiB}},
		})

		if lease := reserve(t, a, "cloud"); lease.VCPU != 4 {
			t.Fatalf("the first lease was charged %d vCPU, want the full host's 4 vCPU shape", lease.VCPU)
		}

		mustRegister(t, a, NodeRegistration{
			Name: "big-shape", Provider: config.ProviderEC2, VCPU: 64, Memory: 256 * config.GiB,
			EC2Shapes: []config.EC2InstanceType{{Type: "eight", VCPU: 8, Memory: 16 * config.GiB}},
		})

		noHeadroom(t, a, "cloud")

		got := whyNoRoom(t, a, "cloud")
		if !got.ShareBound || got.CeilingBound || got.Budgets || len(got.HostsFull) != 0 {
			t.Errorf("a share that fits only the full host's shape reports %+v, want the share alone", got)
		}
	})

	t.Run("sealed", func(t *testing.T) {
		a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
			[]config.Tier{tier("work", 4, 8*config.GiB)})
		mustRegister(t, a, NodeRegistration{
			Name: "host", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		})

		if got := whyNoRoom(t, a, "work"); got.Sealed {
			t.Fatalf("an open deployment reports %+v", got)
		}

		if _, err := a.db.Seal(t.Context(), state.SealRequest{
			Provenance: state.ProvenanceOperator, Reason: "maintenance", Actor: "ops@example.com",
		}); err != nil {
			t.Fatalf("Seal: %v", err)
		}

		got := whyNoRoom(t, a, "work")
		if !got.Sealed || !strings.Contains(got.String(), "admission is sealed") {
			t.Errorf("a sealed deployment reports %+v (%q), want the seal named", got, got)
		}
	})
}

// HOSTS, AND NOTHING ELSE: a refusal is a host shortage only when no live host can place
// the shape, or those that can are full, and no seal, cap, share, ceiling or budget binds
// too, because more hosts would not buy a tier held by any of those (ADR-030).
func TestHostOnlyIsHostsAndNothingElse(t *testing.T) {
	t.Parallel()
	full := []string{"h1"}
	for name, c := range map[string]struct {
		r    RoomRefusal
		want bool
	}{
		"no host":           {RoomRefusal{NoHost: true}, true},
		"hosts full":        {RoomRefusal{HostsFull: full}, true},
		"nothing binds":     {RoomRefusal{}, false},
		"sealed":            {RoomRefusal{HostsFull: full, Sealed: true}, false},
		"at its cap":        {RoomRefusal{HostsFull: full, AtCap: 2}, false},
		"its share":         {RoomRefusal{HostsFull: full, ShareBound: true}, false},
		"the ceiling":       {RoomRefusal{HostsFull: full, CeilingBound: true}, false},
		"the budgets":       {RoomRefusal{HostsFull: full, Budgets: true}, false},
		"no host and a cap": {RoomRefusal{NoHost: true, AtCap: 1}, false},
		"a cap alone":       {RoomRefusal{AtCap: 1}, false},
	} {
		if got := c.r.HostOnly(); got != c.want {
			t.Errorf("%s: HostOnly = %t, want %t", name, got, c.want)
		}
	}
}

// A HOST OF THE DEPLOYMENT'S OWN DRAINING ALONE IS A SHORTAGE THE POOL GROWS FOR
// (#1030): its process refuses new work while it finishes what it holds, so a tier it
// served has no live host that can place it, and only hosts are to blame. The same tier
// behind a deployment-wide seal is not, because more hosts would not buy it.
func TestAnOwnHostDrainingAloneIsAHostShortage(t *testing.T) {
	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("work", 4, 8*config.GiB)})
	_, epoch := mustRegister(t, a, NodeRegistration{
		Name: "own-host", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 128 * config.GiB,
		Incarnation: "process-1",
	})

	if got := whyNoRoom(t, a, "work"); got.Binds() {
		t.Fatalf("a live host reports %+v before its drain", got)
	}

	if err := a.NodeDraining(t.Context(), "own-host", epoch, "process-1"); err != nil {
		t.Fatalf("NodeDraining: %v", err)
	}

	got := whyNoRoom(t, a, "work")
	if !got.NoHost || !got.HostOnly() {
		t.Fatalf("the deployment's only host draining reports %+v, want no host and hosts alone to blame", got)
	}

	if _, err := a.db.Seal(t.Context(), state.SealRequest{
		Provenance: state.ProvenanceOperator, Reason: "maintenance", Actor: "ops@example.com",
	}); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	if got := whyNoRoom(t, a, "work"); got.HostOnly() {
		t.Fatalf("a sealed deployment reports %+v as hosts alone to blame", got)
	}
}
