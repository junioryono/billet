package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// ONLY A FIRECRACKER NODE WITH NODE.EBS_S3 NAMES ITS SITE'S STORE AT REGISTRATION. Every
// other node must send nothing, because a plane older than wire version 48 refuses a
// registration carrying the word, and an EC2 or plain Firecracker node naming it would
// be refused by such a plane at its next reconnect.
func TestOnlyAMetalFirecrackerNodeNamesItsSiteStore(t *testing.T) {
	t.Parallel()

	store := &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "b"}
	for _, tc := range []struct {
		provider config.ProviderKind
		ebs      *config.EBSS3Config
		want     config.SiteStoreKind
	}{
		{provider: config.ProviderFirecracker, ebs: store, want: config.SiteStoreEBSS3},
		{provider: config.ProviderFirecracker},
		{provider: config.ProviderEC2, ebs: store},
		{provider: config.ProviderEC2},
		{provider: config.ProviderDocker},
		{provider: config.ProviderTart},
		{provider: config.ProviderCodeBuild},
	} {
		cfg := &config.Config{Node: &config.NodeConfig{Provider: tc.provider, EBSS3: tc.ebs}}
		if got := NodeSiteStore(cfg); got != tc.want {
			t.Errorf("%s with ebs_s3 %v names %q, want %q", tc.provider, tc.ebs != nil, got, tc.want)
		}
	}
	if got := NodeSiteStore(&config.Config{}); got != "" {
		t.Errorf("a config with no node names %q", got)
	}
}

func TestCacheNamespacesIncludeTheSite(t *testing.T) {
	t.Parallel()

	if got := CacheNamespace("deployment-1", "home"); got != "deployment-1/home" {
		t.Errorf("named site namespace = %q", got)
	}
	if got := CacheNamespace("deployment-1", ""); got != "deployment-1/local" {
		t.Errorf("implicit site namespace = %q", got)
	}
	if CacheNamespace("deployment-1", "home") == CacheNamespace("deployment-1", "aws-us-west-2") {
		t.Fatal("two sites share one cache namespace")
	}
}

// EVICTION ASKS THE NODE'S SESSIONS AFRESH, AND AN ANSWER IT CANNOT READ IS NOT
// "NONE". A record written after the reader was built still protects its volume,
// and a cache node whose records are missing names nothing as free.
func TestEvictionReadsTheNodesCacheSessionsEachTime(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{
		StateDir: t.TempDir(), Cache: &config.NodeCacheConfig{},
	}}
	read := CacheSessionNames(cfg)

	if _, err := read(); err == nil {
		t.Error("a cache node whose sessions could not be read named none")
	}

	sessions := filepath.Join(cfg.Node.StateDir, "cache-sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatalf("make the sessions directory: %v", err)
	}

	const volume = "cache-v-1790048184-0123456789abcdef01234567"
	if err := os.WriteFile(filepath.Join(sessions, "record.json"),
		[]byte(`{"handle":"billet-cache/`+volume+`"}`), 0o600); err != nil {
		t.Fatalf("write a session record: %v", err)
	}

	inSession, err := read()
	if err != nil {
		t.Fatalf("read the sessions: %v", err)
	}

	if !inSession(volume) || inSession("cache-v-1790048184-fedcba9876543210fedcba98") {
		t.Error("the sessions did not name exactly the volume a record holds")
	}
}

// noInstance is an instance lookup a node whose store does not attach to itself must
// never make.
func noInstance(t *testing.T) func(context.Context) (ebss3.Host, error) {
	t.Helper()

	return func(context.Context) (ebss3.Host, error) {
		t.Error("a node that attaches nothing to its own instance asked which instance it is")

		return ebss3.Host{}, errors.New("not an instance")
	}
}

