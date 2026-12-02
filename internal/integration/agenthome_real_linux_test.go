//go:build linux

package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
	"github.com/junioryono/billet/internal/peercred"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/store/ceph"
)

// ONE AGENT HOME USED FROM TWO GUESTS (#1155): the host's half of the measurement. Two
// real Firecracker guests, each mounting one owner's CephFS home with its own kernel client
// through `billet guest home mount`, provisioned by Homes.Ensure as a node provisions it,
// while the path between each guest and the cluster is given a round-trip time and a loss
// rate. The measurement itself is driven through a control directory, one request at a
// time, so the guests, the home and the owner's sign-in outlive every request: the owner
// signs in once (a person, never this test), and every probe after runs against that home.
//
// What the guests run is TestAgentHomeProbe and the agents themselves; what they printed is
// written to the results file and is the guests' word, never quoted into this test's errors.
//
// It skips unless BILLET_AGENTHOME_CONTROL names a directory, and it needs everything
// TestRealCephGrowthBecomesFirecrackerGuestCapacity and TestAnOwnersHomeIsClosedToAnotherOwner
// need, plus the session's own network, made before it runs and removed after
// (docs/reference/records/credential-homes.md says how):
//   - BILLET_TEST_BRIDGE: a bridge of the run's own, with DHCP and a way out, whose guests
//     reach the cluster at BILLET_AGENTHOME_HOST_ADDR;
//   - BILLET_AGENTHOME_HOST_ADDR: the host's address on that bridge, where this test serves
//     the guests' home document and the stand-in token endpoint;
//   - BILLET_AGENTHOME_CLUSTER: the cluster's address as a prefix, the only traffic shaped;
//   - BILLET_AGENTHOME_LOGIN_SOCKET and BILLET_AGENTHOME_LOGIN_UID: where the owner's
//     terminal (TestAgentHomeLoginClient, in a tmux session of their own) reaches guest A,
//     and the account that owns that socket.
// agentHomeCompute is the compute the harness's one key is made for: #513 gives every
// compute a key of its own, and both guests here share this one, as the harness measured.
const agentHomeCompute = "00000000000000000000000000001155"

// agentHomeMetadataKey is the metadata key the harness's stand-in serves the home at, the
// one #984 read it from.
const agentHomeMetadataKey = "home"

