package config

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
)

// FirecrackerConfig configures the microVM backend, on a host with /dev/kvm.
type FirecrackerConfig struct {
	// BinaryPath and JailerPath locate the firecracker and jailer binaries.
	//
	// BinaryPath IS NOT ONLY AN EXECUTABLE. The jailer names its chroot after this
	// file AFTER RESOLVING SYMLINKS, so it also decides the directory billet
	// enumerates to find out what is running here — see the firecracker provider's
	// jail type, where getting it wrong reads as an empty inventory.
	BinaryPath string `yaml:"binary_path,omitempty"`
	JailerPath string `yaml:"jailer_path,omitempty"`
	// KernelImage is the uncompressed guest kernel. It must be built with
	// everything Docker needs; validate with moby's contrib/check-config.sh
	// rather than a hand-maintained list.
	KernelImage string `yaml:"kernel_image"`

	// KernelDir is where `billet images pull` keeps the kernels it fetches.
	//
	// SEPARATE FROM KernelImage BECAUSE THEY ANSWER DIFFERENT QUESTIONS. KernelImage
	// is the fallback for a generation that records no kernel of its own — a
	// hand-built image, whose builder installs none. This is where a PAIRED kernel is
	// looked up, and a generation that names one boots that one instead: the two are
	// published together and a mismatch fails inside somebody's job rather than at
	// launch.
	//
	// Empty means the default, which is where a pull puts them.
	KernelDir string `yaml:"kernel_dir,omitempty"`
	// ChrootBase is where the jailer builds each microVM's chroot. It defaults to
	// the jailer's own default, and it must be on local storage with room for a
	// hard link to the guest kernel per running job.
	ChrootBase string `yaml:"chroot_base,omitempty"`
	// JailUIDMin and JailUIDCount are the range of uids microVMs run as, ONE PER
	// GUEST.
	//
	// NOT ONE ACCOUNT FOR ALL OF THEM. The jailer drops each VMM to a uid, and a
	// shared one means every VMM on the host is the same user to the kernel — so a
	// VMM that escapes its chroot can reach every other jail's files, signal every
	// other VMM, and open every other guest's root disk. The chroot is what
	// separates them while it holds; a uid of its own is what separates them when
	// it does not.
	//
	// THEY ARE NUMBERS, NOT ACCOUNTS, and deliberately: an account a person could
	// log in as is a bigger thing than an integer the kernel uses to keep two
	// processes apart, and creating one per job is a deployment step per job. The
	// default range is far above anything a distribution allocates.
	JailUIDMin   int `yaml:"jail_uid_min,omitempty"`
	JailUIDCount int `yaml:"jail_uid_count,omitempty"`
	// Bridge is the host bridge trusted guests attach to.
	Bridge string `yaml:"bridge"`
	// UntrustedBridge is the bridge fork pull-request guests attach to, and its
	// ABSENCE is what refuses them.
	//
	// A microVM is a real isolation boundary, which is why this backend can run
	// code billet cannot vouch for at all — but that boundary is the KERNEL, not
	// the network. A guest on the ordinary bridge reaches whatever that bridge
	// reaches, which on a machine that also holds the Ceph cluster and the
	// control-plane database is everything that matters. So untrusted work runs
	// only once its network has been described separately, rather than defaulting
	// onto the trusted bridge because nobody said otherwise. This is the same rule,
	// and the same reasoning, as node.ec2.untrusted_security_group_ids.
	UntrustedBridge string `yaml:"untrusted_bridge,omitempty"`
	// ImageVerifyPort is the host port a verification guest reports to. It is
	// fixed so host policy can admit exactly this service instead of opening an
	// arbitrary high port to every guest. Only one verification runs per host,
	// enforced by the verification lock.
	ImageVerifyPort int `yaml:"image_verify_port,omitempty"`
	// CPUPlacement pins each microVM's vCPUs to host cpus when it fits:
	// CPUPlacementCompact, CPUPlacementSpread or CPUPlacementPacked. Empty, the
	// default, lets every guest run on every cpu, as it always has.
	CPUPlacement string `yaml:"cpu_placement,omitempty"`
	// WorkspaceNetwork is the IPv4 range each workspace's veth takes a /30 of, by
	// the index of its guest device: the host's end and the end inside the
	// workspace's own network namespace (ADR-017, #510). Empty, the default, refuses
	// every workspace on this node.
	//
	// NO DEFAULT, because every range a default could name is somebody's: the
	// private ranges hold the deployment's own networks, and the shared address
	// space holds the overlays (a mesh, a tailnet) a node is reached on. A range
	// that overlaps an address the host holds is refused when the provider starts.
	WorkspaceNetwork string `yaml:"workspace_network,omitempty"`

	// FreePageReporting attaches a balloon device to every guest this node boots,
	// left deflated, with the guest's free page reporting on, so memory a guest frees
	// is given back to the host rather than staying resident until the VMM ends
	// (#753). Off by default until its cost to a job is measured. It needs
	// Firecracker v1.14 or later, which the node proves at its start; a guest
	// restored from a golden captured without the device has none, since a restore
	// takes its devices from the snapshot. Nothing billet decides reads the device:
	// the guest's driver is the guest's, and the host's own reading is what counts.
	FreePageReporting bool `yaml:"free_page_reporting,omitempty"`

	// RootPool puts the node's root disks on a dm-thin pool it owns, on a drive of
	// its own, instead of RBD clones in the cache pool (ADR-033). Absent, the
	// default, a root disk is an RBD clone as it always was.
	RootPool *RootPoolConfig `yaml:"root_pool,omitempty"`

	// WorkspaceVolume is the size a workspace's checkout volume is created at on its
	// first launch (ADR-017, #976), in the site's Ceph cache pool; a volume that exists
	// keeps the size it has. Zero is DefaultWorkspaceVolume.
	WorkspaceVolume ByteSize `yaml:"workspace_volume,omitempty"`
}

