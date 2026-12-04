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
	"strconv"
	"strings"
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
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// realEFSHomes is one owner's EFS home minted twice outside the run (internal/app's
// TestLiveEFSHomesForAGuest), a workspace's start's delivery and its renewal's, and the
// client role the control plane's configuration names.
type realEFSHomes struct {
	start, renewal nodeapi.HomeDelivery
	clientRole     string
}

// efsOwner is the owner the suite proves "octocat" as (ownersWriteAccess), the one the
// deliveries were minted for.
var efsOwner = nodeapi.HomeOwner{Org: 9919, User: 1001}

// requireRealEFSHomes skips without the deliveries file, and refuses one that is not
// root's alone, that names another owner, or whose credentials lapse within
// BILLET_TEST_EFS_WITHIN (40 minutes when unset): a run that outlived them would fail for
// that and prove nothing.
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

	// ROOT'S ALONE, since it holds working credentials.
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("read the deliveries file: %v", err)
	}

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || st.Uid != 0 {
		t.Fatalf("the deliveries file is not a regular file root's alone (mode %v)", fi.Mode())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the deliveries file: %v", err)
	}
	defer clear(raw)

	var file struct {
		Deliveries []nodeapi.HomeDelivery `json:"deliveries"`
	}

	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal("the deliveries file does not parse") // never quoted: it holds credentials
	}

	if len(file.Deliveries) != 2 {
		t.Fatalf("the deliveries file holds %d deliveries, want a start's and a renewal's", len(file.Deliveries))
	}

	homes := realEFSHomes{start: file.Deliveries[0], renewal: file.Deliveries[1], clientRole: role}

	for i, d := range file.Deliveries {
		e := d.EFS

		switch {
		case d.Backend != config.HomesEFS || e == nil:
			t.Fatalf("delivery %d is not an EFS home's", i+1)
		case d.Owner != efsOwner:
			t.Fatalf("delivery %d is owner %d/%d's, want %d/%d's", i+1, d.Owner.Org, d.Owner.User, efsOwner.Org,
				efsOwner.User)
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

// fixedEFSHomes is the control plane's homes for this run: it hands the deliveries minted
// outside it, the start's until renewing is set and the renewal's after, and counts each.
// Everything after the plane's delivery is billet's own: the wire, the node's tunnel, the
// namespace's listener and rules, the guest's mount and its receiver.
type fixedEFSHomes struct {
	homes            realEFSHomes
	renewing         atomic.Bool
	starts, renewals atomic.Int64
}

var _ workspacectl.Homes = (*fixedEFSHomes)(nil)

func (*fixedEFSHomes) Backend() string { return config.HomesEFS }

func (h *fixedEFSHomes) Home(_ context.Context, ws workspace.Workspace, _ workspace.Compute) (nodeapi.HomeDelivery,
	error,
) {
	if ws.OrganisationID != efsOwner.Org || ws.OwnerID != efsOwner.User {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: only owner %d/%d's home was minted for this run",
			workspacectl.ErrHomeRefused, efsOwner.Org, efsOwner.User)
	}

	if h.renewing.Load() {
		h.renewals.Add(1)

		return h.homes.renewal, nil
	}

	h.starts.Add(1)

	return h.homes.start, nil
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

// receiverOptions are the options the guest's receiver mounts an NFS home with (#1262's
// issue names them), its gateway's address among them, since the guest has no mount
// helper to resolve it.
func receiverOptions(gateway string) string {
	return "vers=4.1,proto=tcp,port=2049,hard,timeo=600,retrans=2,rsize=1048576,wsize=1048576,addr=" + gateway
}

// nonce is a value this run writes and reads back.
func nonce(t *testing.T) string {
	t.Helper()

	return strings.ToLower(rand.Text())[:12]
}

// A GUEST MOUNTS ITS OWNER'S EFS HOME THROUGH ITS NODE'S TUNNEL (#1262), on a real
// Firecracker host, against a real file system, through the control plane:
//
//  1. a workspace restored from a golden built from this billet's guest image mounts its
//     home with its kernel's NFS 4.1 client at its gateway, through the listener its node
//     makes inside the workspace's namespace;
//
//  2. the receiver makes claude/ and codex/ 0700 under the uid the access point forces,
//     and the runner account, whose uid is another, makes, reads and stats files there;
//
//  3. `billet guest home unmount`, the step a suspension's barrier takes once the coding
//     agent is ended, drains the home and leaves no nfs4 mount in any of the guest's mount
//     namespaces, and what was written before it is there when the home is mounted again.
//     Firecracker suspends no workspace yet (#514), so the steps are run as the barrier
//     would run them, by root in the guest;
//
//  4. a node restarted under a running guest: a writer on the home stalls while no
//     process carries its tunnel, the control plane's renewal on the replacement's
//     registration makes the tunnel again, and the writer finishes without an error;
//
//  5. how long a guest's mount(2) blocks when the tunnel cannot reach a mount target.
//
// The deliveries are minted outside the run (internal/app's TestLiveEFSHomesForAGuest);
// everything after the control plane's delivery is billet's own. It skips wherever
// requireRealWorkspaceHost and requireRealEFSHomes do. Its golden's image must carry this
// billet's agent and receiver; every image, volume and jail it makes is named for it and
// removed.
func TestRealFirecrackerAGuestMountsItsEFSHomeThroughItsNode(t *testing.T) {
	env := requireRealWorkspaceHost(t)
	homes := requireRealEFSHomes(t)

	var (
		current    provider.Provider
		computes   []string
		volumes    []string
		golden     workspace.Golden
		deployment string
		firstHomes map[string]node.HomeAttacher
	)

	fixed := &fixedEFSHomes{homes: homes}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, c := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(c)); err != nil {
					t.Logf("cleanup: destroy %s: %v", c, err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		for _, v := range volumes {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+v)
			env.purgeTrashed(t, ctx, v)
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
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
		current = env.build(t, d)

		return current
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(ownersWriteAccess{}),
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

	create := func(name string) (workspace.Workspace, time.Time) {
		t.Helper()

		asked := time.Now()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name, GoldenID: golden.ID,
			By: "octocat",
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)

		return ws, asked
	}

	uid := strconv.FormatInt(homes.start.EFS.UID, 10)
	home := agentauth.HomeMount

	// 1. THE MOUNT, through the namespace's listener at the guest's gateway.
	a, asked := create("efs-a")

	waitUntilWithin(t, 5*time.Minute, "workspace efs-a to run", func() bool {
		return workspaceIn(t, s, a.ID).State == workspace.StateRunning
	})

	t.Logf("MEASURED: efs-a ran %s after its create, its home mounted before its agent started",
		time.Since(asked).Round(time.Second))

	a = workspaceIn(t, s, a.ID)
	sh := openHomeShell(t, s.provider, provider.InstanceName(a.CurrentCompute))

	if out, _ := sh.run(t, "id -un"); out != "runner" {
		t.Fatalf("the guest's terminal is %q's, want runner's, whose probes these are", out)
	}

	gateway, status := sh.run(t, "ip -4 route show default | awk '{print $3; exit}'")
	if status != "0" || netip.MustParseAddr(gateway) == (netip.Addr{}) {
		t.Fatalf("the guest's gateway: %q (%s)", gateway, status)
	}

	mount, status := sh.run(t, "awk -v m="+home+" '$2==m {print $1, $3, $4}' /proc/mounts")
	if status != "0" {
		t.Fatalf("read the guest's mounts (%s): %s", status, mount)
	}

	fields := strings.Fields(mount)
	if len(fields) != 3 || fields[0] != gateway+":/" || fields[1] != "nfs4" {
		t.Fatalf("the guest's home is %q, want an nfs4 mount of %s:/", mount, gateway)
	}

	// PORT 2049 IS THE DEFAULT, which /proc/mounts leaves out: the connection below names it.
	for _, want := range []string{"vers=4.1", "hard", "proto=tcp", "addr=" + gateway, "timeo=600",
		"retrans=2", "rsize=1048576", "wsize=1048576"} {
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

	// 2. THE RECEIVER'S DIRECTORIES, AND THE RUNNER ACCOUNT IN THEM.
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

	probe := nonce(t)
	dir := home + "/claude/e2e-" + probe

	out, status := sh.run(t, "[ -w "+home+"/claude ] && mkdir "+dir+" && echo "+probe+" > "+dir+"/f && cat "+dir+
		"/f && stat -c '%u %s' "+dir+"/f && ls "+dir+" && rm "+dir+"/f && rmdir "+dir+" && echo done")
	if want := probe + "\n" + uid + " 13\nf\ndone"; status != "0" || out != want {
		t.Fatalf("the runner (uid %s) in the home owned by uid %s: %q (%s), want %q", runnerUID, uid, out, status, want)
	}

	t.Logf("MEASURED: the runner (uid %s) made, read, stated and removed a file in a 0700 directory owned by uid %s, "+
		"the file made as uid %s", runnerUID, uid, uid)

	// 3. THE BARRIER'S UNMOUNT: what was written before it is there when the home is mounted
	// again, and no nfs4 mount is left in any of the guest's mount namespaces, judged there.
	before := nonce(t)

	if _, status := sh.run(t, "echo "+before+" > "+home+"/claude/before-unmount"); status != "0" {
		t.Fatalf("write before the unmount (%s)", status)
	}

	// THE AGENT ENDED FIRST, as the settle ends it (guestcheckout's SystemdAgent): the unmount
	// is no lazy one, and refuses while anything holds the home open.
	if out, status := sh.run(t, "sudo systemctl stop billet-guest-coding-agent.service && "+
		"systemctl is-active billet-guest-coding-agent.service || true"); status != "0" || out == "active" {
		t.Fatalf("end the coding agent before the unmount (%s): %q", status, out)
	}

	started := time.Now()

	if out, status := sh.run(t, "sudo /usr/libexec/billet/billet guest home unmount && echo unmounted"); status != "0" ||
		!strings.HasSuffix(out, "unmounted") {
		t.Fatalf("billet guest home unmount (%s): %s", status, out)
	}

	took := time.Since(started)

	left, status := sh.run(t, "sudo sh -c 'cat /proc/[0-9]*/mountinfo 2>/dev/null' | "+
		"awk '{for (i = 7; i <= NF; i++) if ($i == \"-\") {print $(i+1); break}}' | grep -c '^nfs4$'")
	if left != "0" {
		t.Fatalf("after billet guest home unmount, %s nfs4 mounts are left in the guest's mount namespaces (%s)",
			left, status)
	}

	// MOUNTED AGAIN WITH THE RECEIVER'S OPTIONS, through the same tunnel.
	if out, status := sh.run(t, "sudo mount -t nfs4 -o "+receiverOptions(gateway)+" "+gateway+":/ "+home+" && cat "+home+
		"/claude/before-unmount"); status != "0" || out != before {
		t.Fatalf("the home mounted again holds %q (%s), want %q, written before the unmount", out, status, before)
	}

	t.Logf("MEASURED: billet guest home unmount took %s and left no nfs4 mount in any of the guest's mount "+
		"namespaces; what was written before it was there when the home was mounted again", took.Round(time.Millisecond))

	// 4. A NODE RESTARTED UNDER A RUNNING GUEST.
	current = restartNodeUnderAWriter(t, s, env, sh, a, gateway, fixed, firstHomes, efsNode, deployment)

	// 5. HOW LONG A GUEST'S MOUNT BLOCKS when the tunnel reaches no mount target.
	mountBlocksWhileUnreachable(t, s, env, current, openHomeShell(t, current, provider.InstanceName(a.CurrentCompute)),
		gateway, create, homes)
}

// restartNodeUnderAWriter is item 4: a runner writer on a's home, the node process ended
// under it (its tunnel closed as its process's end closes it), a replacement started
// under the same name over a provider and homes of its own, and the writer's progress read
// from the guest's own disk, never through the home it waits on. It answers the
// replacement's provider.
func restartNodeUnderAWriter(t *testing.T, s *stack, env realWorkspaceHost, sh *homeShell, a workspace.Workspace,
	gateway string, fixed *fixedEFSHomes, firstHomes map[string]node.HomeAttacher,
	efsNode func(t *testing.T) map[string]node.HomeAttacher, deployment string,
) provider.Provider {
	t.Helper()

	home := agentauth.HomeMount

	// THE WRITER, as runner: a line on the home, synced, then its time on the guest's own
	// disk; an error to its own file. 400 lines, half a second apart.
	writer := "rm -f /tmp/w.progress /tmp/w.err /tmp/w.done; nohup sh -c 'i=0; while [ $i -lt 400 ]; do " +
		"if echo $i >> " + home + "/claude/writer.log && sync -f " + home + "/claude/writer.log; then " +
		"date +%s.%N >> /tmp/w.progress; else echo $i $? >> /tmp/w.err; fi; i=$((i+1)); sleep 0.5; done; " +
		"touch /tmp/w.done' >/dev/null 2>&1 &"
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

	// THE RENEWAL'S DELIVERY FROM HERE ON, so the replacement's tunnel is told by its
	// credential.
	fixed.renewing.Store(true)

	// THE NODE PROCESS ENDS, AND ITS TUNNEL WITH IT, as its process's end would close it.
	s.stopNode()

	if err := firstHomes[config.HomesEFS].Detach(context.WithoutCancel(t.Context()), a.CurrentCompute,
		agentauth.HomeRequest{}); err != nil {
		t.Fatalf("close the ended process's tunnel: %v", err)
	}

	stoppedAt := time.Now()

	// NOTHING LISTENS at the gateway now, and the writer stalls.
	if out, status := sh.run(t, "timeout 5 bash -c '</dev/tcp/"+gateway+"/2049' 2>/dev/null && echo open || echo closed"); out !=
		"closed" {
		t.Fatalf("with no node process the gateway's port 2049 answers: %q (%s)", out, status)
	}

	stalledAt := progress(sh)

	time.Sleep(30 * time.Second)

	if got := progress(sh); got > stalledAt+1 {
		t.Fatalf("the writer went on while no process carried the home's tunnel (%d to %d)", stalledAt, got)
	}

	// THE REPLACEMENT: a provider and homes of its own over the same host and records.
	np := s.firstNode
	np.provider, np.homes = env.build(t, deployment), efsNode(t)

	replacement := startNodeLoop(t, testLogger(t), s.wireAddr, np)
	t.Cleanup(replacement.stop)

	waitUntilWithin(t, time.Minute, "the replacement to be the process the plane talks to", func() bool {
		return s.wire.CurrentIncarnationForTest(s.node) == replacement.incarnation
	})

	registeredAt := time.Now()

	// THE GUEST'S CLOCK AT THE REGISTRATION, so the writer's resumption is measured on the
	// clock its own times are written in.
	guestAt, status := sh.run(t, "date +%s.%N")
	registeredOnGuest, err := strconv.ParseFloat(guestAt, 64)

	if status != "0" || err != nil {
		t.Fatalf("read the guest's clock (%s): %q", status, guestAt)
	}

	waitUntilWithin(t, 3*time.Minute, "the control plane to renew the home on the replacement", func() bool {
		return fixed.renewals.Load() > 0
	})

	// THE GUEST'S SHELL, through the replacement's provider: the ended process's holds nothing.
	sh = openHomeShell(t, np.provider, provider.InstanceName(a.CurrentCompute))

	waitUntilWithin(t, 5*time.Minute, "the writer to resume and finish", func() bool {
		_, status := sh.run(t, "test -e /tmp/w.done")

		return status == "0"
	})

	if out, _ := sh.run(t, "cat /tmp/w.err 2>/dev/null; echo end"); out != "end" {
		t.Fatalf("the writer saw errors while its home's tunnel was made again: %q", strings.TrimSuffix(out, "end"))
	}

	// THE STALL, from the writer's own times: its longest gap, and the write that ended it.
	out, status := sh.run(t, "awk 'NR > 1 && $1 - p > g {g = $1 - p; r = $1} {p = $1} "+
		"END {printf \"%.1f %.3f %d\", g, r, NR}' /tmp/w.progress")
	fields := strings.Fields(out)

	if status != "0" || len(fields) != 3 || fields[2] != "400" {
		t.Fatalf("the writer's progress: %q (%s), want its longest gap, the write that ended it and 400 lines", out,
			status)
	}

	resumedOnGuest, err := strconv.ParseFloat(fields[1], 64)
	if err != nil {
		t.Fatalf("the writer's resumption: %q", fields[1])
	}

	t.Logf("MEASURED: the writer stalled %s s on the hard mount while no node process ran (stopped %s before the "+
		"replacement registered); the plane renewed the home %d time(s) on the replacement's registration, the "+
		"writer's first write after its stall came %.1f s after that registration, and it finished all 400 writes "+
		"with no error", fields[0], registeredAt.Sub(stoppedAt).Round(time.Second), fixed.renewals.Load(),
		resumedOnGuest-registeredOnGuest)

	return np.provider
}

// mountBlocksWhileUnreachable is item 5: every mount target dropped inside the sandbox; a
// mount(2) of the home timed in a's guest (shA), through its node's tunnel, which reaches
// nothing; a second workspace's start, which waits on its home's mount and offers no terminal
// until it runs; then the drop removed, and the start's recovery timed.
func mountBlocksWhileUnreachable(t *testing.T, s *stack, env realWorkspaceHost, current provider.Provider,
	shA *homeShell, gatewayA string, create func(string) (workspace.Workspace, time.Time), homes realEFSHomes,
) {
	t.Helper()

	table := "billet_test_efs_" + strings.TrimPrefix(env.sandbox.Bridge, "bst")

	var rules strings.Builder

	fmt.Fprintf(&rules, "table inet %s {\n\tchain output {\n\t\ttype filter hook output priority filter; "+
		"policy accept;\n", table)

	for _, target := range homes.start.EFS.MountTargets {
		fmt.Fprintf(&rules, "\t\tip daddr %s tcp dport 2049 drop\n", target)
	}

	rules.WriteString("\t}\n}\n")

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

	// A's GUEST's OWN mount(2), with the receiver's options, bounded at two minutes.
	out, status := shA.run(t, "sudo mkdir -p /mnt/efs-probe && s=$(date +%s.%N); sudo timeout 120 mount -t nfs4 -o "+
		receiverOptions(gatewayA)+" "+gatewayA+":/ /mnt/efs-probe; r=$?; e=$(date +%s.%N); "+
		"sudo umount /mnt/efs-probe 2>/dev/null; awk -v s=$s -v e=$e -v r=$r 'BEGIN {printf \"%d %.1f\", r, e - s}'")
	fields := strings.Fields(out)

	if status != "0" || len(fields) != 2 {
		t.Fatalf("time a mount while the mount targets are dropped (%s): %q", status, out)
	}

	t.Logf("MEASURED: with every mount target dropped, a guest's mount(2) through its node's tunnel answered %s "+
		"after %s s (124 is the two-minute bound)", fields[0], fields[1])

	// A START WHILE NOTHING IS REACHABLE: its home's mount waits, and it does not run.
	b, asked := create("efs-b")

	time.Sleep(90 * time.Second)

	if state := workspaceIn(t, s, b.ID).State; state == workspace.StateRunning {
		t.Fatal("efs-b ran with its home unreachable")
	} else {
		t.Logf("MEASURED: efs-b was %s %s after its create, its home unreachable", state,
			time.Since(asked).Round(time.Second))
	}

	undrop()

	undroppedAt := time.Now()

	waitUntilWithin(t, 5*time.Minute, "efs-b to run once the mount targets are reachable", func() bool {
		return workspaceIn(t, s, b.ID).State == workspace.StateRunning
	})

	shB := openHomeShell(t, current, provider.InstanceName(workspaceIn(t, s, b.ID).CurrentCompute))

	if out, status := shB.run(t, "awk -v m="+agentauth.HomeMount+" '$2==m {print $3}' /proc/mounts"); status != "0" ||
		out != "nfs4" {
		t.Fatalf("efs-b runs and its home is %q (%s), want nfs4", out, status)
	}

	t.Logf("MEASURED: efs-b ran %s after the mount targets were reachable again, its home mounted",
		time.Since(undroppedAt).Round(time.Second))
}
