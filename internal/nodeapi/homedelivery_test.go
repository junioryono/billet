package nodeapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func aHomeDelivery() WorkspaceDelivery {
	return WorkspaceDelivery{Kind: DeliveryHome, Home: &HomeDelivery{Backend: HomeBackendCephFS,
		Owner: HomeOwner{Org: 4242, User: 9001}}}
}

// A HOME'S DELIVERY IS CHECKED WHOLE (#513): a backend something defines, an owner by
// GitHub's ids, and no other kind's fields; and no other kind carries a home.
func TestAHomeDeliveryIsCheckedWhole(t *testing.T) {
	t.Parallel()

	if err := aHomeDelivery().Check(); err != nil {
		t.Fatalf("a whole home was refused: %v", err)
	}

	for name, c := range map[string]struct {
		change func(*WorkspaceDelivery)
		want   string
	}{
		"no home":            {func(d *WorkspaceDelivery) { d.Home = nil }, "carries no home"},
		"an unknown backend": {func(d *WorkspaceDelivery) { d.Home.Backend = "efs" }, `backend "efs"`},
		"no backend":         {func(d *WorkspaceDelivery) { d.Home.Backend = "" }, "which nothing defines"},
		"no organisation":    {func(d *WorkspaceDelivery) { d.Home.Owner.Org = 0 }, "positive id"},
		"a negative user":    {func(d *WorkspaceDelivery) { d.Home.Owner.User = -1 }, "positive id"},
		"a token's fields":   {func(d *WorkspaceDelivery) { d.Repository = "acme/web" }, "another kind's fields"},
		"a token":            {func(d *WorkspaceDelivery) { d.Token = NewCredential("ghs_x") }, "another kind's fields"},
		"a set": {func(d *WorkspaceDelivery) { d.Secrets = &SecretSet{Epoch: 1, Sequence: 1} },
			"another kind's fields"},
	} {
		d := aHomeDelivery()
		h := *d.Home
		d.Home = &h
		c.change(&d)

		if err := d.Check(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it to say %q", name, err, c.want)
		}
	}

	for name, d := range map[string]WorkspaceDelivery{"a token's": aDelivery(), "a set's": aSecretsDelivery()} {
		d.Home = aHomeDelivery().Home

		if err := d.Check(); err == nil || !strings.Contains(err.Error(), "another kind's fields") {
			t.Errorf("%s delivery carrying a home: %v", name, err)
		}
	}
}

// A HOME TRAVELS AS ITS BACKEND AND ITS OWNER'S IDS, and a capability lists its backends.
func TestAHomeTravelsByItsOwnersIDs(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(aHomeDelivery())
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"kind":"home","home":{"backend":"cephfs","owner":{"org":4242,"user":9001}}}`; string(raw) != want {
		t.Errorf("a home encodes as %s, want %s", raw, want)
	}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "home", *aHomeDelivery().Home)

	if !strings.Contains(logged.String(), `"backend":"cephfs"`) || !strings.Contains(logged.String(), `"user":9001`) {
		t.Errorf("a home logs as %s", logged.String())
	}

	c := WorkspaceCapability{Runs: true, Homes: []HomeBackend{{Kind: HomeBackendCephFS}}}
	if !c.ProvidesHomes(HomeBackendCephFS) || c.ProvidesHomes("efs") || (WorkspaceCapability{}).ProvidesHomes(HomeBackendCephFS) {
		t.Errorf("ProvidesHomes answers wrongly for %+v", c)
	}
}
