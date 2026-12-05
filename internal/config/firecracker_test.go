package config

import (
	"strings"
	"testing"
)

// validFirecracker is a microVM block that passes CheckFirecracker, so a case can
// change exactly the field it is about.
func validFirecracker() FirecrackerConfig {
	f := FirecrackerConfig{
		KernelImage: "/var/lib/billet/images/vmlinux",
		Bridge:      "br0",
	}
	f.Normalize()

	return f
}

// firecrackerErrors renders what CheckFirecracker said, for an assertion on the
// diagnostic rather than on the count.
func firecrackerErrors(f FirecrackerConfig) string {
	var b strings.Builder

	for _, err := range CheckFirecracker(f) {
		b.WriteString(err.Error())
		b.WriteByte('\n')
	}

	return b.String()
}

// THE DEFAULTS ARE WHERE THE REFERENCE HOST PUTS THEM, and a config that says
// nothing gets a working one rather than an empty string that fails later.
func TestTheFirecrackerDefaultsPointAtARealInstallation(t *testing.T) {
	t.Parallel()

	f := FirecrackerConfig{KernelImage: "/k", Bridge: "br0"}
	f.Normalize()

	for _, tc := range []struct{ field, got, want string }{
		{"binary_path", f.BinaryPath, DefaultFirecrackerBinary},
		{"jailer_path", f.JailerPath, DefaultJailerBinary},
		{"kernel_dir", f.KernelDir, DefaultKernelDir},
		{"chroot_base", f.ChrootBase, DefaultChrootBase},
	} {
		if tc.got != tc.want {
			t.Errorf("%s defaulted to %q, want %q", tc.field, tc.got, tc.want)
		}
	}

	if f.JailUIDMin != DefaultJailUIDMin || f.JailUIDCount != DefaultJailUIDCount {
		t.Errorf("the uid range defaulted to %d+%d, want %d+%d",
			f.JailUIDMin, f.JailUIDCount, DefaultJailUIDMin, DefaultJailUIDCount)
	}

	if f.ImageVerifyPort != DefaultImageVerifyPort {
		t.Errorf("image_verify_port defaulted to %d, want %d",
			f.ImageVerifyPort, DefaultImageVerifyPort)
	}

	if errs := CheckFirecracker(f); len(errs) != 0 {
		t.Errorf("a normalized block with only a kernel and a bridge was refused: %v", errs)
	}
}

// THE REPORT PORT IS A FIREWALL CONTRACT. Zero receives the documented default,
// while any explicit value outside the TCP port range must fail at config load
// rather than after a guest has booted and has nowhere to report.
func TestTheImageVerificationPortMustBeUsable(t *testing.T) {
	t.Parallel()

	for _, port := range []int{-1, 65536} {
		f := validFirecracker()
		f.ImageVerifyPort = port

		if got := firecrackerErrors(f); !strings.Contains(got, "image_verify_port") {
			t.Errorf("port %d was accepted: %s", port, got)
		}
	}
}

// A UID RANGE THAT REACHES A REAL ACCOUNT IS REFUSED.
//
// The jailer drops each VMM to whichever number it is given, without asking whether
// a person owns it. Below the floor these belong to root, to the distribution's own
// system accounts, or to somebody's login — and running a guest's VMM as an existing
// user is worse than running it as root would at least be honest about.
func TestAJailUIDRangeThatReachesARealAccountIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		minUID int
		count  int
		says   string
	}{
		{"root", 0, 16, "below"},
		{"a system account", 100, 16, "below"},
		{"an ordinary login", 1000, 16, "below"},
		{"just under the floor", MinJailUID - 1, 16, "below"},
		{"no uids at all", DefaultJailUIDMin, 0, "no microVM"},
		{"a negative count", DefaultJailUIDMin, -5, "no microVM"},
		{"past the top", MaxJailUID - 4, 1000, "past the highest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := validFirecracker()
			f.JailUIDMin, f.JailUIDCount = tc.minUID, tc.count

			if got := firecrackerErrors(f); !strings.Contains(got, tc.says) {
				t.Errorf("expected an error saying %q, got: %s", tc.says, got)
			}
		})
	}
}

// AND AN ORDINARY RANGE IS ACCEPTED, without which the rule above is
// indistinguishable from one that refuses everything.
func TestAnOrdinaryJailUIDRangeIsAccepted(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ minUID, count int }{
		{MinJailUID, 1},
		{DefaultJailUIDMin, DefaultJailUIDCount},
		{500000, 4096},
	} {
		f := validFirecracker()
		f.JailUIDMin, f.JailUIDCount = tc.minUID, tc.count

		if errs := CheckFirecracker(f); len(errs) != 0 {
			t.Errorf("the range %d+%d was refused: %v", tc.minUID, tc.count, errs)
		}
	}
}