// A FIRECRACKER NODE WITH NODE.EBS_S3 IS HANDED THE STORE THAT ATTACHES TO ITS OWN
// INSTANCE, the one the eviction pass sweeps attachments of and maps nothing into the
// kernel, behind the ebs-s3 breaker; and a node that cannot say which instance it is, or
// is in another zone, has no store at all.
func TestAMetalFirecrackerNodesCacheStoreAttachesToItsOwnInstance(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{
		Provider: config.ProviderFirecracker, Site: "aws-us-west-2a", StateDir: t.TempDir(),
		Ceph: &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache"},
		EBSS3: &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a",
			Bucket: "billet-cache-example", Prefix: "billet-cache"},
	}}
	here := func(context.Context) (ebss3.Host, error) {
		return ebss3.Host{InstanceID: "i-0123456789abcdef0", AvailabilityZone: "us-west-2a"}, nil
	}

	storage, err := nodeCacheStore(t.Context(), cfg, "test-deployment", here)
	if err != nil {
		t.Fatalf("nodeCacheStore: %v", err)
	}
	if _, ok := storage.(attachmentSweeper); !ok {
		t.Fatalf("the metal node's cache store, a %T, sweeps no attachments", storage)
	}
	if _, ok := storage.(kernelMappingSweeper); ok {
		t.Fatalf("the metal node's cache store, a %T, is the Ceph one", storage)
	}
	if name, deadline := nodeStoreGuard(cfg); name != "ebs-s3" || deadline != ebsS3AttachedStoreDeadline {
		t.Errorf("the metal node's breaker guards %q for %s, want a self-attaching ebs-s3 store's", name, deadline)
	}
	if ebsS3AttachedStoreDeadline <= ebsS3StoreDeadline {
		t.Errorf("a self-attaching store's deadline (%s) is no longer than per-job EC2's (%s), though its "+
			"attaches wait behind its detaches", ebsS3AttachedStoreDeadline, ebsS3StoreDeadline)
	}

	lost := func(context.Context) (ebss3.Host, error) { return ebss3.Host{}, errors.New("no metadata service") }
	if _, err := nodeCacheStore(t.Context(), cfg, "test-deployment", lost); err == nil ||
		!strings.Contains(err.Error(), "could not identify") {
		t.Errorf("a node that could not say which instance it is answered %v", err)
	}

	elsewhere := func(context.Context) (ebss3.Host, error) {
		return ebss3.Host{InstanceID: "i-0123456789abcdef0", AvailabilityZone: "us-west-2b"}, nil
	}
	if _, err := nodeCacheStore(t.Context(), cfg, "test-deployment", elsewhere); err == nil ||
		!strings.Contains(err.Error(), "us-west-2b") {
		t.Errorf("a node in another zone answered %v", err)
	}
}

// EACH PROVIDER'S BREAKER NAMES THE STORE ITS JOBS WAIT ON, and a node whose jobs wait on
// none has none.
func TestEachNodesBreakerGuardsItsOwnStore(t *testing.T) {
	t.Parallel()

	store := &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "b"}
	for _, tc := range []struct {
		provider config.ProviderKind
		ebs      *config.EBSS3Config
		want     string
	}{
		{provider: config.ProviderFirecracker, ebs: store, want: "ebs-s3"},
		{provider: config.ProviderFirecracker, want: "ceph"},
		{provider: config.ProviderEC2, ebs: store, want: "ebs-s3"},
		{provider: config.ProviderDocker},
		{provider: config.ProviderTart},
	} {
		name, _ := nodeStoreGuard(&config.Config{Node: &config.NodeConfig{Provider: tc.provider, EBSS3: tc.ebs}})
		if name != tc.want {
			t.Errorf("%s with ebs_s3 %v guards %q, want %q", tc.provider, tc.ebs != nil, name, tc.want)
		}
	}
}

