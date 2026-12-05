package egress

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspacenet"
)

const (
	// upstreamDNSPort is where the host's resolver answers on a guest's gateway.
	upstreamDNSPort = 53
	// maxKeptRecords bounds the records of guests that went and nobody took: a
	// sweep destroys what no report is owed for.
	maxKeptRecords = 256
	// recordSchema is the attachment file's shape. A file of another is treated as
	// no file: the guest stays closed, and is said to. Schema 2 added a gateway and
	// an upstream of the attachment's own, and schema 1 still reads (readFile).
	recordSchema = 2
	// publicSchema is recordSchema with public and deny (#1320), written only for a guest that
	// has either, so every other guest's file still reads on an older billet. One rolled back
	// below it cannot read this file and leaves that guest's rules as they stand, a full one's
	// still reaching every public address, which is why such a workspace is removed before a
	// rollback (docs/operating/workspaces.md).
	publicSchema = 3
	// maxRecordBytes bounds reading a file this package writes.
	maxRecordBytes = 1 << 20
	recordSuffix   = ".json"
)

// ErrNotReady wraps why a host cannot attach anything.
var ErrNotReady = errors.New("this host cannot enforce a network policy")

// errRulesUncertain says rules may be installed that could not be removed: nft failing
// is not proof its transaction did not commit. Even an open guest does not start under
// it, since its DNS may be redirected to a resolver that has gone.
var errRulesUncertain = errors.New("egress: rules may be installed, and could not be removed")

// Attachment names one guest's interface.
type Attachment struct {
	// Key names the guest: its instance's name, unique while it lives.
	Key string
	// Interface is the host's end of the guest's network, which need not exist
	// yet: the rules match it by name, so a guest is never on the network without
	// them.
	Interface string
	// Network is the device holding the gateway's address: the bridge for a
	// BridgePort, the interface itself for a Routed one.
	Network string
	Kind    Kind
	// Gateway, when set, is the guest's gateway and its subnet, in place of reading
	// Network's address: a workspace's veth is given its address by the provider,
	// which knows it, and nothing is read back from a device a restart may find gone.
	Gateway netip.Prefix
	// Upstream, when set, is where the guest's resolver asks, in place of the host's
	// resolver on the gateway: nothing answers DNS on a workspace's veth, so its
	// resolver asks the trusted bridge's.
	Upstream netip.AddrPort
	// Made says the caller made the device holding Interface itself, by a create the
	// kernel refuses on a name any device holds (a tap's TUNSETIFF, a veth's rename), so
	// no other guest's device held the name when it was made: rules an earlier process
	// left on it carry nothing, and come off. THE ONE PERMISSION TO CLEAR THEM AT AN
	// ATTACH; without it a present device is another's, and the attach is refused (#1308).
	Made bool
}

// attached is one guest this process has rules for.
type attached struct {
	Attachment
	mark   uint32
	listed bool
	policy *Policy
	// gateway is what its rules were made from, for putting them back.
	gateway netip.Prefix
	// judged says listed is the kernel's answer for rules this process did not make, kept
	// because the kernel stops being able to give it as they are removed.
	judged bool
	// removalOnly says what is owed here is taking these rules off, since their guest is proved
	// gone: an inventory taken before that must not read as a guest to serve.
	removalOnly bool
	// also are the other interfaces a scan found dispatching to this guest by name (#1296):
	// rules found on more than one come off only on proof for every one of them.
	also []string
	// unproved says a live guest was booked from rules an earlier process left on the word of
	// an inventory alone, with no file of this node's for it: a detach takes its rules off only
	// on the proof found rules need, since a key is no proof they are this node's (#1296).
	unproved bool
	// reported says its report was kept, so one detach after another keeps it once.
	reported bool
	// detached says its detach was asked and refused: its guest has ended, so no inventory
	// serves it again.
	detached bool
	// unknown says nothing could tell whether these rules were a list, so the job's report says
	// it had one and is incomplete, rather than nothing having been asked of it.
	unknown bool
	// storageOff says its rules are put back refusing its storage network, which the
	// host's guard no longer proved when they were; read and written under the
	// lifecycle lock.
	storageOff bool
	// applied is what of its rules the host's networks decided when they were last written
	// (binding.derived), which a sweep compares with the host's networks as they are now
	// (#1320). Read and written under the lifecycle lock.
	applied string
	// closedByUs says its rules are a drop this process wrote (closeLive), which a reinstall
	// replaces without reporting them as removed by something else; closing says this process owes
	// it that drop, written or not, until its rules are written again. Under the lifecycle lock.
	closedByUs, closing bool
	// pendingMark is a mark an adoption gave nft that may or may not have committed: held for this
	// guest and freed at its removal, but never its mark, which a quarantine would take for the one
	// its rules carry. Under the lifecycle lock.
	pendingMark uint32
	// recorded is the interface and table its record names, for a lost guest whose record was read:
	// whether its job ran open is judged there alone, never on an alias's evidence.
	recorded *closeTarget
	// installed is the binding its rules were last written from, which only says what the rules
	// in force should count while the host's networks cannot be read; nothing is written from
	// it. Under the lifecycle lock.
	installed binding
	// lost says this process cannot serve its rules and has closed it (#1450): what it has is the
	// drop closedScript writes on every interface in closeOn, booked here before it is written and
	// proved by its verdicts at every sweep, until a record it can be served from is read again or
	// it has gone. A lost guest has no resolver, and its report says it had a list.
	lost bool
	// closeOn is every interface a lost guest's drop is written on, each with the table it
	// dispatches in: its rules' and its record's, which a state billet never writes can put apart.
	closeOn []closeTarget
	// dispatches is every element a scan found dispatching to this guest's chains, each with the
	// table it is in, the first of which names Kind: what is in the other table comes off with it.
	dispatches []closeTarget
	// ending says its job is owed an end (#1450): a listed bridge guest whose rules had gone and
	// could not be put back, whose run cannot pass for one under its list. Kept until it is
	// detached, whatever is put back meanwhile; endKept says its file was installed durably.
	// Under mu.
	ending, endKept bool

	// fwd and rec are nil for rules found with no way to serve them.
	fwd *forwarder
	rec *recorder

	admitMu sync.Mutex
	// admitted is what is in the guest's set already, so the common case of an
	// answer holding nothing new runs no process.
	admitted map[netip.Addr]struct{}
}

// closeTarget is one interface a lost guest's drop is written on, and the table it is in.
type closeTarget struct {
	iface string
	kind  Kind
}

// Host is the node's one handle on its guests' network policy. Safe for
// concurrent use; several launches can ask at once, and are taken one at a time.
type Host struct {
	log      *slog.Logger
	stateDir string
	run      runFunc
	addrOf   func(iface string) (netip.Prefix, error)
	// guestBridges are the node's guest bridges (WithGuestBridges).
	guestBridges []string
	locals       func() ([]netip.Prefix, error)
	routes       func() ([]netip.Prefix, error)
	// own is this node's own public addresses as its probe answered them (#1437), refused to
	// every workspace beside the host's networks; nil for a node that learns none.
	own    *OwnAddresses
	forget func(mark uint32) error
	files  durablefile.Installer
	// upstreamPort is where the host's resolver answers, upstreamDNSPort but in a test.
	upstreamPort uint16
	// owner is this network namespace's egress exclusion, taken before anything is read
	// from the kernel and held until Close (#1197); linkPresent says whether a device
	// holds an interface name, for rules this node holds no file of.
	owner       exclusion
	linkPresent func(iface string) (bool, error)
	// nftBin is the nft the default runner starts, empty for nftBinary's; only a test sets it.
	nftBin string
	// onRefused hears every attach refused for an interface carrying rules this node holds
	// no file of, on a device that is there or could not be told; set under mu.
	onRefused func()

	// nftMu serializes nft: each transaction checks a generation it read, and two
	// at once can fail each other for nothing.
	nftMu sync.Mutex

	// lifecycle is held across the whole of an attach, a detach, a recovery and a handover,
	// which all change a guest's rules and then its books. A sweep judges guests while
	// launches attach and fail, so without it a file can be seen before its rules, and rules
	// put back after the detach that removed them with nobody left to take them off. Taken
	// before mu and nftMu. A guest's queries take neither it nor mu around nft, so stopping a
	// resolver under it waits on nothing that waits on it.
	lifecycle sync.Mutex

	mu       sync.Mutex
	notReady error
	// closed says Close has run: nothing changes the kernel after it, since the exclusion
	// it released may by then be another process's. Written under lifecycle and mu, so
	// either is enough to read it.
	closed bool
	// lastReason is the last reason logged for not being ready: a host that stays so asks
	// again at every recovery, and says so once.
	lastReason string
	// scanned says what earlier processes left has been read from the kernel.
	scanned bool
	warned  bool
	live    map[string]*attached
	// foundOnStart are the guests earlier processes left rules for, until
	// Reconcile has judged them.
	foundOnStart map[string]*attached
	// unrestored are running guests that may have a list and whose rules could not be put
	// back, tried again at each recovery, with the mark held for each (0 for none yet).
	// Their files stay: they are all that says so.
	unrestored map[string]uint32
	// orphanMarks are marks the kernel holds for a guest no interface dispatches to, which a
	// restore of that guest takes back: its chains are referenced under them, and could not
	// be deleted otherwise.
	orphanMarks map[string]uint32
	// byIface is who the rules matching an interface name belong to, which a
	// launch reusing the name must clear.
	byIface map[string]string
	slots   map[uint32]struct{}
	next    uint32
	done    map[string]Record
	order   []string
}

// Option adjusts a Host.
type Option func(*Host)

// WithRunner replaces running nft, for a test on a machine without a kernel to ask.
func WithRunner(run func(ctx context.Context, script string, args ...string) ([]byte, error)) Option {
	return func(h *Host) { h.run = run }
}

// WithConnectionForget replaces deleting a guest's connections from the tracker, for a
// test on a machine with none.
func WithConnectionForget(forget func(mark uint32) error) Option {
	return func(h *Host) { h.forget = forget }
}

// WithLocalAddresses replaces reading this host's addresses, each with its network, for a
// test that wants to know what they are.
func WithLocalAddresses(local func() ([]netip.Prefix, error)) Option {
	return func(h *Host) { h.locals = local }
}

// WithLinkRoutes replaces reading the networks this host reaches directly by its routes, for a
// test that wants to know what they are.
func WithLinkRoutes(routes func() ([]netip.Prefix, error)) Option {
	return func(h *Host) { h.routes = routes }
}

// WithGuestBridges names the bridges this node's guests attach to, whose networks the
// role's guard excludes from its storage rules; the storage proof reads them from the
// bridges themselves.
func WithGuestBridges(names ...string) Option {
	return func(h *Host) { h.guestBridges = slices.Clone(names) }
}

// WithExclusionFile takes this host's exclusion through path rather than the network
// namespace's own file under ExclusionDir: for a test, whose Hosts share a kernel that
// is not theirs to own.
func WithExclusionFile(path string) Option {
	return func(h *Host) { h.owner.path = path }
}

// WithLinkProbe replaces asking the kernel whether a device holds an interface name,
// for a test whose kernel has no such devices.
func WithLinkProbe(present func(iface string) (bool, error)) Option {
	return func(h *Host) { h.linkPresent = present }
}

// OnForeignRulesRefused has f hear every attach refused, from now on, for an interface
// carrying rules this node holds no file of (#1197), so the count reaches the node's
// metrics: the host is built with the provider, before the node's metrics are served.
func (h *Host) OnForeignRulesRefused(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.onRefused = f
}

// WithOwnAddresses has every workspace refused this node's own public addresses as own learns
// them (node.egress.own_address, #1437), asked at each Reconcile.
func WithOwnAddresses(own *OwnAddresses) Option {
	return func(h *Host) { h.own = own }
}

// OwnAddress says whether this host learns its node's own public address (#1437), and whether
// it holds one every workspace is refused.
func (h *Host) OwnAddress() (bool, bool) {
	return h.own.Configured(), h.own.Refuses()
}

// ScrubOwnAddress is err with every own address this host holds written as words that name
// none (#1437), for an error from rules that refuse them which another package ran.
func (h *Host) ScrubOwnAddress(err error) error { return h.own.scrub(err) }

// WithGateway replaces reading a device's address, for a test with no such device.
func WithGateway(addrOf func(iface string) (netip.Prefix, error)) Option {
	return func(h *Host) { h.addrOf = addrOf }
}

// NewHost returns a Host keeping what it must across a restart under stateDir.
// It is not ready until Prepare has said so.
func NewHost(stateDir string, log *slog.Logger, opts ...Option) *Host {
	h := &Host{
		log: log, stateDir: stateDir, addrOf: InterfaceAddress, locals: localAddresses, routes: linkRoutes, forget: forgetConnections, upstreamPort: upstreamDNSPort,
		linkPresent: kernelLinkPresent,
		notReady:    fmt.Errorf("%w: it has not been prepared", ErrNotReady),
		live:        map[string]*attached{}, foundOnStart: map[string]*attached{}, byIface: map[string]string{},
		slots: map[uint32]struct{}{}, done: map[string]Record{}, unrestored: map[string]uint32{}, orphanMarks: map[string]uint32{},
	}

	// EVERY MUTATING nft HOLDS THE EXCLUSION TOO, as long as it runs (#1297): a child a
	// killed owner had started, its script already read, would otherwise commit after a
	// successor took the tables. A listing changes nothing, and holds nothing.
	h.run = func(ctx context.Context, script string, args ...string) ([]byte, error) {
		var held *os.File

		if mutates(args) {
			var err error
			if held, err = h.owner.dupHeld(); err != nil {
				return nil, err
			}

			// NOTHING CHANGES THE TABLES WITHOUT THE EXCLUSION, whatever path asked.
			if held == nil {
				return nil, fmt.Errorf("%w: nft would change the tables, and this host does not hold its network "+
					"namespace's exclusion", ErrNotReady)
			}
		}

		return execNft(ctx, cmp.Or(h.nftBin, nftBinary()), held, script, args...)
	}

	for _, opt := range opts {
		opt(h)
	}

	return h
}

// gatewayOf is a's gateway, as given or read from its network.
func (h *Host) gatewayOf(a Attachment) (netip.Prefix, error) {
	if a.Gateway.IsValid() {
		if !a.Gateway.Addr().Is4() {
			return netip.Prefix{}, fmt.Errorf("egress: the gateway %s of %s is not IPv4", a.Gateway, a.Key)
		}

		return a.Gateway, nil
	}

	return h.addrOf(a.Network)
}

// upstreamOf is where a's resolver asks: as given, or the host's resolver on its gateway.
func (h *Host) upstreamOf(a Attachment, gateway netip.Prefix) netip.AddrPort {
	if a.Upstream.IsValid() {
		return a.Upstream
	}

	return netip.AddrPortFrom(gateway.Addr(), h.upstreamPort)
}

// InterfaceAddress is a device's IPv4 address and prefix: the one read of a gateway, a
// guest's here and a workspace resolver's upstream in the firecracker provider.
func InterfaceAddress(iface string) (netip.Prefix, error) {
	dev, err := net.InterfaceByName(iface)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("egress: find %s: %w", iface, err)
	}

	addrs, err := dev.Addrs()
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("egress: read the addresses of %s: %w", iface, err)
	}

	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		if v4 := n.IP.To4(); v4 != nil {
			addr, _ := netip.AddrFromSlice(v4)
			bits, _ := n.Mask.Size()

			return netip.PrefixFrom(addr, bits), nil
		}
	}

	return netip.Prefix{}, fmt.Errorf("egress: %s has no IPv4 address", iface)
}

// hostNets is what a guest's rules are made from of the host itself: its addresses, each with
// its network, the networks its routes reach directly, and its own public addresses as its
// probe answered them (#1437), each a /32.
type hostNets struct {
	addrs, routes, own []netip.Prefix
}

// onLink is every network the host is on, its interfaces' and its routes' with no gateway, and
// its own public addresses: what every workspace is refused of the host.
func (n hostNets) onLink() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(n.addrs)+len(n.routes)+len(n.own))
	for _, p := range n.addrs {
		out = append(out, p.Masked())
	}

	return slices.Concat(out, n.routes, n.own)
}

// networks reads the host's addresses and the networks its routes reach directly; either that
// cannot be read is could-not-tell, never a host on no network.
func (h *Host) networks() (hostNets, error) {
	addrs, err := h.locals()
	if err != nil {
		return hostNets{}, err
	}

	routes, err := h.routes()
	if err != nil {
		return hostNets{}, fmt.Errorf("egress: read the networks this host reaches directly: %w", err)
	}

	return hostNets{addrs: addrs, routes: routes, own: h.own.prefixes()}, nil
}

// networksFor reads what a guest of kind needs of the host's networks: a workspace's refusal needs
// its routes too, and a bridge guest only its addresses, so a route this node cannot read stops
// no bridge guest.
func (h *Host) networksFor(kind Kind) (hostNets, error) {
	if kind == Routed {
		return h.networks()
	}

	addrs, err := h.locals()
	if err != nil {
		return hostNets{}, err
	}

	return hostNets{addrs: addrs}, nil
}

// OnLink is every network this host is on, its interfaces' and its link routes', read now: what
// the host's rules around every workspace refuse beside the internal ranges, whatever a
// workspace's own chain holds (#1320). One that cannot be read is could-not-tell.
func (h *Host) OnLink() ([]netip.Prefix, error) {
	local, err := h.networks()
	if err != nil {
		return nil, err
	}

	return local.onLink(), nil
}

// localAddresses is every IPv4 address this host answers on but loopback's, which a
// guest has one of its own of and cannot route to, each with its network: a public guest is
// kept off the host's own networks by them (#1320).
func localAddresses() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("egress: read this host's addresses: %w", err)
	}

	var out []netip.Prefix

	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		addr, ok := netip.AddrFromSlice(n.IP.To4())
		if !ok || addr.IsLoopback() {
			continue
		}

		// AN IPv4-MAPPED IPv6 ADDRESS takes no IPv4, and says nothing of the host's networks.
		ones, bits := n.Mask.Size()
		if bits != 32 {
			continue
		}

		out = append(out, netip.PrefixFrom(addr, ones))
	}

	return out, nil
}

