package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// maxIfName is the kernel's IFNAMSIZ limit, less the terminator. Every device name
// billet allocates has to fit inside it.
const maxIfName = 15

// createTap makes the host end of a guest's network, down and on no bridge, under the
// name its claim took, owned by the jail's uid and named by its alias as this jail's.
//
// THE VMM CANNOT CREATE ONE ITSELF. It is jailed and unprivileged by the time it
// opens the device, so the tap has to exist first — measured, firecracker answers a
// missing one with `Open tap device failed: … Operation not permitted`, which reads
// like a permissions bug in the VMM and is not.
//
// `user` HANDS IT TO THE JAILED ACCOUNT. Without it the device belongs to root and
// the dropped VMM cannot open it, which produces the identical error from the
// opposite cause.
//
// MADE BEFORE THE GUEST'S POLICY, AND EXCLUSIVELY (#1308): `ip tuntap add` refuses a name
// any device holds, so a launch never puts its rules on a name another's live device holds,
// and a made tap proves no other guest's device held it (egress.Attachment.Made). Nothing
// reaches it until plugTap puts it on the bridge, after its rules are in force.
//
// ITS ALIAS IS THIS JAIL'S (#1298), set before anything can need it removed: what proves a
// tap this deployment's to delete, since another deployment's jail uids may overlap this
// one's range.
func (p *Provider) createTap(ctx context.Context, tap string, uid int, jailID string) error {
	// MADE UNDER ITS PENDING NAME, NAMED, AND ONLY THEN GIVEN ITS OWN (#1298): a device under
	// a guest's name never lacks its jail's alias, so another deployment's teardown, which
	// judges a device with no alias by its uid, can never take it for its own.
	pending, err := tapPendingName(tap)
	if err != nil {
		return err
	}

	if _, err := p.run(ctx, ipBinary, []string{
		"tuntap", "add", "dev", pending, "mode", "tap", "user", strconv.Itoa(uid),
	}); err != nil {
		// A NAME THAT IS TAKEN IS SOMEBODY ELSE'S DEVICE, AND ITS OWN ERROR.
		//
		// billet ALLOCATES this name rather than deriving it, so two of its own
		// microVMs cannot contend for one — reaching here means something outside
		// billet holds the name, or a claim outlived the device it named. Either
		// way the launch that loses must not unwind it: deleting the device would
		// cut the network out from under whatever is using it.
		if isTapTaken(err) {
			return fmt.Errorf("%w: %s is already a device on this host, so it is not billet's "+
				"to use", errTapTaken, pending)
		}

		return fmt.Errorf("firecracker: create the network device %s: %w", pending, err)
	}

	// THE DEVICE THIS CALL JUST MADE is deleted at once on any failure: nothing else can hold
	// its name while it exists, and nothing reaches it yet.
	if _, err := p.run(ctx, ipBinary, []string{
		"link", "set", "dev", pending, "alias", p.tapAliasOf(jailID),
	}); err != nil {
		return fmt.Errorf("firecracker: name the network device %s as %s's: %w", pending, jailID,
			joinCleanup(err, p.deleteTap(ctx, pending)))
	}

	if _, err := p.run(ctx, ipBinary, []string{"link", "set", "dev", pending, "name", tap}); err != nil {
		return p.settleRename(ctx, pending, tap, jailID, err)
	}

	return nil
}

