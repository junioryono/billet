package config

import (
	"strings"
	"testing"
	"time"
)

const poolBlock = `  pool:
    join_server: 10.77.0.10:7717
    boot_prelude: /etc/billet/pool-prelude.sh
    architectures:
      x64:
        floor: 1
        max: 3
        order:
          - {source: aws-metal, shape: z1d.metal}
          - {source: phoenixnap, shape: s2.c2.small, location: PHX}
      arm64:
        floor: 0
        max: 2
        order:
          - {source: aws-metal, shape: m7gd.metal, location: us-west-2a}
    aws_metal:
      region: us-west-2
      subnet_id: subnet-0abc
      availability_zone: us-west-2a
      security_group_ids: [sg-0abc]
      images: {x64: ami-x64, arm64: ami-arm}
      shapes:
        - {type: z1d.metal, arch: x64}
        - {type: m7gd.metal, arch: arm64}
    phoenixnap:
      client_id_env: PNAP_CLIENT_ID
      client_secret_env: PNAP_CLIENT_SECRET
      shapes:
        - {type: s2.c2.small, arch: x64}
`

func poolConfig(block string) string {
	return "github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n  private_key_path: /tmp/key.pem\nserver:\n" +
		"  state_dir: /srv/billet\n  max_vcpu: 4\n  max_memory: 8GiB\n  listen: 10.77.0.10:7717\n" +
		"  bootstrap_listen: 10.77.0.10:7718\n" + block
}

func TestAPoolBlockLoads(t *testing.T) {
	t.Parallel()
	cfg, err := loadServer(t, poolConfig(poolBlock))
	if err != nil {
		t.Fatalf("a valid pool: %v", err)
	}
	p := cfg.Server.Pool
	if p == nil || p.Architectures[ArchX64].Max != 3 || len(p.Architectures[ArchX64].Order) != 2 ||
		p.AWSMetal.Images[ArchARM64] != "ami-arm" || p.PhoenixNAP.ClientSecretEnv != "PNAP_CLIENT_SECRET" {
		t.Fatalf("the block did not reach the config: %+v", p)
	}
	if p.PoolInterval() != DefaultPoolInterval || p.PoolRefusalBackoff() != DefaultPoolRefusalBackoff {
		t.Fatalf("defaults = %v, %v", p.PoolInterval(), p.PoolRefusalBackoff())
	}
	if a, ok := p.ShapeArch(PoolSourcePhoenixNAP, "s2.c2.small"); !ok || a != ArchX64 {
		t.Fatalf("shape arch = %v, %t", a, ok)
	}
	// NO IDLE_AFTER, NO SHRINK: a person releases a host, as before the key existed.
	if d, ok := p.PoolIdleAfter(); ok {
		t.Fatalf("a pool with no idle_after shrinks itself after %v", d)
	}
	withTimes := strings.Replace(poolBlock, "    boot_prelude:",
		"    interval: 1m\n    refusal_backoff: 1h\n    idle_after: 20m\n    boot_prelude:", 1)
	cfg, err = loadServer(t, poolConfig(withTimes))
	if err != nil || cfg.Server.Pool.PoolInterval() != time.Minute || cfg.Server.Pool.PoolRefusalBackoff() != time.Hour {
		t.Fatalf("set durations: %v", err)
	}
	if d, ok := cfg.Server.Pool.PoolIdleAfter(); !ok || d != 20*time.Minute {
		t.Fatalf("idle_after = %v, %t; want 20m", d, ok)
	}
	// THE SHORTEST IT MAY BE IS ACCEPTED, exactly.
	atMin := strings.Replace(poolBlock, "    boot_prelude:", "    idle_after: 5m\n    boot_prelude:", 1)
	cfg, err = loadServer(t, poolConfig(atMin))
	if err != nil {
		t.Fatalf("idle_after: 5m was refused: %v", err)
	}
	if d, ok := cfg.Server.Pool.PoolIdleAfter(); !ok || d != MinPoolIdleAfter {
		t.Fatalf("idle_after 5m = %v, %t", d, ok)
	}
}