// Prepare proves this host can enforce a policy, and finds what earlier processes
// left. A host that cannot is NOT an error here: the node may never be asked for
// a list, and an open guest needs none of it. Ready says why, and a listed launch
// is refused with that.
func (h *Host) Prepare(ctx context.Context) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	h.prepareLocked(ctx)
}

// prepareLocked is Prepare for a caller holding the lifecycle lock, so a Close waits for
// it whole and none of it runs after one: a closed host takes no exclusion and publishes
// no readiness.
func (h *Host) prepareLocked(ctx context.Context) {
	err := h.prepare(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return
	}

	h.notReady = nil
	if err != nil {
		h.notReady = fmt.Errorf("%w: %w", ErrNotReady, err)

		if reason := err.Error(); reason != h.lastReason {
			h.lastReason = reason
			h.log.Warn("a job on this node cannot have a network allowlist, or its names recorded", "reason", err)
		}

		return
	}

	h.lastReason = ""
	h.log.Info("this node can enforce a network allowlist and record the names its guests resolve")
}

// prepare finds what earlier processes left whether or not this host can attach anything
// new. A FLUSHED FIREWALL TAKES THE ROLE'S GUARD WITH IT, and a running guest's list is not
// the guard's to withhold: Reconcile puts its rules back either way.
//
// THE NAMESPACE'S EXCLUSION FIRST, before anything is read from the kernel (#1197, ADR-049):
// a process that does not own the tables books nothing of them, so no guest it finds is
// one its attaches clear or its recoveries judge, and it changes nothing until it owns
// them. Reconcile asks again at every sweep.
func (h *Host) prepare(ctx context.Context) error {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()

	if closed {
		return errors.New("its egress host was closed")
	}

	// THE STATE DIRECTORY FIRST, so the exclusion's record names it by its identity too (#1297).
	if err := h.files.MkdirAll(h.stateDir, 0o700); err != nil {
		return fmt.Errorf("could not create this node's egress state directory: %w", err)
	}

	if err := h.owner.take(h.stateDir, func(previous Holder) error { return h.mayTakeOver(ctx, previous) }); err != nil {
		return err
	}

	checked := checkHost(ctx, h.nft)

	if err := h.findExisting(ctx); err != nil && checked == nil {
		return err
	}

	if checked != nil {
		return checked
	}

	if err := h.ensureTables(ctx); err != nil {
		return fmt.Errorf("could not create this node's firewall tables: %w", err)
	}

	h.clearForeignGone(ctx)

	return nil
}

// clearForeignGone takes off the rules an earlier process left, of which this node holds
// no record, on interfaces no device holds: they carry nothing, and a name this node
// makes its device under before it attaches (a workspace's veth) would otherwise refuse
// every launch drawing it. Once a takeover is permitted every such rule is one of these
// (mayTakeOver); an owner asks again at every sweep. A rule whose device cannot be told,
// or is there, stays for an attach to judge; one that could not be removed stays found,
// for the next sweep to prove its device gone again.
func (h *Host) clearForeignGone(ctx context.Context) {
	h.mu.Lock()
	found := slices.Collect(maps.Values(h.foundOnStart))
	h.mu.Unlock()

	for _, a := range found {
		if a.removalOnly || h.anyPresent(a) {
			continue
		}

		if _, err := h.readFile(a.Key); !errors.Is(err, fs.ErrNotExist) {
			continue
		}

		h.mu.Lock()
		taken := h.takeLocked(a.Key)
		h.mu.Unlock()

		if taken == nil {
			continue
		}

		if err := h.remove(ctx, taken); err != nil {
			// BOOKED AGAIN AS FOUND, never as a removal: the next try proves the device gone
			// again rather than delete on this one's proof.
			h.mu.Lock()
			if _, booked := h.foundOnStart[taken.Key]; !booked {
				h.bookFoundLocked(taken)
			}
			h.mu.Unlock()

			h.log.Warn("could not take off the rules an earlier process left on an interface no device holds",
				"interface", taken.Interface, "rules_of", taken.Key, "error", err)

			continue
		}

		h.log.Info("took off the rules an earlier process left on an interface no device holds",
			"interface", taken.Interface, "rules_of", taken.Key)
	}
}

// mayTakeOver says whether this process may own tables another node owned last: only
// once no guest whose rules they carry, and of which this node holds no record, has a
// device holding its interface; nor any guest the last owner's state directory, named by
// previous, still holds a record of, since a flush can have taken its rules while it runs
// and its node is the one that can put them back. Asked under the exclusion and before this
// node has booked anything, it only reads; could-not-tell refuses, and so does a last
// owner's directory this node sees another directory in place of (#1297), whose records it
// cannot read.
func (h *Host) mayTakeOver(ctx context.Context, previous Holder) error {
	foreign, err := foreignRules(ctx, h.nft, h.stateDir)
	if err != nil {
		return fmt.Errorf("could not tell whether the egress tables still carry another node's guests: %w", err)
	}

	for _, f := range foreign {
		present, err := h.linkPresent(f.Interface)
		if err != nil {
			return fmt.Errorf("could not tell whether %s, which carries the rules of %s, is still a device: %w",
				f.Interface, f.Key, err)
		}

		if present {
			return fmt.Errorf("%w: %s on %s; this node takes the tables once it has ended", ErrTablesInUse, f.Key,
				f.Interface)
		}
	}

	if previous.StateDir == "" {
		return nil
	}

	held, err := recordsOf(previous)
	if err != nil {
		return fmt.Errorf("could not tell which guests the last owner, %s, holds a record of: %w", previous, err)
	}

	for i := range held {
		r := &held[i]

		present, err := h.linkPresent(r.Interface)
		if err != nil {
			return fmt.Errorf("could not tell whether %s, the last owner's guest %s's, is still a device: %w",
				r.Interface, r.Key, err)
		}

		if present {
			return fmt.Errorf("%w: %s on %s, of which %s holds a record; this node takes the tables once it has "+
				"ended", ErrTablesInUse, r.Key, r.Interface, previous.StateDir)
		}
	}

	return nil
}

// LastOwnersGuests reads, changing nothing, the guests the last owner's state directory,
// as previous names it, holds a record of, and whether a device holds each one's interface:
// what keeps a node from taking tables that owner can still put back (mayTakeOver). An error
// is could-not-tell.
func LastOwnersGuests(previous Holder) ([]ForeignRule, error) {
	held, err := recordsOf(previous)
	if err != nil {
		return nil, err
	}

	guests := make([]ForeignRule, 0, len(held))

	for i := range held {
		g := ForeignRule{Key: held[i].Key, Interface: held[i].Interface}
		g.Present, g.PresentErr = kernelLinkPresent(g.Interface)
		guests = append(guests, g)
	}

	return guests, nil
}

// recordsOf reads every guest's record in the state directory holder names, through the
// one descriptor its identity is proved on (openStateDir): none when the directory is not
// there, which a node's sandbox can also make of one it cannot see (ADR-049).
func recordsOf(holder Holder) ([]attachmentFile, error) {
	dir, err := holder.openStateDir()
	if err != nil || dir == nil {
		return nil, err
	}
	defer dir.Close()

	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	var records []attachmentFile

	for _, e := range entries {
		key, ok := strings.CutSuffix(e.Name(), recordSuffix)
		if !ok || !keyRe.MatchString(key) {
			continue
		}

		f, _, err := regularfile.OpenAt(dir, e.Name())
		if err != nil {
			return nil, err
		}

		data, err := regularfile.ReadAllLimited(f, f.Name(), maxRecordBytes)
		_ = f.Close()

		if err != nil {
			return nil, err
		}

		r, err := parseRecord(data, key)
		if err != nil {
			return nil, err
		}

		records = append(records, r)
	}

	return records, nil
}

// HeldExclusion is a descriptor of this host's held exclusion, for a child that changes
// what is namespace-wide on its behalf to inherit (#1297): the lock is the open file's, so
// the kernel keeps it until that child too has exited, and a write a killed owner had
// started cannot land after a successor has taken the namespace. The caller closes it once
// the child has started. One that is not held is an error, and the caller writes nothing.
func (h *Host) HeldExclusion() (*os.File, error) {
	held, err := h.owner.dupHeld()
	if err != nil {
		return nil, err
	}

	if held == nil {
		return nil, fmt.Errorf("%w: it does not hold this network namespace's exclusion", ErrNotReady)
	}

	return held, nil
}

// Owns says whether this host holds its network namespace's exclusion now: whether what
// is namespace-wide is its to change. False whenever it could not tell, so a caller never
// takes could-not-tell for ownership.
func (h *Host) Owns() bool {
	return h.owner.holds()
}

// Check answers whether this host could enforce a policy, changing nothing: nil, or
// why not, which includes not being able to tell.
func Check(ctx context.Context) error {
	return checkHost(ctx, runNft)
}

// checkHost asks the host, changing nothing.
//
// THE KERNEL IS ASKED, not its version compared: a dry run of a whole listed guest
// fails on a kernel or an nft without any part of it.
func checkHost(ctx context.Context, run runFunc) error {
	out, err := run(ctx, "", "-j", "list", "chain", "inet", "billet_guard", "input")
	if err != nil {
		if absent(err) {
			return errors.New("the host role's guest firewall is not installed (no chain input in " +
				"table inet billet_guard); converge the host")
		}

		return fmt.Errorf("could not read the host role's guest firewall: %w", err)
	}

	if !strings.Contains(string(out), GuardRuleComment) {
		return fmt.Errorf("the host role's guest firewall has no rule %q, so redirected DNS would be "+
			"dropped; converge the host with the collection from this release", GuardRuleComment)
	}

	// BOTH KINDS, since each hangs off a different family's hook: a kernel with the bridge
	// family and not the inet one's, or the other way round, can run one and not the other.
	// EACH ON ITS OWN, AND ON markBase, the one mark no guest is given: a dry run that
	// named a mark a running guest holds would add a key its map already holds to another
	// verdict, which the kernel refuses, and a node restarted beside that guest would read
	// as unable to apply a list.
	for i, kind := range []Kind{BridgePort, Routed} {
		script := baseScript() + attachScript(binding{
			key: fmt.Sprintf("readiness%d", i), iface: fmt.Sprintf("readiness%d", i), kind: kind,
			gateway: netip.MustParsePrefix(fmt.Sprintf("192.0.%d.1/24", 2+i)), mark: markBase,
			port: 1, listed: true, prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
			local:   []netip.Prefix{netip.MustParsePrefix("203.0.113.1/24")},
			storage: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")},
		})

		if _, err := run(ctx, script, "-c", "-f", "-"); err != nil {
			return fmt.Errorf("this kernel or nft refuses a guest's rules: %w", err)
		}
	}

	return nil
}

// nft runs one nft command, one at a time.
func (h *Host) nft(ctx context.Context, script string, args ...string) ([]byte, error) {
	h.nftMu.Lock()
	defer h.nftMu.Unlock()

	out, err := h.run(ctx, script, args...)
	if err != nil {
		err = h.own.scrub(err)
	}

	return out, err
}

