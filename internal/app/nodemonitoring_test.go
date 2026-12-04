package app

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/provider/simulated"
	jobusage "github.com/junioryono/billet/internal/usage"
)

// stagedCgroupHost is a cgroup-v2 hierarchy staged under a temp dir and the
// mount table naming it, in one of the shapes a host can be in.
type stagedCgroupHost func(t *testing.T, root string)

// writeStaged writes body at root/name, making its directory.
func writeStaged(t *testing.T, root, name, body string) {
	t.Helper()

	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("stage %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("stage %s: %v", name, err)
	}
}

var (
	// The reference host's shape (2026-09-25): the root offers memory and io,
	// and an io-enabled child shows io.weight.
	cgroupBothPresent stagedCgroupHost = func(t *testing.T, root string) {
		t.Helper()
		writeStaged(t, root, "cgroup.controllers", "cpuset cpu io memory pids\n")
		writeStaged(t, root, "cgroup.subtree_control", "cpu io memory pids\n")
		writeStaged(t, root, "system.slice/cgroup.type", "domain\n")
		writeStaged(t, root, "system.slice/io.weight", "default 100\n")
	}
	// A root that offers neither controller.
	cgroupBothMissing stagedCgroupHost = func(t *testing.T, root string) {
		t.Helper()
		writeStaged(t, root, "cgroup.controllers", "cpu pids\n")
		writeStaged(t, root, "cgroup.subtree_control", "cpu\n")
		if err := os.Mkdir(filepath.Join(root, "system.slice"), 0o700); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}
	// A controller list that cannot be read: a directory where the file
	// should be, which fails a read whoever runs the test, root included.
	cgroupUnreadable stagedCgroupHost = func(t *testing.T, root string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(root, "cgroup.controllers"), 0o700); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}
)

// stageMountTable stages host and returns the mount table naming it, and the
// root it is mounted at.
func stageMountTable(t *testing.T, host stagedCgroupHost) (string, string) {
	t.Helper()

	dir := t.TempDir()
	root := filepath.Join(dir, "cgroup")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("stage: %v", err)
	}
	host(t, root)
	mounts := filepath.Join(dir, "mounts")
	writeStaged(t, dir, "mounts", "cgroup2 "+root+" cgroup2 rw,nosuid 0 0\n")

	return mounts, root
}

// stagedFirecracker is a node.firecracker block New accepts without touching
// the host: a binary named as the jailer requires, and paths nothing reads.
func stagedFirecracker(t *testing.T) config.FirecrackerConfig {
	t.Helper()

	dir := t.TempDir()
	bin := filepath.Join(dir, "firecracker-v1.16.1")
	writeStaged(t, dir, "firecracker-v1.16.1", "")

	return config.FirecrackerConfig{
		BinaryPath:   bin,
		JailerPath:   filepath.Join(dir, "jailer"),
		KernelImage:  filepath.Join(dir, "vmlinux"),
		ChrootBase:   "/srv/jail",
		JailUIDMin:   900000,
		JailUIDCount: 8,
		Bridge:       "br0",
	}
}

// unusedDisk is the root disk a provider built only to be asked about its
// accounting never reaches.
type unusedDisk struct{}

func (unusedDisk) ResolveGeneration(context.Context, string, string) (string, error) {
	return "", errors.New("unused")
}

func (unusedDisk) CloneRoot(context.Context, string, string, config.ByteSize) (string, error) {
	return "", errors.New("unused")
}

func (unusedDisk) DiscardRoot(context.Context, string) error { return errors.New("unused") }

func (unusedDisk) KernelFor(context.Context, string, string) (string, bool, error) {
	return "", false, errors.New("unused")
}

func (unusedDisk) GenerationGone(error) bool { return false }

