package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/usage/flows"
	"github.com/junioryono/billet/internal/workspacenet"
)

// A WORKSPACE IS A FORK IN A NETWORK NAMESPACE OF ITS OWN (ADR-017, #510).
//
// A restored guest keeps its golden's MAC and address, so forks on one bridge would
// collide. Each runs instead in a namespace the node makes for it, the guest's tap
// inside carrying the golden's gateway, a veth joining it to the host, and the
// namespace's traffic leaving under the address of its end of the veth. What the
// guest may reach, what may reach it and what keeps its address are workspacenet's
// and egress's; what is here is the order they are made in and unmade, which is the
// safety content:
//
//   - nothing is made until the host's rules around every workspace are proved in
//     force, the golden's network is known and the list can be applied;
//   - the namespace is held by the node until the VMM joins it, so a node that dies
//     first leaves nothing, and is gone once the VMM is and the node lets go;
//   - the guest's list is on the host's end of the veth before the tap exists, and the
//     namespace's rules are proved in force before the VMM starts;
//   - teardown deletes the host's end of a veth only when the kernel's alias on it
//     names this microVM, and keeps the device index claimed otherwise.

// nsenterBinary runs a command in a workspace's namespace, from util-linux, which
// every distribution billet targets installs and the preflight checks.
const nsenterBinary = "nsenter"

// workspaceRecord is a workspace's network, recorded with its resources before any of
// it is made, so a teardown after a crash knows what there is to find.
type workspaceRecord struct {
	// Link is the host's end of the veth, and HostAddr and NamespaceAddr its two ends'
	// addresses, written address/length.
	Link          string `json:"link"`
	HostAddr      string `json:"host_addr"`
	NamespaceAddr string `json:"namespace_addr"`
	// Address, MAC, Gateway and GatewayMAC are the golden's network, which the guest
	// resumes holding (goldenNetwork).
	Address    string `json:"address"`
	MAC        string `json:"mac"`
	Gateway    string `json:"gateway"`
	GatewayMAC string `json:"gateway_mac"`
	// PreviewPorts are the ports a connection the node opens may reach.
	PreviewPorts []uint16 `json:"preview_ports,omitempty"`
	// WorkspaceID and Repository are whose VMM this is, recorded by the host as it
	// starts it (#1001): a repository token is given only to the jail recorded for the
	// workspace and the repository it names. Empty on a record from before them, which
	// is given none.
	WorkspaceID string `json:"workspace_id,omitempty"`
	Repository  string `json:"repository,omitempty"`
	// OwnerID is the owner's GitHub id, recorded by the host as it starts the VMM (#1150):
	// every view of its checkout is stamped with it, and a fork is given only a view whose
	// stamp is its own owner's. Zero on a record from before it, of which no view is taken.
	OwnerID int64 `json:"owner_id,omitempty"`
	// Home says the guest mounts an nfs home on its gateway, which its namespace admits
	// once the fork is released (workspacenet.Binding.Home), and the node's tunnel serves
	// there (#1178). Recorded by the launch that carries one, since a recovery reads the
	// record alone.
	Home bool `json:"home,omitempty"`
}

// workspaceNetwork is a workspace record parsed: what is rendered into commands and
// rules, every field proved to be what its name says.
type workspaceNetwork struct {
	link        workspacenet.Link
	lease       workspacenet.Lease
	gatewayMAC  net.HardwareAddr
	previews    provider.WorkspaceSpec
	bindingFor  func(tap string) workspacenet.Binding
	description string
	// home is the record's Home.
	home bool
}

// parse proves a workspace record names a network billet can make, refusing a field it
// cannot read rather than making part of one.
func (r workspaceRecord) parse() (workspaceNetwork, error) {
	hostAddr, hostErr := netip.ParsePrefix(r.HostAddr)
	nsAddr, nsErr := netip.ParsePrefix(r.NamespaceAddr)
	address, addrErr := netip.ParseAddr(r.Address)
	mac, macErr := net.ParseMAC(r.MAC)
	gateway, gwErr := netip.ParsePrefix(r.Gateway)
	gatewayMAC, gwMACErr := net.ParseMAC(r.GatewayMAC)

	if err := errors.Join(hostErr, nsErr, addrErr, macErr, gwErr, gwMACErr); err != nil {
		return workspaceNetwork{}, fmt.Errorf("firecracker: a workspace's network record does not read: %w", err)
	}

	index, err := workspacenet.LinkIndex(r.Link)
	if err != nil {
		return workspaceNetwork{}, err
	}

	if len(gatewayMAC) != 6 {
		return workspaceNetwork{}, fmt.Errorf("firecracker: %s is not an Ethernet address", r.GatewayMAC)
	}

	previews := provider.WorkspaceSpec{PreviewPorts: slices.Clone(r.PreviewPorts)}
	if err := previews.CheckPreviewPorts(); err != nil {
		return workspaceNetwork{}, fmt.Errorf("firecracker: %w", err)
	}

	lease := workspacenet.Lease{MAC: mac, Address: address, Gateway: gateway, Duration: workspacenet.DefaultLeaseTime}
	if err := lease.Check(); err != nil {
		return workspaceNetwork{}, err
	}

	n := workspaceNetwork{
		link: workspacenet.Link{
			Host: r.Link, Pending: workspacenet.PendingPrefix + strconv.Itoa(index), HostAddr: hostAddr,
			NamespaceAddr: nsAddr,
		},
		lease:       lease,
		gatewayMAC:  gatewayMAC,
		previews:    previews,
		description: fmt.Sprintf("%s (%s) behind %s", address, mac, r.Link),
		home:        r.Home,
	}
	n.bindingFor = func(tap string) workspacenet.Binding {
		return workspacenet.Binding{
			Guest: tap, Gateway: gateway, Resolver: hostAddr.Addr(), PreviewPorts: previews.PreviewPorts,
			Home: r.Home,
		}
	}

	return n, nil
}

// errNotWorkspaceGolden marks a golden a workspace cannot be restored from: one whose
// capture recorded no network.
var errNotWorkspaceGolden = errors.New("the golden records no network, so no workspace can resume it")

// checkWorkspace refuses a workspace this node cannot run, before anything is claimed:
// only a restore of a golden whose network was recorded, on a trusted tier, with a
// list, on a node given a range for its veths, whose host rules are proved in force.
func (p *Provider) checkWorkspace(ctx context.Context, spec provider.Spec, snapshot string, golden compatibility,
) (goldenNetwork, error) {
	switch {
	case snapshot == "":
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a workspace, which is a restore of a golden, "+
			"never a cold boot", spec.Name)
	case spec.Trust != provider.TrustTrusted:
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a workspace on a %s tier, and a workspace runs "+
			"only where it is trusted", spec.Name, spec.Trust)
	case spec.Workload != provider.WorkloadBrowser && !spec.Egress.Listed():
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a workspace with no network allowlist, and a "+
			"workspace's egress is always a list", spec.Name)
	case spec.Workload == provider.WorkloadBrowser && spec.Egress == nil:
		// A BROWSER SESSION'S EGRESS IS WATCHED, never unnamed: open is egress.Observe,
		// said on purpose (provider.CheckBrowser refuses a list). Its namespace refuses
		// every internal range (workspacenet).
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a browser session with no network policy", spec.Name)
	case !p.pool.IsValid():
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a workspace, and this node has no "+
			"node.firecracker.workspace_network to give its veth an address in", spec.Name)
	case golden.Network == nil:
		return goldenNetwork{}, fmt.Errorf("firecracker: %w: %s", errNotWorkspaceGolden, snapshot)
	}

	if err := spec.Workspace.CheckPreviewPorts(); err != nil {
		return goldenNetwork{}, fmt.Errorf("firecracker: %s: %w", spec.Name, err)
	}

	if err := p.checkGoldenNetwork(*golden.Network); err != nil {
		return goldenNetwork{}, fmt.Errorf("firecracker: %w: %s: %w", errNotWorkspaceGolden, snapshot, err)
	}

	// AT EVERY RESTORE, since a route an overlay adds after the node started shadows a
	// range as surely as one it had then.
	if err := p.checkPoolRoutes(ctx); err != nil {
		return goldenNetwork{}, err
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return goldenNetwork{}, fmt.Errorf("firecracker: %s is a workspace, and the host's rules around "+
			"workspaces are not in force: %w", spec.Name, err)
	}

	return *golden.Network, nil
}

// checkGoldenNetwork refuses a golden's network a namespace on this node could not
// recreate, before anything is claimed: one that does not read as a lease, a gateway
// whose subnet leaves no room for a guest, and a subnet that overlaps this node's
// workspace range, where a veth's address would be inside the guest's own subnet and
// its resolver and routes would break (a golden captured on a node whose bridge has
// another subnet, or after this one's changed).
func (p *Provider) checkGoldenNetwork(network goldenNetwork) error {
	link, err := workspacenet.LinkFor(p.pool, 0)
	if err != nil {
		return err
	}

	n, err := (workspaceRecord{
		Link: link.Host, HostAddr: link.HostAddr.String(), NamespaceAddr: link.NamespaceAddr.String(),
		Address: network.Address, MAC: network.MAC, Gateway: network.Gateway, GatewayMAC: network.GatewayMAC,
	}).parse()
	if err != nil {
		return err
	}

	if err := n.bindingFor(tapPrefix + "0").Check(); err != nil {
		return err
	}

	if gateway := n.lease.Gateway.Masked(); gateway.Overlaps(p.pool) {
		return fmt.Errorf("its subnet %s overlaps node.firecracker.workspace_network %s", gateway, p.pool)
	}

	return nil
}

