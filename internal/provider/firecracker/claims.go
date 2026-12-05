package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guesthold"
)

// A microVM needs things that are scarce on a host rather than derivable from its
// lease: a uid to run as, a network device name, and, under a cpu placement, the
// cpus it is pinned to. They are allocated here, and all follow the same three
// rules — which is why they live together.
//
//  1. THE CLAIM IS THE CREATE. A "is it free" check followed by a "take it" step is
//     two operations, and two concurrent launches both pass the first. Every
//     allocation below is an os.Mkdir or an O_EXCL create, which the kernel makes
//     atomic: the winner is whoever the syscall says it is.
//  2. WHAT WAS ALLOCATED IS RECORDED IN THE JAIL. Teardown runs after a crash, with
//     nothing but a lease id, so a resource it cannot re-derive is one it cannot
//     release. Writing it down beside the microVM is what makes a NON-derivable
//     name safe to use at all.
//  3. THE JAIL IS THE LIFETIME. Removing it releases the claim, so there is one
//     thing to clean up rather than three, and a reaper that has removed a jail has
//     not leaked a uid.

// claimsDir is where host-wide allocations live, beside the jails they belong to.
//
// UNDER THE CHROOT BASE rather than in the node's state directory, because the thing
// being allocated is scarce on the MACHINE. Two billet deployments sharing a host
// share its uids and its network devices, so they have to contend in one place — the
// same reason the chroot base is shared, and the reason the owner marker exists to
// tell their jails apart afterwards.
func (p *Provider) claimsDir(kind string) string {
	return filepath.Join(p.cfg.ChrootBase, ".billet-"+kind)
}

// lockClaims serializes every reading-then-deleting of a claim on the host.
//
// THE LINK MAKES TAKING A NAME ATOMIC; IT DOES NOT MAKE FREEING ONE ATOMIC. A
// reap reads a claim, finds its jail gone and unlinks it, and a release reads a
// claim, finds it still its own and unlinks it. While one host-wide lifecycle
// lock ran every launch and teardown in turn these never overlapped; with leases
// launching at once, two launches could both read one orphan, the first reap and
// re-take it, and the second unlink the first's live claim and take the same uid,
// and an orphan's cleanup could delete a tap another lease had just claimed and
// created. Every claim is therefore taken, reaped, released, and an orphan's tap
// deleted, under this lock. It is held only for those file operations and one
// `ip link del`, and is taken beneath the lifecycle and lease locks, never around
// them.
//
// WAITED FOR WITHIN ctx, NEVER PAST IT (#1266). Another holder can stall: a launch
// behind a slow `ip`, or a process wedged on a hung filesystem. A blocking flock
// would hold a destroy past its command's bound, and the node's command loop behind
// it, with no answer for the control plane. So the in-process gate and the flock are
// both waited for within ctx, and its end is the error: a teardown that could not
// take the lock reports could-not-tell, and its compute stays charged until a later
// attempt gets it.
func (p *Provider) lockClaims(ctx context.Context) (func(), error) {
	gate := p.claimsGateOf()

	if err := gate.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("firecracker: wait for the claims lock: %w", err)
	}

	lock, err := flockUnder(ctx, p.cfg.ChrootBase, filepath.Join(p.cfg.ChrootBase, ".billet-claims.lock"),
		unix.LOCK_EX)
	if err != nil {
		gate.Release(1)

		return nil, fmt.Errorf("firecracker: take the claims lock: %w", err)
	}

	return func() {
		_ = lock.Close()
		gate.Release(1)
	}, nil
}

// claimsGateOf is the in-process claims gate, made on first use so a Provider built
// without New still has one.
func (p *Provider) claimsGateOf() *semaphore.Weighted {
	p.claimsOnce.Do(func() { p.claimsGate = semaphore.NewWeighted(1) })

	return p.claimsGate
}

// claimUID takes a uid for one microVM out of the configured range.
//
// A UID PER GUEST, NOT ONE FOR ALL OF THEM. The jailer drops the VMM to this
// account, so a single shared uid means every VMM on the host runs as the same user
// — and one that escapes its chroot can then reach every other jail's files, signal
// every other VMM, and read every other guest's root disk node, because the kernel
// sees one user doing all of it. The chroot is what separates them today; a uid of
// its own is what separates them when the chroot does not hold.
//
// THE RANGE IS HIGH AND UNNAMED ON PURPOSE. These uids have no passwd entry and are
// not meant to: an account a person could log into is a bigger thing than a number
// the kernel uses to keep two VMMs apart, and creating one per microVM would be a
// deployment step per job.
func (p *Provider) claimUID(j jail) (int, error) {
	dir := p.claimsDir("uids")

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, fmt.Errorf("firecracker: create the uid claims directory %s: %w", dir, err)
	}

	for uid := p.cfg.JailUIDMin; uid < p.cfg.JailUIDMin+p.cfg.JailUIDCount; uid++ {
		taken, err := p.take(filepath.Join(dir, strconv.Itoa(uid)), j.id)
		if err != nil {
			return 0, fmt.Errorf("firecracker: claim uid %d: %w", uid, err)
		}

		if taken {
			return uid, nil
		}
	}

	return 0, fmt.Errorf("firecracker: every uid in %d-%d is claimed by a running microVM, so this "+
		"host cannot start another; widen node.firecracker.jail_uid_count",
		p.cfg.JailUIDMin, p.cfg.JailUIDMin+p.cfg.JailUIDCount-1)
}