// settleRename settles a rename of this jail's tap from pending onto tap that answered err,
// by what the kernel's aliases say rather than by the answer: one whose process died after
// the kernel renamed it has done so, and pending may by then be another launch's.
//
//   - tap carries this jail's alias: the rename happened, and the tap is made.
//   - A device holds tap (`File exists`, measured 2026-12-03): the name is somebody else's;
//     this jail's own device under pending is deleted, and only that one.
//   - Anything else: this jail's own device under pending is deleted, and the failure said.
//
// A device under pending deleted only when its alias is this jail's, so another launch's is
// never touched; one that could not be told, or would not go, is left for the unwind, which
// judges both names by their aliases.
func (p *Provider) settleRename(ctx context.Context, pending, tap, jailID string, renameErr error) error {
	ours := p.tapAliasOf(jailID)
	exists := isDeviceExists(renameErr)
	tapAlias, tapPresent, tapErr := p.tapAlias(tap)

	// A LOST ANSWER IS A RENAME ONLY WHEN THE NAME CARRIES THIS JAIL'S ALIAS AND THE PENDING ONE
	// IS NOT THIS JAIL'S: a stale tap of this jail's under the name says nothing of where the one
	// just made went. NEVER ON THE KERNEL'S REFUSAL, which says the rename did not happen.
	if !exists && tapErr == nil && tapPresent && tapAlias == ours {
		if pendingAlias, pendingPresent, err := p.tapAlias(pending); err == nil &&
			(!pendingPresent || pendingAlias != ours) {
			return nil
		}
	}

	cleanup := func() error {
		alias, present, err := p.tapAlias(pending)

		switch {
		case err != nil:
			return fmt.Errorf("whose device %s is could not be told: %w", pending, err)
		case !present || alias != ours:
			return nil
		}

		return p.deleteTap(ctx, pending)
	}

	// A STALE TAP OF THIS JAIL'S UNDER THE NAME IS NOT SOMEBODY ELSE'S, AND ONE WHOSE ALIAS COULD
	// NOT BE READ MAY BE: the unwind judges it again by its alias, removing it only as this
	// jail's, rather than leave a device that keeps its name out of the pool.
	if exists && (tapErr != nil || (tapPresent && tapAlias == ours)) {
		return fmt.Errorf("firecracker: %s is a stale device of this jail's, or whose could not be told: %w", tap,
			joinCleanup(errors.Join(renameErr, tapErr), cleanup()))
	}

	if exists {
		taken := fmt.Errorf("%s is already a device on this host, so it is not billet's to use", tap)

		// ITS OWN DEVICE LEFT UNDER PENDING IS NOT A NAME TAKEN: the unwind judges both names by
		// their aliases and removes it, keeping what it cannot.
		if err := cleanup(); err != nil {
			return fmt.Errorf("firecracker: %w: %w", taken, err)
		}

		return fmt.Errorf("%w: %w", errTapTaken, taken)
	}

	return fmt.Errorf("firecracker: give the network device %s its name %s: %w", pending, tap,
		joinCleanup(renameErr, cleanup()))
}

// tapAliasOf is the alias a tap this deployment makes for the jail jailID carries: the
// deployment and the jail, which no other deployment's launch writes.
func (p *Provider) tapAliasOf(jailID string) string {
	return "billet:" + p.owner + "/" + jailID
}

// tapPendingName is the name a guest's tap is made under before it is named and given
// tap's: the pending prefix and tap's index.
func tapPendingName(tap string) (string, error) {
	n, err := tapIndex(tap)
	if err != nil {
		return "", fmt.Errorf("firecracker: %s: %w", bounded(tap), err)
	}

	return config.TapPendingPrefix + strconv.Itoa(n), nil
}

// tapNames is every name the device a tap's claim reserves can have: its own, and its
// pending one.
func tapNames(tap string) []string {
	pending, err := tapPendingName(tap)
	if err != nil {
		return []string{tap}
	}

	return []string{tap, pending}
}

// plugTap puts a guest's tap on its bridge and raises it, once its policy is on its name.
// A failure leaves the device for the unwind, which deletes it on its alias's proof.
func (p *Provider) plugTap(ctx context.Context, tap, bridge string) error {
	if bridge == "" {
		// Unreachable via Launch — Accepts refuses untrusted work with no bridge and
		// config validation requires the trusted one — so this is the guard that
		// keeps that true rather than a case that happens.
		return fmt.Errorf("firecracker: %s has no bridge to attach to", tap)
	}

	for _, args := range [][]string{
		{"link", "set", "dev", tap, "master", bridge},
		{"link", "set", "dev", tap, "up"},
	} {
		if _, err := p.run(ctx, ipBinary, args); err != nil {
			return fmt.Errorf("firecracker: attach %s to bridge %s: %w", tap, bridge, err)
		}
	}

	return nil
}

// deleteTap removes a host network device, tolerating one that is not there.
//
// IDEMPOTENT BY THE MESSAGE, because `ip` reports both "I removed nothing" and real
// failures as exit status 1. Matched narrowly on the phrasing iproute2 uses, so a
// permissions failure or a busy device still fails loudly — a tap left attached to
// a bridge is a device the next launch under the same lease will collide with.
func (p *Provider) deleteTap(ctx context.Context, tap string) error {
	if tap == "" {
		return nil
	}

	if _, err := p.run(ctx, ipBinary, []string{"link", "del", "dev", tap}); err != nil {
		if isNoSuchDevice(err) {
			return nil
		}

		return fmt.Errorf("firecracker: remove the network device %s: %w", tap, err)
	}

	return nil
}

