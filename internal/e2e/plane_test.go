// Package e2e drives the whole of billet against a fake Actions service and a
// compute backend: the real docker one, or the simulated one that starts no
// compute.
//
// Every other suite tests one seam. This one tests the relationships between
// them, which is where the defects that survived unit tests have all lived: a
// message arrives on the wire, capacity is escrowed, a lease is bound, a
// registration is minted, a container starts, the job completes, the container
// is destroyed and the capacity comes back. Each of those steps is covered
// elsewhere; that they compose is only covered here.
//
// The GitHub side is fake and the compute side is SELECTABLE. billet's
// relationship with GitHub is a protocol it can be lied to about safely. Its
// relationship with a container runtime is one where the interesting failures
// come from the runtime actually behaving like itself, so the scenarios about
// the plane and the wire run over the real docker backend AND over the simulated
// one (backends): only the docker leg is evidence about a runtime, and the
// simulated leg is evidence that the scenario measures the plane rather than
// the runtime, on machines with no daemon to skip for.
package e2e

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/fakeactions"
	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/docker"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/scaleset"
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/server"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/wirecert"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A registered host in these tests is deliberately larger than any budget they
// set, so the deployment-wide ceiling stays the binding constraint and every
// test written before nodes carried capacity keeps measuring what it did.
const (
	testNodeVCPU   = 1 << 20
	testNodeMemory = 1 << 20 * config.GiB
)

// plane is a scripted Actions service: it holds a queue of messages a test can
// push to, and records what billet acquired and acknowledged.
//
// Scripted rather than simulated. It does not model GitHub's assignment
// behaviour — it serves exactly what a test queues, so an assertion is about
// billet's response to a stated situation rather than about a guess at GitHub's.
type plane struct {
	*fakeactions.Server

	t *testing.T

	mu        sync.Mutex
	queued    []map[string]any
	nextMsgID int
	acquired  []int64
	deleted   []int64
	setID     int

	// exists models whether the scale set has been created yet. Without it the
	// service reported the set as already present on the very first GET, so
	// billet correctly ADOPTED it and never issued a create — and a test asserting
	// on the create body was asserting on nothing.
	exists           bool
	registeredRunner string

	// tier is the label this service's one scale set carries, so a second
	// fake can stand in for a second target with a tier of its own.
	tier string

	// rest answers GitHub's REST record of workflow runs, for a test about one.
	rest http.HandlerFunc
}

// setREST names what answers GitHub's REST record of workflow runs.
func (p *plane) setREST(handler http.HandlerFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.rest = handler
}

const (
	testTier  = "billet-2vcpu-ubuntu-2404"
	testGroup = "billet"

	// Not the real runner image: the assertions are about billet starting and
	// stopping the right container, and a 2GB pull would turn this into a network
	// test that fails for reasons the code cannot cause.
	//
	// It does have to STAY RUNNING, though, which busybox does not — its default
	// command exits immediately, so recovery correctly treated every container as
	// a finished job and destroyed it. A real runner occupies its container for
	// the length of the job, and adoption is meaningless without that.
	testImage = "nginx:alpine"
)

func newPlane(t *testing.T) *plane {
	t.Helper()

	return newPlaneFor(t, testTier, 7)
}

// newPlaneFor is a fake Actions service for one tier, numbering its scale set
// as given so two services in one test cannot be confused for each other.
func newPlaneFor(t *testing.T, tier string, setID int) *plane {
	t.Helper()

	p := &plane{t: t, nextMsgID: 1, setID: setID, tier: tier}
	p.Server = fakeactions.New(t, p.route)

	return p
}

// route answers the scale-set API. The auth handshake is answered upstream by
// the shared fake, so everything here is protocol proper.
func (p *plane) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	p.mu.Lock()
	rest := p.rest
	p.mu.Unlock()

	if rest != nil && (strings.Contains(path, "/actions/runs/") || strings.Contains(path, "/actions/jobs/")) {
		rest(w, r)

		return
	}

	switch {
	// WHAT A BROKER ASKS BEFORE IT MINTS: the App's installation on the target.
	case strings.HasSuffix(path, "/orgs/acme/installation"):
		fakeactions.WriteJSON(p.t, w, map[string]any{
			"id": 67890, "account": map[string]string{"login": "acme", "type": "Organization"},
			"permissions": map[string]string{"metadata": "read", "organization_self_hosted_runners": "write"},
		})

	case strings.Contains(path, "runnergroups"):
		fakeactions.WriteJSON(p.t, w, fakeactions.ListJSON(
			map[string]any{"id": 1, "name": testGroup, "isDefaultGroup": false}))

	case strings.Contains(path, "/actions/runner-groups/1"):
		// allows_public_repositories IS IN EVERY ANSWER GitHub gives (measured
		// 2026-11-30 on a fresh organization's groups), and an untrusted docker
		// tier is refused at startup without it (ADR-034).
		fakeactions.WriteJSON(p.t, w, map[string]any{
			"restricted_to_workflows":    true,
			"selected_workflows":         []string{"acme/test/.github/workflows/e2e.yml@refs/heads/main"},
			"allows_public_repositories": false,
		})

	case strings.Contains(path, "acquirejobs"):
		p.acquireJobs(w, r)

	case strings.Contains(path, "generatejitconfig"):
		p.generateJIT(w, r)

	case r.Method == http.MethodGet && strings.Contains(path, "/agents"):
		p.mu.Lock()
		name := p.registeredRunner
		p.mu.Unlock()
		if name == "" || r.URL.Query().Get("agentName") != name {
			fakeactions.WriteJSON(p.t, w, map[string]any{"count": 0, "value": []any{}})
			return
		}
		fakeactions.WriteJSON(p.t, w, map[string]any{"count": 1,
			"value": []map[string]any{{"id": 99, "name": name, "runnerScaleSetId": p.setID}}})

	case r.Method == http.MethodDelete && strings.Contains(path, "/agents/99"):
		p.mu.Lock()
		p.registeredRunner = ""
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	case strings.HasSuffix(path, "/sessions"):
		fakeactions.WriteJSON(p.t, w, fakeactions.SessionJSON(
			"3f8a1c22-0000-4000-8000-000000000001", "billet-test",
			p.scaleSet(), p.URL+"/queue", "queue-token"))

	// Session teardown. The path is /sessions/{uuid}, so it must be matched
	// before the collection above would swallow it — hence HasSuffix there.
	case strings.Contains(path, "/sessions/"):
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && strings.Contains(path, "runnerscalesets"):
		p.mu.Lock()
		exists := p.exists
		p.mu.Unlock()

		// A SCALE SET READ BY ITS ID is one object, as GitHub answers it (the
		// private-pool proof reads its runnerGroupId, ADR-034); a search is a list.
		if exists && strings.HasSuffix(path, fmt.Sprintf("/runnerscalesets/%d", p.setID)) {
			fakeactions.WriteJSON(p.t, w, p.scaleSet())

			return
		}

		if !exists {
			fakeactions.WriteJSON(p.t, w, fakeactions.ListJSON())

			return
		}

		fakeactions.WriteJSON(p.t, w, fakeactions.ListJSON(p.scaleSet()))

	case r.Method == http.MethodPost && strings.Contains(path, "runnerscalesets"):
		p.mu.Lock()
		p.exists = true
		p.mu.Unlock()

		fakeactions.WriteJSON(p.t, w, p.scaleSet())

	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/queue/"):
		p.deleteMessage(w, path)

	case strings.HasPrefix(path, "/queue"):
		p.getMessage(w)

	default:
		p.t.Errorf("unexpected call %s %s", r.Method, path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// scaleSet is what the service reports for this tier.
//
// Exactly the labels billet asks for, and no more. An extra one here is not a
// harmless embellishment: reconciliation refuses to adopt a set whose labels it
// did not set, so a fake that adds "self-hosted" makes billet correctly reject
// the very set the fake just handed it — a failure that reads like billet's bug
// and is entirely the fake's.
func (p *plane) scaleSet() map[string]any {
	return fakeactions.ScaleSetJSON(p.setID, p.tier, testGroup, p.tier)
}

// getMessage serves the head of the queue, or 202 for "nothing right now".
//
// 202 IS THE ORDINARY ANSWER, not an error: the real service holds the
// connection open for the poll interval and then says nothing happened. A fake
// that returned 200-with-empty instead would let billet mishandle the common
// case undetected.
//
// THE HEAD IS NOT REMOVED HERE. An unacknowledged message is REDELIVERED — that
// is the vendored client's stated contract and the reason DeleteMessage exists —
// so a fake that popped on read could never catch a missing acknowledgement, and
// the test claiming to check for one passed against a billet that never acked.
// The message goes when its id is deleted.
func (p *plane) getMessage(w http.ResponseWriter) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.queued) == 0 {
		w.WriteHeader(http.StatusAccepted)

		return
	}

	fakeactions.WriteJSON(p.t, w, p.queued[0])
}

