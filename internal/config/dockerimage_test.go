package config

import (
	"strings"
	"testing"
)

func TestOnlyANamedImageIsDockerVerified(t *testing.T) {
	t.Parallel()

	for image, want := range map[string]bool{
		"ubuntu-2404-x64@verified":              true,
		"ubuntu-2404-arm64@verified":            true,
		"@verified":                             false,
		"ghcr.io/actions/actions-runner:latest": false,
		"ubuntu@sha256:0123":                    false,
		"ubuntu-2404-x64":                       false,
	} {
		if _, got := DockerVerifiedImage(image); got != want {
			t.Errorf("DockerVerifiedImage(%q) = %v, want %v", image, got, want)
		}
	}
}

// ONLY A PUBLISHED IMAGE'S NAME STANDS BEFORE @verified ON DOCKER, and the tier names
// its architecture, because the image is made on each node for that node's machine.
// The refusal reaches every path a catalogue is loaded by, since alloc.New applies the
// same check to one built in code; another backend's image is not docker's to judge.
func TestADockerTierNamesAPublishedImageAndItsArch(t *testing.T) {
	t.Parallel()

	docker := []ProviderKind{ProviderDocker}

	for name, tc := range map[string]struct {
		tier Tier
		says string
	}{
		"a published image with its arch": {
			tier: Tier{Providers: docker, Arch: ArchX64, Image: "ubuntu-2404-x64@verified"},
		},
		"no arch": {
			tier: Tier{Providers: docker, Image: "ubuntu-2404-x64@verified"},
			says: "names its arch",
		},
		"a registry reference": {
			tier: Tier{Providers: docker, Arch: ArchX64, Image: "ghcr.io/a/b@verified"},
			says: "never a registry",
		},
		"a tag": {
			tier: Tier{Providers: docker, Arch: ArchX64, Image: "ubuntu:24.04@verified"},
			says: "never a registry",
		},
		"a digest": {
			tier: Tier{Providers: docker, Arch: ArchX64, Image: "ubuntu@sha256:0123@verified"},
			says: "never a registry",
		},
		"nothing before it": {
			tier: Tier{Providers: docker, Arch: ArchX64, Image: "@verified"},
			says: "never a registry",
		},
		"in a launch block, with no arch": {
			tier: Tier{Providers: []ProviderKind{ProviderFirecracker, ProviderDocker},
				Image:  "ubuntu-2404-x64@verified",
				Launch: map[ProviderKind]TierLaunch{ProviderDocker: {Image: "ubuntu-2404-x64@verified"}}},
			says: "names its arch",
		},
		"a registry reference with no arch, as before": {
			tier: Tier{Providers: docker, Image: "ghcr.io/actions/actions-runner:latest"},
		},
		"another backend's image, which docker never reads": {
			tier: Tier{Providers: []ProviderKind{ProviderFirecracker}, Image: "ubuntu-2404-x64@verified"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			errs := tc.tier.ImageOptionErrors("tiers[0]")
			if tc.says == "" {
				if len(errs) != 0 {
					t.Fatalf("refused: %v", errs)
				}

				return
			}

			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.says) {
				t.Fatalf("answered %v, want one error saying %q", errs, tc.says)
			}
		})
	}
}

// AN OLDER NODE HANDS `@verified` TO `docker run` AS A REFERENCE, so what holds it back
// asks of the image a Docker node would launch.
func TestTheCatalogueSaysWhetherADockerTierNamesVerified(t *testing.T) {
	t.Parallel()

	docker := []ProviderKind{ProviderDocker}

	for name, tc := range map[string]struct {
		tiers []Tier
		want  bool
	}{
		"none": {tiers: []Tier{{Providers: docker, Image: "ghcr.io/actions/actions-runner:latest"}}},
		"one":  {tiers: []Tier{{Providers: docker, Image: "ubuntu-2404-x64@verified"}}, want: true},
		"in a launch block": {
			tiers: []Tier{{Providers: docker, Launch: map[ProviderKind]TierLaunch{ProviderDocker: {Image: "ubuntu-2404-x64@verified"}}}},
			want:  true,
		},
		"another backend's, which means something else there": {
			tiers: []Tier{{Providers: []ProviderKind{ProviderFirecracker}, Image: "ubuntu-2404-x64@verified"}},
		},
	} {
		if got := CatalogueNamesDockerVerified(tc.tiers); got != tc.want {
			t.Errorf("%s: answered %v, want %v", name, got, tc.want)
		}
	}
}

const dockerNodeConfig = `
server:
  listen: 127.0.0.1:7717
  state_dir: /var/lib/billet/server
  max_vcpu: 14
  max_memory: 26GiB
github:
  org: acme
  app_id: 12345
  installation_id: 67890
  private_key_path: /etc/billet/app.pem
node:
  server_addr: 127.0.0.1:7717
  provider: docker
  state_dir: /var/lib/billet/node
  docker:
    untrusted_isolation: shared-kernel
tiers:
  - label: billet-4vcpu-ubuntu-2404
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: IMAGE
    arch: x64
    trust: untrusted
`

// THE WHOLE LOAD, because a rule refusing a name with an @ in it elsewhere in validation
// would leave the spelling unusable while the unit tests above stayed green.
func TestAFileNamingAVerifiedDockerImageLoads(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ from, to, wantErr string }{
		"the toolset image": {from: "image: IMAGE", to: "image: ubuntu-2404-x64@verified"},
		"the runner image":  {from: "image: IMAGE", to: "image: ghcr.io/actions/actions-runner:latest"},
		"a registry":        {from: "image: IMAGE", to: "image: ghcr.io/a/b@verified", wantErr: "never a registry"},
		"no arch": {from: "image: IMAGE\n    arch: x64", to: "image: ubuntu-2404-x64@verified",
			wantErr: "names its arch"},
	} {
		body := strings.Replace(dockerNodeConfig, tc.from, tc.to, 1)

		_, err := Load(writeConfig(t, body))

		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: answered %v, want %q", name, err, tc.wantErr)
		}
	}
}