// WithEgress gives the provider the host's handle on guests' network policy. A
// provider without one refuses every guest with an allowlist.
func WithEgress(host *egress.Host) Option {
	return func(p *Provider) { p.egress = host }
}

// EgressHost is the handle WithEgress gave, nil without one.
func (p *Provider) EgressHost() *egress.Host { return p.egress }

// OwnAddress says whether this node learns its own public address and whether it holds one
// it refuses to every workspace (#1437): its egress host's, and neither without one.
func (p *Provider) OwnAddress() (learns, refuses bool) {
	if p.egress == nil {
		return false, false
	}

	return p.egress.OwnAddress()
}

var _ provider.OwnAddressRefuser = (*Provider)(nil)

// EgressReady is nil when a guest with an allowlist can be launched now, and
// otherwise why not.
func (p *Provider) EgressReady() error {
	if p.egress == nil {
		return fmt.Errorf("%w: this provider was built without one", egress.ErrNotReady)
	}

	return p.egress.Ready()
}

// ownedElsewhere says why this node may not change what is namespace-wide: its egress
// host does not hold the network namespace's exclusion, whether another node does,
// another node's running guest keeps it from it, or that could not be told. Nil when it
// holds it, a host not ready for any other reason (a flushed guard) among them. A provider
// built without an egress host holds no exclusion, so it may change nothing namespace-wide.
//
// READ WITHOUT A LOCK THAT ORDERS IT AGAINST Host.Close, which is safe because the node
// closes its egress host only after its runtime, and every caller here, has returned
// (internal/app's stopEgress, deferred after the runtime's Run).
func (p *Provider) ownedElsewhere() error {
	if p.egress == nil {
		return fmt.Errorf("%w: this provider was built without one", egress.ErrNotReady)
	}

	if p.egress.Owns() {
		return nil
	}

	if err := p.egress.Ready(); err != nil {
		return err
	}

	return errors.New("its egress host does not hold this network namespace's exclusion")
}

// attachEgress puts a guest's policy on its tap's name, the tap made already, by this
// launch, exclusively (createTap). A spec with no policy still asks, because the name may be
// carrying a dead guest's rules.
func (p *Provider) attachEgress(ctx context.Context, spec provider.Spec, tap string) error {
	if p.egress == nil {
		if spec.Egress.Listed() {
			return fmt.Errorf("firecracker: %s has a network allowlist and this provider has no way to "+
				"apply one", spec.Name)
		}

		return nil
	}

	bridge := p.bridgeFor(spec.Trust)

	// MADE BY THIS LAUNCH, so rules an earlier process left on the name carry nothing and
	// come off; a refusal is for rules this node may not change (a non-owner's, #1297), and
	// the unwind deletes the tap this launch made, which its alias proves.
	return p.egress.Attach(ctx, egress.Attachment{
		Key: spec.Name, Interface: tap, Network: bridge, Kind: egress.BridgePort, Made: true,
	}, spec.Egress)
}

// detachEgress removes a guest's rules once it is proved gone, on a context its
// caller's cancellation cannot end first: rules left behind wait for the next guest
// on the name.
func (p *Provider) detachEgress(ctx context.Context, name string) {
	if p.egress != nil {
		p.egress.Detach(context.WithoutCancel(ctx), name)
	}
}

func (p *Provider) forgetEgress(name string) {
	if p.egress != nil {
		p.egress.Forget(name)
	}
}

// nameFree says whether a tap's name may be handed to a launch as far as the egress tables
// go: always without an egress host, or where this node's owns them; elsewhere only once a
// read of that one name finds no rule dispatching it (egress.Host.NameFree). An error is
// could-not-tell.
func (p *Provider) nameFree(ctx context.Context, tap string) (bool, error) {
	if p.egress == nil {
		return true, nil
	}

	// THE TAP'S NAME, AND THE WORKSPACE VETH ITS INDEX NAMES, either of which a launch may make.
	err := p.egress.NameFree(ctx, tap, egress.BridgePort)
	if err == nil {
		if index, indexErr := tapIndex(tap); indexErr == nil {
			err = p.egress.NameFree(ctx, workspacenet.LinkPrefix+strconv.Itoa(index), egress.Routed)
		}
	}

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, egress.ErrNameHeld):
		p.log.Warn("passed over a network device name another node's egress rules hold", "device", tap,
			"error", err)

		return false, nil
	default:
		return false, fmt.Errorf("firecracker: could not tell whether %s carries another node's egress rules: %w",
			tap, err)
	}
}

// errTapTaken marks a collision on the truncated tap name, so the unwind leaves the
// device alone: it belongs to a microVM this launch did not start.
var errTapTaken = errors.New("the network device name is already taken")