// EACH REFUSAL IS ONE CHANGE TO A VALID BLOCK, so a refusal that fires for another
// reason does not pass for this one.
// A POOL HOST'S INIT IS HANDED ITS KERNEL AND CEPH IDENTITY, in either spelling.
func TestAPoolMayHandInitItsKernelAndCephIdentity(t *testing.T) {
	t.Parallel()
	block := strings.Replace(poolBlock, "    boot_prelude:", "    init_args: ['--kernel-image', /var/lib/billet/vmlinux, "+
		"'--ceph-user=billet', '--ceph-keyring', /etc/ceph/ceph.client.billet.keyring]\n    boot_prelude:", 1)
	cfg, err := loadServer(t, poolConfig(block))
	if err != nil {
		t.Fatalf("a pool handing init its kernel and Ceph identity was refused: %v", err)
	}
	if got := cfg.Server.Pool.InitArgs; len(got) != 5 || got[1] != "/var/lib/billet/vmlinux" {
		t.Errorf("init_args read as %q", got)
	}
	// A VALUE THAT LOOKS LIKE A FLAG IS ITS FLAG'S: `--ceph-user --force`, the sequence
	// internal/ops/host's tests carry through init as a Ceph user named --force, loads (its
	// test proves it forces nothing).
	block = strings.Replace(poolBlock, "    boot_prelude:", "    init_args: ['--ceph-user', '--force']\n    boot_prelude:", 1)
	if _, err := loadServer(t, poolConfig(block)); err != nil {
		t.Errorf("a Ceph user that looks like a flag was refused: %v", err)
	}
	// AND WHAT INIT NORMALIZES IS TAKEN AS INIT TAKES IT: padding is trimmed
	// (internal/ops/host's test carries it through init).
	block = strings.Replace(poolBlock, "    boot_prelude:", "    init_args: ['--kernel-image', ' /var/lib/billet/vmlinux ', "+
		"'--ceph-keyring', ' /etc/ceph/k ']\n    boot_prelude:", 1)
	if _, err := loadServer(t, poolConfig(block)); err != nil {
		t.Errorf("init_args init would take were refused: %v", err)
	}
}

// metalArgs are the init_args a pool on AWS metal hands its hosts for an ebs-s3 site
// (ADR-030), and metalSites declares that site.
const (
	metalArgs = "    init_args: ['--site=metal', '--ebs-s3-region=us-west-2', '--ebs-s3-availability-zone=us-west-2a', " +
		"'--ebs-s3-bucket=billet-cache-example', '--cache-listen=10.240.0.1:7718', " +
		"'--cache-guest-endpoint=http://10.240.0.1:7718']\n    boot_prelude:"
	metalSites = "sites:\n  - name: metal\n    store: ebs-s3\n"
)

