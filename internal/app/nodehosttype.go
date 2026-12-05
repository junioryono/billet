package app

import (
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hosttype"
)

// NodeHostTypeLine is what `billet check` says of a Firecracker node's EC2 type (#1030):
// a probed nested type and what it holds back, a bare-metal type, or a warning for a
// nested type no probe measured, or one whose reading could not tell. A node that is not
// a Firecracker node, or a host that is not EC2's, says nothing. A warning never stops
// the node: an operator may run Firecracker on any type with /dev/kvm.
func NodeHostTypeLine(cfg *config.Config) (line string, warning bool) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return "", false
	}
	answer := readHostType()
	switch answer.Kind {
	case hosttype.NotEC2:
		return "", false
	case hosttype.Unknown:
		return "could not tell this host's EC2 type, so nothing measured is held back for it: " + answer.Reason, true
	}
	if config.MetalType(answer.Type) {
		return answer.Type + ", bare metal", false
	}
	if h, ok := config.ProbedNestedType(answer.Type); ok {
		return fmt.Sprintf("%s, nested virtualisation, probed %s: holds back %d vCPU and %s for itself (%s)",
			h.Name, h.Probed, h.ReserveVCPU, h.ReserveMemory, config.HostTypesRecord), false
	}
	line = fmt.Sprintf("%s is a nested-virtualisation EC2 type no dated probe measured: Firecracker may run "+
		"here, and what the host holds for itself is not known, so nothing is held back (%s)",
		answer.Type, config.HostTypesRecord)
	if near, ok := probedSibling(answer.Type); ok {
		line += fmt.Sprintf("; %s, of the same family, holds back %d vCPU and %s", near.Name, near.ReserveVCPU,
			near.ReserveMemory)
	}

	return line, true
}

// probedSibling is the largest probed type of the same family as an EC2 type (the part
// before its dot), whose measured share is the nearest known.
func probedSibling(name string) (config.HostType, bool) {
	family, _, ok := strings.Cut(name, ".")
	if !ok {
		return config.HostType{}, false
	}
	var best config.HostType
	for _, h := range config.ProbedNestedTypes() {
		if f, _, _ := strings.Cut(h.Name, "."); f == family && h.VCPU > best.VCPU {
			best = h
		}
	}

	return best, best.Name != ""
}