// take claims one name for a jail, reporting whether it got it.
//
// THE LINK IS THE ALLOCATION, AND THE CONTENT EXISTS BEFORE THE NAME DOES. The claim
// is staged as a file holding the jail id and then `link`ed into place: link is
// atomic and fails with EEXIST if the name is taken, so two launches racing for one
// name have exactly one winner, and the winner's claim is COMPLETE the instant it is
// visible.
//
// THAT SECOND HALF IS THE WHOLE FIX. This used to be `Mkdir` followed by a separate
// write of the jail file, which left a window where a claim existed with nothing
// recorded in it — and the reaper, correctly, frees claims in exactly that state. So
// two ordinary concurrent launches could both win: B created the directory, A found
// it empty and reaped it, B recreated it, A's write landed in B's directory, and both
// returned success holding one uid. Two VMMs then ran as one account, silently
// dissolving the isolation the per-guest uid exists to provide, with nothing anywhere
// able to detect it. Both reviewers found this independently.
//
// The lowest free name is always tried first, so concurrent launches contend on the
// SAME name systematically rather than occasionally — this was not a narrow race.
//
// A CLAIM WHOSE JAIL IS GONE IS REAPED AND THEN RETRIED — once, in that order, and
// the retry is the part a first version got wrong. Reaping and moving on frees the
// name for somebody else while this caller reports the host is full, so a range of
// one could never be reused at all. Retrying is bounded to a single attempt because
// losing the race twice means another launch genuinely holds it now.
func (p *Provider) take(claim, jailID string) (bool, error) {
	staged, err := os.CreateTemp(filepath.Dir(claim), ".staging-")
	if err != nil {
		return false, fmt.Errorf("firecracker: stage a claim beside %s: %w", claim, err)
	}

	// The staging name is never the claim, so removing it is unconditional: on the
	// winning path the link has already given the content a second name.
	defer os.Remove(staged.Name())

	if _, err := staged.WriteString(jailID + "\n"); err != nil {
		return false, errors.Join(fmt.Errorf("firecracker: write a staged claim: %w", err),
			staged.Close())
	}

	if err := staged.Close(); err != nil {
		return false, fmt.Errorf("firecracker: close a staged claim: %w", err)
	}

	for attempt := range 2 {
		err := os.Link(staged.Name(), claim)

		switch {
		case err == nil:
			return true, nil

		case !errors.Is(err, os.ErrExist):
			return false, err

		case attempt == 0 && p.reapClaim(claim):
			continue

		default:
			return false, nil
		}
	}

	return false, nil
}

// reapClaim frees an allocation whose microVM is gone, reporting whether it did.
//
// A CLAIM OUTLIVES ITS JAIL ONLY AFTER A CRASH. Teardown releases both, so a claim
// naming a jail that is not there is the residue of a node that died mid-launch —
// and without this the range would shrink by one on every such crash until a host
// that has been up for months could not start a microVM at all.
//
// It reads the jail's own existence rather than a timestamp: a claim is free exactly
// when the thing it was taken for is gone, which is a fact rather than a heuristic.
func (p *Provider) reapClaim(claim string) bool {
	raw, err := os.ReadFile(claim)
	if err != nil {
		// GONE ALREADY IS NOT REAPED BY THIS CALL. Reporting true here would say a
		// name was freed that somebody else may have just taken, and the caller acts
		// on that by trying to take it.
		//
		// There is no longer a "claim with nothing recorded in it" to handle: a claim
		// is linked into place with its content already written, so it is never
		// visible in a half-made state.
		return false
	}

	if _, found, err := p.findJail(strings.TrimSpace(string(raw))); err != nil || found {
		return false
	}

	// A TAP'S NAME WHOSE DEVICE IS STILL THERE IS NOT FREE either (#1308): a launch refused
	// for a device somebody else holds, and a teardown whose delete failed, keep the claim
	// so the name is never handed to a launch that would meet the device; and the next
	// launch takes the next name. A device billet cannot judge keeps it too. Such a name
	// stays out of the pool until a teardown that names it, or a person, removes its device.
	if filepath.Dir(claim) == p.claimsDir("taps") {
		for _, name := range tapNames(filepath.Base(claim)) {
			if _, present, err := p.tapOwner(name); err != nil || present {
				return false
			}
		}
	}

	// A DEVICE INDEX WHOSE WORKSPACE VETH IS STILL THERE IS NOT FREE, jail or no jail,
	// under its own name or its pending one: a teardown that could not prove it its own
	// kept the claim so the index is not handed to a launch that would collide with it,
	// and reaping it here would undo that. A veth billet cannot judge keeps it too.
	if filepath.Dir(claim) == p.claimsDir("taps") {
		if index, err := tapIndex(filepath.Base(claim)); err == nil {
			for _, link := range workspaceLinkNames(index) {
				if _, present, err := p.linkAlias(link); err != nil || present {
					return false
				}
			}
		}
	}

	return os.Remove(claim) == nil
}

