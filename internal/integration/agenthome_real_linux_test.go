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
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestattach"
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
func TestRealAgentHomeFromTwoGuests(t *testing.T) {
	control := os.Getenv("BILLET_AGENTHOME_CONTROL")
	if control == "" {
		t.Skip("BILLET_AGENTHOME_CONTROL is unset; this measures one agent home from two real guests and is opt-in")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the jailer chroots, makes a device node and attaches a tap")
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

	out, err := os.OpenFile(results, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("open the results file: %v", err)
	}
	defer out.Close()

	record := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encode a result: %v", err)
		}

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
	// a fresh one is a new, empty home.
	deployment := os.Getenv("BILLET_AGENTHOME_DEPLOYMENT")
	if deployment == "" {
		deployment = strings.Repeat("0", 16) + strings.Repeat("b", 6) + time.Now().UTC().Format("0601021504")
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

	home, err := homes.Ensure(t.Context(), owner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	t.Cleanup(func() {
		if err := homes.Revoke(context.WithoutCancel(t.Context()), owner); err != nil {
			t.Errorf("Revoke: %v", err)
		}
	})

	doc, err := home.Document()
	if err != nil {
		t.Fatalf("render the home: %v", err)
	}

	tokens := newStandInTokens()
	serving := serveAgentHomeHost(t, hostAddr, doc, tokens)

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

		guests[g] = &agentHomeGuest{name: g, instance: name, tap: tap, ifb: "l9ab-ifb-" + g}
		guests[g].shell = openGuestShell(t, p, name)
		record(map[string]string{"event": "launched", "guest": g, "tap": tap})
	}

	t.Cleanup(func() {
		for _, g := range guests {
			unshape(context.WithoutCancel(t.Context()), g)
		}
	})

	// THE HOME, MOUNTED IN EACH GUEST by billet's own command, owned by the account the
	// agents run as.
	for _, g := range []string{"a", "b"} {
		res := guests[g].shell.run(t.Context(), mountHomeScript(serving), 3*time.Minute)
		record(map[string]any{"event": "mounted", "guest": g, "exit": res.exit, "output": res.output})

		if res.exit != 0 {
			t.Fatalf("guest %s could not mount its home (status %d); the results file has its output", g, res.exit)
		}
	}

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

	shell := openGuestShell(t, p, name)

	for _, target := range refused {
		host, port, _ := strings.Cut(target, ":")
		res := shell.run(t.Context(), "timeout 5 bash -c 'exec 3<>/dev/tcp/"+host+"/"+port+"'", time.Minute)

		t.Logf("MEASURED: a guest on %s connecting to %s: status %d", bridge, target, res.exit)

		if res.exit == 0 {
			t.Errorf("a guest on %s reached %s, which its guard refuses", bridge, target)
		}
	}

	res := shell.run(t.Context(), "curl -sS -o /dev/null -w '%{http_code}' --max-time 20 https://www.google.com/generate_204",
		2*time.Minute)

	t.Logf("MEASURED: a guest on %s fetching a public address: status %d", bridge, res.exit)

	if res.exit != 0 {
		t.Errorf("a guest on %s no longer reaches the internet", bridge)
	}
}

// agentHomeGuest is one guest: its terminal, its tap and the ifb its return path is shaped on.
type agentHomeGuest struct {
	name     string
	instance string
	tap      string
	ifb      string
	shell    *guestShell
}

// agentHomeServing is where the guests reach the host's stand-ins.
type agentHomeServing struct {
	metadata string
	tokens   string
}

// serveAgentHomeHost serves, on the session bridge only, the metadata service's answer for
// the home (as `billet guest home mount --metadata-url` reads it) and the stand-in token
// endpoint.
func serveAgentHomeHost(t *testing.T, addr, doc string, tokens *standInTokens) agentHomeServing {
	t.Helper()

	meta := http.NewServeMux()
	meta.HandleFunc("PUT /latest/api/token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "agenthome-session")
	})
	meta.HandleFunc("GET /latest/meta-data/billet/"+agentauth.MetadataHome, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Metadata-Token") != "agenthome-session" {
			http.Error(w, "no session", http.StatusUnauthorized)

			return
		}

		_, _ = io.WriteString(w, doc)
	})

	// FIXED PORTS, so the session network's input rules can admit these two and nothing
	// else of the host's.
	listen := func(h http.Handler, port string) string {
		ln, err := net.Listen("tcp", net.JoinHostPort(addr, port))
		if err != nil {
			t.Fatalf("listen on the session bridge: %v", err)
		}

		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()

		t.Cleanup(func() { _ = srv.Close() })

		return "http://" + ln.Addr().String()
	}

	return agentHomeServing{metadata: listen(meta, "7155"), tokens: listen(tokens, "7156")}
}

