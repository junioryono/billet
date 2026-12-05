//go:build linux

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efshome"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// realEFSHomes is one owner's EFS home minted twice outside the run (internal/app's
// TestLiveEFSHomesForAGuest), a workspace's start's delivery and its renewal's, the owner
// the mint chose for them, and the client role the control plane's configuration names.
type realEFSHomes struct {
	start, renewal nodeapi.HomeDelivery
	expected       nodeapi.HomeOwner
	clientRole     string
}

// owner is whose home the deliveries must be: the owner the mint chose for its run alone,
// so the home it reaches is new, and never what a delivery says of itself.

// withWorkspaceOptions gives the workspace controller opts after every other, so each
// replaces what the configuration built. Linux's alone, as its one user is.
func withWorkspaceOptions(opts ...workspacectl.Option) stackOpt {
	return func(c *stackConfig) { c.workspaceOpts = append(c.workspaceOpts, opts...) }
}

func (h realEFSHomes) owner() nodeapi.HomeOwner { return h.expected }

// targets are every mount target either delivery names.
func (h realEFSHomes) targets() []string {
	var all []string

	for _, d := range []nodeapi.HomeDelivery{h.start, h.renewal} {
		for _, a := range d.EFS.MountTargets {
			if !slices.Contains(all, a) {
				all = append(all, a)
			}
		}
	}

	return all
}

// maxDeliveries bounds the deliveries file: two deliveries are a few KiB.
const maxDeliveries = 64 << 10

// requireRealEFSHomes skips without the deliveries file, and refuses one that is not
// root's alone, that names two owners or two homes, or whose credentials lapse within
// BILLET_TEST_EFS_WITHIN (40 minutes when unset): a run that outlived them would fail for
// that and prove nothing. The file is checked and read through one descriptor.
func requireRealEFSHomes(t *testing.T) realEFSHomes {
	t.Helper()

	path, role := os.Getenv("BILLET_TEST_EFS_HOMES_FILE"), os.Getenv("BILLET_TEST_EFS_CLIENT_ROLE")
	if path == "" || role == "" {
		t.Skip("set BILLET_TEST_EFS_HOMES_FILE (internal/app's TestLiveEFSHomesForAGuest's export) and " +
			"BILLET_TEST_EFS_CLIENT_ROLE to run this")
	}

	within := 40 * time.Minute

	if raw := os.Getenv("BILLET_TEST_EFS_WITHIN"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			t.Fatalf("BILLET_TEST_EFS_WITHIN: %v", err)
		}

		within = d
	}

	// ROOT'S ALONE, since it holds working credentials, judged on the descriptor read.
	f, fi, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		t.Fatalf("open the deliveries file: %v", err)
	}
	defer f.Close()

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || fi.Mode().Perm()&0o077 != 0 || st.Uid != 0 {
		t.Fatalf("the deliveries file is not root's alone (mode %v)", fi.Mode())
	}

	raw, err := regularfile.ReadAllLimited(f, path, maxDeliveries)
	if err != nil {
		t.Fatalf("read the deliveries file: %v", err)
	}
	defer clear(raw)

	var file struct {
		Owner      nodeapi.HomeOwner      `json:"owner"`
		Deliveries []nodeapi.HomeDelivery `json:"deliveries"`
	}

	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal("the deliveries file does not parse") // never quoted: it holds credentials
	}

	if len(file.Deliveries) != 2 {
		t.Fatalf("the deliveries file holds %d deliveries, want a start's and a renewal's", len(file.Deliveries))
	}

	if file.Owner.Org == 0 || file.Owner.User == 0 {
		t.Fatal("the deliveries file names no owner the mint chose")
	}

	homes := realEFSHomes{start: file.Deliveries[0], renewal: file.Deliveries[1], expected: file.Owner,
		clientRole: role}

	for i, d := range file.Deliveries {
		e := d.EFS

		switch {
		case d.Backend != config.HomesEFS || e == nil:
			t.Fatalf("delivery %d is not an EFS home's", i+1)
		case d.Owner != homes.expected:
			t.Fatalf("delivery %d is not the home of the owner the mint chose", i+1)
		case e.FileSystem != homes.start.EFS.FileSystem || e.AccessPoint != homes.start.EFS.AccessPoint ||
			e.UID != homes.start.EFS.UID:
			t.Fatal("the two deliveries are not one owner's home")
		case len(e.MountTargets) == 0:
			t.Fatalf("delivery %d names no mount target", i+1)
		case time.Until(e.ExpiresAt) < within:
			t.Fatalf("delivery %d's credential lapses at %s, within the %s this run may take", i+1,
				e.ExpiresAt.UTC().Format(time.RFC3339), within)
		}
	}

	if homes.start.EFS.AccessKeyID == homes.renewal.EFS.AccessKeyID {
		t.Fatal("the start's and the renewal's deliveries carry one credential")
	}

	return homes
}

// efsWriteAccess proves "octocat" as the owner the deliveries were minted for.
type efsWriteAccess struct {
	grantedWriteAccess
	owner nodeapi.HomeOwner
}

func (w efsWriteAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{User: w.owner.User, Organisation: w.owner.Org, Repository: 7777}, nil
}