// deleteMessage acknowledges the head of the queue and drops it.
func (p *plane) deleteMessage(w http.ResponseWriter, path string) {
	id, err := strconv.ParseInt(strings.TrimPrefix(path, "/queue/"), 10, 64)
	if err != nil {
		p.t.Errorf("acknowledged a message with an unreadable id: %s", path)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.deleted = append(p.deleted, id)

	// Only the message actually acknowledged is dropped. Acking an id that is not
	// the head means the cursor has run ahead of the work, which is the failure
	// that loses a job silently.
	head, ok := 0, false

	if len(p.queued) > 0 {
		head, ok = p.queued[0]["messageId"].(int)
	}

	if ok && int64(head) == id {
		p.queued = p.queued[1:]
	} else {
		p.t.Errorf("acknowledged message %d, which is not the head of the queue", id)
	}

	w.WriteHeader(http.StatusNoContent)
}

// acquireJobs records what billet bid for and grants all of it.
func (p *plane) acquireJobs(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Errorf("read acquire body: %v", err)
	}

	var ids []int64

	if err := json.Unmarshal(body, &ids); err != nil {
		p.t.Errorf("acquire body is not a list of ids: %s", body)
	}

	p.mu.Lock()
	p.acquired = append(p.acquired, ids...)
	p.mu.Unlock()

	fakeactions.WriteJSON(p.t, w, map[string]any{"count": len(ids), "value": ids})
}