// DefaultWorkspaceVolume is the checkout volume a workspace gets when the node names
// none: room for a large repository, its dependencies and its build output. RBD
// allocates what is written, so the size is a ceiling, not a charge.
const DefaultWorkspaceVolume ByteSize = 32 << 30

// The bounds of node.firecracker.workspace_volume: below a gibibyte no checkout of
// note fits, and past 16 TiB is a typo, not a workspace.
const (
	minWorkspaceVolume ByteSize = 1 << 30
	maxWorkspaceVolume ByteSize = 16 << 40
)

// RootPoolConfig is a node's thin pool for its guests' root disks.
//
// WHAT MAKES A DRIVE DEDICATED IS PROVED ON THE HOST, never here: validation runs
// on machines that are not the host, so it checks only the shape of what is named,
// and the node's start and `billet check` judge the drive itself (ADR-033).
type RootPoolConfig struct {
	// Metadata and Data are the pool's devices, by a stable path under /dev (a
	// /dev/disk/by-partlabel or by-id name, which survives a renumbering).
	Metadata string `yaml:"metadata"`
	Data     string `yaml:"data"`
	// FillLimitPercent is how full the pool's data or metadata may be before the
	// node makes new root disks in the site's store instead, 1-99; 0 is
	// DefaultRootPoolFillLimit.
	FillLimitPercent int `yaml:"fill_limit_percent,omitempty"`
}

// DefaultRootPoolFillLimit is the fill past which a node makes new root disks in
// the site's store rather than on its root pool: room for the guests already running
// to keep writing, since a full pool fails their writes (ADR-033).
const DefaultRootPoolFillLimit = 85

// The cpu placements a Firecracker node may ask for. COMPACT gives a guest whole
// cores, both SMT siblings, in the lowest last-level-cache group with room, so
// busy guests share as few groups as they can and the rest of the host idles.
// SPREAD gives it one thread per core in the group with the most free cores, so
// guests share neither cores nor, until the host fills, a cache.
//
// PACKED gives a guest one thread per core, like spread, but from the lowest
// group with a free core, like compact: guests share no cores, and fill as few
// groups as they can.
const (
	CPUPlacementCompact = "compact"
	CPUPlacementSpread  = "spread"
	CPUPlacementPacked  = "packed"
)