// fixedEFSHomes is the control plane's homes for this run: it hands the deliveries minted
// outside it, the start's until renewing is set and the renewal's after, and counts the
// renewal's. Everything after the plane's delivery is billet's own: the wire, the node's
// tunnel, the namespace's listener and rules, the guest's mount and its receiver.
type fixedEFSHomes struct {
	homes            realEFSHomes
	renewing         atomic.Bool
	starts, renewals atomic.Int64

	mu    sync.Mutex
	asked map[string]int
}

// askedFor is how many times the plane asked workspace id's home.
func (h *fixedEFSHomes) askedFor(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.asked[id]
}

var _ workspacectl.Homes = (*fixedEFSHomes)(nil)

func (*fixedEFSHomes) Backend() string { return config.HomesEFS }

func (h *fixedEFSHomes) Home(_ context.Context, ws workspace.Workspace, _ workspace.Compute) (nodeapi.HomeDelivery,
	error,
) {
	if o := h.homes.owner(); ws.OrganisationID != o.Org || ws.OwnerID != o.User {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: only owner %d/%d's home was minted for this run",
			workspacectl.ErrHomeRefused, o.Org, o.User)
	}

	h.mu.Lock()
	if h.asked == nil {
		h.asked = map[string]int{}
	}
	h.asked[ws.ID]++
	h.mu.Unlock()

	d := h.homes.start
	if h.renewing.Load() {
		h.renewals.Add(1)

		d = h.homes.renewal
	} else {
		h.starts.Add(1)
	}

	// A DELIVERY OF ITS OWN to each caller, as production mints one per call.
	e := *d.EFS
	e.MountTargets = slices.Clone(e.MountTargets)

	if e.SecretAccessKey != nil {
		secret := *e.SecretAccessKey
		e.SecretAccessKey = &secret
	}

	if e.SessionToken != nil {
		token := *e.SessionToken
		e.SessionToken = &token
	}

	d.EFS = &e

	return d, nil
}

func (*fixedEFSHomes) RenewAfter() time.Duration { return efshome.RenewAfter }

func (*fixedEFSHomes) Current(context.Context, nodeapi.HomeDelivery) error { return nil }

// Named is the home with no credential, as a destroy names it.
func (h *fixedEFSHomes) Named(context.Context, workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	named := h.homes.start
	e := *named.EFS
	e.AccessKeyID, e.SecretAccessKey, e.SessionToken, e.ExpiresAt = "", nil, nil, time.Time{}
	named.EFS = &e

	return named, true, nil
}

// Probe is none: the node's reach is what this run measures, through its guest.
func (*fixedEFSHomes) Probe(context.Context) (*nodeapi.HomeProbe, error) { return nil, nil }

// observedEFSNode is a node's own EFS attacher, which it forwards everything to, recording
// each renewal it carried: the compute, and whether it was the renewal's credential (the
// comparison is made here; no credential is kept or shown).
type observedEFSNode struct {
	attacher node.HomeAttacher
	want     string

	mu       sync.Mutex
	renewals []observedRenewal
	attaches map[string]int
}

// attachesOf is how many times the node asked its attacher for compute's home.
func (o *observedEFSNode) attachesOf(compute string) int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.attaches[compute]
}

// observedRenewal is one renewal the node carried.
type observedRenewal struct {
	compute    string
	renewalKey bool
	err        error
}

var (
	_ node.HomeAttacher = (*observedEFSNode)(nil)
	_ node.HomeRenewer  = (*observedEFSNode)(nil)
	_ node.HomeProber   = (*observedEFSNode)(nil)
)

func (o *observedEFSNode) Attach(ctx context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment,
	error,
) {
	o.mu.Lock()
	if o.attaches == nil {
		o.attaches = map[string]int{}
	}
	o.attaches[compute]++
	o.mu.Unlock()

	return o.attacher.Attach(ctx, compute, req)
}

func (o *observedEFSNode) Detach(ctx context.Context, compute string, req agentauth.HomeRequest) error {
	return o.attacher.Detach(ctx, compute, req)
}

func (o *observedEFSNode) Where(ctx context.Context) (string, error) { return o.attacher.Where(ctx) }

func (o *observedEFSNode) Renew(ctx context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment,
	error,
) {
	renewer, ok := o.attacher.(node.HomeRenewer)
	if !ok {
		return node.HomeAttachment{}, fmt.Errorf("the node's EFS attacher renews nothing")
	}

	got, err := renewer.Renew(ctx, compute, req)

	o.mu.Lock()
	o.renewals = append(o.renewals, observedRenewal{compute: compute,
		renewalKey: req.EFS != nil && req.EFS.AccessKeyID == o.want, err: err})
	o.mu.Unlock()

	return got, err
}

func (o *observedEFSNode) Probe(ctx context.Context, home agentauth.EFSHome) ([]nodeapi.HomeProbeTarget, error) {
	prober, ok := o.attacher.(node.HomeProber)
	if !ok {
		return nil, fmt.Errorf("the node's EFS attacher probes nothing")
	}

	return prober.Probe(ctx, home)
}

// renewed answers whether the node carried a renewal of compute under the renewal's
// credential that its attacher accepted.
func (o *observedEFSNode) renewed(compute string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	for _, r := range o.renewals {
		if r.compute == compute && r.renewalKey && r.err == nil {
			return true
		}
	}

	return false
}