// findExisting reads who holds which interface and mark, from the kernel. A map that is
// not there holds nothing, which is the flushed host Reconcile is there to find.
//
// A GUEST'S MARK IS LOOKED FOR IN EVERY MAP THAT KEYS ON ONE. A guest found in none has
// none, and stays at zero, which nothing renders or deletes by (validMark).
func (h *Host) findExisting(ctx context.Context) error {
	marks := map[string]uint32{}

	var allMarks []uint32

	for _, source := range []struct{ family, table, name, prefix string }{
		{"ip", "billet_egress_nat", "jobs", "dns_"},
		{"ip", "billet_egress_nat", "owners", "own_"},
		{"bridge", "billet_egress", "replies", "reply_"},
		{"inet", "billet_egress_routed", "replies", "reply_"},
	} {
		elements, err := h.listMap(ctx, source.family, source.table, source.name)
		if err != nil {
			return err
		}

		for _, e := range elements {
			var mark uint32
			if err := json.Unmarshal(e.key, &mark); err != nil {
				return fmt.Errorf("egress: a mark in nft's map: %w", err)
			}

			key := strings.TrimPrefix(e.target, source.prefix)
			if _, seen := marks[key]; !seen && validMark(mark) {
				marks[key] = mark
			}

			if validMark(mark) {
				allMarks = append(allMarks, mark)
			}
		}
	}

	found := map[string]*attached{}

	dispatched, err := dispatchedNames(ctx, h.nft)
	if err != nil {
		return err
	}

	for _, n := range dispatched {
		a, seen := found[n.key]
		if !seen {
			a = &attached{
				Attachment: Attachment{Key: n.key, Interface: n.iface, Kind: n.kind}, mark: marks[n.key],
			}
			found[n.key] = a
		}

		// EVERY ELEMENT IT HAS, WITH ITS TABLE: what dispatches to it in the other table is its too,
		// closed and taken off with it (#1450).
		if t := (closeTarget{n.iface, n.kind}); !slices.Contains(a.dispatches, t) {
			a.dispatches = append(a.dispatches, t)
		}

		// EVERY NAME IT DISPATCHES, so proof is asked of each before any comes off.
		if n.iface != a.Interface && !slices.Contains(a.also, n.iface) {
			a.also = append(a.also, n.iface)
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.scanned = true

	// EVERY MARK ANY MAP HOLDS IS HELD, not only one per guest: one a guest's rules hold under
	// a second number is still in use, and handed to another guest it would mix their DNS.
	for _, mark := range allMarks {
		h.slots[mark] = struct{}{}
	}

	for key, mark := range marks {
		_, isFound := found[key]
		if _, live := h.live[key]; !isFound && !live {
			h.orphanMarks[key] = mark
		}
	}

	for key, a := range found {
		// A HOST THAT WAS NOT READY ASKS AGAIN, and what it has restored since is its own.
		if _, live := h.live[key]; live {
			continue
		}

		h.bookFoundLocked(a)
	}

	return nil
}

// interfaces is every interface a guest's rules dispatch by name, as far as this process
// knows.
func (a *attached) interfaces() []string {
	return append([]string{a.Interface}, a.also...)
}

// bookFoundLocked books a as rules an earlier process left, under every interface it holds;
// the caller holds mu.
func (h *Host) bookFoundLocked(a *attached) {
	h.foundOnStart[a.Key] = a

	for _, iface := range a.interfaces() {
		h.byIface[iface] = a.Key
	}
}

// listMap is a verdict map's elements, none if it is not there.
func (h *Host) listMap(ctx context.Context, family, table, name string) ([]mapElement, error) {
	out, err := h.nft(ctx, "", "-j", "list", "map", family, table, name)
	if err != nil {
		if absent(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("could not read this node's firewall tables: %w", err)
	}

	return parseVerdictMap(out)
}

// judgeFilesWithoutRules reads the files no rule stands behind, given what is running. None
// is a launch's on its way to its rules: an attach holds the lifecycle lock from its file
// to its rules, and so does this.
func (h *Host) judgeFilesWithoutRules(ctx context.Context, running map[string]bool) {
	entries, err := os.ReadDir(h.stateDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		h.log.Warn("could not look for guest policy files with no rules", "dir", h.stateDir, "error", err)
	}

	for _, e := range entries {
		if key, ours := strings.CutSuffix(e.Name(), recordSuffix); ours && keyRe.MatchString(key) {
			h.judgeFile(ctx, key, running[key])
		}
	}
}

// judgeFile settles one file with no rules behind it.
//
// A FILE FOR A GUEST THAT IS NOT RUNNING, OR AN OPEN ONE, IS NOTHING: a process died
// between writing it and installing the rules. A LISTED GUEST THAT IS RUNNING HAS LOST
// ITS RULES, and is running open: the rules go back, and what they count from here is
// marked as not the whole job; rules that cannot go back leave it lost, closed (#1450). A
// FILE THAT CANNOT BE READ OF A GUEST THAT IS RUNNING IS NEITHER: nothing can say it is not
// a list, so it stays and is read again, and with no rules and no record nothing names the
// interface a drop would go on.
func (h *Host) judgeFile(ctx context.Context, key string, running bool) {
	h.mu.Lock()
	_, live := h.live[key]
	_, found := h.foundOnStart[key]
	h.mu.Unlock()

	if live || found {
		h.mu.Lock()
		delete(h.unrestored, key)
		h.mu.Unlock()

		return
	}

	settled := true

	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		if settled {
			delete(h.unrestored, key)
		} else if _, held := h.unrestored[key]; !held {
			h.unrestored[key] = 0
		}
	}()

	if !running {
		h.settleGone(ctx, key)

		return
	}

	file, err := h.readFile(key)

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		h.log.Error("could not read the policy file of a running guest that has no network rules, so it "+
			"may be a list and running open; it is read again at the next recovery", "guest", key, "error", err)

		settled = false
	case !file.Listed && file.Kind != Routed:
		// AN OPEN BRIDGE GUEST HANDED OVER, OR WHOSE RULES ARE GONE: it resolves through
		// dnsmasq, and its file stays as its claim on its interface until it has ended, when
		// its recovery takes the file (#1197).
	case !file.Listed:
		// AN OPEN ROUTED GUEST (a browser session an older node started, before #1469 made a
		// session's egress a full workspace's) HAS NO RESOLVER BUT ITS OWN: its namespace
		// sends DNS to its veth, where nothing else listens, so its observation is put back
		// from its file's gateway and upstream, or it resolves nothing until it ends (#1307).
		settled = h.restoreObserved(ctx, file)
	default:
		h.restoreRules(ctx, file)
	}
}

// restoreObserved puts a running open routed guest's resolver and rules back from its file,
// answering whether it could: a handover took them off, and nothing else answers its DNS.
func (h *Host) restoreObserved(ctx context.Context, file attachmentFile) bool {
	h.log.Info("giving a running routed guest its resolver back, which the last process handed over",
		"guest", file.Key)

	if err := h.restoreFrom(ctx, file); err != nil {
		h.log.Error("could not give a running routed guest its resolver back, so it resolves nothing; this is "+
			"tried again at the next recovery", "guest", file.Key, "error", err)

		return false
	}

	return true
}

// settleGone clears what a guest that has gone left behind with no interface dispatching to
// it: what the kernel still holds under its mark, which would refuse the next guest drawing
// its interface, and its mark and its file.
func (h *Host) settleGone(ctx context.Context, key string) {
	h.mu.Lock()
	reserved := h.unrestored[key]
	orphan, leftover := h.orphanMarks[key]
	h.mu.Unlock()

	if leftover {
		// THE FILE IS WHAT NAMES THEIR INTERFACE, AND ITS WORD ON WHETHER THEY WERE A LIST OUTLIVES A
		// REMOVAL THAT STOPPED HALFWAY, so it goes only once they have; the next recovery asks again.
		file, err := h.readFile(key)
		if err != nil {
			h.log.Warn("could not read the policy file of a guest that has gone, so what the kernel holds of it "+
				"stays until it can be", "guest", key, "error", err)

			return
		}

		// ONLY THE NAMES A REMOVAL NEEDS, which a file whose gateway no longer parses still has.
		h.removeOrKeep(ctx, &attached{Attachment: Attachment{Key: key, Interface: file.Interface,
			Network: file.Network, Kind: file.Kind}, mark: orphan, listed: file.Listed, judged: true})

		h.mu.Lock()
		delete(h.orphanMarks, key)
		h.mu.Unlock()

		return
	}

	h.freeMark(reserved)
	h.removeFile(key)
}

// restoreRules puts a running listed guest's rules back from its file, or loses it, closed, which
// owns it from here (#1450): either settles its file.
//
// ITS OWN MARK, IF IT CAN STILL HAVE IT, and held while this is retried: its connections
// went on carrying it through whatever took the rules, and what is left of them is keyed on
// it. Those connections go first, since their translations outlived the rules and a query
// on one would go to a port its old resolver held. One whose mark another guest has since
// been given takes a new one, and its old connections expire by themselves, rather than
// delete that guest's.
func (h *Host) restoreRules(ctx context.Context, file attachmentFile) {
	h.log.Error("a running guest with a network allowlist has lost its rules, so it has been running "+
		"open; they are being put back. Something other than billet removed them: `nft flush ruleset`, "+
		"or a firewall service that does", "guest", file.Key)

	err := h.restoreFrom(ctx, file)
	if err == nil {
		return
	}

	// ITS RULES WENT AND CANNOT COME BACK, so a CI job is owed its end: whatever it did
	// without them, its run is no run under its list.
	h.mu.Lock()
	mark := h.unrestored[file.Key]
	h.mu.Unlock()

	h.lose(ctx, &attached{
		Attachment: Attachment{Key: file.Key, Interface: file.Interface, Network: file.Network, Kind: file.Kind},
		mark:       mark,
	}, loss{file: &file, ending: file.Kind == BridgePort, why: err})
}

// restoreFrom attaches a running guest again from its file, on the mark held for it.
func (h *Host) restoreFrom(ctx context.Context, file attachmentFile) error {
	if err := h.heldByAnother(file.Key, file.Interface); err != nil {
		return err
	}

	mark, err := h.reserveMark(file.Key, file.Mark)
	if err != nil {
		return err
	}

	if err := h.forget(mark); err != nil {
		h.log.Error("could not delete a guest's DNS connections, so a socket it holds may reach whatever "+
			"now listens on its old resolver's port until they expire", "guest", file.Key, "error", err)
	}

	p, err := policyOf(file)

	var attachment Attachment
	if err == nil {
		attachment, err = file.attachment()
	}

	if err == nil {
		err = h.attach(ctx, attachment, p, mark)
	}

	if err != nil {
		return err
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.orphanMarks, file.Key)

	if a := h.live[file.Key]; a != nil {
		a.rec.incomplete()
	}

	return nil
}

// reserveMark holds a mark for restoring a guest: the one already held for it, the one the
// kernel still has for it, the one its file names if that is free, or a new one.
func (h *Host) reserveMark(key string, want uint32) (uint32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if mark := h.unrestored[key]; validMark(mark) {
		return mark, nil
	}

	mark := h.orphanMarks[key]
	if !validMark(mark) {
		mark = want

		if _, taken := h.slots[mark]; taken || !validMark(mark) {
			var err error
			if mark, err = h.allocMarkLocked(); err != nil {
				return 0, err
			}
		}
	}

	h.slots[mark] = struct{}{}
	h.unrestored[key] = mark

	return mark, nil
}

// ensureTables makes billet's tables what they should be.
func (h *Host) ensureTables(ctx context.Context) error {
	_, err := h.nft(ctx, baseScript(), "-f", "-")

	return err
}

// verify checks that this process's listed guests still have their rules in force, and
// puts them back if not. The caller holds the lifecycle lock.
func (h *Host) verify(ctx context.Context) {
	// A LISTED GUEST, AND AN OPEN ROUTED ONE THIS PROCESS SERVES (#1307): its DNS reaches no
	// resolver but the one these rules redirect it to, so a flush leaves it resolving nothing.
	h.mu.Lock()
	guests := slices.DeleteFunc(slices.Collect(maps.Values(h.live)), func(a *attached) bool {
		return !a.listed && (a.Kind != Routed || a.fwd == nil)
	})
	h.mu.Unlock()

	if len(guests) == 0 {
		return
	}

	held, err := h.readRules(ctx)
	if err != nil {
		h.log.Warn("could not read this node's firewall rules, so whether its guests' lists are in force "+
			"is not known; this is asked again at the next sweep", "error", err)

		// A CLOSED GUEST'S DROP IS WRITTEN AGAIN, needing nothing read: what it has cannot be
		// proved, and the drop is all it may have. One this process closed while serving it too.
		for _, a := range guests {
			switch {
			case a.lost:
				h.closeLost(ctx, a)
			case (a.closedByUs || a.closing) && a.listed:
				h.closeLive(ctx, a, err, false)
			}
		}

		return
	}

	// THE HOST'S NETWORKS, which only a rewrite and a storage network given back need now: one
	// that cannot be read stops those, never the repair of rules a flush took, which is written
	// from the networks they were last written from, or closes the guest when there are none.
	addrs, addrsErr := h.locals()
	routes, routesErr := h.routes()
	local := hostNets{addrs: addrs, routes: routes, own: h.own.prefixes()}

	if err := errors.Join(addrsErr, routesErr); err != nil {
		h.log.Warn("could not read this host's networks, so whether a workspace's refusal still covers them is "+
			"not known; rules that are gone are put back as they were, and this is asked again at the next sweep",
			"error", err)
	}

	for _, a := range guests {
		// ONLY A LISTED ROUTED GUEST NEEDS THE ROUTES: an open routed guest's rules (a browser
		// session an older node started) are its DNS alone.
		netsErr := addrsErr
		if a.listed && a.Kind == Routed && netsErr == nil {
			netsErr = routesErr
		}

		switch {
		case a.lost:
			// HELD UNTIL ITS VERDICTS PROVE IT, on every interface it is closed on, and written
			// again when they do not.
			if len(a.closeOn) > 0 && !slices.ContainsFunc(a.closeOn, func(t closeTarget) bool {
				return !held.closes(a.Key, t.iface, t.kind)
			}) {
				continue
			}

			// NOTHING TO CLOSE IT ON IS NOTHING PROVED: every interface it named is another's, or none.
			if len(a.closeOn) == 0 {
				h.log.Error("a running guest this process cannot serve has no interface of its own to close, so it "+
					"is as its rules leave it", "guest", a.Key)

				continue
			}

			// A CI JOB OPEN AGAIN, ITS DROP'S DISPATCH GONE, is owed its end: it was a list, and what
			// it did meanwhile cannot pass for a run under it.
			job := closeTarget{a.Interface, a.Kind}
			if a.recorded != nil {
				job = *a.recorded
			}

			if job.kind == BridgePort && !a.unknown && held.ingressOpen(a.Key, job.iface, job.kind) {
				h.oweEnd(a)
			}

			h.log.Error("a running guest this process cannot serve is not proved closed, so its drop is written "+
				"again", "guest", a.Key)
			h.closeLost(ctx, a)
		case netsErr != nil:
			// NO RULES ARE WRITTEN FROM A GUESS: a listed guest whose rules are not proved in force,
			// gone or not known written, is closed until the networks can be read, and a CI job whose
			// own rules had gone is owed its end (#1450); rules proved in force stay, and so does a job
			// whose own path is whole, whatever else of the tables is not.
			//
			// AND A WORKSPACE WHOSE RULES DO NOT REFUSE AN OWN ADDRESS THIS NODE HOLDS (#1437), learned
			// at a sweep that could not read the rest: its own address is known, and what it was
			// written from is not enough.
			if a.listed && (a.applied == "" || !held.enforces(a.installed) ||
				(a.Kind == Routed && !refusesEach(a.installed.refuse, local.own))) {
				h.closeLive(ctx, a, netsErr, held.ownGone(a))
			}
		case !held.enforces(a.binding(local)):
			h.reinstall(ctx, a, local, held.ownGone(a))
		case a.listed && a.Kind == Routed && a.binding(local).derived() != a.applied:
			// THE HOST'S NETWORKS CHANGED since a workspace's rules were written, or nft could not
			// say they were: written again, so a network it joined is refused, and never inside a
			// public range.
			h.rewrite(ctx, a, local)
		case a.storageOff:
			h.reopenStorage(ctx, a, local)
		}
	}
}

// reopenStorage gives a running guest whose rules refuse its storage network the
// network back, once the host's guard proves it again: a converge after a flush, say.
// Its rules are replaced in one transaction, so a failure leaves them refusing it.
// The caller holds the lifecycle lock.
func (h *Host) reopenStorage(ctx context.Context, a *attached, local hostNets) {
	if err := h.checkGuard(ctx, a.Kind, a.policy.Storage(), a.gateway.Masked()); err != nil {
		return
	}

	a.storageOff = false

	if err := h.install(ctx, a, a.binding(local)); err != nil {
		a.storageOff = true

		h.log.Error("the host's guard proves a running guest's storage network again, and its rules could not be "+
			"given it back; this is tried again at the next sweep", "guest", a.Key, "error", err)

		return
	}

	h.log.Info("a running guest's storage network is reached again, the host's guard proving it", "guest", a.Key)
}

// binding is what a served guest's rules are made from, local as read now. A workspace's
// refusal is the internal ranges, the host's own networks and its deny list; a public guest's
// prefixes are every public destination but the host's own networks. Ranges that cannot be made
// are the binding's err, which install refuses, since rules written without them would refuse
// less than they must.
func (a *attached) binding(local hostNets) binding {
	b := binding{
		key: a.Key, iface: a.Interface, kind: a.Kind, gateway: a.gateway, mark: a.mark, port: a.fwd.port,
		listed: a.listed, prefixes: a.policy.prefixes, storage: a.policy.Storage(), storageClosed: a.storageOff,
		local: local.addrs, public: a.policy.IsPublic(),
	}

	if a.Kind == Routed && b.listed {
		b.refuse, b.err = workspacenet.RefusedRanges(local.onLink(), a.policy.Deny())
		if b.err == nil && len(b.refuse) == 0 {
			b.err = errors.New("egress: a workspace's refusal came to nothing")
		}
	}

	if b.public && b.err == nil {
		b.prefixes, b.err = workspacenet.PublicRanges(local.onLink())
	}

	return b
}

// refusesEach says whether refuse covers every one of own: a workspace's refusal written before
// this node learned an address does not.
func refusesEach(refuse, own []netip.Prefix) bool {
	for _, o := range own {
		if !slices.ContainsFunc(refuse, func(r netip.Prefix) bool { return r.Bits() <= o.Bits() && r.Contains(o.Addr()) }) {
			return false
		}
	}

	return true
}

// derived is what a workspace's rules hold that the host's networks decide: its refusal and, for
// a public guest, its list. A sweep writes them again when this changes.
func (b binding) derived() string {
	return fmt.Sprint(b.refuse, b.public, b.prefixes)
}

// install writes a guest's rules from b, and remembers what of them the host's networks decided
// and the networks it read. A PUBLIC GUEST AND A DENY LIST ARE A WORKSPACE'S ALONE, on every path
// that writes one, an adoption's among them.
func (h *Host) install(ctx context.Context, a *attached, b binding) error {
	if b.public && b.kind != Routed {
		return fmt.Errorf("egress: %s is a %s guest, and only a workspace's egress is every public destination",
			b.key, b.kind)
	}

	if len(a.policy.Deny()) > 0 && b.kind != Routed {
		return fmt.Errorf("egress: %s is a %s guest, and a deny list is a workspace's", b.key, b.kind)
	}

	if b.err != nil {
		return b.err
	}

	// WHAT IS IN FORCE IS UNKNOWN UNTIL NFT SAYS IT COMMITTED: nft can fail after the kernel took
	// the script, so a failure leaves nothing a sweep may take for written.
	a.applied = ""

	if _, err := h.nft(ctx, baseScript()+attachScript(b), "-f", "-"); err != nil {
		return err
	}

	a.applied, a.installed, a.closedByUs, a.closing = b.derived(), b, false, false

	return nil
}

// closeLive closes a live listed guest whose rules are not proved in force and cannot be
// written now: its drop needs no mark, no policy and no reading of the host's networks, and runs
// past a caller's cancellation, bounded. The live entry owns it, so its detach takes it off, and
// the next sweep that can write the guest's rules puts them back over it. A CI JOB WHOSE OWN RULES
// HAD GONE (gone) IS OWED ITS END (#1450): they could not be put back, and its report is not the
// whole job's.
func (h *Host) closeLive(ctx context.Context, a *attached, why error, gone bool) {
	a.applied, a.closing = "", true

	if gone {
		a.rec.incomplete()

		if a.Kind == BridgePort {
			h.oweEnd(a)
		}
	}

	// CLOSED BY THIS PROCESS ONLY ONCE THE DROP OF WHAT IT SENDS WENT IN: one nft refused leaves its
	// rules as they were, which the next sweep judges as they are.
	dropped, err := h.writeClosed(ctx, a.Key, a.Interface, a.Kind)
	a.closedByUs = a.closedByUs || dropped

	if err != nil {
		h.log.Error("a running guest's rules are not proved in force and could not be written, nor could it be "+
			"wholly closed; this is tried again at the next sweep", "guest", a.Key, "dropped", dropped,
			"error", errors.Join(why, err))

		return
	}

	h.log.Error("a running guest's rules are not proved in force and could not be written, so it is closed "+
		"until they can be; this is tried again at the next sweep", "guest", a.Key, "error", why)
}

// loss is why a guest is lost, and what is known of it.
type loss struct {
	// file is its record, when one was read.
	file *attachmentFile
	// ending says its job is owed an end: its rules had gone and could not be put back.
	ending bool
	// unproved says no record of this node's names it (attached.unproved).
	unproved bool
	// unknown says nothing could tell whether it was a list (attached.unknown).
	unknown bool
	why     error
}

// lose takes a guest this process cannot serve as lost (#1450), on every interface its rules
// and its record name, and closes it. THE BOOK FIRST, then the drop: an nft that answers nothing
// certain leaves a guest this process owns, which the next sweep proves closed or closes again,
// and its detach takes off. a is the guest as found or as its record names it, none of it served;
// it replaces whatever of its key was found. The caller holds the lifecycle lock.
func (h *Host) lose(ctx context.Context, a *attached, l loss) {
	targets := make([]closeTarget, 0, len(a.interfaces())+1)
	add := func(iface string, kind Kind) {
		if ifaceRe.MatchString(iface) && !slices.Contains(targets, closeTarget{iface, kind}) {
			targets = append(targets, closeTarget{iface, kind})
		}
	}

	h.mu.Lock()

	// THE INTERFACE ITS RECORD NAMES FIRST, where it was launched, in the table its record says: a
	// flush can have taken that dispatch and left another, and it is closed first.
	if l.file != nil && (l.file.Kind == BridgePort || l.file.Kind == Routed) {
		add(l.file.Interface, l.file.Kind)
	}

	// EACH ELEMENT IN THE TABLE A SCAN FOUND IT IN, or every name in its kind's for a guest no scan
	// found.
	if len(a.dispatches) > 0 {
		for _, t := range a.dispatches {
			add(t.iface, t.kind)
		}
	} else {
		for _, iface := range a.interfaces() {
			add(iface, a.Kind)
		}
	}

	for _, t := range a.closeOn {
		add(t.iface, t.kind)
	}

	// WHAT WAS FOUND OF ITS KEY GOES INTO IT, its interfaces among its targets, so nothing of it
	// is booked twice.
	if f := h.foundOnStart[a.Key]; f != nil && f != a {
		for _, t := range f.dispatches {
			add(t.iface, t.kind)
		}

		for _, iface := range f.interfaces() {
			add(iface, f.Kind)
		}
	}

	for _, e := range []*attached{h.live[a.Key], h.foundOnStart[a.Key]} {
		if e == nil {
			continue
		}

		for _, iface := range e.interfaces() {
			if h.byIface[iface] == a.Key {
				delete(h.byIface, iface)
			}
		}
	}

	delete(h.live, a.Key)
	delete(h.foundOnStart, a.Key)

	// A NAME ANOTHER GUEST HOLDS IS THAT GUEST'S: an element for it under this key would take its
	// dispatch, and the kernel refuses one that names another chain anyway.
	targets = slices.DeleteFunc(targets, func(t closeTarget) bool {
		holder, held := h.byIface[t.iface]

		return held && holder != a.Key
	})

	for _, t := range targets {
		h.byIface[t.iface] = a.Key
	}

	// A NEW SLICE, never one a reader outside the lifecycle lock may hold (heldBeside).
	also := slices.Clone(a.also)
	for _, t := range targets {
		if t.iface != a.Interface && !slices.Contains(also, t.iface) {
			also = append(also, t.iface)
		}
	}

	a.also = also
	if l.file != nil {
		a.recorded = &closeTarget{l.file.Interface, l.file.Kind}
	}

	a.lost, a.closeOn, a.fwd, a.policy = true, targets, nil, nil
	a.listed, a.judged, a.removalOnly = true, true, false
	a.unproved, a.unknown = a.unproved || l.unproved, a.unknown || l.unknown
	a.ending = a.ending || l.ending

	if a.rec == nil {
		a.rec = newRecorder(true, true)
	}

	h.live[a.Key] = a
	h.mu.Unlock()

	if l.ending {
		h.oweEnd(a)
	}

	h.log.Error("a running guest's network rules could not be put back or served, so it is closed and reaches "+
		"nothing until they can be; this is tried again at every sweep", "guest", a.Key, "error", l.why,
		"job_ended", l.ending)

	h.closeLost(ctx, a)

	// ITS DNS CONNECTIONS GO TOO, as a quarantine's did: their translation names a resolver port the
	// kernel can give another guest's resolver, which a connection held past its reopening would reach.
	h.forgetFlows(a)
}

// closeLost writes a lost guest's drop on every interface it is closed on, in one transaction
// with the base chains, past a caller's cancellation, bounded. A failure leaves the guest booked
// lost, for the next sweep to write again.
func (h *Host) closeLost(ctx context.Context, a *attached) {
	h.mu.Lock()
	targets := slices.Clone(a.closeOn)
	h.mu.Unlock()

	// EACH INTERFACE IN TRANSACTIONS OF ITS OWN: one the kernel refuses (an element another chain
	// holds) never keeps the rest open.
	for _, t := range targets {
		if _, err := h.writeClosed(ctx, a.Key, t.iface, t.kind); err != nil {
			h.log.Error("could not close a running guest this process cannot serve; this is tried again at the "+
				"next sweep", "guest", a.Key, "interface", t.iface, "error", err)
		}
	}
}

// writeClosed writes closedScript's transactions for key on iface, each bounded on its own and past
// a caller's cancellation: the drop first, then a bridge port's cut-off, so a refusal of the cut-off
// never takes the drop with it, and a slow one never leaves the rest no time. It answers whether the
// drop itself went in, and any part's error.
func (h *Host) writeClosed(ctx context.Context, key, iface string, kind Kind) (bool, error) {
	parts := closedParts(key, iface, kind)
	errs := make([]error, 0, len(parts))
	dropped := false

	for i, part := range parts {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeLostBound)
		_, err := h.nft(closeCtx, part, "-f", "-")

		cancel()

		dropped = dropped || (i == 0 && err == nil)
		errs = append(errs, err)
	}

	return dropped, errors.Join(errs...)
}

