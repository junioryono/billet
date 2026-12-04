package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	appCommit = "0123456789abcdef0123456789abcdef01234567"
	appDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// anApplication is a declaration's canonical encoding, as the control plane records one.
func anApplication(t *testing.T) string {
	t.Helper()

	s, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  db: {class: warm, health: compose}\n  api: {class: checkout, health: none}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	raw, err := s.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	return string(raw)
}

// registerApplicationBuilder registers the workspace host again at the wire an
// application's build needs.
func registerApplicationBuilder(t *testing.T, a *Allocator) {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = ApplicationGoldenWireVersion, ApplicationGoldenWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
}

// A GOLDEN RECORDS THE APPLICATION IT IS BUILT FROM (#518), with the commit it was read at and
// its file's digest, and reads them back; nothing is recorded or charged for one the rules
// refuse, one read at no whole commit, one without its digest, or a browser golden naming one.
func TestAGoldenRecordsTheApplicationItIsBuiltFrom(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	app := anApplication(t)

	repo := func() GoldenBuildRequest {
		return GoldenBuildRequest{
			Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB,
			RequestedBy: "test", Application: app, ApplicationCommit: appCommit, ApplicationDigest: appDigest,
		}
	}

	// ONLY ON A HOST THAT BUILDS AN APPLICATION: one below its wire would build the image
	// alone, so the build waits for a host rather than being placed there. The workspace
	// host registers again just below it, since it registers at the sealed suspends' wire.
	below := testRegistration(wsHost, config.ProviderFirecracker)
	below.VCPU, below.Memory = 8, 16*config.GiB
	below.WireMax, below.WireVersion = ApplicationGoldenWireVersion-1, ApplicationGoldenWireVersion-1
	below.RunsWorkspaces, below.BuildsGoldens, below.GoldenStore = true, true, wsStore

	if _, err := a.RegisterNode(ctx, below); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if _, _, err := a.RequestGoldenBuild(ctx, repo()); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("an application's build on a host below its wire: %v, want ErrNoCapacity", err)
	}

	registerApplicationBuilder(t, a)

	g, _, err := a.RequestGoldenBuild(ctx, repo())
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	read := goldenOf(t, a, g.ID)
	if read.Application != app || read.ApplicationCommit != appCommit || read.ApplicationDigest != appDigest {
		t.Fatalf("the golden reads application %q at %q, %q", read.Application, read.ApplicationCommit,
			read.ApplicationDigest)
	}

	if _, err := goldenspec.Decode([]byte(read.Application)); err != nil {
		t.Fatalf("the recorded application does not read back: %v", err)
	}

	listed, err := a.UnsettledGoldens(ctx)
	if err != nil || len(listed) != 1 || listed[0].Application != app {
		t.Fatalf("UnsettledGoldens: %v, %+v", err, listed)
	}

	before := usedOf(t, a)

	for name, mutate := range map[string]func(*GoldenBuildRequest){
		"an application the rules refuse": func(r *GoldenBuildRequest) { r.Application = `{"version":2}` },
		"no whole commit":                 func(r *GoldenBuildRequest) { r.ApplicationCommit = "main" },
		"a commit in capitals":            func(r *GoldenBuildRequest) { r.ApplicationCommit = strings.ToUpper(appCommit) },
		"no digest":                       func(r *GoldenBuildRequest) { r.ApplicationDigest = "" },
		"a commit with no application":    func(r *GoldenBuildRequest) { r.Application = "" },
		"a browser golden naming one": func(r *GoldenBuildRequest) {
			r.Kind, r.Scope, r.RepositoryID, r.Image = workspace.GoldenBrowser, "", 0, browserImage
		},
	} {
		req := repo()
		mutate(&req)

		if _, _, err := a.RequestGoldenBuild(ctx, req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s: RequestGoldenBuild = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if after := usedOf(t, a); after != before {
		t.Errorf("a refused build charged %+v, from %+v", after, before)
	}

	plain, _, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild of the image alone: %v", err)
	}

	if got := goldenOf(t, a, plain.ID); got.Application != "" || got.ApplicationCommit != "" {
		t.Errorf("a golden of its image alone records application %q at %q", got.Application, got.ApplicationCommit)
	}
}