// receiverOptions are the options the guest's receiver mounts an NFS home with (#1262's
// issue names them), its gateway's address among them, since the guest has no mount
// helper to resolve it.
func receiverOptions(gateway netip.Addr) string {
	return "nosuid,nodev,vers=4.1,proto=tcp,port=2049,hard,timeo=600,retrans=2,rsize=1048576,wsize=1048576,addr=" +
		gateway.String()
}

// nonce is a value this run writes and reads back.
func nonce(t *testing.T) string {
	t.Helper()

	return strings.ToLower(rand.Text())[:12]
}

// gatewayOf is a guest's IPv4 default gateway, as the guest reports it.
func gatewayOf(t *testing.T, sh *homeShell) netip.Addr {
	t.Helper()

	out, status := sh.run(t, "ip -4 route show default | awk '{print $3; exit}'")

	gateway, err := netip.ParseAddr(out)
	if status != "0" || err != nil || !gateway.Is4() {
		t.Fatalf("the guest's gateway is %q (%s), not an IPv4 address", out, status)
	}

	return gateway
}

// portAnswer is how a connection from the guest to its gateway's port 2049 ends, within 5
// seconds: "open", "refused" (the socket's own ECONNREFUSED) or "timeout"; anything else
// fails the test.
func portAnswer(t *testing.T, sh *homeShell, gateway netip.Addr) string {
	t.Helper()

	out, _ := sh.run(t, "timeout 5 bash -c '</dev/tcp/"+gateway.String()+"/2049' 2>&1 | tail -1; "+
		"echo rc=${PIPESTATUS[0]}")

	switch {
	case strings.HasSuffix(out, "rc=0"):
		return "open"
	case strings.HasSuffix(out, "rc=124"):
		return "timeout"
	case strings.HasSuffix(out, "rc=1") && strings.Contains(out, "Connection refused"):
		return "refused"
	}

	t.Fatalf("the guest's connection to %s:2049 ended %q", gateway, out)

	return ""
}

// nfs4Mounts is how many nfs4 mounts every mount namespace in the guest holds, judged in the
// guest from every process's mountinfo; a mountinfo that is there and unreadable, or no
// mountinfo read at all, fails the test.
func nfs4Mounts(t *testing.T, sh *homeShell) int {
	t.Helper()

	out, status := sh.run(t, "sudo sh -c 'for f in /proc/[0-9]*/mountinfo; do cat \"$f\" 2>/dev/null || "+
		"{ [ -e \"$f\" ] && echo UNREADABLE; }; done' | awk '/^UNREADABLE$/ {u++; next} {n++; "+
		"for (i = 7; i <= NF; i++) if ($i == \"-\") {if ($(i+1) == \"nfs4\") c++; break}} "+
		"END {printf \"%d %d %d\", n, c, u}'")
	fields := strings.Fields(out)

	if status != "0" || len(fields) != 3 || fields[0] == "0" || fields[2] != "0" {
		t.Fatalf("read every mount namespace in the guest (%s): %q, want lines read, nfs4 mounts and none "+
			"unreadable", status, out)
	}

	n, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatal(err)
	}

	return n
}

// uptime is the guest's monotonic clock, in seconds.
func uptime(t *testing.T, sh *homeShell) float64 {
	t.Helper()

	out, status := sh.run(t, "cut -d' ' -f1 /proc/uptime")

	v, err := strconv.ParseFloat(out, 64)
	if status != "0" || err != nil {
		t.Fatalf("read the guest's uptime (%s): %q", status, out)
	}

	return v
}