func (p *plane) generateJIT(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string `json:"name"`
		WorkFolder string `json:"workFolder"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		p.t.Errorf("decode jit request: %v", err)
	}
	p.mu.Lock()
	p.registeredRunner = req.Name
	p.mu.Unlock()

	fakeactions.WriteJSON(p.t, w, fakeactions.JitConfigJSON(99, req.Name, "encoded-jit-config"))
}

// queue pushes one message envelope containing the given job messages.
func (p *plane) queue(stats map[string]any, jobs ...map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.queued = append(p.queued, fakeactions.MessageJSON(p.t, p.nextMsgID, stats, jobs...))
	p.nextMsgID++
}

// ackedIDs reports the messages billet has acknowledged, in order.
func (p *plane) ackedIDs() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]int64(nil), p.deleted...)
}

func (p *plane) acquiredIDs() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]int64(nil), p.acquired...)
}

// ---------------------------------------------------------------- the stack --

// stack is billet, assembled the way cmd/billet assembles it.
type stack struct {
	// assembled is the control plane this stack runs, its served wire included.
	assembled *assembled

	// dir is the state directory, so a restart can be built over it.
	dir string

	// closeDB releases the state lock, which the next incarnation needs before it
	// can open the same directory. Idempotent — the cleanup calls it too.
	closeDB func()

	// db is the ledger this stack opened, so a test can seal admission the way
	// `billet drain` does rather than reach around the allocator.
	db *state.DB

	plane *plane
	// second is the second target's fake service, when the stack has one.
	second *plane
	alloc  *alloc.Allocator
	runner *node.Runner
	// tiers is the catalogue this stack was built with, so a test driving the
	// runner directly can send the shape the control plane would have sent.
	tiers     []config.Tier
	scheduler *app.Scheduler
	// provider is the compute backend the node runs: Docker unless the stack was
	// built with withBackend. kind and backend are what built it, so a restarted
	// stack over this one's state directory can run the same backend over the
	// same host (see sameBackend).
	provider provider.Provider
	kind     config.ProviderKind
	backend  func(t *testing.T, deployment string) provider.Provider
	node     string
	// wire is the node plane, present only on a wire stack. A compute barrier is
	// asked over it, so a test that proves one needs the real thing rather than
	// the in-process runner.
	wire *nodeplane.Plane
	// stopNode ends the node loop and waits for it, so a test can model a machine
	// that has genuinely stopped talking to this control plane rather than
	// writing `live = 0` under one that is still heartbeating. Idempotent.
	stopNode func()
	// wireAddr is where the node wire is listening, so a test can be a node the
	// nodeclient in this build cannot be — one that negotiates an older wire.
	wireAddr string
	// guestCache is the node's guest cache service, present only on a wire stack
	// built withGuestReports, so a test can be the guest's agent.
	guestCache *node.CacheService
	// firstNode is what the first node process of a wire stack was started with, so a
	// test can start its replacement under the same name, over the same home records,
	// with a backend and homes of its own (startNodeLoop).
	firstNode nodeProcess

	// hurry is the operator's second signal, and the only thing that ends a drain
	// holding work that never completes — which is what most of these scenarios
	// deliberately hold. Closed by run's stop function.
	//
	// A Once because a stack can be run more than once and closing a closed
	// channel panics, which would surface as a mysterious failure in whichever
	// test happened to do it second.
	hurry     chan struct{}
	hurryOnce sync.Once

	// timings is where this stack's listeners report how long their loops take.
	timings *server.ListenerTimings
}

func newStack(t *testing.T, opts ...stackOpt) *stack {
	t.Helper()

	return newStackIn(t, t.TempDir(), newPlane(t), opts...)
}

// newWireStack builds the same stack with the node REACHED OVER THE WIRE.
//
// The one place a real control plane, a real HTTP listener, a real node loop and
// a real Docker daemon are all in play at once. It matters because the wire is
// the only part with no in-process equivalent to fall back on: every unit test
// of it necessarily supplies one side.
//
// It used to be possible to skip this path entirely: `server --dev` ran a node
// in the control plane's own process. With that gone the wire carries every
// deployment shape billet has, including the single-machine one.
func newWireStack(t *testing.T, opts ...stackOpt) *stack {
	t.Helper()

	return newStackIn(t, t.TempDir(), newPlane(t), append([]stackOpt{overTheWire}, opts...)...)
}

// sameBackend is what a stack restarted over this one's state directory passes
// to newStackIn, so the restart runs the SAME backend over the SAME host.
//
// A restart is a new process with empty memory over surviving state, and on the
// simulated backend the surviving compute lives in the shared Host the builder
// closes over; a restarted stack built without this would get an empty host and
// prove that nothing survives a fresh install, which is not the scenario.
func (s *stack) sameBackend() []stackOpt {
	if s.backend == nil {
		return nil
	}

	return []stackOpt{withBackend(s.kind, s.backend)}
}

// simulatedRunsFor is how long a simulated runner occupies its instance on the
// shared stack: until GitHub says the job is done, which is what `sleep 300`
// models for the docker tier. A year is "never" for a test and stays a real
// duration on the wall clock, so nothing depends on how the backend reads a
// zero, and nothing here steers the backend's clock.
const simulatedRunsFor = 365 * 24 * time.Hour

// backend is one compute backend the shared stack can carry, and the options
// that build a stack over it.
type backend struct {
	name string
	opts []stackOpt
}

// backends are the backends every plane-and-wire scenario runs over, as
// subtests: `for _, b := range backends() { t.Run(b.name, ...) }`.
//
// THE SCENARIOS THAT DO THIS ARE ABOUT THE PLANE AND THE WIRE, and reach the
// backend, where they reach it at all, only through the provider contract.
// Running each over docker AND over the simulated backend gives the suite a run
// on a machine with no daemon (the docker leg skips there and the simulated leg
// never does), and for a scenario that launches compute it also proves the
// scenario measures the plane rather than the runtime. A scenario that never
// launches anything (the acknowledgement order, the scale-set label, the
// unreachable host) gains only the daemon-free run. Only the docker leg says
// anything about a real runtime; a claim in a scenario's comment about a REAL
// container is a claim about that leg.
//
// A Host per call, so each scenario's simulated leg has one of its own that
// every stack the scenario builds shares: a restart re-adopts what the previous
// process launched, and a second deployment on the same machine is really on
// the same machine. A table and subtests rather than a helper taking the
// scenario as a function, because a function with a *testing.T that does not
// begin with t.Helper is a lint finding, and one that does would report every
// failure at the helper's call site instead of the assertion.
func backends() []backend {
	return []backend{
		{name: "docker"},
		{name: "simulated", opts: []stackOpt{
			withBackend(config.ProviderSimulated, simulatedBackend(simulated.NewHost())),
		}},
	}
}

// simulatedBackend builds simulated providers over one shared host.
func simulatedBackend(host *simulated.Host) func(t *testing.T, deployment string) provider.Provider {
	return func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		p, err := simulated.New(deployment, simulated.OnHost(host),
			simulated.WithLogger(testLogger(t)))
		if err != nil {
			t.Fatalf("simulated.New: %v", err)
		}

		return p
	}
}

// stackOpt varies how a stack is assembled.
type stackOpt func(*stackConfig)

type stackConfig struct {
	wire      bool
	untrusted bool
	// edgeGitHub is where the edge's sign-in App asks GitHub: a test's stand-in.
	edgeGitHub string
	// edgeListener is what the edge serves on: a test binds it first so its port
	// is the test's alone.
	edgeListener net.Listener
	// edgeIssuerRoots is the only authority an OpenID Connect issuer's
	// certificate is trusted under: a test's issuer over TLS.
	edgeIssuerRoots *x509.CertPool
	// noFirstNode starts no node for a wire stack: its first node is the test's to
	// start, through whatever is in front of the wire.
	noFirstNode bool
	// configure adjusts the control plane's config before it is assembled.
	configure func(*config.Config)
	// tokens, when set, gives the deployment a token source in place of the App key,
	// built over the stack's own identity directory and plane.
	tokens func(t *testing.T, dir string, p *plane) billetgithub.TokenSource
	// tiers, when set, replaces the harness's built-in catalogue. It is how a
	// test drives a config it did NOT hand-write — a `billet init` generation —
	// through the real stack, to prove the trust/runner-group/workflow policy it
	// produced actually launches a job rather than merely loading.
	tiers []config.Tier
	// now, when set, replaces the allocator's clock. It exists for exactly one
	// thing: alloc's absence grace is five minutes, and a test that waited it out
	// on real hardware would be a test nobody runs. Everything else in these
	// stacks stays on the real clock.
	now func() time.Time
	// reapEvery replaces the harness's 200ms reaper tick.
	//
	// IT EXISTS TO TAKE THE SWEEP OUT OF A SCENARIO, not to make one faster. The
	// reaper dispatches CommandSweep to the fleet, and cancelling the control
	// plane does not join a sweep the node has ALREADY been given — so a test
	// that puts compute on the host after stopping the server is otherwise racing
	// a destroy that is already on its way.
	reapEvery time.Duration
	// kind and backend replace the stack's compute: the kind the node registers
	// as, and a constructor for the provider over this stack's deployment
	// identity. Unset means the real docker backend, which every scenario written
	// before a second backend existed keeps measuring.
	kind    config.ProviderKind
	backend func(t *testing.T, deployment string) provider.Provider
	// retryDisrupted, when set, gives the stack's tier retry.disrupted, and the
	// loop a pace a test can wait out.
	retryDisrupted int
	// retryStranded, when set, gives the stack's tier retry.stranded.
	retryStranded bool
	// strandedAfter, when set, replaces how long a launch that started nothing waits
	// before its job is asked about.
	strandedAfter time.Duration
	// nodeDrainTimeout is the node's `drain_timeout`, which decides when a drain
	// starts SAYING it is long and nothing else.
	//
	// IT EXISTS SO A TEST CAN OUTLIVE IT. The value used to bound the wait and
	// then destroy whatever was still running, which made a timer the thing that
	// failed somebody's build; the deadline is gone and the number is left as a
	// reporting threshold. A test that leaves it at the six-hour default can never
	// tell the two apart, because it never reaches one. Set it small and a drain
	// that is still waiting long past it is the difference, observed.
	nodeDrainTimeout time.Duration
	// plane are options for the node plane, after the assembly's own.
	plane []nodeplane.Option
	// second, when set, adds a SECOND GitHub target: a repository served by
	// its own fake Actions service and its own client, with one untrusted tier
	// on it. Only the wire stack carries it, because that is the shape in
	// which the plane's per-target routing exists.
	second *secondTarget
	// guestReports gives the wire stack's node a guest cache service that takes
	// its guests' own reports (node.monitoring.guest), built as the node command
	// builds it over a store that holds no volumes.
	guestReports bool
	// homes, when set, builds the wire stack's node's home backends over the stack's
	// deployment, as `billet node` builds them from node.ceph.homes (app.NodeHomes).
	homes func(t *testing.T, deployment string) map[string]node.HomeAttacher
	// leaseTTL, when set, replaces the allocator's lease TTL, so a test can outlive
	// it.
	leaseTTL time.Duration
	// writeAccess, when set, replaces grantedWriteAccess as what proves a workspace's
	// owner and mints its repository token.
	writeAccess workspacectl.WriteAccess
	// workspaceOpts are the workspace controller's options after every other, so one of
	// them replaces what the configuration built (a backend's homes among them).
	workspaceOpts []workspacectl.Option
}

// nodeHomesOf is the node's home backends the stack's configuration builds, none
// without one.
func nodeHomesOf(t *testing.T, sc stackConfig, deployment string) map[string]node.HomeAttacher {
	t.Helper()

	if sc.homes == nil {
		return nil
	}

	return sc.homes(t, deployment)
}

// withLeaseTTL gives the stack's allocator a lease TTL a test can outlive.
func withLeaseTTL(d time.Duration) stackOpt { return func(c *stackConfig) { c.leaseTTL = d } }

// withWriteAccess proves the stack's workspace owners, and mints their tokens, with access.
func withWriteAccess(access workspacectl.WriteAccess) stackOpt {
	return func(c *stackConfig) { c.writeAccess = access }
}

// secondTarget is a repository target beside the harness's organization.
type secondTarget struct {
	plane *plane
	label string
}

// withSecondTarget serves a second, repository-scoped target through p, with
// one untrusted tier labelled as given. p must have been built with that label
// (newPlaneFor), so its scale set carries it.
func withSecondTarget(p *plane, label string) stackOpt {
	return func(c *stackConfig) { c.second = &secondTarget{plane: p, label: label} }
}

// directRunner drives the node runtime without a socket between it and the
// control plane.
//
// A TEST HARNESS, NOT A DEPLOYMENT SHAPE. billet has no in-process node any
// more, so the only thing that supplies a launch with its tier shape in
// production is the plane's dispatch. This stands in for that, which is exactly
// why the wire has its own end-to-end stack: a bug in what the plane puts ON the
// command is invisible from here.
type directRunner struct {
	runner *node.Runner
	tiers  []config.Tier
	// kind is the backend the runner drives, which selects the tier's image and
	// command the way the plane's dispatch does.
	kind config.ProviderKind
}

func (d directRunner) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	for i := range d.tiers {
		if d.tiers[i].Label == lease.Tier {
			return d.runner.Launch(ctx, lease,
				nodeapi.TierSpecOf(d.tiers[i], d.kind), job)
		}
	}

	return fmt.Errorf("e2e: no tier %q in the test catalogue", lease.Tier)
}

func (d directRunner) Destroy(ctx context.Context, requestID int64) error {
	return d.runner.Destroy(ctx, requestID)
}

func (d directRunner) Sweep(ctx context.Context) error { return d.runner.Sweep(ctx) }
func (d directRunner) Tend(ctx context.Context) error  { return d.runner.Tend(ctx) }
func (d directRunner) KeepAlive(ctx context.Context)   { d.runner.KeepAlive(ctx) }

// overTheWire puts a real node wire between the control plane and the runner.
func overTheWire(c *stackConfig) { c.wire = true }

// withTokens gives the deployment a token source and no App key.
func withTokens(build func(t *testing.T, dir string, p *plane) billetgithub.TokenSource) stackOpt {
	return func(c *stackConfig) { c.tokens = build }
}

// withTiers drives the stack from a supplied catalogue instead of the built-in
// one, so a test can prove a generated config's tiers launch.
func withTiers(ts []config.Tier) stackOpt {
	return func(c *stackConfig) { c.tiers = ts }
}

// withPlane steers the node plane, after the assembly's own options.
func withPlane(opts ...nodeplane.Option) stackOpt {
	return func(c *stackConfig) { c.plane = append(c.plane, opts...) }
}

// withConfigure adjusts the control plane's config before it is assembled.
func withConfigure(fn func(*config.Config)) stackOpt {
	return func(c *stackConfig) { c.configure = fn }
}

// withEdgeGitHub points the edge's sign-in App at a stand-in for GitHub.
func withEdgeGitHub(url string) stackOpt {
	return func(c *stackConfig) { c.edgeGitHub = url }
}

// withEdgeListener serves the edge on a listener the test bound.
func withEdgeListener(ln net.Listener) stackOpt {
	return func(c *stackConfig) { c.edgeListener = ln }
}

// withEdgeIssuerRoots trusts an issuer the test serves over TLS under pool alone.
func withEdgeIssuerRoots(pool *x509.CertPool) stackOpt {
	return func(c *stackConfig) { c.edgeIssuerRoots = pool }
}

// withRetryDisrupted sets retry.disrupted on every tier.
func withRetryDisrupted(n int) stackOpt {
	return func(c *stackConfig) { c.retryDisrupted = n }
}

// withRetryStranded sets retry.stranded on the stack's tier.
func withRetryStranded() stackOpt {
	return func(c *stackConfig) { c.retryStranded = true }
}

// withStrandedAfter shortens the wait before a launch that started nothing is asked
// about, which is otherwise fifteen minutes.
func withStrandedAfter(d time.Duration) stackOpt {
	return func(c *stackConfig) { c.strandedAfter = d }
}

// withReapInterval replaces the harness's reaper tick.
func withReapInterval(d time.Duration) stackOpt {
	return func(c *stackConfig) { c.reapEvery = d }
}

// withClock drives the allocator from a clock the test can move forward.
func withClock(now func() time.Time) stackOpt {
	return func(c *stackConfig) { c.now = now }
}

// withBackend runs the stack's node over another compute backend.
//
// The constructor is handed the stack's deployment identity rather than a
// finished provider, because that identity is minted inside the stack and every
// backend owns its instances by it.
func withBackend(
	kind config.ProviderKind, build func(t *testing.T, deployment string) provider.Provider,
) stackOpt {
	return func(c *stackConfig) { c.kind, c.backend = kind, build }
}

// withNodeDrainTimeout sets the node's drain_timeout, so a test can watch a
// drain run past it. See stackConfig.nodeDrainTimeout.
func withNodeDrainTimeout(d time.Duration) stackOpt {
	return func(c *stackConfig) { c.nodeDrainTimeout = d }
}

// untrustedPool makes a test tier model a pool where any admitted workflow may
// be hostile. Docker then has to refuse it before a registration is minted.
func untrustedPool(c *stackConfig) { c.untrusted = true }

// newStackIn builds a stack over a GIVEN state directory and service.
//
// Restarting billet is exactly this: a new process over the same state and the
// same deployment identity, with empty in-memory maps. A test that built a fresh
// state directory instead would be testing a first run, which is the case where
// there is nothing to recover.
func newStackIn(t *testing.T, dir string, p *plane, opts ...stackOpt) *stack {
	t.Helper()

	var sc stackConfig

	for _, o := range opts {
		o(&sc)
	}

	kind := sc.kind
	if kind == "" {
		kind = config.ProviderDocker
	}

	// ONLY A DOCKER STACK NEEDS A DAEMON. A stack over another backend runs
	// wherever the tests do, which is the point of having one.
	if kind == config.ProviderDocker {
		if _, err := exec.LookPath("docker"); err != nil {
			t.Skip("docker is not installed")
		}
	}

	clientCfg := scaleset.Config{
		Target:         billetgithub.OrganizationTarget("acme"),
		GitHubURL:      p.URL,
		ClientID:       "12345",
		InstallationID: 67890,
		PrivateKey:     p.PrivateKeyPEM(),
		AppID:          12345,
		APIURL:         p.URL + "/api/v3",
	}
	if sc.tokens != nil {
		clientCfg.ClientID, clientCfg.PrivateKey = "", ""
		clientCfg.Tokens = sc.tokens(t, dir, p)
	}

	client, err := scaleset.New(clientCfg, nil)
	if err != nil {
		t.Fatalf("scaleset.New: %v", err)
	}

	// A FRESH STACK STARTS FROM THE TEMPLATE LEDGER; a restarted one reopens what
	// its predecessor wrote, which a seed would hide.
	if _, err := os.Stat(state.LedgerPath(dir)); errors.Is(err, os.ErrNotExist) {
		ledgertest.Seed(t, dir)
	}

	// WHAT THE TIER RUNS FOLLOWS THE BACKEND. The docker tier sleeps inside a
	// container that keeps running; the simulated tier's command is the backend's
	// own vocabulary for the same thing.
	image, command := testImage, []string{"sleep", "300"}
	if kind == config.ProviderSimulated {
		image, command = "simulated", simulated.RunFor(simulatedRunsFor)
	}

	tiers := sc.tiers
	if tiers == nil {
		tiers = []config.Tier{{
			Label:       testTier,
			Provider:    kind,
			VCPU:        2,
			Memory:      2 * config.GiB,
			Disk:        10 * config.GiB,
			Image:       image,
			RunnerGroup: testGroup,
			GuestOS:     config.GuestLinux,
			Trust:       config.WorkloadTrusted,
			Workflows:   []string{"acme/test/.github/workflows/e2e.yml@refs/heads/main"},

			// SAID EXPLICITLY, because this is not a runner image. These tests are
			// about the plane's lifecycle — a container that starts, stays up, and is
			// destroyed — so what runs inside only has to keep running. The stock
			// default (./run.sh) does not exist in nginx:alpine, and a container that
			// exits at once fails every "is it still running" assertion here for a
			// reason that has nothing to do with what is being tested.
			Command: command,
		}}
	}
	if sc.untrusted {
		tiers[0].Trust = config.WorkloadUntrusted
		tiers[0].Workflows = nil
	}
	if sc.retryDisrupted > 0 || sc.retryStranded {
		tiers[0].Retry = &config.TierRetry{Disrupted: sc.retryDisrupted, Stranded: sc.retryStranded}
	}

	// THE TARGETS, ASSEMBLED THE WAY THE CLI ASSEMBLES THEM: a client per
	// target, which internal/app turns into the server's targets and the node
	// plane's one registration source per target. The second tier, when there
	// is one, is the first with its own label.
	//
	// A SECOND ORGANIZATION, NOT A REPOSITORY, and the reason is the harness:
	// a repository target's tiers are untrusted by rule, and both backends
	// here refuse untrusted work (docker shares the kernel; the simulated one
	// stands in only for work billet already vouches for), so no job on a
	// repository target can run in this suite. Per-target routing is the same
	// mechanism whichever scope the second target has; the repository path is
	// proved by internal/scaleset's wire test and the live measurement.
	targets := []app.Target{{Config: config.GitHubTarget{Name: config.DefaultTargetName, Org: "acme"}, Client: client}}

	if sc.second != nil {
		if !sc.wire {
			t.Fatal("a second target needs the wire stack; the in-process runner has no per-target routing")
		}

		tiers[0].Target = config.DefaultTargetName

		extra := tiers[0]
		extra.Label = sc.second.label
		extra.Target = "beta"
		tiers = append(tiers, extra)

		second, err := scaleset.New(scaleset.Config{
			Target:         billetgithub.OrganizationTarget("beta"),
			GitHubURL:      sc.second.plane.URL,
			ClientID:       "67890",
			InstallationID: 98765,
			PrivateKey:     sc.second.plane.PrivateKeyPEM(),
			AppID:          67890,
			APIURL:         sc.second.plane.URL + "/api/v3",
		}, nil)
		if err != nil {
			t.Fatalf("scaleset.New for the second target: %v", err)
		}

		targets = append(targets, app.Target{Config: config.GitHubTarget{Name: "beta", Org: "beta"}, Client: second})
	}

	reapEvery := sc.reapEvery
	if reapEvery == 0 {
		reapEvery = 200 * time.Millisecond
	}

	steering := &app.Steering{
		Plane:           sc.plane,
		Owner:           harnessOwner,
		EdgeGitHub:      sc.edgeGitHub,
		EdgeListener:    sc.edgeListener,
		EdgeIssuerRoots: sc.edgeIssuerRoots,
		Server: []server.ControlPlaneOption{
			// Fast, because the sweep rides this tick and a test that waits a minute
			// for it is a test nobody runs.
			server.WithReapInterval(reapEvery),
			// AND A DRAIN THESE TESTS DO NOT WAIT OUT.
			//
			// Stopping the plane begins a drain, and these scenarios stop it while a
			// container is deliberately still running — the fake GitHub never sends
			// the completion, because the point of the scenario was what happens
			// BEFORE one. A drain waits for as long as the work takes, so the plane
			// correctly sits there forever; `hurry` below is what ends it.
			//
			// THE TIMEOUT NO LONGER ENDS ANYTHING, and using it to stop the plane was
			// only ever available while expiry destroyed the running job. It is left
			// short so these scenarios exercise the overrun REPORT rather than
			// sitting silent, which is all it decides now.
			server.WithDrainTimeout(200 * time.Millisecond),
			// A PACE THE RE-RUN TESTS CAN WAIT OUT. The loop runs in every scenario, and
			// only a tier with retry.disrupted gives it a job to decide.
			server.WithRerunPacing(100*time.Millisecond, time.Millisecond),
			// AND ONE THE ALERT TESTS CAN: the loops start only for a config with rules.
			server.WithAlertPacing(100*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond),
		},
	}
	if sc.now != nil {
		steering.Allocator = append(steering.Allocator, alloc.WithClock(sc.now))
	}
	if sc.leaseTTL > 0 {
		steering.Allocator = append(steering.Allocator, alloc.WithLeaseTTL(sc.leaseTTL))
	}
	// A PACE A TEST CAN WAIT OUT for the workspace controller, which passes every
	// few seconds in a deployment.
	steering.Workspaces = append(steering.Workspaces,
		workspacectl.WithInterval(100*time.Millisecond, 500*time.Millisecond),
		workspacectl.WithAbsence(100*time.Millisecond, time.Second),
		// THE STACK RUNS NO GITHUB OF WORKSPACES: fakeactions stands in for the
		// scale-set API alone, so the owner's write access is granted here, and its
		// proof is internal/github's and app's to test (#512).
		workspacectl.WithWriteAccess(grantedWriteAccess{}))
	if sc.writeAccess != nil {
		steering.Workspaces = append(steering.Workspaces, workspacectl.WithWriteAccess(sc.writeAccess))
	}
	steering.Workspaces = append(steering.Workspaces, sc.workspaceOpts...)
	// AND FOR THE BROWSER SESSION CONTROLLER, on the stack's clock when it has one, so a
	// session's timeouts are steered with the ledger's.
	steering.Browsers = append(steering.Browsers, browserctl.WithInterval(100*time.Millisecond),
		browserctl.WithAbsence(100*time.Millisecond, time.Second))
	if sc.now != nil {
		steering.Browsers = append(steering.Browsers, browserctl.WithClock(sc.now))
	}
	// AND FOR THE SCHEDULE CONTROLLER (#1321), at a pace a test can wait out.
	steering.Schedules = append(steering.Schedules, schedulectl.WithInterval(100*time.Millisecond))
	if sc.now != nil {
		steering.Schedules = append(steering.Schedules, schedulectl.WithClock(sc.now))
	}
	if sc.strandedAfter > 0 {
		steering.Server = append(steering.Server, server.WithStrandedAfter(sc.strandedAfter))
	}

	assembledCfg := harnessConfig(dir, 8, 16*config.GiB, tiers)
	if sc.configure != nil {
		sc.configure(assembledCfg)
	}

	c := openAssembled(t, assembledCfg, targets, steering)
	a := c.ctl.Allocator()

	// A per-test deployment identity, so two of these running concurrently do not
	// enumerate each other's containers. This is the property state.DeploymentID
	// exists for, exercised here rather than asserted about.
	deployment := c.ctl.Deployment()

	const host = "e2e-host"

	var prov provider.Provider = docker.New(deployment)
	if sc.backend != nil {
		prov = sc.backend(t, deployment)
	}

	// Whatever this test leaves behind goes with it, even on a failure path. Safe
	// to register per incarnation: it runs after the test body, so nothing it
	// destroys is still under assertion.
	t.Cleanup(func() {
		// BOUNDED, BECAUSE THIS TALKS TO A REAL CONTAINER RUNTIME. Every wait in
		// these tests carries a deadline, but this does not wait — it CALLS, and a
		// loaded or wedged Docker daemon answers whenever it feels like it. With no
		// deadline the call blocks until the whole test binary is killed, which
		// reports as a package that ran for six minutes and a goroutine dump,
		// rather than as one sweep that could not reach the daemon.
		//
		// WithoutCancel is still right — cleanup has to outlive the test's own
		// context — but WithoutCancel alone removes the deadline as well, which is
		// how something that only ever waits a moment became something that can
		// wait forever.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 90*time.Second)
		defer cancel()

		instances, err := prov.List(ctx)
		if err != nil {
			t.Logf("the container sweep could not list what this test left behind, so some "+
				"may survive it: %v", err)

			return
		}

		for _, inst := range instances {
			if _, err := prov.Destroy(ctx, inst.ID); err != nil {
				t.Logf("the container sweep could not remove %s: %v", inst.ID, err)
			}
		}
	})

	log := testLogger(t)

	// CREATED BEFORE THE NODE, because the node loop takes it too. A drain is a
	// drain on both sides of the wire: a node whose compute never completes waits
	// exactly as the control plane does, and without the second signal these
	// scenarios hang in cleanup rather than in an assertion.
	hurry := make(chan struct{})

	var (
		runner     *node.Runner
		wire       *nodeplane.Plane
		stopNode   = func() {}
		wireAddr   string
		nodeRunner dispatch.Runner
		guestCache *node.CacheService
		firstNode  nodeProcess
	)

	switch {
	case sc.wire && sc.noFirstNode:
		wire, wireAddr = c.wire.Plane(), c.wire.Addr
	case sc.wire:
		firstNode = nodeProcess{
			host: host, deployment: deployment, provider: prov, kind: kind,
			hurry: hurry, drainTimeout: sc.nodeDrainTimeout, guestReports: sc.guestReports,
			homes:       nodeHomesOf(t, sc, deployment),
			homeRecords: filepath.Join(t.TempDir(), "homes"),
		}
		first := startFirstNode(t, log, c, firstNode)
		runner, stopNode, guestCache = first.runner, first.stop, first.guestCache
		wire, wireAddr = c.wire.Plane(), c.wire.Addr
	default:
		// PRE-REGISTERED ONLY FOR THE IN-PROCESS STACK, and after the fleet was
		// forgotten, as a registration over the wire would be. Over the wire the
		// plane's own registration must write this row, so doing it there would
		// hide a regression that stopped it — the node would bind happily against
		// a row this harness had helpfully created.
		if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: host, Provider: kind,
			VCPU: testNodeVCPU, Memory: testNodeMemory, Architectures: harnessArchitectures(kind, nil)}); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		runner = node.New(a, host, app.JITSource{Client: client, Pool: a}, prov, log)
		nodeRunner = directRunner{runner: runner, tiers: tiers, kind: kind}
	}

	scheduler := c.schedule(t, app.ScheduleOptions{Hurry: hurry, NodeRunner: nodeRunner})

	// A SEALING KEY, as an operator's `billet sealing key create` makes one: a workspace's
	// generation is sealed under its own data key, wrapped under it, and a deployment with
	// none suspends nothing (#514). Idempotent, so a stack restarted over the same directory,
	// or a test that mints its own, keeps the one it has.
	if _, _, _, err := app.MintSealingKey(t.Context(), a, dir, c.ctl.Deployment(), "e2e"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	var secondPlane *plane
	if sc.second != nil {
		secondPlane = sc.second.plane
	}

	return &stack{
		timings: c.ctl.ListenerTimings(),
		hurry:   hurry,
		dir:     dir, closeDB: c.close, plane: p, second: secondPlane, alloc: a, db: c.ctl.Ledger(),
		runner: runner, scheduler: scheduler, provider: prov, kind: kind, backend: sc.backend,
		node: host, tiers: tiers,
		wire: wire, stopNode: stopNode, wireAddr: wireAddr, guestCache: guestCache, firstNode: firstNode,
		assembled: c,
	}
}

// startFirstNode starts the first node process against the control plane's
// wire and waits for it to register, as `billet node` on a host beside the
// control plane would.
func startFirstNode(t *testing.T, log *slog.Logger, c *assembled, np nodeProcess) *nodeLoop {
	t.Helper()

	first := startNodeLoop(t, log, c.wire.Addr, np)
	c.awaitRegistered(t)

	return first
}

// nodeProcess is one node process worth of configuration: what it runs, who it
// belongs to, and the second signal that ends its drain.
type nodeProcess struct {
	host, deployment string
	provider         provider.Provider
	kind             config.ProviderKind
	shapes           []config.RemoteShape
	hurry            <-chan struct{}
	// supersedable means this process may be replaced under its name by another
	// the test starts, and its loop ending with ErrSuperseded is the scenario
	// rather than a failure.
	supersedable bool
	// refusable means the control plane may refuse this process, and its loop
	// ending with ErrRefused is the scenario rather than a failure; nodeLoop.ended
	// says what it ended with.
	refusable bool
	// drainTimeout is the node's drain_timeout: when a drain starts SAYING it is
	// long, and nothing else. Zero leaves nodeclient's own default, which is
	// hours — fine for every scenario that never reaches it, and useless to one
	// whose subject is that the number no longer ENDS anything.
	drainTimeout time.Duration
	// guestReports gives the node a guest cache service that takes its guests'
	// own reports; see stackConfig.guestReports.
	guestReports bool
	// homes are the home backends the node provisions, as `billet node` gives its
	// runner and its registration; none provisions none.
	homes map[string]node.HomeAttacher
	// homeRecords is where the node records each compute's home.
	homeRecords string
	// identity is the certificate a node dialling over mutual TLS presents, loaded as
	// `billet node` loads it, whose addr then says https itself. Nil is the plain wire
	// of a loopback control plane.
	identity *wirecert.Rotating
	// controllers, when set, are every control-plane address the node dials
	// (node.server_addrs), in place of the one startNodeLoop is given.
	controllers []string
}

// nodeLoop is one running node process: its runner, the incarnation it minted,
// the function that stops it, a channel closed when its loop has ended — on its
// own or because it was stopped — and its guest cache service, if it has one.
type nodeLoop struct {
	runner      *node.Runner
	incarnation string
	stop        func()
	done        <-chan struct{}
	guestCache  *node.CacheService
	// endErr is what the loop returned, written before done is closed.
	endErr *error
}

// ended waits for the loop to end on its own and answers what it returned.
func (l *nodeLoop) ended(t *testing.T) error {
	t.Helper()

	select {
	case <-l.done:
		return *l.endErr
	case <-time.After(30 * time.Second):
		t.Fatal("the node loop did not end")

		return nil
	}
}

// startNodeLoop runs one node process against the wire at addr.
//
// SEPARATE FROM wireUp SO A TEST CAN START A SECOND PROCESS under the same name
// over the same backend — which is what a node restart is, and the only way to
// give the control plane a replacement incarnation to talk to. The incarnation
// comes back so a test can wait for THAT process to be current rather than for
// the previous one to be gone, and `done` so a test can wait for a superseded
// process to finish draining on its own.
func startNodeLoop(t *testing.T, log *slog.Logger, addr string, np nodeProcess) *nodeLoop {
	t.Helper()

	// A TLS NODE'S ADDRESS SAYS https ITSELF; a plain one is given its scheme here.
	scheme := "http://"
	if np.identity != nil {
		scheme = ""
	}

	nodeCfg := &config.NodeConfig{Name: np.host, ServerAddr: scheme + addr}
	if np.controllers != nil {
		nodeCfg.ServerAddr = ""
		for _, a := range np.controllers {
			nodeCfg.ServerAddrs = append(nodeCfg.ServerAddrs, scheme+a)
		}
	}

	nc, err := app.NewNodeClient(&config.Config{Node: nodeCfg}, np.identity)
	if err != nil {
		t.Fatalf("app.NewNodeClient: %v", err)
	}

	// THE CLIENT IS BOTH LEDGER AND MINT, exactly as `billet node` wires it. The
	// runner has no idea it became remote.
	// A PROFILE SPOOL OF ITS OWN, as `billet node` keeps one under its state directory.
	runnerOpts := []node.Option{node.WithBrowserProfiles(filepath.Join(t.TempDir(), "browser-profiles"))}

	var guestCache *node.CacheService

	if np.guestReports {
		guestCache = guestCacheService(t, np.host, np.deployment, nc)
		runnerOpts = append(runnerOpts, node.WithCacheService(guestCache))
	}

	if len(np.homes) > 0 {
		runnerOpts = append(runnerOpts, node.WithHomes(np.homes, np.homeRecords))
	}

	// A GENERATION SEALED UNDER ITS WORKSPACE'S KEY, as `billet node` seals one (#514).
	runnerOpts = append(runnerOpts, node.WithGenerationSealers(app.NodeGenerationSealers(np.deployment)))

	// ITS PROVIDER'S RECORD OF ITS GUESTS' NETWORKS, as `billet node` hands its runner the
	// Firecracker provider's (app's nodeEgressOptions), so what a guest's resolver refused is
	// read where production reads it (#1513).
	if fc, ok := np.provider.(interface{ EgressHost() *egress.Host }); ok && fc.EgressHost() != nil {
		runnerOpts = append(runnerOpts, node.WithEgress(fc.EgressHost(), false))
	}

	runner := app.NewNodeRunner(nc, np.host, np.provider, log, runnerOpts...)

	loopCtx, cancel := context.WithCancel(t.Context())
	ctx := loopCtx

	var loop sync.WaitGroup

	loop.Add(1)

	done := make(chan struct{})
	endErr := new(error)

	go func() {
		defer loop.Done()
		defer close(done)

		// Run only ends when the context does; anything else is a real failure —
		// unless the test is about this process being superseded.
		err := app.RunNodeLoop(ctx, nc, runner, nodeclient.LoopOptions{
			Provider:   np.kind,
			Deployment: np.deployment,
			// What this host contributes. Required now: a node reporting nothing is
			// refused rather than joining the fleet and never being chosen.
			VCPU:      testNodeVCPU,
			Memory:    testNodeMemory,
			EC2Shapes: np.shapes,
			// WHAT IT CAN DO WITH WORKSPACES, read from its provider as `billet node`
			// reads it: nothing on docker, goldens and workspaces on the simulated
			// backend.
			Workspaces: app.WorkspaceCapabilityWithHomes(app.NodeWorkspaceCapability(ctx, np.provider, log), np.homes),
			// THE ARCHITECTURES A REAL NODE REPORTS (app.NodeArchitectures): a host-run
			// backend's is the host's, so a generated tier naming its `arch` places.
			Architectures: harnessArchitectures(np.kind, np.shapes),
			Log:           log,
			Backoff:       50 * time.Millisecond,
			// The node's drain_timeout, when a scenario sets one; zero leaves the
			// loop's own default.
			DrainTimeout: np.drainTimeout,
			// THE OPERATOR'S SECOND SIGNAL, wired exactly as `billet node` wires
			// it. A node's drain has no timeout — it waits for as long as the work
			// runs — so this is the only thing that ends one holding compute whose
			// completion the harness never sends.
			Hurry: np.hurry,
		})
		*endErr = err

		if err != nil && !errors.Is(err, context.Canceled) &&
			(!np.supersedable || !errors.Is(err, nodeclient.ErrSuperseded)) &&
			(!np.refusable || !errors.Is(err, nodeclient.ErrRefused)) {
			t.Errorf("the node loop stopped for a reason other than shutdown: %v", err)
		}
	}()

	stopNode := sync.OnceFunc(func() {
		cancel()
		loop.Wait()
	})

	t.Cleanup(stopNode)

	return &nodeLoop{runner: runner, incarnation: nc.Incarnation(), stop: stopNode, done: done,
		guestCache: guestCache, endErr: endErr}
}

// run starts the control plane and returns a stop function.
//
// A Run that fails is reported IMMEDIATELY rather than at stop. The first
// version of this harness only read the error when the test tore down, so a
// control plane that died during startup showed up as whatever assertion timed
// out first — thirty seconds later, naming the wrong thing. Debugging that
// misdirection cost more than the harness.
func (s *stack) run(t *testing.T) func() {
	t.Helper()

	// NOT THE TEST'S OWN CANCELLATION. t.Context() is cancelled just before the
	// Cleanup functions run, so a Run bound to it returned on its own at the end
	// of every passing scenario — and whether the watchdog below saw that before
	// the stop had closed `stopped` was a race on how long the cleanups ahead of
	// it took. A node's stop grew a withdrawal request and the race started
	// losing. The stop function is the one thing that ends this plane, and run
	// registers it itself so no scenario can leave one behind.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var runErr error

	// CLOSED, not sent on. A channel that carries the error can only be read
	// once, so the watchdog below and the stop function would compete for it —
	// which is how the first version reported "the control plane did not stop"
	// on top of a failure it had already diagnosed correctly.
	finished := make(chan struct{})

	go func() {
		runErr = s.scheduler.Run(ctx)

		close(finished)
	}()

	stopped := make(chan struct{})

	go func() {
		select {
		case <-finished:
			select {
			case <-stopped:
			default:
				// A Run that returns before it is asked to is a failure whatever
				// the error says, including nil.
				t.Errorf("the control plane stopped on its own: %v", runErr)
			}
		case <-stopped:
		}
	}()

	// ONCE, so a scenario that stops the plane itself and the cleanup below do
	// not race to close `stopped`.
	stop := sync.OnceFunc(func() {
		close(stopped)
		cancel()

		// THE SECOND SIGNAL, because the first one only starts the drain. These
		// scenarios hold a container that never completes, so without this the
		// plane waits for it — correctly, and for the length of the test timeout.
		s.hurryOnce.Do(func() { close(s.hurry) })

		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Error("the control plane did not stop")
		}
	})

	t.Cleanup(stop)

	return stop
}

// awaitOneRunning waits for exactly one RUNNING container and returns its name.
//
// Running, not merely present. `docker ps --all` lists exited containers too, so
// counting everything let a test pass while the "runner" had already died. It is
// the mirror of awaitGone (nothing remains): a test reads "exactly one runner is
// up".
func (s *stack) awaitOneRunning(t *testing.T) []string {
	t.Helper()

	deadline := time.Now().Add(60 * time.Second)

	for {
		instances, err := s.provider.List(t.Context())
		if err != nil {
			t.Fatalf("List: %v", err)
		}

		names := make([]string, 0, len(instances))

		for _, inst := range instances {
			if inst.Running {
				names = append(names, inst.Name)
			}
		}

		if len(names) == 1 {
			return names
		}

		if time.Now().After(deadline) {
			// EACH INSTANCE'S STATE, because "one in any state" did not say whether a
			// container had exited or never started when this ran out once in CI
			// (#919): Ended is a process that finished, and its absence is not.
			states := make([]string, 0, len(instances))
			for _, inst := range instances {
				states = append(states, fmt.Sprintf("%s running=%t ended=%t terminal=%t",
					inst.Name, inst.Running, inst.Ended, inst.Terminal))
			}

			t.Fatalf("waited for one running container, have %d (%d in any state: %s)",
				len(names), len(instances), strings.Join(states, "; "))
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// awaitGone waits until NOTHING remains, in any state.
//
// The right assertion for cleanup, and a genuinely different question from
// "one is running". A container that has merely been STOPPED still holds its
// name, its disk and its anonymous volumes, and still blocks a relaunch under
// that name — so a regression that stopped containers instead of removing them
// would pass a running-count check while leaking every job's disk.
func (s *stack) awaitGone(t *testing.T) {
	t.Helper()

	deadline := time.Now().Add(60 * time.Second)

	for {
		instances, err := s.provider.List(t.Context())
		if err != nil {
			t.Fatalf("List: %v", err)
		}

		if len(instances) == 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("containers were left behind in some state: %v", instances)
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// ------------------------------------------------------------- the adapters --

// testLogger writes the control plane's diagnostics into the test log, where
// they appear only for a failing test. A discarded logger made the first
// failure here unreadable.
func testLogger(t *testing.T) *slog.Logger {
	t.Helper()

	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", p)

	return len(p), nil
}