// mountHomeScript is what a guest runs, as root, to mount the home where the agents keep
// their configuration and give it to the runner account.
func mountHomeScript(s agentHomeServing) string {
	return strings.Join([]string{
		"set -e",
		"install -d -m 0700 -o runner -g runner /home/runner/agenthome",
		"/usr/libexec/billet/billet guest home mount --target /home/runner/agenthome --metadata-url " + s.metadata +
			" --owner $(id -u runner):$(id -g runner)",
		"install -d -m 0700 -o runner -g runner /home/runner/agenthome/claude /home/runner/agenthome/codex",
		"findmnt -no FSTYPE,OPTIONS /home/runner/agenthome | sed 's/secret=[^,]*/secret=<hidden>/'",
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
	s.buf.Reset()
	s.mu.Unlock()

	// THE GUEST KILLS THE SCRIPT AT limit, and this waits a little past it for the marker
	// that says so, so a script that hung still ends with its status and frees the shell.
	if err := relay.WriteFrame(s.stream, relay.KindData,
		[]byte(scriptCommand(script, tag, int(limit/time.Second)))); err != nil {
		return shellResult{exit: -1, output: "the terminal refused the script: " + err.Error()}
	}

	deadline := time.NewTimer(limit + 15*time.Second)
	defer deadline.Stop()

	for {
		s.mu.Lock()
		text, ended := s.buf.String(), s.ended
		s.mu.Unlock()

		if body, status, ok := parseMarker(text, tag); ok {
			return shellResult{exit: status, output: body}
		}

		if ended {
			return shellResult{exit: -1, output: text}
		}

		select {
		case <-s.signal:
		case <-deadline.C:
			return shellResult{exit: -1, output: text}
		case <-ctx.Done():
			return shellResult{exit: -1, output: text}
		}
	}
}

// ---- the path to the cluster ----

// shape applies a shaping to a guest, removing any earlier one first.
func shape(ctx context.Context, g *agentHomeGuest, cluster string, rttMillis int, lossPct float64, cut bool) error {
	unshape(ctx, g)

	if rttMillis == 0 && lossPct == 0 && !cut {
		return nil
	}

	for _, c := range shapeCommands(g.tap, g.ifb, cluster, rttMillis, lossPct, cut) {
		if out, err := exec.CommandContext(ctx, c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(c, " "), err, strings.TrimSpace(string(out)))
		}
	}

	return nil
}

// unshape removes a guest's shaping and its ifb, by their names, whatever is left of them.
func unshape(ctx context.Context, g *agentHomeGuest) {
	for _, c := range [][]string{
		{"tc", "qdisc", "del", "dev", g.tap, "root"},
		{"tc", "qdisc", "del", "dev", g.tap, "ingress"},
		{"ip", "link", "del", g.ifb},
	} {
		_ = exec.CommandContext(ctx, c[0], c[1:]...).Run()
	}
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
	Login  *bool  `json:"login,omitempty"`
	Tokens string `json:"tokens,omitempty"`
	Stop   bool   `json:"stop,omitempty"`
}

// serveControl answers the control directory's requests in order of their names (NNN.json),
// writing each answer beside it (NNN.result.json) and to the results file, until a request
// says stop.
func serveControl(t *testing.T, dir string, guests map[string]*agentHomeGuest, serving agentHomeServing,
	tokens *standInTokens, cluster string, record func(any), p *firecracker.Provider,
) {
	t.Helper()

	// A REQUEST LEFT FROM AN EARLIER RUN IS NEVER REPLAYED: only names this run has not
	// answered before are taken, so a directory holding an earlier run's requests starts
	// with every one of them done.
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if n := e.Name(); strings.HasSuffix(n, ".json") && !strings.HasSuffix(n, ".result.json") {
				_ = os.Remove(filepath.Join(dir, n))
			}
		}
	}

	record(map[string]string{"event": "ready", "tokens": serving.tokens})

	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte(serving.tokens+"\n"), 0o600); err != nil {
		t.Fatalf("say ready: %v", err)
	}

	done := map[string]bool{}

	var login *loginBridge

	defer func() {
		if login != nil {
			login.close()
		}
	}()

	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read the control directory: %v", err)
		}

		var pending []string

		for _, e := range entries {
			n := e.Name()
			if strings.HasSuffix(n, ".json") && !strings.HasSuffix(n, ".result.json") && !done[n] {
				pending = append(pending, n)
			}
		}

		sort.Strings(pending)

		if len(pending) == 0 {
			time.Sleep(time.Second)

			continue
		}

		name := pending[0]
		done[name] = true

		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		var req agentHomeRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			answer(t, dir, name, record, map[string]any{"error": "the request does not parse: " + err.Error()})

			continue
		}

		switch {
		case req.Stop:
			answer(t, dir, name, record, map[string]any{"stopped": true})

			return
		case req.Run != nil:
			answer(t, dir, name, record, runInGuests(t.Context(), guests, req.Run.Guest, req.Run.Script,
				time.Duration(max(req.Run.TimeoutS, 10))*time.Second))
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
		case req.Tokens == "reset":
			answer(t, dir, name, record, map[string]any{"refresh_token": tokens.reset()})
		case req.Tokens == "counts":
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

	if err := os.WriteFile(filepath.Join(dir, strings.TrimSuffix(name, ".json")+".result.json"), b, 0o600); err != nil {
		t.Fatalf("write an answer: %v", err)
	}
}