// A GUEST MOUNTS ITS OWNER'S EFS HOME THROUGH ITS NODE'S TUNNEL (#1262), on a real
// Firecracker host, against a real file system, through the control plane:
//
//  1. a workspace restored from a golden built from this billet's guest image mounts its
//     home with its kernel's NFS 4.1 client at its gateway, through the listener its node
//     makes inside the workspace's namespace;
//  2. the receiver makes claude/ and codex/ 0700 under the uid the access point forces, in a
//     home new to this run, and the runner account, whose uid is another, makes, reads and
//     stats files there;
//  3. a node restarted under a running guest, on the receiver's own mount: a writer on the
//     home stalls while no process carries its tunnel, the control plane's renewal on the
//     replacement's registration reaches that process's attacher with the renewal's
//     credential and makes the tunnel again, and the writer finishes without an error. The
//     first process's loop is stopped and its tunnel closed, as its end would close it; its
//     provider is an object in this test's process, which nothing has to end, and the
//     guest is read through the replacement's from the replacement's registration on;
//  4. `billet guest home unmount`, the step a suspension's barrier is to take (#514), with the
//     coding agent's unit stopped by hand first, unmounts the home and leaves no nfs4 mount
//     in any of the guest's mount namespaces, and what was written before it is there when
//     the home is mounted again. Firecracker suspends no workspace yet, and a suspend's
//     settle today keeps the agent running, so both steps are run by root in the guest;
//  5. how long a guest's mount(2) blocks, on a client of its own, when the tunnel cannot
//     reach a mount target, and that a start then does not run, well past a start's own
//     time, and recovers.
//
// The deliveries are minted outside the run (internal/app's TestLiveEFSHomesForAGuest);
// everything after the control plane's delivery is billet's own. It skips wherever
// requireRealWorkspaceHost and requireRealEFSHomes do. Its golden's image must carry this
// billet's agent and receiver; every image, volume and jail it makes is named for it and
// removed, and one it could not prove removed fails it.
func TestRealFirecrackerAGuestMountsItsEFSHomeThroughItsNode(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	homes := requireRealEFSHomes(t)

	var (
		currentMu  sync.Mutex
		current    provider.Provider
		computes   []string
		volumes    []string
		created    []string
		golden     workspace.Golden
		deployment string
		firstHomes map[string]node.HomeAttacher
	)

	setCurrent := func(p provider.Provider) {
		currentMu.Lock()
		current = p
		currentMu.Unlock()
	}

	fixed := &fixedEFSHomes{homes: homes}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		currentMu.Lock()
		p := current
		currentMu.Unlock()

		gone := p != nil
		if p == nil && len(computes) > 0 {
			t.Errorf("cleanup: no provider to destroy %v with; their storage is left", computes)
		}

		for _, c := range computes {
			if p == nil {
				break
			}

			// A PROVED STOP AND A PROVED ABSENCE: a destroy refused while Find hides the
			// instance is no proof.
			td, err := p.Destroy(ctx, provider.InstanceName(c))
			if err != nil || td != provider.TeardownStopped {
				t.Errorf("cleanup: destroy %s answered %v (%v); its storage is left", c, td, err)

				gone = false

				continue
			}

			if _, found, err := p.Find(ctx, provider.InstanceName(c)); err != nil || found {
				t.Errorf("cleanup: %s is not proved gone (found %v, %v); its storage is left", c, found, err)

				gone = false

				continue
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		if !gone {
			return
		}

		for _, v := range volumes {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+v)
			env.purgeTrashed(t, ctx, v)
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}

		// NOTHING OF THE RUN LEFT IN THE POOL, or the test says so: listed on a context of its
		// own, since the test's is cancelled by now.
		args := []string{"--id", env.ceph.User, "--format", "json", "ls", env.ceph.CachePool}
		if env.ceph.KeyringPath != "" {
			args = append([]string{"--keyring", env.ceph.KeyringPath}, args...)
		}

		listed, err := exec.CommandContext(ctx, env.sandbox.RBD, args...).Output()

		var images []string

		if err != nil || json.Unmarshal(listed, &images) != nil {
			t.Errorf("cleanup: list %s for what the run left: %v", env.ceph.CachePool, err)
		}

		for _, img := range images {
			for _, c := range computes {
				if strings.Contains(img, c) {
					t.Errorf("cleanup: %s/%s is left", env.ceph.CachePool, img)
				}
			}

			for _, v := range volumes {
				if img == v {
					t.Errorf("cleanup: %s/%s is left", env.ceph.CachePool, img)
				}
			}
		}
	})

	efsNode := func(t *testing.T) map[string]node.HomeAttacher {
		t.Helper()

		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{EFSHomes: &config.NodeEFSHomesConfig{
			Region: homes.start.EFS.Region, FileSystemID: homes.start.EFS.FileSystem}}})
		if err != nil {
			t.Fatalf("app.NodeHomes: %v", err)
		}

		if attachers[config.HomesEFS] == nil {
			t.Fatal("node.efs_homes built no EFS attacher")
		}

		return attachers
	}

	build := func(t *testing.T, d string) provider.Provider {
		t.Helper()

		deployment = d
		p := env.build(t, d)
		setCurrent(p)

		return p
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build),
		withWriteAccess(efsWriteAccess{owner: homes.owner()}),
		withNodeHomes(func(t *testing.T, _ string) map[string]node.HomeAttacher {
			t.Helper()

			firstHomes = efsNode(t)

			return firstHomes
		}),
		withWorkspaceOptions(workspacectl.WithHomes(fixed)),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				// THE AGENT'S VENDOR, as code.claude.com/docs/en/network-config lists it (read
				// 2026-12-02): without it the agent exits as it starts.
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com",
					"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com"}}},
				// THE BACKEND AS PRODUCTION NAMES IT, so placement and validation are its own;
				// only its homes are replaced, by fixed.
				Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{
					Region: homes.start.EFS.Region, FileSystemID: homes.start.EFS.FileSystem,
					ClientRoleARN: homes.clientRole,
					UIDs:          &config.UIDRange{First: homes.start.EFS.UID, Last: homes.start.EFS.UID + 10},
				}},
			}
		}))
	// EVERY WORKSPACE'S CURRENT COMPUTE, as the ledger holds it when the test ends (a start
	// the plane asked again may have made another): read while the stack is still open, so
	// before the cleanups, and on a failure too.
	defer func() {
		for _, id := range created {
			ws, err := s.alloc.Workspace(context.WithoutCancel(t.Context()), id)
			if err != nil {
				t.Errorf("read workspace %s's current compute for the cleanup: %v", id, err)

				continue
			}

			if c := ws.CurrentCompute; c != "" && !slices.Contains(computes, c) {
				computes = append(computes, c)
			}
		}
	}()

	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		return got.State == workspace.GoldenPublished
	})

	// THE NODE'S FINGERPRINT FOR THE GOLDEN, which placement asks before a workspace is
	// placed on it.
	waitUntilWithin(t, time.Minute, "the node's fingerprint", func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	create := func(name string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name, GoldenID: golden.ID,
			By: "octocat",
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)
		created = append(created, ws.ID)

		return ws
	}

	uid := strconv.FormatInt(homes.start.EFS.UID, 10)
	home := agentauth.HomeMount

	// 1. THE MOUNT, through the namespace's listener at the guest's gateway.
	asked := time.Now()
	a := create("efs-a")

	waitUntilWithin(t, 5*time.Minute, "workspace efs-a to run", func() bool {
		return workspaceIn(t, s, a.ID).State == workspace.StateRunning
	})

	startTook := time.Since(asked)

	t.Logf("MEASURED: efs-a was running %s after its create", startTook.Round(time.Second))

	a = workspaceIn(t, s, a.ID)
	sh := openHomeShell(t, s.provider, provider.InstanceName(a.CurrentCompute))

	if out, _ := sh.run(t, "id -un"); out != "runner" {
		t.Fatalf("the guest's terminal is %q's, want runner's, whose probes these are", out)
	}

	gateway := gatewayOf(t, sh)

	mount, status := sh.run(t, "awk -v m="+home+" '$2==m {print $1, $3, $4}' /proc/mounts")
	if status != "0" {
		t.Fatalf("read the guest's mounts (%s): %s", status, mount)
	}

	fields := strings.Fields(mount)
	if len(fields) != 3 || fields[0] != gateway.String()+":/" || fields[1] != "nfs4" {
		t.Fatalf("the guest's home is %q, want an nfs4 mount of %s:/", mount, gateway)
	}

	// PORT 2049 IS THE DEFAULT, which /proc/mounts leaves out: the connection below names it.
	for _, want := range []string{"nosuid", "nodev", "vers=4.1", "hard", "proto=tcp", "addr=" + gateway.String(),
		"timeo=600", "retrans=2", "rsize=1048576", "wsize=1048576"} {
		if !strings.Contains(","+fields[2]+",", ","+want+",") {
			t.Errorf("the guest's home is not mounted %s: %s", want, fields[2])
		}
	}

	conn, status := sh.run(t, "ss -Htn state established '( dport = :2049 )' | awk '{print $3}'")
	if status != "0" || conn == "" {
		t.Fatalf("the guest holds no connection to its home's server (%s): %q", status, conn)
	}

	for _, local := range strings.Fields(conn) {
		ap, err := netip.ParseAddrPort(local)
		if err != nil || ap.Port() >= 1024 {
			t.Errorf("the guest's NFS connection leaves from %q, not a reserved port", local)
		}
	}

	t.Logf("MEASURED: the guest mounts %s at %s with %s, from %s", fields[0], home, fields[2], strings.Fields(conn))

	// 2. THE RECEIVER'S DIRECTORIES IN A HOME NEW TO THIS RUN, AND THE RUNNER ACCOUNT IN THEM.
	if out, status := sh.run(t, "sudo ls -A "+home+" | tr '\\n' ' '"); status != "0" || out != "claude codex" {
		t.Fatalf("the owner's home holds %q (%s), want the receiver's claude and codex alone", out, status)
	}

	for _, dir := range []string{"claude", "codex"} {
		out, status := sh.run(t, "stat -c '%u %g %a %F' "+home+"/"+dir)
		if status != "0" || out != uid+" "+uid+" 700 directory" {
			t.Errorf("%s/%s is %q (%s), want the forced uid %s's, 0700", home, dir, out, status, uid)
		}
	}

	runnerUID, _ := sh.run(t, "id -u")
	if runnerUID == uid {
		t.Fatalf("the runner's uid is the access point's, so the question below asks nothing")
	}

	// EVERY WRITE OF THIS RUN in a directory of its own, removed while the home is mounted.
	run := home + "/claude/e2e-" + nonce(t)
	probe := nonce(t)

	out, status := sh.run(t, "[ -w "+home+"/claude ] && mkdir "+run+" && echo "+probe+" > "+run+"/f && cat "+run+
		"/f && stat -c '%u %s' "+run+"/f && ls "+run+" && rm "+run+"/f && echo done")
	if want := probe + "\n" + uid + " 13\nf\ndone"; status != "0" || out != want {
		t.Fatalf("the runner (uid %s) in the home owned by uid %s: %q (%s), want %q", runnerUID, uid, out, status, want)
	}

	t.Logf("MEASURED: the runner (uid %s) made, read, stated and removed a file in a 0700 directory owned by uid %s, "+
		"the file made as uid %s", runnerUID, uid, uid)

	// 3. A NODE RESTARTED UNDER A RUNNING GUEST, on the receiver's own mount.
	replacement, observed := restartNodeUnderAWriter(t, s, env, sh, a, gateway, run, fixed, firstHomes, efsNode,
		deployment, setCurrent)

	sh = openHomeShell(t, replacement, provider.InstanceName(a.CurrentCompute))

	// 4. THE HOME'S UNMOUNT, with the coding agent's unit stopped by hand first: the unmount is
	// no lazy one, and refuses while anything holds the home open.
	before := nonce(t)

	if _, status := sh.run(t, "echo "+before+" > "+run+"/before-unmount"); status != "0" {
		t.Fatalf("write before the unmount (%s)", status)
	}

	if out, _ := sh.run(t, "sudo systemctl stop billet-guest-coding-agent.service; echo $?; "+
		"systemctl is-active billet-guest-coding-agent.service"); out != "0\ninactive" {
		t.Fatalf("end the coding agent before the unmount: %q, want the stop's 0 and inactive", out)
	}

	started := time.Now()

	if out, status := sh.run(t, "sudo /usr/libexec/billet/billet guest home unmount && echo unmounted"); status != "0" ||
		!strings.HasSuffix(out, "unmounted") {
		t.Fatalf("billet guest home unmount (%s): %s", status, out)
	}

	took := time.Since(started)

	if left := nfs4Mounts(t, sh); left != 0 {
		t.Fatalf("after billet guest home unmount, %d nfs4 mounts are left in the guest's mount namespaces", left)
	}

	// MOUNTED AGAIN WITH THE RECEIVER'S OPTIONS, through the same tunnel.
	if out, status := sh.run(t, "sudo mount -t nfs4 -o "+receiverOptions(gateway)+" "+gateway.String()+":/ "+home+
		" && cat "+run+"/before-unmount"); status != "0" || out != before {
		t.Fatalf("the home mounted again holds %q (%s), want %q, written before the unmount", out, status, before)
	}

	t.Logf("MEASURED: with the coding agent ended, billet guest home unmount took %s and left no nfs4 mount in any of "+
		"the guest's mount namespaces; what was written before it was there when the home was mounted again",
		took.Round(time.Millisecond))

	// THE RUN'S DIRECTORY, removed while the home is mounted.
	if _, status := sh.run(t, "rm -rf "+run); status != "0" {
		t.Errorf("remove the run's directory %s (%s)", run, status)
	}

	shA := sh

	// 5. HOW LONG A GUEST'S MOUNT BLOCKS when the tunnel reaches no mount target.
	mountBlocksWhileUnreachable(t, s, env, replacement, shA, gateway, create, fixed, observed, homes, startTook)
}