// endSuffix names the file that says a guest's job is owed its end (#1450), beside its record:
// kept from the moment the end is owed until the guest's rules come off, so a node restarted
// before it stopped the job still stops it.
const endSuffix = ".ending"

// oweEnd says a's job is owed its end, in memory and, durably, in the file beside its record; a
// file that cannot be written is said, and the end is owed by this process all the same.
func (h *Host) oweEnd(a *attached) {
	h.mu.Lock()
	a.ending = true
	h.mu.Unlock()

	if _, err := h.files.Install(h.stateDir, a.Key+endSuffix, 0o600, func(io.Writer) error { return nil }); err != nil {
		h.log.Error("could not keep that a guest's job is owed its end, so a restart before its node stops it "+
			"forgets it; this is tried again at the next sweep", "guest", a.Key, "error", err)

		return
	}

	h.mu.Lock()
	a.endKept = true
	h.mu.Unlock()
}

// endMarked says whether the file beside a guest's record says its job is owed its end: there,
// not there, or an error, which is neither, and stops nothing until it can be told.
func (h *Host) endMarked(key string) (bool, error) {
	info, err := os.Lstat(filepath.Join(h.stateDir, key+endSuffix))

	switch {
	case err == nil && info.Mode().IsRegular() && info.Size() == 0:
		return true, nil
	case err == nil:
		return false, fmt.Errorf("egress: %s is not the file an owed end is kept in", key+endSuffix)
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}

	return false, err
}

// markedEnds is every key the state directory holds an owed end for; one it cannot read names none,
// and is said.
func (h *Host) markedEnds() []string {
	entries, err := os.ReadDir(h.stateDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		h.log.Warn("could not read which guests' jobs are owed their end", "dir", h.stateDir, "error", err)
	}

	var keys []string

	for _, e := range entries {
		key, ok := strings.CutSuffix(e.Name(), endSuffix)
		if !ok || !keyRe.MatchString(key) {
			continue
		}

		if marked, err := h.endMarked(key); err != nil || !marked {
			continue
		}

		keys = append(keys, key)
	}

	return keys
}

// keepEnds writes again the owed end of every guest this process owes one and whose file could not
// be written, and takes away the file of one an inventory proves gone that nothing here books. The
// caller holds the lifecycle lock.
func (h *Host) keepEnds(running map[string]bool) {
	h.mu.Lock()
	var owed []*attached

	booked := map[string]bool{}

	for key, a := range h.live {
		booked[key] = true

		if a.ending {
			owed = append(owed, a)
		}
	}

	for key := range h.foundOnStart {
		booked[key] = true
	}
	h.mu.Unlock()

	// WRITTEN AGAIN UNTIL IT IS DURABLE: one whose rename landed and whose sync did not is there,
	// and not yet kept.
	for _, a := range owed {
		h.mu.Lock()
		kept := a.endKept
		h.mu.Unlock()

		// AND ONE KEPT THAT HAS GONE SINCE: a restart would forget it.
		if marked, err := h.endMarked(a.Key); !kept || (err == nil && !marked) {
			h.oweEnd(a)
		}
	}

	for _, key := range h.markedEnds() {
		if !running[key] && !booked[key] {
			if err := os.Remove(filepath.Join(h.stateDir, key+endSuffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				h.log.Warn("could not take away the owed end of a guest that has gone", "guest", key, "error", err)
			}
		}
	}
}

// Ending is the guests whose jobs are owed an end, by key (#1450): listed bridge guests whose
// rules had gone and could not be put back, as this process owes them and as the files beside
// their records say, whether or not anything here books them, so a restarted node stops what the
// last one owed. The provider names each to its node, which stops its job under
// lease.EgressUnrestoredReason; each stays here until its rules come off.
func (h *Host) Ending() []string {
	keys := h.markedEnds()

	h.mu.Lock()
	for key, a := range h.live {
		if a.ending && a.Kind == BridgePort && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	h.mu.Unlock()

	slices.Sort(keys)

	return keys
}

// rewrite writes a running public guest's rules again from the host's networks as they are
// now. A failure leaves the rules it had, which keep out the networks they were written for,
// and is tried again at the next sweep.
func (h *Host) rewrite(ctx context.Context, a *attached, local hostNets) {
	if err := h.install(ctx, a, a.binding(local)); err != nil {
		h.log.Error("this host's networks changed, and a public guest's rules could not be written again for "+
			"them; this is tried again at the next sweep", "guest", a.Key, "error", err)

		return
	}

	h.log.Info("this host's networks changed, and a public guest's rules were written again for them",
		"guest", a.Key)
}

// checkGuard is checkStorageGuard with the node's guest networks read from its
// bridges' own addresses (WithGuestBridges); one that cannot be read is could-not-tell,
// and refuses.
func (h *Host) checkGuard(ctx context.Context, kind Kind, storage []netip.Prefix, guestNet netip.Prefix) error {
	var guests []netip.Prefix

	if kind != Routed && len(storage) > 0 {
		for _, name := range h.guestBridges {
			p, err := h.addrOf(name)
			if err != nil {
				return fmt.Errorf("egress: could not read the guest network of bridge %s, which the host's guard may "+
					"exempt from its storage drop, so whether it keeps guests to their storage network is not "+
					"known: %w", name, err)
			}

			guests = append(guests, p.Masked())
		}
	}

	return checkStorageGuard(ctx, h.nft, kind, storage, guestNet, guests)
}

// storageHolds answers whether the host's guard still proves a running guest's
// storage network. A guest's rules that go back by any path other than Attach (an
// adoption, a restore, a reinstall) refuse the storage network on Ceph's ports when
// it does not: the guest stays up, closed to it by its own rules, rather than marked
// on a guard that no longer holds what the mark relies on.
func (h *Host) storageHolds(ctx context.Context, key string, kind Kind, storage []netip.Prefix,
	guestNet netip.Prefix,
) bool {
	if len(storage) == 0 {
		return true
	}

	if err := h.checkGuard(ctx, kind, storage, guestNet); err != nil {
		h.log.Error("the host's guard does not prove a running guest's storage network, so its rules go back "+
			"refusing it and its home is unreachable until a sweep finds the host converged",
			"guest", key, "error", err)

		return false
	}

	return true
}

// policyOf is the policy a guest's file records: its list, and the storage network
// it reaches; an open guest's is watched, and reaches none.
func policyOf(file attachmentFile) (*Policy, error) {
	if !file.Listed {
		if len(file.Storage) > 0 {
			return nil, fmt.Errorf("egress: the policy file of %s is open and names a storage network", file.Key)
		}

		return Observe(), nil
	}

	p, err := Compile(file.Allow)
	if file.Public {
		p, err = Public(), nil
	}

	if err == nil && len(file.Deny) > 0 {
		deny := make([]netip.Prefix, 0, len(file.Deny))

		for _, raw := range file.Deny {
			pr, perr := netip.ParsePrefix(raw)
			if perr != nil {
				return nil, fmt.Errorf("egress: the recorded deny list's %q is not a prefix", raw)
			}

			deny = append(deny, pr)
		}

		p, err = p.WithDeny(deny)
	}

	if err != nil || len(file.Storage) == 0 {
		return p, err
	}

	prefixes := make([]netip.Prefix, 0, len(file.Storage))

	for _, raw := range file.Storage {
		pr, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("egress: the recorded storage network %q is not a prefix", raw)
		}

		prefixes = append(prefixes, pr)
	}

	return p.WithStorage(prefixes)
}

func prefixStrings(prefixes []netip.Prefix) []string {
	out := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		out = append(out, p.String())
	}

	return out
}

// ensureMark gives a guest with no mark one, answering whether it has one.
func (h *Host) ensureMark(a *attached) bool {
	if validMark(a.mark) {
		return true
	}

	mark, err := h.reserveMark(a.Key, 0)
	if err != nil {
		h.log.Error("could not take a mark for a running guest", "guest", a.Key, "error", err)

		return false
	}

	a.mark = mark

	return true
}

// readRules lists the three tables. One that is not there holds nothing.
func (h *Host) readRules(ctx context.Context) (heldRules, error) {
	read := func(table string) (ruleTable, error) {
		family, name, _ := strings.Cut(table, " ")

		out, err := h.nft(ctx, "", "-j", "list", "table", family, name)
		if absent(err) {
			return parseRuleTable([]byte(`{"nftables":[]}`))
		}

		if err != nil {
			return ruleTable{}, err
		}

		return parseRuleTable(out)
	}

	var (
		held heldRules
		err  error
	)

	if held.bridge, err = read(BridgePort.table()); err != nil {
		return held, err
	}

	if held.routed, err = read(Routed.table()); err != nil {
		return held, err
	}

	held.nat, err = read(natTable)

	return held, err
}

// reinstall puts a live listed guest's rules back, atomically, over whatever is left of
// them. A set that went with them is empty again, so what its names admitted must be asked
// for again, which closes rather than opens. THE JOB'S REPORT SAYS SO FIRST: this has found
// it ran open, whether or not the repair works.
func (h *Host) reinstall(ctx context.Context, a *attached, local hostNets, gone bool) {
	// RULES THIS PROCESS CLOSED ARE PUT BACK AS THEY WERE MEANT, never as rules something else
	// removed: the guest was closed, not open, meanwhile.
	if !a.closedByUs {
		h.log.Error("a running guest has lost its network rules, so a listed one has been running open and an "+
			"open routed one resolving nothing; they are being put back. Something other than billet removed "+
			"them: `nft flush ruleset`, or a firewall service that does", "guest", a.Key, "listed", a.listed)

		a.rec.incomplete()
	}

	if !a.storageOff {
		a.storageOff = !h.storageHolds(ctx, a.Key, a.Kind, a.policy.Storage(), a.gateway.Masked())
	}

	// THE SWEEP'S OWN READ, never read again: a guest on the other bridge reaches the node's cache
	// across the host, on an address that may have changed since it was launched. A listed guest
	// whose rules cannot be written is closed until they can be (#1450).
	if err := h.install(ctx, a, a.binding(local)); err != nil {
		if a.listed {
			h.closeLive(ctx, a, err, gone)

			return
		}

		h.log.Error("could not put a running open routed guest's rules back, so it resolves nothing; this is "+
			"tried again at the next sweep", "guest", a.Key, "error", err)

		return
	}

	a.admitMu.Lock()
	defer a.admitMu.Unlock()

	a.admitted = map[netip.Addr]struct{}{}
}

// ServesPublic says whether this process serves the guest of key under a public policy refusing
// exactly deny, a full workspace's egress (#1320, #1469): its rules written from it and not lost
// since. A guest it serves open or with another deny list, one it does not serve at all (an
// earlier process's, not yet restored) and one whose rules it lost are not, so could-not-tell is
// never public; one owed only its removal or whose detach was refused is no live entry at all.
// One this process closed, its rules not proved in force, is: it is still served under that
// policy, and closed is stricter.
func (h *Host) ServesPublic(key string, deny []netip.Prefix) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	a := h.live[key]

	return a != nil && !a.lost && a.policy.IsPublic() && slices.Equal(a.policy.Deny(), deny)
}

// Ready says whether a listed guest can be attached here: nil, or why not.
func (h *Host) Ready() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.notReady
}

// Attach puts p on a guest's interface, before anything can reach it: a Firecracker tap
// down and on no bridge, a workspace's veth before its VMM, each made by the caller
// (Attachment.Made). A nil p is a guest with no policy, whose interface name may still
// carry a dead guest's rules, and those are cleared: a name is reused, and the next guest
// must not inherit them.
//
// A LISTED GUEST THAT CANNOT BE ATTACHED IS AN ERROR, which refuses its launch, AND SO
// IS A ROUTED ONE, whose DNS is its resolver and whose file is its claim on its veth. AN
// OPEN BRIDGE GUEST IS NOT: it runs as it would have, its names unrecorded, and this says
// so once.
func (h *Host) Attach(ctx context.Context, a Attachment, p *Policy) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	// A ROUTED GUEST IS WATCHED, so one with no policy at all is refused: it would run with
	// no resolver and no claim on its veth.
	if p == nil && a.Kind == Routed {
		return fmt.Errorf("egress: %s is a routed guest with no policy to watch it by", a.Key)
	}

	// CLOSED, IT CHANGES NOTHING: a listed or routed guest is refused, as on a host not ready.
	if h.isClosed() {
		if p.Listed() || a.Kind == Routed {
			return h.Ready()
		}

		return nil
	}

	if !keyRe.MatchString(a.Key) {
		return fmt.Errorf("egress: %q cannot name a guest's rules", a.Key)
	}

	if !ifaceRe.MatchString(a.Interface) {
		return fmt.Errorf("egress: %q cannot name a guest's interface", a.Interface)
	}

	if err := h.clearName(ctx, a); err != nil {
		return fmt.Errorf("egress: %s still carries a guest's rules, and they could not be cleared: %w",
			a.Interface, err)
	}

	// A NODE THAT DOES NOT OWN THE TABLES CHANGES NOTHING IN THEM, and reads only the one name
	// it was given (#1297): a guest attached on a name they carry rules for would run under
	// another node's rules, a dead guest's list among them, which only their owner takes off.
	if err := h.NameFree(ctx, a.Interface, a.Kind); err != nil {
		if errors.Is(err, ErrNameHeld) {
			h.countRefused()
		}

		return err
	}

	if p == nil {
		return nil
	}

	if err := h.Ready(); err != nil {
		if p.Listed() || a.Kind == Routed {
			return err
		}

		h.warnUnwatched(err)

		return nil
	}

	if len(p.Storage()) > 0 {
		// THIS GUEST'S OWN NETWORK, which the guard's exclusion must cover: the one the
		// attach itself uses, given for a routed guest and read from the device
		// otherwise; one that cannot be read refuses, as the attach itself would.
		gateway, err := h.gatewayOf(a)
		if err != nil {
			return fmt.Errorf("egress: find the network of %s, which a storage network must not reach: %w", a.Key, err)
		}

		if err := h.checkGuard(ctx, a.Kind, p.Storage(), gateway.Masked()); err != nil {
			return err
		}
	}

	// A ROUTED GUEST'S DNS IS ITS RESOLVER, and its file its claim on its veth (#1197): one
	// that could not be watched is refused, never launched with neither.
	err := h.attach(ctx, a, p, 0)
	if err != nil && !p.Listed() && !errors.Is(err, errRulesUncertain) && a.Kind != Routed {
		h.log.Warn("could not watch a guest's DNS; its names will not be recorded", "guest", a.Key, "error", err)

		return nil
	}

	return err
}

func (h *Host) warnUnwatched(reason error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.warned {
		h.warned = true
		h.log.Warn("jobs on this node run without their names recorded", "reason", reason)
	}
}

// clearName removes whatever rules hold a's interface or its key: a dead guest's, whose
// detach failed or which an earlier process left.
//
// RULES AN EARLIER PROCESS LEFT ARE TAKEN OFF ONLY ON PROOF (#1197, #1296): this node's own,
// which its file says, or rules on an interface no device holds, which carry nothing, or one
// the caller made itself (Attachment.Made). Otherwise they may be a running guest's of another
// deployment that owned these tables before this process did, and the attach is refused rather
// than leave that guest open. EVERY ONE IS JUDGED, whichever key it carries: the attaching
// guest's own key on rules this node holds no file of is no proof they are its.
func (h *Host) clearName(ctx context.Context, a Attachment) error {
	holds := func(f *attached) bool { return slices.Contains(f.interfaces(), a.Interface) || f.Key == a.Key }

	// EVERYTHING JUDGED BEFORE ANYTHING IS TAKEN: rules found, and a live guest booked on an
	// inventory's word alone, which a key does not prove this node's (#1296).
	h.mu.Lock()

	var judged []*attached

	for _, f := range h.foundOnStart {
		if !f.removalOnly && holds(f) {
			judged = append(judged, f)
		}
	}

	for _, l := range h.live {
		if l.unproved && holds(l) {
			judged = append(judged, l)
		}
	}

	h.mu.Unlock()

	if held := h.heldBeside(a.Key, a.Interface); held != nil {
		err := heldBesideErr(ErrForeignRules, a.Interface, held)
		h.refuseForeign(held, err)

		return err
	}

	for _, f := range judged {
		if err := h.mayClearFound(f, a); err != nil {
			h.refuseForeign(f, err)

			return err
		}
	}

	h.mu.Lock()

	var stale []*attached

	// ONLY WHAT WAS JUDGED, and this node's own: a guest booked on the name since is judged at
	// the next attach.
	for key, f := range h.foundOnStart {
		if holds(f) && (f.removalOnly || slices.Contains(judged, f)) {
			stale = append(stale, h.takeLocked(key))
		}
	}

	for key, l := range h.live {
		if holds(l) && (!l.unproved || slices.Contains(judged, l)) {
			stale = append(stale, h.takeLocked(key))
		}
	}

	h.mu.Unlock()

	var errs []error

	for _, s := range stale {
		if s.fwd != nil {
			s.fwd.stop()
		}

		if err := h.remove(ctx, s); err != nil {
			errs = append(errs, err)

			// KEPT, so the next attempt finds it rather than the kernel's refusal; and rules of
			// no guest of this node's are kept as found, never as a removal, so the next attempt
			// proves their device gone again rather than delete on this one's proof.
			if slices.Contains(judged, s) {
				h.mu.Lock()
				h.bookFoundLocked(s)
				h.mu.Unlock()

				continue
			}

			h.keepForLater(s)
		}
	}

	return errors.Join(errs...)
}

