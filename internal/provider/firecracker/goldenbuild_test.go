package firecracker

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
)

// aGoldenBuild is a golden build that should be accepted: a trusted microVM with
// nothing per-lease in it.
func aGoldenBuild() provider.Spec {
	spec := aSpec()
	spec.Workload = provider.WorkloadGoldenBuild
	spec.JITConfig, spec.Command = "", nil

	return spec
}

// A GOLDEN BUILD CARRIES NOTHING EVERY FORK WOULD RESUME HOLDING (ADR-017): each
// per-lease field is refused, and so is work that is not trusted; with none of them it
// is accepted.
func TestAGoldenBuildIsRefusedAnythingPerLease(t *testing.T) {
	t.Parallel()

	if err := checkSpec(aGoldenBuild()); err != nil {
		t.Fatalf("checkSpec of a golden build with nothing per-lease = %v", err)
	}

	for _, tc := range []struct {
		name string
		edit func(*provider.Spec)
		says string
	}{
		{"untrusted work", func(s *provider.Spec) { s.Trust = provider.TrustUntrusted }, "only trusted work"},
		{"unclassified work", func(s *provider.Spec) { s.Trust = provider.TrustUnknown }, "only trusted work"},
		{"a registration", func(s *provider.Spec) { s.JITConfig = theCredential }, "registration"},
		{"a command", func(s *provider.Spec) { s.Command = []string{"./run.sh"} }, "with a command"},
		{"a cache session", func(s *provider.Spec) {
			s.CacheEndpoint, s.CacheToken = "http://172.31.0.1:7718", "bearer"
			s.BuildKitCacheMountLimit = config.GiB
		}, "cache session"},
		{"a cache token alone", func(s *provider.Spec) { s.CacheToken = "bearer" }, "cache session"},
		{"cache volumes", func(s *provider.Spec) {
			s.Volumes = []provider.VolumeMount{{Device: "/dev/rbd3"}}
		}, "cache volumes"},
		{"an interception proxy", func(s *provider.Spec) {
			s.ActionsProxy, s.ActionsCAPEM = "proxy", "pem"
		}, "interception"},
		{"registry mirrors", func(s *provider.Spec) {
			s.RegistryMirrors = config.RegistryMirrors{
				DockerIO: "https://docker-cache.example", GHCRIO: "https://ghcr-cache.example",
				QuayIO: "https://quay-cache.example",
			}
		}, "registry mirrors"},
		{"a mirror authority alone", func(s *provider.Spec) { s.RegistryMirrorsCA = "pem" }, "registry mirrors"},
		{"a monitor", func(s *provider.Spec) { s.GuestMonitor = true }, "monitor"},
		{"a terminal", func(s *provider.Spec) { s.GuestAttach = true }, "terminal"},
		{"a network policy", func(s *provider.Spec) { s.Egress = egress.Observe() }, "network policy"},
		{"a completion root", func(s *provider.Spec) { s.CompletionRoot = true }, "completion root"},
	} {
		spec := aGoldenBuild()
		tc.edit(&spec)

		if err := checkSpec(spec); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("checkSpec of a golden build with %s = %v, want a refusal saying %q", tc.name, err, tc.says)
		}
	}
}

// A WORKLOAD THIS BACKEND DOES NOT KNOW IS REFUSED, never run as a job.
func TestAnUnknownWorkloadIsRefused(t *testing.T) {
	t.Parallel()

	spec := aSpec()
	spec.Workload = provider.WorkloadGoldenBuild + 7

	if err := checkSpec(spec); err == nil || !strings.Contains(err.Error(), "does not know") {
		t.Errorf("checkSpec of an unknown workload = %v, want a refusal", err)
	}
}

// A JOB STILL NEEDS ITS REGISTRATION AND ITS COMMAND: the golden build's rules relax
// nothing for a job.
func TestAJobStillNeedsItsRegistrationAndCommand(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*provider.Spec){
		"no registration":  func(s *provider.Spec) { s.JITConfig = "" },
		"no command":       func(s *provider.Spec) { s.Command = nil },
		"an empty program": func(s *provider.Spec) { s.Command = []string{""} },
	} {
		spec := aSpec()
		edit(&spec)

		if err := checkSpec(spec); err == nil {
			t.Errorf("checkSpec of a job with %s accepted it", name)
		}
	}
}
