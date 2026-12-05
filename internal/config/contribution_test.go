package config

import (
	"strings"
	"testing"
)

// WHAT A NODE OFFERS IS A DECISION, not a measurement, and this is where the two
// meet: the machine's hardware is the default and the machine's own config
// overrides it, field by field.
//
// Field by field matters. A host that sets max_memory to hold back RAM for a
// database has said nothing about its cores, and reading that as "0 vCPU" would
// register a node nothing can ever be placed on.
func TestAContributionPrefersWhatTheNodeSaid(t *testing.T) {
	t.Parallel()

	const (
		detVCPU = 128
		detMem  = 512 * GiB
	)

	for _, tc := range []struct {
		name       string
		node       NodeConfig
		wantVCPU   int
		wantMemory ByteSize
	}{
		{
			name:     "silent, so the machine answers",
			node:     NodeConfig{Provider: ProviderFirecracker},
			wantVCPU: detVCPU, wantMemory: detMem,
		},
		{
			name:     "both stated",
			node:     NodeConfig{Provider: ProviderFirecracker, MaxVCPU: 120, MaxMemory: 480 * GiB},
			wantVCPU: 120, wantMemory: 480 * GiB,
		},
		{
			// Holding back memory says nothing about cores.
			name:     "only memory stated",
			node:     NodeConfig{Provider: ProviderFirecracker, MaxMemory: 480 * GiB},
			wantVCPU: detVCPU, wantMemory: 480 * GiB,
		},
		{
			name:     "only vcpu stated",
			node:     NodeConfig{Provider: ProviderFirecracker, MaxVCPU: 120},
			wantVCPU: 120, wantMemory: detMem,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tc.node.Contribution(detVCPU, detMem)

			if got.VCPU != tc.wantVCPU {
				t.Errorf("vcpu = %d, want %d", got.VCPU, tc.wantVCPU)
			}

			if got.Memory != tc.wantMemory {
				t.Errorf("memory = %s, want %s", got.Memory, tc.wantMemory)
			}

			if len(got.Warnings) != 0 {
				t.Errorf("an ordinary contribution warned: %v", got.Warnings)
			}
		})
	}
}

// OVERCOMMITTING IS ALLOWED AND SAID OUT LOUD.
//
// An operator may know something billet does not — that the workload is
// IO-bound, or that this host is deliberately oversubscribed — so a number above
// the hardware is a decision billet has no standing to refuse. It is also the
// exact shape of a typo, and the cost of the typo is a node that accepts work it
// cannot run, which surfaces as jobs failing on one machine rather than as
// anything pointing at the config. So it is permitted, and it is reported.
func TestAContributionAboveTheHardwareIsAllowedAndWarned(t *testing.T) {
	t.Parallel()

	const (
		detVCPU = 8
		detMem  = 16 * GiB
	)

	for _, tc := range []struct {
		name string
		node NodeConfig
		want string
	}{
		{
			name: "more cores than exist",
			node: NodeConfig{Provider: ProviderDocker, MaxVCPU: 64},
			want: "max_vcpu",
		},
		{
			name: "more memory than exists",
			node: NodeConfig{Provider: ProviderDocker, MaxMemory: 64 * GiB},
			want: "max_memory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tc.node.Contribution(detVCPU, detMem)

			if len(got.Warnings) == 0 {
				t.Fatalf("contributing more than the machine has did not warn: %+v", got)
			}

			if !strings.Contains(strings.Join(got.Warnings, " "), tc.want) {
				t.Errorf("the warning does not name the field: %v", got.Warnings)
			}
		})
	}
}

// Equal to the hardware is not over it, and warning there would train an
// operator to ignore the warning that matters.
func TestAContributionEqualToTheHardwareIsSilent(t *testing.T) {
	t.Parallel()

	n := NodeConfig{Provider: ProviderDocker, MaxVCPU: 8, MaxMemory: 16 * GiB}

	got := n.Contribution(8, 16*GiB)

	if len(got.Warnings) != 0 {
		t.Errorf("contributing exactly what the machine has warned: %v", got.Warnings)
	}
}

