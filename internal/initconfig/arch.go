package initconfig

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/junioryono/billet/internal/config"
)

// renderArch writes a generated tier's architecture, which placement matches
// against what each node reports and `billet migrate workflows` reads to choose a
// tier for `ubuntu-latest` or `ubuntu-24.04-arm`. Nothing is written for an
// architecture init cannot tell, and then no generated tier in the file names
// one, as config requires of every tier or none.
func renderArch(b *strings.Builder, arch config.Arch) {
	if arch != "" {
		fmt.Fprintf(b, "    arch: %s\n", arch)
	}
}

// localArch is the architecture of a guest on this host, goarch's or this
// machine's: a container and a microVM run the host's.
func localArch(goarch string) config.Arch {
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	arch, _ := config.HostArch(goarch)

	return arch
}

// ec2CatalogueArch is the architecture every declared shape shares, empty when
// they do not all declare the same one: one AMI is one architecture, so a
// catalogue of two names neither.
func ec2CatalogueArch(shapes []config.EC2InstanceType) config.Arch {
	var arch config.Arch
	for i := range shapes {
		switch {
		case shapes[i].Arch == "":
			return ""
		case arch == "":
			arch = shapes[i].Arch
		case shapes[i].Arch != arch:
			return ""
		}
	}

	return arch
}