// heldBeside answers which guest's rules hold iface beside another interface of theirs, a
// stale second name of their key, when taking them off for iface could take a running
// guest's rules with them, or nil for none. A guest of key itself is not asked, its own rules
// being what an attach replaces.
//
// THE NAME A GUEST RUNS ON IS PROVED, never the order nft lists names in: a guest this process
// serves runs on the one it was attached or adopted on, and its rules hold any other name
// beside it, whatever the devices. Rules this process never served run on the name their
// file records; with no readable file naming iface, they hold iface beside another name
// while any other name they dispatch holds a device, or may.
func (h *Host) heldBeside(key, iface string) *attached {
	h.mu.Lock()

	var unserved []*attached

	// THEIR NAMES READ HERE, under mu: a recovery can replace what a lost guest names while this
	// runs, outside the lifecycle lock.
	names := map[*attached][]string{}

	candidates := slices.Concat(slices.Collect(maps.Values(h.live)), slices.Collect(maps.Values(h.foundOnStart)))
	for _, x := range candidates {
		names[x] = x.interfaces()

		if x.removalOnly || x.Key == key || !slices.Contains(names[x], iface) {
			continue
		}

		if x.policy != nil {
			if x.Interface != iface {
				h.mu.Unlock()

				return x
			}

			continue
		}

		unserved = append(unserved, x)
	}

	h.mu.Unlock()

	for _, x := range unserved {
		// THE NAME ITS FILE RECORDS, WHETHER OR NOT ITS RULES STILL DISPATCH IT: a flush can take
		// the guest's own and leave a stale one, and its file is all that restores it.
		others := slices.DeleteFunc(slices.Clone(names[x]), func(name string) bool { return name == iface })

		// A READ THAT FAILED IS COULD-NOT-TELL, AND HOLDS: the file may name another name the guest
		// runs on. One read whole that is not a record never will, and is no file to restore from.
		switch file, err := h.readFile(x.Key); {
		case err == nil:
			if file.Interface == iface {
				continue
			}

			if !slices.Contains(others, file.Interface) {
				others = append(others, file.Interface)
			}
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errRecordUnparsable):
			return x
		}

		for _, other := range others {
			if present, err := h.linkPresent(other); err != nil || present {
				return x
			}
		}
	}

	return nil
}

// heldBesideErr is the refusal of iface, which held's rules hold beside another name.
func heldBesideErr(sentinel error, iface string, held *attached) error {
	return fmt.Errorf("%w: %s also dispatches to %s, whose guest may still run on %s", sentinel, iface, held.Key,
		held.Interface)
}

// ErrForeignRules says an interface carries rules an earlier process left that this
// node cannot prove are its own or carry nothing.
var ErrForeignRules = errors.New("egress: an interface carries rules this node holds no record of")

// mayClearFound answers nil when rules an earlier process left, f, may be taken off for an
// attach of a (the zero Attachment for none): this node's file names their guest, or, for
// every interface they dispatch, the caller made the device now holding it itself or no
// device holds it. A file or a device that cannot be read is could-not-tell, and refuses.
func (h *Host) mayClearFound(f *attached, a Attachment) error {
	return h.mayClearNames(f, f.interfaces(), a)
}

// mayClearNames is mayClearFound over names, f's interfaces as its caller read them: one outside the
// lifecycle lock reads them under mu, since a recovery can replace them meanwhile.
func (h *Host) mayClearNames(f *attached, names []string, a Attachment) error {
	switch own, err := h.recordOf(f.Key); {
	case err != nil:
		return fmt.Errorf("%w: %s carries the rules of %s, whose record here could not be told: %w", ErrForeignRules,
			f.Interface, f.Key, err)
	case own:
		return nil
	}

	for _, iface := range names {
		if a.Made && a.Interface == iface {
			continue
		}

		present, err := h.linkPresent(iface)
		if err != nil {
			return fmt.Errorf("%w: %s carries the rules of %s, and whether a device holds it could not be told: %w",
				ErrForeignRules, iface, f.Key, err)
		}

		if present {
			return fmt.Errorf("%w: %s carries the rules of %s, and a device holds it: another deployment's guest "+
				"may be running on it", ErrForeignRules, iface, f.Key)
		}
	}

	return nil
}

// recordOf says whether this node's state directory holds a file for the guest key: one it
// reads, or one there that it cannot read, which only this node writes in its own state
// directory. An error is could-not-tell: whether the file is there could not be read.
func (h *Host) recordOf(key string) (bool, error) {
	_, err := h.readFile(key)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}

	switch _, statErr := os.Lstat(filepath.Join(h.stateDir, key+recordSuffix)); {
	case statErr == nil:
		return true, nil
	case errors.Is(statErr, fs.ErrNotExist):
		return false, nil
	default:
		return false, errors.Join(err, statErr)
	}
}

// anyPresent says whether a device holds, or may hold, any interface a's rules dispatch:
// could-not-tell is yes.
func (h *Host) anyPresent(a *attached) bool {
	for _, iface := range a.interfaces() {
		if present, err := h.linkPresent(iface); err != nil || present {
			return true
		}
	}

	return false
}

// nameClearable answers ErrNameHeld when rules this owner found on iface would refuse an
// attach there even of a device the caller made: a record of theirs this node cannot read,
// or another interface they dispatch that a device holds. A launch given that name would be
// refused, and the next given it again, so the claim passes over it.
func (h *Host) nameClearable(iface string) error {
	h.mu.Lock()

	var found []*attached

	names := map[*attached][]string{}

	for _, f := range h.foundOnStart {
		if !f.removalOnly && slices.Contains(f.interfaces(), iface) {
			found = append(found, f)
			names[f] = f.interfaces()
		}
	}

	for _, l := range h.live {
		if l.unproved && slices.Contains(l.interfaces(), iface) {
			found = append(found, l)
			names[l] = l.interfaces()
		}
	}

	h.mu.Unlock()

	// WHAT AN ATTACH WOULD REFUSE FIRST, so the name a launch is given is one it can take.
	if held := h.heldBeside("", iface); held != nil {
		return heldBesideErr(ErrNameHeld, iface, held)
	}

	for _, f := range found {
		if err := h.mayClearNames(f, names[f], Attachment{Interface: iface, Made: true}); err != nil {
			return fmt.Errorf("%w: %w", ErrNameHeld, err)
		}
	}

	return nil
}

// ErrNameHeld says a node that does not own its network namespace's egress tables was
// given an interface name those tables carry rules for: a guest on it would run under
// another node's rules, which this node may not take off (#1297).
var ErrNameHeld = errors.New("egress: the interface carries rules in tables another node owns")

// NameFree answers nil when a guest of kind may be attached on iface as far as the
// network namespace's tables go: always for the node that owns them and has read them,
// which clears what it may and refuses the rest at its attach; and for any other, only once a read of the one
// name it was given finds no rule dispatching it, ErrNameHeld when one does. A read that
// fails is could-not-tell, another error, and refuses too. It changes nothing, and reads
// nothing else (ADR-049).
func (h *Host) NameFree(ctx context.Context, iface string, kind Kind) error {
	// THE OWNER JUDGES FROM WHAT IT FOUND, so only once it has: an owner whose scan of the
	// tables failed has nothing to clear a name by, and reads the name as any other does.
	h.mu.Lock()
	scanned := h.scanned
	h.mu.Unlock()

	if h.Owns() && scanned {
		return h.nameClearable(iface)
	}

	if !ifaceRe.MatchString(iface) {
		return fmt.Errorf("egress: %q cannot name a guest's interface", iface)
	}

	dispatching := []string{kind.table() + " guests"}
	if kind == BridgePort {
		dispatching = append(dispatching, BridgePort.table()+" ports")
	}

	for _, m := range dispatching {
		fields := strings.Fields(m)

		elements, err := h.listMap(ctx, fields[0], fields[1], fields[2])
		if err != nil {
			return fmt.Errorf("egress: whether %s carries rules in tables another node owns could not be told: %w",
				iface, err)
		}

		for _, e := range elements {
			var name string
			if err := json.Unmarshal(e.key, &name); err != nil {
				return fmt.Errorf("egress: whether %s carries rules in tables another node owns could not be told: "+
					"an interface in nft's map: %w", iface, err)
			}

			if name == iface {
				return fmt.Errorf("%w: %s, in %s's %s", ErrNameHeld, iface, fields[1], fields[2])
			}
		}
	}

	return nil
}

// refuseForeign says, and counts, an attach refused for rules mayClearFound would not
// take off.
func (h *Host) refuseForeign(a *attached, err error) {
	h.log.Error("refused a guest's network rules: the interface it was given carries rules this node holds no "+
		"record of, which may be another deployment's running guest's; `billet check` names them",
		"interface", a.Interface, "rules_of", a.Key, "error", err)

	h.countRefused()
}

// countRefused tells the node's metrics of an attach refused for rules this node may not take
// off.
func (h *Host) countRefused() {
	h.mu.Lock()
	refused := h.onRefused
	h.mu.Unlock()

	if refused != nil {
		refused()
	}
}

// kernelLinkPresent says whether a device holds iface in this thread's network
// namespace, by asking the kernel for that one name (linkByName): absence is the
// kernel's own answer that no device has it, never a name missing from a listing that may
// have been cut short. An error is could-not-tell.
func kernelLinkPresent(iface string) (bool, error) {
	if !ifaceRe.MatchString(iface) {
		return false, fmt.Errorf("egress: %q cannot name an interface", iface)
	}

	return linkByName(iface)
}

// takeLocked removes one guest from the books, answering it.
func (h *Host) takeLocked(key string) *attached {
	a := h.live[key]
	delete(h.live, key)

	if a == nil {
		a = h.foundOnStart[key]
		delete(h.foundOnStart, key)
	}

	if a != nil {
		for _, iface := range a.interfaces() {
			if h.byIface[iface] == key {
				delete(h.byIface, iface)
			}
		}
	}

	return a
}

// allocMark takes a free mark.
func (h *Host) allocMark() (uint32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.allocMarkLocked()
}

func (h *Host) allocMarkLocked() (uint32, error) {
	for range maxSlot {
		h.next = h.next%maxSlot + 1

		mark := markBase | h.next
		if _, taken := h.slots[mark]; !taken {
			h.slots[mark] = struct{}{}

			return mark, nil
		}
	}

	return 0, errors.New("egress: every mark is in use")
}

func (h *Host) freeMark(mark uint32) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.slots, mark)
}