// A NODE WITH node.monitoring REFUSES A HOST THAT DID NOT PROVE BOTH memory AND
// io, naming each controller, whether it is missing or could not be told, and
// the jailer's parent cgroup to enable them for; a node without it starts on
// any of these hosts exactly as before. Built through FirecrackerOptions, the
// options NewProvider gives the node's provider, so a node.monitoring that
// stopped asking for accounting fails here too.
func TestANodeWithMonitoringRefusesAHostThatCannotAccountForAJob(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		host       stagedCgroupHost
		monitoring bool
		says       []string
	}{
		{"both present", cgroupBothPresent, true, nil},
		{"both missing", cgroupBothMissing, true, []string{"memory is missing and io is missing"}},
		{"an unreadable controller list", cgroupUnreadable, true,
			[]string{"could not tell whether memory", "could not tell whether io", "cgroup.controllers"}},
		{"both missing, monitoring off", cgroupBothMissing, false, nil},
		{"unreadable, monitoring off", cgroupUnreadable, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mounts, root := stageMountTable(t, tc.host)
			cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}
			if tc.monitoring {
				cfg.Node.Monitoring = &config.NodeMonitoringConfig{}
			}

			p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{},
				append(FirecrackerOptions(cfg), firecracker.WithMountTable(mounts))...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			err = requireJobAccounting(p)
			if tc.says == nil {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}

				return
			}
			if !errors.Is(err, firecracker.ErrJobAccountingUnproved) {
				t.Fatalf("requireJobAccounting = %v, want the accounting refusal", err)
			}
			for _, want := range append(tc.says, filepath.Join(root, "firecracker-v1.16.1"),
				root+"/cgroup.subtree_control", "remove node.monitoring") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}
		})
	}
}

// THE NODE REFUSES BEFORE IT ACCEPTS ITS PROVIDER: Node.open calls
// requireJobAccounting once, as a statement of its own body (not inside a
// condition or a closure), in the shape
// `if err := requireJobAccounting(p); err != nil { return err }`, after the
// statement that calls nodeProvider and before the one that keeps the
// provider; NewProvider's Firecracker case returns firecracker.New with
// FirecrackerOptions(cfg)..., the options the table above is built with; and so
// does nodeProvider's own return, the node's provider over a root pool, while its
// every other path is NewProvider's.
// Asserted on the source because OpenNode cannot build a Firecracker provider
// without a Ceph cluster; the checkers are themselves tested against the
// bypasses below.
func TestTheNodeRefusesUnprovedAccountingBeforeKeepingItsProvider(t *testing.T) {
	t.Parallel()

	if err := refusesBeforeKeeping(nodeFunc(t, "node.go", "open").Body); err != nil {
		t.Errorf("Node.open: %v", err)
	}
	if err := returnsOptionedFirecracker(nodeFunc(t, "node.go", "NewProvider").Body); err != nil {
		t.Errorf("NewProvider: %v", err)
	}

	pooled := nodeFunc(t, "rootpool.go", "nodeProvider").Body
	if !slices.ContainsFunc(pooled.List, returnsOptionedNew) {
		t.Error("nodeProvider does not return firecracker.New(..., FirecrackerOptions(cfg)...) for a root pool")
	}

	for _, stmt := range pooled.List {
		if ret, ok := stmt.(*ast.ReturnStmt); ok && !returnsOptionedNew(ret) {
			call, ok := ret.Results[0].(*ast.CallExpr)
			if ok && calleeName(call) != "NewProvider" {
				t.Errorf("nodeProvider returns %s, neither NewProvider's provider nor the optioned one", calleeName(call))
			}
		}
	}
}

// AND IT REFUSES A VMM THAT WOULD REFUSE THE BALLOON BEFORE IT KEEPS ITS PROVIDER
// (#753), in the same shape, so a node asked for free page reporting accepts no
// launch its VMM would fail at configuration.
func TestTheNodeProvesPageReportingBeforeKeepingItsProvider(t *testing.T) {
	t.Parallel()

	if err := guardsBeforeKeeping(nodeFunc(t, "node.go", "open").Body, "requirePageReporting", "ctx", "p"); err != nil {
		t.Errorf("Node.open: %v", err)
	}
}