// THE STORE A FIRECRACKER NODE'S CACHE IS HANDED CHECKS GENERATIONS. The node
// finds the check by asserting the value it is given, and a damaged generation
// stays in place without it, so it is proved on that value and not on a fake.
func TestAFirecrackerNodesCacheStoreChecksGenerations(t *testing.T) {
	// Not parallel: the store looks for the ceph client commands on PATH, and
	// stubs stand in for them here, which t.Setenv refuses in a parallel test.
	dir := t.TempDir()
	for _, name := range []string{"rbd", "ceph"} {
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	lockDir := t.TempDir()
	cfg := &config.Config{Node: &config.NodeConfig{
		Provider: config.ProviderFirecracker,
		LockDir:  lockDir,
		Ceph:     &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache"},
	}}
	storage, err := nodeCacheStore(t.Context(), cfg, "test-deployment", noInstance(t))
	if err != nil {
		t.Fatalf("nodeCacheStore: %v", err)
	}
	if _, ok := storage.(storecontract.GenerationChecker); !ok {
		t.Fatalf("the Firecracker node's cache store, a %T, cannot check a generation", storage)
	}
	// AND RELEASES THE KERNEL MAPPINGS NOTHING ACCOUNTS FOR (#494), which
	// evictPass finds by asserting this same value.
	if _, ok := storage.(kernelMappingSweeper); !ok {
		t.Fatalf("the Firecracker node's cache store, a %T, cannot sweep the kernel's mappings", storage)
	}

	// AND ITS GENERATION MAPS ARE EXCLUDED HOST-WIDE through node.lock_dir: an
	// eviction takes the lock before anything else, so it creates the file even
	// though the stubbed rbd answers nothing.
	if err := storage.Evict(t.Context(), time.Hour); err == nil {
		t.Fatal("Evict succeeded against an rbd that answers nothing")
	}
	if _, err := os.Stat(filepath.Join(lockDir, generationMapLockName)); err != nil {
		t.Fatalf("the generation-map lock is not in node.lock_dir: %v", err)
	}
}

// AND THE NODE'S CACHE STORE IS BUILT WITH THAT READER. Without it Evict keeps
// every writable volume, which fails safe and leaks them all; no run-time test
// reaches nodeCacheStore's ceph branch without a cluster, so this one reads it.
func TestTheNodeCacheStoreEvictsWithTheNodesSessions(t *testing.T) {
	t.Parallel()

	var withSessions, newWithOptions, withOwner, withFill bool

	ast.Inspect(nodeFunc(t, "nodecache.go", "nodeCacheStore"), func(n ast.Node) bool {
		// AND THE NODE IT MAPS FOR, deployment and node name, among the options
		// ceph.New is given: without it the sweep unmaps nothing, and with the
		// deployment alone two nodes of one deployment on a host would judge each
		// other's volumes.
		if assign, ok := n.(*ast.AssignStmt); ok && len(assign.Lhs) == 1 && isIdent(assign.Lhs[0], "options") {
			if literal, ok := assign.Rhs[0].(*ast.CompositeLit); ok {
				for _, element := range literal.Elts {
					option, ok := element.(*ast.CallExpr)
					if ok && namesSelector(option.Fun, "ceph", "WithMapOwner") && len(option.Args) == 1 &&
						types.ExprString(option.Args[0]) == `deployment + "/" + cfg.Node.Name` {
						withOwner = true
					}
					// AND THE FILL ITS CONFIG SETS (#1524), which pressure evicts past.
					if ok && namesSelector(option.Fun, "ceph", "WithPoolFillPercent") && len(option.Args) == 1 &&
						types.ExprString(option.Args[0]) == `cfg.Node.Cache.EffectivePoolFillPercent()` {
						withFill = true
					}
				}
			}
		}

		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if namesSelector(call.Fun, "ceph", "New") && call.Ellipsis.IsValid() && len(call.Args) == 2 {
			options, ok := call.Args[1].(*ast.Ident)
			newWithOptions = newWithOptions || ok && options.Name == "options"
		}

		if !namesSelector(call.Fun, "ceph", "WithCacheSessions") || len(call.Args) != 1 {
			return true
		}
		reader, ok := call.Args[0].(*ast.CallExpr)
		if !ok || len(reader.Args) != 1 {
			return true
		}
		name, nameOK := reader.Fun.(*ast.Ident)
		cfg, cfgOK := reader.Args[0].(*ast.Ident)
		withSessions = withSessions || nameOK && cfgOK && name.Name == "CacheSessionNames" && cfg.Name == "cfg"

		return true
	})

	if !withOwner {
		t.Error(`nodeCacheStore builds its ceph store without ceph.WithMapOwner(deployment + "/" + cfg.Node.Name) ` +
			"in the options it passes ceph.New")
	}
	if !withFill {
		t.Error("nodeCacheStore builds its ceph store without " +
			"ceph.WithPoolFillPercent(cfg.Node.Cache.EffectivePoolFillPercent()) in the options it passes ceph.New")
	}
	if !withSessions || !newWithOptions {
		t.Fatalf("nodeCacheStore builds its ceph store without ceph.WithCacheSessions(CacheSessionNames(cfg)) "+
			"among the options it passes ceph.New (option %v, ceph.New(..., options...) %v)", withSessions, newWithOptions)
	}
}

// AND THE STORE nodeCacheStore BUILDS IS THE ONE THE CACHE SERVICE IS HANDED,
// unwrapped: the node finds the generation check by asserting that value, so an
// adapter between the two would hide it the way #317's hid a capability.
// startNodeCache needs a provider and a listener, so this reads the two steps.
func TestTheNodeCacheServiceIsHandedTheStoreNodeCacheStoreBuilds(t *testing.T) {
	t.Parallel()

	assigned := func(fn *ast.FuncDecl, name string) []ast.Expr {
		var values []ast.Expr
		ast.Inspect(fn, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				if ident, ok := lhs.(*ast.Ident); ok && ident.Name == name {
					if len(assign.Rhs) == len(assign.Lhs) {
						values = append(values, assign.Rhs[i])
					} else {
						values = append(values, assign.Rhs[0])
					}
				}
			}

			return true
		})

		return values
	}
	passes := func(fn *ast.FuncDecl, matches func(ast.Expr) bool, at int, name string) bool {
		found := false
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if ok && matches(call.Fun) && len(call.Args) > at {
				ident, ok := call.Args[at].(*ast.Ident)
				found = found || ok && ident.Name == name
			}

			return true
		})

		return found
	}

	start := nodeFunc(t, "nodecache.go", "startNodeCache")
	values := assigned(start, "storage")
	if len(values) != 1 {
		t.Fatalf("startNodeCache assigns storage %d times, want once, from nodeCacheStore", len(values))
	}
	if call, ok := values[0].(*ast.CallExpr); !ok || !isIdent(call.Fun, "nodeCacheStore") {
		t.Fatal("startNodeCache's storage is not nodeCacheStore's result")
	}
	if !passes(start, func(e ast.Expr) bool { return isIdent(e, "NewNodeCacheService") }, 2, "storage") {
		t.Fatal("startNodeCache does not hand storage to NewNodeCacheService")
	}

	service := nodeFunc(t, "nodecache.go", "NewNodeCacheService")
	if len(assigned(service, "storage")) != 0 {
		t.Fatal("NewNodeCacheService replaces the storage it is handed")
	}
	if !passes(service, func(e ast.Expr) bool { return namesSelector(e, "node", "NewCacheService") }, 3, "storage") {
		t.Fatal("NewNodeCacheService does not hand storage to node.NewCacheService")
	}
}