// workspaceRecordFor is the network a workspace will have, from the tap index it was
// given and the golden's network.
func (p *Provider) workspaceRecordFor(res resources, network goldenNetwork, spec provider.Spec,
) (workspaceRecord, error) {
	index, err := tapIndex(res.Tap)
	if err != nil {
		return workspaceRecord{}, fmt.Errorf("firecracker: the tap of %s: %w", spec.Name, err)
	}

	link, err := workspacenet.LinkFor(p.pool, index)
	if err != nil {
		return workspaceRecord{}, err
	}

	rec := workspaceRecord{
		Link: link.Host, HostAddr: link.HostAddr.String(), NamespaceAddr: link.NamespaceAddr.String(),
		Address: network.Address, MAC: network.MAC, Gateway: network.Gateway, GatewayMAC: network.GatewayMAC,
		PreviewPorts: slices.Clone(spec.Workspace.PreviewPorts),
		WorkspaceID:  spec.Workspace.WorkspaceID, Repository: spec.Workspace.Repository,
		OwnerID: spec.Workspace.OwnerID,
		Home: spec.Workspace.Deliveries.Home != nil &&
			spec.Workspace.Deliveries.Home.Kind == agentauth.HomeKindNFS,
	}

	// PARSED BEFORE IT IS RECORDED, so nothing is written that a teardown or a restart
	// could not read back.
	if _, err := rec.parse(); err != nil {
		return workspaceRecord{}, err
	}

	return rec, nil
}

// guestNetworks are the subnets of this node's bridges, where its other guests are, which
// no packet from a workspace enters. A bridge whose address cannot be read is
// could-not-tell, and refuses the host's rules rather than leave its guests out.
func (p *Provider) guestNetworks() ([]netip.Prefix, error) {
	var nets []netip.Prefix

	for _, bridge := range []string{p.cfg.Bridge, p.cfg.UntrustedBridge} {
		if bridge == "" {
			continue
		}

		addr, err := p.bridgeAddress(bridge)
		if err != nil {
			return nil, fmt.Errorf("firecracker: could not tell which guests %s carries, to keep workspaces from "+
				"them: %w", bridge, err)
		}

		nets = append(nets, addr.Masked())
	}

	return nets, nil
}

// ensureHostRules puts the host's rules around every workspace in place and proves them in
// force, refusing if it cannot.
//
// APPLIED EVERY TIME, NEVER ONLY WHEN THE COUNT IS SHORT: the proof counts rules and does
// not read them, so a masquerade still naming a range the node was configured with before
// counts as whole. The script flushes each chain and adds its rules in one transaction,
// so applying it again leaves no moment without them.
//
// ITS ERROR NAMES NO OWN ADDRESS (#1437): the script refuses the node's own public addresses,
// nft quotes a line it refuses, and the error reaches a log and a launch's answer.
func (p *Provider) ensureHostRules(ctx context.Context) error {
	err := p.writeHostRules(ctx)
	if err != nil && p.egress != nil {
		err = p.egress.ScrubOwnAddress(err)
	}

	return err
}

func (p *Provider) writeHostRules(ctx context.Context) error {
	// THE NAMESPACE'S, so only while this node holds its exclusion (#1197): every caller,
	// a launch's and a recovery's, is refused rather than rewrite another node's.
	if err := p.ownedElsewhere(); err != nil {
		return fmt.Errorf("firecracker: the host's rules around workspaces are this network namespace's, and this "+
			"node does not hold it: %w", err)
	}

	guests, err := p.guestNetworks()
	if err != nil {
		return err
	}

	// THE GUARD'S STORAGE NETWORK, which the role's guard keeps every veth from but by its
	// own mark, in the transaction that writes the network, so it is never narrower than
	// what a running workspace could reach. A guard that does not prove it, or cannot be
	// read, refuses the host's rules, and those already in force stay as they are.
	//
	// AND THE HOST'S NETWORKS, read at every launch, restore and sweep (#1320): refused here
	// beside the internal ranges, so a workspace whose own chain is gone still reaches none of
	// its host's neighbours. Ones that cannot be read refuse the host's rules, as the guard does.
	var (
		onLink    []netip.Prefix
		onLinkErr error
	)

	if p.egress != nil {
		if err := p.egress.CheckWorkspaceStorage(ctx); err != nil {
			return fmt.Errorf("firecracker: could not tell that the host's guard keeps workspaces off its "+
				"storage network: %w", err)
		}

		if onLink, onLinkErr = p.egress.OnLink(); onLinkErr != nil {
			onLinkErr = fmt.Errorf("firecracker: could not tell which networks this host is on, to keep "+
				"workspaces off them: %w", onLinkErr)
		}
	}

	script, err := workspacenet.HostScript(workspacenet.HostRules{
		Pool: p.pool, StorageMark: egress.StorageMark, GuestNets: guests, OnLink: onLink,
	})
	if err != nil {
		return err
	}

	// NETWORKS THAT CANNOT BE READ REFUSE THE HOST'S RULES, never write them from a guess: rules
	// proved in force stay as they are, and rules that are gone come back without the host's
	// networks, which refuse every other guest, the internal ranges and the host itself, and
	// are written whole again once the networks read. Either way the caller is refused.
	if onLinkErr != nil {
		if p.hostRulesHold(ctx, script) == nil {
			return onLinkErr
		}

		if err := p.applyRules(ctx, filepath.Join(p.cfg.ChrootBase, ".billet-workspace-"), script, nil); err != nil {
			return errors.Join(onLinkErr, err)
		}

		return onLinkErr
	}

	if err := p.applyRules(ctx, filepath.Join(p.cfg.ChrootBase, ".billet-workspace-"), script, nil); err != nil {
		return err
	}

	return p.hostRulesHold(ctx, script)
}

// hostRulesHold says whether the host's tables hold every rule script makes.
func (p *Provider) hostRulesHold(ctx context.Context, script string) error {
	listed := workspacenet.RuleCounts{}

	for _, table := range workspacenet.HostTables() {
		family, name, _ := strings.Cut(table, " ")

		out, err := p.run(ctx, nftBinary, []string{"-j", "list", "table", family, name})
		if err != nil {
			return fmt.Errorf("firecracker: list the host's table %s: %w", table, err)
		}

		counts, err := workspacenet.ListedRules(out)
		if err != nil {
			return err
		}

		for chain, n := range counts {
			listed[chain] += n
		}
	}

	return listed.Holds(script)
}

// nftBinary is nftables, which the host role installs for its guard.
const nftBinary = "nft"

// applyRules has nft run script from a file billet writes beside the jails, as root, in
// the namespace prefix names (nil for the host's own), and removes the file after.
func (p *Provider) applyRules(ctx context.Context, staging, script string, in []string) error {
	f, err := os.CreateTemp(filepath.Dir(staging), filepath.Base(staging)+"*.nft")
	if err != nil {
		return fmt.Errorf("firecracker: stage a ruleset: %w", err)
	}

	defer os.Remove(f.Name())

	if _, err := f.WriteString(script); err != nil {
		return errors.Join(fmt.Errorf("firecracker: stage a ruleset: %w", err), f.Close())
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("firecracker: stage a ruleset: %w", err)
	}

	bin, args := nftBinary, []string{"-f", f.Name()}
	if in != nil {
		bin, args = nsenterBinary, append(append(slices.Clone(in), nftBinary), args...)

		if _, err := p.run(ctx, bin, args); err != nil {
			return fmt.Errorf("firecracker: apply a ruleset: %w", err)
		}

		return nil
	}

	// THE HOST'S OWN TABLES ARE CHANGED HOLDING THE EGRESS EXCLUSION (#1297): the nft inherits
	// a descriptor of it, so one a killed node had started cannot commit after a successor has
	// taken the namespace; a node that does not hold it writes nothing.
	if p.egress == nil {
		return fmt.Errorf("firecracker: the host's rules are changed only by the node that owns its egress " +
			"tables, and this provider has no egress host")
	}

	held, err := p.egress.HeldExclusion()
	if err != nil {
		return fmt.Errorf("firecracker: apply the host's rules: %w", err)
	}

	if _, err := p.runHolding(ctx, bin, args, held); err != nil {
		return fmt.Errorf("firecracker: apply a ruleset: %w", err)
	}

	return nil
}

// netNamespace is what the node does with a workspace's namespace: workspacenet's
// Namespace, and a fake in the tests, which have no namespaces to make.
type netNamespace interface {
	// Path is read, and the child it is handed to run, only under the lease's lock or
	// before the namespace is registered: every Close of a registered namespace is under
	// that lock, and a path read past a Close names whatever took its descriptor's number.
	Path() string
	// Inode identifies the namespace: two handles with one inode are one namespace.
	Inode() (uint64, error)
	Dial(ctx context.Context, to netip.AddrPort) (net.Conn, error)
	ListenDHCP(ctx context.Context, device string) (net.PacketConn, error)
	// ListenHome is the listener an nfs home's tunnel serves, on gateway, bound to device.
	ListenHome(ctx context.Context, device string, gateway netip.Addr) (net.Listener, error)
	Close() error
}

