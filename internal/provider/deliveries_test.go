package provider

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/workspacesecret"
)

func deliveries() WorkspaceDeliveries {
	return WorkspaceDeliveries{
		RepositoryToken: &agentauth.RepositoryToken{Repository: "acme/web", Token: "ghs_TOKEN-DO-NOT-LEAK",
			Expiration: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		Secrets: &guestsecrets.Set{Epoch: 1, Sequence: 1, Entries: []workspacesecret.Delivered{{
			Target: workspacesecret.TargetEnv, Name: "API_KEY",
			Value: workspacesecret.NewValue([]byte("VALUE-DO-NOT-LEAK")),
		}}},
		Home: &agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &agentauth.Home{
			FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
			Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
			FS:       "homes", Path: "/volumes/billet/h0/x", Entity: "billet-home-homes-billet-h0",
			Key: "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA==",
		}},
	}
}

// SECRETS ARE NEVER NAMED IN THE GUEST'S METADATA (#1008): an agent compares the kinds
// byte for byte and stops on one it does not know, and a set reaches the receiver over
// vsock, so the document an older agent reads is the one it always read.
func TestSecretsAreNeverNamedInTheGuestsMetadata(t *testing.T) {
	t.Parallel()

	d := deliveries()
	if got := d.KindsDocument(); got != `[{"kind":"repository-token"}]` {
		t.Errorf("the kinds document is %s, want the token's alone", got)
	}

	d.RepositoryToken = nil
	if got := d.KindsDocument(); got != "[]" {
		t.Errorf("a set alone names %s, want nothing", got)
	}
}

// A RESTORE IS HANDED NO SECRET: it runs before the fork is proved unique, so the set
// is withheld whole, as the token is.
func TestARestoreIsHandedNoSecret(t *testing.T) {
	t.Parallel()

	original := deliveries()

	withheld := original.Withheld()
	if withheld.Secrets != nil {
		t.Error("a restore's deliveries carry the set")
	}

	if withheld.RepositoryToken == nil || withheld.RepositoryToken.Token != "" {
		t.Error("a restore's deliveries do not withhold the token as before")
	}

	// A HOME'S KIND STAYS, so the restore's metadata says one comes, and its key goes.
	if withheld.Home == nil || withheld.Home.Kind != agentauth.HomeKindCephFS || withheld.Home.Ceph != nil {
		t.Errorf("a restore's deliveries hold the home as %v, want its kind alone", withheld.Home)
	}

	// THE DELIVERIES IT WAS ASKED OF KEEP THEIR HOME WHOLE: what the provider pushes later.
	if original.Home == nil || original.Home.Ceph == nil || original.Home.Ceph.Key.Reveal() == "" {
		t.Error("withholding changed the deliveries it was asked of")
	}
}

// THE DELIVERIES RENDER BY THEIR KINDS AND COUNT, never a value.
func TestDeliveriesRenderNoValue(t *testing.T) {
	t.Parallel()

	d := deliveries()

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", d, d, d, d), string(raw)} {
		if strings.Contains(out, "VALUE-DO-NOT-LEAK") || strings.Contains(out, "ghs_TOKEN") ||
			strings.Contains(out, "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA==") {
			t.Errorf("the deliveries rendered a value: %s", out)
		}

		if !strings.Contains(out, "secrets:1,home:cephfs") {
			t.Errorf("the deliveries do not say they carry a set: %s", out)
		}
	}
}