func TestRealAgentHomeFromTwoGuests(t *testing.T) {
	// ITS GUESTS MOUNT THE HOME THROUGH THE METADATA SERVICE, which #513 removed: a home
	// reaches a guest only through its root receiver now, so this waits on its port (#1252).
	t.Skip("this harness mounts its home through `billet guest home mount --metadata-url`, which #513 removed; " +
		"port it to the guest's receiver (#1252)")

	control := os.Getenv("BILLET_AGENTHOME_CONTROL")
	if control == "" {
		t.Skip("BILLET_AGENTHOME_CONTROL is unset; this measures one agent home from two real guests and is opt-in")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, makes a device node and attaches a tap")
	}

	// A RUN THAT HAS TIME TO MEASURE ANYTHING: it serves requests until a stop, and stops ten
	// minutes before its deadline so its cleanups can run, so go test's default would end it
	// before it began.
	if d, ok := t.Deadline(); ok && time.Until(d) < time.Hour {
		t.Fatalf("the test's deadline is %v away; run it with -test.timeout of hours", time.Until(d).Round(time.Second))
	}

	image := requiredEnv(t, "BILLET_TEST_GOLDEN_IMAGE", "a session image written image@generation")
	cachePool := requiredEnv(t, "BILLET_TEST_CACHE_POOL", "the per-job clone pool")
	imagePool := requiredEnv(t, "BILLET_TEST_IMAGE_POOL", "the golden-image pool")
	bridge := requiredEnv(t, "BILLET_TEST_BRIDGE", "the session's own bridge")
	kernel := requiredEnv(t, "BILLET_TEST_KERNEL", "a guest kernel with CEPH_FS")
	hostAddr := requiredEnv(t, "BILLET_AGENTHOME_HOST_ADDR", "the host's address on the session bridge")
	cluster := requiredEnv(t, "BILLET_AGENTHOME_CLUSTER", "the cluster's address as a prefix")
	results := requiredEnv(t, "BILLET_AGENTHOME_OUT", "the results file")
	homesConf := requiredEnv(t, "BILLET_TEST_CEPHFS_CONF", "the homes cluster's ceph.conf")
	guestNet, err := netip.ParsePrefix(requiredEnv(t, "BILLET_AGENTHOME_GUEST_NET", "the session bridge's prefix"))
	// IPv4, the family a guest's lease is learned in and its stand-ins are dialled over.
	if err != nil || !guestNet.Addr().Is4() {
		t.Fatalf("BILLET_AGENTHOME_GUEST_NET is not an IPv4 prefix: %v", err)
	}

	ifbPrefix := requiredEnv(t, "BILLET_AGENTHOME_IFB_PREFIX", "a prefix of the run's own for its ifb devices")
	if len(ifbPrefix) > 13 {
		t.Fatalf("BILLET_AGENTHOME_IFB_PREFIX %q leaves no room in a 15-character interface name", ifbPrefix)
	}

	// THE STAND-INS ARE NEVER SHAPED: the shaping selects by the cluster's prefix, and a
	// stand-in inside it would put its round trip into what is measured, inside the lock.
	if clusterNet, err := netip.ParsePrefix(cluster); err != nil {
		t.Fatalf("BILLET_AGENTHOME_CLUSTER: %v", err)
	} else if host, err := netip.ParseAddr(hostAddr); err != nil || clusterNet.Contains(host) {
		t.Fatalf("BILLET_AGENTHOME_HOST_ADDR %s must be an address outside BILLET_AGENTHOME_CLUSTER %s, "+
			"so the stand-ins are not shaped with the cluster", hostAddr, cluster)
	}

	// ROOT'S ALONE: whoever can write a request runs anything in both guests as root, and so
	// holds the owner's sign-in, and this process writes there by name.
	if err := onlyRootWrites(control); err != nil {
		t.Fatalf("BILLET_AGENTHOME_CONTROL: %v", err)
	}

	if results != filepath.Clean(results) {
		t.Fatalf("BILLET_AGENTHOME_OUT %s is not a canonical path", results)
	}

	// NOT IN THE CONTROL DIRECTORY, whose files the run removes as it begins and serves: judged
	// before the first clearing, which would otherwise remove the results it then refuses.
	// Its directory's custody is proved first, which refuses a link on the way, and the two
	// directories are compared as files, so no alias of the control directory passes.
	if err := onlyRootWrites(filepath.Dir(results)); err != nil {
		t.Fatalf("BILLET_AGENTHOME_OUT's directory: %v", err)
	}

	controlInfo, err := os.Stat(control)
	if err != nil {
		t.Fatalf("BILLET_AGENTHOME_CONTROL: %v", err)
	}

	resultsDirInfo, err := os.Stat(filepath.Dir(results))
	if err != nil {
		t.Fatalf("BILLET_AGENTHOME_OUT's directory: %v", err)
	}

	if os.SameFile(controlInfo, resultsDirInfo) {
		t.Fatalf("BILLET_AGENTHOME_OUT %s is in the control directory", results)
	}

	clearControl(t, control)

	// NON-BLOCKING, so a FIFO left at the path fails the open rather than holding it; rootsFile
	// then refuses anything but a regular file.
	out, err := os.OpenFile(results, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		t.Fatalf("open the results file: %v", err)
	}
	defer out.Close()

	if err := rootsFile(out); err != nil {
		t.Fatalf("the results file: %v", err)
	}

	record := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encode a result: %v", err)
		}

		// WHAT A GUEST PRINTED IS KEPT, but never a key or a token it may have shown.
		b = redactSecrets(b)

		if _, err := out.Write(append(b, '\n')); err != nil {
			t.Fatalf("write a result: %v", err)
		}
	}

	// THE HOME, as a node provisions it: Check first, then Ensure, which reads its key's
	// caps back before handing it out.
	homesUser := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if homesUser == "" {
		homesUser = config.DefaultHomesUser(os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP"))
	}

	// THE DEPLOYMENT NAMES THE HOME (Homes.Name), so a run started again must be given the
	// first run's (BILLET_AGENTHOME_DEPLOYMENT) to find the owner's sign-in where it left it;
	// a fresh one is a new, empty home, random so that no other run on the cluster shares it.
	deployment := os.Getenv("BILLET_AGENTHOME_DEPLOYMENT")
	if deployment == "" {
		deployment = freshLease(t)
	}

	homes, err := ceph.NewHomes(config.CephConfig{ConfPath: homesConf, User: "billet", ImagePool: "unused-images",
		CachePool: "unused-cache", Homes: &config.CephHomesConfig{
			FS: os.Getenv("BILLET_TEST_CEPHFS_FS"), Group: os.Getenv("BILLET_TEST_CEPHFS_GROUP"), User: homesUser,
			KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"), Size: 4 * config.GiB,
			PublicNetwork: strings.Fields(os.Getenv("BILLET_TEST_CEPHFS_NETWORK")),
		}}, deployment)
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	if report, err := homes.Check(t.Context()); err != nil {
		t.Fatalf("Check: %v (report %+v)", err, report)
	}

	owner := agentauth.Owner{Org: 1, User: 1155}

	home, err := homes.Ensure(t.Context(), owner, agentHomeCompute)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	t.Cleanup(func() {
		if err := homes.Revoke(context.WithoutCancel(t.Context()), owner, agentHomeCompute); err != nil {
			t.Errorf("Revoke: %v", err)
		}
	})

	doc, err := agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &home}.Document()
	if err != nil {
		t.Fatalf("render the home: %v", err)
	}

	tokens := newStandInTokens()

	// TWO GUESTS, each a job's VM held open by a command that never ends, with a terminal.
	cephCfg := config.CephConfig{
		ConfPath: os.Getenv("BILLET_TEST_CEPH_CONF"), User: os.Getenv("BILLET_TEST_CEPH_USER"),
		KeyringPath: os.Getenv("BILLET_TEST_CEPH_KEYRING"), ImagePool: imagePool, CachePool: cachePool,
	}
	if cephCfg.User == "" {
		cephCfg.User = config.DefaultCephUser
	}

	client, err := ceph.New(cephCfg)
	if err != nil {
		t.Fatalf("construct the Ceph client: %v", err)
	}

	fcCfg := config.FirecrackerConfig{KernelImage: kernel, Bridge: bridge}
	fcCfg.Normalize()

	p, err := firecracker.New("11551155115511551155115511551155", fcCfg, client, firecracker.WithBootWait(30*time.Second))
	if err != nil {
		t.Fatalf("construct the Firecracker provider: %v", err)
	}

	guests := map[string]*agentHomeGuest{}

	for _, g := range []string{"a", "b"} {
		before := bridgeMembers(t, bridge)
		name := provider.InstanceName(freshLease(t))

		t.Cleanup(func() {
			if _, err := p.Destroy(context.WithoutCancel(t.Context()), name); err != nil {
				t.Errorf("destroy guest %s: %v", g, err)
			}
		})

		if _, err := p.Launch(t.Context(), provider.Spec{
			Name: name, Image: image, VCPU: 4, Memory: 4 * config.GiB, Disk: 0,
			Command: []string{"/bin/sleep", "infinity"}, Trust: provider.TrustTrusted,
			JITConfig: "not-a-real-registration", GuestAttach: true,
		}); err != nil {
			t.Fatalf("launch guest %s: %v", g, err)
		}

		tap, err := onlyNew(before, bridgeMembers(t, bridge))
		if err != nil {
			t.Fatalf("guest %s's tap: %v", g, err)
		}

		guests[g] = &agentHomeGuest{name: g, instance: name, tap: tap, ifb: ifbPrefix + g}
		guests[g].shell = openGuestShell(t, p, name)

		// ITS ADDRESS, the one the stand-ins will answer: a guest's lease on the run's bridge.
		// Waited for, since a terminal can answer before DHCP has, and read from one delimited
		// record, since a terminal's own sequences surround whatever it prints.
		res := guests[g].shell.run(t.Context(), learnAddrScript, time.Minute)

		addr, ok := parseAddrRecord(res.output)
		if res.exit != 0 || !ok || !guestNet.Contains(addr) {
			t.Fatalf("guest %s has no address of BILLET_AGENTHOME_GUEST_NET (status %d)", g, res.exit)
		}

		guests[g].addr = addr
		record(map[string]string{"event": "launched", "guest": g, "tap": tap, "addr": addr.String()})
	}

	t.Cleanup(func() {
		for _, g := range guests {
			if err := unshape(context.WithoutCancel(t.Context()), g); err != nil {
				t.Errorf("remove guest %s's shaping: %v", g.name, err)
			}
		}
	})

	serving := serveAgentHomeHost(t, hostAddr, guestNet, []netip.Addr{guests["a"].addr, guests["b"].addr}, string(doc),
		tokens)

	// THE HOME, MOUNTED IN EACH GUEST by billet's own command, owned by the account the
	// agents run as.
	for _, g := range []string{"a", "b"} {
		res := guests[g].shell.run(t.Context(), mountHomeScript(serving), 3*time.Minute)
		record(map[string]any{"event": "mounted", "guest": g, "exit": res.exit, "output": res.output})

		if res.exit != 0 {
			t.Fatalf("guest %s could not mount its home (status %d); the results file has its output", g, res.exit)
		}
	}

	// THE LINK CUT'S COMPARISON, asked for by BILLET_AGENTHOME_SECOND_MOUNT: guest B mounts the
	// home a second time with these options while the home's document is still served.
	if extra := os.Getenv("BILLET_AGENTHOME_SECOND_MOUNT"); extra != "" {
		if !regexp.MustCompile(`^[a-z_]+(=[a-z0-9_]+)?(,[a-z_]+(=[a-z0-9_]+)?)*$`).MatchString(extra) {
			t.Fatalf("BILLET_AGENTHOME_SECOND_MOUNT %q is not a list of mount options", extra)
		}

		// ADDED TO BILLET'S OPTIONS, NEVER REPLACING ONE, or the comparison is not billet's mount:
		// only the options the comparison is about are taken.
		for _, opt := range strings.Split(extra, ",") {
			if name, _, _ := strings.Cut(opt, "="); !slices.Contains([]string{"recover_session"}, name) {
				t.Fatalf("BILLET_AGENTHOME_SECOND_MOUNT may not set %s; it adds recover_session alone", name)
			}
		}

		res := guests["b"].shell.run(t.Context(), secondMountScript(serving, extra), 3*time.Minute)
		record(map[string]any{"event": "second mount", "guest": "b", "exit": res.exit, "output": res.output})

		if res.exit != 0 {
			t.Fatalf("guest b could not mount its home a second time (status %d)", res.exit)
		}
	}

	// THE KEY IS SERVED NO LONGER THAN IT IS NEEDED: both guests hold their mounts.
	serving.closeMetadata()

	serveControl(t, control, guests, serving, tokens, cluster, record, p)
}