// AND THE CHECKERS CATCH THE BYPASSES: a refusal inside a condition or a
// closure, a discarded error, and options built where nothing returns them.
func TestTheRefusalCheckersCatchTheirBypasses(t *testing.T) {
	t.Parallel()

	const keep = "\tn.client, n.provider = client, p\n\treturn nil\n}"
	const build = "func open() error {\n\tp, err := nodeProvider(ctx, cfg, n.deployment)\n\tif err != nil {\n\t\treturn err\n\t}\n"
	const guard = "\tif err := requireJobAccounting(p); err != nil {\n\t\treturn err\n\t}\n"

	for _, tc := range []struct {
		name, src string
		ok        bool
	}{
		{"the production shape", build + guard + keep, true},
		{"inside a condition", build + "\tif cfg.Node.Monitoring == nil {\n" + guard + "\t}\n" + keep, false},
		{"inside a closure", build + "\t_ = func() error {\n" + guard + "\t\treturn nil\n\t}\n" + keep, false},
		{"the error discarded", build + "\t_ = requireJobAccounting(p)\n" + keep, false},
		{"after the provider is kept", build + "\tn.client, n.provider = client, p\n" + guard + "\treturn nil\n}", false},
		{"twice, once ignored", build + guard + "\t_ = requireJobAccounting(p)\n" + keep, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if err := refusesBeforeKeeping(parsedFunc(t, tc.src).Body); (err == nil) != tc.ok {
				t.Errorf("refusesBeforeKeeping = %v, want ok %v", err, tc.ok)
			}
		})
	}

	const optioned = "firecracker.New(deployment, *cfg.Node.Firecracker, store, FirecrackerOptions(cfg)...)"
	for _, tc := range []struct {
		name, src string
		ok        bool
	}{
		{"the production shape", "func NewProvider() {\n\tswitch cfg.Node.Provider {\n\tcase config.ProviderFirecracker:\n\t\treturn " +
			optioned + "\n\t}\n}", true},
		{"options built and not returned", "func NewProvider() {\n\tswitch cfg.Node.Provider {\n\tcase config.ProviderFirecracker:\n\t\t_ = func() { " +
			optioned + " }\n\t\treturn firecracker.New(deployment, *cfg.Node.Firecracker, store)\n\t}\n}", false},
		{"a decoy switch in an unused closure", "func NewProvider() {\n\t_ = func() {\n\t\tswitch cfg.Node.Provider {\n\t\tcase config.ProviderFirecracker:\n\t\t\treturn " +
			optioned + "\n\t\t}\n\t}\n\tswitch cfg.Node.Provider {\n\tcase config.ProviderFirecracker:\n\t\treturn firecracker.New(deployment, *cfg.Node.Firecracker, store)\n\t}\n}", false},
		{"options returned for another backend", "func NewProvider() {\n\tswitch cfg.Node.Provider {\n\tcase config.ProviderDocker:\n\t\treturn " +
			optioned + "\n\tcase config.ProviderFirecracker:\n\t\treturn firecracker.New(deployment, *cfg.Node.Firecracker, store)\n\t}\n}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if err := returnsOptionedFirecracker(parsedFunc(t, tc.src).Body); (err == nil) != tc.ok {
				t.Errorf("returnsOptionedFirecracker = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

// parsedFunc parses one function's source.
func parsedFunc(t *testing.T, src string) *ast.FuncDecl {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", "package app\n\n"+src+"\n", 0)
	if err != nil {
		t.Fatalf("parse the fixture: %v\n%s", err, src)
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			return fn
		}
	}
	t.Fatalf("the fixture declares no function:\n%s", src)

	return nil
}

// refusesBeforeKeeping is nil when body calls requireJobAccounting exactly
// once, as a top-level `if err := requireJobAccounting(p); err != nil { return
// err }` between the top-level statement that calls NewProvider and the one
// that assigns the provider.
func refusesBeforeKeeping(body *ast.BlockStmt) error {
	return guardsBeforeKeeping(body, "requireJobAccounting", "p")
}

// guardsBeforeKeeping is nil when body calls fn once, as a statement of its own,
// `if err := fn(args...); err != nil { return err }`, after the statement that
// calls nodeProvider and before the one that keeps the provider.
func guardsBeforeKeeping(body *ast.BlockStmt, fn string, args ...string) error {
	calls := 0
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calleeName(call) == fn {
			calls++
		}

		return true
	})
	if calls != 1 {
		return fmt.Errorf("%s is called %d times, want once", fn, calls)
	}

	built, guarded, kept := -1, -1, -1
	for i, stmt := range body.List {
		switch x := stmt.(type) {
		case *ast.AssignStmt:
			for _, rhs := range x.Rhs {
				if call, ok := rhs.(*ast.CallExpr); ok && calleeName(call) == "nodeProvider" && built < 0 {
					built = i
				}
			}
			for _, lhs := range x.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "provider" && kept < 0 {
					kept = i
				}
			}
		case *ast.IfStmt:
			if refusesWith(x, fn, args...) {
				guarded = i
			}
		}
	}
	if built < 0 || guarded < 0 || kept < 0 || guarded < built || guarded > kept {
		return fmt.Errorf("want nodeProvider, then `if err := %s(%s); err != nil { "+
			"return err }`, then the provider kept, each a statement of the body (at %d, %d, %d)",
			fn, strings.Join(args, ", "), built, guarded, kept)
	}

	return nil
}

