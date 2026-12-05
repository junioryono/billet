package config

import (
	"slices"
	"strings"
)

// HostTypesRecord is where every HostType's measurements are written down, with its
// date: a type is accepted only on a probe this record holds.
const HostTypesRecord = "docs/reference/records/bare-metal-hosts.md"

// HostType is an EC2 instance type billet has measured as a Firecracker host.
type HostType struct {
	// Name is the instance type, exactly as EC2 spells it.
	Name string
	// Arch is its architecture, as DescribeInstanceTypes names it.
	Arch Arch
	// VCPU and Memory are what EC2 says the type has.
	VCPU   int
	Memory ByteSize
	// Nested is a virtual type whose guests run under nested virtualisation, which
	// EC2 gives an instance only when its launch asks for it
	// (CpuOptions.NestedVirtualization). False for a .metal type.
	Nested bool
	// Probed is the day (YYYY-MM-DD) a probe on this exact type proved Firecracker
	// runs there: /dev/kvm opened, a guest booted, and a snapshot taken and restored.
	// Empty for a .metal type listed for its size alone.
	Probed string
	// ReserveVCPU and ReserveMemory are what the host itself was measured to hold with
	// a guest running (its kernel, its single-OSD Ceph, the node), which a node on a
	// nested type holds back from what it offers and the pool's sizing takes off.
	ReserveVCPU   int
	ReserveMemory ByteSize
}

// Offers is what a node on this type offers its guests: its size less its reserve.
func (h HostType) Offers() (int, ByteSize) {
	return max(h.VCPU-h.ReserveVCPU, 0), max(h.Memory-h.ReserveMemory, 0)
}

// hostTypes is every type measured, each from a dated probe in HostTypesRecord, which
// TestEveryProbedTypeIsRecorded holds this table to.
//
// A NESTED TYPE IS ACCEPTED BY ITS EXACT NAME, never by its family: a size nobody
// booted a guest on is one whose memory, its EBS attachments and its host's own share
// of it are guesses.
var hostTypes = []HostType{
	// Listed for their size, so the pool can say whether one can hold a tier's shape;
	// a .metal type is accepted by its name, as before nested types were.
	{Name: "z1d.metal", Arch: ArchX64, VCPU: 48, Memory: 384 * GiB},
	{Name: "c7i.metal-24xl", Arch: ArchX64, VCPU: 96, Memory: 192 * GiB},
	{Name: "c7g.metal", Arch: ArchARM64, VCPU: 64, Memory: 128 * GiB},
	{Name: "m7gd.metal", Arch: ArchARM64, VCPU: 64, Memory: 256 * GiB},
	{Name: "m8i.metal-48xl", Arch: ArchX64, VCPU: 192, Memory: 768 * GiB},
	{Name: "m8id.metal-48xl", Arch: ArchX64, VCPU: 192, Memory: 768 * GiB},

	// NESTED, each from its probe (KVM, a guest booted, a snapshot taken and restored)
	// and its host's share measured with a guest running: its single-OSD Ceph (the OSD
	// held at 4 GiB), Ceph's managers, the node and the kernel's own, and the part of the
	// type's memory the kernel never reports.
	{Name: "m8i.xlarge", Arch: ArchX64, VCPU: 4, Memory: 16 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 6 * GiB},
	{Name: "m8id.xlarge", Arch: ArchX64, VCPU: 4, Memory: 16 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 6 * GiB},
	{Name: "m8id.4xlarge", Arch: ArchX64, VCPU: 16, Memory: 64 * GiB, Nested: true, Probed: "2026-12-05",
		ReserveVCPU: 1, ReserveMemory: 9 * GiB},
}

// KnownHostType is the measured type of that name, and whether there is one.
func KnownHostType(name string) (HostType, bool) {
	i := slices.IndexFunc(hostTypes, func(h HostType) bool { return h.Name == name })
	if i < 0 {
		return HostType{}, false
	}

	return hostTypes[i], true
}

// ProbedNestedType is the nested type of that name a dated probe proved Firecracker
// runs on, and whether there is one.
func ProbedNestedType(name string) (HostType, bool) {
	h, ok := KnownHostType(name)
	if !ok || !h.Nested || h.Probed == "" {
		return HostType{}, false
	}

	return h, true
}

// ProbedNestedTypes is every nested type a dated probe proved Firecracker runs on.
func ProbedNestedTypes() []HostType {
	var out []HostType
	for _, h := range hostTypes {
		if h.Nested && h.Probed != "" {
			out = append(out, h)
		}
	}

	return out
}

// MetalType is whether an EC2 instance type is bare metal: every such type names it
// (`m7gd.metal`, `c7i.metal-24xl`), and only such a type has KVM without asking for it.
func MetalType(name string) bool { return strings.Contains(name, ".metal") }
