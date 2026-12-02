package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// A HOST'S UPGRADE CLAIM IS KEPT UNDER THE REGISTRATION THAT REPORTED IT (#1256):
// a report from a registration the host has since replaced changes nothing and
// says so, as does one for a host never registered, and the current
// registration's report lands.
func TestAnUpgradeClaimIsKeptOnlyUnderTheCurrentRegistration(t *testing.T) {
	now := time.Now().UTC()
	a, first := withdrawingFleet(t, &now)

	const held = `{"state":"held","kind":"host-upgrade","step":"rolled_back"}`

	if err := a.RecordUpgradeClaim(t.Context(), "epyc-1", first, held); err != nil {
		t.Fatalf("the current registration's report was refused: %v", err)
	}

	_, again := mustRegister(t, a, NodeRegistration{
		Name: "epyc-1", Provider: config.ProviderDocker, VCPU: 16, Memory: 64 * config.GiB, Incarnation: "p2",
	})

	if again == first {
		t.Fatalf("registering again kept epoch %d", first)
	}

	if err := a.RecordUpgradeClaim(t.Context(), "epyc-1", first, held); !errors.Is(err, ErrUpgradeClaimStale) {
		t.Fatalf("a report from a replaced registration answered %v, want ErrUpgradeClaimStale", err)
	}

	if err := a.RecordUpgradeClaim(t.Context(), "never-registered", 1, held); !errors.Is(err, ErrUpgradeClaimStale) {
		t.Fatalf("a report for a host never registered answered %v, want ErrUpgradeClaimStale", err)
	}

	if err := a.RecordUpgradeClaim(t.Context(), "epyc-1", again, held); err != nil {
		t.Fatalf("the new registration's report was refused: %v", err)
	}
}