// attach installs p's rules and starts their resolver.
//
// THE FILE BEFORE THE RULES: a process that dies between the two leaves a file
// Reconcile can throw away. The other order leaves rules nobody can say the
// policy of. RESTORING, with a mark already held for it, the file was there first and
// both are kept whatever happens: the guest is running, and they are all that say it has
// a list.
//
// THE BASE CHAINS GO IN WITH THE GUEST'S, in one transaction: a chain that nothing jumps
// to because something emptied them is a list that was not applied.
func (h *Host) attach(ctx context.Context, a Attachment, p *Policy, reserved uint32) error {
	gateway, err := h.gatewayOf(a)
	if err != nil {
		return err
	}

	// A LIST NEEDS THEM, or a guest on the other bridge loses the node's caches; an
	// open guest's chain judges nothing and never reads them. A PUBLIC GUEST IS A
	// WORKSPACE'S ALONE: a tier's bridge guest has no rules keeping it from the internal
	// ranges but the role's guard, which every public range would be read past.
	var local hostNets

	if p.IsPublic() && a.Kind != Routed {
		return fmt.Errorf("egress: %s is a %s guest, and only a workspace's egress is every public destination",
			a.Key, a.Kind)
	}

	if len(p.Deny()) > 0 && a.Kind != Routed {
		return fmt.Errorf("egress: %s is a %s guest, and a deny list is a workspace's", a.Key, a.Kind)
	}

	// A NODE THAT LEARNS ITS OWN ADDRESS AND HAS LEARNED NONE starts no routed guest that reaches
	// every public address (#1437), a full workspace or a browser session (or an open one, which
	// only a node process that predates #1469 starts): the router's own address would be among
	// them. A guest already running is restored, and refused the address once one is learned; a
	// listed guest that is not public starts.
	if reserved == 0 && a.Kind == Routed && (p.IsPublic() || !p.Listed()) && h.own.Configured() &&
		!h.own.Refuses() {
		return ErrOwnAddressUnlearned
	}

	// A WORKSPACE'S RANGES ARE MADE BEFORE ANYTHING IS INSTALLED: ones that cannot be are
	// could-not-tell, and refuse the attach rather than leave its LAN or deny list unrefused.
	if p.Listed() {
		if local, err = h.networksFor(a.Kind); err != nil {
			return err
		}

		if a.Kind == Routed {
			if _, err := workspacenet.RefusedRanges(local.onLink(), p.Deny()); err != nil {
				return err
			}
		}

		if p.IsPublic() {
			if _, err := workspacenet.PublicRanges(local.onLink()); err != nil {
				return err
			}
		}
	}

	restoring, mark := reserved != 0, reserved
	if !restoring {
		if mark, err = h.allocMark(); err != nil {
			return err
		}
	}

	// KEPT WITH THE RULES when they may be installed: the mark and the file are how
	// whoever clears them later names them.
	done, uncertain := false, false

	defer func() {
		if !done && !uncertain && !restoring {
			h.freeMark(mark)
		}
	}()

	guest := &attached{
		Attachment: a, mark: mark, listed: p.Listed(), policy: p, gateway: gateway,
		rec: newRecorder(p.Listed(), false), admitted: map[netip.Addr]struct{}{},
	}

	// ATTACH PROVED THE GUARD AND REFUSES WITHOUT IT; a restore has no launch to refuse.
	if restoring {
		guest.storageOff = !h.storageHolds(ctx, a.Key, a.Kind, p.Storage(), gateway.Masked())
	}

	guest.fwd, err = newForwarder(p, guest.rec, gateway, h.upstreamOf(a, gateway), h.log.With("guest", a.Key),
		func(ctx context.Context, addrs []netip.Addr) error { return h.admit(ctx, guest, addrs) })
	if err != nil {
		return err
	}

	defer func() {
		if !done {
			guest.fwd.stop()
		}
	}()

	if err := h.writeFile(a, p, mark); err != nil {
		return err
	}

	defer func() {
		if !done && !uncertain && !restoring {
			h.removeFile(a.Key)
		}
	}()

	b := guest.binding(local)
	b.fresh = !restoring

	if err := h.install(ctx, guest, b); err != nil {
		err = fmt.Errorf("egress: install the rules of %s: %w", a.Key, err)

		if settleErr := h.settleFailedInstall(ctx, guest, restoring); settleErr != nil {
			uncertain = true

			return fmt.Errorf("%w: %w: %w", errRulesUncertain, err, settleErr)
		}

		return err
	}

	guest.fwd.serve(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	h.live[a.Key] = guest
	h.byIface[a.Interface] = a.Key
	done = true

	return nil
}

// settleFailedInstall establishes that a failed install left nothing, by removing what
// it would have made: a transaction is all or none, so absence is proof of none. If
// that fails too the guest's rules stay on the books for its unwind, the next guest on
// its interface and the next recovery.
func (h *Host) settleFailedInstall(ctx context.Context, a *attached, restoring bool) error {
	ctx = context.WithoutCancel(ctx)

	d, err := h.dispatchOf(ctx, a)
	if err == nil {
		script := detachScript(a.Key, a.Kind, a.listed, d)

		// ONE OBJECT MISSING FAILS THE WHOLE TRANSACTION, which then removed nothing: what is
		// there goes a statement at a time, as a removal does.
		if _, err = h.nft(ctx, script, "-f", "-"); absent(err) {
			err = h.removeEachOf(ctx, script)
		}
	}

	if err == nil {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// A LAUNCH THAT FAILED STARTED NOTHING, AND IS OWED ONLY THEIR REMOVAL. A guest being restored
	// is running, and may have a list.
	h.bookFoundLocked(&attached{Attachment: a.Attachment, mark: a.mark, removalOnly: !restoring, unknown: restoring})

	return err
}

// keepForLater puts rules that would not come off back on the books, for the next guest on
// their interface and the next recovery, which owe them only their removal. Unless another
// holds their interface.
func (h *Host) keepForLater(a *attached) {
	h.mu.Lock()
	defer h.mu.Unlock()

	a.removalOnly = true

	if holder, held := h.byIface[a.Interface]; held && holder != a.Key {
		return
	}

	h.bookFoundLocked(a)
}

// admit adds addresses to a guest's set and returns once they are there. What is
// there already runs nothing, which is nearly every answer.
func (h *Host) admit(ctx context.Context, a *attached, addrs []netip.Addr) error {
	a.admitMu.Lock()
	defer a.admitMu.Unlock()

	var fresh []netip.Addr

	for _, addr := range addrs {
		if _, known := a.admitted[addr]; !known && !slices.Contains(fresh, addr) {
			fresh = append(fresh, addr)
		}
	}

	if len(fresh) == 0 {
		return nil
	}

	if len(a.admitted)+len(fresh) > maxAllowed {
		return fmt.Errorf("egress: the %d addresses a guest's names may answer are used up", maxAllowed)
	}

	if _, err := h.nft(ctx, admitScript(a.Key, a.Kind, fresh), "-f", "-"); err != nil {
		return err
	}

	for _, addr := range fresh {
		a.admitted[addr] = struct{}{}
	}

	return nil
}

// Detach removes a guest's rules once it has gone, keeping what they counted for
// Take. A failure to remove them is kept for the next launch to reuse the
// interface and for Reconcile, and is no reason to think the guest still exists.
func (h *Host) Detach(ctx context.Context, key string) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	if h.isClosed() {
		return
	}

	// RULES AN EARLIER PROCESS LEFT UNDER THIS KEY, and a live guest booked from them on an
	// inventory's word alone, come off only on the proof an attach's clearing needs (#1296): a
	// file of this node's under the key, readable or not, which only this node writes in its
	// own state directory, or no device on any interface they dispatch; whether the file is
	// there could not be told refuses. Otherwise they stay as they are, for a sweep to judge
	// again once their device has gone.
	h.mu.Lock()
	judged := h.live[key]
	if judged == nil {
		judged = h.foundOnStart[key]
	} else if !judged.unproved {
		judged = nil
	}
	h.mu.Unlock()

	proved := false

	if judged != nil && !judged.removalOnly {
		if err := h.mayClearFound(judged, Attachment{}); err != nil {
			h.log.Warn("left the rules an earlier process left under a guest's key, which this node cannot prove "+
				"its own or idle; a sweep takes them off once their device has gone", "guest", key,
				"interface", judged.Interface, "error", err)

			// A LIVE GUEST BOOKED ON THE INVENTORY'S WORD GOES BACK TO WHAT WAS FOUND, its guest
			// proved gone, for the sweeps to judge again; its report is kept once.
			h.mu.Lock()
			wasLive := h.live[key] == judged
			if wasLive {
				delete(h.live, key)
				h.bookFoundLocked(judged)
			}

			judged.detached = true

			report := judged.rec != nil && !judged.reported
			judged.reported = judged.reported || report
			h.mu.Unlock()

			if wasLive && judged.fwd != nil {
				judged.fwd.stop()
			}

			if report {
				h.keep(key, judged.rec.freeze(counts{unread: true}))
			}

			return
		}

		// PROVED BY A DEVICE'S ABSENCE unless this node's file names the guest: mayClearFound
		// has just read that file, and one it could not tell of refused above.
		own, err := h.recordOf(key)
		proved = err != nil || !own
	}

	h.mu.Lock()
	a := h.takeLocked(key)
	reserved, unrestored := h.unrestored[key]
	h.mu.Unlock()

	if a == nil {
		// AN OPEN GUEST'S CLAIM, kept while it ran with nothing of it booked, goes with it: the
		// file is this node's own, whoever owns the tables.
		file, fileErr := h.readFile(key)
		if fileErr == nil && !file.Listed && !unrestored {
			h.removeFile(key)
		}

		// RULES THAT NEVER CAME BACK ARE STILL A JOB WITH A LIST, unless its file says it was an
		// open one (a routed guest whose resolver could not be put back): its report says it
		// does not have the whole story, rather than saying nothing was watching.
		if unrestored {
			listed := fileErr != nil || file.Listed
			h.keep(key, newRecorder(listed, true).freeze(counts{unread: true}))
			h.settleGone(ctx, key)

			h.mu.Lock()
			delete(h.unrestored, key)
			h.mu.Unlock()
		}

		return
	}

	if a.fwd != nil {
		a.fwd.stop()
	}

	// A LIST NOTHING COULD SERVE STILL HAS WHAT THE KERNEL COUNTED: a guest whose
	// adoption failed, or whose file was gone, is reported as a part of the story.
	listed := h.listedOf(ctx, a)
	if a.rec == nil && (listed || a.unknown) {
		a.rec = newRecorder(true, true)
	}

	var c counts
	if listed {
		c = h.readCounts(ctx, a)
	}

	// WHATEVER WAS HELD FOR IT GOES WITH IT, so a detach asked again finds nothing and leaves the
	// report this one kept, and a mark the next guest has since been given stays that guest's.
	h.mu.Lock()
	delete(h.unrestored, key)
	delete(h.orphanMarks, key)
	h.mu.Unlock()

	if reserved != a.mark {
		h.freeMark(reserved)
	}

	if a.rec != nil && !a.reported {
		a.reported = true
		h.keep(key, a.rec.freeze(c))
	}

	if err := h.remove(ctx, a); err != nil {
		h.log.Warn("could not remove a guest's network rules; the next guest on its interface, or the "+
			"node's next recovery, removes them", "guest", key, "error", err)

		// TAKEN OFF ON A DEVICE'S ABSENCE, THEY ARE PROVED AGAIN, never removed later on this
		// proof: the device can be back by then.
		if proved {
			a.removalOnly = false

			h.mu.Lock()
			h.bookFoundLocked(a)
			h.mu.Unlock()

			return
		}

		h.keepForLater(a)
	}
}

// listedOf says whether a guest's rules are a list's: this process's to say when it
// attached them, and otherwise the kernel's, asked once, since a removal that stopped
// halfway has taken away what it would answer from.
func (h *Host) listedOf(ctx context.Context, a *attached) bool {
	if a.rec == nil && !a.judged {
		a.listed, a.judged = h.hasDenyChain(ctx, a), true
	}

	return a.listed
}

// remove deletes a guest's rules and its file, and frees its mark.
func (h *Host) remove(ctx context.Context, a *attached) error {
	if err := h.removeRules(ctx, a); err != nil {
		return err
	}

	h.removeFile(a.Key)

	return nil
}

// otherTables is what of a's drop is in a table its rules do not dispatch in (#1450); the caller
// holds mu or owns a.
func otherTables(a *attached, kind Kind) []closeTarget {
	var out []closeTarget

	for _, t := range slices.Concat(a.closeOn, a.dispatches) {
		if t.kind != kind && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}

	return out
}

// removeRules deletes a guest's rules and frees its mark, keeping its file, AND WHAT IT WAS CLOSED
// WITH IN THE OTHER TABLE (#1450): a drop written on its record's interface there, which nothing
// else would take off.
func (h *Host) removeRules(ctx context.Context, a *attached) error {
	h.mu.Lock()
	elsewhere := otherTables(a, a.Kind)
	h.mu.Unlock()

	// THE OTHER TABLE FIRST: its own table's removal frees the guest's mark, which a failure after
	// it would free again on the next try, when another guest can hold it.
	for _, t := range elsewhere {
		other := &attached{Attachment: Attachment{Key: a.Key, Interface: t.iface, Kind: t.kind}, judged: true,
			listed: true, rec: a.rec}
		if err := h.removeRulesIn(ctx, other, false); err != nil {
			return err
		}
	}

	return h.removeRulesIn(ctx, a, true)
}

// removeRulesIn deletes a guest's rules in the table of its kind and, when shared, what the nat
// table holds of it and its marks: the other table's pass (shared false) takes that table's objects
// alone, so a mark is freed once, by the last pass, and only once everything else of it is gone.
func (h *Host) removeRulesIn(ctx context.Context, a *attached, shared bool) error {
	// RULES NO RECORD SAYS WERE OPEN TAKE A LIST'S OBJECTS WITH THEM, whatever their deny
	// chain says: a flush that stopped partway can take the chain and leave the sets, which a
	// later list under the key would add to. What is not there goes a statement at a time.
	listed := h.listedOf(ctx, a)
	if !listed && a.policy == nil {
		file, err := h.readFile(a.Key)
		listed = err != nil || file.Listed
	}

	// WHAT DISPATCHES TO IT, READ JUST BEFORE: nothing else of this process changes the maps
	// while its caller holds the lifecycle lock, and no other process does while this one owns
	// the tables. A listing that cannot be read is could-not-tell, and removes nothing.
	d, err := h.dispatchOf(ctx, a)
	if err != nil {
		return fmt.Errorf("egress: remove the rules of %s: %w", a.Key, err)
	}

	if !shared {
		d.jobs, d.owners = nil, nil
	}

	script := detachScript(a.Key, a.Kind, listed, d)

	if !shared {
		lines := slices.DeleteFunc(strings.Split(script, "\n"), func(line string) bool {
			return strings.Contains(line, natTable)
		})
		script = strings.Join(lines, "\n")
	}

	if _, err := h.nft(ctx, script, "-f", "-"); err != nil {
		// ONE OBJECT MISSING FAILS THE WHOLE TRANSACTION, so rules someone else removed
		// would never come off, and every launch drawing their interface would be refused
		// for them. What is there goes one at a time, and what is not is what was asked.
		if !absent(err) {
			return fmt.Errorf("egress: remove the rules of %s: %w", a.Key, err)
		}

		if err := h.removeEachOf(ctx, script); err != nil {
			return fmt.Errorf("egress: remove the rules of %s: %w", a.Key, err)
		}
	}

	if !shared {
		return nil
	}

	// ITS MARKS, the booked one and any the kernel dispatched to it under another number (one
	// found with none, or a restore's), their connections and their slots with them, but for a
	// mark another guest's element still keys, which is still that guest's (#1296).
	for _, mark := range append([]uint32{a.mark, a.pendingMark}, d.marks()...) {
		if !validMark(mark) || slices.Contains(d.othersMarks, mark) {
			continue
		}

		h.forgetFlows(&attached{Attachment: a.Attachment, mark: mark})
		h.freeMark(mark)
	}

	return nil
}

// dispatchOf reads which elements of the namespace's keyed maps dispatch to a's chains now:
// a removal deletes those and no other, since the kernel deletes an element by its key alone
// (detachScript). A map that is not there holds nothing; one that cannot be read is an error.
func (h *Host) dispatchOf(ctx context.Context, a *attached) (dispatch, error) {
	var d dispatch

	family, name, _ := strings.Cut(a.Kind.table(), " ")
	natFamily, natName, _ := strings.Cut(natTable, " ")

	ifaces := func(m, target string) ([]string, map[string]string, error) {
		elements, err := h.listMap(ctx, family, name, m)
		if err != nil {
			return nil, nil, err
		}

		var mine []string

		all := map[string]string{}

		for _, e := range elements {
			var iface string
			if err := json.Unmarshal(e.key, &iface); err != nil || !ifaceRe.MatchString(iface) {
				return nil, nil, fmt.Errorf("egress: an interface in nft's %s map is not one: %s", m, e.key)
			}

			all[iface] = e.target
			if e.target == target {
				mine = append(mine, iface)
			}
		}

		return mine, all, nil
	}

	marks := func(family, table, m, target string) ([]uint32, error) {
		elements, err := h.listMap(ctx, family, table, m)
		if err != nil {
			return nil, err
		}

		var mine []uint32

		for _, e := range elements {
			var mark uint32
			if err := json.Unmarshal(e.key, &mark); err != nil {
				return nil, fmt.Errorf("egress: a mark in nft's %s map: %w", m, err)
			}

			// NO TARGET NAMES NONE OF THEM MINE: a verdict nft lists without one is another's.
			if target != "" && e.target == target {
				mine = append(mine, mark)
			} else if !slices.Contains(d.othersMarks, mark) {
				d.othersMarks = append(d.othersMarks, mark)
			}
		}

		return mine, nil
	}

	var (
		guests, ports map[string]string
		err           error
	)

	if d.guests, guests, err = ifaces("guests", "job_"+a.Key); err != nil {
		return d, err
	}

	if a.Kind == BridgePort {
		if d.ports, ports, err = ifaces("ports", "fwd_"+a.Key); err != nil {
			return d, err
		}

		// A BRIDGE PORT IS REFUSED AT THE IP LAYER FOR AS LONG AS ANY GUEST'S RULES HOLD ITS
		// NAME: its own interface and every one it dispatched, unless another guest's chain
		// holds that name now in either map, which a flush that stopped partway can leave
		// one of.
		held, err := h.listSet(ctx, Routed.table(), "bridge_ports")
		if err != nil {
			return d, err
		}

		for _, iface := range slices.Concat(a.interfaces(), d.guests, d.ports) {
			job, inGuests := guests[iface]
			fwd, inPorts := ports[iface]

			if (inGuests && job != "job_"+a.Key) || (inPorts && fwd != "fwd_"+a.Key) ||
				!slices.Contains(held, iface) || slices.Contains(d.bridgePorts, iface) {
				continue
			}

			d.bridgePorts = append(d.bridgePorts, iface)
		}
	}

	if d.replies, err = marks(family, name, "replies", "reply_"+a.Key); err != nil {
		return d, err
	}

	// THE OTHER FAMILY'S REPLIES TOO, whose every mark is another guest's: a guest's reply
	// chain is in its own family's table alone.
	other := Routed
	if a.Kind == Routed {
		other = BridgePort
	}

	otherFamily, otherName, _ := strings.Cut(other.table(), " ")
	if _, err = marks(otherFamily, otherName, "replies", ""); err != nil {
		return d, err
	}

	if d.jobs, err = marks(natFamily, natName, "jobs", "dns_"+a.Key); err != nil {
		return d, err
	}

	if d.owners, err = marks(natFamily, natName, "owners", "own_"+a.Key); err != nil {
		return d, err
	}

	return d, nil
}

// listSet is the interface names a set of table holds, none if it is not there.
func (h *Host) listSet(ctx context.Context, table, set string) ([]string, error) {
	family, name, _ := strings.Cut(table, " ")

	out, err := h.nft(ctx, "", "-j", "list", "set", family, name, set)
	if err != nil {
		if absent(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("could not read this node's firewall tables: %w", err)
	}

	raw, err := one(out, "set")
	if err != nil {
		return nil, err
	}

	var listed struct {
		Elem []json.RawMessage `json:"elem"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, fmt.Errorf("egress: read nft's %s set: %w", set, err)
	}

	names := make([]string, 0, len(listed.Elem))

	for _, e := range listed.Elem {
		var iface string
		if err := json.Unmarshal(e, &iface); err != nil {
			return nil, fmt.Errorf("egress: an element of nft's %s set is not an interface: %s", set, e)
		}

		names = append(names, iface)
	}

	return names, nil
}

// removeEachOf runs a removal a statement at a time, taking absence as done.
func (h *Host) removeEachOf(ctx context.Context, script string) error {
	for line := range strings.SplitSeq(strings.TrimSpace(script), "\n") {
		if _, err := h.nft(ctx, line+"\n", "-f", "-"); err != nil && !absent(err) {
			return err
		}
	}

	return nil
}

// forgetFlows deletes a guest's DNS connections, whose translation outlives the rule
// that made them. Failing to leaves a socket the guest holds reaching its old resolver's
// port until the connection expires, which the kernel can have given another guest's.
func (h *Host) forgetFlows(a *attached) {
	// ZERO IS EVERY CONNECTION NOBODY MARKED, and a guest found with no mark has none to forget.
	if !validMark(a.mark) {
		return
	}

	if err := h.forget(a.mark); err != nil {
		h.log.Error("could not delete a guest's DNS connections, so a socket it holds may reach whatever now "+
			"listens on its old resolver's port until they expire", "guest", a.Key, "error", err)
	}
}

// quarantine sends an open routed guest's DNS nowhere, for one this process cannot serve (a
// listed guest it cannot serve is lost, closed whole). One whose mark nothing could say has its
// chain closed too, since that chain marks its DNS with
// a mark no redirect now names, and it would reach dnsmasq.
func (h *Host) quarantine(ctx context.Context, a *attached) {
	script := baseScript()

	if !validMark(a.mark) {
		// A MARK THAT CANNOT BE TAKEN STILL CLOSES THE GUEST: its drop needs none, and goes in on
		// its own rather than leave the rules it had in force.
		if !h.ensureMark(a) {
			if _, err := h.nft(ctx, script+closedScript(a.Key, a.Interface, a.Kind), "-f", "-"); err != nil {
				h.log.Error("could not close a guest this process cannot serve, so the rules it had stay in force",
					"guest", a.Key, "error", err)
			}

			return
		}

		script += closedScript(a.Key, a.Interface, a.Kind)
	}

	if _, err := h.nft(ctx, script+quarantineScript(a.Key, a.mark), "-f", "-"); err != nil {
		h.log.Error("could not stop a guest's DNS going to a resolver this process does not hold, so if the "+
			"kernel gives that port to another guest's resolver it would answer this guest", "guest", a.Key,
			"error", err)
	}

	h.forgetFlows(a)
}

// hasDenyChain reports whether a guest's rules are a list's. A listing that failed
// some other way than absence reads as listed, which is the reading that keeps a
// guest closed.
func (h *Host) hasDenyChain(ctx context.Context, a *attached) bool {
	family, name, _ := strings.Cut(a.Kind.table(), " ")
	_, err := h.nft(ctx, "", "list", "chain", family, name, "deny_"+a.Key)

	return !absent(err)
}

// readCounts reads what the kernel counted of a listed guest. A part that could
// not be read says so, and is never read as nothing refused.
func (h *Host) readCounts(ctx context.Context, a *attached) counts {
	family, name, _ := strings.Cut(a.Kind.table(), " ")

	var c counts

	read := func(prefix string, into *int64) {
		out, err := h.nft(ctx, "", "-j", "list", "counter", family, name, prefix+"_"+a.Key)
		if err == nil {
			*into, err = parseCounter(out)
		}

		if err != nil {
			c.unread = true

			h.log.Warn("could not read what a guest was refused", "guest", a.Key, "counter", prefix, "error", err)
		}
	}

	read("denied_c", &c.denied)
	read("outside_c", &c.outside)
	read("ipv6_c", &c.ipv6)

	out, err := h.nft(ctx, "", "-j", "list", "set", family, name, "denied_"+a.Key)
	if err == nil {
		c.destinations, err = parseDeniedSet(out)
	}

	if err != nil {
		c.unread = true

		h.log.Warn("could not read where a guest was refused", "guest", a.Key, "error", err)
	}

	// A FULL SET HAS STOPPED NOTICING, so a guest could hide its later destinations
	// behind decoys: the packets still count, and the list is a lower bound.
	if len(c.destinations) >= MaxDenied {
		c.unread = true
	}

	return c
}

func (h *Host) keep(key string, rec Record) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if _, held := h.done[key]; !held {
		h.order = append(h.order, key)
	}

	h.done[key] = rec

	for len(h.order) > maxKeptRecords {
		delete(h.done, h.order[0])
		h.order = h.order[1:]
	}
}

// Take is what a guest's rules and resolver saw, once, after its Detach. False is
// a guest with nothing to say: never attached, or already taken.
func (h *Host) Take(key string) (Record, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	rec, ok := h.done[key]
	if ok {
		h.dropLocked(key)
	}

	return rec, ok
}

// Refused is what a guest's resolver has refused it so far (#1513), most asked first, and
// whether that is a lower bound, read without detaching it: a running guest's from its
// recorder, or a detached one's from the record kept for it, which stays to be taken. A guest
// whose rules this process found or lost has a recorder that says it did not watch from the
// start, so its names are a lower bound. False is could-not-tell, never nothing refused: a
// guest not attached here, one whose rules were found with nothing to record them, or one
// between its detach and its record's keeping.
func (h *Host) Refused(key string) ([]Refused, bool, bool) {
	// ITS RECORDER READ UNDER mu, where every write of a live guest's is: a detach writes one
	// only once it has taken the guest out of live. A KEPT RECORD IS CLONED UNDER IT TOO, so a
	// Take after it hands its caller an array nothing here still reads.
	h.mu.Lock()
	a := h.live[key]

	var rec *recorder
	if a != nil {
		rec = a.rec
	}

	kept, held := h.done[key]
	if held {
		kept.Refused = slices.Clone(kept.Refused)
	}
	h.mu.Unlock()

	switch {
	case rec != nil:
		names, incomplete := rec.refusedNow()

		return names, incomplete, true
	case a == nil && held:
		return kept.Refused, kept.Incomplete, true
	default:
		return nil, false, false
	}
}

// Forget drops what a guest's rules saw, for a guest no report is owed for.
func (h *Host) Forget(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.dropLocked(key)
}

func (h *Host) dropLocked(key string) {
	delete(h.done, key)

	if i := slices.Index(h.order, key); i >= 0 {
		h.order = slices.Delete(h.order, i, i+1)
	}
}

// Reconcile judges the rules an earlier process left, given every instance a
// List that succeeded just showed, keeping nothing this process attached in
// question: a launch can have attached since that List, and it is not this
// function's to undo. So it reads only what was found at the start, and a guest
// stays there until it has been judged: one that could not be served is tried
// again at the next recovery, staying closed until then.
//
//   - A guest no List shows is gone, and so are its rules, if it has a file here;
//     rules with none may be another deployment's, and wait for their name to be
//     reused or their owner.
//   - A running listed guest keeps its sets and its mark, and gets a new resolver: its
//     rules go in again over whatever is left of them, in one transaction, so it does
//     not matter what is.
//   - A running open guest is handed back to dnsmasq: nothing says what it asked
//     before now, and its flows are not followed across a handover either.
//   - A running guest whose file cannot be read, or whose list cannot be served, is
//     lost (#1450): closed whole by a drop this process books before it writes and
//     proves at every sweep, its record read again at every recovery until it can be
//     served, and its rules taken off once it has gone. A CI job whose rules had gone
//     and cannot come back is owed its end (Ending). With no file at all and no deny
//     chain, an open guest's rules are removed, as they would have been.
func (h *Host) Reconcile(ctx context.Context, running map[string]bool) {
	// THE NODE'S OWN ADDRESS IS ASKED FIRST, outside every lock (#1437): a probe waits on the
	// network for up to five seconds, and what it adds is refused by the sweep below.
	h.own.Learn(ctx)

	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	if h.isClosed() {
		return
	}

	// A CONVERGE CAN HAVE PUT RIGHT WHAT WAS WRONG, with no process starting to notice,
	// AND THE OWNER OF THIS NAMESPACE'S TABLES CAN HAVE GONE (#1197).
	if h.Ready() != nil {
		h.prepareLocked(ctx)
	}

	// AND EVERY SWEEP OF AN OWNER, ready or not (a flushed guard), since a device can go
	// after its prepare.
	if h.Owns() {
		h.clearForeignGone(ctx)
	}

	// WHAT WAS LOST BEFORE THIS RECOVERY, tried again after what is found is judged: one lost by
	// that judgement has just been tried.
	h.mu.Lock()
	scanned := h.scanned
	found := slices.Collect(maps.Values(h.foundOnStart))
	lost := slices.DeleteFunc(slices.Collect(maps.Values(h.live)), func(a *attached) bool { return !a.lost })
	h.mu.Unlock()

	if !scanned {
		return
	}

	for _, a := range found {
		h.reconcileOne(ctx, a, running[a.Key])
	}

	h.tendLost(ctx, lost, running)
	h.judgeFilesWithoutRules(ctx, running)
	h.verify(ctx)
	h.keepEnds(running)
}

// takeFound takes a guest off the books for judging it, unless it has already gone from them.
func (h *Host) takeFound(a *attached) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.foundOnStart[a.Key] != a {
		return false
	}

	h.takeLocked(a.Key)

	return true
}

func (h *Host) reconcileOne(ctx context.Context, a *attached, running bool) {
	if a.removalOnly {
		if h.takeFound(a) {
			h.removeOrKeep(ctx, a)
		}

		return
	}

	// A GUEST WHOSE DETACH WAS ASKED HAS ENDED, whatever an inventory taken before it said:
	// its rules are judged as an ended guest's, and come off only on the proof those need.
	running = running && !a.detached

	file, err := h.readFile(a.Key)

	switch {
	case !running && err == nil:
		if h.takeFound(a) {
			h.removeOrKeep(ctx, a)
		}
	case !running:
	case err == nil && (file.Listed || a.Kind == Routed):
		// A LISTED GUEST, AND AN OPEN ROUTED ONE, whose only resolver is the one billet gives
		// it (#1307). WHETHER A LIST'S RULES HAD GONE is read before they are put back: a CI
		// job's are owed its end when they had and cannot come back (#1450).
		// ITS OWN PATH, ON ITS RECORDED INTERFACE AND TABLE.
		gone := file.Listed && file.Kind == BridgePort && h.recordedPathGone(ctx, a.Key, file.Interface)

		if adoptErr := h.adopt(ctx, a, file); adoptErr != nil {
			h.unserved(ctx, a, file, gone, adoptErr)
		}
	case err == nil && openBridge(file):
		// AN OPEN BRIDGE GUEST STILL RUNNING has its rules handed back and keeps its file, its
		// claim on its interface until it has ended, as a handover leaves it (#1197).
		if h.takeFound(a) {
			h.handBack(ctx, a)
		}
	case err == nil:
		// A RECORD THAT SAYS NEITHER A LIST NOR A WHOLE OPEN BRIDGE GUEST is no permission to open
		// anything: lost, closed whole (#1450).
		if h.takeFound(a) {
			h.lose(ctx, a, loss{file: &file, unknown: true,
				why: errors.New("egress: its record names no list and no bridge guest's interface")})
		}
	case h.anyDenyChain(ctx, a) || h.hasPorts(ctx, a):
		// A CUT-OFF ALONE IS NO PROOF OF A LIST, a close of this node's writes one, so nothing is owed
		// its end for it.
		deny := h.anyDenyChain(ctx, a)
		// RULES WITH NO RECORD OF THEIR POLICY, which nothing can serve: lost, closed whole, a
		// workspace's because it may be a public one, and a list's because nothing can say what
		// it may resolve (a deny chain, or a port cut off, is only ever a list's). Its rules were a
		// list's all along, so its job is not ended for them.
		// BOOKED ON THE INVENTORY'S WORD ALONE when no file of this node's is there: a detach
		// takes these rules off only on the proof found rules need (#1296).
		own, ownErr := h.recordOf(a.Key)

		if h.takeFound(a) {
			h.lose(ctx, a, loss{unproved: ownErr != nil || !own, unknown: !deny, why: err})
		}
	case errors.Is(err, fs.ErrNotExist) && h.closedHere(ctx, a):
		// A DROP THIS NODE WRITES, with no record behind it: what was closed stays closed, and is
		// proved at every sweep (#1450).
		if h.takeFound(a) {
			h.lose(ctx, a, loss{unproved: true, why: err})
		}
	case errors.Is(err, fs.ErrNotExist):
		// NOT ON THE INVENTORY'S WORD (#1296): a guest of this key that runs says nothing of
		// which interface it holds, so the rules come off only on proof no device holds theirs.
		if err := h.mayClearFound(a, Attachment{}); err != nil {
			h.log.Warn("left the rules an earlier process left under a running guest's key, which this node cannot "+
				"prove its own or idle", "guest", a.Key, "interface", a.Interface, "error", err)

			return
		}

		if h.takeFound(a) {
			if err := h.remove(ctx, a); err != nil {
				h.log.Warn("could not remove the network rules an earlier process left", "guest", a.Key, "error", err)

				h.mu.Lock()
				h.bookFoundLocked(a)
				h.mu.Unlock()
			}
		}
	default:
		// A RECORD THAT CANNOT BE READ BEHIND NO DENY CHAIN may be an open guest's or a list's that
		// lost its rules, and nothing can say it is not a public workspace: lost, closed whole, and
		// its record read again at every sweep. Nothing says its rules had gone, so its job is not
		// ended for them.
		// AND ON PROOF ALONE ITS OWN: a record there that could not be read is this node's, and
		// one whose presence could not be told is not, so its detach asks for the proof found
		// rules need (#1296).
		own, ownErr := h.recordOf(a.Key)

		if h.takeFound(a) {
			h.lose(ctx, a, loss{unknown: true, unproved: ownErr != nil || !own, why: err})
		}
	}
}

// openBridge says a record is a whole open bridge guest's: open, naming nothing only a list has, of
// a bridge's kind, on an interface a rule can name. Only that hands a closed guest's rules back: a
// record whose listed field is missing reads as open, and its list says otherwise.
func openBridge(file attachmentFile) bool {
	return !file.Listed && len(file.Allow) == 0 && len(file.Storage) == 0 && !file.Public && len(file.Deny) == 0 &&
		file.Kind == BridgePort && ifaceRe.MatchString(file.Interface)
}

// recordedPathGone says whether a CI job's own rules on its recorded interface had gone: its element
// there no longer jumps to its job chain, or that chain or its deny chain holds nothing. Its drop, which
// only this node writes, is a close, never rules gone. A listing that cannot be read says they had not:
// what it decides is a job's end, which a guess must not owe.
func (h *Host) recordedPathGone(ctx context.Context, key, iface string) bool {
	held, err := h.readRules(ctx)
	if err != nil {
		h.log.Warn("could not tell whether a guest's own rules had gone", "guest", key, "error", err)

		return false
	}

	bridge := held.bridge
	if bridge.maps["guests"][fmt.Sprintf("%q", iface)] != "job_"+key {
		return true
	}

	if held.closedShape(key, BridgePort) {
		return !held.ingressClosed(key, iface, BridgePort)
	}

	return bridge.rules["job_"+key] == 0 || bridge.rules["deny_"+key] == 0 ||
		!bridge.hookedAs("prerouting", "filter", "prerouting")
}

// ingressOf says whether iface's element in kind's table jumps to key's job chain. A listing that
// cannot be read says it does: what it decides is a job's end, which a guess must not owe.
func (h *Host) ingressOf(ctx context.Context, key, iface string, kind Kind) bool {
	family, table, _ := strings.Cut(kind.table(), " ")

	elements, err := h.listMap(ctx, family, table, "guests")
	if err != nil {
		h.log.Warn("could not tell whether a guest's interface still dispatches to its rules", "guest", key,
			"error", err)

		return true
	}

	name := fmt.Sprintf("%q", iface)

	return slices.ContainsFunc(elements, func(e mapElement) bool {
		return string(e.key) == name && e.target == "job_"+key
	})
}

// closedHere says whether a's job chain, in any table a scan found it dispatched in, is the drop
// closedScript writes, whatever else of its dispatch stands: only this node closes a guest that way,
// and verify proves or repairs the rest. A listing that cannot be read says nothing.
func (h *Host) closedHere(ctx context.Context, a *attached) bool {
	held, err := h.readRules(ctx)
	if err != nil {
		return false
	}

	kinds := make([]Kind, 0, len(a.dispatches)+1)
	kinds = append(kinds, a.Kind)

	for _, t := range a.dispatches {
		kinds = append(kinds, t.kind)
	}

	return slices.ContainsFunc(kinds, func(kind Kind) bool { return held.closedShape(a.Key, kind) })
}

// heldByAnother answers an error when iface is booked to a guest other than key's: rules put on it
// for key would take that guest's dispatch.
func (h *Host) heldByAnother(key, iface string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if holder, held := h.byIface[iface]; held && holder != key {
		return fmt.Errorf("egress: %s is %s's, and is not %s's to serve on", iface, holder, key)
	}

	return nil
}

// anyDenyChain is hasDenyChain in every table a scan found the guest dispatched in, not only its
// first: a stale element in the other table names that table first.
func (h *Host) anyDenyChain(ctx context.Context, a *attached) bool {
	if h.hasDenyChain(ctx, a) {
		return true
	}

	for _, t := range a.dispatches {
		if t.kind != a.Kind && h.hasDenyChain(ctx, &attached{Attachment: Attachment{Key: a.Key, Kind: t.kind}}) {
			return true
		}
	}

	return false
}

// hasPorts says whether a's key holds a bridge port's cut-off, which only a listed guest has. A
// listing that failed reads as one, which keeps a guest closed.
func (h *Host) hasPorts(ctx context.Context, a *attached) bool {
	elements, err := h.listMap(ctx, "bridge", "billet_egress", "ports")
	if err != nil {
		return true
	}

	return slices.ContainsFunc(elements, func(e mapElement) bool { return e.target == "fwd_"+a.Key })
}

// unserved settles a guest found with a record whose adoption failed: a list's is lost, closed
// whole, and an open routed one (a browser session an older node started) has its DNS sent
// nowhere, as it always has, staying found to be adopted at the next recovery. gone says a CI
// job's rules had gone before this, so its job is owed its end.
func (h *Host) unserved(ctx context.Context, a *attached, file attachmentFile, gone bool, why error) {
	if file.Listed {
		h.lose(ctx, a, loss{file: &file, ending: gone, why: why})

		return
	}

	h.log.Error("could not serve a running open routed guest, so its DNS goes nowhere and it resolves nothing",
		"guest", a.Key, "error", why)

	h.mu.Lock()
	a.listed, a.judged = false, true
	if a.rec == nil {
		a.rec = newRecorder(false, true)
	}
	h.mu.Unlock()

	h.quarantine(ctx, a)
}

// tendLost tries again each guest lost before this recovery: one that has gone has its rules
// taken off as found rules' are, one whose record now reads is served from it, and the rest stay
// closed, which verify proves. The caller holds the lifecycle lock.
func (h *Host) tendLost(ctx context.Context, lost []*attached, running map[string]bool) {
	for _, a := range lost {
		h.mu.Lock()
		current := h.live[a.Key] == a && a.lost
		h.mu.Unlock()

		if !current {
			continue
		}

		file, err := h.readFile(a.Key)

		// GONE AS A FOUND GUEST IS: every lost guest is one an earlier process left, so an inventory
		// that does not show it proves it gone, and its rules come off when this node's record names
		// it; with none they go back to what was found, for the proof rules found need.
		if !running[a.Key] || a.detached {
			h.mu.Lock()
			h.takeLocked(a.Key)
			a.lost = false
			h.mu.Unlock()

			if err == nil {
				h.removeOrKeep(ctx, a)

				continue
			}

			h.mu.Lock()
			a.removalOnly = false
			if _, booked := h.foundOnStart[a.Key]; !booked {
				h.bookFoundLocked(a)
			}
			h.mu.Unlock()

			continue
		}

		switch {
		case err == nil && (file.Listed || file.Kind == Routed):
			// ITS RECORD READ NOW, IT IS CLOSED ON THE INTERFACE IT NAMES TOO: one a first loss could not
			// read may name another than its rules did. One it is closed on already is left to verify.
			if adoptErr := h.adopt(ctx, a, file); adoptErr != nil {
				h.mu.Lock()
				named := slices.Contains(a.closeOn, closeTarget{file.Interface, file.Kind})
				h.mu.Unlock()

				if !named {
					// ITS RECORDED INTERFACE UNDISPATCHED UNTIL NOW: a CI job open there is owed its end.
					gone := file.Listed && file.Kind == BridgePort &&
						!h.ingressOf(ctx, a.Key, file.Interface, file.Kind)

					h.lose(ctx, a, loss{file: &file, ending: gone, why: adoptErr})

					continue
				}

				// A CI JOB WHOSE DROP HAD GONE FROM ITS RECORDED INTERFACE is owed its end (verify writes
				// the drop again).
				if file.Listed && file.Kind == BridgePort && !h.ingressOf(ctx, a.Key, file.Interface, file.Kind) {
					h.oweEnd(a)
				}

				h.log.Warn("a running guest this process cannot serve is still lost, and stays closed", "guest", a.Key,
					"error", adoptErr)
			}
		case err == nil && openBridge(file):
			// AN OPEN BRIDGE GUEST, AS ITS RECORD NOW SAYS, is handed back to dnsmasq, its claim kept.
			h.mu.Lock()
			h.takeLocked(a.Key)
			a.lost = false
			h.mu.Unlock()

			h.handBack(ctx, a)
		}
	}
}

func (h *Host) removeOrKeep(ctx context.Context, a *attached) {
	if err := h.remove(ctx, a); err != nil {
		h.log.Warn("could not remove the network rules an earlier process left", "guest", a.Key, "error", err)
		h.keepForLater(a)
	}
}

// adopt gives a running listed guest, or an open routed one, a new resolver, and its rules
// again over whatever is left of them, in one transaction: a set keeps what it holds, so what
// its names admitted stays admitted, and what has gone comes back. a is the guest as found, or
// as lost (#1450), whose drop the rules replace. One it cannot serve is an error, and changes
// nothing of a's books: its caller closes it.
func (h *Host) adopt(ctx context.Context, a *attached, file attachmentFile) error {
	// A NEW MARK IS NOT THE GUEST'S UNTIL ITS RULES COMMIT: what is left of them marks DNS with
	// another, which a quarantine under this one would not stop, so until then a stays without.
	mark, reserved, submitted := a.mark, false, false

	// A MARK AN EARLIER TRY GAVE nft IS TRIED AGAIN, never another beside it.
	if !validMark(mark) && validMark(a.pendingMark) {
		mark = a.pendingMark
	}

	if !validMark(mark) {
		var err error
		if mark, err = h.reserveMark(a.Key, file.Mark); err != nil {
			return fmt.Errorf("egress: take a mark for %s: %w", a.Key, err)
		}

		reserved = true
	}

	// A MARK TAKEN HERE IS GIVEN BACK WHEN NOTHING CAME OF IT, or each failed try would hold another.
	// AND ONE GIVEN TO nft IS KEPT BY THE GUEST: nft failing is no proof its rules did not commit.
	fail := func(what string, err error) error {
		switch {
		case reserved && submitted:
			h.mu.Lock()
			a.pendingMark = mark
			h.mu.Unlock()
		case reserved:
			h.mu.Lock()
			delete(h.unrestored, a.Key)
			h.mu.Unlock()
			h.freeMark(mark)
		}

		return fmt.Errorf("egress: %s %s: %w", what, a.Key, err)
	}

	p, err := policyOf(file)
	if err != nil {
		return fail("read the list of", err)
	}

	attachment, err := file.attachment()
	if err != nil {
		return fail("read the policy file of", err)
	}

	// THE KIND THE KERNEL DISPATCHES ON, AND THE INTERFACE THE FILE RECORDS, which is where the
	// guest was launched: its dispatch there is put back if a flush took it, and every other
	// name its rules hold stays booked as theirs.
	also := slices.DeleteFunc(a.interfaces(), func(iface string) bool { return iface == attachment.Interface })

	// THE RECORD'S KIND WHERE ITS OWN INTERFACE DISPATCHES IN IT, or this process closed it there: a
	// stale element in the other table never decides which table the guest is served in.
	h.mu.Lock()
	recorded := slices.Contains(slices.Concat(a.dispatches, a.closeOn), closeTarget{file.Interface, file.Kind})
	h.mu.Unlock()

	attachment.Kind = a.Kind
	if recorded {
		attachment.Kind = file.Kind
	}

	// A RECORD FOUND ON ANOTHER KIND'S DISPATCH IS NEVER SERVED THERE: a bridge guest's rules carry
	// none of a workspace's refusal, its deny list or its level, and a bridge port's frames never
	// reach the routed table. Only a state billet never writes puts one there, so it is refused
	// before anything is written, its record kept as it was, and the guest closed on both.
	if file.Kind != attachment.Kind {
		return fail("serve", fmt.Errorf("egress: %s is recorded as a %s guest and dispatched as a %s guest", a.Key,
			file.Kind, attachment.Kind))
	}

	if err := h.heldByAnother(a.Key, attachment.Interface); err != nil {
		return fail("serve", err)
	}

	gateway, err := h.gatewayOf(attachment)
	if err != nil {
		return fail("find the gateway of", err)
	}

	// A LIST NEEDS THEM, as an attach's does; an open guest's chain never reads them.
	var local hostNets

	if file.Listed {
		if local, err = h.networksFor(attachment.Kind); err != nil {
			return fail("read the host's addresses for", err)
		}
	}

	// A LOST GUEST'S OWED END STAYS OWED, and a drop it had in the other table stays its own to
	// take off at its removal.
	h.mu.Lock()
	ending, elsewhere := a.ending, otherTables(a, attachment.Kind)
	h.mu.Unlock()

	guest := &attached{
		Attachment: attachment, also: also,
		mark: mark, listed: file.Listed, policy: p, gateway: gateway, ending: ending, closeOn: elsewhere,
		rec: newRecorder(file.Listed, true), admitted: map[netip.Addr]struct{}{},
	}

	// THE FILE KEEPS THE STORAGE NETWORK, so a guard converged since puts it back at
	// the next start; the rules carry it only on a guard that proves it now.
	guest.storageOff = !h.storageHolds(ctx, a.Key, attachment.Kind, p.Storage(), gateway.Masked())

	guest.fwd, err = newForwarder(p, guest.rec, gateway, h.upstreamOf(attachment, gateway), h.log.With("guest", a.Key),
		func(ctx context.Context, addrs []netip.Addr) error { return h.admit(ctx, guest, addrs) })
	if err != nil {
		return fail("bind a resolver for", err)
	}

	// THE FILE BEFORE THE RULES, as an attach: what its connections carry is what it names.
	if err := h.writeFile(guest.Attachment, p, mark); err != nil {
		guest.fwd.stop()

		return fail("keep the policy of", err)
	}

	submitted = true

	// ITS CONNECTIONS FROM BEFORE GO WHILE IT IS STILL CLOSED, before its rules open it: their
	// translation names a resolver port the kernel may have given another guest since.
	h.forgetFlows(guest)

	if err := h.install(ctx, guest, guest.binding(local)); err != nil {
		guest.fwd.stop()

		return fail("install the rules of", err)
	}

	// AND AGAIN ONCE THEY ARE IN: a query between the two can have made a translation to the old port
	// under a redirect an earlier process left.
	h.forgetFlows(guest)

	guest.fwd.serve(ctx)

	// A WORKSPACE SERVED ON A NAME IT WAS CLOSED ON AS A BRIDGE PORT is no bridge port: that refusal at
	// the IP layer would drop everything it sends.
	if attachment.Kind == Routed && slices.Contains(elsewhere, closeTarget{attachment.Interface, BridgePort}) {
		if err := h.removeEachOf(ctx, fmt.Sprintf("delete element %s bridge_ports { %q }\n", Routed.table(),
			attachment.Interface)); err != nil {
			h.log.Error("a workspace served on a name it was closed on as a bridge port is still refused as one",
				"guest", a.Key, "error", err)
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.foundOnStart, a.Key)
	delete(h.unrestored, a.Key)
	delete(h.orphanMarks, a.Key)
	h.live[a.Key] = guest

	// NO NAME ANOTHER GUEST HOLDS: an alias of this guest's on it is that guest's, never taken.
	for _, iface := range guest.interfaces() {
		if holder, held := h.byIface[iface]; !held || holder == a.Key {
			h.byIface[iface] = a.Key
		}
	}

	h.log.Info("resolving for a guest an earlier process launched", "guest", a.Key, "listed", file.Listed)

	return nil
}

// HandOver hands every open guest's DNS back to dnsmasq, for a process leaving
// them running: until the next process has a resolver, there is nothing at the
// other end of their redirect. A listed guest stays closed, and resolves nothing
// until then.
func (h *Host) HandOver(ctx context.Context) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	if h.isClosed() {
		return
	}

	h.mu.Lock()

	var open []*attached

	for _, a := range h.live {
		if !a.listed {
			open = append(open, a)
		}
	}

	for _, a := range open {
		h.takeLocked(a.Key)
	}

	h.mu.Unlock()

	// THE FILE STAYS, a running guest's claim on its interface (#1197): while its device is
	// there it keeps another node from taking the tables this node's next process owns,
	// whose recovery keeps it until the guest has ended.
	for _, a := range open {
		if a.fwd != nil {
			a.fwd.stop()
		}

		h.handBack(ctx, a)
	}
}

// handBack takes a running open guest's rules off and keeps its file, its claim on its
// interface until it has ended (#1197). Rules that could not come off are booked as found
// again, never as a removal, which would take the file with it while the guest runs.
func (h *Host) handBack(ctx context.Context, a *attached) {
	if err := h.removeRules(ctx, a); err != nil {
		h.log.Warn("could not remove the network rules an earlier process left", "guest", a.Key, "error", err)

		h.mu.Lock()
		h.foundOnStart[a.Key] = a
		h.byIface[a.Interface] = a.Key
		h.mu.Unlock()
	}
}

// attachmentFile is what a process keeps of a guest for the next: what the kernel
// cannot say, and what putting a lost guest's rules back needs when the kernel has
// nothing to say.
type attachmentFile struct {
	Schema    int      `json:"schema"`
	Key       string   `json:"key"`
	Interface string   `json:"interface"`
	Kind      Kind     `json:"kind"`
	Network   string   `json:"network"`
	Listed    bool     `json:"listed"`
	Allow     []string `json:"allow,omitempty"`
	// Storage is the storage network a listed guest reaches (#513). A file from
	// before it says nothing, which is none.
	Storage []string `json:"storage,omitempty"`
	// Mark is what its connections carry, which the kernel's tracker keeps after a flush
	// has taken the rules that would have said so.
	Mark uint32 `json:"mark,omitempty"`
	// Gateway and Upstream are the attachment's own (Attachment.Gateway, .Upstream),
	// empty when its gateway is read from its network and its resolver asks the host's
	// on it. Schema 2; a schema 1 file names neither.
	Gateway  string `json:"gateway,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	// Public is a workspace whose egress is every public destination (#1320): listed,
	// with no list of its own. Deny is the operator's deny list a workspace refuses. Schema
	// 3 alone, written for a guest with either.
	Public bool     `json:"public,omitempty"`
	Deny   []string `json:"deny,omitempty"`
}

// attachment is what the file says the guest was attached as. A gateway or an
// upstream that does not parse is an error, never an attachment without one: a
// workspace's veth holds no resolver of its own to fall back to.
func (f attachmentFile) attachment() (Attachment, error) {
	a := Attachment{Key: f.Key, Interface: f.Interface, Network: f.Network, Kind: f.Kind}

	if f.Gateway != "" {
		gateway, err := netip.ParsePrefix(f.Gateway)
		if err != nil {
			return Attachment{}, fmt.Errorf("egress: the policy file of %s names a gateway that is not one: %w",
				f.Key, err)
		}

		a.Gateway = gateway
	}

	if f.Upstream != "" {
		upstream, err := netip.ParseAddrPort(f.Upstream)
		if err != nil {
			return Attachment{}, fmt.Errorf("egress: the policy file of %s names an upstream that is not one: %w",
				f.Key, err)
		}

		a.Upstream = upstream
	}

	return a, nil
}

func (h *Host) writeFile(a Attachment, p *Policy, mark uint32) error {
	file := attachmentFile{
		Schema: recordSchema, Key: a.Key, Interface: a.Interface, Kind: a.Kind, Network: a.Network,
		Listed: p.Listed(), Allow: p.allow, Storage: prefixStrings(p.Storage()), Mark: mark, Public: p.IsPublic(),
		Deny: prefixStrings(p.Deny()),
	}

	if len(file.Deny) == 0 {
		file.Deny = nil
	}

	if a.Gateway.IsValid() {
		file.Gateway = a.Gateway.String()
	}

	if a.Upstream.IsValid() {
		file.Upstream = a.Upstream.String()
	}

	// A GUEST THAT NEEDS NEITHER IS WRITTEN AS SCHEMA 1, which is all it is: a node rolled
	// back to a billet that reads only schema 1 then still serves every bridge guest this
	// one attached, rather than sending their DNS nowhere. A PUBLIC GUEST IS SCHEMA 3.
	switch {
	case file.Public || len(file.Deny) > 0:
		file.Schema = publicSchema
	case file.Gateway == "" && file.Upstream == "":
		file.Schema = 1
	}

	data, err := json.Marshal(file)
	if err != nil {
		return fmt.Errorf("egress: encode the policy of %s: %w", a.Key, err)
	}

	if err := h.files.MkdirAll(h.stateDir, 0o700); err != nil {
		return fmt.Errorf("egress: create %s: %w", h.stateDir, err)
	}

	if _, err := h.files.Install(h.stateDir, a.Key+recordSuffix, 0o600, func(w io.Writer) error {
		_, err := w.Write(data)

		return err
	}); err != nil {
		return fmt.Errorf("egress: keep the policy of %s: %w", a.Key, err)
	}

	return nil
}

func (h *Host) readFile(key string) (attachmentFile, error) {
	return readRecord(h.stateDir, key)
}

// readRecord reads the file stateDir holds for the guest key, as strictly as a recovery
// does: a file that is not one this node wrote is an error, never a record.
func readRecord(stateDir, key string) (attachmentFile, error) {
	if !keyRe.MatchString(key) {
		return attachmentFile{}, fmt.Errorf("egress: %q is not a guest's key", key)
	}

	data, err := regularfile.ReadFile(filepath.Join(stateDir, key+recordSuffix), maxRecordBytes,
		regularfile.Options{NoFollow: true})
	if err != nil {
		return attachmentFile{}, err
	}

	file, err := parseRecord(data, key)
	if err != nil {
		return attachmentFile{}, fmt.Errorf("%w: %w", errRecordUnparsable, err)
	}

	return file, nil
}

// errRecordUnparsable says a guest's record was read whole and is not one this node writes:
// unlike a read that failed, reading it again says the same.
var errRecordUnparsable = errors.New("egress: a guest's record is not one this node writes")

// parseRecord reads a guest's record, data, as strictly as a recovery does.
func parseRecord(data []byte, key string) (attachmentFile, error) {
	var file attachmentFile
	if err := json.Unmarshal(data, &file); err != nil {
		return attachmentFile{}, fmt.Errorf("egress: read the policy of %s: %w", key, err)
	}

	// SCHEMA 1 STILL READS: it is schema 2 without a gateway or an upstream of its own,
	// which is every guest an earlier billet attached. SCHEMA 3 IS A PUBLIC GUEST'S, and
	// only its: public on another schema, or schema 3 without it, is a file this cannot read
	// as it says.
	if (file.Schema != recordSchema && file.Schema != 1 && file.Schema != publicSchema) || file.Key != key {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s is schema %d for %q", key, file.Schema,
			file.Key)
	}

	// A SCHEMA 1 FILE NAMES NO GATEWAY OR UPSTREAM, and one that does is a schema 2 file:
	// a field the schema it claims does not have is a file this cannot read as it says.
	if file.Schema == 1 && (file.Gateway != "" || file.Upstream != "") {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s is schema 1 and names a gateway or "+
			"upstream", key)
	}

	// SCHEMA 3 IS READ STRICTLY: it is this billet's alone, so a field it does not have, one named
	// twice or one spelled otherwise than it is written is a file this cannot read as it says.
	if file.Schema == publicSchema {
		if err := exactKeys(data, attachmentFile{}); err != nil {
			return attachmentFile{}, fmt.Errorf("egress: read the policy of %s: %w", key, err)
		}
	}

	if (file.Schema == publicSchema) != (file.Public || len(file.Deny) > 0) {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s is schema %d, public %t, with %d "+
			"denied networks", key, file.Schema, file.Public, len(file.Deny))
	}

	if len(file.Deny) > 0 && (!file.Listed || file.Kind != Routed || len(file.Deny) > MaxDeny) {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s names a deny list and is not a listed "+
			"workspace's, or names more than %d", key, MaxDeny)
	}

	if file.Public && (!file.Listed || len(file.Allow) > 0 || file.Kind != Routed) {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s is public and names a list, is not "+
			"listed, or is not a workspace's", key)
	}

	// EVERY SCHEMA NAMES WHAT BILLET ALWAYS WRITES (#1450): a record whose listed field, kind or
	// interface is missing would read as an open guest of no kind, which hands a closed guest's rules
	// back, so it is a file this cannot read as it says. And an open record names nothing only a list
	// has, a kind billet has and an interface a rule can name.
	if err := namesFields(data, "listed", "kind", "interface", "key", "schema"); err != nil {
		return attachmentFile{}, fmt.Errorf("egress: read the policy of %s: %w", key, err)
	}

	if !file.Listed && (len(file.Allow) > 0 || len(file.Storage) > 0) {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s is open and names a list", key)
	}

	if (file.Kind != BridgePort && file.Kind != Routed) || !ifaceRe.MatchString(file.Interface) {
		return attachmentFile{}, fmt.Errorf("egress: the policy file of %s names no kind or interface billet writes", key)
	}

	return file, nil
}

