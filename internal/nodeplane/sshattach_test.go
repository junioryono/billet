package nodeplane

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

var testGateway = nodeapi.SSHAttachSpec{Host: "ci.example.com", Port: 2222,
	HostKey: "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"}

// launchedTier launches testLease on a plane with the gateway given and one tier, to a
// node registered at version, and answers the tier shape the launch carried.
func launchedTier(t *testing.T, tier config.Tier, version int, opts ...Option) *nodeapi.TierSpec {
	t.Helper()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
		append([]Option{WithTierCatalog([]config.Tier{tier}), WithCommandTimeout(5 * time.Second)}, opts...)...)

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		MinVersion: version, Version: version, Node: "n1", Provider: config.ProviderDocker,
		GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment, Incarnation: "i1", VCPU: 8,
		Memory: 32 * config.GiB,
	}); err != nil {
		t.Fatalf("register at wire %d: %v", version, err)
	}

	// THE LAUNCH IS ENDED AND JOINED WHEN THE TEST ENDS: the node never answers, and the test
	// is about what was delivered, so its launch is cancelled and its answer read then.
	launchCtx, cancel := context.WithCancel(t.Context())
	launched := make(chan error, 1)

	go func() { launched <- p.NewRunner().Launch(launchCtx, testLease(), dispatch.Job{RequestID: 7}) }()

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-launched:
			if err == nil {
				t.Error("a launch nobody answered reported success")
			}
		case <-time.After(10 * time.Second):
			t.Error("the launch did not end once cancelled")
		}
	})

	cmd, took, err := p.Poll(t.Context(), "n1", "i1")
	if err != nil || !took || cmd.Kind != nodeapi.CommandLaunch || cmd.Tier == nil {
		t.Fatalf("at wire %d the poll took %+v (took %v, err %v), want the launch", version, cmd, took, err)
	}

	return cmd.Tier
}

// WHERE A TRIGGERING USER REACHES THE VM TRAVELS WITH A LAUNCH (#744), only on a tier that
// lets them and only to a node that speaks it: an older node's guest prints the operator's
// way in and not the user's, and the gateway works the same either way. LITERAL VERSIONS,
// so moving the constant cannot move the boundary.
func TestALaunchCarriesTheSSHGatewayOnlyWhereItShould(t *testing.T) {
	t.Parallel()

	ssh := testTier()
	ssh.Debug = &config.TierDebug{Attach: true, SSH: true}

	operator := testTier()
	operator.Debug = &config.TierDebug{Attach: true}

	if got := launchedTier(t, ssh, nodeapi.VersionSSHAttach, WithSSHAttach(testGateway)).SSH; got == nil || *got != testGateway {
		t.Errorf("a node at VersionSSHAttach on an SSH tier was given %+v, want the gateway", got)
	}

	if got := launchedTier(t, ssh, nodeapi.VersionSSHAttach-1, WithSSHAttach(testGateway)).SSH; got != nil {
		t.Errorf("a node below VersionSSHAttach was given %+v", got)
	}

	if got := launchedTier(t, operator, nodeapi.VersionSSHAttach, WithSSHAttach(testGateway)).SSH; got != nil {
		t.Errorf("a tier that does not let its users in was given %+v", got)
	}

	if got := launchedTier(t, ssh, nodeapi.VersionSSHAttach).SSH; got != nil {
		t.Errorf("a plane with no gateway gave %+v", got)
	}

	bad := testGateway
	bad.Host = "ci.example.com;reboot"

	if got := launchedTier(t, ssh, nodeapi.VersionSSHAttach, WithSSHAttach(bad)).SSH; got != nil {
		t.Errorf("a gateway not of a gateway's shape was carried: %+v", got)
	}
}