func isIdent(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)

	return ok && ident.Name == name
}

// A HANDOVER LETS THE CACHE FINISH WHAT IT IS SENDING (#374), within what the
// leases can spare. The guests outlive a node that hands over, so a transfer cut at
// the old five seconds fails a job; but nothing renews their leases until the next
// process registers, so the grace stays within a sixth of the TTL. A drain stops
// the listener after its jobs, and keeps the short grace.
func TestTheNodeCacheStopsWithAHandoverGrace(t *testing.T) {
	t.Parallel()

	if got := nodeCacheStopGrace(true); got <= 5*time.Second || got > alloc.DefaultLeaseTTL/6 {
		t.Errorf("a handover gives in-flight cache requests %v, want more than 5s and at most %v",
			got, alloc.DefaultLeaseTTL/6)
	}
	if got := nodeCacheStopGrace(false); got != 5*time.Second {
		t.Errorf("a drain gives in-flight cache requests %v, want 5s", got)
	}
}

// AND THE NODE STARTS ITS CACHE WITH IT, the listener's Shutdown waits that
// long, and the cache serves only once the loop says the node is ready. No
// run-time test reaches startNodeCache without a provider and a listener, so
// this one reads the source.
func TestTheNodeCacheIsGivenItsStopGrace(t *testing.T) {
	t.Parallel()

	var passed, honoured, shutdown, gated bool

	ast.Inspect(nodeFunc(t, "node.go", "Run"), func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.KeyValueExpr:
			key, keyOK := node.Key.(*ast.Ident)
			value, valueOK := node.Value.(*ast.Ident)
			if keyOK && valueOK && key.Name == "Ready" && value.Name == "serveCache" {
				gated = true
			}
		case *ast.CallExpr:
			name, ok := node.Fun.(*ast.Ident)
			if !ok || name.Name != "startNodeCache" || len(node.Args) == 0 {
				return true
			}

			grace, ok := node.Args[len(node.Args)-1].(*ast.CallExpr)
			if !ok || len(grace.Args) != 1 {
				return true
			}

			fun, funOK := grace.Fun.(*ast.Ident)
			arg, argOK := grace.Args[0].(*ast.Ident)
			if funOK && argOK && fun.Name == "nodeCacheStopGrace" && arg.Name == "handOver" {
				passed = true
			}
		}

		return true
	})

	start := nodeFunc(t, "nodecache.go", "startNodeCache")

	ast.Inspect(start, func(inner ast.Node) bool {
		call, ok := inner.(*ast.CallExpr)
		if !ok {
			return true
		}

		if namesSelector(call.Fun, "context", "WithTimeout") && len(call.Args) == 2 {
			if grace, ok := call.Args[1].(*ast.Ident); ok && grace.Name == "stopGrace" {
				honoured = true
			}
		}

		if namesSelector(call.Fun, "srv", "Shutdown") && len(call.Args) == 1 {
			if arg, ok := call.Args[0].(*ast.Ident); ok && arg.Name == "shutdownCtx" {
				shutdown = true
			}
		}

		return true
	})

	if !passed {
		t.Error("the node starts its cache without nodeCacheStopGrace(handOver)")
	}
	if !gated {
		t.Error("the node loop is not given serveCache as Ready, so the cache answers before registration")
	}
	if !honoured || !shutdown {
		t.Error("startNodeCache's srv.Shutdown(shutdownCtx) does not wait stopGrace")
	}
}