// THE SESSION'S NETWORK LEAVES A PRODUCTION GUEST'S REACH AS IT WAS: run while the session's
// own bridge, table and cluster are up, a guest on the host's own bridge is still refused the
// host, the private ranges and the session's cluster, and still reaches the internet. It
// skips unless BILLET_AGENTHOME_REACH_BRIDGE names that bridge and
// BILLET_AGENTHOME_REACH_TARGETS lists host:port pairs the guard must refuse.
func TestRealAgentHomeLeavesAProductionGuestsReachAlone(t *testing.T) {
	bridge := os.Getenv("BILLET_AGENTHOME_REACH_BRIDGE")
	if bridge == "" {
		t.Skip("BILLET_AGENTHOME_REACH_BRIDGE is unset; this checks a production bridge's guest beside the agent-home run")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, makes a device node and attaches a tap")
	}

	refused := strings.Fields(requiredEnv(t, "BILLET_AGENTHOME_REACH_TARGETS", "host:port pairs the guard refuses"))
	image := requiredEnv(t, "BILLET_TEST_GOLDEN_IMAGE", "a session image written image@generation")
	kernel := requiredEnv(t, "BILLET_TEST_KERNEL", "a guest kernel")

	client, err := ceph.New(config.CephConfig{
		ConfPath: os.Getenv("BILLET_TEST_CEPH_CONF"), User: os.Getenv("BILLET_TEST_CEPH_USER"),
		KeyringPath: os.Getenv("BILLET_TEST_CEPH_KEYRING"), ImagePool: requiredEnv(t, "BILLET_TEST_IMAGE_POOL", "the image pool"),
		CachePool: requiredEnv(t, "BILLET_TEST_CACHE_POOL", "the clone pool"),
	})
	if err != nil {
		t.Fatalf("construct the Ceph client: %v", err)
	}

	fcCfg := config.FirecrackerConfig{KernelImage: kernel, Bridge: bridge}
	fcCfg.Normalize()

	p, err := firecracker.New("11551155115511551155115511551155", fcCfg, client, firecracker.WithBootWait(30*time.Second))
	if err != nil {
		t.Fatalf("construct the Firecracker provider: %v", err)
	}

	name := provider.InstanceName(freshLease(t))

	t.Cleanup(func() {
		if _, err := p.Destroy(context.WithoutCancel(t.Context()), name); err != nil {
			t.Errorf("destroy the guest: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: name, Image: image, VCPU: 1, Memory: config.GiB, Command: []string{"/bin/sleep", "infinity"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration", GuestAttach: true,
	}); err != nil {
		t.Fatalf("launch on %s: %v", bridge, err)
	}

	control := requiredEnv(t, "BILLET_AGENTHOME_REACH_CONTROL", "a host:port the guard admits, the probe's positive control")
	shell := openGuestShell(t, p, name)

	// connect answers 0 for a connection made, 1 for one refused, 124 for one that got no
	// answer in 5 s (dropped), and anything else for a probe that did not run.
	connect := func(target string) int {
		// AN ADDRESS, NEVER A NAME: a name that does not resolve also fails to connect, and
		// would read as the guard's refusal.
		addrPort, err := netip.ParseAddrPort(target)
		if err != nil {
			t.Fatalf("%q is not an address:port: %v", target, err)
		}

		host, port := addrPort.Addr().String(), strconv.Itoa(int(addrPort.Port()))

		return shell.run(t.Context(), "timeout 5 bash -c 'exec 3<>/dev/tcp/"+host+"/"+port+"'", time.Minute).exit
	}

	// THE PROBE CAN SEE A CONNECTION, or a refusal below would prove nothing.
	if got := connect(control); got != 0 {
		t.Fatalf("the positive control %s did not connect (status %d), so no refusal below would mean anything",
			control, got)
	}

	for _, target := range refused {
		got := connect(target)

		t.Logf("MEASURED: a guest on %s connecting to %s: status %d", bridge, target, got)

		switch got {
		case 1, 124:
		case 0:
			t.Errorf("a guest on %s reached %s, which its guard refuses", bridge, target)
		default:
			t.Errorf("could not tell whether a guest on %s reaches %s (status %d)", bridge, target, got)
		}
	}

	res := shell.run(t.Context(), "curl -sS -o /dev/null -w '%{http_code}' --max-time 20 https://www.google.com/generate_204",
		2*time.Minute)

	t.Logf("MEASURED: a guest on %s fetching a public address: status %d", bridge, res.exit)

	if res.exit != 0 || !strings.Contains(res.output, "204") {
		t.Errorf("a guest on %s no longer completes a public HTTPS request (status %d)", bridge, res.exit)
	}
}

// onlyRootWrites says whether dir is a directory, not a link, that root owns and no one else
// may write, so nothing in it by name is anyone else's.
//
// EVERY ANCESTOR TOO, since a directory another may rename can be swapped for one of theirs
// between this check and a later use: each is root's, and writable by no one else unless it
// is sticky (as /var/tmp is), where no one else may rename root's entries.
func onlyRootWrites(dir string) error {
	// CANONICAL, so the path walked is the path the kernel resolves: a `..` after a link would
	// otherwise be judged lexically and opened through the link.
	if !filepath.IsAbs(dir) || dir != filepath.Clean(dir) {
		return fmt.Errorf("%s is not a canonical absolute path", dir)
	}

	for p, first := dir, true; ; p, first = filepath.Dir(p), false {
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}

		sys, ok := st.Sys().(*syscall.Stat_t)
		othersWrite := st.Mode().Perm()&0o022 != 0

		switch {
		case !st.IsDir():
			return fmt.Errorf("%s is not a directory", p)
		case !ok || sys.Uid != 0:
			return fmt.Errorf("%s is not root's", p)
		case othersWrite && (first || st.Mode()&os.ModeSticky == 0):
			return fmt.Errorf("%s is writable by others than root (%v)", p, st.Mode())
		}

		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// rootsFile says whether an open file is a regular file of root's that no one else may read
// or write: a results file that existed before the run keeps the mode it had.
func rootsFile(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}

	sys, ok := st.Sys().(*syscall.Stat_t)

	switch {
	case !st.Mode().IsRegular():
		return errors.New("not a regular file")
	case !ok || sys.Uid != 0:
		return errors.New("not root's")
	case st.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("open to others than root (%v)", st.Mode().Perm())
	}

	return nil
}

// agentHomeGuest is one guest: its terminal, its tap and the ifb its return path is shaped on.
type agentHomeGuest struct {
	name     string
	instance string
	tap      string
	ifb      string
	shell    *guestShell
	addr     netip.Addr
	// shaped is whether this run has shaped the tap, and ifbMade whether it made the ifb, which
	// only it then removes: an ifb of that name it never made is someone else's.
	shaped  bool
	ifbMade bool
}

// agentHomeServing is where the guests reach the host's stand-ins.
type agentHomeServing struct {
	metadata string
	tokens   string
	// closeMetadata ends the home's document's service, once both guests have mounted it.
	closeMetadata func()
}

// serveAgentHomeHost serves, on the session bridge only, the metadata service's answer for
// the home (as `billet guest home mount --metadata-url` reads it) and the stand-in token
// endpoint.
//
// ONLY TO THE GUESTS: the document carries the home's key, and the session token is a
// constant, so what admits a caller is its address. A guest connects from the bridge's
// prefix; a process on this host connects from the host's own address, which is refused, and
// cannot take another of the prefix's without root.
func serveAgentHomeHost(t *testing.T, addr string, guests netip.Prefix, admitted []netip.Addr, doc string,
	tokens *standInTokens,
) agentHomeServing {
	t.Helper()

	host, err := netip.ParseAddr(addr)
	if err != nil {
		t.Fatalf("BILLET_AGENTHOME_HOST_ADDR: %v", err)
	}

	meta := http.NewServeMux()
	// A BODY THAT CANNOT BE WRITTEN is a guest gone mid-answer, which its own read reports.
	meta.HandleFunc("PUT /latest/api/token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "agenthome-session") //nolint:errcheck // the guest's read reports a failed answer
	})
	meta.HandleFunc("GET /latest/meta-data/billet/"+agentHomeMetadataKey, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Metadata-Token") != "agenthome-session" {
			http.Error(w, "no session", http.StatusUnauthorized)

			return
		}

		_, _ = io.WriteString(w, doc) //nolint:errcheck // the guest's read reports a failed answer
	})

	// FIXED PORTS, so the session network's input rules can admit these two and nothing
	// else of the host's.
	listen := func(h http.Handler, port string) (string, func()) {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(addr, port))
		if err != nil {
			t.Fatalf("listen on the session bridge: %v", err)
		}

		srv := &http.Server{Handler: onlyGuests(host, guests, admitted, h), ReadHeaderTimeout: 10 * time.Second}
		served := make(chan error, 1)

		go func() { served <- srv.Serve(ln) }()

		// A SERVER THAT STOPPED FOR ANY REASON BUT ITS CLOSE says so, once the run is over.
		t.Cleanup(func() {
			select {
			case err := <-served:
				if !errors.Is(err, http.ErrServerClosed) {
					t.Errorf("the stand-in on %s stopped: %v", port, err)
				}
			default:
			}
		})

		t.Cleanup(func() { _ = srv.Close() })

		return "http://" + ln.Addr().String(), func() { _ = srv.Close() }
	}

	metadata, closeMetadata := listen(meta, "7155")
	tokensURL, _ := listen(tokens, "7156")

	return agentHomeServing{metadata: metadata, tokens: tokensURL, closeMetadata: closeMetadata}
}