// AN ORCHESTRATOR'S OWN HARDWARE IS NOT ITS CONTRIBUTION, AND COMPARING THEM IS
// NOISE.
//
// An ec2 node holds credentials and calls an API; the compute appears somewhere
// else. So the box it runs on — plausibly the smallest instance that will hold
// the process — has no relationship to what the node can offer, and the
// overcommit warning fires on every single boot of a correctly configured
// deployment. That is worse than useless: this exact warning is the one that
// matters on a bare-metal host, and an operator who sees it every morning on the
// cloud node stops reading it on the EPYC box.
//
// The numbers themselves are unaffected — what the node declared is still what it
// contributes. Only the comparison against local hardware is dropped, because
// there is nothing local to compare against.
func TestACloudNodeIsNotComparedAgainstTheMachineItRunsOn(t *testing.T) {
	t.Parallel()

	// A t4g.nano's worth of orchestrator, buying a fleet.
	const (
		detVCPU = 2
		detMem  = 512 * MiB
	)

	n := NodeConfig{Provider: ProviderEC2, MaxVCPU: 512, MaxMemory: 2048 * GiB}

	got := n.Contribution(detVCPU, detMem)

	if len(got.Warnings) != 0 {
		t.Errorf("a cloud node was warned about the hardware of the machine orchestrating "+
			"it: %v", got.Warnings)
	}

	// The declaration still governs, which is the half that must not change.
	if got.VCPU != 512 {
		t.Errorf("vcpu = %d, want the declared 512", got.VCPU)
	}

	if got.Memory != 2048*GiB {
		t.Errorf("memory = %s, want the declared 2048GiB", got.Memory)
	}
}

// A BACKEND THAT RUNS WORK HERE IS STILL MEASURED AGAINST HERE.
//
// The companion to the test above, and the reason the rule is keyed on the
// backend rather than applied everywhere: silencing the comparison for a host
// backend would remove the warning from the only place it means anything.
func TestEveryHostBackendIsStillComparedAgainstItsMachine(t *testing.T) {
	t.Parallel()

	for _, p := range []ProviderKind{ProviderDocker, ProviderFirecracker, ProviderTart} {
		t.Run(string(p), func(t *testing.T) {
			t.Parallel()

			n := NodeConfig{Provider: p, MaxVCPU: 64}

			got := n.Contribution(8, 16*GiB)

			if len(got.Warnings) == 0 {
				t.Errorf("%s runs work on this machine, so contributing 64 of its 8 cores "+
					"should have been reported", p)
			}
		})
	}
}

// THE RESERVE COMES OFF WHAT THE NODE WOULD OTHERWISE OFFER (#755): the machine,
// or max_memory where it is stated, and never the vCPU.
func TestAReserveComesOffWhatTheNodeWouldOffer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		node         NodeConfig
		wantMemory   ByteSize
		wantReserved ByteSize
	}{
		{
			name:       "off the machine",
			node:       NodeConfig{Provider: ProviderFirecracker, ReserveMemory: 69 * GiB},
			wantMemory: 443 * GiB, wantReserved: 69 * GiB,
		},
		{
			name:       "off a stated max_memory",
			node:       NodeConfig{Provider: ProviderFirecracker, MaxMemory: 480 * GiB, ReserveMemory: 50 * GiB},
			wantMemory: 430 * GiB, wantReserved: 50 * GiB,
		},
		{
			// Never negative: the node refuses this at startup (Offered).
			name:       "all of it",
			node:       NodeConfig{Provider: ProviderFirecracker, ReserveMemory: 600 * GiB},
			wantMemory: 0, wantReserved: 512 * GiB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := tc.node.Contribution(128, 512*GiB)

			if got.Memory != tc.wantMemory || got.Reserved != tc.wantReserved {
				t.Fatalf("memory %s, reserved %s; want %s and %s", got.Memory, got.Reserved,
					tc.wantMemory, tc.wantReserved)
			}

			if got.VCPU != 128 {
				t.Errorf("vcpu = %d: a memory reserve said nothing about cores", got.VCPU)
			}

			if got.DetectedMemory != 512*GiB {
				t.Errorf("detected = %s, want the machine's 512GiB", got.DetectedMemory)
			}
		})
	}
}