// workspaceNet is what the node holds of one running workspace: its namespace and the
// DHCP it serves there.
type workspaceNet struct {
	ns   netNamespace
	stop func()
	// done is closed when its DHCP stops serving, for whatever reason.
	done chan struct{}
	// homeMu guards homeTunnel, the tunnel this process handed homeListener on the guest's
	// gateway: each is served once while it carries that listener, and closing it is its
	// attacher's.
	homeMu       sync.Mutex
	homeTunnel   provider.HomeTunnel
	homeListener net.Listener
	// ready says the workspace's guest runs in the namespace, every rule in force: only
	// then may a dial go through it. A namespace is held from the moment it exists, so a
	// failed launch's unwind can let it go in order, and holding it is no permission to
	// dial: before the tap and its rules a dial to the golden's address would leave by the
	// namespace's uplink and reach whatever holds that address elsewhere.
	ready atomic.Bool
}

// serving reports whether its DHCP is still being served.
func (w *workspaceNet) serving() bool {
	if w == nil || w.done == nil {
		return false
	}

	select {
	case <-w.done:
		return false
	default:
		return true
	}
}

func (w *workspaceNet) close() {
	if w == nil {
		return
	}

	if w.stop != nil {
		w.stop()
	}

	// A HANDLE THAT WOULD NOT CLOSE lets nothing more go, and nothing here does better.
	_ = w.ns.Close()
}

// makeWorkspaceNetwork makes a workspace's namespace and everything in it, up to the
// VMM, which the caller starts in it. It answers the namespace whenever one was made,
// a failure's included: the caller holds it for its unwind, which deletes the veth while
// the namespace is still held and then lets it go.
//
// THE ORDER IS THE SAFETY CONTENT:
//
//  1. The namespace, held by this process, so a crash before the VMM joins it takes
//     its veth and tap with it.
//  2. The veth, made inside it with the host's end placed in the host's namespace,
//     which a name already taken there refuses; then the alias that names this
//     microVM on the host's end, which is all a teardown deletes it on.
//  3. The two ends' addresses and the namespace's own settings.
//  4. The guest's list on the host's end, once it holds the address the list's
//     resolver binds to, and before the tap: no guest can send before it.
//  5. The tap, with the golden's gateway on it.
//  6. The namespace's rules, proved in force by the kernel's own listing.
//  7. The guest's DHCP, served before the guest can ask.
func (p *Provider) makeWorkspaceNetwork(ctx context.Context, j jail, spec provider.Spec, res resources,
) (*workspaceNet, error) {
	n, err := res.Workspace.parse()
	if err != nil {
		return nil, err
	}

	ns, err := p.createNS()
	if err != nil {
		return nil, err
	}

	w := &workspaceNet{ns: ns}

	if err := p.buildWorkspaceNetwork(ctx, j, spec, res, n, w); err != nil {
		return w, err
	}

	return w, nil
}

func (p *Provider) buildWorkspaceNetwork(ctx context.Context, j jail, spec provider.Spec, res resources,
	n workspaceNetwork, w *workspaceNet,
) error {
	in := []string{"--net=" + w.ns.Path(), "--"}
	host := func(args ...string) error {
		_, err := p.run(ctx, ipBinary, args)

		return err
	}
	inside := func(bin string, args ...string) error {
		_, err := p.run(ctx, nsenterBinary, append(append(slices.Clone(in), bin), args...))

		return err
	}

	link := n.link.Host

	hostNS, err := p.hostNamespace()
	if err != nil {
		return err
	}

	// THE HOST'S END GOES TO THE HOST'S NAMESPACE BY HANDLE, never by this process's pid,
	// which names its main thread's namespace (workspacenet.Current).
	//
	// UNDER ITS PENDING NAME UNTIL ITS OWNERSHIP IS ON IT, then renamed: a device under
	// the veth's name is never without billet's alias, so whatever reads the host between
	// the two (`billet check` beside a running node) never takes it for somebody else's.
	// The kernel sets no alias on a link it is making (measured, iproute2 6.1.0,
	// 2026-11-30). Until the rename the pair lives only by the namespace this process
	// holds, so a failure or a crash before it leaves nothing on the host.
	pending := n.link.Pending

	// A PAIR NOT YET UNDER ITS NAME IS DELETED FROM INSIDE THE NAMESPACE on a failure: the
	// namespace is this process's own, so its end needs no alias to be proved ours, and
	// deleting it takes the host's end with it at once, where letting the namespace go
	// leaves the host's end until the kernel's cleanup gets to it. No such device there is
	// nothing made.
	//
	// ON A CONTEXT OF ITS OWN: a cancelled launch is the usual cause, and the launch's own
	// context would refuse to run the very command that cleans up after it.
	unmake := func(cause error) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), unmakeTimeout)
		defer cancel()

		if _, err := p.run(cleanup, nsenterBinary, append(slices.Clone(in), ipBinary, "link", "del", "dev",
			workspacenet.Uplink)); err != nil && !isNoSuchDevice(err) {
			return errors.Join(cause, fmt.Errorf("firecracker: delete the veth %s of %s: %w", pending, spec.Name,
				err))
		}

		return cause
	}

	if err := inside(ipBinary, "link", "add", workspacenet.Uplink, "type", "veth", "peer", "name", pending,
		"netns", hostNS.Path()); err != nil {
		if isDeviceExists(err) {
			return fmt.Errorf("%w: %s is already a device on this host, so it is not billet's to use",
				errTapTaken, pending)
		}

		// A MAKE THAT DID NOT ANSWER may have made the pair all the same (a launch
		// cancelled with the command in flight kills ip, not what the kernel did).
		return unmake(fmt.Errorf("firecracker: make the veth %s of %s: %w", link, spec.Name, err))
	}

	if err := host("link", "set", "dev", pending, "alias", workspacenet.LinkAlias(j.id)); err != nil {
		return unmake(fmt.Errorf("firecracker: name the veth %s of %s: %w", pending, spec.Name, err))
	}

	// A RENAME ONTO A NAME SOMEBODY HOLDS IS REFUSED BY THE KERNEL, and that name is left
	// alone, as a tap's is.
	if err := host("link", "set", "dev", pending, "name", link); err != nil {
		if isDeviceExists(err) {
			return unmake(fmt.Errorf("%w: %s is already a device on this host, so it is not billet's to use",
				errTapTaken, link))
		}

		return unmake(fmt.Errorf("firecracker: name the veth %s of %s: %w", link, spec.Name, err))
	}

	steps := []struct {
		what string
		run  func() error
	}{
		{"address the host's end", func() error { return host("addr", "add", n.link.HostAddr.String(), "dev", link) }},
		{"raise the host's end", func() error { return host("link", "set", "dev", link, "up") }},
		// FORWARDING ON AND IPv6 OFF: a namespace starts with the kernel's defaults,
		// not the host's. A kernel booted without IPv6 has no keys to turn it off with,
		// which is IPv6 off already (-e), and the namespace's chains drop what they do
		// not admit whatever its family either way.
		{"turn on the namespace's forwarding", func() error {
			return inside(sysctlBinary, "-q", "-w", "net.ipv4.ip_forward=1")
		}},
		{"turn off the namespace's IPv6", func() error {
			return inside(sysctlBinary, "-q", "-e", "-w", "net.ipv6.conf.all.disable_ipv6=1",
				"net.ipv6.conf.default.disable_ipv6=1")
		}},
		{"raise the namespace's loopback", func() error { return inside(ipBinary, "link", "set", "dev", "lo", "up") }},
		{"address the namespace's end", func() error {
			return inside(ipBinary, "addr", "add", n.link.NamespaceAddr.String(), "dev", workspacenet.Uplink)
		}},
		{"raise the namespace's end", func() error {
			return inside(ipBinary, "link", "set", "dev", workspacenet.Uplink, "up")
		}},
		{"route the namespace through the host", func() error {
			return inside(ipBinary, "route", "add", "default", "via", n.link.HostAddr.Addr().String(), "dev",
				workspacenet.Uplink)
		}},
		{"put the guest's list on the veth", func() error { return p.attachWorkspaceEgress(ctx, spec, n) }},
		{"make the guest's tap", func() error { return p.guestLink(inside, res.Tap, res.UID) }},
		// THE GATEWAY'S HARDWARE ADDRESS, the bridge's, which the guest's neighbour cache
		// holds: another would leave the guest sending to an address nothing answers
		// until its cache gave up on it.
		{"give the tap the gateway's hardware address", func() error {
			return inside(ipBinary, "link", "set", "dev", res.Tap, "address", n.gatewayMAC.String())
		}},
		{"give the tap the gateway's address", func() error {
			return inside(ipBinary, "addr", "add", n.lease.Gateway.String(), "dev", res.Tap)
		}},
		{"raise the tap", func() error { return inside(ipBinary, "link", "set", "dev", res.Tap, "up") }},
		{"put the namespace's rules in force", func() error { return p.applyNamespaceRules(ctx, j, res, n, in) }},
		// THE HOST'S RULES ONCE MORE, last before the VMM: they were proved before anything
		// was claimed, and a flush since then would start the guest without them.
		{"put the host's rules in force", func() error { return p.ensureHostRules(ctx) }},
		{"serve the guest's DHCP", func() error { return p.serveWorkspace(ctx, w, res.Tap, n.lease) }},
	}

	for _, step := range steps {
		if err := step.run(); err != nil {
			return fmt.Errorf("firecracker: %s for %s: %w", step.what, spec.Name, err)
		}
	}

	return nil
}