// mountHomeScript is what a guest runs, as root, to mount the home where the agents keep
// their configuration and give it to the runner account.
//
// THE MOUNT IS PROVED, not assumed: the mountpoint itself must be CephFS, under pipefail, so a
// findmnt that failed is not passed over by what read its output.
func mountHomeScript(s agentHomeServing) string {
	return strings.Join([]string{
		"set -eo pipefail",
		"install -d -m 0700 -o runner -g runner /home/runner/agenthome",
		"/usr/libexec/billet/billet guest home mount --target /home/runner/agenthome --metadata-url " + s.metadata +
			" --owner $(id -u runner):$(id -g runner)",
		"[ \"$(findmnt -n -o FSTYPE --mountpoint /home/runner/agenthome)\" = ceph ]",
		"install -d -m 0700 -o runner -g runner /home/runner/agenthome/claude /home/runner/agenthome/codex",
		"findmnt -n -o FSTYPE,OPTIONS --mountpoint /home/runner/agenthome",
	}, "\n")
}

// secondMountScript mounts the same home again at /mnt/agenthome-rs with billet's options
// plus extra (such as recover_session=clean), for the link cut's comparison. It reads the
// home's document from the metadata URL and calls mount(2) itself, so the key goes from that
// answer to the kernel and nowhere else, as agentguest.Mount sends it; no helper and no argv
// carries it.
func secondMountScript(s agentHomeServing, extra string) string {
	return strings.Join([]string{
		"set -eo pipefail",
		"install -d -m 0755 /mnt/agenthome-rs",
		"python3 -I - '" + s.metadata + "' '" + extra + "' <<'PY'",
		"import ctypes, json, sys, urllib.request",
		"base, extra = sys.argv[1], sys.argv[2]",
		"tok = urllib.request.urlopen(urllib.request.Request(base + '/latest/api/token', method='PUT')).read().decode()",
		"doc = json.loads(urllib.request.urlopen(urllib.request.Request(base + '/latest/meta-data/billet/home',",
		"      headers={'X-Metadata-Token': tok})).read())",
		"src = '%s@%s.%s=%s' % (doc['entity'], doc['fsid'], doc['fs'], doc['path'])",
		"data = 'mon_addr=%s,secret=%s,ms_mode=secure,noshare,%s' % ('/'.join(doc['monitors']), doc['key'], extra)",
		"libc = ctypes.CDLL('libc.so.6', use_errno=True)",
		"# MS_NOSUID | MS_NODEV, the flags agentguest.Mount passes.",
		"if libc.mount(src.encode(), b'/mnt/agenthome-rs', b'ceph', 2 | 4, data.encode()) != 0:",
		"    raise SystemExit('mount: errno %d' % ctypes.get_errno())",
		"PY",
		"[ \"$(findmnt -n -o FSTYPE --mountpoint /mnt/agenthome-rs)\" = ceph ]",
		"findmnt -n -o FSTYPE,OPTIONS --mountpoint /mnt/agenthome-rs",
	}, "\n")
}