// sysNetDir is where the kernel lists network devices.
const sysNetDir = "/sys/class/net"

// sysTapOwner reads the uid the kernel records as a tap's owner, and whether the
// device exists at all.
//
// A DEVICE THAT IS NOT A TAP HAS NO OWNER FILE, and answers -1, which no jail uid is:
// a bridge or a veth someone named into billet's range is somebody else's. A tap made
// without an owner reads -1 as well. A device that went between the two reads is
// absent, not ownerless.
func sysTapOwner(tap string) (int, bool, error) {
	return sysTapOwnerIn(sysNetDir, tap)
}

// sysTapOwnerIn is sysTapOwner against a device directory of the caller's choosing.
func sysTapOwnerIn(root, tap string) (int, bool, error) {
	if err := checkTapDeviceName(tap); err != nil {
		return 0, false, err
	}

	dev := filepath.Join(root, tap)

	raw, err := os.ReadFile(filepath.Join(dev, "owner"))
	if errors.Is(err, os.ErrNotExist) {
		// NO OWNER FILE IS EITHER NO DEVICE OR A DEVICE THAT IS NOT A TAP, and only the
		// device's own entry tells them apart; a look that failed some other way could
		// not tell.
		_, statErr := os.Lstat(dev)

		switch {
		case statErr == nil:
			return -1, true, nil
		case errors.Is(statErr, os.ErrNotExist):
			return 0, false, nil
		default:
			return 0, false, statErr
		}
	}

	if err != nil {
		return 0, false, err
	}

	owner, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, false, fmt.Errorf("the owner of %s reads %q: %w", tap, bounded(string(raw)), err)
	}

	return owner, true, nil
}

// ipBinary is iproute2, which every distribution billet targets installs.
const ipBinary = "ip"

// checkTapDeviceName refuses anything but a tap's own name or its pending one, each by
// its canonical index, so nothing outside sysfs's devices is ever read.
func checkTapDeviceName(name string) error {
	asTap := name
	if rest, pending := strings.CutPrefix(name, config.TapPendingPrefix); pending {
		asTap = config.TapPrefix + rest
	}

	if _, err := tapIndex(asTap); err != nil {
		return fmt.Errorf("%s: %w", bounded(name), err)
	}

	return nil
}

// isDeviceExists reports whether `ip` refused because the name was already taken.
func isDeviceExists(err error) bool {
	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "file exists") || strings.Contains(msg, "already exists")
}

// isTapTaken reports whether `ip tuntap add` refused because a device holds the name.
//
// THE TUN DRIVER'S ioctl ANSWERS EBUSY, NOT EEXIST: measured on kernel 7.0 with iproute2
// 6.1.0 (2026-12-03), `ip tuntap add` over a persistent tap nobody holds open, over one a
// process holds, and over a device that is not a tap each exits 1 with `ioctl(TUNSETIFF):
// Device or resource busy`. Matched as that pair, so a busy device elsewhere is not a
// collision.
func isTapTaken(err error) bool {
	msg := strings.ToLower(err.Error())

	return isDeviceExists(err) ||
		(strings.Contains(msg, "tunsetiff") && strings.Contains(msg, "device or resource busy"))
}

// sysTapAlias reads the alias the kernel keeps on a tap, and whether the device exists:
// empty for one never given one. A device gone between the two reads is absent.
func sysTapAlias(tap string) (string, bool, error) {
	return sysTapAliasIn(sysNetDir, tap)
}

// sysTapAliasIn is sysTapAlias against a device directory of the caller's choosing.
//
// EXACTLY AS IT WAS WRITTEN, but for the newline sysfs ends it with: two aliases that differ
// only in their spacing are two aliases.
func sysTapAliasIn(root, tap string) (string, bool, error) {
	if err := checkTapDeviceName(tap); err != nil {
		return "", false, err
	}

	return readIfAlias(root, tap)
}

// isNoSuchDevice reports whether an `ip` failure was "there was nothing there".
func isNoSuchDevice(err error) bool {
	msg := strings.ToLower(err.Error())

	for _, phrase := range []string{
		"cannot find device",
		"no such device",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}

	return false
}

// joinCleanup renders a cleanup failure beside the failure that caused it, without
// letting it become the headline.
func joinCleanup(cause, cleanup error) error {
	if cleanup == nil {
		return cause
	}

	return fmt.Errorf("%w (and the cleanup after it failed too: %w)", cause, cleanup)
}