// returnsOptionedFirecracker is nil when the switch on cfg.Node.Provider that
// is a statement of body itself (not one in a closure or a branch) has a case
// naming config.ProviderFirecracker whose own statements return
// firecracker.New(..., FirecrackerOptions(cfg)...).
func returnsOptionedFirecracker(body *ast.BlockStmt) error {
	for _, stmt := range body.List {
		sw, ok := stmt.(*ast.SwitchStmt)
		if !ok || !isProviderTag(sw.Tag) {
			continue
		}
		for _, c := range sw.Body.List {
			clause, ok := c.(*ast.CaseClause)
			if !ok || !slices.ContainsFunc(clause.List, func(e ast.Expr) bool {
				return namesSelector(e, "config", "ProviderFirecracker")
			}) {
				continue
			}
			if slices.ContainsFunc(clause.Body, returnsOptionedNew) {
				return nil
			}
		}
	}

	return errors.New("the Firecracker case of the switch on cfg.Node.Provider does not return " +
		"firecracker.New(..., FirecrackerOptions(cfg)...)")
}

// isProviderTag reports whether expr is cfg.Node.Provider.
func isProviderTag(expr ast.Expr) bool {
	outer, ok := expr.(*ast.SelectorExpr)
	if !ok || outer.Sel.Name != "Provider" {
		return false
	}

	return namesSelector(outer.X, "cfg", "Node")
}

// returnsOptionedNew reports whether stmt is
// `return firecracker.New(..., FirecrackerOptions(cfg)...)`.
func returnsOptionedNew(stmt ast.Stmt) bool {
	ret, ok := stmt.(*ast.ReturnStmt)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	call, ok := ret.Results[0].(*ast.CallExpr)
	if !ok || !namesSelector(call.Fun, "firecracker", "New") || !call.Ellipsis.IsValid() {
		return false
	}
	last, ok := call.Args[len(call.Args)-1].(*ast.CallExpr)
	if !ok || calleeName(last) != "FirecrackerOptions" || len(last.Args) != 1 {
		return false
	}
	arg, ok := last.Args[0].(*ast.Ident)

	return ok && arg.Name == "cfg"
}