// bridgeMembers lists the interfaces enslaved to a bridge.
func bridgeMembers(t *testing.T, bridge string) []string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "ip", "-j", "link", "show", "master", bridge).Output()
	if err != nil {
		t.Fatalf("list %s's members: %v", bridge, err)
	}

	var links []struct {
		Name string `json:"ifname"`
	}
	if err := json.Unmarshal(out, &links); err != nil {
		t.Fatalf("parse %s's members: %v", bridge, err)
	}

	names := make([]string, 0, len(links))
	for _, l := range links {
		names = append(names, l.Name)
	}

	return names
}

// ---- a guest's terminal, as a shell to run commands in ----

// guestShell is a root shell in a guest over its terminal: a command is sent as a script,
// and its end is a marker carrying a nonce and the script's status.
type guestShell struct {
	stream io.ReadWriteCloser

	mu     sync.Mutex
	buf    bytes.Buffer
	ended  bool
	signal chan struct{}
	// unfinished is the tag of a script whose end never arrived: the shell may still be
	// running it, and its late output would be read as the next script's, so the shell takes
	// no more.
	unfinished string
}

// shellResult is a script's status and what it printed. A status of -1 is a script whose
// end never arrived within its limit.
type shellResult struct {
	exit   int
	output string
}

// openGuestShell opens a session on a guest's terminal through a relay stream, as the plane
// reaches one, waiting for the guest's agent to have started the server, and makes it a
// quiet root shell.
func openGuestShell(t *testing.T, p *firecracker.Provider, instance string) *guestShell {
	t.Helper()

	stream, err := openGuestTerminal(t.Context(), p, instance)
	if err != nil {
		t.Fatalf("open %s's terminal: %v", instance, err)
	}

	t.Cleanup(func() { _ = stream.Close() })

	s := &guestShell{stream: stream, signal: make(chan struct{}, 1)}

	go s.read()

	// ROOT, NO ECHO, NO PROMPT: what comes back is the script's output and its marker.
	if err := relay.WriteFrame(stream, relay.KindData, []byte("exec sudo -i\n")); err != nil {
		t.Fatalf("become root in %s: %v", instance, err)
	}

	if err := relay.WriteFrame(stream, relay.KindData,
		[]byte("stty -echo; export PS1= PS2= HISTFILE=/dev/null; unset PROMPT_COMMAND\n")); err != nil {
		t.Fatalf("quiet the shell in %s: %v", instance, err)
	}

	if res := s.run(t.Context(), "true", time.Minute); res.exit != 0 {
		t.Fatalf("the root shell in %s did not answer (status %d)", instance, res.exit)
	}

	return s
}

// openGuestTerminal opens one terminal session on a guest through a relay connection of its
// own, which ends with the stream, waiting for the guest's agent to have started the server.
func openGuestTerminal(ctx context.Context, p *firecracker.Provider, instance string) (io.ReadWriteCloser, error) {
	planeEnd, nodeEnd := net.Pipe()
	plane := mux.Open(ctx, planeEnd, mux.Options{})
	node := mux.Accept(ctx, nodeEnd, mux.Options{}, func(ctx context.Context, _ []byte) (io.ReadWriteCloser, error) {
		return p.DialGuest(ctx, instance, guestattach.Port)
	})

	closeRelay := func() {
		_ = plane.Close()
		node.Wait()
	}

	deadline := time.Now().Add(3 * time.Minute)

	for {
		stream, err := plane.Open(ctx, []byte("terminal"))
		if err == nil {
			if err := relay.WriteFrame(stream, relay.KindResize, relay.ResizePayload(50, 200)); err != nil {
				_ = stream.Close()
				closeRelay()

				return nil, fmt.Errorf("size the terminal: %w", err)
			}

			return &relayedTerminal{ReadWriteCloser: stream, closeRelay: closeRelay}, nil
		}

		if time.Now().After(deadline) || ctx.Err() != nil {
			closeRelay()

			return nil, fmt.Errorf("the guest's terminal never answered: %w", err)
		}

		time.Sleep(2 * time.Second)
	}
}

// relayedTerminal is a terminal stream whose relay connection ends with it.
type relayedTerminal struct {
	io.ReadWriteCloser
	closeRelay func()
	once       sync.Once
}

func (r *relayedTerminal) Close() error {
	err := r.ReadWriteCloser.Close()
	r.once.Do(r.closeRelay)

	return err
}

func (s *guestShell) read() {
	for {
		f, err := relay.ReadFrame(s.stream)
		if err != nil || f.Kind == relay.KindExit {
			s.mu.Lock()
			s.ended = true
			s.mu.Unlock()
			s.wake()

			return
		}

		if f.Kind == relay.KindData {
			s.mu.Lock()
			s.buf.Write(f.Payload)
			s.mu.Unlock()
			s.wake()
		}
	}
}

