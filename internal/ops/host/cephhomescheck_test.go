package host

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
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

// homesFSConfig is a control plane's cephfs homes block.
func homesFSConfig() config.CephFSHomesConfig {
	return config.CephFSHomesConfig{FS: "homes", Group: "billet", User: "billet-homes", Size: config.GiB}
}

// withHomesConf is cfg naming a ceph.conf of the test's own, as the control plane's check
// reads it.
func withHomesConf(t *testing.T, cfg config.CephFSHomesConfig) config.CephFSHomesConfig {
	t.Helper()

	cfg.ConfPath = filepath.Join(t.TempDir(), "ceph.conf")
	if err := os.WriteFile(cfg.ConfPath, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfg
}

// homesCephConfig is a node's ceph block that carries its guests to their homes.
func homesCephConfig() *config.CephConfig {
	return &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache",
		Homes: &config.CephHomesConfig{PublicNetwork: []string{"10.20.0.0/24"}}}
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

	err := reportCephHomes(t.Context(), env, homesFSConfig(), homesAnswer{report: report,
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
	if err := reportCephHomes(t.Context(), env, homesFSConfig(), homesAnswer{report: report}); err != nil {
		t.Errorf("a proved homes setup failed the check: %v", err)
	}

	if !strings.Contains(out.String(), "quota 4GiB") {
		t.Errorf("the report does not show the quota:\n%s", out.String())
	}
}

// A HOMES BLOCK THE CLIENT CANNOT USE FAILS THE CHECK, naming the block; and a keyring this
// account cannot read is said as that, not as a cluster's refusal.
func TestTheHomesCheckRefusesABlockItCannotUse(t *testing.T) {
	stubCluster(t, "mimic")

	cfg := homesFSConfig()
	cfg.User = "admin"

	var out bytes.Buffer

	err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "never the administrator") {
		t.Errorf("an administrator's identity passed: %v", err)
	}

	cfg = withHomesConf(t, homesFSConfig())
	cfg.KeyringPath = filepath.Join(t.TempDir(), "absent.keyring")

	err = checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "keyring cannot be read by this account") {
		t.Errorf("a keyring that is not there passed: %v", err)
	}

	// THE CONF THE CONTROL PLANE WOULD PIN, read as it reads it: one this account cannot read
	// would stop the controller's start, so the check fails on it before asking the cluster.
	cfg = homesFSConfig()
	cfg.ConfPath = filepath.Join(t.TempDir(), "absent.conf")

	err = checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "ceph.conf cannot be read by this account") {
		t.Errorf("a conf that is not there passed: %v", err)
	}
}

// THE CONTROL PLANE'S CHECK ASKS THE CLUSTER, THROUGH THE REAL CLIENT AND THE REPORT: the
// stub cluster answers no CephFS volume, which the homes check reports and fails on.
func TestTheControlPlanesHomesCheckAsksTheCluster(t *testing.T) {
	stubCluster(t, "mimic")

	var out bytes.Buffer

	err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, withHomesConf(t, homesFSConfig()))
	if err == nil || !strings.Contains(err.Error(), "cannot prove a credential home") {
		t.Fatalf("the homes check passed a cluster with no homes volume: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "homes    client.billet-homes -> volume homes, group billet") {
		t.Errorf("the homes report was not printed:\n%s", out.String())
	}
}

// A NODE'S CLUSTER CHECK SAYS ITS HOMES' REACH AND PROVES NO PROVISIONING (#1157): the
// node holds no identity that provisions a home.
func TestTheNodesClusterCheckSaysItsHomesReachAlone(t *testing.T) {
	stubCluster(t, "mimic")

	cfg := homesCephConfig()
	cfg.User = config.DefaultCephUser

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	if err := checkCephCluster(t.Context(), env, cfg); err != nil {
		t.Fatalf("a node carrying homes failed its cluster check: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "reaches [10.20.0.0/24]; the control plane provisions every home") {
		t.Errorf("the node's homes reach was not printed:\n%s", out.String())
	}

	if strings.Contains(out.String(), "client.billet-homes") {
		t.Errorf("a node's check asked about a provisioning identity:\n%s", out.String())
	}
}

type owedAnswer struct {
	n   int64
	err error
}

func (a owedAnswer) OwedComputeHomes(context.Context) (int64, error) { return a.n, a.err }

// THE KEYS OWED THEIR REVOCATION ARE SAID, AND A LEDGER THAT CANNOT SAY IS SAID TOO; none
// owed says nothing.
func TestTheCheckSaysTheHomeKeysOwedTheirRevocation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		a    owedAnswer
		want string
	}{
		{"two owed", owedAnswer{n: 2}, "2 home keys owed their revocation"},
		{"a ledger that cannot say", owedAnswer{err: errors.New("locked")}, "could not read the home keys owed"},
		{"none owed", owedAnswer{}, ""},
	} {
		var out bytes.Buffer

		reportOwedHomeKeys(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, tc.a)

		if (tc.want == "" && out.Len() != 0) || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), tc.want)
		}
	}
}

