package host

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/thinpool"
)

var pooledConfig = &config.Config{Node: &config.NodeConfig{Firecracker: &config.FirecrackerConfig{
	RootPool: &config.RootPoolConfig{Metadata: "/dev/disk/by-partlabel/billet-thin-metadata",
		Data: "/dev/disk/by-partlabel/billet-thin-data", FillLimitPercent: 85},
}}}

// fakeRootPool answers the check's questions, and records which devices each read
// was asked of.
type fakeRootPool struct {
	proveErr error
	active   bool
	has      bool
	status   string
	asked    []string
}

func (f *fakeRootPool) ops() rootPoolOps {
	return rootPoolOps{
		prove: func(context.Context, thinpool.Runner, *thinpool.Pool) (thinpool.Proved, error) {
			f.asked = append(f.asked, "prove")
			if f.proveErr != nil {
				return thinpool.Proved{}, f.proveErr
			}

			return thinpool.Proved{Metadata: "/dev/nvme1n1p1", Data: "/dev/nvme1n1p2", DiskSeq: "9"}, nil
		},
		active: func(p *thinpool.Pool, _ context.Context) (bool, error) {
			f.asked = append(f.asked, "active "+p.Metadata+" "+p.Data)

			return f.active, nil
		},
		hasPool: func(p *thinpool.Pool, _ context.Context) (bool, error) {
			f.asked = append(f.asked, "has "+p.Metadata)

			return f.has, nil
		},
		observe: func(p *thinpool.Pool, _ context.Context) (thinpool.Status, error) {
			f.asked = append(f.asked, "observe "+p.Metadata)

			return thinpool.ParseStatus(f.status)
		},
	}
}

const healthyPool = "0 2097152 thin-pool 1 1024/4096 8192/16384 - rw discard_passdown error_if_no_space - 1024"

func checkPool(t *testing.T, cfg *config.Config, root bool, f *fakeRootPool) (string, error) {
	t.Helper()

	// A NODE'S STATE DIRECTORY OF ITS OWN, as a validated config always names one: the
	// check reads its records there.
	if cfg.Node.StateDir == "" {
		node := *cfg.Node
		node.StateDir = t.TempDir()
		cfg = &config.Config{Node: &node}
	}

	var out bytes.Buffer
	run := func(context.Context, string, ...string) ([]byte, error) {
		t.Error("the check ran a command of its own")

		return nil, nil
	}

	err := checkRootPool(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, run, root, f.ops())

	return out.String(), err
}

// AN ACTIVE POOL ON A PROVED DRIVE IS REPORTED BY ITS FILL AGAINST THE LIMIT, READ
// FROM THE PROVED DEVICES, NOT THE CONFIGURED LINKS.
func TestTheRootPoolCheckReportsAnActivePoolsFill(t *testing.T) {
	t.Parallel()

	f := &fakeRootPool{active: true, status: healthyPool}

	out, err := checkPool(t, pooledConfig, true, f)
	if err != nil || !strings.Contains(out, "data 50%, metadata 25% full against a launch limit of 85%") {
		t.Fatalf("the check answered %v and printed %q", err, out)
	}

	if strings.Join(f.asked, "|") != "prove|active /dev/nvme1n1p1 /dev/nvme1n1p2|observe /dev/nvme1n1p1" {
		t.Errorf("the check asked %v", f.asked)
	}
}

// A POOL THAT CANNOT TAKE A GUEST FAILS THE CHECK, AND A FAILED ONE'S FILL IS NEVER
// SHOWN AS FULL.
func TestTheRootPoolCheckFailsAPoolThatCannotTakeAGuest(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"failed":       "0 1 thin-pool Fail",
		"out of space": "0 2097152 thin-pool 1 10/4096 16384/16384 - out_of_data_space discard_passdown error_if_no_space - 1024",
		"read-only":    "0 2097152 thin-pool 1 10/4096 10/16384 - ro discard_passdown error_if_no_space - 1024",
	} {
		out, err := checkPool(t, pooledConfig, true, &fakeRootPool{active: true, status: status})
		if err == nil {
			t.Errorf("a pool %s passed the check", name)
		}

		if name == "failed" && (strings.Contains(out, "100%") || !strings.Contains(out, "its fill unknown")) {
			t.Errorf("a failed pool printed %q", out)
		}
	}
}