func (s *guestShell) wake() {
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

// run sends script as a file the shell runs, so no line of it meets the terminal's line
// discipline, and waits for its marker.
func (s *guestShell) run(ctx context.Context, script string, limit time.Duration) shellResult {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	tag := hex.EncodeToString(nonce)

	s.mu.Lock()
	if s.unfinished != "" {
		s.mu.Unlock()

		return shellResult{exit: -1, output: "the shell has not finished an earlier script, so it runs no other"}
	}

	s.buf.Reset()
	s.mu.Unlock()

	gaveUp := func(text string) shellResult {
		s.mu.Lock()
		s.unfinished = tag
		s.mu.Unlock()

		return shellResult{exit: -1, output: text}
	}

	// THE GUEST KILLS THE SCRIPT AT limit, and this waits a little past it for the marker
	// that says so, so a script that hung still ends with its status and frees the shell.
	// THE DEADLINE RUNS FROM THE FIRST FRAME, so a guest that stops reading what is typed
	// cannot hold the run before the wait for its marker begins.
	deadline := time.NewTimer(limit + 15*time.Second)
	defer deadline.Stop()

	typed := make(chan error, 1)

	go func() {
		for _, chunk := range frameChunks(scriptCommand(script, tag, int(limit/time.Second)), relay.MaxFrame/2) {
			if err := relay.WriteFrame(s.stream, relay.KindData, []byte(chunk)); err != nil {
				typed <- err

				return
			}
		}

		typed <- nil
	}()

	select {
	case err := <-typed:
		if err != nil {
			return gaveUp("the terminal refused the script: " + err.Error())
		}
	case <-deadline.C:
		// THE STREAM IS ENDED, so the writer blocked on it returns, and is joined, rather
		// than outliving this.
		_ = s.stream.Close()
		<-typed

		return gaveUp("the guest did not take the script within its limit")
	case <-ctx.Done():
		_ = s.stream.Close()
		<-typed

		return gaveUp("the run ended while the script was being typed")
	}

	for {
		s.mu.Lock()
		text, ended := s.buf.String(), s.ended
		s.mu.Unlock()

		if body, status, ok := parseMarker(text, tag); ok {
			return shellResult{exit: status, output: body}
		}

		if ended {
			return gaveUp(text)
		}

		select {
		case <-s.signal:
		case <-deadline.C:
			return gaveUp(text)
		case <-ctx.Done():
			return gaveUp(text)
		}
	}
}

// ---- the path to the cluster ----

// shape applies a shaping to a guest, removing any earlier one first.
func shape(ctx context.Context, g *agentHomeGuest, cluster string, rttMillis int, lossPct float64, cut bool) error {
	if err := unshape(ctx, g); err != nil {
		return err
	}

	if rttMillis == 0 && lossPct == 0 && !cut {
		return nil
	}

	// THE TAP IS THIS RUN'S GUEST'S, so its qdiscs are this run's to replace and remove.
	g.shaped = true

	for i, c := range shapeCommands(g.tap, g.ifb, cluster, rttMillis, lossPct, cut) {
		out, err := exec.CommandContext(ctx, c[0], c[1:]...).CombinedOutput()
		if err != nil {
			// NOTHING HALF-APPLIED is left for the next measurement to run under.
			undo := unshape(ctx, g)

			return errors.Join(fmt.Errorf("%s: %w: %s", strings.Join(c, " "), err, strings.TrimSpace(string(out))),
				undo)
		}

		// THE IFB IS THIS RUN'S ONLY ONCE ITS ADD SUCCEEDED: a name already in use is
		// someone else's, which a rollback must not remove.
		if i == 0 {
			g.ifbMade = true
		}
	}

	return nil
}

// unshape removes a guest's shaping and the ifb it made, only once it has made them, and
// proves them gone: a removal that left a netem in place would have the next measurement run
// over a shaped path it thinks is clear.
func unshape(ctx context.Context, g *agentHomeGuest) error {
	if !g.shaped {
		return nil
	}

	// THE ROOT QDISC MAY FIND NOTHING TO REMOVE; what is left is judged below, not here.
	_ = exec.CommandContext(ctx, "tc", "qdisc", "del", "dev", g.tap, "root").Run() //nolint:errcheck // judged below

	// THE REDIRECT COMES OFF BEFORE THE IFB IT SENDS TO, so no packet is sent to a device gone:
	// the ifb is removed only once the ingress qdisc's removal was acknowledged, or a listing
	// shows none.
	ingressGone := exec.CommandContext(ctx, "tc", "qdisc", "del", "dev", g.tap, "ingress").Run() == nil
	if !ingressGone {
		// A TAP THAT IS GONE TAKES ITS REDIRECT WITH IT, on the kernel's word; any other
		// failure of the listing proves nothing.
		out, err := exec.CommandContext(ctx, "tc", "qdisc", "show", "dev", g.tap).CombinedOutput()
		ingressGone = (err == nil && !strings.Contains(string(out), "qdisc ingress")) ||
			(err != nil && strings.Contains(string(out), "Cannot find device"))
	}

	// THE IFB IS THIS RUN'S NO LONGER ONCE ITS REMOVAL IS ACKNOWLEDGED, whatever a later
	// listing shows: a name removed is never removed again, since by then it may be another's.
	if g.ifbMade && ingressGone && exec.CommandContext(ctx, "ip", "link", "del", g.ifb).Run() == nil {
		g.ifbMade = false
	}

	if g.ifbMade && !ingressGone {
		return fmt.Errorf("%s is kept: the ingress redirect to it on %s could not be proved gone", g.ifb, g.tap)
	}

	// AN IFB WHOSE REMOVAL FAILED is judged first, and recorded gone once proved so.
	if g.ifbMade {
		// GONE ONLY ON THE KERNEL'S WORD: any other failure of the listing is could-not-tell.
		out, err := exec.CommandContext(ctx, "ip", "link", "show", g.ifb).CombinedOutput()

		switch {
		case err == nil:
			return fmt.Errorf("%s is still there after it was removed", g.ifb)
		case !strings.Contains(string(out), "does not exist"):
			return fmt.Errorf("could not tell whether %s was removed: %w", g.ifb, err)
		}

		g.ifbMade = false
	}

	out, err := exec.CommandContext(ctx, "tc", "qdisc", "show", "dev", g.tap).CombinedOutput()

	switch {
	case err != nil && strings.Contains(string(out), "Cannot find device"):
		// A TAP THAT IS GONE CARRIES NO SHAPING, on the kernel's word.
		g.shaped = false

		return nil
	case err != nil:
		return fmt.Errorf("could not tell whether %s is still shaped: %w", g.tap, err)
	}

	for _, kind := range []string{"netem", "ingress", "prio"} {
		if strings.Contains(string(out), "qdisc "+kind) {
			return fmt.Errorf("%s still carries a %s qdisc after its shaping was removed", g.tap, kind)
		}
	}

	g.shaped = false

	return nil
}

// ---- the control directory ----

// agentHomeRequest is one request: run a script in a guest or both, shape or cut the path,
// lend guest A's terminal to the owner, or ask the stand-in token endpoint.
type agentHomeRequest struct {
	Run *struct {
		Guest    string `json:"guest"`
		Script   string `json:"script"`
		TimeoutS int    `json:"timeout_s"`
	} `json:"run,omitempty"`
	Shape *struct {
		RTTMillis int     `json:"rtt_ms"`
		LossPct   float64 `json:"loss_pct"`
		Cut       bool    `json:"cut"`
	} `json:"shape,omitempty"`
	Login   *bool  `json:"login,omitempty"`
	StandIn string `json:"stand_in,omitempty"`
	// Tokens is StandIn's earlier name, still taken.
	Tokens string `json:"tokens,omitempty"`
	Stop   bool   `json:"stop,omitempty"`
	// RunID is the run id the ready marker names; a request without this run's is refused.
	RunID string `json:"run_id"`
}

// serveControl answers the control directory's requests in order of their names (NNN.json),
// writing each answer beside it (NNN.result.json) and to the results file, until a request
// says stop. The protocol, which a driver keeps:
//   - the run is ready once `ready` exists: its first line is the stand-in endpoint's URL, its
//     second this run's id;
//   - a request is an agentHomeRequest, published whole (written beside its name and renamed
//     onto it), and names this run's id in run_id; one without it is removed unanswered;
//   - a number is used once a run: one published again is removed unanswered, and the answer
//     its first request was given stays.
func serveControl(t *testing.T, dir string, guests map[string]*agentHomeGuest, serving agentHomeServing,
	tokens *standInTokens, cluster string, record func(any), p *firecracker.Provider,
) {
	t.Helper()

	// A RUN ID OF THIS RUN'S, which every request must carry: a request written against an
	// earlier run's marker is refused, however it reached the directory. The directory is
	// cleared again first, of whatever arrived during the setup.
	clearControl(t, dir)

	runID := freshLease(t)

	record(map[string]string{"event": "ready", "stand_in": serving.tokens, "run_id": runID})
	writeControlFile(t, dir, "ready", []byte(serving.tokens+"\n"+runID+"\n"))

	done := map[string]bool{}

	var login *loginBridge

	defer func() {
		if login != nil {
			login.close()
		}
	}()

	for {
		// STOP WHILE THE CLEANUPS CAN STILL RUN: a test that reaches its deadline panics and
		// runs none, which would leave the guests, the shaping and the home's key behind.
		if d, ok := t.Deadline(); ok && time.Until(d) < 10*time.Minute {
			record(map[string]string{"event": "stopped before the test's deadline"})

			return
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read the control directory: %v", err)
		}

		var pending []string

		for _, e := range entries {
			n := e.Name()
			// A NUMBER ALREADY SERVED is taken too, to be recorded as refused and removed,
			// never answered, so the answer its first request was given stays as it was.
			if requestName.MatchString(n) {
				pending = append(pending, n)
			}
		}

		sort.Strings(pending)

		if len(pending) == 0 {
			time.Sleep(time.Second)

			continue
		}

		name := pending[0]

		// THE REQUEST IS CLAIMED BY A RENAME BEFORE IT IS READ, so the file read and the file
		// then removed are one, whatever is published at its name meanwhile.
		claimed := filepath.Join(dir, claimedRequest(name))
		if err := os.Rename(filepath.Join(dir, name), claimed); err != nil {
			t.Fatalf("claim %s: %v", name, err)
		}

		raw, err := os.ReadFile(claimed)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		if err := os.Remove(claimed); err != nil {
			t.Fatalf("remove %s once read: %v", name, err)
		}

		// ANOTHER RUN'S REQUEST IS DROPPED, NOT ANSWERED: its run id is read before anything
		// else of it is judged, so it takes neither this run's number nor its answer's name.
		var head struct {
			RunID string `json:"run_id"`
		}

		if err := json.Unmarshal(raw, &head); err != nil {
			record(map[string]string{"event": "refused", "request": name, "why": "it does not parse"})

			continue
		}

		if head.RunID != runID {
			record(map[string]string{"event": "refused", "request": name, "why": "no run id of this run's"})

			continue
		}

		// A NUMBER IS USED ONCE A RUN: one published again is recorded and never answered, so
		// the answer its first request was given stays as it was.
		if done[name] {
			record(map[string]string{"event": "refused", "request": name, "why": "its number was served already"})

			continue
		}

		done[name] = true

		var req agentHomeRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			answer(t, dir, name, record, map[string]any{"error": "the request does not parse: " + err.Error()})

			continue
		}

		if req.StandIn == "" {
			req.StandIn = req.Tokens
		}

		switch {
		case req.Stop:
			answer(t, dir, name, record, map[string]any{"stopped": true})

			return
		case req.Run != nil:
			// NO REQUEST RUNS PAST THE CLEANUPS' MARGIN: one that outran the test's deadline
			// would end it with no cleanup run at all.
			limit := time.Duration(max(req.Run.TimeoutS, 10)) * time.Second
			if d, ok := t.Deadline(); ok {
				limit = min(limit, time.Until(d)-10*time.Minute-15*time.Second)
			}

			if limit <= 0 {
				answer(t, dir, name, record, map[string]any{"error": "no time is left before the test's deadline"})

				continue
			}

			answer(t, dir, name, record, runInGuests(t.Context(), guests, req.Run.Guest, req.Run.Script, limit))
		case req.Shape != nil:
			result := map[string]any{}

			for _, g := range guests {
				if err := shape(t.Context(), g, cluster, req.Shape.RTTMillis, req.Shape.LossPct, req.Shape.Cut); err != nil {
					result["error_"+g.name] = err.Error()
				}
			}

			result["shape"] = req.Shape
			result["at_unix_ms"] = time.Now().UnixMilli()
			answer(t, dir, name, record, result)
		case req.Login != nil && *req.Login:
			if login == nil {
				l, err := lendTerminal(t, p, guests["a"].instance)
				if err != nil {
					answer(t, dir, name, record, map[string]any{"error": err.Error()})

					continue
				}

				login = l
			}

			answer(t, dir, name, record, map[string]any{"login": "lent"})
		case req.Login != nil:
			if login != nil {
				login.close()
				login = nil
			}

			answer(t, dir, name, record, map[string]any{"login": "taken back"})
		case req.StandIn == "reset":
			answer(t, dir, name, record, map[string]any{"seed": tokens.reset()})
		case req.StandIn == "counts":
			refreshes, logouts := tokens.counts()
			answer(t, dir, name, record, map[string]any{"refreshes": refreshes, "logouts": logouts})
		default:
			answer(t, dir, name, record, map[string]any{"error": "an empty request"})
		}
	}
}