// ---- lending guest A's terminal to the owner ----

// loginBridge carries one terminal session of guest A, frame for frame, to whoever connects
// to the login socket: the owner's own terminal, through TestAgentHomeLoginClient. Nothing
// here reads what passes.
type loginBridge struct {
	ln net.Listener
	wg sync.WaitGroup

	mu    sync.Mutex
	conns []io.Closer
}

func lendTerminal(t *testing.T, p *firecracker.Provider, instance string) (*loginBridge, error) {
	path := os.Getenv("BILLET_AGENTHOME_LOGIN_SOCKET")
	uid, err := strconv.Atoi(os.Getenv("BILLET_AGENTHOME_LOGIN_UID"))

	if path == "" || err != nil {
		return nil, errors.New("BILLET_AGENTHOME_LOGIN_SOCKET and BILLET_AGENTHOME_LOGIN_UID name the owner's socket")
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("clear the login socket's path: %w", err)
	}

	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen for the owner: %w", err)
	}

	// 0600 BEFORE THE OWNER IS GIVEN IT, so nobody else connects in between.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()

		return nil, fmt.Errorf("close the socket to everyone else: %w", err)
	}

	if err := os.Chown(path, uid, -1); err != nil {
		_ = ln.Close()

		return nil, fmt.Errorf("give the socket to the owner: %w", err)
	}

	b := &loginBridge{ln: ln}
	ctx := t.Context()

	b.wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			stream, err := openGuestTerminal(ctx, p, instance)
			if err != nil {
				_ = conn.Close()

				continue
			}

			b.mu.Lock()
			b.conns = append(b.conns, conn, stream)
			b.mu.Unlock()

			// THE AGENTS' HOMES, so what the owner signs in to is the shared home.
			_ = relay.WriteFrame(stream, relay.KindData, []byte(
				"exec env CLAUDE_CONFIG_DIR=/home/runner/agenthome/claude CODEX_HOME=/home/runner/agenthome/codex "+
					"PATH=/usr/local/bin:/usr/bin:/bin bash -l\n"))

			b.wg.Go(func() { relay.Bridge(ctx, conn, stream) })
		}
	})

	return b, nil
}

// close stops lending: the listener and every session still lent end.
func (b *loginBridge) close() {
	_ = b.ln.Close()

	b.mu.Lock()
	for _, c := range b.conns {
		_ = c.Close()
	}
	b.mu.Unlock()

	b.wg.Wait()
}