// releaseClaim gives one name back, but only if it is still this jail's.
//
// COMPARE BEFORE DELETING, because a claim can legitimately belong to somebody else
// by the time teardown reaches it. Teardown removes the jail BEFORE releasing claims
// — deliberately, so that no claim is freed while a VMM might still be using it — and
// in that gap another launch may reap this very claim (its jail is gone, which is
// exactly the reaper's condition) and take the name for itself. A blind delete then
// removes a LIVE claim, and the next launch takes a uid a running microVM is using.
//
// So the name alone is not enough to authorise a delete; the claim has to still say
// it is ours.
func (p *Provider) releaseClaim(claim, jailID string) error {
	raw, err := os.ReadFile(claim)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("firecracker: read the claim %s: %w", claim, err)
	}

	if strings.TrimSpace(string(raw)) != jailID {
		// Somebody else's now. Leaving it is the only safe answer, and it is not an
		// error: the resource this teardown was responsible for is already released.
		return nil
	}

	if err := os.Remove(claim); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("firecracker: release the claim %s: %w", claim, err)
	}

	return nil
}

// releaseUID gives a microVM's uid back, if it is still that microVM's.
func (p *Provider) releaseUID(uid int, jailID string) error {
	if uid <= 0 {
		return nil
	}

	return p.releaseClaim(filepath.Join(p.claimsDir("uids"), strconv.Itoa(uid)), jailID)
}

// claimTap takes a network device name for one microVM.
//
// ALLOCATED RATHER THAN DERIVED, AND THAT IS THE WHOLE POINT. A name derived from
// the lease has to fit the kernel's 15-character limit while a lease id is 39, so
// the first version truncated — which turns a guarantee into a probability, and the
// failure it produces is two live guests contending for one device. Counting instead
// makes the name short by construction and unique by the same syscall that takes it.
//
// The number is small and reused, so a host's device list stays readable: `bt-7` is a
// name an operator can find in `ip link`, and the jail records which lease holds it.
func (p *Provider) claimTap(ctx context.Context, j jail) (string, error) {
	dir := p.claimsDir("taps")

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("firecracker: create the tap claims directory %s: %w", dir, err)
	}

	for n := range maxTaps {
		name := tapPrefix + strconv.Itoa(n)

		taken, err := p.take(filepath.Join(dir, name), j.id)
		if err != nil {
			return "", fmt.Errorf("firecracker: claim the network device %s: %w", name, err)
		}

		if !taken {
			continue
		}

		// NOT A NAME THIS NODE COULD NOT ATTACH (#1297): where another node owns the egress
		// tables, a name they carry rules for would refuse the launch, and the next would draw
		// it again until that owner's sweep, so it is passed over while they do.
		free, err := p.nameFree(ctx, name)
		if err == nil && free {
			return name, nil
		}

		if releaseErr := p.releaseClaim(filepath.Join(dir, name), j.id); releaseErr != nil || err != nil {
			return "", errors.Join(err, releaseErr)
		}
	}

	return "", fmt.Errorf("firecracker: every network device name up to %s%d is claimed by a "+
		"running microVM", tapPrefix, maxTaps-1)
}

// releaseTap gives a device name back, if it is still that microVM's.
func (p *Provider) releaseTap(name, jailID string) error {
	if name == "" {
		return nil
	}

	return p.releaseClaim(filepath.Join(p.claimsDir("taps"), name), jailID)
}

