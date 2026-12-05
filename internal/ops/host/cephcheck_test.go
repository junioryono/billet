package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A COMPUTE HOST WITH NO rbd FAILS THE CHECK.
//
// Only a firecracker node may carry a `node.ceph` block, so a file that has one
// always describes a machine meant to run jobs — and one without the client
// package cannot map a single volume. Reporting it and exiting zero would make
// `billet check` say a host is fine when nothing on it can launch, which is the
// opposite of what the command is for.
//
// A control plane is unaffected and needs no case here: with no node section
// cmdCheck never reaches this function.
//
// This test exists because the package-level one exercises `ceph.New`, and a
// mutation restoring the old "print unverified, return nil" behaviour in the CLI
// leaves that one green.
func TestAHostWithNoRBDFailsTheCheck(t *testing.T) {
	// Not parallel: it edits PATH, which is process-global and which t.Setenv
	// refuses to touch in a parallel test for exactly that reason.
	t.Setenv("PATH", filepath.Join(t.TempDir(), "empty"))

	err := checkCephCluster(t.Context(), processEnv(), &config.CephConfig{
		User:      config.DefaultCephUser,
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}, 0)
	if err == nil {
		t.Fatal("checkCephCluster reported success on a host with no rbd command")
	}

	if !errors.Is(err, ceph.ErrNoClient) {
		t.Errorf("the failure is not ErrNoClient, so a caller cannot tell it from an unreachable "+
			"cluster: %v", err)
	}

	// The pools, because the operator's next question is which cluster this file
	// was talking about, and the remedy, because it is the whole point of failing
	// here rather than at the first job.
	for _, want := range []string{"billet-images", "billet-cache", "ceph-common"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not carry %q: %v", want, err)
		}
	}

	// SAID ONCE. Every wrapper renders the message beneath it, so naming the
	// package at both layers put the same remedy on the terminal twice in one
	// sentence.
	if n := strings.Count(err.Error(), "ceph-common"); n != 1 {
		t.Errorf("the remedy appears %d times in one sentence: %v", n, err)
	}
}

// A CONFIG THE CHECK CANNOT ACT ON AT ALL IS REFUSED BEFORE THE PATH LOOKUP.
//
// `billet check` is reachable with a config that never went through Load — a
// caller building one, or a future command doing so — and the constructor is what
// re-applies the rules there. An identity of `admin` must not reach a cluster
// merely because rbd happened to be installed.
func TestTheCheckRefusesAnAdministratorBeforeItLooksForRBD(t *testing.T) {
	t.Setenv("PATH", filepath.Join(t.TempDir(), "empty"))

	err := checkCephCluster(t.Context(), processEnv(), &config.CephConfig{
		User:      "admin",
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}, 0)
	if err == nil {
		t.Fatal("checkCephCluster accepted an admin identity")
	}

	if errors.Is(err, ceph.ErrNoClient) {
		t.Errorf("the refusal was about the missing binary rather than the identity: %v", err)
	}

	if !strings.Contains(err.Error(), "can delete the pools") {
		t.Errorf("the error does not explain the refusal: %v", err)
	}
}

// THE COMMAND CALLS IT, which is a different claim from "the helper works".
//
// Deleting cmdCheck's call leaves every helper-level test above green while
// `billet check` reports a healthy host that cannot map a volume — the exact
// regression this whole preflight exists to prevent, reintroduced by a deletion no
// test would notice.
func TestBilletCheckActuallyChecksTheCluster(t *testing.T) {
	// Not parallel: PATH is process-global.
	dir := t.TempDir()
	t.Setenv("PATH", filepath.Join(dir, "empty"))

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}

	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}), 0o600); err != nil {
		t.Fatalf("write the key: %v", err)
	}

	// SEEDED, as writeCheckConfig's is: a check that migrated an empty ledger
	// spent its open's thirty-second startup budget on a loaded runner, which
	// read as some other failure than the missing client (#188, CI 2026-10-04
	// and 2026-10-12).
	ledgertest.Seed(t, filepath.Join(dir, "server"))

	cfgPath := filepath.Join(dir, "billet.yaml")
	body := fmt.Sprintf(`server:
  listen: 127.0.0.1:7717
  state_dir: %s
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 1
  private_key_path: %s
node:
  name: epyc-1
  server_addr: 127.0.0.1:7717
  provider: firecracker
  state_dir: %s
  firecracker:
    kernel_image: /var/lib/billet/vmlinux
    bridge: br0
  ceph:
    image_pool: billet-images
    cache_pool: billet-cache
tiers:
  - label: billet-4vcpu
    provider: firecracker
    vcpu: 4
    memory: 16GiB
    image: ubuntu-2404-x64
`, filepath.Join(dir, "server"), keyPath, filepath.Join(dir, "node"))

	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	stubGitHubUnverifiable(t)
	err = Check(t.Context(), processEnv(), []string{"--config", cfgPath})
	if err == nil {
		t.Fatal("billet check passed a firecracker host with no rbd command")
	}

	if !errors.Is(err, ceph.ErrNoClient) {
		t.Errorf("the failure is not the missing client, so `billet check` may have stopped for "+
			"some other reason and never reached the cluster at all: %v", err)
	}
}

