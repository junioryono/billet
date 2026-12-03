package alloc

import (
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A GOLDEN RECORDS THE DEFAULT NETWORK ITS BUILD NAMED (#1013), which reads back as it was
// asked, from the golden read alone and from every listing; one naming none records none;
// and nothing is recorded or charged for a network no node could apply, or for a browser
// golden naming one, whose sessions take no workspace's network.
func TestAGoldenRecordsTheDefaultNetworkItsBuildNamed(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	declared := workspace.Network{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000, 3001}}

	g, _, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
		Network: &declared,
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	read := goldenOf(t, a, g.ID)

	listed, err := a.Goldens(ctx, true, 10)
	if err != nil || len(listed) != 1 {
		t.Fatalf("Goldens: %v, %d", err, len(listed))
	}

	unsettled, err := a.UnsettledGoldens(ctx)
	if err != nil || len(unsettled) != 1 {
		t.Fatalf("UnsettledGoldens: %v, %d", err, len(unsettled))
	}

	for where, raw := range map[string]string{"read": read.Network, "listed": listed[0].Network,
		"unsettled": unsettled[0].Network, "answered": g.Network} {
		got, err := workspace.ParseNetwork(raw)
		if err != nil || !slices.Equal(got.Allow, declared.Allow) || !slices.Equal(got.PreviewPorts, declared.PreviewPorts) {
			t.Errorf("the golden %s records network %q (%v), want %+v", where, raw, err, declared)
		}
	}

	none, _, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild naming no network: %v", err)
	}

	if got := goldenOf(t, a, none.ID).Network; got != "" {
		t.Errorf("a golden built naming no network records %q", got)
	}

	before := usedOf(t, a)

	for name, req := range map[string]GoldenBuildRequest{
		"a list no node could apply": {
			Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB,
			RequestedBy: "test", Network: &workspace.Network{Allow: []string{"not a name!"}},
		},
		"a browser golden naming one": {
			Kind: workspace.GoldenBrowser, Image: browserImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
			Network: &workspace.Network{Allow: []string{}, PreviewPorts: []uint16{3000}},
		},
	} {
		if _, _, err := a.RequestGoldenBuild(ctx, req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s: RequestGoldenBuild = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if after := usedOf(t, a); after != before {
		t.Errorf("a refused build charged %+v, from %+v", after, before)
	}

	all, err := a.Goldens(ctx, true, 10)
	if err != nil || len(all) != 2 {
		t.Errorf("after two refusals the ledger holds %d goldens (%v), want the two recorded", len(all), err)
	}
}