// A POOL NOT ACTIVE IS EITHER MADE, WHICH THE START ACTIVATES, OR NOT MADE, WHICH
// FAILS THE CHECK AND NAMES THE COMMAND THAT MAKES ONE.
func TestTheRootPoolCheckTellsAMadePoolFromNone(t *testing.T) {
	t.Parallel()

	if out, err := checkPool(t, pooledConfig, true, &fakeRootPool{has: true}); err != nil ||
		!strings.Contains(out, "the node activates it at its start") {
		t.Errorf("a made pool answered %v and printed %q", err, out)
	}

	if _, err := checkPool(t, pooledConfig, true, &fakeRootPool{}); err == nil ||
		!strings.Contains(err.Error(), "billet node thin-pool init") {
		t.Errorf("a drive with no pool answered %v", err)
	}
}

// A DRIVE THE PROOF REFUSES FAILS THE CHECK WITH THE PROOF'S OWN REASON, AND NOTHING
// IS READ AFTER IT; WITHOUT ROOT NOTHING IS ASKED AND THE CHECK SAYS IT COULD NOT
// TELL; A NODE WITHOUT A ROOT POOL PRINTS NOTHING.
func TestTheRootPoolCheckRefusesWhatTheStartRefuses(t *testing.T) {
	t.Parallel()

	f := &fakeRootPool{proveErr: errors.New("thinpool: nvme1n1p3 holds xfs")}
	if _, err := checkPool(t, pooledConfig, true, f); err == nil || !strings.Contains(err.Error(), "nvme1n1p3 holds xfs") ||
		len(f.asked) != 1 {
		t.Errorf("a refused drive answered %v after asking %v", err, f.asked)
	}

	f = &fakeRootPool{}
	if out, err := checkPool(t, pooledConfig, false, f); err != nil || !strings.Contains(out, "cannot be told without root") ||
		len(f.asked) != 0 {
		t.Errorf("a check without root answered %v, printed %q, asked %v", err, out, f.asked)
	}

	f = &fakeRootPool{}
	if out, err := checkPool(t, &config.Config{Node: &config.NodeConfig{Firecracker: &config.FirecrackerConfig{}}}, true,
		f); err != nil || out != "" || len(f.asked) != 0 {
		t.Errorf("a node without a root pool answered %v, printed %q, asked %v", err, out, f.asked)
	}
}