// A RESERVE THAT LEAVES NOTHING IS REFUSED, and one that leaves something is not:
// a node registered with no memory looks healthy and can never be given work.
func TestAReserveThatLeavesNothingIsRefused(t *testing.T) {
	t.Parallel()

	all := (&NodeConfig{Provider: ProviderFirecracker, ReserveMemory: 16 * GiB}).Contribution(8, 16*GiB)
	if err := all.Offered(); err == nil || !strings.Contains(err.Error(), "node.reserve_memory holds back 16GiB") {
		t.Fatalf("Offered = %v, want the reserve refused by its size", err)
	}

	some := (&NodeConfig{Provider: ProviderFirecracker, ReserveMemory: 4 * GiB}).Contribution(8, 16*GiB)
	if err := some.Offered(); err != nil {
		t.Fatalf("Offered = %v for a reserve that leaves 12GiB", err)
	}

	// No reserve and nothing detected is a cloud node's contribution, not this.
	if err := (&NodeConfig{Provider: ProviderEC2, MaxMemory: 64 * GiB}).Contribution(0, 0).Offered(); err != nil {
		t.Fatalf("Offered = %v with no reserve at all", err)
	}
}

// THE TYPO WARNING READS WHAT WAS DECLARED. max_memory above the machine is the
// operator's own number, and a reserve that brings the offer under the machine does
// not unsay it.
func TestAReserveDoesNotHideAnOvercommittedMaxMemory(t *testing.T) {
	t.Parallel()

	got := (&NodeConfig{Provider: ProviderFirecracker, MaxMemory: 600 * GiB, ReserveMemory: 200 * GiB}).
		Contribution(128, 512*GiB)

	if got.Memory != 400*GiB {
		t.Fatalf("memory = %s, want 600GiB less 200GiB", got.Memory)
	}

	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "node.max_memory is 600GiB but this machine has 512GiB") {
		t.Fatalf("warnings = %q, want max_memory's own overcommit named", got.Warnings)
	}
}

// A CLOUD NODE HAS NO HOST MEMORY TO HOLD BACK: the reserve is left out of its
// offer, and config validation refuses it outright.
func TestAReserveIsNoPartOfACloudNodesOffer(t *testing.T) {
	t.Parallel()

	got := (&NodeConfig{Provider: ProviderEC2, MaxMemory: 64 * GiB, ReserveMemory: 8 * GiB}).Contribution(0, 0)
	if got.Memory != 64*GiB || got.Reserved != 0 {
		t.Fatalf("memory %s, reserved %s; want all 64GiB and nothing reserved", got.Memory, got.Reserved)
	}
}

// A NESTED HOST'S OWN SHARE COMES OFF WHAT IT DETECTED, and never off what the operator
// wrote: a max_vcpu or max_memory is their decision about this host. reserve_memory
// still comes off beside it, and a docker node is not a Firecracker host.
func TestAHostTypesReserveComesOffWhatTheNodeDetected(t *testing.T) {
	t.Parallel()
	host := HostType{Name: "m8i.xlarge", VCPU: 4, Memory: 16 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 5 * GiB}
	for name, c := range map[string]struct {
		node       NodeConfig
		vcpu       int
		memory     ByteSize
		hostVCPU   int
		hostMemory ByteSize
	}{
		"detected":                 {NodeConfig{Provider: ProviderFirecracker}, 3, 11 * GiB, 1, 5 * GiB},
		"max_vcpu written":         {NodeConfig{Provider: ProviderFirecracker, MaxVCPU: 4}, 4, 11 * GiB, 0, 5 * GiB},
		"max_memory written":       {NodeConfig{Provider: ProviderFirecracker, MaxMemory: 12 * GiB}, 3, 12 * GiB, 1, 0},
		"reserve_memory beside it": {NodeConfig{Provider: ProviderFirecracker, ReserveMemory: GiB}, 3, 10 * GiB, 1, 5 * GiB},
		"docker":                   {NodeConfig{Provider: ProviderDocker}, 4, 16 * GiB, 0, 0},
	} {
		got := c.node.ContributionOn(4, 16*GiB, host)
		if got.VCPU != c.vcpu || got.Memory != c.memory || got.HostVCPU != c.hostVCPU || got.HostMemory != c.hostMemory {
			t.Errorf("%s: offers %d vCPU and %s, host held %d and %s; want %d, %s, %d, %s", name, got.VCPU, got.Memory,
				got.HostVCPU, got.HostMemory, c.vcpu, c.memory, c.hostVCPU, c.hostMemory)
		}
		if (got.HostVCPU > 0 || got.HostMemory > 0) != (got.HostType == host.Name) {
			t.Errorf("%s: names host type %q beside a reserve of %d and %s", name, got.HostType, got.HostVCPU,
				got.HostMemory)
		}
	}
}