// THE CACHE SERVES ONLY FROM ITS ONE READY PATH, AND ONLY AFTER ITS MOUNTS ARE
// RESTORED. startNodeCache calls srv.Serve exactly once, inside the function
// literal Ready runs, after service.RestoreMounts in that same literal: an eager
// Serve elsewhere, or one ahead of the remount, would answer a handed-over guest
// from an empty directory or from a process the control plane does not know.
func TestTheNodeCacheServesOnlyAfterRestoringItsMounts(t *testing.T) {
	t.Parallel()

	var (
		serves  int
		ordered bool
	)

	ast.Inspect(nodeFunc(t, "nodecache.go", "startNodeCache"), func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && namesSelector(call.Fun, "srv", "Serve") {
			serves++
		}

		// IN A GO STATEMENT, because Ready is called on the node loop's own
		// goroutine and a remount that stalls there would hold registration.
		statement, ok := n.(*ast.GoStmt)
		if !ok {
			return true
		}
		literal, ok := statement.Call.Fun.(*ast.FuncLit)
		if !ok {
			return true
		}

		var restoredAt, servedAt token.Pos
		for _, statement := range literal.Body.List {
			// RESTORED BY THE SERVING GOROUTINE ITSELF, as a statement of its own
			// before Serve: a restore in another goroutine, a deferred call or a
			// closure would still be running, or not yet run, when Serve answers.
			if expr, ok := statement.(*ast.ExprStmt); ok {
				if call, ok := expr.X.(*ast.CallExpr); ok && namesSelector(call.Fun, "service", "RestoreMounts") && restoredAt == 0 {
					restoredAt = call.Pos()
				}
			}

			ast.Inspect(statement, func(inner ast.Node) bool {
				if call, ok := inner.(*ast.CallExpr); ok && namesSelector(call.Fun, "srv", "Serve") && servedAt == 0 {
					servedAt = call.Pos()
				}

				return true
			})
		}
		if restoredAt != 0 && servedAt != 0 && restoredAt < servedAt {
			ordered = true
		}

		return true
	})

	if serves != 1 {
		t.Errorf("startNodeCache calls srv.Serve %d times, want exactly the one Ready runs", serves)
	}
	if !ordered {
		t.Error("startNodeCache does not restore the recovered mounts, then serve, in a goroutine of its own")
	}
}