// DefaultFirecrackerBinary and friends are where the reference host installs
// these, which is also where each project's own instructions put them.
const (
	DefaultFirecrackerBinary = "/usr/local/bin/firecracker"
	DefaultJailerBinary      = "/usr/local/bin/jailer"
	// DefaultKernelDir is where managed kernels are installed and where a
	// generation's recorded kernel name is resolved at launch.
	DefaultKernelDir = "/var/lib/billet/kernels"
	// DefaultChrootBase is the jailer's own default, so billet and a hand-run
	// jailer agree about where a microVM lives.
	DefaultChrootBase = "/srv/jailer"
	// DefaultJailUIDMin is where the per-microVM uid range starts.
	//
	// ABOVE EVERYTHING A DISTRIBUTION USES. Regular accounts stop at 60000 on
	// Debian and Ubuntu, systemd's DynamicUser range is 61184-65519, and the
	// subordinate-uid ranges `useradd` hands out for user namespaces start at
	// 100000 and are allocated 65536 at a time. Starting at 900000 sits clear of
	// the accounts and dynamic users, of the first twelve subordinate ranges (the
	// thirteenth reaches it, so a host with more must move this), and of the 65534
	// `nobody` that a truncated or overflowed value would otherwise land on.
	DefaultJailUIDMin = 900000
	// DefaultJailUIDCount is how many microVMs one host may run at once, as far as
	// uids go. Far above what any machine can hold, so it is a guard rather than a
	// capacity limit — the allocator's budget is the real one.
	DefaultJailUIDCount = 1024
	// DefaultImageVerifyPort is adjacent to the control plane and guest cache
	// ports, and is reserved for the short-lived `billet images verify` listener.
	DefaultImageVerifyPort = 7719
	// MinJailUID is the lowest start billet will accept. Below this a range starts
	// overlapping accounts that belong to somebody, and a microVM would run as a
	// user with a home directory and a login shell.
	MinJailUID = 100000
)

// Normalize fills in the defaults and trims what billet later passes verbatim.
//
// EXPORTED FOR THE SAME REASON CheckFirecracker IS. The provider's constructor is
// exported and cannot assume its configuration came through Load, and a value that
// was trimmed for a CHECK while the caller used the raw one is the exact defect the
// ec2 and ceph blocks each shipped with once.
func (f *FirecrackerConfig) Normalize() {
	if f == nil {
		return
	}

	f.BinaryPath = strings.TrimSpace(f.BinaryPath)
	f.JailerPath = strings.TrimSpace(f.JailerPath)
	f.KernelImage = strings.TrimSpace(f.KernelImage)
	f.KernelDir = strings.TrimSpace(f.KernelDir)
	f.ChrootBase = strings.TrimSpace(f.ChrootBase)
	f.Bridge = strings.TrimSpace(f.Bridge)
	f.UntrustedBridge = strings.TrimSpace(f.UntrustedBridge)
	f.CPUPlacement = strings.TrimSpace(f.CPUPlacement)
	f.WorkspaceNetwork = strings.TrimSpace(f.WorkspaceNetwork)

	for _, d := range []struct {
		into  *string
		value string
	}{
		{&f.BinaryPath, DefaultFirecrackerBinary},
		{&f.JailerPath, DefaultJailerBinary},
		{&f.KernelDir, DefaultKernelDir},
		{&f.ChrootBase, DefaultChrootBase},
	} {
		if *d.into == "" {
			*d.into = d.value
		}
	}

	if f.JailUIDMin == 0 {
		f.JailUIDMin = DefaultJailUIDMin
	}

	if f.JailUIDCount == 0 {
		f.JailUIDCount = DefaultJailUIDCount
	}

	if f.ImageVerifyPort == 0 {
		f.ImageVerifyPort = DefaultImageVerifyPort
	}

	if f.WorkspaceVolume == 0 {
		f.WorkspaceVolume = DefaultWorkspaceVolume
	}

	if f.RootPool != nil {
		f.RootPool.Metadata = strings.TrimSpace(f.RootPool.Metadata)
		f.RootPool.Data = strings.TrimSpace(f.RootPool.Data)

		if f.RootPool.FillLimitPercent == 0 {
			f.RootPool.FillLimitPercent = DefaultRootPoolFillLimit
		}
	}
}