// hostNamespace is this process's own network namespace, taken once it can be: a failed
// open is asked again by the next workspace, never kept as the answer for every one.
func (p *Provider) hostNamespace() (netNamespace, error) {
	p.hostNSMu.Lock()
	defer p.hostNSMu.Unlock()

	if p.hostNS == nil {
		ns, err := p.openHostNS()
		if err != nil {
			return nil, fmt.Errorf("firecracker: open this host's network namespace: %w", err)
		}

		p.hostNS = ns
	}

	return p.hostNS, nil
}

// makeTap is the guest's tap in its workspace's namespace, handed to its jail's uid, as
// createTap makes one on a bridge.
func makeTap(inside func(bin string, args ...string) error, tap string, uid int) error {
	return inside(ipBinary, "tuntap", "add", "dev", tap, "mode", "tap", "user", strconv.Itoa(uid))
}

// sysctlBinary sets a namespace's own settings, from procps.
const sysctlBinary = "sysctl"

// unmakeTimeout bounds deleting a pair that failed before its name was on it.
const unmakeTimeout = 10 * time.Second

// attachWorkspaceEgress puts a workspace's list on the host's end of its veth. Its
// resolver binds to that end's address and asks the trusted bridge's.
func (p *Provider) attachWorkspaceEgress(ctx context.Context, spec provider.Spec, n workspaceNetwork) error {
	if p.egress == nil {
		return fmt.Errorf("firecracker: %s has a network allowlist and this provider has no way to apply one",
			spec.Name)
	}

	upstream, err := p.bridgeAddress(p.cfg.Bridge)
	if err != nil {
		return fmt.Errorf("firecracker: find the resolver on %s for %s: %w", p.cfg.Bridge, spec.Name, err)
	}

	// MADE BY THIS LAUNCH: its veth was renamed onto its name, which the kernel refuses where
	// any device holds it (#1308).
	return p.egress.Attach(ctx, egress.Attachment{
		Key: spec.Name, Interface: n.link.Host, Network: n.link.Host, Kind: egress.Routed,
		Gateway: n.link.HostAddr, Upstream: netip.AddrPortFrom(upstream.Addr(), 53), Made: true,
	}, spec.Egress)
}

// applyNamespaceRules puts the namespace's rules in force and proves it from the
// kernel's listing of them: HELD, the guest reaching nothing beyond its namespace, until
// its record says its fork was proved unique and released (#938, #1070), so a restored
// fork's golden services reach nothing in the seconds its barrier takes, and every
// caller, a launch, its release and a recovery, puts the same rules in force.
func (p *Provider) applyNamespaceRules(ctx context.Context, j jail, res resources, n workspaceNetwork,
	in []string,
) error {
	binding := n.bindingFor(res.Tap)
	binding.Held = !res.Released || !res.Unique.proved()

	script, err := workspacenet.NamespaceScript(binding)
	if err != nil {
		return err
	}

	if err := p.applyRules(ctx, filepath.Join(j.dir(), ".billet-namespace-"), script, in); err != nil {
		return err
	}

	listed := workspacenet.RuleCounts{}

	for _, table := range workspacenet.NamespaceTables() {
		family, name, _ := strings.Cut(table, " ")

		out, err := p.run(ctx, nsenterBinary, append(slices.Clone(in), nftBinary, "-j", "list", "table", family, name))
		if err != nil {
			return fmt.Errorf("list the namespace's table %s: %w", table, err)
		}

		counts, err := workspacenet.ListedRules(out)
		if err != nil {
			return err
		}

		for chain, c := range counts {
			listed[chain] += c
		}
	}

	return listed.Holds(script)
}

// serveWorkspace starts the guest's DHCP in its namespace, until w is closed: WITHOUT THE
// CALLER'S CANCELLATION, since a guest's DHCP lasts as long as the guest and the launch
// that started it returns long before.
func (p *Provider) serveWorkspace(ctx context.Context, w *workspaceNet, tap string, lease workspacenet.Lease) error {
	conn, err := w.ns.ListenDHCP(ctx, tap)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})

	go func() {
		defer close(done)

		if err := workspacenet.ServeDHCP(ctx, conn, lease, p.log); err != nil {
			p.log.Warn("stopped answering a workspace guest's DHCP; it keeps its address until its lease runs "+
				"out, and the next recovery serves it again", "tap", tap, "error", err)
		}
	}()

	w.done = done
	w.stop = func() {
		cancel()
		<-done
	}

	return nil
}

// workspaceRegistry is the workspaces this process holds a namespace for.
type workspaceRegistry struct {
	mu   sync.Mutex
	nets map[string]*workspaceNet
}

func (r *workspaceRegistry) put(name string, w *workspaceNet) {
	r.mu.Lock()

	if r.nets == nil {
		r.nets = map[string]*workspaceNet{}
	}

	old := r.nets[name]
	r.nets[name] = w
	r.mu.Unlock()

	// CLOSED OUTSIDE THE LOCK, as drop does: closing waits for its DHCP to stop, and every
	// get would wait with it.
	if old != nil && old != w {
		old.close()
	}
}

func (r *workspaceRegistry) get(name string) *workspaceNet {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.nets[name]
}

// drop lets a workspace's namespace go, as far as this process holds it.
func (r *workspaceRegistry) drop(name string) {
	r.mu.Lock()
	w := r.nets[name]
	delete(r.nets, name)
	r.mu.Unlock()

	w.close()
}

// removeWorkspaceLink deletes the host's end of the veth a microVM holding tap made,
// when the kernel's alias on it names jailID, and reports what must stay claimed.
//
// THE KERNEL DECIDES, AS IT DOES FOR A TAP (removeTap). Every guest device index names a
// veth, bw-<index>, whether or not its microVM was a workspace, so every teardown asks;
// one with no such device has nothing to remove. A device whose alias is not this
// microVM's is somebody else's, left alone, and the index stays claimed so no launch
// is handed a name it would fail on. An alias that cannot be read deletes nothing and
// keeps the index.
//
// THE PENDING NAME TOO, bwp-<index>, by the same rule. One of billet's is there only
// when a launch's delete from inside its namespace failed, and goes when that namespace
// is let go; one with this microVM's alias is deleted here, one without (its alias never
// set) is kept as any other, and one somebody else holds would fail every launch handed
// the index, so it keeps it.
func (p *Provider) removeWorkspaceLink(ctx context.Context, tap, jailID string) (resources, error) {
	if tap == "" {
		return resources{}, nil
	}

	held := resources{Tap: tap}

	index, err := tapIndex(tap)
	if err != nil {
		return held, fmt.Errorf("firecracker: %s: %w", bounded(tap), err)
	}

	keep := false

	for _, link := range workspaceLinkNames(index) {
		alias, present, err := p.linkAlias(link)
		if err != nil {
			return held, fmt.Errorf("firecracker: could not tell whose device %s is: %w", link, err)
		}

		if !present {
			continue
		}

		if alias != workspacenet.LinkAlias(jailID) {
			p.log.Warn("left a network device billet did not make under a name its tap claim reserves",
				"device", link, "runner", jailID)

			keep = true

			continue
		}

		if _, err := p.run(ctx, ipBinary, []string{"link", "del", "dev", link}); err != nil && !isNoSuchDevice(err) {
			return held, fmt.Errorf("firecracker: remove the workspace veth %s: %w", link, err)
		}
	}

	if keep {
		return held, nil
	}

	return resources{}, nil
}

// workspaceLinkNames is every name the host's end of a guest device index's veth can
// have: its own, and its pending one.
func workspaceLinkNames(index int) []string {
	return []string{
		workspacenet.LinkPrefix + strconv.Itoa(index), workspacenet.PendingPrefix + strconv.Itoa(index),
	}
}

// sysLinkAlias reads the alias the kernel keeps on a device, and whether the device
// exists. A device gone between the two reads is absent. Only a name a veth's host end
// can have is read, its own or its pending one, so nothing outside sysfs's devices is.
func sysLinkAlias(name string) (string, bool, error) {
	asLink := name
	if rest, pending := strings.CutPrefix(name, workspacenet.PendingPrefix); pending {
		asLink = workspacenet.LinkPrefix + rest
	}

	if _, err := workspacenet.LinkIndex(asLink); err != nil {
		return "", false, err
	}

	return readIfAlias(sysClassNet, name)
}

// readIfAlias reads the alias the kernel keeps on the device name under root, and whether
// the device exists: exactly as it was written, but for the newline sysfs ends it with, so
// two aliases that differ only in their spacing are two aliases; empty for a device never
// given one. A device gone between the two reads is absent. The caller has checked name.
func readIfAlias(root, name string) (string, bool, error) {
	raw, err := os.ReadFile(filepath.Join(root, name, "ifalias"))

	switch {
	case err == nil:
		return strings.TrimSuffix(string(raw), "\n"), true, nil
	case errors.Is(err, os.ErrNotExist):
		if _, statErr := os.Lstat(filepath.Join(root, name)); statErr == nil {
			return "", true, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", false, statErr
		}

		return "", false, nil
	default:
		return "", false, err
	}
}

