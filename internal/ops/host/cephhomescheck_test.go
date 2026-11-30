package host

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

type homesAnswer struct {
	report ceph.HomesReport
	err    error
}

func (a homesAnswer) Check(context.Context) (ceph.HomesReport, error) { return a.report, a.err }

func homesCephConfig() *config.CephConfig {
	return &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache",
		Homes: &config.CephHomesConfig{FS: "homes", Group: "billet", User: "billet-homes", Size: config.GiB,
			PublicNetwork: []string{"10.20.0.0/24"}}}
}

// WHAT THE HOMES CHECK FOUND IS PRINTED EITHER WAY, AND WHAT IT COULD NOT PROVE FAILS
// `billet check`.
func TestTheHomesCheckPrintsWhatItFoundAndFailsWhatItCouldNotProve(t *testing.T) {
	t.Parallel()

	report := ceph.HomesReport{FS: "homes", Group: "billet", DataPools: []string{"cephfs.homes.data"},
		PoolQuota: map[string]int64{"cephfs.homes.data": 0},
		Monitors:  []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")}}

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out}

	err := reportCephHomes(t.Context(), env, homesCephConfig(), homesAnswer{report: report,
		err: errors.New("the homes data pool cephfs.homes.data has no quota")})
	if err == nil || !strings.Contains(err.Error(), "no quota") {
		t.Errorf("a pool without a quota passed the check: %v", err)
	}

	for _, want := range []string{"client.billet-homes", "volume homes, group billet", "cephfs.homes.data: NO QUOTA",
		"10.20.0.5:3300"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, out.String())
		}
	}

	out.Reset()

	report.PoolQuota["cephfs.homes.data"] = 4 << 30
	if err := reportCephHomes(t.Context(), env, homesCephConfig(), homesAnswer{report: report}); err != nil {
		t.Errorf("a proved homes setup failed the check: %v", err)
	}

	if !strings.Contains(out.String(), "quota 4GiB") {
		t.Errorf("the report does not show the quota:\n%s", out.String())
	}
}

// A HOMES BLOCK THE CLIENT CANNOT USE FAILS THE CHECK, naming the block.
func TestTheHomesCheckRefusesABlockItCannotUse(t *testing.T) {
	t.Parallel()

	cfg := homesCephConfig()
	cfg.Homes.User = "admin"

	var out bytes.Buffer

	err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "never the administrator") {
		t.Errorf("an administrator's identity passed: %v", err)
	}
}

// `billet check` REACHES THE HOMES CHECK FROM THE CLUSTER'S: a node.ceph block with
// homes is checked for them, and one the homes client refuses fails the check.
func TestTheClusterCheckAsksAboutHomes(t *testing.T) {
	stubCluster(t, "mimic")

	cfg := homesCephConfig()
	cfg.User = config.DefaultCephUser

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	// THROUGH THE REAL CLIENT AND THE REPORT: the stub cluster answers no CephFS volume,
	// which the homes check reports and fails on.
	err := checkCephCluster(t.Context(), env, cfg)
	if err == nil || !strings.Contains(err.Error(), "cannot prove a credential home") {
		t.Fatalf("the cluster check passed without asking about homes: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "homes    client.billet-homes -> volume homes, group billet") {
		t.Errorf("the homes report was not printed:\n%s", out.String())
	}

	cfg.Homes = nil
	if err := checkCephCluster(t.Context(), env, cfg); err != nil {
		t.Errorf("a node without homes failed for them: %v", err)
	}
}