// EVERY GUEST NEEDS A NETWORK, so the trusted bridge is required rather than
// defaulted: a runner that cannot reach GitHub registers and then does nothing,
// which looks like a healthy tier running no jobs.
func TestATrustedBridgeIsRequired(t *testing.T) {
	t.Parallel()

	f := validFirecracker()
	f.Bridge = ""

	if got := firecrackerErrors(f); !strings.Contains(got, "bridge is required") {
		t.Errorf("a firecracker node with no bridge was accepted: %s", got)
	}
}

// AND THE UNTRUSTED ONE IS NOT, because its ABSENCE is what refuses fork
// pull-request work. Requiring it would force every deployment to describe a
// network it does not want to offer.
func TestTheUntrustedBridgeIsOptional(t *testing.T) {
	t.Parallel()

	f := validFirecracker()

	if errs := CheckFirecracker(f); len(errs) != 0 {
		t.Errorf("a block with no untrusted bridge was refused: %v", errs)
	}
}

// THE TWO BRIDGES MUST DIFFER. Naming one bridge for both admits untrusted work
// onto the trusted network — the single outcome the setting exists to prevent,
// reached by a configuration that looks like it took the precaution.
func TestOneBridgeCannotServeBothTrustClasses(t *testing.T) {
	t.Parallel()

	f := validFirecracker()
	f.UntrustedBridge = f.Bridge

	got := firecrackerErrors(f)
	if !strings.Contains(got, "same network") {
		t.Errorf("one bridge was accepted for both trust classes: %s", got)
	}
}

// A PATH THE KERNEL OR THE JAILER WOULD NOT TAKE IS REFUSED WHEN THE FILE IS READ,
// not when a job lands. A node is a service, so a relative path resolves against
// whatever directory started it.
func TestAFirecrackerPathMustBeAbsoluteAndUnpadded(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		apply func(*FirecrackerConfig)
		says  string
	}{
		{"relative binary", func(f *FirecrackerConfig) { f.BinaryPath = "bin/firecracker" }, "relative"},
		{"relative jailer", func(f *FirecrackerConfig) { f.JailerPath = "bin/jailer" }, "relative"},
		{"relative kernel", func(f *FirecrackerConfig) { f.KernelImage = "images/vmlinux" }, "relative"},
		{"relative kernel directory", func(f *FirecrackerConfig) { f.KernelDir = "images" }, "relative"},
		{"relative chroot", func(f *FirecrackerConfig) { f.ChrootBase = "jails" }, "relative"},
		{"padded kernel", func(f *FirecrackerConfig) { f.KernelImage = " /k " }, "whitespace"},
		{"empty kernel", func(f *FirecrackerConfig) { f.KernelImage = "" }, "required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := validFirecracker()
			tc.apply(&f)

			if got := firecrackerErrors(f); !strings.Contains(got, tc.says) {
				t.Errorf("expected an error saying %q, got: %s", tc.says, got)
			}
		})
	}
}

// A BRIDGE NAME THE KERNEL WOULD NOT ACCEPT IS REFUSED HERE, where the field is,
// rather than by `ip` in a message that names neither.
func TestABridgeNameTheKernelWouldRefuseIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		bridge string
		says   string
	}{
		{"too long", "br0123456789abcdef", "limit"},
		{"leading dash", "-br0", "network device name"},
		{"a path", "/dev/br0", "network device name"},
		{"padded", " br0 ", "whitespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := validFirecracker()
			f.Bridge = tc.bridge

			if got := firecrackerErrors(f); !strings.Contains(got, tc.says) {
				t.Errorf("expected an error saying %q, got: %s", tc.says, got)
			}
		})
	}
}

// AND ORDINARY NAMES ARE ACCEPTED. A rule that only ever refuses is one nobody can
// distinguish from a broken one — the same reason the runner-group validator is
// tested in both directions.
func TestOrdinaryBridgeNamesAreAccepted(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"br0", "virbr0", "billet-br", "br_untrusted", "br0.100"} {
		f := validFirecracker()
		f.Bridge = name

		if errs := CheckFirecracker(f); len(errs) != 0 {
			t.Errorf("the bridge name %q was refused: %v", name, errs)
		}
	}
}