// A CLUSTER THAT ANSWERS "NO" FAILS THE CHECK TOO.
//
// The sibling of TestAHostWithNoRBDFailsTheCheck, and it exists for the same
// reason: `fmt.Println(err); return nil` on this branch leaves every other test
// here green while `billet check` reports a healthy host whose pools it could not
// read. One branch being guarded says nothing about the one below it.
func TestAClusterThatRefusesFailsTheCheck(t *testing.T) {
	// Not parallel: PATH is process-global.
	dir := t.TempDir()

	// Stand-ins for both commands, answering the way a real cluster does when the
	// identity is not permitted. The preflight shells out, so this is the whole
	// seam — and BOTH are needed, or the check fails on the missing binary instead
	// and this test passes for the wrong reason.
	script := "#!/bin/sh\necho 'rbd: listing images failed: (1) Operation not permitted' >&2\nexit 1\n"
	for _, name := range []string{"rbd", "ceph"} {
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatalf("write the %s stub: %v", name, err)
		}
	}

	t.Setenv("PATH", dir)

	err := checkCephCluster(t.Context(), processEnv(), &config.CephConfig{
		User:      config.DefaultCephUser,
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}, 0)
	if err == nil {
		t.Fatal("checkCephCluster reported success against a cluster that refused it")
	}

	if errors.Is(err, ceph.ErrNoClient) {
		t.Errorf("the stub was not used; the failure is a missing binary: %v", err)
	}

	// Which pool, as whom, and what the cluster actually said — an operator with
	// "the check failed" and none of those three has nowhere to start.
	for _, want := range []string{"billet-images", "client.billet", "Operation not permitted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not carry %q: %v", want, err)
		}
	}
}

// stubCluster puts a fake rbd and ceph on PATH, answering as a cluster would.
//
// The preflight shells out, so this is the whole seam — and BOTH commands have to
// exist, or the check fails on the missing binary and every case here passes for
// the wrong reason.
func stubCluster(t *testing.T, minCompat string) {
	t.Helper()

	dir := t.TempDir()

	// rbd answers an empty pool; ceph answers the release, and a pool listing for
	// anything else it is asked.
	scripts := map[string]string{
		"rbd": "#!/bin/sh\necho '[]'\n",
		"ceph": "#!/bin/sh\n" +
			"for a in \"$@\"; do\n" +
			"  if [ \"$a\" = get-require-min-compat-client ]; then printf '%s\\n' '" + minCompat + "'; exit 0; fi\n" +
			"done\n" +
			"echo '[{\"pool_name\":\"billet-images\",\"size\":2,\"min_size\":1}," +
			"{\"pool_name\":\"billet-cache\",\"size\":2,\"min_size\":1}]'\n",
	}

	for name, body := range scripts {
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatalf("write the %s stub: %v", name, err)
		}
	}

	t.Setenv("PATH", dir)
}

// A CLUSTER THAT WOULD CLONE THE OLD WAY FAILS THE CHECK.
//
// The refusal lives in the ceph package; this is the assertion that the CLI acts
// on it rather than printing it and carrying on — the same gap the missing-binary
// branch had, one branch down.
func TestACloneV1ClusterFailsTheCheck(t *testing.T) {
	stubCluster(t, "luminous")

	err := checkCephCluster(t.Context(), processEnv(), &config.CephConfig{
		User:      config.DefaultCephUser,
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}, 0)
	if err == nil {
		t.Fatal("checkCephCluster accepted a cluster that would clone the old way")
	}

	if !errors.Is(err, ceph.ErrCloneV1) {
		t.Errorf("the failure is not ErrCloneV1: %v", err)
	}

	if !strings.Contains(err.Error(), "set-require-min-compat-client mimic") {
		t.Errorf("the error does not carry the command that fixes it: %v", err)
	}
}