// THE ROOT DISKS THE POOL DID NOT TAKE ARE SAID, AS A WARNING, WHATEVER THE POOL'S PROOF
// FINDS (#707); a record that cannot be read is said so, never as none.
func TestTheRootPoolCheckSaysTheRootDisksMadeInTheStore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{Node: &config.NodeConfig{StateDir: dir, Firecracker: pooledConfig.Node.Firecracker}}

	record := `{"reason":"full","since":"2026-12-04T06:00:00Z","last":"2026-12-04T06:05:00Z","count":3}`
	if err := os.WriteFile(filepath.Join(dir, "root-pool-fallback.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	f := &fakeRootPool{proveErr: errors.New("thinpool: the drive is gone")}

	out, err := checkPool(t, cfg, true, f)
	if err == nil || !strings.Contains(err.Error(), "makes its root disks in the site's store until it is") ||
		!strings.Contains(out, "WARNING: 3 root disk(s) made in the site's store since 2026-12-04T06:00:00Z, because "+
			"the pool was full (the last at 2026-12-04T06:05:00Z)") {
		t.Fatalf("a pool that cannot be proved, with root disks made in the store, answered %v and printed %q", err, out)
	}

	if err := os.WriteFile(filepath.Join(dir, "root-pool-fallback.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := checkPool(t, cfg, true, &fakeRootPool{active: true, status: healthyPool}); err != nil ||
		!strings.Contains(out, "whether root disks are being made in the site's store cannot be told") {
		t.Errorf("a record that is not one answered %v and printed %q", err, out)
	}

	// WITHOUT ROOT THE RECORD IS SAID TOO, before the drive's proof that needs root.
	if out, err := checkPool(t, cfg, false, &fakeRootPool{}); err != nil ||
		!strings.Contains(out, "whether root disks are being made in the site's store cannot be told") {
		t.Errorf("a check without root answered %v and printed %q", err, out)
	}

	empty := &config.Config{Node: &config.NodeConfig{StateDir: t.TempDir(), Firecracker: pooledConfig.Node.Firecracker}}
	if out, err := checkPool(t, empty, true, &fakeRootPool{active: true, status: healthyPool}); err != nil ||
		strings.Contains(out, "site's store") || !strings.Contains(out, "rootpool 0 root disk(s) recorded on the pool") {
		t.Errorf("a node with no record answered %v and printed %q", err, out)
	}
}

// THE DISCARDED VOLUMES WAITING ON THE POOL ARE COUNTED, and warned on when the node no
// longer configures the pool, which alone removes them; a registry that cannot be read
// is said so, never as none.
func TestTheRootPoolCheckCountsTheVolumesWaitingOnThePool(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{Node: &config.NodeConfig{StateDir: dir, Firecracker: pooledConfig.Node.Firecracker}}

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("o", "g"); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"billet-root-a", "billet-root-b", "billet-root-c"} {
		if _, err := reg.Reserve(name, "o"); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range []string{"billet-root-a", "billet-root-c"} {
		if err := reg.MarkDiscarded(name); err != nil {
			t.Fatal(err)
		}
	}

	if out, err := checkPool(t, cfg, true, &fakeRootPool{active: true, status: healthyPool}); err != nil ||
		!strings.Contains(out, "rootpool 3 root disk(s) recorded on the pool, 2 of them discarded") {
		t.Errorf("two volumes waiting answered %v and printed %q", err, out)
	}

	unpooled := &config.Config{Node: &config.NodeConfig{StateDir: dir, Firecracker: &config.FirecrackerConfig{}}}
	f := &fakeRootPool{}

	if out, err := checkPool(t, unpooled, true, f); err != nil || len(f.asked) != 0 ||
		!strings.Contains(out, "WARNING: 3 root disk(s), 2 of them discarded, are recorded on a root pool this node "+
			"no longer configures") {
		t.Errorf("a node without its pool, with two volumes waiting, answered %v, asked %v and printed %q", err,
			f.asked, out)
	}

	// LIVE RECORDS ALONE are warned on too, where nothing will ever remove them.
	liveDir := t.TempDir()
	newRegistryVolumes(t, liveDir, "billet-root-d")

	liveOnly := &config.Config{Node: &config.NodeConfig{StateDir: liveDir, Firecracker: &config.FirecrackerConfig{}}}
	if out, err := checkPool(t, liveOnly, true, &fakeRootPool{}); err != nil ||
		!strings.Contains(out, "WARNING: 1 root disk(s), 0 of them discarded") {
		t.Errorf("a node without its pool, with one live record, answered %v and printed %q", err, out)
	}

	// ONE WHOSE STATE DIRECTORY IS NOT MADE YET PRINTS NOTHING, spelled with a doubled
	// separator too; with its pool it is could not tell.
	unmadeParent := t.TempDir()
	for _, unmade := range []string{filepath.Join(unmadeParent, "not-yet"), unmadeParent + "//not-yet"} {
		for _, rp := range []*config.RootPoolConfig{nil, pooledConfig.Node.Firecracker.RootPool} {
			cfg := &config.Config{Node: &config.NodeConfig{StateDir: unmade,
				Firecracker: &config.FirecrackerConfig{RootPool: rp}}}

			out, err := checkPool(t, cfg, true, &fakeRootPool{active: true, status: healthyPool})
			if said := strings.Contains(out, "cannot be told"); err != nil || said != (rp != nil) {
				t.Errorf("a node with pool %v and no state directory %s answered %v and printed %q", rp != nil,
					unmade, err, out)
			}
		}
	}

	// A STATE DIRECTORY THAT IS A LINK TO NOTHING, or a path through one, is could not
	// tell, with its pool or not.
	dangling := filepath.Join(t.TempDir(), "dangling")
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), dangling); err != nil {
		t.Fatal(err)
	}

	// SPELLED THROUGH THE LINK AND BACK, as a configuration may be: filepath.Join would
	// clean the case away.
	// AND ONE THROUGH A LINK THAT RESOLVES, back by .., whose cleaned spelling holds a
	// registry while the resolved one does not exist.
	linkParent := t.TempDir()
	resolving := filepath.Join(linkParent, "link")

	if err := os.Mkdir(filepath.Join(linkParent, "elsewhere"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(linkParent, "elsewhere", "sub"), resolving); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(linkParent, "elsewhere", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(linkParent, "state"), 0o700); err != nil {
		t.Fatal(err)
	}

	newRegistryVolumes(t, filepath.Join(linkParent, "state"), "billet-root-e")

	// A PATH THROUGH A REAL DIRECTORY AND BACK BY .. IS ITS PARENT: not made yet, it
	// prints nothing.
	plain := t.TempDir()
	if err := os.Mkdir(filepath.Join(plain, "staging"), 0o700); err != nil {
		t.Fatal(err)
	}

	plainCfg := &config.Config{Node: &config.NodeConfig{StateDir: plain + "/staging/../state",
		Firecracker: &config.FirecrackerConfig{}}}
	if out, err := checkPool(t, plainCfg, true, &fakeRootPool{}); err != nil || strings.Contains(out, "cannot be told") {
		t.Errorf("a node without its pool whose state directory is not made yet, spelled through a directory "+
			"and back, answered %v and printed %q", err, out)
	}

	for _, stateDir := range []string{dangling, filepath.Join(dangling, "state"), dangling + "/../state",
		resolving + "/../state"} {
		danglingCfg := &config.Config{Node: &config.NodeConfig{StateDir: stateDir,
			Firecracker: &config.FirecrackerConfig{}}}
		if out, err := checkPool(t, danglingCfg, true, &fakeRootPool{}); err != nil ||
			!strings.Contains(out, "cannot be told") {
			t.Errorf("a node without its pool whose state directory %s is through a dangling link answered %v "+
				"and printed %q", stateDir, err, out)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "thin-volumes.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := checkPool(t, cfg, true, &fakeRootPool{active: true, status: healthyPool}); err != nil ||
		!strings.Contains(out, "how many discarded root disks wait on the pool cannot be told") {
		t.Errorf("a registry that cannot be read answered %v and printed %q", err, out)
	}
}

// THE FIRECRACKER CHECK RUNS THE ROOT POOL'S, ON THE HOST, as its last statement:
// asserted on the source, since the host check needs a Firecracker installation.
func TestTheFirecrackerCheckRunsTheRootPoolCheck(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "preflight.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "checkFirecrackerHost" {
			continue
		}

		last, ok := fn.Body.List[len(fn.Body.List)-1].(*ast.ReturnStmt)
		if !ok || len(last.Results) != 1 {
			t.Fatal("checkFirecrackerHost does not end in a return of one value")
		}

		call, ok := last.Results[0].(*ast.CallExpr)
		if !ok {
			t.Fatal("checkFirecrackerHost's last return is no call")
		}

		name, isIdent := call.Fun.(*ast.Ident)
		ops, opsIdent := call.Args[len(call.Args)-1].(*ast.Ident)
		if !isIdent || !opsIdent || name.Name != "checkRootPool" || ops.Name != "hostRootPoolOps" {
			t.Errorf("checkFirecrackerHost's last return is not checkRootPool(..., hostRootPoolOps)")
		}

		return
	}

	t.Fatal("preflight.go declares no checkFirecrackerHost")
}

// newRegistryVolumes records one volume per name under dir, over one origin.
func newRegistryVolumes(t *testing.T, dir string, names ...string) {
	t.Helper()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("o", "g"); err != nil {
		t.Fatal(err)
	}

	for _, name := range names {
		if _, err := reg.Reserve(name, "o"); err != nil {
			t.Fatal(err)
		}
	}
}