// A HOST WHOSE OWN SHARE LEAVES ITS GUESTS NOTHING IS REFUSED, naming the type and its
// share, rather than registering a node no tier can place on.
func TestAHostTypesReserveThatLeavesNothingIsRefused(t *testing.T) {
	t.Parallel()
	host := HostType{Name: "m8i.large", VCPU: 2, Memory: 8 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 2, ReserveMemory: 5 * GiB}
	node := NodeConfig{Provider: ProviderFirecracker}
	err := node.ContributionOn(2, 8*GiB, host).Offered()
	if err == nil || !strings.Contains(err.Error(), "m8i.large") {
		t.Fatalf("offered = %v, want a refusal naming the type", err)
	}
	// MEMORY ALONE LEFT AT NOTHING is refused too, though a vCPU is left.
	memoryOnly := host
	memoryOnly.ReserveVCPU, memoryOnly.ReserveMemory = 1, 8*GiB
	if err := node.ContributionOn(2, 8*GiB, memoryOnly).Offered(); err == nil || !strings.Contains(err.Error(), "m8i.large") {
		t.Fatalf("a host whose share leaves its guests no memory: %v, want a refusal naming the type", err)
	}
	roomy := HostType{Name: "m8i.xlarge", VCPU: 4, Memory: 16 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 5 * GiB}
	if err := node.ContributionOn(4, 16*GiB, roomy).Offered(); err != nil {
		t.Fatalf("a host with room left is refused: %v", err)
	}
}

// THE SHARE IS COUNTED FROM THE TYPE'S OWN SIZE, never taken off what the kernel reports:
// a kernel reports less memory than its type has, the measured share already holds that
// part, and taking the share off the report would hold it back twice and disagree with
// what the pool sizes a host of this type at.
func TestAHostTypesShareIsCountedFromTheTypesSize(t *testing.T) {
	t.Parallel()
	host := HostType{Name: "m8i.xlarge", VCPU: 4, Memory: 16 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 5 * GiB}
	got := (&NodeConfig{Provider: ProviderFirecracker}).ContributionOn(4, 15*GiB+300*MiB, host)
	vcpu, memory := host.Offers()
	if got.VCPU != vcpu || got.Memory != memory {
		t.Fatalf("offers %d vCPU and %s on a kernel reporting 15.3GiB; want the type's offer, %d and %s",
			got.VCPU, got.Memory, vcpu, memory)
	}
	if got.HostMemory != 15*GiB+300*MiB-memory || got.DetectedMemory != 15*GiB+300*MiB {
		t.Fatalf("held back %s of a detected %s", got.HostMemory, got.DetectedMemory)
	}
	// A HOST SMALLER THAN ITS TYPE'S OFFER (a kernel that reported less again) offers
	// what it has: the offer is a ceiling, never a floor.
	if got := (&NodeConfig{Provider: ProviderFirecracker}).ContributionOn(2, 9*GiB, host); got.VCPU != 2 || got.Memory != 9*GiB {
		t.Fatalf("a host reporting less than its offer offers %d and %s, want 2 and 9GiB", got.VCPU, got.Memory)
	}
}