// removeTap deletes a microVM's network device if the kernel proves it is billet's,
// and reports what must stay claimed afterwards.
func (p *Provider) removeTap(ctx context.Context, res resources, jailID string) (resources, error) {
	if res.Tap == "" {
		return resources{}, nil
	}

	unlock, err := p.lockClaims(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()

	return p.removeTapLocked(ctx, res, jailID)
}

// removeTapLocked is removeTap for a caller holding lockClaims. What it returns is
// what the caller must NOT release: the zero value releases everything.
//
// THE KERNEL DECIDES WHOSE A DEVICE IS, NOT A RECORD OF WHAT BILLET MEANT TO DO.
// createTap names every tap it makes by its jail's alias (#1298), and the kernel keeps
// that alias, and the jail uid it was made for, for as long as the device exists. So a
// device under this jail's claimed name is deleted only when its alias is this jail's, or,
// for one with no alias (an older billet's, or a launch that died between making it and
// naming it), when it is a tap owned by a jail uid (ownsTap). A launch that failed before
// creating its tap finds no device, or finds somebody else's, and deletes nothing; and
// because the proof is the device itself, there is no second record a crash, a failed
// write or an older billet can leave disagreeing with it.
//
//   - No claim on the name, or one naming another jail: nothing here is this
//     microVM's. Nothing is deleted and nothing kept.
//   - No device: nothing to delete. The name goes back.
//   - A device that is not billet's (another jail's alias; or, with none, no owner, or
//     one outside the jail uid range that is not this jail's): left alone, and its name
//     kept out of the pool, because a launch handed it would fail on the device too.
//   - billet's device: deleted, and the name goes back only if it went.
//   - Anything that could not be read: could not tell, which is not permission.
//     Nothing is deleted and the name is kept for a later teardown to judge.
//
// ONLY THE NAME IS EVER KEPT, as before this rule: the uid goes back with the rest. A
// kept name is not reaped while its device is there (reapClaim); the uid that owns a
// stuck tap can be handed out again, which the alias, not the uid, now answers for.
func (p *Provider) removeTapLocked(ctx context.Context, res resources, jailID string) (resources, error) {
	if res.Tap == "" {
		return resources{}, nil
	}

	held := resources{Tap: res.Tap}

	raw, err := os.ReadFile(filepath.Join(p.claimsDir("taps"), res.Tap))
	if errors.Is(err, os.ErrNotExist) {
		return resources{}, nil
	}

	if err != nil {
		return held, fmt.Errorf("firecracker: could not tell whether %s is still claimed: %w", res.Tap, err)
	}

	if strings.TrimSpace(string(raw)) != jailID {
		return resources{}, nil
	}

	// THE TAP'S OWN NAME AND ITS PENDING ONE (#1298): a launch stopped between making its tap
	// and naming it leaves the pending one, which the claim reserves as well.
	keep := false

	for _, name := range tapNames(res.Tap) {
		owner, present, err := p.tapOwner(name)
		if err != nil {
			return held, fmt.Errorf("firecracker: could not tell whose device %s is: %w", name, err)
		}

		if !present {
			continue
		}

		ours, err := p.ownsTap(name, owner, jailID)
		if err != nil {
			return held, err
		}

		if !ours {
			p.log.Warn("left a network device billet did not make under a name it had claimed",
				"device", name, "owner", owner, "runner", jailID)

			keep = true

			continue
		}

		if err := p.deleteTap(ctx, name); err != nil {
			return held, err
		}
	}

	if keep {
		return held, nil
	}

	return resources{}, nil
}

// ownsTap reports whether a tap under this jail's claimed name is billet's to delete: its
// alias names this jail (#1298), the proof only this deployment's launch writes, since
// another deployment's jail uids may overlap this one's range; another alias is somebody
// else's. A tap with none was made by a billet from before the alias, or by a launch that
// died between making it and naming it, and is judged by its owner (ownedByJail).
func (p *Provider) ownsTap(tap string, owner int, jailID string) (bool, error) {
	alias, present, err := p.tapAlias(tap)

	switch {
	case err != nil:
		return false, fmt.Errorf("firecracker: could not tell whose device %s is: %w", tap, err)
	case !present:
		return false, fmt.Errorf("firecracker: %s went while it was judged", tap)
	case alias == p.tapAliasOf(jailID):
		return true, nil
	case alias != "":
		return false, nil
	}

	return p.ownedByJail(owner, jailID)
}

// ownedByJail reports whether a tap's owner proves it billet's to delete: a jail uid,
// or a uid whose claim names this jail.
//
// ANY JAIL UID, WHOEVER HOLDS IT NOW. billet creates a tap only under a name it has
// claimed, and a name has one claim, which this jail holds. So a tap under it owned
// by a jail uid is this jail's own, or a leftover of an earlier holder of the name,
// whose jail is gone (the reaper frees a name only then): no live microVM is using it.
// The uid's current holder says nothing about the device. A teardown that kept a
// stuck tap's name gave its uid back, so another launch holding that uid is the
// ordinary case, and treating it as foreign stranded the tap (or, as could-not-tell,
// blocked recovery until a lease that recovery itself had to reach let the uid go).
//
// THIS JAIL'S OWN CLAIM COUNTS OUTSIDE THE RANGE, so a range changed under a running
// microVM does not strand the tap it made.
func (p *Provider) ownedByJail(owner int, jailID string) (bool, error) {
	if owner >= p.cfg.JailUIDMin && owner < p.cfg.JailUIDMin+p.cfg.JailUIDCount {
		return true, nil
	}

	raw, err := os.ReadFile(filepath.Join(p.claimsDir("uids"), strconv.Itoa(owner)))

	switch {
	case err == nil:
		return strings.TrimSpace(string(raw)) == jailID, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("firecracker: could not tell which microVM holds uid %d: %w", owner, err)
	}
}

// releasable is what a microVM held, less the tap name a teardown must keep claimed.
func releasable(res, keep resources) resources {
	if keep.Tap != "" {
		res.Tap = ""
	}

	return res
}

// maxTaps bounds how many microVMs one host may run at once, as far as naming goes.
//
// Far above what a machine can hold — the reference host is 64 cores and a tier is
// at least one vCPU — so this is a guard against a runaway loop rather than a
// capacity limit. The allocator's budget is the real one.
const maxTaps = 4096

// tapPrefix marks a device as billet's on a host that may have others, and leaves
// room for a number inside the kernel's 15-character limit — `bt-` plus four digits
// is seven, against a limit of fifteen.
//
// IT LIVES IN config BECAUSE THE CONFIG HAS TO KNOW IT: a bridge named `bt-3` is a
// name a launch will eventually try to create and be refused for, so validation
// rejects it — and that check is only as good as the two names being the same one.
const tapPrefix = config.TapPrefix

// resources are what one microVM holds that the HOST allocated, rather than what its
// lease implies. Recorded in the jail, because teardown after a crash has nothing
// else to go on.
type resources struct {
	UID int    `json:"uid"`
	GID int    `json:"gid"`
	Tap string `json:"tap"`
	// CPUs are the host cpus a placement pinned the guest to, in the kernel's
	// cpu list form; empty for a guest that runs on every cpu.
	CPUs string `json:"cpus,omitempty"`
	// RootStore is the store the root disk's clone was made in, recorded before it was
	// (#1285); empty for a jail from before it was recorded, or a disk that names none.
	RootStore string `json:"root_store,omitempty"`
	// RootDiscarded names the lease whose root disk, and what its microVM held of its store, is
	// let go of: a Destroy of that lease after one whose jail would not go skips all of it. The
	// lease is named, so a record read through another path is never taken as this one's.
	RootDiscarded string `json:"root_discarded,omitempty"`
	// Workspace is a workspace's network, nil for a guest on a bridge. Recorded before
	// any of it is made; its veth is named after Tap's index, which Tap's claim reserves.
	Workspace *workspaceRecord `json:"workspace,omitempty"`
	// Browser is the browser session a namespace's fork runs (#1022), recorded with its
	// namespace before any of it is made: a launch, a finish, a dial or an end of a
	// browser session judges an instance by it, and one that names another, or none, is
	// not that session's.
	Browser string `json:"browser,omitempty"`
	// Checkout is a workspace's checkout volume, recorded before it is mapped here, so
	// a teardown lets go of its mapping once the VMM is gone (#976).
	Checkout string `json:"checkout,omitempty"`
	// CheckoutDevice is the host device the VMM answered a PATCH to open as the
	// checkout, recorded only after it answered: the device node is renamed into the
	// slot before the PATCH, so the slot alone proves nothing.
	CheckoutDevice string `json:"checkout_device,omitempty"`
	// CheckoutMarked is the checkout's volume marked attached, recorded once the store
	// answered the mark, so a re-ask of an attached checkout tells its guest again
	// without asking the store.
	CheckoutMarked bool `json:"checkout_marked,omitempty"`
	// MountedHome names the home a workspace's guest may hold (#513), by its non-secret
	// identity (mountedHomeOf), recorded before it is pushed and so before its checkout is
	// marked: a launch asked again is started only with this home, never without it or with
	// another, whether or not the push was answered.
	MountedHome string `json:"mounted_home,omitempty"`
	// CloneAsked is a workspace's guest asked to clone its repository into its checkout
	// (#1150), recorded once the request is in its metadata and before the checkout is
	// marked: a guest never asked by then is never asked, and says nothing of a clone. A
	// withdrawal clears it before it empties the key, its token never having arrived.
	CloneAsked bool `json:"clone_asked,omitempty"`
	// CloneRequested is a clone about to be asked for, recorded before its request is written:
	// a launch asked again after a write whose record failed knows a request may be in the
	// guest's metadata, and withdraws it unless it asks for it again (#1150).
	CloneRequested bool `json:"clone_requested,omitempty"`
	// CloneTokened is an asked clone's repository token held by the guest's receiver
	// (#1191), recorded once delivered and before the guest is told its checkout: a clone asked but never
	// tokened was never read, so a launch carrying no token withdraws it (#1150).
	CloneTokened bool `json:"clone_tokened,omitempty"`
	// ForkView is a fork's clone of its source's view (#1150), recorded before it is made,
	// so a teardown lets go of it; ForkViewDevice is the device the VMM answered a PATCH to
	// open in the view's slot, recorded only once it did, and cleared once the slot is given
	// back its placeholder.
	ForkView       string `json:"fork_view,omitempty"`
	ForkViewDevice string `json:"fork_view_device,omitempty"`
	// ForkFrom is the view a fork was given, by its id, recorded with ForkView and kept once
	// the view is let go of: only an ask about that view is answered. ForkSource is the
	// view's source workspace's volume, recorded with them: the clone is let go of only
	// while it is a clone of that view.
	ForkFrom   string `json:"fork_from,omitempty"`
	ForkSource string `json:"fork_source,omitempty"`
	// ForkViewImage is the clone's image id, recorded once it is made: its release holds it
	// to that id, since the view's snapshot it was cloned from may since have moved.
	ForkViewImage string `json:"fork_view_image,omitempty"`
	// Captures are the generations every capture of this golden build named, each one the
	// clone was proved not to hold and recorded before it was asked for, dropped only when
	// the store says the name was taken after all (#1267): a `snap create` whose
	// answer was lost leaves a snapshot only this names, perhaps one that lands after an
	// attempt's removal found it absent, and the teardown removes each by its exact name
	// before the disk goes. Once the disk is published under its golden's name, no
	// snapshot of these names is left on the clone's.
	Captures []string `json:"captures,omitempty"`
	// Released is a restore's guest released from the hold its golden was captured
	// at, recorded once the release was answered: a VMM that runs proves only that its
	// load was resumed, and a node that died between the two leaves its guest held.
	Released bool `json:"released,omitempty"`
	// Unique is what a restored fork proved before it was released (#938), nil for a
	// guest that booted, and for a fork that never proved it, which is never released.
	Unique *uniqueRecord `json:"unique,omitempty"`
	// Application is the application a golden build's guest brings up (#518), recorded
	// before the guest is started: only a build recorded with one is handed its token, and
	// only for that repository.
	Application *applicationRecord `json:"application,omitempty"`
	// BuildTokenHeld is a golden build's token held by its guest's receiver, recorded once
	// the receiver answered held, so a poll asked again pushes none twice.
	BuildTokenHeld bool `json:"build_token_held,omitempty"`
	// BuildTokens is every token recorded, by fingerprint and expiry, before a byte of it was
	// written to the build's guest: what a capture must be told is cleared. This file is
	// root's alone and outside the jail's root, and neither value is ever logged.
	BuildTokens []pushedToken `json:"build_tokens,omitempty"`
}

// pushedToken is a build token as its jail records it before it is pushed (#518).
type pushedToken struct {
	Fingerprint string    `json:"fingerprint"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// applicationRecord is the application a golden build's guest was started to bring up, by
// what names it: the repository by name and GitHub's id, and the commit and the
// declaration's digest its hold claims.
type applicationRecord struct {
	Repository   string `json:"repository"`
	RepositoryID int64  `json:"repository_id"`
	Commit       string `json:"commit"`
	Digest       string `json:"digest"`
}

// zero reports whether r records nothing: what a struct comparison said before r held a
// list.
func (r resources) zero() bool {
	return reflect.ValueOf(r).IsZero()
}

// uniqueRecord is a fork's proof that it is not its golden: the digests of its machine
// id, SSH host keys, hostname and Docker identity, each its own (guesthold.Identity).
type uniqueRecord struct {
	MachineID string `json:"machine_id"`
	HostKeys  string `json:"host_keys"`
	Hostname  string `json:"hostname"`
	Docker    string `json:"docker"`
	// Barrier is the revision of the barrier the fork ran, as its proof said: what its
	// billet does beyond the barrier, such as receive a workspace's secrets
	// (guesthold.ReceivesSecrets). Zero for a proof an earlier billet recorded, which
	// says no more than revision 1.
	Barrier int `json:"barrier,omitempty"`
}

// receivesSecrets reports whether the fork's proof says its guest runs the receiver of
// a workspace's secrets.
func (u *uniqueRecord) receivesSecrets() bool {
	return u != nil && guesthold.ReceivesSecrets(u.Barrier)
}

// receivesHome reports whether the fork's proof says its guest's receiver mounts its
// owner's home.
func (u *uniqueRecord) receivesHome() bool {
	return u != nil && guesthold.ReceivesHome(u.Barrier)
}

// persistsHomeDirs reports whether the fork's proof says its guest links its home's
// persisted directories (#1339).
func (u *uniqueRecord) persistsHomeDirs() bool {
	return u != nil && guesthold.PersistsHomeDirs(u.Barrier)
}

// receivesToken reports whether the fork's proof says its guest's receiver holds the
// workspace's repository token (#1191).
func (u *uniqueRecord) receivesToken() bool {
	return u != nil && guesthold.ReceivesToken(u.Barrier)
}

// proved reports whether u is a whole proof: present, every digest in it as the hold
// writes one.
func (u *uniqueRecord) proved() bool {
	if u == nil {
		return false
	}

	_, err := guesthold.ParseIdentity(guesthold.Identity{MachineID: u.MachineID, HostKeys: u.HostKeys,
		Hostname: u.Hostname, Docker: u.Docker}.String())

	return err == nil
}

// claimResources takes everything the host allocates for one microVM and records it
// in the jail, in the order that leaves nothing unrecoverable.
//
// THE RECORD IS WRITTEN BEFORE THE LAST CLAIM IS RETURNED, so there is no moment
// where billet holds an allocation nothing on disk names. A crash between two claims
// leaves the first one recorded and reapable; a crash before any leaves nothing.
func (p *Provider) claimResources(ctx context.Context, j jail) (resources, error) {
	unlock, err := p.lockClaims(ctx)
	if err != nil {
		return resources{}, err
	}
	defer unlock()

	uid, err := p.claimUID(j)
	if err != nil {
		return resources{}, err
	}

	res := resources{UID: uid, GID: uid}

	// RECORDED AS SOON AS THERE IS SOMETHING TO RECORD. If the device claim below
	// fails, the uid is already written down and the unwind releases it; without this
	// the uid would be held by a claim directory whose jail exists but whose resource
	// file never mentioned it, and only the reaper would ever free it.
	if err := p.writeResources(j, res); err != nil {
		return resources{}, errors.Join(err, p.releaseUID(uid, j.id))
	}

	tap, err := p.claimTap(ctx, j)
	if err != nil {
		return resources{}, err
	}

	res.Tap = tap

	if err := p.writeResources(j, res); err != nil {
		return resources{}, err
	}

	return res, nil
}

// releaseResources gives back everything a microVM held.
//
// EVERY ONE, WHATEVER ANOTHER DOES. Stopping at the first failure would leak the
// rest, and these are the things a host runs out of.
func (p *Provider) releaseResources(ctx context.Context, res resources, jailID string) error {
	unlock, err := p.lockClaims(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	return p.releaseResourcesLocked(res, jailID)
}

// releaseResourcesLocked is releaseResources for a caller holding lockClaims.
func (p *Provider) releaseResourcesLocked(res resources, jailID string) error {
	return errors.Join(p.releaseUID(res.UID, jailID), p.releaseTap(res.Tap, jailID),
		p.releaseCPUs(res.CPUs, jailID))
}

// claimedBy finds what a microVM still holds when its jail is already gone.
//
// THE CLAIMS OUTLIVE THE JAIL, and that asymmetry is what this exists for. Teardown
// removes the jail before it releases anything, so a Destroy interrupted between the
// two leaves a uid and a device name held by a lease nothing on the host names any
// more. A later Destroy would find no jail, conclude there was nothing to do, and
// return success — while the tap stayed attached to the bridge, which nothing
// enumerates looking for orphans.
//
// The claim records the lease, so it can be read the other way round.
func (p *Provider) claimedBy(jailID string) (resources, error) {
	var (
		res      resources
		cpus     []int
		failures []error
	)

	for _, kind := range []string{"uids", "taps", "cpus"} {
		entries, err := os.ReadDir(p.claimsDir(kind))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			failures = append(failures, fmt.Errorf("firecracker: list the %s claims: %w", kind, err))

			continue
		}

		for _, entry := range entries {
			raw, err := os.ReadFile(filepath.Join(p.claimsDir(kind), entry.Name()))
			if err != nil {
				// COULD NOT TELL WHOSE IT IS, so the inventory is incomplete, and
				// releasing from an incomplete inventory would let lifecycle authority
				// go while a claim of this jail's may remain. A claim gone since the
				// listing is simply not there.
				if !errors.Is(err, os.ErrNotExist) {
					failures = append(failures, fmt.Errorf("firecracker: could not tell whose the claim %s is: %w",
						filepath.Join(p.claimsDir(kind), entry.Name()), err))
				}

				continue
			}

			if strings.TrimSpace(string(raw)) != jailID {
				continue
			}

			if kind == "taps" {
				res.Tap = entry.Name()

				continue
			}

			n, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}

			if kind == "cpus" {
				cpus = append(cpus, n)

				continue
			}

			res.UID, res.GID = n, n
		}
	}

	res.CPUs = formatCPUList(cpus)

	return res, errors.Join(failures...)
}

// releaseOrphaned takes back what a microVM held after its jail is gone.
func (p *Provider) releaseOrphaned(ctx context.Context, res resources, jailID string) error {
	if res.zero() {
		return nil
	}

	unlock, err := p.lockClaims(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	// RE-READ UNDER THE LOCK (removeTapLocked). What claimedBy found is a snapshot
	// taken without it, and the jail is gone, so a launch may have reaped this tap's
	// claim and created its own device under the same name since. Only a claim that
	// still names this jail, over a device the kernel says is billet's, authorizes
	// deleting it.
	//
	// AND THE NAME IS KEPT WHEN THE DEVICE WOULD NOT GO. Releasing it anyway is how
	// a host wedges itself permanently: the device stays attached to the bridge,
	// nothing enumerates orphan devices, the next launch draws the same lowest-free
	// name, `ip tuntap add` refuses it, that launch fails and hands the name back —
	// and every launch after it fails the same way until an operator deletes the
	// device by hand. Keeping the claim is what lets a later teardown find the device
	// and finish the job.
	keep, err := p.removeTapLocked(ctx, res, jailID)

	// AND THE WORKSPACE VETH THE TAP'S INDEX NAMES, on the same proof, for a teardown
	// stopped between removing the jail and releasing what it held.
	linkKeep, linkErr := p.removeWorkspaceLink(ctx, res.Tap, jailID)
	keep = keepEither(keep, linkKeep)

	return errors.Join(err, linkErr, p.releaseResourcesLocked(releasable(res, keep), jailID))
}

// keepEither is what either of two teardown decisions says must stay claimed.
func keepEither(a, b resources) resources {
	if a.Tap == "" {
		a.Tap = b.Tap
	}

	return a
}

const defaultProcMountsPath = "/proc/mounts"

func (p *Provider) cgroupExecDirs() (string, []string, error) {
	// THE STOP'S PROVED ROOT (#1392): a view of a subtree would list none of them, and the
	// lifecycle-only cleanup would read that as nothing left to remove.
	root, mount, err := p.cgroupRoot()
	if err != nil {
		return "", nil, err
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return "", nil, fmt.Errorf("firecracker: list cgroup-v2 hierarchy %s: %w", root, err)
	}

	var dirs []string
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return "", nil, fmt.Errorf("firecracker: inspect cgroup entry %s: %w", entry.Name(), err)
		}
		if info.IsDir() && strings.Contains(entry.Name(), "firecracker") {
			// ON THE HIERARCHY, not mounted over: what is beneath it is what the jailer made.
			if err := p.onTheHierarchy(filepath.Join(root, entry.Name()), mount); err != nil {
				return "", nil, err
			}

			dirs = append(dirs, entry.Name())
		}
	}

	return root, dirs, nil
}

func cgroup2Mount(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("firecracker: read the mount table %s: %w", path, err)
	}

	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == "cgroup2" {
			return decodeMountPath(fields[1]), nil
		}
	}

	return "", errors.New("firecracker: no cgroup-v2 hierarchy appears in the mount table")
}

func decodeMountPath(path string) string {
	path = strings.ReplaceAll(path, `\040`, " ")
	path = strings.ReplaceAll(path, `\011`, "\t")
	path = strings.ReplaceAll(path, `\012`, "\n")

	return strings.ReplaceAll(path, `\134`, `\`)
}

// removeCgroup takes away the cgroup the jailer made for a microVM.
//
// THE FIFTH THING THAT OUTLIVES A GUEST, and the one the teardown inventory missed.
// billet passes --cgroup on every launch precisely so the jailer creates one — it
// has to, since mixing the two forms on a host is refused outright — and nothing
// removed it, so a host accumulated one empty directory per job forever.
//
// An rmdir rather than a RemoveAll: a cgroup directory's contents are kernel files
// that cannot be deleted, and a non-empty one means processes are still in it, which
// is a refusal worth hearing rather than a state to force past.
func (p *Provider) removeCgroup(j jail) error {
	// THE SAME PROVED ROOT AS THE STOP'S (#1392): a view that answered absent would read a
	// cgroup removed that is not.
	root, mount, err := p.cgroupRoot()
	if err != nil {
		return err
	}

	// AND THE EXECUTABLE'S DIRECTORY AND THE CGROUP'S ON IT, where they are there: an
	// absence read beneath a mount over either is no cgroup removed.
	for _, dir := range []string{filepath.Join(root, j.execName), filepath.Join(root, j.execName, j.id)} {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			break
		}

		if err := p.onTheHierarchy(dir, mount); err != nil {
			return err
		}
	}

	return p.removeCgroupAtFn(root, j)
}

func (p *Provider) removeCgroupAt(root string, j jail) error {
	if err := removeEmptiedCgroup(filepath.Join(root, j.execName, j.id), os.Remove, time.Sleep,
		cgroupReleaseWait); err != nil {
		return fmt.Errorf("firecracker: remove the cgroup of %s: %w", j.id, err)
	}

	return nil
}

// cgroupReleaseWait and cgroupReleasePoll bound how long a microVM's cgroup is given to
// become removable after its process is proved gone.
const (
	cgroupReleaseWait = 10 * time.Second
	cgroupReleasePoll = 20 * time.Millisecond
)

// removeEmptiedCgroup removes a cgroup whose process is gone, waiting out the kernel's
// release of it.
//
// THE PROCESS GOES BEFORE THE CGROUP SAYS SO. On Ubuntu 24.04's 6.8.0-149-generic a
// boot-verify's probe was proved gone and its cgroup's rmdir answered EBUSY every time,
// while cgroup.events went on saying populated 1 for a moment more and then 0, and six of
// seven jobs' teardowns met it, for 41 to 187 ms (measured 2026-11-09); kernel 7.0 had not
// shown it. A single rmdir failed every such teardown, and with it the release of the
// lease, until a later one retried.
// EBUSY is the only answer waited on, and only for a while: an rmdir removes nothing
// that is not empty, so a cgroup a live process still holds is refused as before.
func removeEmptiedCgroup(dir string, remove func(string) error, sleep func(time.Duration),
	wait time.Duration,
) error {
	for waited := time.Duration(0); ; waited += cgroupReleasePoll {
		err := remove(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}

		if !errors.Is(err, unix.EBUSY) || waited >= wait {
			return err
		}

		sleep(cgroupReleasePoll)
	}
}