// runInGuests runs a script in one guest or both at once.
func runInGuests(ctx context.Context, guests map[string]*agentHomeGuest, which, script string,
	limit time.Duration,
) map[string]any {
	names := []string{which}
	if which == "both" {
		names = []string{"a", "b"}
	}

	result := map[string]any{"started_unix_ms": time.Now().UnixMilli()}

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for _, n := range names {
		g, ok := guests[n]
		if !ok {
			return map[string]any{"error": "no guest " + n}
		}

		wg.Go(func() {
			res := g.shell.run(ctx, script, limit)

			mu.Lock()
			result[n] = map[string]any{"exit": res.exit, "output": res.output, "probe": probeLines(res.output)}
			mu.Unlock()
		})
	}

	wg.Wait()

	return result
}

func answer(t *testing.T, dir, name string, record func(any), v map[string]any) {
	t.Helper()

	v["request"] = name
	record(v)

	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("encode an answer: %v", err)
	}

	b = redactSecrets(b)

	writeControlFile(t, dir, strings.TrimSuffix(name, ".json")+".result.json", b)
}

// clearControl removes an earlier run's requests, answers and ready marker, AS THE RUN BEGINS,
// before the minutes of its setup: nothing of an earlier run is then read as this one's, and
// no request is replayed. A directory that cannot be cleared is refused, not half-trusted.
func clearControl(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the control directory: %v", err)
	}

	for _, e := range entries {
		if n := e.Name(); requestName.MatchString(n) || resultName.MatchString(n) || n == "ready" ||
			controlTemp.MatchString(n) {
			if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("clear %s from the control directory: %v", n, err)
			}
		}
	}
}