// THE CONTROL PLANE'S CHECK ASKS THE HOMES' CLUSTER AND SAYS THE KEYS OWED (#1157, #1214):
// neither call can be driven from a check that opens a ledger and reaches a cluster, so the
// call sites are held here, the cluster's skipped on a maintenance probe.
func TestTheControlPlanesCheckAsksAboutCephFSHomes(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatalf("read check.go: %v", err)
	}

	for _, call := range []string{
		"case skipNetworkProbes:\n\t\t\tfmt.Fprintln(env.Stdout, \"homes    the cephfs homes' cluster is not asked during maintenance\")",
		"if err := checkCephHomes(ctx, env, *cfg.Server.Workspaces.Homes.CephFS); err != nil {\n\t\t\t\treturn report, err",
		"reportOwedHomeKeys(ctx, env, a)",
	} {
		if strings.Count(string(body), call) != 1 {
			t.Errorf("check.go does not hold exactly once:\n%s", call)
		}
	}

	// THE OWED KEYS ARE SAID BEFORE EITHER STORE IS ASKED, each of which returns early on what
	// it could not prove: a store this host cannot reach is when the count matters most.
	owed := strings.Index(string(body), "reportOwedHomeKeys(ctx, env, a)")
	for _, probe := range []string{"checkEFSHomes(ctx, env, cfg, a, skipNetworkProbes)", "checkCephHomes(ctx, env, "} {
		if at := strings.Index(string(body), probe); owed < 0 || at < 0 || owed > at {
			t.Errorf("check.go says the owed keys at %d, after %s at %d", owed, probe, at)
		}
	}
}

// THE CONTROL PLANE'S HOMES CHECK ASKS THE CLUSTER THROUGH ONE SNAPSHOT OF ITS CONF, as the
// controller does: every command names the same private copy, never the operator's file, so a
// conf replaced while the check runs cannot join two clusters' answers in one report.
func TestTheHomesCheckAsksThroughOneSnapshotOfTheConf(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "confs")

	// THE STUB NOTES THE CONF EACH COMMAND NAMES, AND WHAT IT HOLDS, and answers every command
	// with the homes volume, so the check goes on asking past its first question and fails
	// only on what the rest could not prove.
	stub := "#!/bin/sh\nnext=\nfor a in \"$@\"; do\n" +
		"  if [ \"$next\" = 1 ]; then printf '%s %s\\n' \"$a\" \"$(/usr/bin/head -n 1 \"$a\")\" >> " + log + "; next=; fi\n" +
		"  if [ \"$a\" = --conf ]; then next=1; fi\n" +
		"done\necho '[{\"name\":\"homes\",\"metadata_pool\":\"homes.meta\",\"data_pools\":[\"homes.data\"]}]'\n"
	if err := forkSafeWriteFile(filepath.Join(dir, "ceph"), []byte(stub), 0o700); err != nil {
		t.Fatalf("write the ceph stub: %v", err)
	}

	t.Setenv("PATH", dir)

	cfg := withHomesConf(t, homesFSConfig())

	var out bytes.Buffer
	if err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg); err == nil {
		t.Fatalf("a cluster that answers every question with a volume list passed:\n%s", out.String())
	} else if !strings.Contains(err.Error(), "cannot prove a credential home") {
		t.Fatalf("the check failed before the cluster's answers were judged: %v", err)
	}

	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no command named a conf: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("the check asked %d commands, want several to compare: %q", len(lines), raw)
	}

	first := strings.Fields(lines[0])[0]

	for _, line := range lines {
		path, held, _ := strings.Cut(line, " ")
		if path != first || path == cfg.ConfPath || held != "[global]" {
			t.Errorf("a command named %s holding %q; want every command to name one copy, not %s, of the conf",
				path, held, cfg.ConfPath)
		}
	}

	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the check left its copy of the conf at %s: %v", first, err)
	}
}