// THE NODE LOOP IS GIVEN THE STOP POLICY, THE DRAIN REQUEST AND WHERE IT RECORDS
// THE DEPLOYMENT'S IMAGE ACCEPTANCE. The loop's tests set each themselves, so
// only the source shows that Run passes what the config said and what the host
// says a draining stop asks.
func TestTheNodeLoopIsGivenItsStopPolicy(t *testing.T) {
	t.Parallel()

	found := map[string]bool{}
	latched := false

	ast.Inspect(nodeFunc(t, "node.go", "Run"), func(n ast.Node) bool {
		// THE DRAIN REQUEST IS THE HOST'S, LATCHED: the loop and the cache's stop
		// read one answer (latchedDrainRequest).
		if assign, ok := n.(*ast.AssignStmt); ok && len(assign.Lhs) == 1 && isIdent(assign.Lhs[0], "drainRequested") {
			call, ok := assign.Rhs[0].(*ast.CallExpr)
			latched = latched || ok && isIdent(call.Fun, "latchedDrainRequest") && len(call.Args) == 1 &&
				namesSelector(call.Args[0], "host", "DrainRequested")
		}

		literal, ok := n.(*ast.CompositeLit)
		if !ok || !namesSelector(literal.Type, "nodeclient", "LoopOptions") {
			return true
		}
		for _, element := range literal.Elts {
			field, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}

			key, ok := field.Key.(*ast.Ident)

			switch {
			case !ok:
			case key.Name == "HandOverOnStop":
				if value, ok := field.Value.(*ast.Ident); ok && value.Name == "handOver" {
					found[key.Name] = true
				}
			case key.Name == "DrainRequested":
				if isIdent(field.Value, "drainRequested") && latched {
					found[key.Name] = true
				}
			case key.Name == "Hurry":
				if namesSelector(field.Value, "host", key.Name) {
					found[key.Name] = true
				}
			case key.Name == "ImageAcceptanceDir":
				// Where the image commands read the deployment's acceptance.
				if types.ExprString(field.Value) == "cfg.Node.StateDir" {
					found[key.Name] = true
				}
			}
		}

		return true
	})

	for _, key := range []string{"HandOverOnStop", "DrainRequested", "Hurry", "ImageAcceptanceDir"} {
		if !found[key] {
			t.Errorf("the node loop is not given %s from what the config and the host say", key)
		}
	}
}

// THE NODE SAYS IT IS READY ONCE, AFTER ITS RUNNER IS BUILT AND BEFORE THE
// LOOP (NewNodeRunner and RunNodeLoop, the runtime billet's harnesses run
// too), and the guest cache answers only from the loop's readiness. A READY=1
// sent before the runner exists tells the service manager a node is serving
// that cannot take a command; one never sent leaves the unit starting until
// systemd kills it. And serveCache called anywhere but as the loop's Ready
// answers a guest before this process is registered and recovered.
func TestTheNodeIsReadyBeforeItsLoopAndServesTheCacheOnlyFromIt(t *testing.T) {
	t.Parallel()

	run := nodeFunc(t, "node.go", "Run")

	var built, ready, looped token.Pos

	readies, eager := 0, 0

	// SAID WHERE IT STANDS: a host.Ready in a function literal, a deferred or
	// a go statement runs at another time than its place in the source.
	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.DeferStmt, *ast.GoStmt:
			ast.Inspect(x, func(inner ast.Node) bool {
				if call, ok := inner.(*ast.CallExpr); ok && namesSelector(call.Fun, "host", "Ready") {
					t.Error("Node.Run calls host.Ready from a closure, a deferred or a go statement")
				}

				return true
			})

			return false
		}

		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		id, isIdent := call.Fun.(*ast.Ident)

		switch {
		case isIdent && id.Name == "NewNodeRunner" && !built.IsValid():
			built = call.Pos()
		case namesSelector(call.Fun, "host", "Ready"):
			readies++
			ready = call.Pos()
		case isIdent && id.Name == "RunNodeLoop" && !looped.IsValid():
			looped = call.Pos()
		}

		return true
	})

	if readies != 1 || !built.IsValid() || !looped.IsValid() || ready < built || ready > looped {
		t.Errorf("Node.Run calls host.Ready %d times, want once after NewNodeRunner and before RunNodeLoop", readies)
	}

	// EVERYWHERE IN Run, closures, deferred and go statements included: a
	// `go serveCache()` serves as early as a direct call.
	ast.Inspect(run.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "serveCache" {
				eager++
			}
		}

		return true
	})

	if eager != 0 {
		t.Errorf("Node.Run calls serveCache itself %d times; the cache is served only from the loop's Ready", eager)
	}

	// AND startNodeCache NEVER CALLS THE serve IT RETURNS: the one Serve is in
	// that callback (TestTheNodeCacheServesOnlyAfterRestoringItsMounts), so a
	// call of it here would serve before the loop is ready.
	ast.Inspect(nodeFunc(t, "nodecache.go", "startNodeCache").Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "serve" {
				t.Error("startNodeCache calls the serve callback it returns, so the cache answers before the loop is ready")
			}
		}

		return true
	})
}

