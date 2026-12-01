package config

import (
	"strings"
	"testing"
)

// sshGatewayConfig is validConfig with its first tier trusted and attachable over SSH, and
// a gateway to reach it through.
func sshGatewayConfig() string {
	body := strings.Replace(validConfig, "  - label: billet-4vcpu-ubuntu-2404\n",
		"  - label: billet-4vcpu-ubuntu-2404\n    trust: trusted\n    runner_group: trusted\n"+
			"    workflows: [acme/api/.github/workflows/ci.yml@refs/heads/main]\n"+
			"    debug:\n      attach: true\n      ssh: true\n", 1)

	return strings.Replace(body, "  max_memory: 480GiB\n",
		"  max_memory: 480GiB\n  ssh_gateway:\n    listen: 0.0.0.0:2222\n    address: ci.example.com:2222\n", 1)
}

// A GATEWAY AND A TIER THAT USES IT LOAD, and each reads as it was written: the address a
// job's log prints, the default bound, the tier attachable over SSH and its target asking
// for `actions: read`.
func TestAnSSHGatewayLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, sshGatewayConfig()))
	if err != nil {
		t.Fatalf("a gateway and its tier: %v", err)
	}

	g := cfg.Server.SSHGateway
	if host, port := g.Dialed(); host != "ci.example.com" || port != 2222 {
		t.Errorf("dialed %s:%d", host, port)
	}

	if g.Sessions() != DefaultSSHGatewaySessions {
		t.Errorf("an unset bound is %d", g.Sessions())
	}

	tier, _ := cfg.TierByLabel("billet-4vcpu-ubuntu-2404")
	other, _ := cfg.TierByLabel("billet-8vcpu-ubuntu-2404")

	if !tier.SSHAttachable() || other.SSHAttachable() {
		t.Errorf("SSHAttachable: the tier that says %t, the one that does not %t", tier.SSHAttachable(),
			other.SSHAttachable())
	}

	target, _ := cfg.TierTarget(tier)
	if !cfg.TargetAttachesOverSSH(target.Name) || !cfg.SSHGatewayServed() {
		t.Error("the tier's target is not asked for the run records an SSH attach reads")
	}
}

// EVERY WAY TO GET THE GATEWAY WRONG IS REFUSED, naming its key; the refusals are the
// other direction of the test above.
func TestAnSSHGatewayIsHeldToWhatItCanMean(t *testing.T) {
	t.Parallel()

	base := sshGatewayConfig()
	gateway := "  ssh_gateway:\n    listen: 0.0.0.0:2222\n    address: ci.example.com:2222\n"

	for name, tc := range map[string]struct {
		body string
		says string
	}{
		"a tier with no gateway": {strings.Replace(base, gateway, "", 1), "debug.ssh needs server.ssh_gateway"},
		"ssh without attach": {strings.Replace(base, "      attach: true\n", "", 1),
			"debug.ssh needs debug.attach"},
		"a gateway nobody uses": {strings.Replace(base, "      ssh: true\n", "", 1), "no tier sets debug.ssh"},
		"no listen": {strings.Replace(base, "    listen: 0.0.0.0:2222\n", "", 1),
			"server.ssh_gateway.listen is required"},
		"no address": {strings.Replace(base, "    address: ci.example.com:2222\n", "", 1),
			"server.ssh_gateway.address is required"},
		"a wildcard address": {strings.Replace(base, "address: ci.example.com:2222", "address: 0.0.0.0:2222", 1),
			"not a host a user can dial"},
		"an address with no host": {strings.Replace(base, "address: ci.example.com:2222", "address: \":2222\"", 1),
			"server.ssh_gateway.address"},
		"a name that is not one": {strings.Replace(base, "address: ci.example.com:2222",
			"address: \"ci example.com:2222\"", 1), "not a host a user can dial"},
		"the wire's socket": {strings.Replace(base, "listen: 0.0.0.0:2222", "listen: 127.0.0.1:7717", 1),
			"same socket"},
		"a relative host key": {strings.Replace(base, "    address: ci.example.com:2222\n",
			"    address: ci.example.com:2222\n    host_key: keys/ssh\n", 1), "absolute"},
		"past the bound": {strings.Replace(base, "    address: ci.example.com:2222\n",
			"    address: ci.example.com:2222\n    max_sessions: 257\n", 1), "max_sessions"},
		"an untrusted tier": {strings.Replace(base, "    trust: trusted\n    runner_group: trusted\n"+
			"    workflows: [acme/api/.github/workflows/ci.yml@refs/heads/main]\n", "", 1), "trusted"},
	} {
		_, err := Load(writeConfig(t, tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, tc.says)
		}
	}
}