// CheckFirecracker refuses a microVM block billet cannot safely act on.
//
// EXPORTED AND CALLED FROM BOTH SIDES, like CheckCeph and CheckEC2Endpoint: the
// provider's constructor is exported, so a rule enforced only in Load has a second
// entry point that does not enforce it.
//
// It takes a VALUE, so a caller cannot hand it a nil pointer and read the empty
// result as approval.
func CheckFirecracker(f FirecrackerConfig) []error {
	var errs []error

	// EVERY PATH IS ABSOLUTE, because a node is a service whose working directory
	// is whatever started it — the same rule node.ceph.conf_path follows. A relative
	// chroot base resolves against `/` under systemd, so a jail an operator built by
	// hand while testing is not the one billet enumerates in production.
	for _, f := range []struct{ field, value string }{
		{"binary_path", f.BinaryPath},
		{"jailer_path", f.JailerPath},
		{"kernel_image", f.KernelImage},
		{"kernel_dir", f.KernelDir},
		{"chroot_base", f.ChrootBase},
	} {
		switch {
		case f.value == "":
			errs = append(errs, fmt.Errorf("node.firecracker.%s is required", f.field))
		case f.value != strings.TrimSpace(f.value):
			errs = append(errs, fmt.Errorf("node.firecracker.%s %q has leading or trailing "+
				"whitespace; billet passes it to the jailer exactly as written", f.field, f.value))
		case !filepath.IsAbs(f.value):
			errs = append(errs, fmt.Errorf("node.firecracker.%s %q is relative; a node runs as a "+
				"service, whose working directory is not where you wrote this file",
				f.field, f.value))
		}
	}

	errs = append(errs, checkBridge("bridge", f.Bridge, true)...)
	errs = append(errs, checkBridge("untrusted_bridge", f.UntrustedBridge, false)...)

	// THE TWO BRIDGES MUST DIFFER, or the setting that admits untrusted work admits
	// it onto the trusted network — which is the one outcome
	// node.firecracker.untrusted_bridge exists to prevent, reached by a
	// configuration that looks like it took the precaution.
	if f.Bridge != "" && f.Bridge == f.UntrustedBridge {
		errs = append(errs, fmt.Errorf("node.firecracker.bridge and "+
			"node.firecracker.untrusted_bridge are both %q: a fork's pull request would run on "+
			"the same network as everything else, which is what naming a separate bridge is for",
			f.Bridge))
	}

	errs = append(errs, checkJailUIDs(f.JailUIDMin, f.JailUIDCount)...)

	if f.ImageVerifyPort < 1 || f.ImageVerifyPort > 65535 {
		errs = append(errs, fmt.Errorf("node.firecracker.image_verify_port is %d; expected 1-65535",
			f.ImageVerifyPort))
	}

	switch f.CPUPlacement {
	case "", CPUPlacementCompact, CPUPlacementSpread, CPUPlacementPacked:
	default:
		errs = append(errs, fmt.Errorf("node.firecracker.cpu_placement is %q; expected %s, %s or %s, "+
			"or nothing for guests that run on every cpu", f.CPUPlacement, CPUPlacementCompact,
			CPUPlacementSpread, CPUPlacementPacked))
	}

	if f.WorkspaceNetwork != "" {
		if _, err := ParseWorkspaceNetwork(f.WorkspaceNetwork); err != nil {
			errs = append(errs, err)
		}
	}

	if f.RootPool != nil {
		errs = append(errs, checkRootPool(*f.RootPool)...)
	}

	if f.WorkspaceVolume < minWorkspaceVolume || f.WorkspaceVolume > maxWorkspaceVolume {
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_volume is %s; expected %s to %s, or "+
			"nothing for %s", f.WorkspaceVolume, minWorkspaceVolume, maxWorkspaceVolume, DefaultWorkspaceVolume))
	}

	return errs
}

// checkRootPool refuses a root pool whose devices billet could not name to dmsetup
// exactly, or whose fill limit leaves no room.
func checkRootPool(p RootPoolConfig) []error {
	var errs []error

	for _, d := range []struct{ field, value string }{
		{"metadata", p.Metadata},
		{"data", p.Data},
	} {
		switch {
		case d.value == "":
			errs = append(errs, fmt.Errorf("node.firecracker.root_pool.%s is required", d.field))
		case d.value != strings.TrimSpace(d.value) || strings.ContainsAny(d.value, " \t\n"):
			errs = append(errs, fmt.Errorf("node.firecracker.root_pool.%s %q holds whitespace; billet "+
				"writes it into a device-mapper table, whose fields whitespace separates", d.field, d.value))
		case !strings.HasPrefix(d.value, "/dev/") || filepath.Clean(d.value) != d.value:
			errs = append(errs, fmt.Errorf("node.firecracker.root_pool.%s %q is not a device path under "+
				"/dev; name the drive by a stable path such as /dev/disk/by-partlabel/billet-thin-%s",
				d.field, d.value, d.field))
		}
	}

	if p.Metadata != "" && p.Metadata == p.Data {
		errs = append(errs, fmt.Errorf("node.firecracker.root_pool.metadata and .data are both %q; a "+
			"pool's metadata and its data are separate devices", p.Data))
	}

	if p.FillLimitPercent < 1 || p.FillLimitPercent > 99 {
		errs = append(errs, fmt.Errorf("node.firecracker.root_pool.fill_limit_percent is %d; expected "+
			"1-99, so the guests already running keep room to write", p.FillLimitPercent))
	}

	return errs
}