var (
	_ provider.WorkspaceDialer = (*Provider)(nil)
	_ provider.WorkspaceKeeper = (*Provider)(nil)
)

// DialWorkspace opens a connection to a running workspace's guest on one of its preview
// ports, from a socket made inside the workspace's own namespace: the only way any
// connection reaches the guest. The namespace's rules refuse every other port whatever
// asks, so this check is the first refusal, not the only one.
func (p *Provider) DialWorkspace(ctx context.Context, instance string, port uint16) (net.Conn, error) {
	j, res, n, err := p.workspaceJail(instance)
	if err != nil {
		return nil, err
	}

	// ONLY A FORK RECORDED PROVED UNIQUE AND RELEASED (#938): until then what listens in
	// it is its golden's, resumed, and a preview would be answered by the golden's
	// services in every fork of it.
	if !res.Released || !res.Unique.proved() {
		return nil, fmt.Errorf("firecracker: %w: %s is not yet recorded proved unique and released",
			provider.ErrWorkspaceNotRunning, instance)
	}

	if !n.previews.Permits(port) {
		return nil, fmt.Errorf("firecracker: %w: %s, port %d", provider.ErrPortNotPermitted, instance, port)
	}

	to := netip.AddrPortFrom(n.lease.Address, port)

	w := p.workspaces.get(instance)
	if w != nil && w.ready.Load() {
		conn, err := w.ns.Dial(ctx, to)
		if err != nil {
			return nil, err
		}

		// AND AGAIN ONCE CONNECTED, as below: the namespace held may be a VMM's restored
		// under this name since the record was read.
		if err := p.provedFork(instance); err != nil {
			_ = conn.Close()

			return nil, err
		}

		return conn, nil
	}

	// A WORKSPACE AN EARLIER PROCESS STARTED, which KeepWorkspaces has not reached yet, OR
	// ONE HELD AND NOT MARKED READY (a launch in flight, an unwind that could not stop its
	// VMM): its namespace is its VMM's, opened between two proofs that the pid is that VMM.
	// A VMM in it proves the tap and every rule, which are made before the jailer runs,
	// so the moment the ready mark guards, the namespace with an uplink and no tap, is
	// over. No VMM proved is "not yet", never "not a workspace".
	ns, err := p.namespaceOfVMM(j)
	if err != nil {
		if w != nil {
			return nil, fmt.Errorf("firecracker: %w: %s: %w", provider.ErrWorkspaceNotRunning, instance, err)
		}

		return nil, err
	}
	defer ns.Close()

	// ONE HELD IS PROVED THE VMM'S, never only "not the host's": every fork holds the
	// golden's address, so a VMM proved in another workspace's namespace would reach that
	// workspace's guest.
	if w != nil {
		if err := sameNamespace(ns, w.ns); err != nil {
			return nil, fmt.Errorf("firecracker: %w: %s: %w", provider.ErrWorkspaceNotRunning, instance, err)
		}
	}

	// THE PROOF READ AGAIN once the namespace is pinned: a VMM restored under this name
	// since the first read writes a record with none until it proves itself, so the
	// namespace pinned is a proved fork's, or this refuses.
	if err := p.provedFork(instance); err != nil {
		return nil, err
	}

	return ns.Dial(ctx, to)
}