// refusesWith reports whether stmt is exactly `if err := fn(arg); err != nil {
// return err }`: the call's error bound, tested, and returned first.
func refusesWith(stmt *ast.IfStmt, fn string, args ...string) bool {
	assign, ok := stmt.Init.(*ast.AssignStmt)
	if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	bound, ok := assign.Lhs[0].(*ast.Ident)
	call, isCall := assign.Rhs[0].(*ast.CallExpr)
	if !ok || !isCall || calleeName(call) != fn || len(call.Args) != len(args) {
		return false
	}
	for i, arg := range args {
		if a, ok := call.Args[i].(*ast.Ident); !ok || a.Name != arg {
			return false
		}
	}
	cond, ok := stmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ {
		return false
	}
	if x, ok := cond.X.(*ast.Ident); !ok || x.Name != bound.Name {
		return false
	}
	if y, ok := cond.Y.(*ast.Ident); !ok || y.Name != "nil" {
		return false
	}
	if len(stmt.Body.List) == 0 {
		return false
	}
	ret, ok := stmt.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	result, ok := ret.Results[0].(*ast.Ident)

	return ok && result.Name == bound.Name
}

// node.monitoring.perf WHERE THE HOST CANNOT COUNT STOPS THE NODE AT STARTUP,
// naming why, rather than running a sampler that records every event
// unmeasured on every job: on a platform without perf_event_open, and on a host
// whose group of events never counts. Where the host proves it counts, the same
// block starts one. Config cannot refuse it, because a config is also validated
// on a machine that will not run it.
//
// WHETHER THIS HOST COUNTS differs between a developer's Linux machine, a CI
// guest with no PMU and the reference host, so this asks only that the node
// agree with the host; TestPerfIsRefusedOnASourceThatNeverCounts holds the
// refusal to sources whose answer is fixed.
func TestPerfStartsOnlyWhereTheHostCanCount(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("perf-test")
	if err != nil {
		t.Fatalf("simulated.New: %v", err)
	}
	cfg := &config.Config{Node: &config.NodeConfig{
		Provider: config.ProviderFirecracker, Monitoring: &config.NodeMonitoringConfig{Perf: true},
	}}

	var proof error
	if src, err := jobusage.HardwareCounters(); err != nil {
		proof = err
	} else {
		proof = jobusage.ProveCounting(src)
	}

	opts, err := nodeMonitorOptions(t.Context(), cfg, p, nil)
	if proof == nil {
		if err != nil || len(opts) != 1 {
			t.Fatalf("perf on a host that counts = %d options, %v; want a sampler", len(opts), err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), "node.monitoring.perf is set, but this node cannot count") {
		t.Fatalf("perf on a host that cannot count (%v) = %d options, %v; want a refusal naming perf",
			proof, len(opts), err)
	}

	// AND WITHOUT perf THE SAME NODE STARTS, so the refusal is perf's alone.
	cfg.Node.Monitoring.Perf = false
	if opts, err := nodeMonitorOptions(t.Context(), cfg, p, nil); err != nil || len(opts) != 1 {
		t.Fatalf("monitoring without perf = %d options, %v; want a sampler", len(opts), err)
	}
}

// fixedCounters opens, on any thread, a group that reads r.
type fixedCounters struct{ r jobusage.CounterReading }

func (s fixedCounters) Open(int) (jobusage.CounterGroup, error) { return s, nil }

func (fixedCounters) Opened() [jobusage.NumEvents]bool { return [jobusage.NumEvents]bool{true} }

func (s fixedCounters) Read() (jobusage.CounterReading, error) { return s.r, nil }

func (fixedCounters) Close() error { return nil }

// THE NODE STARTS COUNTING ONLY ON A SOURCE THAT PROVED IT COUNTS: one whose
// group was enabled and never ran is refused on every platform, naming the
// watchdog where the platform can count at all; one that ran is accepted
// exactly where the platform can count.
func TestPerfIsRefusedOnASourceThatNeverCounts(t *testing.T) {
	t.Parallel()

	_, err := provenCounters(fixedCounters{jobusage.CounterReading{Enabled: math.MaxInt64}})
	if err == nil || !strings.Contains(err.Error(), "node.monitoring.perf is set, but this node cannot count") {
		t.Fatalf("a source that never counted = %v, want a refusal naming perf", err)
	}
	if jobusage.CountersSupported && !strings.Contains(err.Error(), "nmi_watchdog") {
		t.Fatalf("a source that never counted = %v, want the watchdog named", err)
	}

	src := fixedCounters{jobusage.CounterReading{Enabled: time.Millisecond, Running: time.Millisecond}}
	got, err := provenCounters(src)
	if jobusage.CountersSupported && (err != nil || got != src) {
		t.Fatalf("a source that counted = %v, %v; want it accepted", got, err)
	}
	if !jobusage.CountersSupported && err == nil {
		t.Fatal("a source that counted, on a platform that cannot = accepted, want a refusal")
	}
}

// A FIRECRACKER NODE'S PROVIDER CAN APPLY A LIST ONCE ITS HOST IS PREPARED, AND THE RUNNER
// HEARS ABOUT IT: without the option every listed tier is refused, and without the runner's
// option nothing reports, recovers or hands over. An open tier's names follow the flows
// switch, and another backend gets none of it.
func TestAFirecrackerNodeAssemblesItsNetworkPolicy(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: t.TempDir()}}

	built, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
	if err != nil {
		t.Fatalf("firecracker.New: %v", err)
	}

	if built.EgressHost() == nil {
		t.Fatal("a firecracker node's provider has no egress host, so every listed tier is refused")
	}

	// PREPARED ON A KERNEL OF THE TEST'S OWN, never this host's tables or its network
	// namespace's exclusion: the node's own options, with its egress host replaced.
	var asked atomic.Int32

	host := egress.NewHost(EgressStateDir(cfg), slog.Default(),
		egress.WithExclusionFile(filepath.Join(t.TempDir(), "egress.lock")),
		egress.WithRunner(func(context.Context, string, ...string) ([]byte, error) {
			asked.Add(1)

			return nil, errors.New("the test's kernel answers nothing")
		}))

	p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{},
		append(FirecrackerOptions(cfg), firecracker.WithEgress(host))...)
	if err != nil {
		t.Fatalf("firecracker.New: %v", err)
	}

	opts, stop := nodeEgressOptions(t.Context(), cfg, p, nil)
	defer stop()

	if len(opts) != 1 {
		t.Fatalf("the runner got %d egress options, want 1", len(opts))
	}

	if asked.Load() == 0 {
		t.Error("the egress host the runner was given was never prepared")
	}

	sim, err := simulated.New(deploymentid.Preflight)
	if err != nil {
		t.Fatalf("simulated.New: %v", err)
	}

	other, stopOther := nodeEgressOptions(t.Context(), cfg, sim, nil)
	defer stopOther()

	if len(other) != 0 {
		t.Fatalf("another backend got %d egress options", len(other))
	}
}