// nodeFunc parses file, one of this package's sources, and returns its
// function or method named name.
func nodeFunc(t *testing.T, file, name string) *ast.FuncDecl {
	t.Helper()

	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}

	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}

	t.Fatalf("%s declares no %s", file, name)

	return nil
}

// namesSelector reports whether expr is pkg.name.
func namesSelector(expr ast.Expr, pkg, name string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}

	ident, ok := selector.X.(*ast.Ident)

	return ok && ident.Name == pkg
}

// EVERY NODE WHOSE STORE STANDS BETWEEN A JOB AND ITS START HAS A BREAKER, and no other
// does.
func TestAStoreBetweenAJobAndItsStartIsGuarded(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		provider config.ProviderKind
		store    string
	}{
		{config.ProviderFirecracker, "ceph"},
		{config.ProviderEC2, "ebs-s3"},
		{config.ProviderDocker, ""},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Node: &config.NodeConfig{
				Provider: tc.provider,
				StateDir: t.TempDir(),
				Cache:    &config.NodeCacheConfig{Listen: "172.20.0.1:7718", GuestEndpoint: "http://172.20.0.1:7718"},
			}}
			// NOTHING HERE IS CALLED: building the service asks none of them.
			service, err := NewNodeCacheService(cfg, "deployment-1", struct{ storecontract.Store }{},
				struct{ provider.VolumeAttacher }{}, struct{ NodeCacheControl }{})
			if err != nil {
				t.Fatalf("NewNodeCacheService: %v", err)
			}
			store, open, known := service.StoreBreakerOpen()
			if store != tc.store || known != (tc.store != "") || open {
				t.Fatalf("StoreBreakerOpen = %q, %v, %v, want %q", store, open, known, tc.store)
			}

			// THE GAUGE: 0 WHILE ITS JOBS ASK, AND NO SERIES FOR A STORE NOBODY GUARDS.
			snapshot := cacheBreakerSnapshot(service)
			if samples := snapshot[familyCacheBreakerOpen]; tc.store == "" {
				if len(samples) != 0 {
					t.Fatalf("a store nobody guards has a series: %+v", samples)
				}
			} else if len(samples) != 1 || samples[0].Value != 0 || samples[0].Labels[0] != tc.store {
				t.Fatalf("the gauge = %+v", samples)
			}
		})
	}
}

// PROVED USED, NOT ONLY SHOWN TO WORK: a breaker nothing probes never closes, and one nothing
// tells at a registration leaves a new control plane without its row.
func TestTheNodeRunsItsStoreGuardAndResendsAtRegistration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ file, function, want string }{
		{"nodecache.go", "startNodeCache", "RunStoreGuard"},
		{"nodecache.go", "NewNodeCacheService", "guardNodeStore"},
		{"node.go", "Run", "ResendStoreState"},
	} {
		called := false
		ast.Inspect(nodeFunc(t, tc.file, tc.function), func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch fun := call.Fun.(type) {
				case *ast.SelectorExpr:
					called = called || fun.Sel.Name == tc.want
				case *ast.Ident:
					called = called || fun.Name == tc.want
				}
			}

			return true
		})
		if !called {
			t.Errorf("%s no longer calls %s", tc.function, tc.want)
		}
	}
}