// provedFork refuses unless instance's record says its fork was proved unique and
// released, or could not be read.
func (p *Provider) provedFork(instance string) error {
	j, err := p.jailOf(instance)
	if err != nil {
		return fmt.Errorf("firecracker: %w: %s: %w", provider.ErrWorkspaceNotRunning, instance, err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		return fmt.Errorf("firecracker: %w: %s: %w", provider.ErrWorkspaceNotRunning, instance, err)
	}

	if !res.Released || !res.Unique.proved() {
		return fmt.Errorf("firecracker: %w: %s is not yet recorded proved unique and released",
			provider.ErrWorkspaceNotRunning, instance)
	}

	return nil
}

// openWorkspaceNetwork puts a released fork's namespace rules in force as its record now
// says, which opens its way out: called once its release is recorded.
func (p *Provider) openWorkspaceNetwork(ctx context.Context, name string) error {
	j, res, n, err := p.workspaceJail(name)
	if err != nil {
		return err
	}

	var ns netNamespace

	if w := p.workspaces.get(name); w != nil && w.ns != nil {
		ns = w.ns
	} else {
		held, err := p.namespaceOfVMM(j)
		if err != nil {
			return fmt.Errorf("firecracker: reach %s's namespace to open it: %w", name, err)
		}
		defer held.Close()

		ns = held
	}

	if err := p.applyNamespaceRules(ctx, j, res, n, []string{"--net=" + ns.Path(), "--"}); err != nil {
		return fmt.Errorf("firecracker: open %s's namespace: %w", name, err)
	}

	return nil
}

// sameNamespace refuses two handles that are not one namespace, or that could not be
// told to be.
// errOtherNamespace is two namespaces proved apart, as against one whose identity could not
// be read.
var errOtherNamespace = errors.New("its VMM is in a network namespace other than the one held for it")

func sameNamespace(a, b netNamespace) error {
	got, err := a.Inode()
	if err != nil {
		return fmt.Errorf("could not tell its VMM's network namespace from the one held: %w", err)
	}

	held, err := b.Inode()
	if err != nil {
		return fmt.Errorf("could not tell its VMM's network namespace from the one held: %w", err)
	}

	if got != held {
		return errOtherNamespace
	}

	return nil
}

// workspaceJail is a running workspace's jail, what it holds and its network.
//
// FOUND WHEREVER IT IS, never where this build would put it: a jail is named after the
// Firecracker build that started it, so after an upgrade a running workspace is under the
// earlier build's directory (findJail looks in every one). AND THIS DEPLOYMENT'S ONLY: a
// chroot base can be shared, and another deployment's workspace is not this one's to dial.
func (p *Provider) workspaceJail(instance string) (jail, resources, workspaceNetwork, error) {
	if _, ours := provider.LeaseOf(instance); !ours {
		return jail{}, resources{}, workspaceNetwork{}, fmt.Errorf("firecracker: %s does not name a lease",
			bounded(instance))
	}

	j, found, err := p.findJail(instance)
	if err != nil {
		return jail{}, resources{}, workspaceNetwork{}, err
	}

	if !found {
		return jail{}, resources{}, workspaceNetwork{}, fmt.Errorf("firecracker: %w: no microVM %s",
			provider.ErrNotWorkspace, instance)
	}

	owner, err := ownerOf(j)
	if err != nil {
		return jail{}, resources{}, workspaceNetwork{}, fmt.Errorf("firecracker: read which deployment owns %s: %w",
			j.dir(), err)
	}

	if owner != p.owner {
		return jail{}, resources{}, workspaceNetwork{}, fmt.Errorf("firecracker: %s belongs to deployment %s, not "+
			"this one", instance, bounded(owner))
	}

	res, err := resourcesOf(j)
	if err != nil {
		return jail{}, resources{}, workspaceNetwork{}, err
	}

	if res.Workspace == nil {
		return jail{}, resources{}, workspaceNetwork{}, fmt.Errorf("firecracker: %w: %s", provider.ErrNotWorkspace,
			instance)
	}

	n, err := res.Workspace.parse()
	if err != nil {
		return jail{}, resources{}, workspaceNetwork{}, err
	}

	return j, res, n, nil
}

// namespaceOfVMM opens the namespace a jail's running VMM is in, proving the pid is that
// VMM before and after, so a number the kernel has handed to another process is never
// read as the workspace's.
//
// AND NEVER THE HOST'S: the pid proof matches the jail's id in a process's arguments,
// which the jailer's own carry too, and a jailer that had not yet joined --netns is in
// the host's namespace, where the golden's address is a bridge guest's. A namespace whose
// identity is the host's is refused, whatever the jailer's order.
func (p *Provider) namespaceOfVMM(j jail) (netNamespace, error) {
	pid, err := p.vmmPID(j)
	if err != nil {
		return nil, err
	}

	if pid == 0 {
		return nil, fmt.Errorf("firecracker: %s has no running vmm", j.id)
	}

	ns, err := p.openNS(pid)
	if err != nil {
		return nil, err
	}

	if owns, err := p.pidOwner(pid, j.id); err != nil || !owns {
		_ = ns.Close()

		return nil, fmt.Errorf("firecracker: the vmm of %s (pid %d) changed hands while its namespace was opened",
			j.id, pid)
	}

	if err := p.notTheHosts(ns); err != nil {
		_ = ns.Close()

		return nil, fmt.Errorf("firecracker: the vmm of %s (pid %d): %w", j.id, pid, err)
	}

	return ns, nil
}

// notTheHosts refuses a namespace that is this host's own, or that could not be told
// apart from it.
func (p *Provider) notTheHosts(ns netNamespace) error {
	hostNS, err := p.hostNamespace()
	if err != nil {
		return err
	}

	got, err := ns.Inode()
	if err != nil {
		return fmt.Errorf("could not tell its network namespace from the host's: %w", err)
	}

	host, err := hostNS.Inode()
	if err != nil {
		return fmt.Errorf("could not tell its network namespace from the host's: %w", err)
	}

	if got == host {
		return errors.New("it is in the host's network namespace, not a workspace's")
	}

	return nil
}

// KeepWorkspaces serves again what a running workspace's namespace needs from this
// process, for the workspaces in running an earlier process started: their guests'
// DHCP, and for any whose DHCP stopped. A workspace it cannot reach is said so, and asked
// again at the next recovery.
//
// AND IT PUTS THE HOST'S RULES AROUND THEM BACK, when any runs: the namespace's own rules
// and each list still hold without them, but a flush that took them took the masquerade
// and the host's refusal of new connections toward every workspace with it.
func (p *Provider) KeepWorkspaces(ctx context.Context, running []*provider.Instance) {
	// A NODE WITH NO RANGE RUNS NO WORKSPACE: New refuses to start one without a range
	// while a veth of billet's is on the host.
	if !p.pool.IsValid() {
		return
	}

	anyWorkspace := false

	for _, inst := range running {
		if inst == nil || !inst.Running {
			continue
		}

		if p.keepWorkspace(ctx, inst.Name) {
			anyWorkspace = true
		}
	}

	// NOT WITHOUT THIS NAMESPACE'S EXCLUSION (#1197): the host's rules around workspaces are
	// the namespace's too, and are rewritten whole, so a node that does not hold it, or
	// could not tell, leaves them to the one that does. A host not ready for any other
	// reason, a flushed guard among them, still has its own workspaces' rules put back.
	if anyWorkspace {
		if err := p.ownedElsewhere(); err != nil {
			p.log.Warn("the host's rules around running workspaces are not put back while this node does not hold "+
				"its network namespace's egress tables", "error", err)

			anyWorkspace = false
		}
	}

	if anyWorkspace {
		if err := p.ensureHostRules(ctx); err != nil {
			p.log.Error("the host's rules around running workspaces are not in force, so their masquerade and "+
				"the host's refusal of new connections toward them may be gone; this is tried again at the next "+
				"sweep", "error", err)
		}

		// AND THE ROUTES, judged at a restore, are judged again: an overlay that later
		// routes the range ahead of the veths takes running workspaces' replies with it.
		// SAID AS WHAT IT IS: a route that takes the range, or a listing that could not tell,
		// and no could-not-tell from a sweep whose own context has ended; a route read in
		// full is said whatever became of the context after.
		switch err := p.checkPoolRoutes(ctx); {
		case err == nil || (ctx.Err() != nil && !errors.Is(err, errRangeRouted)):
		case errors.Is(err, errRangeRouted):
			p.log.Error("this host's routes no longer leave the workspace range to its veths, so running "+
				"workspaces' replies may leave by another route; new workspaces are refused until it is fixed",
				"error", err)
		default:
			p.log.Error("could not tell whether this host's routes still leave the workspace range to its veths; "+
				"new workspaces are refused while it cannot be told, and this is asked again at the next sweep",
				"error", err)
		}
	}
}

// keepWorkspace serves one running workspace's DHCP again if it is a workspace and not
// served, answering whether it is a workspace.
//
// UNDER THE LEASE'S LOCK, which Destroy takes: a namespace opened and published after a
// Destroy had stopped the VMM and found nothing to let go would be held, its tap with it,
// until this process ends.
func (p *Provider) keepWorkspace(ctx context.Context, name string) bool {
	// A JOB, OR A WORKSPACE STILL SERVED, IS SETTLED WITHOUT ITS LOCK: a sweep asks about
	// every running instance, and a lock a long teardown holds would stall it.
	if _, _, _, err := p.workspaceJail(name); errors.Is(err, provider.ErrNotWorkspace) {
		return false
	}

	if p.workspaces.get(name).serving() {
		return true
	}

	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		p.log.Warn("could not take a running workspace's lock, so its guest's DHCP is not checked; this is tried "+
			"again at the next recovery", "runner", name, "error", err)

		return false
	}
	defer unlock()

	j, res, n, err := p.workspaceJail(name)

	switch {
	case errors.Is(err, provider.ErrNotWorkspace):
		return false
	case err != nil:
		// COULD NOT TELL WHETHER IT IS ONE, which is counted as one: the host's rules are
		// put back, which costs nothing if no workspace runs.
		p.log.Warn("could not tell whether a running microVM is a workspace, so a workspace guest's DHCP may not "+
			"be served", "runner", name, "error", err)

		return true
	case p.workspaces.get(name).serving():
		// ONE STILL SERVED IS LEFT AS IT IS; one whose DHCP stopped is served again.
		return true
	}

	ns, err := p.namespaceOfVMM(j)
	if err != nil {
		p.log.Warn("could not reach a running workspace's namespace, so its guest's DHCP is not served; this "+
			"is tried again at the next recovery", "runner", name, "error", err)

		return true
	}

	w := &workspaceNet{ns: ns}

	// THE HOME'S TUNNEL IT CARRIES ALREADY, when the namespace is the one this process held:
	// its listener is still bound there, and a renewal must not ask for a second. One that
	// cannot be told the same or another keeps what is held, for the next recovery: a new
	// handle without the tunnel would leave its listener bound and serve nothing.
	if old := p.workspaces.get(name); old != nil {
		old.homeMu.Lock()
		tunnel, listener := old.homeTunnel, old.homeListener
		old.homeMu.Unlock()

		switch err := sameNamespace(ns, old.ns); {
		case errors.Is(err, errOtherNamespace):
			// PROVED ANOTHER NAMESPACE THAN THE VMM'S: the one held is let go, its home's
			// listener with it, whatever becomes of this recovery, so nothing is served,
			// dialled or ruled through it, a launch asked again opens the VMM's own, and the
			// home's tunnel is served again there.
			p.dropStaleWorkspace(name)
		case tunnel == nil:
		case err != nil:
			// NOT PROVED THE VMM'S EITHER: no longer taken as ready, so a dial and a home's
			// serve each prove the VMM's namespace for themselves first, until a recovery
			// that can read both serves it again.
			old.ready.Store(false)
			w.close()
			p.log.Warn("could not tell a running workspace's namespace from the one held, which carries its home; "+
				"this is tried again at the next recovery", "runner", name, "error", err)

			return true
		default:
			w.homeTunnel, w.homeListener = tunnel, listener
		}
	}

	// THE NAMESPACE'S RULES AS ITS RECORD SAYS, FIRST, whatever becomes of its DHCP: a
	// node that died between a fork's release and opening its namespace left it held,
	// and one never released is held, whatever rules an earlier billet left there.
	if err := p.applyNamespaceRules(ctx, j, res, n, []string{"--net=" + ns.Path(), "--"}); err != nil {
		w.close()
		p.log.Warn("could not put a running workspace's namespace rules in force; this is tried again at the "+
			"next recovery", "runner", name, "error", err)

		return true
	}

	if err := p.serveWorkspace(ctx, w, res.Tap, n.lease); err != nil {
		w.close()
		p.log.Warn("could not serve a running workspace guest's DHCP; this is tried again at the next "+
			"recovery", "runner", name, "error", err)

		return true
	}

	// ITS VMM IS RUNNING IN IT, proved by the pid twice, every rule made before that VMM.
	w.ready.Store(true)
	p.workspaces.put(name, w)
	p.log.Info("serving a running workspace's DHCP again", "runner", name, "network", n.description)

	return true
}

// readGoldenNetwork is a builder's network from the host's own records: the bridge its
// tap is enslaved to, that bridge's address, and the address the bridge's DHCP leased
// to the hardware address billet gave the guest.
func (p *Provider) readGoldenNetwork(res resources) (*goldenNetwork, error) {
	mac, err := guestMAC(res.Tap)
	if err != nil {
		return nil, err
	}

	bridge := tapBridge(sysClassNet, res.Tap)
	if bridge == "" {
		return nil, fmt.Errorf("firecracker: the tap %s is on no bridge billet can read", res.Tap)
	}

	gateway, err := p.bridgeAddress(bridge)
	if err != nil {
		return nil, err
	}

	gatewayMAC, err := os.ReadFile(filepath.Join(sysClassNet, bridge, "address"))
	if err != nil {
		return nil, fmt.Errorf("firecracker: read the hardware address of %s: %w", bridge, err)
	}

	leases, err := os.ReadFile(filepath.Join(config.DHCPLeaseDir, bridge, "dnsmasq.leases"))
	if err != nil {
		return nil, fmt.Errorf("firecracker: read the DHCP leases of %s: %w", bridge, err)
	}

	hw, err := net.ParseMAC(mac)
	if err != nil {
		return nil, err
	}

	address, err := flows.AddressFor(leases, hw)
	if err != nil {
		return nil, err
	}

	network := &goldenNetwork{
		Address: address.String(), MAC: mac, Gateway: gateway.String(),
		GatewayMAC: strings.TrimSpace(string(gatewayMAC)),
	}

	// WHAT IS RECORDED MUST READ BACK AS A NETWORK A WORKSPACE CAN BE MADE FROM, or every
	// restore of the golden would be refused for a field nobody can fix.
	if _, err := (workspaceRecord{
		Link: workspacenet.LinkPrefix + "0", HostAddr: "192.0.2.1/30", NamespaceAddr: "192.0.2.2/30",
		Address: network.Address, MAC: network.MAC, Gateway: network.Gateway, GatewayMAC: network.GatewayMAC,
	}).parse(); err != nil {
		return nil, err
	}

	return network, nil
}