// namesFields refuses a JSON object missing any of fields, or naming one as null.
func namesFields(data []byte, fields ...string) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}

	for _, f := range fields {
		if v, ok := obj[f]; !ok || string(v) == "null" {
			return fmt.Errorf("egress: a record does not name %q", f)
		}
	}

	return nil
}

// exactKeys refuses a JSON object whose keys are not each one of v's fields' names, exactly as
// its json tags spell them, once: encoding/json takes a key in any case, and the last of two.
func exactKeys(data []byte, v any) error {
	allowed := map[string]bool{}

	t := reflect.TypeOf(v)
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			allowed[name] = true
		}
	}

	dec := json.NewDecoder(bytes.NewReader(data))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("egress: a record that is not an object")
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}

		name, ok := tok.(string)
		if !ok || !allowed[name] {
			return fmt.Errorf("egress: a record names a field %q it does not have", fmt.Sprint(tok))
		}

		if seen[name] {
			return fmt.Errorf("egress: a record names %q twice", name)
		}

		seen[name] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}

		// NULL IS NEVER WRITTEN, every field being left out when empty: one that says null says
		// nothing billet wrote, a deny list's erasure among what it could mean.
		if string(value) == "null" {
			return fmt.Errorf("egress: a record names %q as null", name)
		}
	}

	return nil
}

func (h *Host) removeFile(key string) {
	for _, suffix := range []string{recordSuffix, endSuffix} {
		err := os.Remove(filepath.Join(h.stateDir, key+suffix))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.log.Warn("could not remove a guest's policy file", "guest", key, "file", key+suffix, "error", err)
		}
	}
}

// Close stops every resolver, for a process leaving. Rules stay: a listed guest
// left running stays closed, and the next process's Reconcile finds it.
//
// AND IT LETS THE NAMESPACE'S EXCLUSION GO, LAST, once nothing here will change the
// kernel again: an attach, a detach, a recovery or a handover after it changes nothing,
// since the tables may by then be another process's (#1197). Rules a detach would have
// taken off are left for the next owner's recovery, which has their file.
func (h *Host) Close() {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	h.mu.Lock()

	guests := slices.Collect(maps.Values(h.live))
	h.closed = true
	h.notReady = fmt.Errorf("%w: its egress host was closed", ErrNotReady)
	h.mu.Unlock()

	for _, a := range guests {
		if a.fwd != nil {
			a.fwd.stop()
		}
	}

	h.owner.release()
}

// isClosed says whether Close has run; the caller holds the lifecycle lock or mu.
func (h *Host) isClosed() bool {
	return h.closed
}