// MaxWorkspaceLinks is how many workspace veths one node can hold: one per guest
// device index, which the firecracker backend allocates below 4096.
const MaxWorkspaceLinks = 4096

// WorkspaceLinkBits is the prefix length of each workspace veth's own subnet: a
// /30 holds the host's end, the namespace's end, and nothing else.
const WorkspaceLinkBits = 30

// minWorkspaceNetworkBits is the narrowest range that holds a /30 for every guest
// device index: 4096 of them are a /18.
const minWorkspaceNetworkBits = WorkspaceLinkBits - 12

// ParseWorkspaceNetwork reads node.firecracker.workspace_network, refusing a range a
// workspace's veth could not be given an address in.
//
// WIDE ENOUGH FOR EVERY DEVICE INDEX, so a workspace never fails at its launch for a
// range that ran out.
func ParseWorkspaceNetwork(value string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("node.firecracker.workspace_network %q is not an address "+
			"range written address/length: %w", value, err)
	}

	addr := prefix.Addr()

	switch {
	case !addr.Is4():
		return netip.Prefix{}, fmt.Errorf("node.firecracker.workspace_network %q is not IPv4; a "+
			"workspace's guest and its veth carry IPv4 only", value)
	case prefix.Masked() != prefix:
		return netip.Prefix{}, fmt.Errorf("node.firecracker.workspace_network %q has host bits set; "+
			"write the range itself, %s", value, prefix.Masked())
	case addr.IsLoopback(), addr.IsLinkLocalUnicast(), addr.IsMulticast(), addr.IsUnspecified():
		return netip.Prefix{}, fmt.Errorf("node.firecracker.workspace_network %q is a loopback, "+
			"link-local, multicast or unspecified range, which the host routes for itself", value)
	case prefix.Bits() > minWorkspaceNetworkBits:
		return netip.Prefix{}, fmt.Errorf("node.firecracker.workspace_network %q holds fewer than "+
			"%d /30s, one per guest device; give it a /%d or a wider range", value, MaxWorkspaceLinks,
			minWorkspaceNetworkBits)
	}

	return prefix, nil
}

// checkJailUIDs refuses a uid range billet will not run microVMs as.
//
// THE FLOOR IS THE POINT. A range that starts low overlaps accounts that belong to
// somebody — root at 0, the distribution's system accounts, the operator's own login
// — and the jailer drops a VMM to whatever number it is given without asking whether
// a person owns it. Running a guest's VMM as an existing user is strictly worse than
// running it as root would be honest about.
func checkJailUIDs(minUID, count int) []error {
	var errs []error

	if minUID < MinJailUID {
		errs = append(errs, fmt.Errorf("node.firecracker.jail_uid_min is %d, and billet will not "+
			"run a microVM as a uid below %d: the jailer drops each vmm to one of these numbers, "+
			"and below that they belong to root, to the distribution's own accounts, or to a "+
			"person", minUID, MinJailUID))
	}

	if count <= 0 {
		errs = append(errs, fmt.Errorf("node.firecracker.jail_uid_count is %d, so no microVM "+
			"could ever be given a uid", count))
	}

	// A RANGE THAT WRAPS IS NOT A RANGE. These are added together to find the end,
	// and a large enough pair overflows to a negative one — which every "is this uid
	// in range" comparison then passes, including for uid 0.
	if count > 0 && minUID > 0 && minUID+count < minUID {
		errs = append(errs, fmt.Errorf("node.firecracker.jail_uid_min %d plus jail_uid_count %d "+
			"overflows", minUID, count))
	}

	// LINUX UIDS STOP AT 2^32-2, and the kernel refuses (uid_t)-1 outright. Staying
	// inside a signed 32-bit range keeps every number here representable everywhere
	// billet passes it — an argv value to the jailer, an argument to `ip tuntap`,
	// and a Go int on a 32-bit host.
	if end := minUID + count - 1; count > 0 && minUID >= MinJailUID && end > MaxJailUID {
		errs = append(errs, fmt.Errorf("node.firecracker.jail_uid_min %d plus jail_uid_count %d "+
			"ends at %d, past the highest uid billet will use (%d)", minUID, count, end, MaxJailUID))
	}

	return errs
}