// stopWithin calls stop, and fails the test unless it returns within d.
func stopWithin(t *testing.T, what string, d time.Duration, stop func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		stop()
	}()

	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not stop within %s", what, d)
	}
}

// restartNodeUnderAWriter restarts a's node under a writer on its home: the node process
// ends (its tunnel closed as its process's end closes it), a replacement starts under the
// same name over a provider and homes of its own, and the writer's progress is read from
// the guest's own disk on the guest's monotonic clock, never through the home it waits on.
// It answers the replacement's provider.
func restartNodeUnderAWriter(t *testing.T, s *stack, env realWorkspaceHost, sh *homeShell, a workspace.Workspace,
	gateway netip.Addr, run string, fixed *fixedEFSHomes, firstHomes map[string]node.HomeAttacher,
	efsNode func(t *testing.T) map[string]node.HomeAttacher, deployment string, setCurrent func(provider.Provider),
) (provider.Provider, *observedEFSNode) {
	t.Helper()

	// THE WRITER, as runner: a line on the home, synced, then the guest's uptime on the
	// guest's own disk; an error to its own file. 400 lines, half a second apart.
	writer := "rm -f /tmp/w.progress /tmp/w.err /tmp/w.done; nohup sh -c 'i=0; while [ $i -lt 400 ]; do " +
		"if echo $i >> " + run + "/writer.log && sync -f " + run + "/writer.log; then " +
		"cut -d\" \" -f1 /proc/uptime >> /tmp/w.progress; else echo $i $? >> /tmp/w.err; fi; i=$((i+1)); " +
		"sleep 0.5; done; touch /tmp/w.done' >/dev/null 2>&1 &"
	if _, status := sh.run(t, writer); status != "0" {
		t.Fatalf("start the writer (%s)", status)
	}

	progress := func(sh *homeShell) int {
		t.Helper()

		out, status := sh.run(t, "cat /tmp/w.progress 2>/dev/null | wc -l")

		n, err := strconv.Atoi(strings.TrimSpace(out))
		if status != "0" || err != nil {
			t.Fatalf("read the writer's progress (%s): %q", status, out)
		}

		return n
	}

	waitUntilWithin(t, time.Minute, "the writer to write through the home", func() bool { return progress(sh) >= 10 })

	if got := portAnswer(t, sh, gateway); got != "open" {
		t.Fatalf("while the node runs, the gateway's port 2049 is %s, want open", got)
	}

	// THE NODE PROCESS ENDS, AND ITS TUNNEL WITH IT, as its process's end would close it.
	stopWithin(t, "the first node process", 2*time.Minute, s.stopNode)

	stopWithin(t, "the ended process's tunnel", time.Minute, func() {
		if err := firstHomes[config.HomesEFS].Detach(context.WithoutCancel(t.Context()), a.CurrentCompute,
			agentauth.HomeRequest{}); err != nil {
			t.Errorf("close the ended process's tunnel: %v", err)
		}
	})

	stoppedAt := uptime(t, sh)

	// THE RENEWAL'S DELIVERY ONLY FROM HERE, so nothing the first process was given is
	// taken for the renewal.
	fixed.renewing.Store(true)

	// NOTHING LISTENS at the gateway now: the connection is refused, not timed out.
	if got := portAnswer(t, sh, gateway); got != "refused" {
		t.Fatalf("with no node process the gateway's port 2049 is %s, want refused", got)
	}

	stalled := progress(sh)

	time.Sleep(30 * time.Second)

	if got := progress(sh); got > stalled+1 {
		t.Fatalf("the writer went on while no process carried the home's tunnel (%d to %d)", stalled, got)
	}

	// AND STILL NOTHING LISTENS, just before the replacement starts.
	if got := portAnswer(t, sh, gateway); got != "refused" {
		t.Fatalf("30 seconds after the stop the gateway's port 2049 is %s, want refused", got)
	}

	// THE REPLACEMENT: a provider and homes of its own over the same host and records, its
	// EFS attacher observed.
	observed := &observedEFSNode{attacher: efsNode(t)[config.HomesEFS], want: fixed.homes.renewal.EFS.AccessKeyID}

	np := s.firstNode
	np.provider, np.homes = env.build(t, deployment), map[string]node.HomeAttacher{config.HomesEFS: observed}
	setCurrent(np.provider)

	startedAt := uptime(t, sh)

	replacement := startNodeLoop(t, testLogger(t), s.wireAddr, np)
	t.Cleanup(func() { stopWithin(t, "the replacement node process", 2*time.Minute, replacement.stop) })

	waitUntilWithin(t, time.Minute, "the replacement to be the process the plane talks to", func() bool {
		return s.wire.CurrentIncarnationForTest(s.node) == replacement.incarnation
	})

	registeredBy := uptime(t, sh)

	waitUntilWithin(t, 3*time.Minute, "the renewal to reach the replacement's attacher", func() bool {
		return observed.renewed(a.CurrentCompute)
	})

	// THE GUEST'S SHELL, through the replacement's provider.
	sh = openHomeShell(t, np.provider, provider.InstanceName(a.CurrentCompute))

	waitUntilWithin(t, 5*time.Minute, "the writer to resume and finish", func() bool {
		_, status := sh.run(t, "test -e /tmp/w.done")

		return status == "0"
	})

	if out, _ := sh.run(t, "cat /tmp/w.err 2>/dev/null; echo end"); out != "end" {
		t.Fatalf("the writer saw errors while its home's tunnel was made again: %q", strings.TrimSuffix(out, "end"))
	}

	if got := portAnswer(t, sh, gateway); got != "open" {
		t.Fatalf("after the renewal the gateway's port 2049 is %s, want open", got)
	}

	// THE STALL, on the guest's clock: the last write before the stop, and the first after it,
	// which may come only once the replacement was started.
	out, status := sh.run(t, "awk -v t="+strconv.FormatFloat(stoppedAt, 'f', 3, 64)+" '$1 <= t {l = $1} "+
		"$1 > t && !n {n = $1} END {printf \"%.3f %.3f %d\", l, n, NR}' /tmp/w.progress")
	fields := strings.Fields(out)

	if status != "0" || len(fields) != 3 || fields[2] != "400" {
		t.Fatalf("the writer's progress: %q (%s), want its last write before the stop, its first after, and 400",
			out, status)
	}

	last, errL := strconv.ParseFloat(fields[0], 64)
	next, errN := strconv.ParseFloat(fields[1], 64)

	switch {
	case errL != nil || errN != nil:
		t.Fatalf("the writer's progress: %q", out)
	case next < startedAt:
		t.Fatalf("the writer's first write after the stop came at %.1f s, before the replacement was started at "+
			"%.1f s: nothing stalled", next, startedAt)
	}

	t.Logf("MEASURED: the writer stalled %.1f s on the hard mount, from its last write before the node process "+
		"ended to its first after; the replacement was started %.1f s after the stop and was registered within "+
		"%.1f s of its start; the renewal reached its attacher with the renewal's credential, and the writer's "+
		"first write after the stall came %.1f s after the replacement started; all 400 writes, with no error",
		next-last, startedAt-stoppedAt, registeredBy-startedAt, next-startedAt)

	return np.provider, observed
}