// THE CHECK SAYS HOW FULL THE CACHE POOL IS, and a fill it cannot read is said and
// fails nothing: the stub answers `ceph df` with a pool listing rather than usage,
// so the line must say it could not tell, and the check must still pass (#798).
func TestTheCheckSaysHowFullTheCachePoolIs(t *testing.T) {
	stubCluster(t, "mimic")

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
	cfg := &config.CephConfig{
		User:      config.DefaultCephUser,
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}
	if err := checkCephCluster(t.Context(), env, cfg, config.DefaultCachePoolFillPercent); err != nil {
		t.Fatalf("an unreadable fill failed the check: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "pool     UNCHECKED: could not read how full billet-cache is") {
		t.Fatalf("the check did not say it could not read the cache pool's fill:\n%s", out.String())
	}

	// A NODE THAT KEEPS ITS CACHES IN NO CEPH CACHE POOL is not told about one.
	out.Reset()
	if err := checkCephCluster(t.Context(), env, cfg, 0); err != nil {
		t.Fatalf("the check of a node with no cache pool failed: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "pool     ") {
		t.Errorf("the check said a cache pool's fill to a node that keeps its caches in none:\n%s", out.String())
	}
}

// fixedFill is a cache pool whose fill, ceiling and target are known.
type fixedFill struct {
	fill, ceiling, target float64
	ceilingErr, err       error
	// unread is a ceiling not read with no reason given, as a zero reading's.
	unread bool
}

func (f fixedFill) PoolFill(context.Context) (ceph.PoolReading, error) {
	return ceph.PoolReading{Fill: f.fill, Ceiling: f.ceiling, CeilingRead: f.ceilingErr == nil && !f.unread,
		CeilingUnread: f.ceilingErr}, f.err
}

func (f fixedFill) FillTarget() float64 {
	if f.target == 0 {
		return 0.75
	}

	return f.target
}

func (f fixedFill) Threshold(reading ceph.PoolReading) float64 {
	if reading.CeilingRead && reading.Ceiling < f.FillTarget() {
		return reading.Ceiling
	}

	return f.FillTarget()
}

// THE FILL IS SAID AGAINST WHERE EVICTION STARTS, and warned of at or past it.
func TestTheCachePoolFillIsSaidAgainstWhereEvictionStarts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		fill fixedFill
		want string
	}{
		{"below", fixedFill{fill: 0.5, ceiling: 0.87},
			"ceiling  billet-cache would reach Ceph's nearfull at 87% full\n" +
				"pool     billet-cache is 50% full (eviction under pressure starts at 75%)\n"},
		{"at the threshold", fixedFill{fill: 0.75, ceiling: 0.87},
			"ceiling  billet-cache would reach Ceph's nearfull at 87% full\npool     WARNING: billet-cache is 75% full, at or past the 75%"},
		{"a configured target", fixedFill{fill: 0.5, ceiling: 0.87, target: 0.4},
			"ceiling  billet-cache would reach Ceph's nearfull at 87% full\npool     WARNING: billet-cache is 50% full, at or past the 40%"},
		{"a lower ceiling binds", fixedFill{fill: 0.6, ceiling: 0.55},
			"ceiling  WARNING: billet-cache would reach Ceph's nearfull at 55% full, below the configured 75%, " +
				"so the node evicts from 55%\npool     WARNING: billet-cache is 60% full, at or past the 55%"},
		{"past nearfull already", fixedFill{fill: 0.3, ceiling: 0},
			"ceiling  WARNING: the fullest OSD billet-cache maps to is past Ceph's nearfull already, so the node " +
				"evicts at any fill\npool     WARNING: billet-cache is 30% full, at or past the 0%"},
		{"a ceiling it cannot tell", fixedFill{fill: 0.5, ceilingErr: errors.New("two device classes")},
			"ceiling  UNCHECKED: could not tell the fill at which billet-cache reaches Ceph's nearfull " +
				"(two device classes); the node evicts at its configured 75% alone\n" +
				"pool     billet-cache is 50% full (eviction under pressure starts at 75%)\n"},
		{"a ceiling not read", fixedFill{fill: 0.5, unread: true},
			"ceiling  UNCHECKED: could not tell the fill at which billet-cache reaches Ceph's nearfull (it was not " +
				"read); the node evicts at its configured 75% alone\n"},
		{"unreadable", fixedFill{err: errors.New("ceph df refused")}, "pool     UNCHECKED: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			reportCachePoolFill(t.Context(), cli.Env{Stdout: &out}, &config.CephConfig{CachePool: "billet-cache"}, tc.fill)

			if !strings.HasPrefix(out.String(), tc.want) {
				t.Fatalf("reported %q, want it to begin %q", out.String(), tc.want)
			}
		})
	}
}

// ...AND ONE THAT WOULD NOT, PASSES. The other direction, because a check that
// refused every cluster would satisfy the case above while making the storage
// unusable everywhere.
func TestACloneV2ClusterPassesTheCheck(t *testing.T) {
	stubCluster(t, "mimic")

	if err := checkCephCluster(t.Context(), processEnv(), &config.CephConfig{
		User:      config.DefaultCephUser,
		ImagePool: "billet-images",
		CachePool: "billet-cache",
	}, 0); err != nil {
		t.Fatalf("checkCephCluster refused a cluster configured for clone v2: %v", err)
	}
}

// THE CHECK READS THE POOL AGAINST THE FILL ITS CONFIG SETS (#1524): check.go hands
// checkCephCluster the node's effective fill, and checkCephCluster builds its store with it.
func TestTheCheckReadsThePoolAgainstTheConfiguredFill(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	handed, built := false, false

	for _, file := range []string{"check.go", "preflight.go"} {
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		ast.Inspect(parsed, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			if fun, ok := call.Fun.(*ast.Ident); ok && fun.Name == "checkCephCluster" && len(call.Args) == 4 {
				handed = handed || types.ExprString(call.Args[3]) == "cfg.Node.CachePoolFillPercent()"
			}

			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && types.ExprString(sel) == "ceph.New" && len(call.Args) == 2 {
				built = built || types.ExprString(call.Args[1]) == "ceph.WithPoolFillPercent(fillPercent)"
			}

			return true
		})
	}

	if !handed || !built {
		t.Errorf("the check is handed the configured fill %t, and builds its store with it %t; want both", handed, built)
	}
}