// MaxJailUID is the highest uid billet will hand a microVM. Well inside the
// kernel's own limit, and inside a signed 32-bit integer on every host billet
// builds for.
const MaxJailUID = 2_000_000

// maxBridgeName is the kernel's IFNAMSIZ limit, less the terminator.
const maxBridgeName = 15

// bridgeName is what the kernel accepts as a network device name.
//
// A SHAPE RATHER THAN A LIST, and narrow because billet builds an `ip link set dev
// <tap> master <bridge>` argv from it. There is no shell, so this is not about
// quoting; it is that a leading dash is read by `ip` as an option, and a name over
// IFNAMSIZ is refused by the kernel with an error that names neither the field nor
// the limit.
var bridgeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// checkBridge refuses a bridge name that would not reach the kernel intact.
func checkBridge(field, name string, required bool) []error {
	if name == "" {
		if required {
			return []error{fmt.Errorf("node.firecracker.%s is required: every guest gets one "+
				"network device, and billet attaches it to this bridge", field)}
		}

		return nil
	}

	if name != strings.TrimSpace(name) {
		return []error{fmt.Errorf("node.firecracker.%s %q has leading or trailing whitespace; "+
			"billet passes it to `ip` exactly as written", field, name)}
	}

	if len(name) > maxBridgeName {
		return []error{fmt.Errorf("node.firecracker.%s %q is %d characters; the kernel's limit "+
			"for a network device name is %d", field, name, len(name), maxBridgeName)}
	}

	if !bridgeName.MatchString(name) {
		return []error{fmt.Errorf("node.firecracker.%s %q is not a network device name (expected "+
			"something like br0); billet builds an `ip link` argument from it, where a leading "+
			"dash is read as an option", field, name)}
	}

	// NOT A NAME BILLET ALLOCATES FOR ITSELF. Guest devices are named bt-0, bt-1 and
	// so on, taken lowest-first, so a bridge called bt-3 is a name a launch will
	// eventually try to create — and `ip tuntap add` refuses it because the kernel
	// already has it. That launch fails, hands the name back, and the next one draws
	// the same name and fails identically: the host stops being able to start a
	// microVM, for a reason that names a device rather than this setting.
	for _, prefix := range []string{TapPrefix, TapPendingPrefix, WorkspaceLinkPrefix, WorkspacePendingPrefix} {
		if strings.HasPrefix(name, prefix) {
			return []error{fmt.Errorf("node.firecracker.%s %q starts with %q, which is how billet "+
				"names a device it creates for each guest; a launch would eventually try to create "+
				"this exact name and be refused, and every launch after it the same way. Rename the "+
				"bridge", field, name, prefix)}
		}
	}

	return nil
}

// TapPrefix is how the firecracker backend names the network device it creates for
// each guest.
//
// DECLARED HERE AND USED THERE, rather than the other way round, because config may
// not import a provider — and a second copy in this file would be a constant that can
// drift from the thing it is validating against, which is the whole failure this
// check exists to prevent.
const TapPrefix = "bt-"

// TapPendingPrefix names a guest's tap from its making until it carries its jail's alias,
// when it is renamed to TapPrefix's name (#1298), declared here for TapPrefix's reason.
const TapPendingPrefix = "btp-"

// WorkspaceLinkPrefix is how the firecracker backend names the host's end of a
// workspace's veth, bw-<the index of its guest device>, declared here for
// TapPrefix's reason.
const WorkspaceLinkPrefix = "bw-"

// WorkspacePendingPrefix names the host's end of a veth from its making until its
// ownership is on it, when it is renamed to WorkspaceLinkPrefix's name, so no device
// under that name is ever without it. It does not start with WorkspaceLinkPrefix, which
// the host's rules match.
const WorkspacePendingPrefix = "bwp-"