// mountBlocksWhileUnreachable times, with every mount target either delivery names
// dropped inside the sandbox (a counter proving the drop was met), a mount(2) on a client
// of its own in a's guest (shA, its home unmounted first, so no client of the export is
// left there), through its node's tunnel; then a start whose home cannot be mounted, which
// must not run while the drop holds and must run once it is removed.
func mountBlocksWhileUnreachable(t *testing.T, s *stack, env realWorkspaceHost, current provider.Provider,
	shA *homeShell, gateway netip.Addr, create func(string) workspace.Workspace, fixed *fixedEFSHomes,
	observed *observedEFSNode, homes realEFSHomes, startTook time.Duration,
) {
	t.Helper()

	table := "billet_test_efs_" + strings.TrimPrefix(env.sandbox.Bridge, "bst")

	var rules strings.Builder

	fmt.Fprintf(&rules, "table inet %s {\n\tcounter dropped {\n\t}\n\tchain output {\n\t\ttype filter hook output "+
		"priority filter; policy accept;\n", table)

	for _, target := range homes.targets() {
		fmt.Fprintf(&rules, "\t\tip daddr %s tcp dport 2049 counter name dropped drop\n", target)
	}

	rules.WriteString("\t}\n}\n")

	// A CLIENT OF ITS OWN: a's home unmounted first, so the probe's mount opens a new one.
	if out, status := shA.run(t, "sudo /usr/libexec/billet/billet guest home unmount && echo unmounted"); status != "0" ||
		!strings.HasSuffix(out, "unmounted") {
		t.Fatalf("unmount a's home before the probe (%s): %s", status, out)
	}

	if left := nfs4Mounts(t, shA); left != 0 {
		t.Fatalf("%d nfs4 mounts are left in a's guest before the probe", left)
	}

	nft := exec.CommandContext(t.Context(), "nft", "-f", "-")
	nft.Stdin = strings.NewReader(rules.String())

	if out, err := nft.CombinedOutput(); err != nil {
		t.Fatalf("drop the mount targets: %v: %s", err, out)
	}

	dropped := true
	undrop := func() {
		if !dropped {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer cancel()

		if out, err := exec.CommandContext(ctx, "nft", "delete", "table", "inet", table).CombinedOutput(); err != nil {
			t.Errorf("remove the drop of the mount targets: %v: %s", err, out)

			return
		}

		dropped = false
	}

	t.Cleanup(undrop)

	counted := func() int64 {
		t.Helper()

		out, err := exec.CommandContext(t.Context(), "nft", "list", "counter", "inet", table, "dropped").Output()
		if err != nil {
			t.Fatalf("read the drop's counter: %v", err)
		}

		m := regexp.MustCompile(`packets (\d+) bytes`).FindSubmatch(out)
		if m == nil {
			t.Fatalf("the drop's counter reads %q", out)
		}

		n, err := strconv.ParseInt(string(m[1]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	before := counted()

	// THE GUEST'S OWN mount(2), on its monotonic clock, bounded at two minutes by timeout,
	// whose 124 is that bound and nothing the mount said.
	out, status := shA.run(t, "sudo mkdir -p /mnt/efs-probe && s=$(cut -d' ' -f1 /proc/uptime); sudo timeout 120 "+
		"mount -t nfs4 -o "+receiverOptions(gateway)+" "+gateway.String()+":/ /mnt/efs-probe 2>/dev/null; r=$?; "+
		"e=$(cut -d' ' -f1 /proc/uptime); sudo umount /mnt/efs-probe 2>/dev/null; "+
		"echo RESULT $r $(awk -v s=$s -v e=$e 'BEGIN {printf \"%.1f\", e - s}')")

	m := regexp.MustCompile(`(?m)^RESULT (\d+) ([0-9.]+)$`).FindStringSubmatch(out)
	if status != "0" || m == nil {
		t.Fatalf("time a mount while the mount targets are dropped (%s): %q", status, out)
	}

	drops := counted() - before

	switch {
	case m[1] == "0":
		t.Fatalf("with every mount target dropped, a guest's mount(2) succeeded after %s s", m[2])
	case drops == 0:
		t.Fatalf("the mount answered %s after %s s and the drop met nothing of it", m[1], m[2])
	}

	how := "answered " + m[1]
	if m[1] == "124" {
		how = "was still blocked at the two-minute bound"
	}

	t.Logf("MEASURED: with every mount target dropped (%d packets of the tunnel dropped meanwhile), a guest's "+
		"mount(2) on a client of its own %s after %s s", drops, how, m[2])

	// A START WHILE NOTHING IS REACHABLE: the plane asks efs-b's home and its node attaches it
	// for efs-b's own compute, and efs-b does not run while the drop holds.
	hold := max(90*time.Second, 3*startTook)
	b := create("efs-b")
	compute := b.CurrentCompute

	waitUntilWithin(t, 3*time.Minute, "efs-b's node to attach its home", func() bool {
		return observed.attachesOf(compute) > 0
	})

	attachedAt := time.Now()

	for time.Since(attachedAt) < hold {
		if state := workspaceIn(t, s, b.ID).State; state == workspace.StateRunning {
			t.Fatalf("efs-b ran %s after its node attached its home, which was unreachable",
				time.Since(attachedAt).Round(time.Second))
		}

		time.Sleep(5 * time.Second)
	}

	// AND JUST BEFORE THE DROP IS LIFTED.
	if state := workspaceIn(t, s, b.ID).State; state == workspace.StateRunning {
		t.Fatal("efs-b ran with its home unreachable")
	}

	attaches := observed.attachesOf(compute)

	if fixed.askedFor(b.ID) == 0 {
		t.Fatal("the plane never asked efs-b's home")
	}

	t.Logf("MEASURED: with its mount targets dropped, efs-b's start did not run for %s after its node attached its "+
		"home for its compute (a start took %s); the node attached it %d time(s) meanwhile",
		time.Since(attachedAt).Round(time.Second), startTook.Round(time.Second), attaches)

	undrop()

	undroppedAt := time.Now()

	var ranIn time.Duration

	waitUntilWithin(t, 5*time.Minute, "efs-b to run once the mount targets are reachable", func() bool {
		if workspaceIn(t, s, b.ID).State != workspace.StateRunning {
			return false
		}

		ranIn = time.Since(undroppedAt)

		return true
	})

	shB := openHomeShell(t, current, provider.InstanceName(workspaceIn(t, s, b.ID).CurrentCompute))

	if out, status := shB.run(t, "awk -v m="+agentauth.HomeMount+" '$2==m {print $3}' /proc/mounts"); status != "0" ||
		out != "nfs4" {
		t.Fatalf("efs-b runs and its home is %q (%s), want nfs4", out, status)
	}

	t.Logf("MEASURED: efs-b was running %s after the mount targets were reachable again, its home mounted",
		ranIn.Round(time.Second))
}