// EVERY PROBLEM AT ONCE, so a misconfigured host takes one round trip to fix
// instead of five. The house rule for every other block here.
func TestEveryFirecrackerProblemIsReportedTogether(t *testing.T) {
	t.Parallel()

	got := firecrackerErrors(FirecrackerConfig{
		BinaryPath:  "relative/firecracker",
		JailerPath:  "",
		KernelImage: "",
		ChrootBase:  "also/relative",
		JailUIDMin:  0,
		Bridge:      "",
	})

	for _, must := range []string{"binary_path", "jailer_path", "kernel_image", "chroot_base",
		"jail_uid_min", "bridge"} {
		if !strings.Contains(got, must) {
			t.Errorf("the report does not name %s:\n%s", must, got)
		}
	}
}

// NORMALIZE TRIMS WHAT BILLET LATER PASSES VERBATIM. Validating a trimmed copy
// while the caller used the raw string is the exact defect the ec2 and ceph blocks
// each shipped with once.
func TestFirecrackerValuesAreTrimmed(t *testing.T) {
	t.Parallel()

	f := FirecrackerConfig{
		BinaryPath:      "  /usr/local/bin/firecracker  ",
		KernelImage:     "  /k  ",
		KernelDir:       "  /var/lib/billet/kernels  ",
		Bridge:          "  br0  ",
		UntrustedBridge: "  br1  ",
	}
	f.Normalize()

	for _, tc := range []struct{ field, got string }{
		{"binary_path", f.BinaryPath},
		{"kernel_image", f.KernelImage},
		{"kernel_dir", f.KernelDir},
		{"bridge", f.Bridge},
		{"untrusted_bridge", f.UntrustedBridge},
	} {
		if tc.got != strings.TrimSpace(tc.got) {
			t.Errorf("%s is still padded: %q", tc.field, tc.got)
		}
	}

	if errs := CheckFirecracker(f); len(errs) != 0 {
		t.Errorf("a normalized block was refused: %v", errs)
	}
}

// A NIL BLOCK NORMALIZES WITHOUT PANICKING, which is how a docker or ec2 node
// reaches applyDefaults.
func TestNormalizingAnAbsentFirecrackerBlockIsSafe(t *testing.T) {
	t.Parallel()

	var f *FirecrackerConfig

	f.Normalize()
}

// A CPU PLACEMENT IS ONE OF THREE NAMED SHAPES, or none, and anything else is
// refused here rather than reaching the provider as a placement it ignores.
func TestACPUPlacementIsCompactSpreadPackedOrNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		placement string
		refused   bool
	}{
		{"", false},
		{CPUPlacementCompact, false},
		{CPUPlacementSpread, false},
		{CPUPlacementPacked, false},
		{"packing", true},
		{"Compact", true},
	} {
		f := validFirecracker()
		f.CPUPlacement = tc.placement

		got := firecrackerErrors(f)
		if refused := strings.Contains(got, "cpu_placement"); refused != tc.refused {
			t.Errorf("cpu_placement %q: refused %v, want %v (%s)", tc.placement, refused, tc.refused, got)
		}
	}

	f := validFirecracker()
	f.CPUPlacement = "  spread "
	f.Normalize()
	if f.CPUPlacement != CPUPlacementSpread {
		t.Errorf("a padded placement normalized to %q, want %q", f.CPUPlacement, CPUPlacementSpread)
	}
}

// A BRIDGE NAMED LIKE A DEVICE BILLET CREATES PER GUEST IS REFUSED, both kinds: a
// launch would one day create that exact name and be refused, and every launch after.
func TestABridgeNamedLikeAGuestDeviceIsRefused(t *testing.T) {
	t.Parallel()

	for _, name := range []string{TapPrefix + "3", WorkspaceLinkPrefix + "3", WorkspacePendingPrefix + "3"} {
		f := validFirecracker()
		f.Bridge = name

		if got := firecrackerErrors(f); !strings.Contains(got, "names a device it creates for each guest") {
			t.Errorf("the bridge %q was not refused for its prefix, got: %s", name, got)
		}
	}
}