// THE STORAGE PROOF KNOWS THE NODE'S GUEST NETWORKS FROM ITS BRIDGES: both of them, the
// untrusted one when it is set, and none on a node with no Firecracker block; and the
// egress host the provider is given is told them, which a unit test of guestBridges
// alone would not show, and its own addresses (#1437).
func TestTheEgressHostIsToldTheNodesGuestBridges(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		fc   *config.FirecrackerConfig
		want []string
	}{
		{nil, nil},
		{&config.FirecrackerConfig{Bridge: "billet0"}, []string{"billet0"}},
		{&config.FirecrackerConfig{Bridge: "billet0", UntrustedBridge: "billet1"}, []string{"billet0", "billet1"}},
	} {
		cfg := &config.Config{Node: &config.NodeConfig{Firecracker: c.fc}}

		if got := guestBridges(cfg); !slices.Equal(got, c.want) {
			t.Errorf("guestBridges(%+v) = %q, want %q", c.fc, got, c.want)
		}
	}

	src, err := os.ReadFile("nodemonitoring.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	start := strings.Index(body, "func FirecrackerOptions(")
	end := strings.Index(body[max(start, 0):], "\n}\n")

	if start < 0 || end < 0 || !strings.Contains(body[start:start+end],
		"egress.NewHost(EgressStateDir(cfg), slog.Default(),\n\t\t\tegress.WithGuestBridges(guestBridges(cfg)...), "+
			"egress.WithOwnAddresses(OwnAddresses(cfg))))") {
		t.Fatal("FirecrackerOptions does not give its egress host the node's guest bridges")
	}
}