// A POOL ON AWS METAL HANDS ITS HOSTS THEIR SITE, ITS STORE AND THE CACHE LISTENER, and
// each change that would leave a host rented and unable to join or register is refused.
func TestAPoolMayHandItsHostsAnEBSSite(t *testing.T) {
	t.Parallel()

	// AWS METAL ALONE: the store is attached by the host's own instance.
	metalOnly := strings.Replace(poolBlock, "          - {source: phoenixnap, shape: s2.c2.small, location: PHX}\n", "", 1)
	if metalOnly == poolBlock {
		t.Fatal("the pool block has no phoenixNAP choice to leave out")
	}
	valid := poolConfig(strings.Replace(metalOnly, "    boot_prelude:", metalArgs, 1)) + metalSites
	if _, err := loadServer(t, valid); err != nil {
		t.Fatalf("a pool handing its hosts an ebs-s3 site was refused: %v", err)
	}

	for name, c := range map[string]struct{ from, to, want string }{
		"an undeclared site":        {"    store: ebs-s3\n", "    store: ebs-s3\n  - name: other\n    store: ceph\n", ""},
		"a site that is not ebs-s3": {"    store: ebs-s3\n", "    store: ceph\n", "site \"metal\"'s store is ceph"},
		"the store in another zone": {"--ebs-s3-availability-zone=us-west-2a", "--ebs-s3-availability-zone=us-west-2b",
			"where server.pool.aws_metal orders its hosts"},
		"a store with no site":     {"'--site=metal', ", "", "no --site"},
		"a store with no listener": {"'--cache-listen=10.240.0.1:7718', '--cache-guest-endpoint=http://10.240.0.1:7718'", "", "no --cache-listen"},
		"half a listener":          {", '--cache-guest-endpoint=http://10.240.0.1:7718'", "", "together or not at all"},
		"a loopback listener": {"'--cache-listen=10.240.0.1:7718', '--cache-guest-endpoint=http://10.240.0.1:7718'",
			"'--cache-listen=127.0.0.1:7718', '--cache-guest-endpoint=http://127.0.0.1:7718'", "non-loopback"},
		"an endpoint elsewhere": {"'--cache-guest-endpoint=http://10.240.0.1:7718'",
			"'--cache-guest-endpoint=http://10.240.0.2:7718'", "name exactly the address in"},
		"an https endpoint": {"'--cache-guest-endpoint=http://10.240.0.1:7718'",
			"'--cache-guest-endpoint=https://10.240.0.1:7718'", "must use http on the isolated Firecracker bridge"},
		"a store with no bucket": {"'--ebs-s3-bucket=billet-cache-example', ", "", "server.pool.init_args: "},
		"a phoenixNAP fallback": {"          - {source: aws-metal, shape: z1d.metal}\n",
			"          - {source: aws-metal, shape: z1d.metal}\n          - {source: phoenixnap, shape: s2.c2.small, location: PHX}\n",
			"which only a host on AWS (aws-metal) can attach"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !strings.Contains(valid, c.from) {
				t.Fatalf("the valid config has no %q to change", c.from)
			}
			body := strings.Replace(valid, c.from, c.to, 1)
			if name == "an undeclared site" {
				body = strings.Replace(valid, "  - name: metal\n", "  - name: elsewhere\n", 1)
				c.want = "is not a site this control plane declares"
			}
			_, err := loadServer(t, body)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s was answered %v, want a refusal saying %q", name, err, c.want)
			}
		})
	}

	// AN EBS-S3 SITE THE POOL'S HOSTS ARE AT WITHOUT THE STORE keeps caches on the hosts.
	noStore := poolConfig(strings.Replace(poolBlock, "    boot_prelude:",
		"    init_args: ['--site=metal']\n    boot_prelude:", 1)) + metalSites
	if _, err := loadServer(t, noStore); err == nil || !strings.Contains(err.Error(), "must name it") {
		t.Fatalf("a pool at an ebs-s3 site with no store was answered %v", err)
	}

	// AND A CEPH SITE WITHOUT ONE IS A POOL AS IT ALWAYS WAS.
	cephSite := strings.Replace(noStore, "    store: ebs-s3\n", "    store: ceph\n", 1)
	if cephSite == noStore {
		t.Fatal("the config has no ebs-s3 site to make a Ceph one")
	}
	if _, err := loadServer(t, cephSite); err != nil {
		t.Fatalf("a pool whose hosts are at a Ceph site, naming no store, was refused: %v", err)
	}
}

func TestAPoolBlockThatCannotWorkIsRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ from, to, want string }{
		"no join server":          {"join_server: 10.77.0.10:7717", "join_server: ''", "join_server"},
		"a wildcard join":         {"join_server: 10.77.0.10:7717", "join_server: 0.0.0.0:7717", "join_server"},
		"a relative prelude":      {"boot_prelude: /etc/billet/pool-prelude.sh", "boot_prelude: prelude.sh", "boot_prelude"},
		"a bad interval":          {"    boot_prelude:", "    interval: soon\n    boot_prelude:", "interval"},
		"a short idle_after":      {"    boot_prelude:", "    idle_after: 4m59s\n    boot_prelude:", "idle_after \"4m59s\" must be a Go duration of at least 5m0s"},
		"a bad idle_after":        {"    boot_prelude:", "    idle_after: later\n    boot_prelude:", "idle_after \"later\" must be a Go duration of at least 5m0s"},
		"a negative floor":        {"floor: 1", "floor: -1", "must not be negative"},
		"max below the floor":     {"floor: 1\n        max: 3", "floor: 4\n        max: 3", "below its floor"},
		"no max":                  {"max: 2", "max: 0", "at least 1"},
		"an unknown source":       {"{source: phoenixnap, shape: s2.c2.small, location: PHX}", "{source: hetzner, shape: x}", "must be aws-metal or phoenixnap"},
		"an undeclared shape":     {"{source: aws-metal, shape: z1d.metal}", "{source: aws-metal, shape: c7i.metal-24xl}", "not one of aws-metal's declared shapes"},
		"a shape of another arch": {"{source: aws-metal, shape: m7gd.metal, location: us-west-2a}", "{source: aws-metal, shape: z1d.metal}", "is x64, not arm64"},
		"another zone":            {"location: us-west-2a}", "location: us-west-2b}", "subnet's zone"},
		"no phoenixnap location":  {"{source: phoenixnap, shape: s2.c2.small, location: PHX}", "{source: phoenixnap, shape: s2.c2.small}", "location is required for phoenixnap"},
		"no image for the arch":   {"images: {x64: ami-x64, arm64: ami-arm}", "images: {x64: ami-x64}", "names no arm64 image"},
		"no zone":                 {"availability_zone: us-west-2a", "availability_zone: ''", "availability_zone is required"},
		"no security group":       {"security_group_ids: [sg-0abc]", "security_group_ids: []", "security_group_ids"},
		"a pasted secret":         {"client_secret_env: PNAP_CLIENT_SECRET", "client_secret_env: 'abc-123=xyz'", "must name an environment variable"},
		"one variable for both":   {"client_secret_env: PNAP_CLIENT_SECRET", "client_secret_env: PNAP_CLIENT_ID", "one variable for both"},
		"a shape declared twice":  {"        - {type: m7gd.metal, arch: arm64}", "        - {type: m7gd.metal, arch: arm64}\n        - {type: m7gd.metal, arch: arm64}", "declared twice"},
		"an unknown arch shape":   {"{type: s2.c2.small, arch: x64}", "{type: s2.c2.small, arch: sparc}", "not an architecture billet knows"},
		"an unprobed aws shape":   {"- {type: z1d.metal, arch: x64}", "- {type: c7i.2xlarge, arch: x64}", "nor a nested-virtualisation type a dated probe proved"},
		"a nested type's arch":    {"- {type: z1d.metal, arch: x64}", "- {type: m8id.xlarge, arch: arm64}", "declares m8id.xlarge arm64, and it is x64"},
		"a metal type's arch":     {"- {type: z1d.metal, arch: x64}", "- {type: z1d.metal, arch: arm64}", "declares z1d.metal arm64, and it is x64"},
		"a bad bootstrap addr":    {"    boot_prelude:", "    bootstrap_addr: nowhere\n    boot_prelude:", "bootstrap_addr"},
		"an init arg over lines":  {"    boot_prelude:", "    init_args: ['--kernel-image', \"a\\nb\"]\n    boot_prelude:", "init_args[1]"},
		"an empty init arg":       {"    boot_prelude:", "    init_args: ['']\n    boot_prelude:", "init_args[0]"},
		"init's config path":      {"    boot_prelude:", "    init_args: ['--config', /etc/billet/other.yaml]\n    boot_prelude:", "is not one of"},
		"init's force":            {"    boot_prelude:", "    init_args: ['--force']\n    boot_prelude:", "is not one of"},
		"a single-dash node name": {"    boot_prelude:", "    init_args: ['-node-name=x']\n    boot_prelude:", "is not one of"},
		"init's provider":         {"    boot_prelude:", "    init_args: ['--provider=docker']\n    boot_prelude:", "is not one of"},
		"a kernel twice":          {"    boot_prelude:", "    init_args: ['--kernel-image', /a, '--kernel-image=/b']\n    boot_prelude:", "twice"},
		"three dashes":            {"    boot_prelude:", "    init_args: ['---kernel-image=/a']\n    boot_prelude:", "is not one of"},
		"an admin ceph user":      {"    boot_prelude:", "    init_args: ['--ceph-user=admin']\n    boot_prelude:", "administrator"},
		"a client. ceph user":     {"    boot_prelude:", "    init_args: ['--ceph-user', client.billet]\n    boot_prelude:", "client."},
		"a relative keyring":      {"    boot_prelude:", "    init_args: ['--ceph-keyring', ceph.keyring]\n    boot_prelude:", "keyring_path"},
		"a relative kernel":       {"    boot_prelude:", "    init_args: ['--kernel-image=vmlinux']\n    boot_prelude:", "absolute path"},
		"a word not utf-8":        {"    boot_prelude:", "    init_args: ['--ceph-user', !!binary kJCQkA==]\n    boot_prelude:", "UTF-8"},
		"an empty inline value":   {"    boot_prelude:", "    init_args: ['--ceph-user=']\n    boot_prelude:", "no value"},
		"an empty kernel":         {"    boot_prelude:", "    init_args: ['--kernel-image=']\n    boot_prelude:", "no value"},
		"an empty word value":     {"    boot_prelude:", "    init_args: ['--ceph-keyring', '']\n    boot_prelude:", "init_args[1]"},
		"a flag with no value":    {"    boot_prelude:", "    init_args: ['--ceph-keyring']\n    boot_prelude:", "no value"},
		"a bare word":             {"    boot_prelude:", "    init_args: [kernel]\n    boot_prelude:", "is not one of"},
		"an ipv6 wildcard join":   {"join_server: 10.77.0.10:7717", "join_server: '[::]:7717'", "join_server"},
		"an empty shape type":     {"{type: s2.c2.small, arch: x64}", "{type: '', arch: x64}", "type is required"},
		"an empty order":          {"        order:\n          - {source: aws-metal, shape: m7gd.metal, location: us-west-2a}", "        order: []", "order is empty"},
		"an unconfigured source": {
			"    phoenixnap:\n      client_id_env: PNAP_CLIENT_ID\n      client_secret_env: PNAP_CLIENT_SECRET\n      shapes:\n        - {type: s2.c2.small, arch: x64}\n",
			"", "which server.pool.phoenixnap does not configure",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !strings.Contains(poolBlock, c.from) {
				t.Fatalf("the fixture has no %q", c.from)
			}
			_, err := loadServer(t, poolConfig(strings.Replace(poolBlock, c.from, c.to, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want it to say %q", err, c.want)
			}
		})
	}
}