// writeControlFile publishes a file in the control directory whole: written beside its name
// and renamed onto it, so a reader polling for it never reads half of one.
func writeControlFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()

	// A FRESH FILE, made exclusively: a temporary name left from before is never written
	// through, nor its mode kept.
	f, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		t.Fatalf("write %s: %v", name, err)
	}

	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, name))
	}

	if err != nil {
		_ = os.Remove(f.Name()) // the write already failed, and says so

		t.Fatalf("publish %s: %v", name, err)
	}
}

// ---- lending guest A's terminal to the owner ----

// loginBridge carries one terminal session of guest A, frame for frame, to whoever connects
// to the login socket: the owner's own terminal, through TestAgentHomeLoginClient. Nothing
// here reads what passes.
type loginBridge struct {
	ln     net.Listener
	wg     sync.WaitGroup
	cancel context.CancelFunc

	mu     sync.Mutex
	conns  []io.Closer
	closed bool
}

func lendTerminal(t *testing.T, p *firecracker.Provider, instance string) (*loginBridge, error) {
	t.Helper()

	path := os.Getenv("BILLET_AGENTHOME_LOGIN_SOCKET")
	uid, err := strconv.Atoi(os.Getenv("BILLET_AGENTHOME_LOGIN_UID"))

	if path == "" || path != filepath.Clean(path) || err != nil {
		return nil, errors.New("BILLET_AGENTHOME_LOGIN_SOCKET (canonical) and BILLET_AGENTHOME_LOGIN_UID name the owner's socket")
	}

	// A DIRECTORY ONLY ROOT WRITES, so nothing at the socket's path is anyone else's link.
	if err := onlyRootWrites(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("the login socket's directory: %w", err)
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("clear the login socket's path: %w", err)
	}

	// 0600 FROM ITS CREATION, by the umask, so no one connects before it is the owner's.
	old := syscall.Umask(0o177)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	syscall.Umask(old)

	if err != nil {
		return nil, fmt.Errorf("listen for the owner: %w", err)
	}

	if err := os.Lchown(path, uid, -1); err != nil {
		_ = ln.Close()

		return nil, fmt.Errorf("give the socket to the owner: %w", err)
	}

	// A CONTEXT OF THE BRIDGE'S OWN, cancelled first when it is taken back, so a session being
	// opened at that moment ends rather than outliving the close.
	ctx, cancel := context.WithCancel(t.Context())
	b := &loginBridge{ln: ln, cancel: cancel}

	b.wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			// THE OWNER AND NO ONE ELSE, by the kernel's record of who connected: root reaches
			// any socket, and the terminal is a root shell in a guest that holds the sign-in.
			if uc, ok := conn.(*net.UnixConn); !ok {
				_ = conn.Close()

				continue
			} else if peer, err := peercred.UID(uc); err != nil || peer != uid {
				_ = conn.Close()

				continue
			}

			stream, err := openGuestTerminal(ctx, p, instance)
			if err != nil {
				_ = conn.Close()

				continue
			}

			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				_ = stream.Close()
				_ = conn.Close()

				return
			}

			b.conns = append(b.conns, conn, stream)
			b.mu.Unlock()

			// THE AGENTS' HOMES, so what the owner signs in to is the shared home.
			if err := relay.WriteFrame(stream, relay.KindData, []byte(
				"exec env CLAUDE_CONFIG_DIR=/home/runner/agenthome/claude CODEX_HOME=/home/runner/agenthome/codex "+
					"PATH=/usr/local/bin:/usr/bin:/bin bash -l\n")); err != nil {
				// A TERMINAL NOT IN THE SHARED HOME is no place to sign in.
				_ = stream.Close()
				_ = conn.Close()

				continue
			}

			b.wg.Go(func() { relay.Bridge(ctx, conn, stream) })
		}
	})

	return b, nil
}

// close stops lending: the listener and every session still lent end.
func (b *loginBridge) close() {
	b.cancel()
	_ = b.ln.Close()

	b.mu.Lock()
	b.closed = true
	for _, c := range b.conns {
		_ = c.Close()
	}
	b.mu.Unlock()

	b.wg.Wait()
}

// A PATH THAT IS NOT CANONICAL IS REFUSED before anything of it is judged, since the walk
// judges the path as written and the kernel resolves it through links.
func TestAgentHomeCustodyRefusesAPathNotCanonical(t *testing.T) {
	t.Parallel()

	for _, p := range []string{"/tmp/../etc", "/etc/", "/etc//ssl", "etc"} {
		if err := onlyRootWrites(p); err == nil || !strings.Contains(err.Error(), "canonical") {
			t.Errorf("%q: %v, want a refusal for not being canonical", p, err)
		}
	}
}