// checkWorkspacePool refuses a workspace range that overlaps an address this host holds
// on any device but a workspace veth's own, which are in it by design; refuses a range
// changed or removed while one of those veths is on the host; and, with a range, refuses
// a device named as the host's rules name the veths that is not one of them.
func checkWorkspacePool(pool netip.Prefix, held func() (map[string][]netip.Prefix, error),
	alias func(name string) (string, bool, error),
) error {
	devices, err := held()
	if err != nil {
		if !pool.IsValid() {
			return fmt.Errorf("firecracker: could not tell whether a workspace's veth is on this host: %w", err)
		}

		return fmt.Errorf("firecracker: could not tell whether node.firecracker.workspace_network %s overlaps "+
			"this host's addresses: %w", pool, err)
	}

	names := make([]string, 0, len(devices))
	for name := range devices {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		if strings.HasPrefix(name, workspacenet.LinkPrefix) {
			// A NAME BILLET NEVER GIVES IS NOT ITS VETH, whatever its alias: no alias is
			// read for it, and sysLinkAlias reads none.
			if _, err := workspacenet.LinkIndex(name); err != nil {
				if pool.IsValid() {
					return fmt.Errorf("firecracker: %s is named as billet names a workspace's veth and is not "+
						"one, and the host's rules around workspaces refuse every new connection through a device so "+
						"named; rename it before setting node.firecracker.workspace_network", name)
				}

				continue
			}

			got, present, err := alias(name)
			if err != nil {
				return fmt.Errorf("firecracker: could not tell whether %s is a workspace's veth: %w", name, err)
			}

			switch {
			case !present:
				// GONE SINCE THE ADDRESSES WERE READ, a teardown finishing: nothing to judge.
				continue
			case strings.HasPrefix(got, workspacenet.LinkAlias("")):
				// A WORKSPACE VETH IS IN THE RANGE BY DESIGN, AND MUST BE IN THIS ONE: a
				// range changed or removed under a running workspace would leave its veth
				// outside the masquerade the host's rules name, and its egress would leave
				// unmasqueraded. It is billet's by the kernel's alias on a name that is a
				// veth's (LinkIndex), never by the prefix alone.
				if !pool.IsValid() {
					return fmt.Errorf("firecracker: the workspace veth %s is on this host and "+
						"node.firecracker.workspace_network is not set; destroy its workspace before removing the "+
						"range", name)
				}

				for _, prefix := range devices[name] {
					if prefix.Addr().Is4() && !pool.Contains(prefix.Addr()) {
						return fmt.Errorf("firecracker: the workspace veth %s holds %s, outside "+
							"node.firecracker.workspace_network %s; destroy its workspace before changing the range",
							name, prefix, pool)
					}
				}

				continue
			case pool.IsValid():
				// ANY OTHER DEVICE SO NAMED IS CAUGHT BY THE HOST'S RULES, which name the
				// veths by the prefix (workspacenet.HostScript): every new connection
				// through it would be refused once a workspace runs.
				return fmt.Errorf("firecracker: %s is named as billet names a workspace's veth and is not one, and "+
					"the host's rules around workspaces refuse every new connection through a device so named; "+
					"rename it before setting node.firecracker.workspace_network", name)
			}
		}

		if !pool.IsValid() {
			continue
		}

		for _, prefix := range devices[name] {
			if prefix.Overlaps(pool) {
				return fmt.Errorf("firecracker: node.firecracker.workspace_network %s overlaps %s on %s, so a "+
					"workspace's veth would take an address this host already routes", pool, prefix, name)
			}
		}
	}

	return nil
}

// errRangeRouted says a route was read and does take the workspace range from its veths,
// apart from a listing that could not tell.
var errRangeRouted = errors.New("a route takes the workspace range")

// checkPoolRoutes refuses a workspace range that overlaps a route this host has in any
// table, but a workspace veth's own, and a catch-all no policy rule puts ahead of the
// veth's route.
//
// ROUTES AS WELL AS ADDRESSES, because an overlay holds a /32 and routes a wider range
// through it, often in a table of its own (the reference node's mesh routes 10.0.0.0/16
// and 100.96.0.0/12 from table 65743 through a device holding one address, measured
// 2026-11-30): a range inside it passes an address check and shadows its peers.
//
// A VETH'S OWN IS PROVED, never read from its device's name: a route through a device
// LinkIndex reads to an address inside that index's /30, which is what the kernel makes
// of the veth's address (its connected, local and broadcast routes).
func (p *Provider) checkPoolRoutes(ctx context.Context) error {
	out, err := p.run(ctx, ipBinary, []string{"-4", "-j", "route", "show", "table", "all"})
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether node.firecracker.workspace_network %s overlaps this "+
			"host's routes: %w", p.pool, err)
	}

	var routes []struct {
		Type  string `json:"type"`
		Dst   string `json:"dst"`
		Dev   string `json:"dev"`
		Table string `json:"table"`
	}

	if err := json.Unmarshal(out, &routes); err != nil {
		return fmt.Errorf("firecracker: could not tell whether node.firecracker.workspace_network %s overlaps this "+
			"host's routes: read ip's listing: %w", p.pool, err)
	}

	ahead, err := p.tablesAheadOfMain(ctx)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether node.firecracker.workspace_network %s is routed to "+
			"its veths first: %w", p.pool, err)
	}

	// A COULD-NOT-TELL IS KEPT, NOT RETURNED, until every route has been read: a route
	// later in the listing that does take the range is the answer to give.
	var unjudged error

	for _, r := range routes {
		dst, err := netip.ParsePrefix(r.Dst)

		switch {
		case r.Dst == "default":
			dst = netip.MustParsePrefix("0.0.0.0/0")
		case err != nil:
			addr, addrErr := netip.ParseAddr(r.Dst)
			if addrErr != nil {
				if unjudged == nil {
					unjudged = fmt.Errorf("firecracker: could not tell whether node.firecracker.workspace_network %s "+
						"overlaps this host's routes: a route to %q", p.pool, bounded(r.Dst))
				}

				continue
			}

			dst = netip.PrefixFrom(addr, addr.BitLen())
		}

		// A THROW OUTSIDE THE MAIN TABLE DECIDES NOTHING: the kernel goes on to the next rule
		// as if its table held no route there (ip lists it as `"type":"throw"`, iproute2
		// 6.1.0, 2026-11-30). IN THE MAIN TABLE IT DOES: a throw more specific than a veth's
		// /30 wins there and sends the lookup on past main to tables nothing here judged, so
		// it is judged as any other route. An unreachable, blackhole or prohibit route
		// decides wherever it is, by dropping.
		inMain := r.Table == "" || r.Table == "main"

		if p.vethsOwnRoute(r.Dev, dst) || (r.Type == "throw" && !inMain) {
			continue
		}

		// A DEFAULT OR A CATCH-ALL (a VPN's 0.0.0.0/1 and 128.0.0.0/1) covers whatever
		// half of the space it names, and is beaten by a veth's /30 in the table that
		// holds both, the main one (ip lists it with no table). In another table it is
		// beaten only if the main table is looked in first: a policy rule that puts that
		// table ahead of it, keeping a route of its length, would send a workspace's
		// replies out by the catch-all. One that does not cover the range decides
		// nothing toward it.
		if dst.Bits() <= 1 {
			table, isAhead := ahead[r.Table]
			if inMain || !isAhead || dst.Bits() <= table.any || !dst.Overlaps(p.pool) {
				continue
			}

			// A RULE CERTAIN TO SEE A WORKSPACE'S REPLY IS A VERDICT; one only as yet
			// unjudged is could-not-tell, and refused all the same.
			if dst.Bits() > table.certain {
				return fmt.Errorf("firecracker: %w: a policy rule looks in table %s, which routes %s via %s, before "+
					"the main table holding the workspace veths' routes, so a workspace's replies would leave by it; "+
					"node.firecracker.workspace_network %s cannot be routed here", errRangeRouted, bounded(r.Table), dst,
					bounded(r.Dev), p.pool)
			}

			if unjudged == nil {
				unjudged = fmt.Errorf("firecracker: could not tell whether a policy rule that looks in table %s before "+
					"the main table, by a selector this does not judge, sends a workspace's replies by its route to %s "+
					"via %s; node.firecracker.workspace_network %s is not routed here while it cannot be told",
					bounded(r.Table), dst, bounded(r.Dev), p.pool)
			}

			continue
		}

		if dst.Overlaps(p.pool) {
			return fmt.Errorf("firecracker: %w: node.firecracker.workspace_network %s overlaps the route to %s via %s, "+
				"so a workspace's veth would shadow what that route reaches", errRangeRouted, p.pool, dst, bounded(r.Dev))
		}
	}

	if unjudged != nil {
		return unjudged
	}

	return nil
}