// A NESTED TYPE A DATED PROBE PROVED IS ORDERED, sized by what it offers once its own
// share is held back; a metal type is ordered unsized, since its share was never
// measured. A tier wider than any choice still loads: it may run on the deployment's
// own hosts, and the pool orders nothing for work no choice holds.
func TestAProbedNestedShapeLoadsSizedAndAMetalOneUnsized(t *testing.T) {
	t.Parallel()
	nested := strings.NewReplacer(
		"- {type: z1d.metal, arch: x64}", "- {type: m8id.xlarge, arch: x64}",
		"{source: aws-metal, shape: z1d.metal}", "{source: aws-metal, shape: m8id.xlarge}",
	).Replace(poolConfig(poolBlock))
	wide := "tiers:\n  - label: wide\n    provider: firecracker\n    arch: x64\n    vcpu: 64\n    memory: 256GiB\n" +
		"    image: ubuntu-2404-x64@verified\n"
	nested = strings.Replace(nested, "max_vcpu: 4\n  max_memory: 8GiB", "max_vcpu: 128\n  max_memory: 512GiB", 1)
	cfg, err := loadServer(t, nested+wide)
	if err != nil {
		t.Fatalf("a probed nested shape beside a tier no pool host holds: %v", err)
	}
	pc := cfg.Server.Pool
	choice := pc.Architectures[ArchX64].Order[0]
	h, ok := pc.ChoiceHost(choice)
	if vcpu, memory := h.Offers(); !ok || choice.Shape != "m8id.xlarge" || vcpu != 3 || memory != 10*GiB {
		t.Fatalf("m8id.xlarge's choice: %s offers %d vCPU and %s (%t), want 3 and 10GiB", choice.Shape, vcpu, memory, ok)
	}
	cfg, err = loadServer(t, poolConfig(poolBlock))
	if err != nil {
		t.Fatalf("the metal pool: %v", err)
	}
	metal := cfg.Server.Pool.Architectures[ArchX64].Order[0]
	if _, ok := cfg.Server.Pool.ChoiceHost(metal); ok || metal.Shape != "z1d.metal" {
		t.Fatalf("%s's choice is sized, though its own share was never measured", metal.Shape)
	}
	// A .metal TYPE BILLET HAS NOT MEASURED AT ALL still loads, its architecture taken as
	// declared.
	unlisted := strings.NewReplacer(
		"- {type: z1d.metal, arch: x64}", "- {type: m6id.metal, arch: x64}",
		"{source: aws-metal, shape: z1d.metal}", "{source: aws-metal, shape: m6id.metal}",
	).Replace(poolConfig(poolBlock))
	cfg, err = loadServer(t, unlisted)
	if err != nil {
		t.Fatalf("a .metal type billet has not measured: %v", err)
	}
	if _, known := KnownHostType("m6id.metal"); known || cfg.Server.Pool.Architectures[ArchX64].Order[0].Shape != "m6id.metal" {
		t.Fatal("the case is not of a .metal type billet does not list")
	}
}