// A WORKSPACE RANGE IS REFUSED WHERE A VETH COULD NOT BE GIVEN AN ADDRESS IN IT, and
// accepted where every device index has its /30.
func TestTheWorkspaceNetworkHoldsAVethForEveryDevice(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value, says string
	}{
		{"10.77.0.0", "not an address range"},
		{"fd00:77::/48", "not IPv4"},
		{"10.77.0.1/18", "host bits set"},
		{"127.64.0.0/18", "loopback"},
		{"169.254.0.0/18", "link-local"},
		{"224.0.0.0/18", "multicast"},
		{"10.77.0.0/19", "fewer than 4096"},
	} {
		f := validFirecracker()
		f.WorkspaceNetwork = tc.value

		if got := firecrackerErrors(f); !strings.Contains(got, tc.says) {
			t.Errorf("workspace_network %q: expected an error saying %q, got: %s", tc.value, tc.says, got)
		}
	}

	for _, value := range []string{"", "10.77.0.0/18", "10.0.0.0/8"} {
		f := validFirecracker()
		f.WorkspaceNetwork = value

		if errs := CheckFirecracker(f); len(errs) != 0 {
			t.Errorf("workspace_network %q was refused: %v", value, errs)
		}
	}

	f := FirecrackerConfig{KernelImage: "/k", Bridge: "br0", WorkspaceNetwork: " 10.77.0.0/18 "}
	f.Normalize()

	if f.WorkspaceNetwork != "10.77.0.0/18" {
		t.Errorf("workspace_network normalised to %q, want it trimmed", f.WorkspaceNetwork)
	}
}

// A ROOT POOL NAMES TWO DIFFERENT DEVICES UNDER /dev THAT A TABLE CAN CARRY, AND A
// FILL LIMIT THAT LEAVES ROOM; ITS DEFAULT IS ONE THAT DOES.
func TestARootPoolIsTwoDevicesAndALimitThatLeavesRoom(t *testing.T) {
	t.Parallel()

	good := RootPoolConfig{
		Metadata: "/dev/disk/by-partlabel/billet-thin-metadata",
		Data:     "/dev/disk/by-partlabel/billet-thin-data",
	}

	f := validFirecracker()
	f.RootPool = &good
	f.Normalize()

	if errs := CheckFirecracker(f); len(errs) != 0 {
		t.Fatalf("a good root pool was refused: %v", errs)
	}

	if f.RootPool.FillLimitPercent != DefaultRootPoolFillLimit {
		t.Errorf("an unset fill limit is %d, not the default", f.RootPool.FillLimitPercent)
	}

	for name, change := range map[string]func(*RootPoolConfig){
		"no metadata device":     func(p *RootPoolConfig) { p.Metadata = "" },
		"no data device":         func(p *RootPoolConfig) { p.Data = "" },
		"a relative device":      func(p *RootPoolConfig) { p.Data = "disk/by-partlabel/x" },
		"a path outside /dev":    func(p *RootPoolConfig) { p.Data = "/var/lib/billet/pool.img" },
		"a path that climbs out": func(p *RootPoolConfig) { p.Data = "/dev/../etc/passwd" },
		"whitespace inside":      func(p *RootPoolConfig) { p.Data = "/dev/disk/by-id/a b" },
		"one device for both":    func(p *RootPoolConfig) { p.Data = p.Metadata },
		"a zero limit":           func(p *RootPoolConfig) { p.FillLimitPercent = -1 },
		"a full limit":           func(p *RootPoolConfig) { p.FillLimitPercent = 100 },
	} {
		pool := good
		pool.FillLimitPercent = DefaultRootPoolFillLimit
		change(&pool)

		f := validFirecracker()
		f.RootPool = &pool

		if got := firecrackerErrors(f); !strings.Contains(got, "root_pool") {
			t.Errorf("a root pool with %s was accepted (%q)", name, got)
		}
	}
}

// NO ROOT POOL IS THE DEFAULT, and RBD clones stay the root disks.
func TestARootPoolIsOptional(t *testing.T) {
	t.Parallel()

	if f := validFirecracker(); f.RootPool != nil || len(CheckFirecracker(f)) != 0 {
		t.Errorf("a block without a root pool reads %+v, %v", f.RootPool, CheckFirecracker(f))
	}
}

// A WORKSPACE'S CHECKOUT VOLUME DEFAULTS TO 32 GiB, AND A SIZE NO CHECKOUT FITS IN, OR
// ONE PAST ANY DRIVE, IS REFUSED AT LOAD rather than at a workspace's first launch.
func TestTheWorkspaceVolumeSizeDefaultsAndIsBounded(t *testing.T) {
	t.Parallel()

	if f := validFirecracker(); f.WorkspaceVolume != 32<<30 {
		t.Errorf("workspace_volume defaulted to %s, want 32 GiB", f.WorkspaceVolume)
	}

	for _, tc := range []struct {
		size    ByteSize
		refused bool
	}{
		{1 << 30, false}, {16 << 40, false}, {100 << 30, false},
		{1<<30 - 1, true}, {16<<40 + 1, true}, {-1, true},
	} {
		f := validFirecracker()
		f.WorkspaceVolume = tc.size

		if refused := strings.Contains(firecrackerErrors(f), "workspace_volume"); refused != tc.refused {
			t.Errorf("workspace_volume %d: refused %t, want %t", tc.size, refused, tc.refused)
		}
	}
}