// vethsOwnRoute reports whether dst through dev is a workspace veth's own route: dev is
// a name LinkIndex reads, and dst lies inside the /30 that index has in the range.
func (p *Provider) vethsOwnRoute(dev string, dst netip.Prefix) bool {
	index, err := workspacenet.LinkIndex(dev)
	if err != nil {
		return false
	}

	link, err := workspacenet.LinkFor(p.pool, index)
	if err != nil {
		return false
	}

	own := link.HostAddr.Masked()

	return dst.Bits() >= own.Bits() && own.Contains(dst.Addr())
}

// tablesAheadOfMain is every routing table a policy rule may look in for a packet toward
// a workspace before the main table decides it, read from `ip -4 -j rule show`, each with
// the longest prefix that rule sets aside (suppress_prefixlength, -1 for none): a route
// of that length or shorter found there does not decide.
//
// THE MAIN TABLE DECIDES at the first rule that looks in it for every packet: no
// selector, and no suppress_prefixlength that would set aside a /30. Rules after it never
// see a packet toward a workspace, whose veth route is there (wg-quick's full tunnel puts
// `lookup main suppress_prefixlength 0` ahead of its own table, measured with iproute2
// 6.1.0, 2026-11-30). Before it, a `goto` (which can jump past it), an l3mdev rule (whose
// VRF table a reply arriving on a VRF's device is looked up in) and a rule naming no
// table that is not known to end the lookup are could not tell. A rule before it puts its
// table ahead unless it looks nothing up (a nop, an action), or it selects nothing but
// one of this host's own addresses outside the range as its source
// (a cloud image's rule per network card): a packet toward a workspace carries that
// source only if the host opened it from that address, and the host opens nothing toward
// a workspace. An address in the range is the source of the workspace resolver's
// answers, so it is never passed over. A selector this does not know, `not` among them,
// is counted: could-not-tell is not no.
func (p *Provider) tablesAheadOfMain(ctx context.Context) (map[string]aheadTable, error) {
	out, err := p.run(ctx, ipBinary, []string{"-4", "-j", "rule", "show"})
	if err != nil {
		return nil, err
	}

	var rules []map[string]json.RawMessage
	if err := json.Unmarshal(out, &rules); err != nil {
		return nil, fmt.Errorf("read ip's listing of rules: %w", err)
	}

	devices, err := p.hostAddrs()
	if err != nil {
		return nil, fmt.Errorf("read this host's addresses: %w", err)
	}

	held := map[netip.Addr]bool{}

	for _, prefixes := range devices {
		for _, prefix := range prefixes {
			held[prefix.Addr()] = true
		}
	}

	ahead := map[string]aheadTable{}

	for _, rule := range rules {
		table := ruleString(rule, "table")

		// A JUMP OR A VRF'S TABLE BEFORE MAIN DECIDES IS COULD-NOT-TELL, whatever else the
		// rule names: a goto can jump past main's deciding rule (it is followed whether or
		// not the rule names a table), and an l3mdev rule looks in a VRF's table for a
		// packet that came in on one of its devices, as a reply to a workspace does when
		// the host's uplink is in a VRF.
		for _, key := range []string{"goto", "l3mdev"} {
			if _, ok := rule[key]; ok {
				return nil, fmt.Errorf("the rule at priority %s (%s) comes before the main table decides, and "+
					"whether it routes a packet toward a workspace cannot be told", bounded(string(rule["priority"])),
					key)
			}
		}

		if table == "main" && decidesEverything(rule) {
			return ahead, nil
		}

		if _, nop := rule["nop"]; nop {
			continue
		}

		// A RULE NAMING NO TABLE IS PASSED OVER ONLY AS AN ACTION THAT ENDS THE LOOKUP;
		// anything else is could-not-tell.
		if table == "" {
			if !endsLookup(rule) {
				return nil, fmt.Errorf("the rule at priority %s names no table and is not one this can follow",
					bounded(string(rule["priority"])))
			}

			continue
		}

		// THE LOCAL TABLE IS JUDGED AS ANY OTHER: its own entries are the host's addresses
		// and broadcasts, a veth's own among them, and a catch-all put there is a catch-all.
		if table == "main" {
			continue
		}

		if src, ok := onlySource(rule); ok && held[src] && !p.pool.Contains(src) {
			continue
		}

		suppress := -1

		if raw, ok := rule["suppress_prefixlen"]; ok {
			if err := json.Unmarshal(raw, &suppress); err != nil {
				return nil, fmt.Errorf("the rule at priority %s sets aside %s", bounded(string(rule["priority"])),
					bounded(string(raw)))
			}
		}

		// THE TABLE DECIDES A ROUTE ANY OF ITS RULES KEEPS: the least set aside is what
		// counts, and apart from it the least of the rules certain to see a packet toward
		// a workspace, so a refusal says which it is.
		was, seen := ahead[table]
		if !seen {
			was = aheadTable{any: noSuppress, certain: noSuppress}
		}

		was.any = min(was.any, suppress)

		if certainToMatch(rule, p.pool) {
			was.certain = min(was.certain, suppress)
		}

		ahead[table] = was
	}

	// NO RULE LOOKED IN THE MAIN TABLE FOR EVERY PACKET, so a packet toward a workspace
	// may never be routed by its veth's route at all.
	return nil, errors.New("no policy rule looks in the main table for every packet")
}

// aheadTable is what the rules looking in one table before main set aside: the least
// suppress_prefixlength of any of them (any), and of those certain to see a packet toward
// a workspace (certain), each -1 for none set aside and noSuppress for no such rule. A
// route of length L decides there when L > any, and is known to when L > certain.
type aheadTable struct{ any, certain int }

// noSuppress is a suppress_prefixlength no rule has: every route of an IPv4 table is set
// aside by it.
const noSuppress = 32

// certainToMatch reports whether a rule is taken as certain to see a packet toward a
// workspace: one that selects nothing (every packet), or nothing but a single address in
// the range as its source, beside what it sets aside (the workspace resolver answers from
// a veth's host address, and this does not ask which address in the range it is). Any
// other rule, a subnet source among them, is labelled could not tell. ONLY THE LABEL:
// every one of them refuses the range all the same.
func certainToMatch(rule map[string]json.RawMessage, pool netip.Prefix) bool {
	for key := range rule {
		switch key {
		case "priority", "table", "protocol", "suppress_prefixlen", "srclen":
		case "src":
			if ruleString(rule, key) == "all" {
				continue
			}

			src, err := netip.ParseAddr(ruleString(rule, key))
			if err != nil || !pool.Contains(src) {
				return false
			}

			// ip leaves srclen out for a single address.
			if raw, ok := rule["srclen"]; ok {
				var bits int
				if json.Unmarshal(raw, &bits) != nil || bits != src.BitLen() {
					return false
				}
			}
		default:
			return false
		}
	}

	return true
}

// endsLookup reports whether a rule naming no table is an action that ends the lookup
// without routing (iproute2 6.1.0 lists one as `"action":"unreachable"`, 2026-11-30).
func endsLookup(rule map[string]json.RawMessage) bool {
	switch ruleString(rule, "action") {
	case "unreachable", "blackhole", "prohibit":
		return true
	}

	return false
}

// onlySource is the single address a rule selects as its source, when it selects that
// and nothing else: no inversion, no device, no mark, nothing this does not know.
func onlySource(rule map[string]json.RawMessage) (netip.Addr, bool) {
	for key := range rule {
		switch key {
		// PROTOCOL SAYS WHO PUT THE RULE THERE (systemd-networkd writes static), not what it
		// matches.
		case "priority", "src", "srclen", "table", "protocol":
		default:
			return netip.Addr{}, false
		}
	}

	src, err := netip.ParseAddr(ruleString(rule, "src"))
	if err != nil {
		return netip.Addr{}, false
	}

	// ip leaves srclen out for a single address.
	if raw, ok := rule["srclen"]; ok {
		var bits int
		if json.Unmarshal(raw, &bits) != nil || bits != src.BitLen() {
			return netip.Addr{}, false
		}
	}

	return src, true
}

// decidesEverything reports whether a rule looking in the main table does so for every
// packet and keeps a veth's /30 when it does.
func decidesEverything(rule map[string]json.RawMessage) bool {
	for key, value := range rule {
		switch key {
		case "priority", "table", "protocol":
		case "src":
			if ruleString(rule, key) != "all" {
				return false
			}
		case "suppress_prefixlen":
			// A ROUTE OF THIS LENGTH OR SHORTER IS SET ASIDE, and a veth's is a /30.
			var n int
			if json.Unmarshal(value, &n) != nil || n >= 30 {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func ruleString(rule map[string]json.RawMessage, key string) string {
	var s string
	_ = json.Unmarshal(rule[key], &s) //nolint:errcheck // an absent or non-string value is "", which no caller takes for one

	return s
}

// hostAddresses is every address on every device of this host, by device, each with its
// prefix length and not masked to it, and every device with no address too: a workspace's
// veth whose address was taken is still a workspace's veth.
func hostAddresses() (map[string][]netip.Prefix, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	out := make(map[string][]netip.Prefix, len(ifaces))

	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read the addresses of %s: %w", iface.Name, err)
		}

		out[iface.Name] = nil

		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if addr, ok := netip.AddrFromSlice(n.IP); ok {
					bits, _ := n.Mask.Size()
					out[iface.Name] = append(out[iface.Name], netip.PrefixFrom(addr.Unmap(), bits))
				}
			}
		}
	}

	return out, nil
}