func TestAPoolWithNoSourceOrNoArchitectureIsRefused(t *testing.T) {
	t.Parallel()
	block := "  pool:\n    join_server: 10.0.0.1:7717\n    boot_prelude: /etc/p.sh\n"
	_, err := loadServer(t, poolConfig(block))
	if err == nil || !strings.Contains(err.Error(), "names no source") || !strings.Contains(err.Error(), "architectures is empty") {
		t.Fatalf("got %v", err)
	}
}

// AN ORDERED HOST JOINS ONLY THROUGH AN ENROLLMENT LISTENER, so a pool on a control plane
// that enrolls nothing over the network, or whose listener names no host to dial and
// no bootstrap_addr says one, is refused; otherwise the address it dials is the one
// given, else the listener's own.
func TestAPoolNeedsAnEnrollmentListenerItsHostsCanDial(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ from, to, want string }{
		"no enrollment listener": {"  bootstrap_listen: 10.77.0.10:7718\n", "", "needs server.bootstrap_listen"},
		"a wildcard listener":    {"bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: 0.0.0.0:7718", "bootstrap_addr is required"},
		"a loopback listener":    {"bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: 127.0.0.1:7718", "bootstrap_addr is required"},
		"an ipv6 loopback":       {"bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: '[::1]:7718'", "bootstrap_addr is required"},
		"localhost":              {"bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: localhost:7718", "bootstrap_addr is required"},
		"a loopback override":    {"    boot_prelude:", "    bootstrap_addr: 127.0.0.1:7718\n    boot_prelude:", "no wildcard and no loopback"},
		"a wildcard override":    {"    boot_prelude:", "    bootstrap_addr: '[::]:7718'\n    boot_prelude:", "no wildcard and no loopback"},
		"a zoned override":       {"    boot_prelude:", "    bootstrap_addr: '[::1%lo]:7718'\n    boot_prelude:", "no wildcard and no loopback"},
		"a zoned listener":       {"bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: '[fe80::1%eth0]:7718'", "bootstrap_addr is required"},
		"a loopback join server": {"join_server: 10.77.0.10:7717", "join_server: localhost:7717", "join_server"},
	} {
		raw := poolConfig(poolBlock)
		if !strings.Contains(raw, c.from) {
			t.Fatalf("%s: the fixture has no %q", name, c.from)
		}
		if _, err := loadServer(t, strings.Replace(raw, c.from, c.to, 1)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: got %v, want it to say %q", name, err, c.want)
		}
	}

	cfg, err := loadServer(t, poolConfig(poolBlock))
	if err != nil || cfg.Server.PoolEnrollAddr() != "10.77.0.10:7718" {
		t.Fatalf("the listener's own address: %v, %v", cfg, err)
	}
	given := strings.Replace(poolConfig(poolBlock), "bootstrap_listen: 10.77.0.10:7718", "bootstrap_listen: 0.0.0.0:7718", 1)
	given = strings.Replace(given, "    boot_prelude:", "    bootstrap_addr: billet.internal:7718\n    boot_prelude:", 1)
	cfg, err = loadServer(t, given)
	if err != nil || cfg.Server.PoolEnrollAddr() != "billet.internal:7718" {
		t.Fatalf("the address given: %v", err)
	}
}

// AN ENROLLMENT ADDRESS INHERITED FROM THE ROUTER IS HELD TO THE SAME RULE: a rented host
// dials it, and loopback there is the host itself.
func TestAPoolRefusesAnInheritedEnrollmentAddressItsHostsCannotDial(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"localhost:443", "billet.localhost:443", "127.0.0.1:443", "[::1%lo]:443", "billet.example:443"} {
		s := &ServerConfig{BootstrapListen: "127.0.0.1:7718", TLSRouter: &TLSRouterConfig{EnrollAddr: addr},
			Pool: &PoolConfig{}}
		want := ""
		if addr == "billet.example:443" {
			want = addr
		}
		if got := s.PoolEnrollAddr(); got != want {
			t.Errorf("router enroll_addr %s: the pool's hosts dial %q, want %q", addr, got, want)
		}
	}
}
