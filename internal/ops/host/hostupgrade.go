package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostupgrade"
	"github.com/junioryono/billet/internal/initconfig"
	"github.com/junioryono/billet/internal/lifeops"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provenance"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/releasesource"
	"github.com/junioryono/billet/internal/rollout"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/upgradeclaim"
	"github.com/junioryono/billet/internal/version"
)

// upgradeRoot is where recovery journals live.
//
// UNDER THE STATE DIRECTORY'S PARENT rather than in /tmp, because a journal that
// does not survive a reboot is a journal that is missing exactly when it is
// needed: a machine that lost power midway through an upgrade is the case the
// whole mechanism exists for.
// A VAR RATHER THAN A CONST, so a test can own the directory it writes into. The
// bookkeeping under this path is durable by design and a test that wrote to the
// real one would be a test that upgrades the machine running it.
var upgradeRoot = hostPathsFor(cli.HostOS).upgradeRoot

// activePointer is the claim one upgrade holds for the duration.
//
// A HARD LINK WITH NO-REPLACE SEMANTICS, which is the only filesystem primitive
// that is atomic across every filesystem billet runs on. A lock file opened
// O_EXCL would do as well; a hard link additionally leaves the journal reachable
// from a stable path, so a second run finds the transaction rather than only
// learning that one exists.
const activePointer = upgradeclaim.ActivePointer

// cmdHostUpgrade replaces billet on this machine, transactionally.
//
// A SEPARATE PROGRAM BECAUSE A CONTROL PLANE CANNOT INSTALL ITS OWN SUCCESSOR.
// The moment it stops, whatever was going to finish the job has stopped too — so
// this is exec'd, detached, by whatever asked for the upgrade, and everything it
// is midway through is on the disk rather than in its memory. The rollout
// controller starts it and does not wait; an operator runs it directly.
//
// IT IS ALSO THE RESUME. Run with no target against a machine that has a journal,
// it continues or unwinds the transaction that is already there — which is what
// makes an interrupted upgrade a thing that recovers rather than a thing somebody
// reconstructs by hand.
func Upgrade(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet host-upgrade", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	channel := fs.String("channel", releasesource.ChannelStable,
		"the signed channel to resolve when no --version is given")
	pin := fs.String("version", "", "an exact release to install; it never moves")
	digest := fs.String("manifest-sha256", "",
		"the manifest digest the caller resolved; this run refuses anything else")
	rolloutID := fs.String("rollout", "", "the fleet decision that asked for this upgrade")
	generation := fs.Int64("generation", 0, "that decision's fencing generation")
	skipVerify := fs.Bool("skip-signature-verification", false,
		"trust this source by other means; only for an air-gapped mirror")
	resume := fs.Bool("resume", false,
		"continue or unwind the transaction already on this machine, installing nothing new")
	reinstall := fs.Bool("reinstall", false,
		"install even if this machine already reports the release being installed; "+
			"this is what repairs a host a rollout blocked for running the right version "+
			"from bytes it did not decide on")
	allowDowngrade := fs.Bool("allow-downgrade", false,
		"install a release OLDER than the one running here; on a control plane the "+
			"ledger's release watermark is lowered to admit it, after the snapshot that "+
			"keeps the higher mark for a rollback")
	status := fs.Bool("status", false,
		"report what this machine holds — a transaction in progress, its journal, the "+
			"fleet decision it last acted on, and which release manifest produced it")
	ackPath := fs.String("ack-path", "",
		"a Unix socket to report acceptance or refusal on; a node passes this so a "+
			"preflight refusal reaches the control plane instead of being invisible")
	fromRollout := fs.Bool("from-rollout", false,
		"act on the rollout this deployment's ledger records, the way the scheduled "+
			"updater on a control-plane host does; nothing to act on exits 0")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ack := newUpgradeAck(*ackPath)
	defer ack.close()

	// A RESUME IS AN OPERATOR'S COMMAND, NEVER A DISPATCH. It finishes, unwinds or
	// abandons a transaction already here, and none of those is a job a node can
	// be told was taken: finishing drains for as long as the work takes, and
	// abandoning installs nothing. No node passes both.
	if *resume && *ackPath != "" {
		err := errors.New("--resume continues the transaction already on this machine and answers " +
			"no node; it accepts no --ack-path")
		ack.refuse(err)

		return err
	}

	if err := checkFleetInstruction(*rolloutID, *generation); err != nil {
		ack.refuse(err)

		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		ack.refuse(err)

		return err
	}

	if *status {
		reportUpgradeStatus(env)

		return nil
	}

	if *fromRollout {
		// THE LEDGER IS THE ONLY INPUT. A target, a digest, a generation or an
		// ack passed beside it would be a second opinion about a decision the
		// ledger already holds, and the point of this mode is that nothing on the
		// command line can retarget it.
		if *pin != "" || *digest != "" || *rolloutID != "" || *generation != 0 || *resume ||
			*reinstall || *ackPath != "" {
			err := errors.New("--from-rollout takes its whole instruction from the ledger and " +
				"accepts no --version, --manifest-sha256, --rollout, --generation, " +
				"--reinstall, --resume or --ack-path beside it")
			ack.refuse(err)

			return err
		}

		return hostUpgradeFromRollout(ctx, env, cfg, *cfgPath, *skipVerify)
	}

	if *resume {
		err := resumeHostUpgrade(ctx, env, cfg, *cfgPath)
		if err != nil {
			ack.refuse(err)
		} else {
			ack.accept()
		}

		return err
	}

	err = startHostUpgrade(ctx, env, cfg, *cfgPath, hostUpgradeTarget{
		channel:        *channel,
		pin:            *pin,
		digest:         *digest,
		rolloutID:      *rolloutID,
		generation:     *generation,
		skipVerify:     *skipVerify,
		reinstall:      *reinstall,
		allowDowngrade: *allowDowngrade,
	}, ack)

	// REFUSING AFTER THE FACT IS A NO-OP ONCE ACCEPTANCE WAS SENT. What the caller
	// is waiting to hear is whether this updater took the job, and a failure
	// halfway through a transaction it DID take is the journal's business, not the
	// dispatcher's — by then the caller has long stopped listening.
	ack.refuse(err)

	return err
}

// hostUpgradeFromRollout acts on the rollout the ledger records, if any.
//
// THE ROOT EXECUTOR OF A DECISION THE CONTROL PLANE CANNOT CARRY OUT ON ITSELF.
// A rollout is server-first and a process cannot install its own successor, so
// billet-upgrade.timer runs this on every control-plane host: it reads the
// fleet's decision — the open rollout, or the last completed one — through the
// operator handle, and if this machine is not on its target it runs exactly the
// transaction a node's dispatch would — same pin, same digest, same generation,
// same fences. Nothing here consults
// the channel; a channel that advanced after the decision changes nothing, which
// is the rule every other reader of a rollout already keeps.
func hostUpgradeFromRollout(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string,
	skipVerify bool,
) error {
	if !rolloutTimerApplies(env, cfg) {
		return nil
	}

	// THE LOCK FIRST, AND ONE LOCK FROM HERE THROUGH SETTLEMENT: the claim is
	// classified under it, the instruction is read under it, and a host found on
	// the target settles under it, because the binary this process runs may be a
	// candidate another updater installed and has yet to prove. A lock somebody
	// else holds is nothing to decide now, said out loud, and the timer asks
	// again in five minutes.
	tx, err := takeTxLock()
	if err != nil {
		if errors.Is(err, ErrUpgradeInProgress) {
			fmt.Fprintf(env.Stdout, "An upgrade transaction holds this host; nothing to decide until it finishes.\n")

			return nil
		}

		return err
	}

	defer tx.release()

	// A GUARDED HOST IS NOTHING TO DO, said with the guard's words and exit 0,
	// because a converge is what holds it and the timer is not what ends that.
	// A CLAIM THAT COULD NOT BE CLASSIFIED IS A FAILURE, not a guard: the timer
	// reporting success while the claim is unreadable would hide a broken
	// inspection behind a scheduled unit's zero exit.
	if err := refuseGuardedHost(tx); err != nil {
		if !errors.Is(err, errHostGuarded) {
			return err
		}

		fmt.Fprintf(env.Stdout, "%v; nothing to do.\n", err)

		return nil
	}

	target, ok, err := rolloutInstructionHolding(ctx, env, cfg, tx)
	if err != nil {
		return err
	}

	// A TRANSACTION IS CARRIED OUT BY THE BINARY INSTALLED BEFORE IT, so the
	// upgrade onto the first release that keeps only the newest recoveries
	// cannot remove anything: the controller kept all 46 of its directories
	// through v0.16.1 -> v0.16.3 (2026-10-14). The tick that finds nothing to
	// do holds the same lock and root a finished transaction does, and is where
	// that host's retention happens.
	if !ok {
		pruneRecoveriesSaying(env, tx.dir)

		return nil
	}

	target.skipVerify = skipVerify

	policy, err := app.ReleasePolicyFor(cfg, target.skipVerify)
	if err != nil {
		return err
	}

	if _, err := newHostFor(env, cfg, cfgPath, "", nil); err != nil {
		return err
	}

	// NO ACK SOCKET. There is no node waiting for an answer; the timer
	// reads the exit status and the journal, and `billet host-upgrade --status`
	// reads the rest.
	return startHostUpgradeHolding(ctx, env, cfg, cfgPath, target, newUpgradeAck(""), policy, tx)
}

// rolloutTimerApplies is the two answers the timer gives from the configuration
// alone, before any lock: no control plane here, or automatic updates off.
func rolloutTimerApplies(env cli.Env, cfg *config.Config) bool {
	if cfg.Server == nil {
		fmt.Fprintf(env.Stdout, "This host runs no control plane, so no rollout is recorded here; "+
			"nothing to do.\n")

		return false
	}

	if !cfg.Release.AutomaticUpdates() {
		fmt.Fprintf(env.Stdout, "release.automatic is false on this host, so the recorded rollout is left "+
			"to an operator; nothing to do.\n")

		return false
	}

	return true
}

// runningRelease is the release this binary is, as the upgrade decisions read
// it. A variable so a test can stand a RELEASE in for the "(devel)" a test binary
// reports, because every guard here is could-not-tell against "(devel)" and a
// test that cannot name a release cannot prove a guard holds.
var runningRelease = version.Version

// rolloutInstruction reads what the fleet's decision asks of this host, and says
// whether there is anything to do.
//
// EVERY WAY TO ANSWER "NOTHING" IS SAID OUT LOUD, because this runs unattended
// every few minutes and a silent exit 0 is indistinguishable from a timer that
// stopped firing. No control plane here; automatic updates turned off; no
// decision at all; this binary already the target.
//
// THE DECISION IS THE OPEN ROLLOUT, OR THE LAST COMPLETED ONE. A rollout's
// controller phase is one fact about one control plane, and a PostgreSQL
// standby is a second controller host that phase says nothing about: the leader
// converges, the nodes follow, the rollout completes, and the standby's own
// timer fires into a ledger with nothing open. So a host that is not on the
// last completed rollout's target takes that rollout, under its digest and its
// downgrade permission; an aborted one is an operator's decision and is left
// alone. A host already on the target is nothing to do whatever the phase says.
//
// THE HANDLE IS CLOSED BEFORE ANYTHING IS RETURNED TO ACT ON. The transaction
// that follows fences the ledger and waits for every handle opened before the
// fence to finish; one this same process left open would be one it waited on
// forever.
func rolloutInstruction(ctx context.Context, env cli.Env, cfg *config.Config) (hostUpgradeTarget, bool, error) {
	if !rolloutTimerApplies(env, cfg) {
		return hostUpgradeTarget{}, false, nil
	}

	tx, err := takeTxLock()
	if err != nil {
		if errors.Is(err, ErrUpgradeInProgress) {
			fmt.Fprintf(env.Stdout, "An upgrade transaction holds this host; nothing to decide until it finishes.\n")

			return hostUpgradeTarget{}, false, nil
		}

		return hostUpgradeTarget{}, false, err
	}

	defer tx.release()

	return rolloutInstructionHolding(ctx, env, cfg, tx)
}

// rolloutInstructionHolding reads the instruction under a lock the caller
// holds and keeps holding: what it settles, it settles under that lock.
func rolloutInstructionHolding(ctx context.Context, env cli.Env, cfg *config.Config, tx *txLock,
) (hostUpgradeTarget, bool, error) {
	if timerBarrier != nil {
		timerBarrier("instruction")
	}

	current, found, err := readFleetDecision(ctx, env, cfg)
	if err != nil {
		return hostUpgradeTarget{}, false, err
	}

	switch {
	case !found:
		fmt.Fprintf(env.Stdout, "No rollout is running and none has completed; nothing to do.\n")

		return hostUpgradeTarget{}, false, nil

	case current.State == rollout.StateAborted:
		fmt.Fprintf(env.Stdout, "Rollout %s to %s was aborted (%s), and nothing automatic restarts it; "+
			"nothing to do.\n", current.ID, current.TargetVersion, current.TerminalReason)

		return hostUpgradeTarget{}, false, nil
	}

	target := hostUpgradeTarget{
		pin:            current.TargetVersion,
		digest:         current.TargetDigest,
		rolloutID:      current.ID,
		generation:     current.Generation,
		allowDowngrade: current.Policy.AllowDowngrade,
		fromRollout:    true,
	}

	// A COMPLETED ROLLOUT IS TAKEN ONCE. The settled mark records which fleet
	// decision this host carried out — a transaction that committed, or a host
	// found already on the target — and a completed rollout at or below it is one
	// this host took, or one it was deliberately moved past: an operator's
	// `host-upgrade --version ... --allow-downgrade` on one host, a manual
	// upgrade after a completed downgrade. A timer that followed it again would
	// undo a person's decision every five minutes. A host that attempted it and
	// rolled back never settled on it and is asked again, which is what
	// rolled_back means everywhere else in a rollout. An open rollout is fenced
	// one step later by checkDecision on the other mark.
	if current.State == rollout.StateCompleted {
		settled, err := readSettled()
		if err != nil {
			return hostUpgradeTarget{}, false, err
		}

		if current.Generation <= settled {
			fmt.Fprintf(env.Stdout, "Rollout %s (decision %d) completed and this host settled on decision "+
				"%d; nothing to do.\n", current.ID, current.Generation, settled)

			return hostUpgradeTarget{}, false, nil
		}
	}

	// THE VERSION IS NOT ENOUGH TO DO NOTHING, for the reason actOnResolved gives:
	// a host running the target version from another manifest is one a rollout
	// blocks and tells an operator to reinstall, and the timer is that operator.
	// Only a POSITIVE disagreement reinstalls; a host with no record is on it.
	if version.Same(current.TargetVersion, runningRelease()) {
		if !installedDisagrees(current.TargetDigest) {
			if err := settleOnTarget(env, current, target, tx); err != nil {
				return hostUpgradeTarget{}, false, err
			}

			return hostUpgradeTarget{}, false, nil
		}

		fmt.Fprintf(env.Stdout, "This host runs %s from a manifest other than rollout %s's (%s); "+
			"reinstalling it.\n", current.TargetVersion, current.ID, current.TargetDigest)
	}

	// A COMPLETED ROLLOUT IS FOLLOWED ONLY FORWARDS, unless it was itself a
	// downgrade somebody named. The open case is fenced the same way one step
	// later, by checkDowngrade, with the same permission.
	if order, ok := version.Compare(current.TargetVersion, runningRelease()); ok && order < 0 &&
		!current.Policy.AllowDowngrade {
		fmt.Fprintf(env.Stdout, "Rollout %s's target %s is older than the %s running here and the rollout "+
			"did not allow a downgrade; nothing to do.\n", current.ID, current.TargetVersion,
			runningRelease())

		return hostUpgradeTarget{}, false, nil
	}

	switch {
	case version.Same(current.TargetVersion, runningRelease()):
		// Said above.
	case current.State == rollout.StateCompleted:
		fmt.Fprintf(env.Stdout, "Rollout %s completed at %s while this host stayed on %s; moving it "+
			"(manifest %s, decision %d).\n", current.ID, current.TargetVersion,
			runningRelease(), current.TargetDigest, current.Generation)
	case current.ControllerPhase.Converged():
		fmt.Fprintf(env.Stdout, "Rollout %s has converged a control plane on %s, and this host runs %s; "+
			"moving it (manifest %s, decision %d).\n", current.ID, current.TargetVersion,
			runningRelease(), current.TargetDigest, current.Generation)
	default:
		fmt.Fprintf(env.Stdout, "Rollout %s asks this host to move from %s to %s (manifest %s, decision %d).\n",
			current.ID, runningRelease(), current.TargetVersion, current.TargetDigest,
			current.Generation)
	}

	return target, true, nil
}

// settleOnTarget records that a host found on the decision's target has acted
// on it, under the host transaction lock.
//
// DOING NOTHING IS STILL ACTING ON THE DECISION, for the reason actOnResolved's
// own no-op gives: a host found on decision 10's target that never raised its
// mark would let a delayed decision 9 pass the fence and downgrade it. And it
// settles on the decision, so a completed rollout is not followed again after an
// operator moves this host by hand.
//
// UNDER THE TRANSACTION LOCK THE CALLER HOLDS, because the binary this process
// is running may be a candidate another updater installed a moment ago and has
// yet to prove: a host that is a node in the rollout as well has a dispatched
// updater of its own, and blessing its candidate from outside its transaction
// would settle on a decision that transaction may still roll back. The lock is
// the caller's, taken before the instruction was read, so nothing between the
// read and the settlement can be another process's.
func settleOnTarget(env cli.Env, current *rollout.Rollout, target hostUpgradeTarget, tx *txLock) error {
	if tx == nil || tx.f == nil {
		return errors.New("settleOnTarget needs the held transaction lock")
	}

	if timerBarrier != nil {
		timerBarrier("settlement")
	}

	if err := checkAndRecordDecision(target); err != nil {
		if errors.Is(err, ErrSuperseded) {
			fmt.Fprintf(env.Stdout, "This host already runs %s and has acted on a later decision than "+
				"rollout %s's; nothing to do.\n", current.TargetVersion, current.ID)

			return nil
		}

		return err
	}

	if err := recordSettled(target.generation); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "This host already runs %s, rollout %s's target; nothing to do.\n",
		current.TargetVersion, current.ID)

	return nil
}

// settlesThrough is the fleet decision an operator's own run on a control-plane
// host settles on when it commits: the newest completed rollout at the moment the
// run began, or zero.
//
// A PERSON'S DECISION ABOUT THIS HOST IS TAKEN RELATIVE TO THE FLEET'S. Without
// this, a host that had never settled on the completed rollout — a standby that
// missed it, a host set up after it — and was then deliberately put on another
// release by hand would be moved back to the rollout's target by the next timer
// tick, because nothing said the person knew. A run that serves a rollout
// settles on that rollout's own generation instead, and an open rollout is not
// settled through: its instruction is still to come, fenced by the other mark.
// A ledger that cannot be read here is said and settles nothing; the timer will
// not be able to read it either.
func settlesThrough(ctx context.Context, env cli.Env, cfg *config.Config, target hostUpgradeTarget) int64 {
	if target.fromRollout || target.generation != 0 || cfg.Server == nil {
		return 0
	}

	current, found, err := readFleetDecision(ctx, env, cfg)
	if err != nil {
		fmt.Fprintf(env.Stdout, "NOTE: the fleet's last decision could not be read (%v), so this run settles "+
			"on none; a rollout completed before it may move this host again.\n", err)

		return 0
	}

	if !found || current.State != rollout.StateCompleted {
		return 0
	}

	return current.Generation
}

// readFleetDecision is the open rollout, or the newest finished one, and
// whether there is either.
//
// THROUGH A HANDLE THAT NAMES NO RELEASE, DELIBERATELY. The host this runs on
// may be the standby the decision exists to move: the leader claimed on the
// newer release and recorded the watermark, and an open that named this older
// binary would be refused by it — exactly the refusal that is right everywhere
// else and wrong for the one read whose point is to learn what to become. The
// handle still verifies the schema is one this binary knows (an older binary
// never reads a newer schema, so a standby whose leader migrated first is
// upgraded by hand) and the deployment identity, and it writes nothing.
func readFleetDecision(ctx context.Context, env cli.Env, cfg *config.Config) (*rollout.Rollout, bool, error) {
	db, err := openStateForDecision(ctx, cfg)
	if err != nil {
		if errors.Is(err, errNoLedgerYet) {
			fmt.Fprintf(env.Stdout, "This host's control plane has not run yet, so there is no ledger to read "+
				"a rollout from; nothing to do.\n")

			return nil, false, nil
		}

		return nil, false, fmt.Errorf("server state: %w", err)
	}

	defer func() { _ = db.Close() }()

	store := rollout.New(db)

	current, err := store.Open(ctx)
	if err == nil {
		return current, true, nil
	}

	if !errors.Is(err, rollout.ErrNoRollout) {
		return nil, false, err
	}

	history, err := store.History(ctx, 1)
	if err != nil {
		return nil, false, err
	}

	if len(history) == 0 {
		return nil, false, nil
	}

	return &history[0], true, nil
}

// confirmFleetDecision re-reads the decision a `--from-rollout` run was built
// from, immediately before the run is accepted.
//
// THE INSTRUCTION WAS READ BEFORE THE LOCK, THE CLAIM AND THE RESOLUTION, and an
// operator can abort a rollout in that window, or the coordinator can replace it
// with a decision this host has not yet seen. A dispatched node is fenced against
// that by the generation the coordinator hands it; the timer hands itself its
// instruction, so it asks again. The same tuple in the same or a completed state
// is confirmed; anything else is superseded and nothing is installed. A read
// cannot close the window to zero, and what lies past it is what the decision
// fence and the digest fence already refuse.
func confirmFleetDecision(ctx context.Context, env cli.Env, cfg *config.Config, target hostUpgradeTarget) error {
	current, found, err := readFleetDecision(ctx, env, cfg)
	if err != nil {
		return err
	}

	if !found || current.ID != target.rolloutID || current.Generation != target.generation ||
		current.TargetDigest != target.digest || current.State == rollout.StateAborted {
		return fmt.Errorf("%w: rollout %s (decision %d) is no longer the deployment's decision "+
			"since this host read it; nothing was installed", ErrSuperseded, target.rolloutID,
			target.generation)
	}

	return nil
}

type hostUpgradeTarget struct {
	channel string
	pin     string
	// digest is the manifest the CALLER resolved, and it is a fence rather than a
	// convenience.
	//
	// WITHOUT IT THE ROLLOUT'S DECISION IS ONLY A VERSION STRING. The coordinator
	// resolves a channel once, to one immutable manifest, precisely so the whole
	// fleet installs the same bytes — and a node that re-resolved the channel for
	// itself would defeat that the moment the channel advanced mid-rollout, or
	// whenever a tag was moved. Passing the digest makes the node's own resolution
	// a lookup that must AGREE rather than an independent decision.
	digest string
	// rolloutID and generation are the fleet decision this serves, recorded in the
	// journal so an operator who finds a machine mid-upgrade knows what asked for
	// it and a resuming run can see which decision it belongs to.
	rolloutID string
	// fromRollout marks an instruction this host read from the ledger itself
	// rather than one a coordinator handed it, which is re-read before the
	// transaction is accepted. See confirmFleetDecision.
	fromRollout bool
	generation  int64
	skipVerify  bool
	// reinstall installs even when this machine already reports the release.
	//
	// THE REPAIR THAT DOES NOT DEPEND ON THE RECORD BEING READABLE. The ordinary
	// shortcut asks whether the installed manifest DISAGREES, and a record that is
	// damaged, or missing, answers "cannot tell" — correctly, because reinstalling
	// on cannot-tell would drain every host in a fleet to fix a diagnostic. But the
	// control plane may already hold a disagreeing digest from before that record
	// went bad, so the host stays blocked while the command it is told to run
	// decides there is nothing to do. This is the way through, and it is a person
	// asserting rather than billet inferring.
	reinstall bool
	// allowDowngrade is a person, or a rollout an operator started with
	// --allow-downgrade, asking for a release older than the one running here.
	//
	// WITHOUT IT A DOWNGRADE IS REFUSED BEFORE ANYTHING DRAINS. The ledger's
	// release watermark would refuse the older candidate at the probe anyway and
	// the transaction would roll back — correctly, and after a drain nobody
	// needed. With it, the transaction lowers the mark inside its migrate step,
	// after the snapshot that keeps the higher one for a rollback.
	allowDowngrade bool
}

// startHostUpgrade stages a verified candidate and then runs the transaction.
//
// EVERYTHING THAT CAN FAIL WITHOUT CONSEQUENCE HAPPENS FIRST. Resolving a
// channel, verifying a signature, downloading an archive, checking a digest and
// asking whether this release may replace this one are all things that go wrong,
// and every one of them goes wrong here — while the deployment is still running
// normally and the recovery is to do nothing at all.
func startHostUpgrade(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string,
	target hostUpgradeTarget, ack *upgradeAck,
) error {
	policy, err := app.ReleasePolicyFor(cfg, target.skipVerify)
	if err != nil {
		return err
	}

	// A PLATFORM WITH NO HOST IMPLEMENTATION REFUSES BEFORE THE ACK, so a
	// dispatching node reports the refusal and the rollout backs off rather than
	// recording a host as draining that could never move.
	if _, err := newHostFor(env, cfg, cfgPath, "", nil); err != nil {
		return err
	}

	// THE TRANSACTION LOCK IS TAKEN BEFORE THE NETWORK IS, and that ordering is
	// what bounds a hung updater.
	//
	// Resolving a signed channel talks to a mirror that can be slow or gone, and
	// the node waits ninety seconds for an answer before reporting a refusal — after
	// which the rollout retries every few minutes. With the lock taken after the
	// resolve, each of those retries started ANOTHER process that hung in the same
	// place, and they accumulated for as long as the mirror stayed unreachable.
	// Taken first, the one stuck process holds the lock and every retry is refused
	// immediately, so at most one uncertain updater exists per host.
	tx, err := takeTxLock()
	if err != nil {
		return err
	}

	defer tx.release()

	return startHostUpgradeHolding(ctx, env, cfg, cfgPath, target, ack, policy, tx)
}

// startHostUpgradeHolding is the transaction's entry once the lock is held.
//
// THE CLAIM IS CLASSIFIED IMMEDIATELY AFTER THE LOCK, before the platform check
// and before the network: a converge guard on this host refuses here, with the
// words a node's acknowledgement carries to the coordinator ("guarded by H
// since T"), and a hold that never returned from its publication refuses naming
// its recovery. Nothing below the classification runs on a guarded host.
func startHostUpgradeHolding(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string,
	target hostUpgradeTarget, ack *upgradeAck, policy releasesource.Policy, tx *txLock,
) error {
	if err := refuseGuardedHost(tx); err != nil {
		return err
	}

	// A CLAIM A DEAD UPDATER LEFT BEFORE STAGING IS NOT AN UPGRADE IN PROGRESS.
	// Left alone, every later dispatch was refused as one, and the host could
	// not move again until somebody ran `--resume` by hand.
	if err := abandonUntouchedClaim(env, tx); err != nil {
		return err
	}

	// A BINARY DIRECTORY THIS ACCOUNT CANNOT WRITE IS REFUSED HERE, under the
	// lock and before the network: on a Mac /usr/local/bin is root-owned until
	// the setup's chown, and finding that at the rename would be a rollback
	// after a drain nobody needed. After the lock, so a second start is still
	// refused for the lock and nothing else.
	if cli.HostOS == "darwin" {
		if err := checkBinaryDir(hostPathsFor(cli.HostOS)); err != nil {
			return err
		}
	}

	client := newReleaseClient()

	// BOUNDED BY WHEN A WAITING NODE STOPS LISTENING, the deadline the staging
	// shares.
	resolveCtx, endResolve := ack.bound(ctx)
	manifest, digest, err := resolveRelease(resolveCtx, client, policy, target.channel, target.pin)
	endResolve()

	if err != nil {
		return err
	}

	return actOnResolved(ctx, env, cfg, cfgPath, target, ack, client, manifest, digest, tx)
}

// newReleaseClient is the client a transaction resolves and stages through, a
// seam so a test can stand a release server in for GitHub.
var newReleaseClient = func() *releasesource.Client { return &releasesource.Client{} }

// The transaction's two seams after the lock: the platform check and the
// resolver, each a step a guarded host must never reach; and timerBarrier, a
// seam the timer's fixtures use to observe the lock at its instruction read
// and its settlement.
var (
	checkBinaryDir = checkBinaryDirWritable
	resolveRelease = app.ResolveTarget
	timerBarrier   func(step string)
	// resumeBarrier is where a resume has passed every refusal and is about to
	// act on the journal it read; a fixture that must prove a refusal happened
	// before any action observes it here and stops the resume with an error.
	resumeBarrier func() error
)

// refuseClaimed gives back a claim whose transaction was refused before it was
// accepted.
//
// THE DIRECTORY GOES TOO. The transaction touched nothing outside it, so the
// journal records a decision that was refused rather than an upgrade somebody
// needs to read about — and a rollout retries every few minutes, which would
// otherwise leave one behind each time.
func refuseClaimed(root *os.File, dir string, err error) error {
	claimErr := releaseClaim(root, dir)
	if claimErr == nil {
		_ = os.RemoveAll(dir)
	}

	return errors.Join(err, claimErr)
}

// actOnResolved decides and does everything that follows knowing which release is
// being asked for.
//
// SPLIT FROM THE RESOLUTION SO IT CAN BE TESTED, and the split is at the only
// boundary that helps: everything above it reaches the network to resolve a
// signed channel, and everything below it is the decision-making a review found
// two defects in. Asserting on the SHAPE of this code — which is what the gate
// here used to do — could not tell a call that runs from one that is skipped, and
// broke on a rename that changed nothing.
//
// THE HELD TRANSACTION LOCK IS AN ARGUMENT, WHICH IS THE POINT OF PASSING IT.
// Every branch below either starts a transaction or decides that this machine is
// where it was asked to be, and both are answers no process may give while
// another is midway through moving the host. Taking it here instead would be
// worse than not taking it: a flock is held by the OPEN FILE DESCRIPTION, so a
// second acquisition from a second descriptor in this same process conflicts
// exactly as another process would, and the probe that tried it refused every
// ordinary upgrade against its own caller's lock. Naming it in the signature is
// how a caller is told, since nothing else can enforce it.
func actOnResolved(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string,
	target hostUpgradeTarget, ack *upgradeAck, client *releasesource.Client,
	manifest *releasesource.Manifest, digest string, tx *txLock,
) error {
	if err := checkResolvedDigest(target, digest); err != nil {
		return err
	}

	current := hostCompatibility(cfg)

	// THE PREFLIGHT REFUSES BEFORE ANYTHING STOPS. A candidate that shares no wire
	// version with this build, or expects a ledger schema behind the installed
	// one, cannot be discovered after the switch: by then the old binary is hidden
	// and both services are down.
	warnings, err := releasesource.Compatibility(manifest, current)
	for _, w := range warnings {
		fmt.Fprintf(env.Stdout, "NOTE: %v\n\n", w)
	}

	// A REFUSAL IS A REFUSAL WHATEVER ELSE CAME BACK. The warnings are printed
	// first so an operator sees both, and then the error ends it — an earlier
	// version picked the guest-contract change out of a joined error and carried
	// on, which waved through a candidate that also shared no wire version.
	if err != nil {
		return err
	}

	// A DOWNGRADE NOBODY NAMED IS REFUSED HERE, before a drain. On a host with a
	// ledger the release watermark would refuse it at the probe and roll the
	// transaction back; on a node-only host nothing else would, and the fleet's
	// newest release would quietly be replaced by whatever an old pin said.
	if err := checkDowngrade(manifest.Version, runningRelease(), target.allowDowngrade); err != nil {
		return err
	}

	// THE FENCE IS ASKED BEFORE ANYTHING ELSE IS DECIDED, INCLUDING WHETHER THERE
	// IS ANYTHING TO DO. Putting the already-running fast path first was a defect a
	// review caught: a machine could satisfy decision 10 without ever raising its
	// mark, after which a delayed decision 9 passed a stale fence and DOWNGRADED it.
	// Doing nothing is still acting on a decision.
	//
	// This asking is cheap and touches nothing, so a superseded instruction is
	// refused without taking an exclusion it is not entitled to — which would lock
	// out the decision that replaced it for the length of a drain.
	if err := checkDecision(target); err != nil {
		return err
	}

	// THE VERSION MATCHING IS NOT ENOUGH TO DO NOTHING, and treating it as enough
	// left the one repair a blocked host has with no effect.
	//
	// A rollout BLOCKS a host that reports the target version from a different
	// manifest, and tells the operator to run this command — which then saw the
	// versions agree, declared there was nothing to do, and left the machine
	// exactly as it was. The rollout blocked it again on the next pass, and the
	// only ways out were an exemption or a reinstall nothing documented.
	//
	// POSITIVE DISAGREEMENT ONLY. A host with no record is not reinstalled: that is
	// every host in the field before one billet-driven upgrade has run, and turning
	// each of their no-op upgrades into a real transaction would stop services and
	// drain compute to fix a diagnostic.
	// ANOTHER TRANSACTION INSTALLED EXACTLY THIS TARGET while this process, still
	// the release it replaced, was reading the decision. A timer's process and a
	// dispatched updater share a host that is both controller and node; the
	// updater can commit and release the lock between the timer's read and its
	// own lock. The provenance record names the manifest the installed binary
	// came from, and when that is the target's, the decision is carried out:
	// settle on it and do nothing, rather than stop the services that just
	// started and be refused by the mark the successor recorded.
	if target.fromRollout {
		if installed, err := provenance.Installed(); err == nil && strings.EqualFold(installed, digest) {
			if err := checkAndRecordDecision(target); err != nil {
				return err
			}

			if err := recordSettled(target.generation); err != nil {
				return err
			}

			fmt.Fprintf(env.Stdout, "Another transaction has already installed %s from manifest %s on this "+
				"host; nothing to do.\n", manifest.Version, digest)

			ack.accept()

			return nil
		}
	}

	if version.Same(manifest.Version, runningRelease()) && !target.reinstall && !installedDisagrees(digest) {
		fmt.Fprintf(env.Stdout, "This machine is already running %s.\n", manifest.Version)

		// THE MARK IS RAISED EVEN THOUGH NOTHING IS INSTALLED, because what it
		// records is which decision this machine has ACTED ON, and concluding "there
		// is nothing to do" is acting on one.
		//
		// CHECKED AND RECORDED AS ONE STEP. This path takes no claim — there is no
		// transaction to exclude — so the mark's own lock is the only thing making
		// the pair atomic, and doing them separately is what let a newer decision
		// land between them and be overwritten.
		if err := checkAndRecordDecision(target); err != nil {
			return err
		}

		// ACCEPTED, BECAUSE NOTHING IS OWED. The caller asked for a machine to be on
		// a release and it is; reporting this as a refusal would have a coordinator
		// back off and ask again forever about a host that is already where it was
		// told to be.
		ack.accept()

		return nil
	}

	// WHAT THE CANDIDATE NEEDS OF THE NODE UNIT, judged only when something is to
	// be installed, and before the claim and before the node is told the job was
	// taken (#168): a rollout installs no units, and a refusal after acceptance
	// would leave the rollout waiting on a host that never moves. A host already
	// on the target installs nothing, so it settles above whatever its unit lacks.
	if err := refuseUnmetUnitRequirements(ctx, env, cfg, manifest.Version); err != nil {
		return err
	}

	// THE ROOM THE TRANSACTION WILL FILL, judged in the same place and for the same
	// reason: once the services stop, a snapshot that runs out of disk leaves a host
	// cordoned with nothing running (#802).
	if err := refuseShortOfRoom(cfg); err != nil {
		return err
	}

	dir, err := stageClaim()
	if err != nil {
		return err
	}

	journal := &hostupgrade.Journal{
		Dir:            dir,
		FromVersion:    runningRelease(),
		ToVersion:      manifest.Version,
		TargetDigest:   digest,
		RolloutID:      target.rolloutID,
		Generation:     target.generation,
		SettlesThrough: settlesThrough(ctx, env, cfg, target),
		AllowDowngrade: target.allowDowngrade,
		Ledger:         ledgerKindFor(cfg),
		PID:            os.Getpid(),
		Step:           hostupgrade.StepClaimed,
		StartedAt:      time.Now().UTC().Format(time.RFC3339Nano),
	}

	// THE JOURNAL IS ON THE DISK BEFORE THE POINTER EXISTS, so no reader can ever
	// find a claim with nothing behind it. Nothing outside this process knows the
	// directory yet, so a failure here takes it away and leaves no trace.
	if err := journal.Write(); err != nil {
		_ = os.RemoveAll(dir)

		return err
	}

	if err := publishClaim(tx.dir, dir); err != nil {
		return err
	}

	// THE FENCE IS ASKED AGAIN, AND THE CHECK AND THE RECORD ARE ONE STEP.
	//
	// The asking before the claim reads a file nothing was holding still: another
	// upgrade could have finished, raising the mark, in the window between that
	// read and this claim. And separating this check from the record leaves the
	// same window one layer down — the mark's own lock is what closes it, so both
	// happen inside one acquisition.
	//
	// RECORDED BEFORE ANY OF THE TRANSACTION HAPPENS. What it protects against is a
	// SECOND instruction, and the window that matters is the whole length of this
	// one — which is unbounded, because it contains a drain.
	if err := checkAndRecordDecision(target); err != nil {
		return refuseClaimed(tx.dir, dir, err)
	}

	// A SELF-READ INSTRUCTION IS READ AGAIN, NOW THAT THE CLAIM HOLDS THE HOST
	// STILL. Between the read and this point a rollout can have been aborted or
	// replaced; a node is told about that by its coordinator, and a timer has to
	// ask.
	if target.fromRollout {
		if err := confirmFleetDecision(ctx, env, cfg, target); err != nil {
			return refuseClaimed(tx.dir, dir, err)
		}
	}

	// THE CANDIDATE IS STAGED BEFORE THE JOB IS TAKEN, and a staging that fails
	// gives the claim back and refuses. Staged after acceptance, a download that
	// failed left a claim nothing worked on: the rollout counted the host as
	// draining with no attempt to retry, and a resume stopped both services with
	// no candidate to install (2026-11-09, a 504 on the release archive). Refused
	// here, the rollout records the refusal and backs off as for any other.
	//
	// BOUNDED BY WHEN A WAITING NODE STOPS LISTENING, one deadline from the
	// command's start that the resolve shares, so a slower download is a refusal
	// the rollout retries rather than an acceptance nobody hears. With nobody
	// waiting, as under the timer, the download takes what it takes.
	stageCtx, endStaging := ack.bound(ctx)
	staged, err := stageCandidate(stageCtx, client, manifest, dir)
	endStaging()

	if err != nil {
		return refuseClaimed(tx.dir, dir, fmt.Errorf("staging %s: %w", manifest.Version, err))
	}

	if err := journal.Advance(hostupgrade.StepStaged); err != nil {
		return refuseClaimed(tx.dir, dir, err)
	}

	// AND ASKED AGAIN BEFORE THE ANSWER: past the deadline the node has counted a
	// refusal, and an acceptance it does not hear is a transaction the rollout
	// believes was never taken.
	if err := ack.late(); err != nil {
		return refuseClaimed(tx.dir, dir, err)
	}

	// THE JOB IS TAKEN, AND THIS IS THE MOMENT IT BECAME TRUE.
	//
	// Everything that can refuse without touching the deployment has now run — the
	// channel resolved, the digest agreed, the candidate was found compatible, the
	// generation was not superseded, the claim was taken, the candidate is staged
	// and verified, and the recovery journal is on the disk and fsynced. From here
	// the transaction is recoverable by a resume even if this process dies, so
	// there is nothing left for the caller to wait for and a great deal it must
	// not wait for: the next step drains a host for as long as somebody's job
	// takes.
	//
	// AN ACCEPTANCE THE WAITING NODE DID NOT TAKE STOPS HERE, before anything is
	// stopped: the rollout does not know the job was taken, so it would count a
	// refusal and retry beside a transaction draining the host.
	if !ack.accept() {
		return refuseClaimed(tx.dir, dir, errAcceptanceLost)
	}

	fmt.Fprintf(env.Stdout, "Upgrading %s -> %s\n", journal.FromVersion, journal.ToVersion)
	fmt.Fprintf(env.Stdout, "  recovery journal %s\n", dir)
	fmt.Fprintf(env.Stdout, "  candidate %s\n\n", staged)
	fmt.Fprintf(env.Stdout, "The node stops first so its compute drains, and that wait is unbounded:\n")
	fmt.Fprintf(env.Stdout, "a job may run for days and nothing here ends one.\n\n")

	host, err := newHostFor(env, cfg, cfgPath, staged, journal)
	if err != nil {
		return err
	}

	return finishHostUpgrade(ctx, env, tx.dir, journal, host, cfgPath)
}

// ledgerKindFor says which shape of transaction a host's ledger needs.
//
// EXTERNAL FOR A DATABASE BILLET DOES NOT HOLD, and empty otherwise — a
// node-only host has no ledger, and a SQLite one is a file the transaction
// snapshots. The journal carries the answer so a resume runs the same shape.
func ledgerKindFor(cfg *config.Config) string {
	if cfg.Server != nil && cfg.Server.LedgerBackend() == config.StatePostgres {
		return hostupgrade.LedgerExternal
	}

	return ""
}

// resumeHostUpgrade continues or unwinds the transaction already on this machine.
func resumeHostUpgrade(ctx context.Context, env cli.Env, cfg *config.Config, cfgPath string) error {
	// A LIVE UPDATER IS NOT AN ABANDONED ONE, and nothing here could tell the
	// difference before this lock existed. The claim survives a crash on purpose,
	// so its presence proves a transaction was STARTED and says nothing about
	// whether a process is working on it — which is why a resume run beside a live
	// detached updater used to enter the same transaction, stopping services it was
	// starting and advancing a journal it was writing.
	tx, err := takeTxLock()
	if err != nil {
		return err
	}

	defer tx.release()

	// THE CLAIM'S SHAPE BEFORE ANY JOURNAL IS READ, through the root the lock
	// validated: a resume acts on a Go transaction's claim and on nothing else.
	shape, err := classifyClaimAt(tx.dir)
	if err != nil {
		return err
	}

	switch shape.Kind {
	case claimNone:
		fmt.Fprintf(env.Stdout, "No upgrade is in progress on this machine.\n")

		return nil
	case claimHostUpgrade:
	default:
		return refuseShape(shape)
	}

	dir := shape.Target

	// THE JOURNAL IS READ THROUGH THE ROOT THE LOCK VALIDATED: the claim's target
	// is required to be a direct child of the root, that child is opened
	// relative to the root's descriptor, and the journal is read relative to
	// that, so a root displaced at its name between the lock and this read
	// resolves nothing.
	journal, err := readJournalUnder(tx.dir, dir)
	if errors.Is(err, hostupgrade.ErrNoJournal) {
		// A CLAIM WITH NO JOURNAL IS A TRANSACTION THAT NEVER BEGAN, and it is
		// recoverable precisely because of what the ordering guarantees: the journal
		// is on the disk BEFORE the pointer is published, so a claim without one
		// means nothing on this machine was touched.
		//
		// THAT ORDERING IS ALSO WHY THIS CANNOT RELEASE A LIVE UPGRADE'S CLAIM. When
		// the pointer was published first there was a window in which a running
		// updater held a claim and had not yet written its journal, and a resume
		// landing in it would clear the claim of an upgrade that was about to stop
		// services — leaving a second one free to run on top. What remains here is a
		// backstop for a directory something else emptied, or one an older billet
		// left.
		//
		// Left alone it is the worst of both — `start` refuses because a claim exists
		// and `--resume` has nothing to continue — so a machine that lost power in
		// that window, or hit a full disk, would need a person to delete a symlink
		// before any rollout could move it again.
		fmt.Fprintf(env.Stdout, "An upgrade claimed %s and never wrote its journal, so nothing on this\n",
			dir)
		fmt.Fprintf(env.Stdout, "machine was touched. Releasing the claim; nothing else is needed.\n")

		return releaseClaim(tx.dir, dir)
	}

	if err != nil {
		return err
	}

	// THE DIRECTORY IS THE ONE THIS RESUME FOUND, NOT THE ONE THE FILE NAMES.
	//
	// `dir` came from the claim pointer; `journal.Dir` is a string inside a file on
	// disk, and everything downstream acts on it — releaseClaim compares it against
	// the pointer, and abandonClaim REMOVES it. A journal that was truncated,
	// hand-edited or restored from elsewhere could name a different path, or none,
	// and the failures are asymmetric: a wrong name makes releaseClaim quietly
	// decide the claim belongs to somebody else and leave the machine stuck, and it
	// makes a removal act somewhere nobody intended.
	journal.Dir = dir

	// A TRANSACTION AT `claimed` HAS NO CANDIDATE TO RESUME WITH, and nothing on
	// this machine was touched: the work between `claimed` and `staged` is a
	// download into its own directory. Resuming it stopped both services and
	// then failed for the missing binary (2026-11-09, ubuntu-01, after a 504 on
	// the archive); it is abandoned instead, and the rollout's next dispatch
	// starts over.
	if journal.Step == hostupgrade.StepClaimed {
		return abandonUnstaged(env, tx.dir, journal)
	}

	fmt.Fprintf(env.Stdout, "Resuming the upgrade %s -> %s, which reached %s.\n",
		journal.FromVersion, journal.ToVersion, journal.Step)

	if resumeBarrier != nil {
		if err := resumeBarrier(); err != nil {
			return err
		}
	}

	if done, err := settleResumedDecision(env, tx.dir, journal); err != nil || done {
		return err
	}

	// THE CONFIGURATION THIS RESUME LOADED, so its probes and migration read the
	// deployment it was given, as a fresh upgrade's do; an empty path fell back to
	// the service's default whatever --config said.
	host, err := newHostFor(env, cfg, cfgPath, filepath.Join(dir, "billet"), journal)
	if err != nil {
		return err
	}

	return finishHostUpgrade(ctx, env, tx.dir, journal, host, cfgPath)
}

// abandonUnstaged releases a transaction that never staged its candidate, the
// one state that provably touched nothing, and says so.
func abandonUnstaged(env cli.Env, root *os.File, journal *hostupgrade.Journal) error {
	fmt.Fprintf(env.Stdout, "An upgrade %s -> %s claimed this machine and never staged its candidate, so\n",
		journal.FromVersion, journal.ToVersion)
	fmt.Fprintf(env.Stdout, "nothing here was touched. Releasing its claim; the next instruction starts over.\n")

	return abandonClaim(root, journal.Dir)
}

// abandonUntouchedClaim releases a claim a dead updater left at `claimed`, so a
// new transaction can take the host. Called with the transaction lock held,
// which every updater holds for its whole transaction, so the claim's updater
// is gone. A claim in any other state, or one whose journal cannot be read, is
// left for publishClaim to refuse naming `--resume`.
func abandonUntouchedClaim(env cli.Env, tx *txLock) error {
	shape, err := classifyClaimAt(tx.dir)
	if err != nil || shape.Kind != claimHostUpgrade {
		return err
	}

	journal, err := readJournalUnder(tx.dir, shape.Target)
	if err != nil {
		// COULD NOT TELL WHAT IT TOUCHED, so it is not abandoned: publishClaim
		// refuses beside it naming `--resume`, which reads it again.
		fmt.Fprintf(env.Stdout, "An earlier upgrade's journal could not be read (%v); leaving its claim.\n", err)

		return nil
	}
	if journal.Step != hostupgrade.StepClaimed {
		return nil
	}

	journal.Dir = shape.Target

	return abandonUnstaged(env, tx.dir, journal)
}

// finishHostUpgrade runs the transaction and releases the claim only once the
// machine is in a state another upgrade may start from.
//
// THE CLAIM IS RELEASED FOR EXACTLY TWO OUTCOMES, and an earlier version released
// it for everything except a cordon — which a review caught. `Run` can also fail
// AFTER committing, because clearing the fence, starting the services or proving
// them stable all happen past the commit record. That machine may still be fenced
// or stopped, and releasing the pointer made `host-upgrade --resume` answer "no
// upgrade is in progress" about a host that very much has one.
//
// So: a clean success and a completed rollback release it. Everything else — a
// cordon, a committed upgrade whose services did not come back, a failure this
// build cannot classify — keeps it, because keeping it is what makes `--resume`
// find the transaction and what stops a rollout starting a second one on top.
func finishHostUpgrade(ctx context.Context, env cli.Env, root *os.File, journal *hostupgrade.Journal,
	host hostupgrade.Host, cfgPath string,
) error {
	err := hostupgrade.Run(ctx, hostupgrade.Request{Journal: journal, Host: host})

	// THE DECISION IS SETTLED HERE, AS A REQUIRED STEP OF ITS OWN. A committed
	// transaction carried its decision out whatever came after the commit, and a
	// rollback never reaches this. It is not inside RecordInstalled, whose failure
	// the transaction deliberately treats as a lost diagnostic: a mark that
	// decides whether the next timer tick moves this host again is not a
	// diagnostic, and a failure to write it is said with a non-zero exit rather
	// than swallowed.
	if journal.Step == hostupgrade.StepCommitted {
		if settleErr := settleCommitted(journal); settleErr != nil {
			err = errors.Join(err, settleErr)
		}
	}

	if errors.Is(err, hostupgrade.ErrCordoned) {
		fmt.Fprintf(env.Stdout, "\nThis machine is CORDONED. Its recovery journal is %s and is left in\n",
			journal.Dir)
		fmt.Fprintf(env.Stdout, "place; nothing about which release it is on, which schema its ledger\n")
		fmt.Fprintf(env.Stdout, "carries, or whether its compute exists is known. Look at it before\n")
		fmt.Fprintf(env.Stdout, "starting anything else here.\n")

		if errors.Is(err, hostupgrade.ErrUnrecorded) {
			sayUnrecordedRecovery(env, journal, cfgPath, err)
		}

		return err
	}

	if err != nil && !errors.Is(err, hostupgrade.ErrRolledBack) {
		fmt.Fprintf(env.Stdout, "\nThis upgrade did not finish. Its recovery journal is %s and the claim\n",
			journal.Dir)
		fmt.Fprintf(env.Stdout, "is kept, so `billet host-upgrade --resume` continues it; the machine may\n")
		fmt.Fprintf(env.Stdout, "still be fenced or have its services stopped.\n")

		return err
	}

	if claimErr := releaseClaim(root, journal.Dir); claimErr != nil {
		return errors.Join(err, claimErr)
	}

	pruneRecoveriesSaying(env, root)

	return err
}

// sayUnrecordedRecovery says how a machine is recovered from a failure its journal
// could not record: what to free, which binary to run, with which configuration and
// as whom, and what the resume will and will not do.
//
// SAID BECAUSE NOTHING ELSE SAYS IT. On 2026-11-08 a controller's rollback ran out
// of disk writing this journal, and the cordon named only that, with billet-server
// stopped and no binary at its installed path; recovery took a person who knew the
// preserved release and --resume (#802).
//
// ONLY WHAT IS ON THE DISK IS NAMED: the installed binary while it is there, else
// the copy preserved before anything stopped, else neither, said as such, since
// the same full disk can stop the preserved copy being made. THE RESUME IS NOT
// PROMISED AS A ROLLBACK: a failure the journal could not record is not in it, so a
// resume continues from the last step it did record and may finish the upgrade.
func sayUnrecordedRecovery(env cli.Env, journal *hostupgrade.Journal, cfgPath string, err error) {
	fmt.Fprintf(env.Stdout, "\nThe failure itself could not be written to the journal.\n")

	// THE JOURNAL'S OWN WRITE, NOT THE WHOLE CHAIN: the failure it was recording may
	// be a full disk elsewhere (an install into /usr), and naming the journal's
	// filesystem for it would send the operator to free the wrong one.
	if write, ok := errors.AsType[*hostupgrade.JournalWriteError](err); ok && errors.Is(write.Err, syscall.ENOSPC) {
		fmt.Fprintf(env.Stdout, "The filesystem holding %s is full. Free room on it first: local\n", journal.Dir)
		fmt.Fprintf(env.Stdout, "backups the bucket holds, or older recovery directories under %s.\n", upgradeRoot)
	}

	binary := resumeBinary(journal.Dir)
	if binary == "" {
		fmt.Fprintf(env.Stdout, "Neither %s nor %s is on the disk; put the release this machine ran (%s) at\n",
			installedBinary, filepath.Join(journal.Dir, "preserved", "billet"), journal.FromVersion)
		fmt.Fprintf(env.Stdout, "%s before resuming.\n", installedBinary)

		binary = installedBinary
	}

	account := "the account that ran this upgrade"
	if u, userErr := user.Current(); userErr == nil && u.Username != "" {
		account = u.Username + ", the account that ran this upgrade"
	}

	// QUOTED FOR A SHELL: the macOS default config lives under "Application Support".
	fmt.Fprintf(env.Stdout, "Then, as %s, run:\n\n  %s host-upgrade --resume --config %s\n\n",
		account, quoteForShell(binary), quoteForShell(cfgPath))
	fmt.Fprintf(env.Stdout, "It continues from the last step the journal recorded, which may finish the\n")
	fmt.Fprintf(env.Stdout, "upgrade rather than roll it back. If the failure says the new release may still\n")
	fmt.Fprintf(env.Stdout, "be running, prove it has stopped before resuming.\n")
}

// quoteForShell is s as one word to a POSIX shell: as it is when it holds nothing a
// shell reads specially, else in single quotes with each quote spelled '\”.
func quoteForShell(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+:@,=") == "" {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// resumeBinary is the billet a resume can run: the installed one while it is there,
// else the copy the transaction preserved before it stopped anything, else none.
func resumeBinary(dir string) string {
	for _, candidate := range []string{installedBinary, filepath.Join(dir, "preserved", "billet")} {
		//nolint:gosec // A Stat that only chooses which path a message names; nothing is opened or written.
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}

	return ""
}

// pruneRecoveriesSaying runs pruneRecoveries under the transaction lock the
// caller holds and says what it did. RETENTION NEVER DECIDES AN OUTCOME: a
// directory that could not be removed is said and left for the next pass.
func pruneRecoveriesSaying(env cli.Env, root *os.File) {
	removed, err := pruneRecoveries(root)
	if len(removed) > 0 {
		fmt.Fprintf(env.Stdout, "\nRemoved %d older recovery directories from %s; the newest %d are kept.\n",
			len(removed), upgradeRoot, keepRecoveries)
	}

	if err != nil {
		fmt.Fprintf(env.Stdout, "\nCould not remove every older recovery directory: %v\n", err)
	}
}

// settleCommitted raises the settled mark for a transaction that committed: to
// the fleet decision it served, or to the one an operator's run settles through.
func settleCommitted(journal *hostupgrade.Journal) error {
	if journal.Step != hostupgrade.StepCommitted {
		return nil
	}

	if err := recordSettled(max(journal.Generation, journal.SettlesThrough)); err != nil {
		return fmt.Errorf("the upgrade committed, but this host could not record that it "+
			"settled on the fleet's decision, so a later `host-upgrade --from-rollout` may act "+
			"on that decision again: %w", err)
	}

	return nil
}

// checkResolvedDigest refuses a release that moved underneath the decision.
//
// THE CALLER'S DIGEST WINS, AND A DISAGREEMENT IS FATAL. Reached when a channel
// advanced between the coordinator resolving it and this node acting, or when a
// tag moved: either way the bytes this run would install are not the bytes the
// fleet decided on, and installing them anyway is how one host ends up on a
// release nothing recorded.
//
// AN ABSENT DIGEST IS NOT A MISMATCH. An operator running `billet host-upgrade`
// by hand pins nothing, and refusing them would make the fleet's fence a
// requirement for the one path that has no fleet behind it.
func checkResolvedDigest(target hostUpgradeTarget, resolved string) error {
	if target.digest == "" || strings.EqualFold(target.digest, resolved) {
		return nil
	}

	return fmt.Errorf("this upgrade was asked for manifest %s but resolving %s here "+
		"produced %s, so the release moved underneath the decision; nothing was installed",
		target.digest, describeTarget(target), resolved)
}

// checkFleetInstruction refuses an instruction that is fleet-shaped but unfenced.
//
// TWO MODES, AND THEY HAVE TO BE TOLD APART EXPLICITLY. A person running this
// command carries no generation and is deliberately not fenced — the mark is a
// fleet mechanism and requiring it on the one path with no fleet behind it would
// leave nobody able to fix the machine a rollout got stuck on. Everything the
// mark protects therefore rests on "generation > 0 means this came from a
// rollout", and that inference is only sound if the two modes cannot be mixed.
//
// An instruction naming a rollout with no generation is neither: it would install
// over an arbitrarily high mark while looking like an operator at the keyboard. A
// negative one is refused everywhere for the same reason — it is not a smaller
// decision, it is a number no rollout produces.
func checkFleetInstruction(rolloutID string, generation int64) error {
	if generation < 0 {
		return fmt.Errorf("--generation %d is not a fleet decision; generations count up "+
			"from one and an operator's own run carries none", generation)
	}

	if rolloutID != "" && generation == 0 {
		return fmt.Errorf("--rollout %s names a fleet decision but --generation is not "+
			"set, so nothing here could tell whether the decision has been superseded. "+
			"Pass both, or neither for a run of your own", rolloutID)
	}

	return nil
}

// reportUpgradeStatus says what this machine is holding, and changes nothing.
//
// REPORTING ONLY, AND THAT IS THE WHOLE DESIGN. An updater that hung before it
// could answer leaves a process nothing reclaims — the transaction lock bounds it
// to one per host, because every retry is refused at once, but nothing may kill
// that one: it may already be past its claim and installing, and a machine with a
// half-replaced binary and no process finishing the job is the worst state this
// area can produce. So this puts what is knowable in front of a person and stops.
func reportUpgradeStatus(env cli.Env) {
	fmt.Fprintf(env.Stdout, "upgrade root  %s\n", upgradeRoot)

	// THE LOCK IS THE LIVENESS SIGNAL. The claim is durable and survives a crash on
	// purpose, so its presence proves a transaction was STARTED and says nothing
	// about whether a process is working on it; the flock says the opposite, since
	// the kernel drops it when its holder dies.
	if tx, err := takeTxLock(); err == nil {
		tx.release()

		fmt.Fprintf(env.Stdout, "transaction   none is running\n")
	} else if errors.Is(err, ErrUpgradeInProgress) {
		fmt.Fprintf(env.Stdout, "transaction   ONE IS RUNNING NOW\n")
	} else {
		fmt.Fprintf(env.Stdout, "transaction   could not be determined: %v\n", err)
	}

	reportUpgradeJournal(env)

	if acted, err := readDecision(); err != nil {
		fmt.Fprintf(env.Stdout, "decision      unreadable: %v\n", err)
	} else if acted == 0 {
		fmt.Fprintf(env.Stdout, "decision      this machine has acted on no fleet decision\n")
	} else {
		fmt.Fprintf(env.Stdout, "decision      %d is the newest fleet decision acted on here\n", acted)
	}

	reportProvenance(env)
}

// reportUpgradeJournal describes the transaction on this machine, if there is one.
func reportUpgradeJournal(env cli.Env) {
	shape, err := classifyClaim()
	if err != nil {
		fmt.Fprintf(env.Stdout, "journal       the claim could not be read: %v\n", err)

		return
	}

	switch {
	case shape.Kind == claimNone:
		fmt.Fprintf(env.Stdout, "journal       no upgrade has claimed this machine\n")

		return
	case shape.Kind == claimHostUpgrade && !shape.Dangling:
	default:
		fmt.Fprintf(env.Stdout, "claim         %s\n", shape)

		return
	}

	dir := shape.Target

	journal, err := hostupgrade.ReadJournal(dir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "journal       %s holds a claim billet cannot read: %v\n", dir, err)

		return
	}

	fmt.Fprintf(env.Stdout, "journal       %s -> %s, reached %s\n",
		journal.FromVersion, journal.ToVersion, journal.Step)
	fmt.Fprintf(env.Stdout, "              started %s in %s\n", journal.StartedAt, dir)

	if journal.PID > 0 {
		// NAMED, NOT ACTED ON. A pid is a number the kernel reuses, so this is
		// something for a person to look at rather than something to signal.
		fmt.Fprintf(env.Stdout, "              claimed by pid %d\n", journal.PID)
	}

	if journal.RolloutID != "" {
		fmt.Fprintf(env.Stdout, "              for rollout %s, decision %d\n",
			journal.RolloutID, journal.Generation)
	}

	if journal.Failure != "" {
		fmt.Fprintf(env.Stdout, "              FAILED: %s\n", journal.Failure)
	}
}

// reportProvenance says which release manifest produced the binary here.
func reportProvenance(env cli.Env) {
	record, err := provenance.Read()

	switch {
	case errors.Is(err, provenance.ErrNoRecord):
		fmt.Fprintf(env.Stdout, "installed     nothing here records which release manifest produced "+
			"this binary\n")
	case err != nil:
		fmt.Fprintf(env.Stdout, "installed     the record is unreadable: %v\n", err)
	default:
		fmt.Fprintf(env.Stdout, "installed     %s from manifest %s\n", record.Version, record.ManifestDigest)

		// WHETHER IT STILL DESCRIBES THIS BINARY IS A SEPARATE QUESTION, and the
		// answer an operator needs: a record left behind by a hand-replaced binary
		// looks identical to a good one until the hashes are compared.
		if _, err := provenance.Installed(); err != nil {
			fmt.Fprintf(env.Stdout, "              BUT IT NO LONGER DESCRIBES THE BINARY HERE: %v\n", err)
		}
	}
}

// installedDisagrees reports whether this machine says it came from a DIFFERENT
// manifest than the one being installed.
//
// THREE ANSWERS COLLAPSED TO ONE BOOLEAN, DELIBERATELY, and only one of them is
// true: a record naming another manifest. No record at all, and a record that no
// longer describes the running binary, both answer false — they are cases where
// billet cannot tell, and reinstalling on "cannot tell" would drain every host in
// the fleet the first time anything asked.
func installedDisagrees(digest string) bool {
	// THE ERROR IS THE WHOLE GUARD, and a second check on the value was dead code
	// dressed as one: provenance.Read refuses a record naming no manifest, so a nil
	// error always comes with a digest. Leaving the redundant clause in made the
	// real guard look optional.
	installed, err := provenance.Installed()
	if err != nil {
		return false
	}

	return !strings.EqualFold(installed, digest)
}

// describeTarget names how this run resolved its release, for a digest mismatch.
func describeTarget(target hostUpgradeTarget) string {
	if target.pin != "" {
		return target.pin
	}

	return "the " + target.channel + " channel"
}

// settleResumedDecision brings the fence up to date with a transaction that was
// interrupted, and abandons one the fleet has moved past.
//
// A CRASH BETWEEN PUBLISHING A CLAIM AND RECORDING ITS GENERATION LEAVES A
// RESUMABLE TRANSACTION THE FENCE HAS NEVER HEARD OF. Finishing it without
// recording lets a delayed older instruction pass a stale mark afterwards and
// downgrade the host, which is the exact thing the mark exists to stop.
//
// WHETHER TO FINISH IT AT ALL DEPENDS ON WHAT IT HAS ALREADY DONE, and getting
// that boundary wrong is the most expensive mistake available here.
//
// A STEP RECORDS WHAT COMPLETED, SO THE WORK AFTER IT IS ALREADY IN FLIGHT.
// `Reached(StepStopped)` reads like "has it stopped anything yet" and is not:
// preserving the installed binary, stopping the node, stopping the server and
// hiding the binary ALL run, and only then is StepStopped written. A journal
// sitting at `staged` may therefore have a host with both services down and no
// billet on the path — and abandoning it releases the claim, which leaves that
// host stopped with nothing on it that can be resumed. A review caught it; the
// first version of this used exactly that boundary.
//
// SO ONLY `claimed` IS CONCLUSIVE. The work between `claimed` and `staged` is a
// download into this transaction's own directory and nothing else, so a journal
// at `claimed` provably has not touched the machine. Everything later is
// ambiguous, and the ambiguity is resolved toward FINISHING: a superseded release
// installed on one host is a rollout that dispatches again, while a host left
// stopped is one a person has to go and find.
func settleResumedDecision(env cli.Env, root *os.File, journal *hostupgrade.Journal) (bool, error) {
	if journal.Generation <= 0 {
		return false, nil
	}

	acted, err := readDecisionFenced()
	if err != nil {
		return false, err
	}

	if journal.Generation < acted && journal.Step == hostupgrade.StepClaimed {
		fmt.Fprintf(env.Stdout, "\nThis machine has since acted on fleet decision %d and this "+
			"transaction is %d, so finishing it would install a release the deployment\n",
			acted, journal.Generation)
		fmt.Fprintf(env.Stdout, "has left behind. It never got past claiming, so nothing here was\n")
		fmt.Fprintf(env.Stdout, "touched. Abandoning it.\n")

		return true, abandonClaim(root, journal.Dir)
	}

	// RECORDED NOW, because the crash is what stopped it being recorded before.
	return false, recordDecision(journal.Generation)
}

// readJournalUnder reads the journal of a recovery directory that must be a
// direct child of the upgrade root, opening the child relative to the root's
// descriptor (a directory, never a link) and the journal relative to the
// child. The path is what the claim or the journal recorded; the read is not
// through it.
func readJournalUnder(root *os.File, dir string) (*hostupgrade.Journal, error) {
	recovery, err := openRecoveryUnder(root, dir)
	if err != nil {
		return nil, err
	}

	defer func() { _ = recovery.Close() }()

	journal, err := hostupgrade.ReadJournalAt(recovery, func(info os.FileInfo) error {
		return requireTrustedFile(filepath.Join(dir, hostupgrade.JournalName), info)
	})

	// A DIRECTORY WITH THE ROLE'S JOURNAL AND NOT THIS PROGRAM'S is a converge's
	// transaction, which the role resumes; it is neither a Go journal to load
	// nor a directory with no journal to release. A journal that cannot be
	// examined is neither: "no journal" is what a resume releases the claim
	// on, and only a positive absence may say it.
	if errors.Is(err, hostupgrade.ErrNoJournal) {
		switch _, statErr := guardStatAt(recovery, roleJournalName); {
		case statErr == nil:
			return nil, fmt.Errorf("%w: %s holds %s", errRoleJournal, dir, roleJournalName)
		case !errors.Is(statErr, os.ErrNotExist):
			return nil, fmt.Errorf("examine %s: %w", filepath.Join(dir, roleJournalName), statErr)
		}
	}

	return journal, err
}

// validateRecoveryUnder proves a recovery directory holds a complete journal
// of EITHER program, for a takeover: it answers which, and loads neither.
func validateRecoveryUnder(root *os.File, dir string) (recoveryKind, error) {
	recovery, err := openRecoveryUnder(root, dir)
	if err != nil {
		return recoveryNone, err
	}

	defer func() { _ = recovery.Close() }()

	_, err = hostupgrade.ReadJournalAt(recovery, func(info os.FileInfo) error {
		return requireTrustedFile(filepath.Join(dir, hostupgrade.JournalName), info)
	})

	switch {
	case err == nil:
		return recoveryGo, nil
	case !errors.Is(err, hostupgrade.ErrNoJournal):
		return recoveryNone, err
	}

	if _, err := readRoleJournalAt(recovery, dir); err != nil {
		return recoveryNone, err
	}

	return recoveryRole, nil
}

// openRecoveryUnder opens a recovery directory that must be a direct child of
// the upgrade root, relative to the root's descriptor (a directory, never a
// link), and judges it before anything under it is read. The path is what
// the claim or the journal recorded; the open is not through it.
func openRecoveryUnder(root *os.File, dir string) (*os.File, error) {
	name, err := recoveryChild(dir)
	if err != nil {
		return nil, err
	}

	if err := guardObserve("openat", dir, nil); err != nil {
		return nil, err
	}

	fd, err := unix.Openat(int(root.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, hostupgrade.ErrNoJournal
		}

		return nil, fmt.Errorf("open the recovery directory %s: %w", dir, err)
	}

	recovery := os.NewFile(uintptr(fd), dir)

	// THE RECOVERY DIRECTORY AND THE JOURNAL ARE JUDGED BEFORE THEY ARE
	// BELIEVED, each on the descriptor that is then read: the directory owned
	// by the account and writable by nobody else (a writable one lets another
	// account remove a journal, which reads as a transaction that never began
	// and releases the claim), the journal owned and unwritable likewise (a
	// journal that is another name of a file someone else owns is a step and a
	// generation that account chooses, and a resume acts on both). What the
	// root's boundary proves is who can name entries in it; it proves nothing
	// about an inode reached through a second name.
	info, err := recovery.Stat()
	if err != nil {
		_ = recovery.Close()

		return nil, fmt.Errorf("examine the recovery directory %s: %w", dir, err)
	}

	if err := requireTrustedDir(dir, info, 0); err != nil {
		_ = recovery.Close()

		return nil, err
	}

	return recovery, nil
}

// abandonClaim releases a claim and removes the directory behind it.
//
// ONLY FOR A TRANSACTION PROVEN TO HAVE TOUCHED NOTHING. releaseClaim keeps the
// directory on purpose — its journal is what an operator reads after a rollback
// and it holds the preserved binary and the ledger snapshot. None of that exists
// for a transaction that never got past claiming, and the journal there records a
// decision that was refused rather than an upgrade anybody needs to read about.
// Keeping them accumulates one directory per superseded instruction on a fleet
// that retries every few minutes.
func abandonClaim(root *os.File, dir string) error {
	// IT ONLY EVER REMOVES SOMETHING UNDER THE UPGRADE ROOT. The path arrives from
	// a claim pointer or a journal field, and this is the one operation here that
	// deletes a tree — so it is bounded by construction rather than by everything
	// upstream being right. An empty or outside path is a corrupted record, not an
	// instruction.
	if err := underUpgradeRoot(dir); err != nil {
		return err
	}

	if err := releaseClaim(root, dir); err != nil {
		return err
	}

	// THE TREE IS REMOVED BY ITS NAME, a direct child of the root by the check
	// above, after the pointer that named it is gone through the descriptor.
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove the abandoned recovery directory %s: %w", dir, err)
	}

	return nil
}

// readDecisionFenced reads the mark under its lock.
func readDecisionFenced() (int64, error) {
	var acted int64

	err := withDecisionLock(func() error {
		got, err := readDecision()
		acted = got

		return err
	})

	return acted, err
}

// underUpgradeRoot refuses a path that is not a recovery directory.
func underUpgradeRoot(dir string) error {
	if dir == "" {
		return errors.New("this transaction's recovery directory is not recorded, so " +
			"billet will not act on it")
	}

	// A DIRECT CHILD, not merely something underneath, AND BY ITS TEXT: recovery
	// directories are created by MkdirTemp directly in the root, so anything
	// deeper is a path this code did not make, and the operation on the other
	// side of this check deletes a tree. The text is judged as written, never
	// cleaned first: `<root>/hop/../x` collapses to `<root>/x` lexically while
	// the kernel resolves `hop` first, so a cleaned check would prove one path
	// and a later operation by name would act on another.
	if _, err := recoveryChild(dir); err != nil {
		return err
	}

	return nil
}

// recoveryChild is the one component under the upgrade root a recovery
// directory's path names, or the refusal: the path must be exactly
// `<upgrade root>/<name>` with a name that is no separator, no `.` and no `..`.
func recoveryChild(dir string) (string, error) {
	prefix := upgradeRoot + string(filepath.Separator)

	name, ok := strings.CutPrefix(dir, prefix)
	if !ok || name == "" || name == "." || name == ".." || strings.Contains(name, string(filepath.Separator)) {
		return "", fmt.Errorf("%s is not a recovery directory in %s, so billet will not "+
			"act on it", dir, upgradeRoot)
	}

	return name, nil
}

// hostCompatibility describes the running deployment for the preflight.
func hostCompatibility(cfg *config.Config) releasesource.Current {
	contract := ""
	if cfg.Node != nil && cfg.Node.Provider == config.ProviderFirecracker {
		contract = firecracker.GuestContract
	}

	return releasesource.Host(version.Version(),
		releasesource.Range{Min: nodeapi.MinVersion, Max: nodeapi.Version},
		state.LatestSchemaVersion(), contract)
}

// claimUpgrade takes the exclusion one upgrade holds for its whole duration.
//
// A SYMLINK, AND NOT A HARD LINK TO THE JOURNAL. The first version linked the
// journal FILE, which reads as tidier and is wrong: Journal.Write publishes
// through a rename, and a rename replaces the directory entry rather than the
// inode — so after the very first step the pointer named a stale copy while the
// real record moved on. Pointing at the DIRECTORY keeps the pointer correct for
// the whole transaction, and every read goes to the live journal inside it.
//
// os.Symlink FAILS IF THE DESTINATION EXISTS, atomically, which is what makes
// this an exclusion rather than a check followed by a hopeful write. Two upgrades
// on one machine would each stop services the other was starting, and the two
// journals would each describe half of what happened.
// THE POINTER IS PUBLISHED LAST, AFTER THE JOURNAL IS ALREADY IN THE DIRECTORY.
//
// Claiming first and writing the journal second left a window in which the
// machine had a claim and no journal — and that state is one `--resume` treats as
// a transaction that never began and CLEARS, because the journal precedes
// anything being staged, stopped or fenced. A resume landing in that window would
// release a claim belonging to an upgrade that was about to stop services, after
// which a second one could claim and run on top of it: two updaters starting and
// stopping the same units, which is the exact thing the claim exists to prevent.
//
// Publishing the journal first makes that state unreachable rather than
// recoverable, which is the better of the two. Two racing claims are still
// correct: both stage a directory, both write a journal, one wins the symlink and
// the loser removes its own and has touched nothing.
func stageClaim() (string, error) {
	if err := os.MkdirAll(upgradeRoot, 0o700); err != nil {
		return "", fmt.Errorf("prepare %s: %w", upgradeRoot, err)
	}

	dir, err := os.MkdirTemp(upgradeRoot, "upgrade-")
	if err != nil {
		return "", fmt.Errorf("create a recovery directory: %w", err)
	}

	return dir, nil
}

// publishClaim takes the exclusion, for a directory that already holds a journal.
func publishClaim(root *os.File, dir string) error {
	if err := unix.Symlinkat(dir, int(root.Fd()), activePointer); err != nil {
		// THE STAGED DIRECTORY GOES WITH IT. Nothing outside it knows the name, and
		// this run has touched nothing else, so leaving it would accumulate a
		// directory per refused attempt on a machine a rollout retries every few
		// minutes.
		_ = os.RemoveAll(dir)

		return fmt.Errorf("an upgrade is already in progress on this machine (%s "+
			"exists). Resume it with `billet host-upgrade --resume`, or remove the pointer "+
			"once you have read its journal: %w", activePath(), err)
	}

	// FLUSHED, because this pointer is how a resume finds the transaction at all.
	// A claim that did not survive a power cut leaves a machine mid-upgrade with
	// `--resume` answering "no upgrade is in progress" — and a second `start` then
	// takes a fresh claim and begins a new transaction on top of the first.
	return syncDirFD(root)
}

// activePath is the pointer to the transaction in progress.
func activePath() string { return filepath.Join(upgradeRoot, activePointer) }

// releaseClaim removes the pointer once a transaction has reached a durable
// decision.
//
// THE RECOVERY DIRECTORY STAYS. Its journal is the record of what happened and
// the only place the preserved binary, units and configuration live; removing it
// with the pointer would delete the evidence an operator reads after a rollback,
// and the snapshot a second attempt might still need. Retention is
// pruneRecoveries', after the claim is released, and it keeps the newest few.
func releaseClaim(root *os.File, dir string) error {
	// IT REMOVES THE CLAIM IT WAS GIVEN, NOT WHATEVER CLAIM EXISTS.
	//
	// Unlinking the pointer blind was a defect a review caught: by the time a
	// finishing transaction gets here, another upgrade may already have claimed —
	// and removing ITS pointer leaves a live updater running with no exclusion,
	// after which a third can claim and stop the same services underneath it.
	//
	// A readlink and a compare is not atomic with the unlink, and nothing in POSIX
	// offers "unlink this symlink only if it points there". What it removes is the
	// window: from the whole length of a transaction down to two syscalls, and the
	// only thing that can land inside it is another billet publishing a claim in
	// exactly that instant.
	if dir == "" {
		// NOT A LICENCE TO UNLINK WHATEVER IS THERE. Every caller knows which
		// transaction it is finishing; an empty name means a record billet could not
		// read, and releasing on that basis is how one transaction removes another's
		// exclusion.
		return errors.New("release the upgrade claim: no transaction was named, so " +
			"billet cannot tell whose claim this is")
	}

	// EVERYTHING HERE IS RELATIVE TO THE ROOT THE LOCK VALIDATED, so a root
	// displaced at its name is not the thing acted on.
	{
		switch held, err := readlinkAt(root, activePointer); {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			// A CLAIM THAT IS NOT A SYMLINK IS NOT THIS TRANSACTION'S, and it is
			// named for what it is: a converge guard or a role's pointer is never
			// released or removed from here.
			if shape, classifyErr := classifyClaimAt(root); classifyErr == nil && shape.Kind != claimHostUpgrade {
				return fmt.Errorf("release the upgrade claim: the claim is not this transaction's: %s", shape)
			}

			return fmt.Errorf("read the upgrade claim before releasing it: %w", err)
		case held != dir:
			// SOMEBODY ELSE'S CLAIM, AND LEAVING IT IS THE ONLY SAFE ANSWER. This is
			// not an error either: this transaction's own claim is already gone, which
			// is the state it was trying to reach.
			return nil
		}
	}

	if err := unix.Unlinkat(int(root.Fd()), activePointer, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("release the upgrade claim: %w", err)
	}

	// FLUSHED FOR THE SAME REASON THE CLAIM IS. A removal that did not survive a
	// power cut leaves a pointer to a finished transaction, and the next start is
	// refused against an upgrade that is over.
	return syncDirFD(root)
}

// stageCandidate downloads and unpacks the candidate binary.
func stageCandidate(ctx context.Context, client *releasesource.Client,
	manifest *releasesource.Manifest, dir string,
) (string, error) {
	// GO'S SPELLING, NOT uname's, AND THE TWO ARE BOTH IN THIS PACKAGE. hostArch()
	// answers "aarch64" because a GUEST IMAGE manifest records what uname says;
	// a release artifact is named from Go's GOOS/GOARCH, because that is what
	// GoReleaser's name template interpolates and what the install script derives.
	// Using the wrong one here selects nothing and reports the platform as
	// unpublished.
	artifact, err := manifest.Select(cli.HostOS, runtime.GOARCH, releasesource.KindArchive)
	if err != nil {
		return "", err
	}

	archive, err := client.Download(ctx, manifest.Version, artifact, dir)
	if err != nil {
		return "", err
	}

	// UNPACKED WITH tar, WHICH IS ON EVERY HOST BILLET RUNS ON. The archive's
	// digest has already been proved against the signed manifest, so what comes
	// out of it is what was published.
	cmd := candidateUnpack(ctx, archive, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("unpack %s: %w: %s", filepath.Base(archive), err, out)
	}

	staged := filepath.Join(dir, "billet")
	if err := os.Chmod(staged, 0o755); err != nil {
		return "", fmt.Errorf("make the candidate executable: %w", err)
	}

	return staged, nil
}

// candidateUnpack is the tar that unpacks the candidate from its archive.
//
// --no-same-owner BECAUSE tar RUN AS ROOT RESTORES RECORDED OWNERS by default,
// and a release archive records its builder's account (uid 1001 on the hosted
// runner): the staged candidate, and the /usr/bin/billet copied from it, came out
// 1001's (measured on a fleet 2026-09-22). GNU tar and bsdtar both spell it so.
func candidateUnpack(ctx context.Context, archive, dir string) *exec.Cmd {
	return exec.CommandContext(ctx, "tar", "--no-same-owner", "-xzf", archive, "-C", dir, "billet")
}

// rootOwner is the owner the installed binary is given by a privileged updater,
// whatever the file it is copied from says: a root-executed binary another
// account owns is one that account can replace.
type rootOwner struct{ os.FileInfo }

func (rootOwner) Sys() any { return &syscall.Stat_t{Uid: 0, Gid: 0} }

// installBinaryFrom copies a binary to installedBinary as root's under a
// privileged updater (an unprivileged one keeps its own, see fchownLike).
func installBinaryFrom(from string) error {
	return copyFileOwnedBy(from, installedBinary, rootOwner{})
}

// systemdHost is the real machine.
//
// EVERY METHOD COMPOSES SOMETHING THAT ALREADY EXISTS — lifeops for the services,
// internal/state for the fence and the snapshot — rather than reimplementing it.
// The ORDER these are called in is internal/hostupgrade's, and that is where the
// safety content lives; this file is the vocabulary.
//
// NOT UNIT TESTED, AND IT CANNOT BE. Every one of these stops a service, replaces
// a binary or migrates a database. What IS tested is the sequence, against a fake
// that records what it was asked to do — see internal/hostupgrade.
type systemdHost struct {
	ledgerHost

	staged   string
	inspect  *lifeops.Inspector
	converge *lifeops.Converger
}

// ledgerHost is the half of a host transaction that has nothing to do with the
// service manager: the fence, the snapshot, the migration, the provenance
// record and the candidate's probes.
//
// SHARED BY THE systemd AND launchd HOSTS, because these steps are about the
// ledger and the binary, and a second copy for the second manager is how the two
// platforms would come to snapshot, migrate or record differently.
type ledgerHost struct {
	// env is where the transaction's steps report, as the command's own output.
	env     cli.Env
	cfg     *config.Config
	cfgPath string
	// downgradeTo is the release the ledger's watermark is lowered to before the
	// candidate is probed, or empty for an upgrade. Read from the journal so a
	// resumed transaction keeps the permission the interrupted one was given.
	downgradeTo string
	// external marks a ledger this host does not hold — PostgreSQL — where the
	// migrate step is skipped and the lowering has to happen at the probe.
	external bool
}

func newLedgerHost(env cli.Env, cfg *config.Config, cfgPath string, journal *hostupgrade.Journal) ledgerHost {
	h := ledgerHost{env: env, cfg: cfg, cfgPath: cfgPath, external: ledgerKindFor(cfg) != ""}

	// THE PERMISSION ALONE MOVES NOTHING; ONLY A PROVED DOWNGRADE LOWERS THE MARK.
	// `--allow-downgrade` on an upgrade is harmless to every other check, and
	// were it to write the newer release here, before the candidate is probed, a
	// probe that failed on an external ledger — which has no snapshot to put the
	// mark back — would leave the restored older binary refused by a mark it
	// raised itself.
	if journal != nil && journal.AllowDowngrade {
		if order, ok := version.Compare(journal.ToVersion, journal.FromVersion); ok && order < 0 {
			h.downgradeTo = journal.ToVersion
		}
	}

	return h
}

// newHostInspector builds the inspector the transaction's systemd host runs
// systemctl through. A variable so a test can observe the deadline each
// operation is given.
var newHostInspector = func() *lifeops.Inspector { return lifeops.NewInspector() }

func newSystemdHost(env cli.Env, cfg *config.Config, cfgPath, staged string,
	journal *hostupgrade.Journal,
) *systemdHost {
	inspector := newHostInspector()

	return &systemdHost{
		ledgerHost: newLedgerHost(env, cfg, cfgPath, journal),
		staged:     staged,
		inspect:    inspector,
		converge:   lifeops.NewConverger(inspector),
	}
}

// newHostFor picks the host implementation for the service manager this
// machine runs.
//
// THE PLATFORM DECIDES, ONCE. Linux hosts are systemd units and a Mac's are
// launch agents in the operator's session; both run the same journal through
// the same order, and only the vocabulary — stop, start, prove, which files are
// preserved — differs. Anything else is refused here, before a claim is taken.
func newHostFor(env cli.Env, cfg *config.Config, cfgPath, staged string,
	journal *hostupgrade.Journal,
) (hostupgrade.Host, error) {
	switch cli.HostOS {
	case "linux":
		return newSystemdHost(env, cfg, cfgPath, staged, journal), nil
	case "darwin":
		return newLaunchdHost(env, cfg, cfgPath, staged, journal), nil
	default:
		return nil, fmt.Errorf("billet host-upgrade replaces billet under systemd or launchd, "+
			"and this host is %s; upgrade it the way it was installed", cli.HostOS)
	}
}

const (
	nodeUnit   = "billet-node.service"
	serverUnit = "billet-server.service"
	// uplinkUnit is the uplink shaper the host role installs where it enables
	// `billet uplink shape`; the package does not ship it.
	uplinkUnit = "billet-uplink.service"
)

// uplinkRestartBound is how long the shaper's restart may take: systemd's
// default stop and start bounds (TimeoutStopSec and TimeoutStartSec, ninety
// seconds each, which the role's unit leaves alone) and the settle window.
const uplinkRestartBound = 3*time.Minute + lifecycleDeadlineMargin

// StopNode stops the node and proves it stopped.
//
// UNBOUNDED BY ANYTHING HERE. The node's SIGTERM is a drain that waits for the
// compute already running for as long as it runs, and `TimeoutStopSec` in the
// unit is what eventually bounds it — losing billet's bookkeeping rather than the
// jobs. Nothing in this command imposes a shorter one: the stop runs under the
// transaction's own context, which carries no deadline, and lifeops applies
// none of its own to a stop.
//
// PROVED BY THE NODE'S OWN ENDING (#127), not by systemd's exit: a stop a
// TimeoutStopSec kill ended exits 0 too. A drain is required when an operation
// asked for one. An unproved stop fails the step, so the transaction rolls back
// with nothing installed and leaves the node stopped for an acknowledgement.
func (h *systemdHost) StopNode(ctx context.Context) error {
	if h.cfg == nil || h.cfg.Node == nil {
		return h.stop(ctx, nodeUnit)
	}

	how, err := stopNodeProved(ctx, h.converge, h.inspect, h.cfg, drainRequestedAt(nodeDrainRequestFile))
	if err != nil {
		return err
	}

	fmt.Fprintf(h.env.Stdout, "  %s\n", how)

	return nil
}

// StopServer stops the control plane, after the node's custody has settled.
func (h *systemdHost) StopServer(ctx context.Context) error {
	return h.stop(ctx, serverUnit)
}

// readImageResults reads the bare image names `images compatible --result-file`
// wrote, one per line.
func readImageResults(path string) ([]string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("the candidate said images need a generation but left no list: %w", err)
	}

	var names []string

	for line := range strings.SplitSeq(string(body), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}

	if len(names) == 0 {
		return nil, errors.New("the candidate said images need a generation and named none")
	}

	return names, nil
}

// runStaged runs the staged candidate, before it is installed.
//
// THE EXIT STATUS SURVIVES THE WRAP, because `images compatible` answers with
// it: 2 is "these images need a generation", which is an answer and not a
// failure, and a caller has to be able to tell the two apart.
func (h *systemdHost) runStaged(ctx context.Context, args ...string) error {
	// THE BINARY IS THE CANDIDATE THIS TRANSACTION STAGED, proved against the
	// signed manifest before anything stopped, and the arguments are this file's
	// own literals plus the config path the caller was started with. Nothing
	// here arrives from a manifest, a node or a guest.
	//nolint:gosec // the candidate was verified against the signed manifest and the arguments are this file's literals; see above
	cmd := exec.CommandContext(ctx, h.staged, args...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(args[:2], " "), err, out)
	}

	return nil
}

// subprocessExit reads the status a child billet exited with, or 1 for anything
// that was not a child exiting.
func subprocessExit(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}

	return 1
}

func (h *systemdHost) stop(ctx context.Context, unit string) error {
	how, err := h.converge.StopAndProve(ctx, unit)
	if err != nil {
		return fmt.Errorf("stopping %s: %w", unit, err)
	}

	fmt.Fprintf(h.env.Stdout, "  stopped %s (%s: %s)\n", unit, how.Gone, how.How)

	return nil
}

// PreserveCurrent copies what is installed into the recovery directory.
//
// THE INSTALLED FILES, NOT WHAT A PACKAGE WOULD REINSTALL. Those are not the same
// thing on any host somebody has ever edited a unit on, and a rollback that
// restored the package's idea of the units would silently discard an operator's
// drop-in as part of recovering from an unrelated failure.
func (h *systemdHost) PreserveCurrent(_ context.Context, dir string) error {
	preserved := filepath.Join(dir, "preserved")
	if err := os.MkdirAll(preserved, 0o700); err != nil {
		return fmt.Errorf("prepare the preserved directory: %w", err)
	}

	for _, path := range preservedPaths() {
		if err := copyIfPresent(path, filepath.Join(preserved, filepath.Base(path))); err != nil {
			return err
		}
	}

	return nil
}

// preservedPaths is what a rollback puts back.
//
// ONE LIST, READ BY BOTH HALVES, because two copies of it is a rollback gap with
// no symptom. PreserveCurrent and RestorePreserved each used to carry their own,
// so a path added to one and not the other would be saved and never restored —
// or restored from a copy nobody made — and nothing would fail until a rollback
// that needed it.
//
// THE PROVENANCE RECORD IS IN HERE, which is what makes a rolled-back host report
// the manifest it is ACTUALLY on rather than the one it briefly had. Without it a
// rollback would leave the new record beside the old binary, which is precisely
// the stale-record case the node-side hash refuses — so the host would report
// nothing, and a rollout would lose the one fact it had about it.
func preservedPaths() []string {
	return []string{
		installedBinary,
		"/etc/systemd/system/" + nodeUnit,
		"/etc/systemd/system/" + serverUnit,
		"/etc/billet/billet.yaml",
		provenance.Path,
	}
}

// HideBinary removes the installed executable.
func (h *systemdHost) HideBinary(_ context.Context) error {
	if err := os.Remove(installedBinary); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("hide %s: %w", installedBinary, err)
	}

	return nil
}

// Fence makes already-open operator handles refuse transactions.
func (h *ledgerHost) Fence(ctx context.Context, reason string) error {
	if h.cfg.Server == nil {
		return nil
	}

	if _, err := state.WriteMaintenanceFence(h.cfg.Server.IdentityDir, reason); err != nil {
		return err
	}

	// AND THE BARRIER, because the fence stops NEW transactions and says nothing
	// about one that began before it. Migrating underneath a transaction already
	// in flight is what the barrier exists to prevent.
	return state.WriterBarrier(ctx, h.cfg.Server.IdentityDir)
}

func (h *ledgerHost) ClearFence(_ context.Context, reason string) error {
	if h.cfg.Server == nil {
		return nil
	}

	return state.ClearMaintenanceFence(h.cfg.Server.IdentityDir, reason)
}

// SnapshotLedger writes a complete copy of the ledger.
func (h *ledgerHost) SnapshotLedger(ctx context.Context, dest string) error {
	if h.cfg.Server == nil {
		return nil
	}

	// OpenMaintenance, NOT OpenAdmin, AND THE DIFFERENCE IS THE WHOLE STEP.
	//
	// The transaction fences the ledger immediately before this, and OpenAdmin
	// REFUSES a fenced state directory — that is what the fence is for. Snapshotting
	// through it would fail on every server-bearing upgrade billet ever performed,
	// at the step whose entire purpose is making the rest reversible. A review
	// caught it; nothing here could, because this method has never run.
	//
	// The typed entry is the authorised crossing: it exists precisely so
	// fence-crossing comes from code that KNOWS it is the transaction, rather than
	// from an ambient environment variable any inherited shell could carry.
	db, err := app.OpenLedger(ctx, h.cfg, app.LedgerMaintenance)
	if err != nil {
		return fmt.Errorf("open the ledger to snapshot it: %w", err)
	}

	defer func() { _ = db.Close() }()

	// VACUUM INTO REFUSES AN EXISTING DESTINATION, which is a free no-clobber: a
	// resumed run cannot silently overwrite the snapshot it is about to restore
	// from.
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear a previous snapshot: %w", err)
	}

	return db.SnapshotInto(ctx, dest)
}

// RestoreLedger puts the snapshot back.
func (h *ledgerHost) RestoreLedger(_ context.Context, from string) error {
	if h.cfg.Server == nil {
		return nil
	}

	// THE SNAPSHOT IS ROOT'S AND THE LEDGER IS THE SERVICE ACCOUNT'S. The snapshot
	// was taken by the root updater into its own 0700 recovery directory, and a
	// copy that kept its owner handed the control plane, which runs as the account
	// that owns the identity directory, a ledger it could not open. The directory's
	// owner is the one fact about that account this process has, and it is set on
	// the staging file BEFORE the copy's sync and rename, so a power cut after the
	// journal records the rollback cannot leave a ledger that is root's again.
	dir, err := identityOwner(h.cfg.Server.IdentityDir)
	if err != nil {
		return fmt.Errorf("read who owns %s: %w", h.cfg.Server.IdentityDir, err)
	}

	return copyFileOwnedBy(from, filepath.Join(h.cfg.Server.IdentityDir, "billet.db"), dir)
}

// chownFd is (*os.File).Chown, a variable so a test can see what would be given
// away and to whom.
var chownFd = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }

// fchownLike gives the open file the owner and group of what info describes,
// through its descriptor and never through its name. A stat that carries no
// owner (not a Unix stat) is left alone rather than guessed at.
//
// ONLY THE PRIVILEGED UPDATER GIVES ANYTHING AWAY. The systemd transaction is
// root, and every file it writes would otherwise be root's; the launchd
// transaction runs as the operator, whose copies are already the operator's, which
// is what the launch agents expect, and whose one prerequisite is writable parent
// directories: a binary a `sudo` once installed is root's, readable, and its copy
// asked to become root's again would be refused with EPERM and end every upgrade
// on that Mac.
func fchownLike(f *os.File, info os.FileInfo) error {
	if geteuid() != 0 {
		return nil
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}

	return chownFd(f, int(st.Uid), int(st.Gid))
}

// identityOwner reads who owns the identity directory, a variable so a test can
// name an owner the test process is not.
var identityOwner = os.Stat

// InstallCandidate puts the staged binary in place.
func (h *systemdHost) InstallCandidate(_ context.Context) error {
	return installBinaryFrom(h.staged)
}

// RecordInstalled writes which manifest produced the binary now in place.
//
// THE HASH IS TAKEN FROM THE FILE THAT WAS JUST INSTALLED rather than from the
// staged copy, so the record describes what a reader will actually find. They are
// the same bytes; hashing the destination is what makes that a fact rather than
// an assumption about the copy.
func (h *ledgerHost) RecordInstalled(_ context.Context, digest, release string) error {
	if digest == "" {
		// AN OPERATOR'S OWN RUN PINS NOTHING, and a record naming no manifest would
		// be a file every reader has to distrust. Leaving the previous record in
		// place is wrong too — it describes bytes that are gone — so it goes, and
		// the host reports nothing until something installs it with a digest.
		if err := os.Remove(provenance.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear the stale provenance record: %w", err)
		}

		return nil
	}

	sum, err := provenance.HashFile(installedBinary)
	if err != nil {
		return err
	}

	return provenance.Write(provenance.Record{
		Version: release, ManifestDigest: digest, BinarySHA256: sum,
	})
}

// Migrate opens the ledger with the candidate as its only writer.
//
// THROUGH THE CANDIDATE, NOT THIS PROCESS. This binary is the OLD one; opening
// the ledger here would apply the old build's migrations, which is the opposite
// of what an upgrade needs. The candidate's own `--upgrade-probe` is what runs.
func (h *ledgerHost) Migrate(ctx context.Context) error {
	// THE WATERMARK IS LOWERED BEFORE THE CANDIDATE TOUCHES THE LEDGER, and only
	// for a downgrade somebody asked for. The snapshot one step back keeps the
	// higher mark, so a rollback of the downgrade restores the refusal with the
	// rest of the ledger. Done through this binary's maintenance handle because
	// the candidate, being the older one, is exactly what the mark refuses.
	if err := h.lowerWatermark(ctx); err != nil {
		return err
	}

	// --maintenance-probe FOR THE SAME REASON THE SNAPSHOT USES OpenMaintenance.
	// The ledger is fenced at this point, and an ordinary `billet check` is an
	// operator command: it opens through OpenAdmin and is refused. The flag is what
	// says "I am the transaction", and `billet check` is its one caller.
	return h.runCandidate(ctx, "check", "--config", h.configPath(), "--maintenance-probe")
}

// lowerWatermark admits the older candidate to the ledger, when asked to.
func (h *ledgerHost) lowerWatermark(ctx context.Context) error {
	if h.downgradeTo == "" || h.cfg.Server == nil {
		return nil
	}

	if err := lowerReleaseWatermark(ctx, h.cfg, h.external, h.downgradeTo); err != nil {
		return err
	}

	fmt.Fprintf(h.env.Stdout, "  lowered the ledger's release watermark to %s, as asked\n", h.downgradeTo)

	return nil
}

// The two handles a lowering may go through, as variables so a test can prove
// which one an external ledger gets without a database of either kind.
var (
	lowerThroughMaintenance = openStateMaintenance
	lowerThroughAdmin       = openStateAdmin
)

// lowerReleaseWatermark moves the ledger's mark down to the release being
// installed, through the handle that may.
//
// THE MAINTENANCE HANDLE ON A LOCAL LEDGER, which is fenced and snapshotted by
// now, and THE OPERATOR HANDLE ON AN EXTERNAL ONE, which is neither: the probe
// handle a PostgreSQL maintenance open returns refuses every write, and the
// server on this host is stopped, so the operator handle is the one that can. On
// an active-passive pair the other controller may still be serving the newer
// release; lowering under it admits this host and nothing else, and that
// controller re-records the mark the next time it claims. A variable so a test
// can see which host step asks, and with what.
var lowerReleaseWatermark = func(ctx context.Context, cfg *config.Config, external bool,
	release string,
) error {
	open := lowerThroughMaintenance
	if external {
		open = lowerThroughAdmin
	}

	db, err := open(ctx, cfg)
	if err != nil {
		return fmt.Errorf("open the ledger to lower its release watermark: %w", err)
	}

	defer func() { _ = db.Close() }()

	return db.SetReleaseWatermark(ctx, release)
}

// PrepareImages pulls a guest generation the candidate accepts, for every image
// this host's firecracker tiers boot.
//
// THE CANDIDATE DECIDES, FROM THE STAGED BINARY. `images compatible` reads the
// guest contract out of the binary that runs it, so it is the staged candidate
// that has to ask whether each configured image speaks its contract; this
// binary would answer for the release being replaced. Its exit status is the
// answer: 0 is nothing to do, 2 names the images that need a generation in the
// result file, and anything else could not tell, which refuses the upgrade
// rather than reading as "nothing to do". The pull is the same `images pull
// --verify` an operator runs, so the generation is imported, booted and
// promoted under the same rules, by the candidate that will boot it. This is
// the Go half of what the Ansible host role's transaction already did.
func (h *systemdHost) PrepareImages(ctx context.Context) error {
	if h.cfg.Node == nil || h.cfg.Node.Provider != config.ProviderFirecracker ||
		h.cfg.Node.Ceph == nil {
		return nil
	}

	result := filepath.Join(filepath.Dir(h.staged), "guest-images-to-refresh")

	err := h.runStaged(ctx, "images", "compatible", "--config", h.configPath(),
		"--result-file", result)
	if err == nil {
		fmt.Fprintf(h.env.Stdout, "  the candidate has nothing to prepare among this host's guest images\n")

		return nil
	}

	if subprocessExit(err) != 2 {
		return fmt.Errorf("the candidate could not say whether this host's guest images are "+
			"compatible with it: %w", err)
	}

	names, err := readImageResults(result)
	if err != nil {
		return err
	}

	for _, name := range names {
		fmt.Fprintf(h.env.Stdout, "  pulling and verifying a generation of %s the candidate can boot\n", name)

		if err := h.runStaged(ctx, "images", "pull", "--verify", "--config", h.configPath(),
			name); err != nil {
			return fmt.Errorf("pulling a generation of %s the candidate accepts: %w", name, err)
		}
	}

	return nil
}

// ProbeReady starts the candidate under units that poll nothing.
//
// ON AN EXTERNAL LEDGER THE DOWNGRADE'S LOWERING HAPPENS HERE, because the
// migrate step that does it on a local ledger is skipped there, and the
// candidate's probe is exactly what the higher mark would refuse.
func (h *ledgerHost) ProbeReady(ctx context.Context) error {
	if h.external {
		if err := h.lowerWatermark(ctx); err != nil {
			return err
		}
	}

	if h.cfg.Server != nil {
		if err := h.runCandidate(ctx, "server", "--config", h.configPath(),
			"--upgrade-probe"); err != nil {
			return fmt.Errorf("the candidate could not open what it inherited: %w", err)
		}
	}

	if h.cfg.Node != nil {
		if err := h.runCandidate(ctx, "node", "--config", h.configPath(),
			"--upgrade-probe"); err != nil {
			return fmt.Errorf("the candidate's node could not initialise its provider: %w", err)
		}
	}

	return nil
}

// serverStateDir is the directory the host's SQLite ledger is in, or "" on a host
// with no control plane or whose ledger is PostgreSQL's: a billet.db left in its
// identity directory is no ledger anything scans.
func (h *ledgerHost) serverStateDir() string {
	if h.cfg == nil || h.cfg.Server == nil || h.cfg.Server.LedgerBackend() == config.StatePostgres {
		return ""
	}

	return serverStateDir(h.cfg)
}

// candidateProbeDeadline bounds a candidate that neither reports ready nor
// exits, with a ledger its scan's floor covers; a larger one adds what its scan
// is given beyond the floor. Both probes open a ledger and build an allocator or
// a provider, and the ledger's open may take state.StartupBound when its scan
// reads cold, as it does with the services stopped (55 seconds measured on the
// reference controller, 2026-10-17); what the bound is for beyond that is a
// wedged candidate, which would otherwise hold the transaction with the
// services already stopped (TestTheCandidateProbeOutlastsAColdLedgerOpen). A
// variable so a test can shorten it.
var candidateProbeDeadline = 3 * time.Minute

// probeStopGrace is how long a legacy candidate is given to leave on SIGTERM
// before it is killed. A variable for the tests.
var probeStopGrace = 10 * time.Second

// probeUsageWaitDelay bounds the usage question's reaping and how long it waits
// for the candidate's output to close after the candidate has exited. A -h that
// left a process holding its output would otherwise hold the transaction, with
// the services already stopped, which is the outage this whole step exists to
// end; and that process is a live descendant, which cordons. A variable for the
// tests.
var probeUsageWaitDelay = 10 * time.Second

// probeUsageDeadline bounds the usage question itself: a -h that has neither
// exited nor closed its output by then is killed and refused. A variable for the
// tests.
var probeUsageDeadline = 30 * time.Second

// probeOutputGrace bounds how long the candidate's output may stay open after
// the candidate itself has exited. A descriptor still open then belongs to a
// process that kept the candidate's output, which this probe will not hunt by
// number, and the probe fails rather than leave it behind the transaction. It
// also bounds how long a killed candidate's exit is waited for. A variable for
// the tests.
var probeOutputGrace = 15 * time.Second

// holdFlagName is the flag a candidate lists when its probe exits unless told to
// hold. Its presence in the candidate's own usage text is what tells the two
// probe protocols apart.
const holdFlagName = "upgrade-probe-hold"

// probeReadyLine matches a WHOLE line one of the two probes prints, anchored at
// both ends, so neither a refusal that quotes the words nor one that begins with
// the sentence and goes on to say what failed can pass as the answer.
var probeReadyLine = regexp.MustCompile(`^(?:` + regexp.QuoteMeta(ServerProbeReadyLine) + `|` +
	strings.ReplaceAll(regexp.QuoteMeta(NodeProbeReadyFormat), "%s", "[^:]+") + `)$`)

// probeOutput collects a candidate's output and notices the readiness line in it.
type probeOutput struct {
	// mark is the cli.RefusalMarkEnv the candidate was handed.
	mark    string
	mu      sync.Mutex
	buf     bytes.Buffer
	scanned int
	ready   chan struct{}
	seen    bool
	readErr error
}

func (p *probeOutput) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.buf.Write(b)

	if p.seen {
		return len(b), nil
	}

	data := p.buf.Bytes()

	for {
		nl := bytes.IndexByte(data[p.scanned:], '\n')
		if nl < 0 {
			break
		}

		line := data[p.scanned : p.scanned+nl]
		p.scanned += nl + 1

		if probeReadyLine.Match(line) {
			p.seen = true
			close(p.ready)

			break
		}
	}

	return len(b), nil
}

// String is everything the candidate said, without the mark.
func (p *probeOutput) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()

	said, _, _ := p.split()

	return said
}

// split is everything the candidate said without the mark cli.Main writes before
// its error, and what it said after the mark, when it wrote one. Held under p.mu.
func (p *probeOutput) split() (string, string, bool) {
	data := p.buf.String()
	if p.mark == "" {
		return data, "", false
	}

	frame := "\n" + p.mark + "\n"

	at := strings.LastIndex(data, frame)
	if at < 0 {
		return data, "", false
	}

	before, after := data[:at], data[at+len(frame):]
	if before != "" && !strings.HasSuffix(before, "\n") {
		before += "\n"
	}

	return before + after, strings.TrimRight(after, "\n"), true
}

// refusal is what the candidate said as its own error, or empty when it wrote
// none: everything after the mark cli.Main writes before the error or, when
// lastLine allows it, from a candidate that writes no mark, from its last line
// beginning cli.ErrorPrefix to the end (#1255).
func (p *probeOutput) refusal(lastLine bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	data, refusal, marked := p.split()

	switch {
	case marked:
		return refusal
	case !lastLine:
		return ""
	}

	at := strings.LastIndex(data, "\n"+cli.ErrorPrefix)
	switch {
	case at >= 0:
		at++
	case strings.HasPrefix(data, cli.ErrorPrefix):
		at = 0
	default:
		return ""
	}

	return strings.TrimRight(data[at:], "\n")
}

// sawReadyLine reports whether the readiness line was ever printed. Read after
// the output has closed, it is the whole answer, whichever channel a select
// happened to pick while the candidate was running.
func (p *probeOutput) sawReadyLine() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.seen
}

// drain copies the candidate's output until the last descriptor on it closes,
// then says so.
//
// A READ ERROR IS NOT A CLOSE. The read ending because the pipe broke says nothing
// about who still holds it or what was left unread, so the error is kept where
// the verdict can see it, and the verdict treats it as a could-not-tell.
func (p *probeOutput) drain(r io.Reader, eof chan<- struct{}) {
	defer close(eof)

	if _, err := io.Copy(p, r); err != nil {
		p.mu.Lock()
		p.readErr = err
		p.mu.Unlock()
	}
}

// readError is the error the drain ended on, or nil for a clean end-of-file.
func (p *probeOutput) readError() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.readErr
}

// candidateHoldsOnFlag asks the candidate which probe protocol it speaks, by
// reading its own usage text.
//
// A RELEASE THROUGH v0.9.0 PRINTS THE READINESS LINE AND HOLDS; A LATER ONE EXITS
// UNLESS TOLD TO HOLD, and the flag that tells it is listed in its usage. Every
// generation prints its flags to stdout and exits zero on -h, measured, so the
// question has one honest answer per binary, and a candidate that cannot even
// say what it accepts is refused here rather than probed. THE SAME PIPE DISCIPLINE
// AS THE PROBE: the parent owns the output, reads it to its end, and a process
// that still holds it once the usage has exited is a live descendant of the
// candidate, which cordons rather than being rolled back over, because a pipe can
// prove it exists and cannot prove it never opened the ledger.
func candidateHoldsOnFlag(ctx context.Context, what string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeUsageDeadline)
	defer cancel()

	reader, writer, err := os.Pipe()
	if err != nil {
		return false, fmt.Errorf("%s -h: open the usage's output: %w", what, err)
	}

	defer func() { _ = reader.Close() }()

	usage := &probeOutput{ready: make(chan struct{})}
	eof := make(chan struct{})

	// NOT exec.CommandContext: its deadline kill runs beside its Wait, and on a
	// kernel without pidfd that is a signal to a number the Wait may just have
	// freed (Go's own os package says so). The deadline is kept here and every
	// signal goes through the handle before the one Wait.
	//nolint:noctx // the deadline is kept here, its kill precedes the one Wait; see above
	cmd := exec.Command(installedBinary, what, "-h")
	cmd.Stdout = writer
	cmd.Stderr = writer

	if err := cmd.Start(); err != nil {
		_ = writer.Close()

		return false, fmt.Errorf("%s -h: %w", what, err)
	}

	_ = writer.Close()

	go usage.drain(reader, eof)

	// THE OUTPUT CLOSING OR THE DEADLINE, then SIGKILL through the handle while
	// the usage is still unreaped, then the one Wait. A -h that has exited is a
	// zombie the kill cannot hurt; one still running past its bound is refused.
	select {
	case <-eof:
	case <-ctx.Done():
	}

	killErr := signalHandle(cmd, syscall.SIGKILL)
	reaped, err := reap(cmd, probeUsageWaitDelay)
	closed := awaitClosed(eof, probeUsageWaitDelay)

	switch {
	case !reaped:
		return false, fmt.Errorf("%w: %s -h was sent SIGKILL and its exit never arrived within %s "+
			"(kill: %v): %s", hostupgrade.ErrUnsafeToRestore, what, probeUsageWaitDelay, killErr,
			usage)
	case !closed:
		return false, fmt.Errorf("%w: %s -h exited but something it started still holds its "+
			"output after %s (exit: %v): %s", hostupgrade.ErrUnsafeToRestore, what,
			probeUsageWaitDelay, err, usage)
	case usage.readError() != nil:
		return false, fmt.Errorf("%w: %s -h: its output could not be read to its end, so what "+
			"it said and what still holds it are both unknown: %w", hostupgrade.ErrUnsafeToRestore,
			what, usage.readError())
	case ctx.Err() != nil:
		return false, fmt.Errorf("%s -h: the candidate's usage neither finished nor closed its "+
			"output within %s: %w: %s", what, probeUsageDeadline, ctx.Err(), usage)
	case err != nil:
		return false, fmt.Errorf("%s -h: the candidate's usage could not be read: %w: %s",
			what, err, usage)
	}

	return strings.Contains(usage.String(), holdFlagName), nil
}

// runCandidate proves the candidate can come up, by running it as a probe.
//
// TWO PROTOCOLS, AND THE CANDIDATE SAYS WHICH IT SPEAKS. A candidate that lists
// --upgrade-probe-hold exits once it has proved what it can and prints nothing;
// its exit status is its whole answer, and a readiness line from it is a broken
// protocol, refused. A candidate that does not list the flag is a release
// through v0.9.0: it prints the readiness line and holds until stopped, and
// until v0.9.1 this parent waited only for exit, so every self-upgrade hung at
// this step with the services already stopped (the rollout rehearsal,
// 2026-09-05). To such a candidate the line means "stop me", the stop is sent,
// and the candidate answers it the way every release through v0.9.0 does: its
// lifecycle context ends and it exits ZERO. So its exit status is its verdict
// there too, and a signalled death is a refusal whoever sent the signal: a probe
// that died by SIGTERM did not shut down, and one that had to be killed has not
// proved it can stop. The line is the ONLY proof a legacy candidate offers, so one
// that exits without saying it has proved nothing, whatever its status. A
// candidate that neither exits nor speaks inside the deadline is a could-not-tell,
// and a could-not-tell fails the probe rather than passing it.
//
// THE CANDIDATE IS NOT REAPED UNTIL THE LAST SIGNAL IT MIGHT BE SENT HAS GONE. A
// pid is anchored for as long as its process is unreaped, zombie included, so a
// signal sent before Wait cannot reach anything but the candidate, on every
// platform; a signal sent after Wait is a number that may be somebody else's.
// So Wait runs only once no further signal will follow, and the deadline is this
// function's rather than exec.CommandContext's, whose kill runs beside its Wait
// and, on a kernel without pidfd, is a signal to a number the Wait may just have
// freed (Go's own os package says so). Nothing is ever signalled by
// process-group number. Every candidate is sent SIGKILL before it is reaped,
// because its output closing proves nothing about it being gone: one that exited
// is a zombie the kill cannot change, one that closed its output and kept running
// is killed and refused. A candidate whose exit never arrives after that is one
// the kernel is holding, which cordons the host rather than being rolled back
// over.
//
// Anything that still holds the candidate's output when the candidate has gone
// is found by that output staying open, and it is a live descendant, so the host
// is cordoned rather than rolled back over it: the pipe proves the process
// exists and cannot prove it never opened the ledger. Nothing is hunted by
// number. A process that closed the output before detaching is not seen, and
// that is the limit of what a pipe can tell. The parent owns the pipe and reads
// it to its end before writing any verdict, so a refusal keeps every word.
func (h *ledgerHost) runCandidate(ctx context.Context, args ...string) error {
	what := args[0]

	// ONLY THE TWO COMMANDS WITH A PROBE PROTOCOL ARE ASKED WHICH THEY SPEAK. Any
	// other candidate command answers by its exit status alone, and a readiness
	// line from one would be as much a broken protocol as from a fixed probe.
	holdsOnFlag := true

	if what == "server" || what == "node" {
		var err error

		if holdsOnFlag, err = candidateHoldsOnFlag(ctx, what); err != nil {
			return err
		}
	}

	// AND WHAT THE LEDGER'S SCAN IS GIVEN BEYOND ITS FLOOR, which grows with its
	// size (#1553): the deadline was sized from the floor.
	// A NODE'S PROBE OPENS NO LEDGER, and is given nothing for one.
	deadline := candidateProbeDeadline
	if what != "node" {
		deadline += state.ScanBeyondFloorAt(h.serverStateDir())
	}

	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	reader, writer, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("%s: open the probe's output: %w", what, err)
	}

	defer func() { _ = reader.Close() }()

	out := &probeOutput{mark: cli.NewRefusalMark(), ready: make(chan struct{})}
	eof := make(chan struct{})

	// NOT exec.CommandContext, for the reason candidateHoldsOnFlag gives: the
	// deadline is this function's, and its kill goes through the handle before Wait.
	//nolint:noctx // the deadline is kept here, its kill precedes the one Wait; see above
	cmd := exec.Command(installedBinary, args...)
	cmd.Stdout = writer
	cmd.Stderr = writer
	// THE CANDIDATE DECIDES BY ITS FLAG, NOT BY WHAT IT INHERITS, and a socket
	// that reached it anyway would carry its readiness to a unit that never asked.
	cmd.Env = append(withoutNotifySocket(os.Environ()), cli.RefusalMarkEnv+"="+out.mark)

	if err := cmd.Start(); err != nil {
		_ = writer.Close()

		return fmt.Errorf("%s: %w", what, err)
	}

	// THE PARENT'S COPY OF THE WRITE END CLOSES NOW, so end-of-file on the read end
	// means every process holding the candidate's output has gone.
	_ = writer.Close()

	go out.drain(reader, eof)

	var stopErr error

	if holdsOnFlag {
		// A FIXED CANDIDATE IS NEVER SIGNALLED WHILE IT RUNS: it exits by itself,
		// and its output closing is the first sign of that, or the deadline is.
		select {
		case <-eof:
		case <-ctx.Done():
		}
	} else {
		// THE LINE, OR THE OUTPUT CLOSING, OR THE DEADLINE, whichever comes first;
		// no reaping yet, so a stop sent below reaches the candidate and only it.
		select {
		case <-out.ready:
			stopErr = signalHandle(cmd, syscall.SIGTERM)

			grace := time.NewTimer(probeStopGrace)
			defer grace.Stop()

			select {
			case <-eof:
			case <-grace.C:
			case <-ctx.Done():
			}
		case <-eof:
		case <-ctx.Done():
		}
	}

	// SIGKILL EVERY TIME, because the output closing proved only that the output
	// closed: a candidate that exited, on the stop or on its own, is a zombie the
	// kill cannot hurt, and one still running past its bound is not left behind
	// the transaction. Then, with every signal behind us, the one Wait.
	if e := signalHandle(cmd, syscall.SIGKILL); e != nil && stopErr == nil {
		stopErr = e
	}

	reaped, err := reap(cmd, probeOutputGrace)

	// THE OUTPUT IS READ TO ITS END BEFORE ANY VERDICT IS WRITTEN, on every path,
	// because Wait and the drain have no order between them and a quick refusal
	// would otherwise lose the words it was refused with. Output still open past
	// the grace is a process that kept the candidate's output and outlived it.
	closed := awaitClosed(eof, probeOutputGrace)
	ready := out.sawReadyLine()

	// THE UNSAFE VERDICTS COME FIRST, ahead of any reading of what the candidate
	// said or how it exited, because they are about whether anything of it is
	// still alive, and nothing may be restored over a process that is.
	switch {
	case !reaped:
		// A candidate sent SIGKILL whose exit never arrived is one the kernel is
		// holding, and restoring the ledger under a process that may still have
		// it open is the one outcome worse than this.
		return fmt.Errorf("%w: %s was sent SIGKILL and its exit never arrived within %s "+
			"(stop signal: %v): %s", hostupgrade.ErrUnsafeToRestore, what, probeOutputGrace,
			stopErr, out)
	case !closed:
		// The open output proves a descendant exists; it cannot prove that
		// descendant never opened the ledger. Whatever else this candidate did,
		// that is what decides.
		return fmt.Errorf("%w: %s has gone but something it started still holds its output %s "+
			"after its exit arrived (exit: %v, said ready: %t): %s", hostupgrade.ErrUnsafeToRestore,
			what, probeOutputGrace, err, ready, out)
	case out.readError() != nil:
		return fmt.Errorf("%w: %s: its output could not be read to its end, so what it said "+
			"and what still holds it are both unknown: %w", hostupgrade.ErrUnsafeToRestore, what,
			out.readError())
	case holdsOnFlag && ready:
		// READ FROM THE CLOSED OUTPUT, not from which channel a select picked while
		// the candidate ran, so a fixed candidate that printed the line and exited
		// in the same instant is refused all the same.
		return fmt.Errorf("%s: printed the readiness line without being told to hold, which no "+
			"release that lists --%s does (exit: %v): %s", what, holdFlagName, err, out)
	case !holdsOnFlag && !ready:
		// A RELEASE THROUGH v0.9.0 PROVES READINESS ONLY BY SAYING SO. Whatever its
		// exit status, one that never said it has shown nothing, and a zero here
		// is a could-not-tell.
		return fmt.Errorf("%s: a release without --%s proves readiness only by printing the "+
			"readiness line, and this one never did (exit: %v): %s", what, holdFlagName, err, out)
	}

	if err := judgeExit(ctx, what, deadline, err, out, ready); err != nil {
		if stopErr != nil {
			return fmt.Errorf("%w (and the stop signal answered: %w)", err, stopErr)
		}

		return err
	}

	return nil
}

// reap waits, once the last signal the candidate might be sent has gone, for the
// kernel to hand over its exit. false means the candidate could not be proved
// gone; the abandoned Wait is then the one thing left running, and it signals
// nothing.
func reap(cmd *exec.Cmd, patience time.Duration) (bool, error) {
	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	last := time.NewTimer(patience)
	defer last.Stop()

	select {
	case err := <-done:
		return true, err
	case <-last.C:
		return false, nil
	}
}

// awaitClosed reports whether the output closed within the bound.
func awaitClosed(eof <-chan struct{}, within time.Duration) bool {
	hold := time.NewTimer(within)
	defer hold.Stop()

	select {
	case <-eof:
		return true
	case <-hold.C:
		return false
	}
}

// judgeExit reads the candidate's own exit as its verdict. The deadline is read
// first, because an answer that arrives as the bound closes is a could-not-tell
// and the bound is a bound; then zero passes; then anything else is the candidate
// refusing, a death by signal included. A stop this probe sent is answered by a
// legacy candidate with a zero exit, so there is no signal it is right to forgive.
func judgeExit(ctx context.Context, what string, deadline time.Duration, err error, out *probeOutput,
	ready bool,
) error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && ready:
		return fmt.Errorf("%s: reported ready but neither exited nor stopped within %s: %s",
			what, deadline, out)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("%s: neither ready nor finished within %s: %s",
			what, deadline, out)
	case ctx.Err() != nil:
		return fmt.Errorf("%s: interrupted: %w", what, ctx.Err())
	case err == nil:
		return nil
	}

	// ITS OWN REFUSAL FIRST, then everything it said, so the reason is what a
	// reader of the journal, the log or a bounded rollout refusal meets first.
	// A candidate killed by a signal wrote no refusal, so no line of its report is
	// taken for one.
	if refusal := out.refusal(exitedByItself(err)); refusal != "" {
		return fmt.Errorf("%s: %w: %s\n--- its whole output ---\n%s", what, err, refusal, out)
	}

	return fmt.Errorf("%s: %w: %s", what, err, out)
}

// exitedByItself reports whether a candidate's error is an exit it made, rather
// than a death by a signal.
func exitedByItself(err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)

	return ok && exit.Exited()
}

// signalHandle signals the candidate through its process handle, before it has
// been reaped, and treats a candidate that has already gone as nothing to report.
func signalHandle(cmd *exec.Cmd, sig syscall.Signal) error {
	err := cmd.Process.Signal(sig)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}

	return err
}

// withoutNotifySocket drops NOTIFY_SOCKET from an environment.
func withoutNotifySocket(env []string) []string {
	kept := make([]string, 0, len(env))

	for _, kv := range env {
		if !strings.HasPrefix(kv, "NOTIFY_SOCKET=") {
			kept = append(kept, kv)
		}
	}

	return kept
}

func (h *ledgerHost) configPath() string {
	if h.cfgPath != "" {
		return h.cfgPath
	}

	return initconfig.ServiceConfigPathFor(cli.HostOS)
}

// StartServices starts the steady-state units and proves each came up.
func (h *systemdHost) StartServices(ctx context.Context) error {
	// THE SERVER FIRST, because the node registers against it. Starting the node
	// first means its first registrations are refused for as long as the control
	// plane takes to come up — harmless and noisy, and the reverse of the stop
	// order for the same reason it is the reverse of the stop order.
	for _, unit := range []string{serverUnit, nodeUnit} {
		if !h.wanted(unit) {
			continue
		}

		// THE NODE STARTS ONLY OVER A PROVED ENDING (#127): its last stop's
		// record, an acknowledgement, or a reboot since. That covers a finish, a
		// rollback and a resumed journal alike, whatever stopped the node.
		if unit == nodeUnit && h.cfg != nil && h.cfg.Node != nil {
			if err := admitNodeStart(ctx, h.inspect, h.cfg); err != nil {
				return err
			}
		}

		// UNDER THE UNIT'S OWN START BOUND, as `local up` starts one.
		startCtx, cancelStart := context.WithTimeout(ctx, unitStartDeadline(unit, h.serverStateDir()))
		_, err := h.converge.StartAndProve(startCtx, unit)
		cancelStart()

		if err != nil {
			return fmt.Errorf("starting %s: %w", unit, err)
		}
	}

	return nil
}

// ProveStable reports whether the services stayed up.
//
// A SECOND LOOK RATHER THAN A LONGER FIRST ONE. A unit that starts and exits
// immediately is `active` for a moment, and StartAndProve can catch it in that
// moment; asking again after a pause is what tells a service that came up from
// one that is crash-looping.
func (h *systemdHost) ProveStable(ctx context.Context) error {
	pause := time.NewTimer(stabilityWait)

	select {
	case <-ctx.Done():
		pause.Stop()

		return ctx.Err()
	case <-pause.C:
	}

	report, err := h.inspect.Inspect(ctx, h.configPath(), nil)
	if err != nil {
		return fmt.Errorf("inspecting the restarted services: %w", err)
	}

	services := []struct {
		unit  string
		facts *lifeops.ServiceFacts
	}{
		{serverUnit, &report.Server},
		{nodeUnit, &report.Node},
	}

	for i := range services {
		svc := &services[i]

		if !h.wanted(svc.unit) {
			continue
		}

		if !svc.facts.Active() {
			return fmt.Errorf("%s is %s after %s, so it did not stay up",
				svc.unit, svc.facts.ActiveState, stabilityWait)
		}
	}

	return nil
}

// RestartUplink restarts a running, enabled uplink shaper onto the installed
// billet, and says what it did either way: the transaction replaces
// /usr/bin/billet under it, and a shaper nobody restarts runs the release it
// started from until it notices the replacement itself.
func (h *systemdHost) RestartUplink(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, uplinkRestartBound)
	defer cancel()

	done, err := h.converge.RestartIfRunning(ctx, uplinkUnit)
	if err != nil {
		return fmt.Errorf("restarting %s onto the installed billet: %w", uplinkUnit, err)
	}

	if done.Restarted {
		fmt.Fprintf(h.env.Stdout, "  restarted %s onto the installed billet (%s)\n", uplinkUnit, done.How)
	} else {
		fmt.Fprintf(h.env.Stdout, "  left %s alone: %s\n", uplinkUnit, done.How)
	}

	return nil
}

// stabilityWait is how long a service has to stay up to be believed.
//
// SHORT, BECAUSE IT IS NOT A HEALTH CHECK. What it catches is a unit that starts
// and exits — a missing binary, an unreadable config, a refused ledger — which
// happens in the first seconds or not at all. A longer wait would delay every
// upgrade to catch a class of failure this cannot see anyway.
const stabilityWait = 10 * time.Second

// RestorePreserved puts back what PreserveCurrent copied.
func (h *systemdHost) RestorePreserved(_ context.Context, dir string) error {
	preserved := filepath.Join(dir, "preserved")

	for _, target := range preservedPaths() {
		source := filepath.Join(preserved, filepath.Base(target))
		if _, err := os.Stat(source); err != nil {
			if os.IsNotExist(err) {
				continue
			}

			return fmt.Errorf("read the preserved %s: %w", filepath.Base(target), err)
		}

		// THE BINARY IS ROOT'S HOWEVER IT WAS PRESERVED: a host an earlier upgrade
		// left with a 1001-owned binary preserved exactly that. Everything else
		// keeps the owner it had.
		copyBack := copyFile
		if target == installedBinary {
			copyBack = func(from, _ string) error { return installBinaryFrom(from) }
		}

		if err := copyBack(source, target); err != nil {
			return err
		}
	}

	return nil
}

// wanted reports whether this deployment runs a unit at all.
func (h *systemdHost) wanted(unit string) bool {
	switch unit {
	case serverUnit:
		return h.cfg.Server != nil
	case nodeUnit:
		return h.cfg.Node != nil
	}

	return false
}

// copyIfPresent copies a file, treating an absent source as nothing to do.
//
// ABSENT IS A VALUE HERE. A control-plane-only host has no node unit and a
// node-only host has no server unit, and preserving "everything that exists" is
// how a rollback restores the right set on both.
func copyIfPresent(from, to string) error {
	if _, err := os.Stat(from); err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read %s: %w", from, err)
	}

	return copyFile(from, to)
}

// copyFile writes through a staging name and flushes, so a reader never finds a
// half-written binary under the name it is about to execute. The copy keeps its
// source's mode, and its owner when the updater is privileged; an unprivileged
// updater's copy is the updater's own (see fchownLike).
func copyFile(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return fmt.Errorf("stat %s: %w", from, err)
	}

	return copyFileOwnedBy(from, to, info)
}

// copyFileOwnedBy is copyFile with the owner taken from `owner` rather than the
// source, for a copy whose source belongs to the wrong account; the owner is
// applied when the updater is privileged and left as the updater's own otherwise.
// Mode, owner and contents are all on the staging file before it is synced and
// renamed, so what the rename publishes is durable in every respect at once.
func copyFileOwnedBy(from, to string, owner os.FileInfo) error {
	body, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("read %s: %w", from, err)
	}

	info, err := os.Stat(from)
	if err != nil {
		return fmt.Errorf("stat %s: %w", from, err)
	}

	staging := to + ".billet-upgrade"

	// A LEFTOVER STAGING NAME IS REMOVED, NEVER REUSED. A crashed earlier attempt
	// leaves a file there; a compromised service account, in a directory it owns,
	// could leave a symlink there for root to follow. Remove acts on the name and
	// follows nothing, and the create below refuses to follow or to reuse.
	if err := os.Remove(staging); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear the staging name %s: %w", staging, err)
	}

	// ONE DESCRIPTOR FOR EVERYTHING THAT TOUCHES THE STAGING FILE, opened exclusive
	// and no-follow: the write, the mode, the owner and the flush all act on the
	// file this call created and on nothing a name could have been pointed at in
	// between. The updater is root and the identity directory belongs to the
	// service account, so a by-name write, chmod or chown here was a way for that
	// account to have root truncate, re-mode or hand it an arbitrary file.
	//
	// EVERY DESTINATION IS A CONSTANT IN THIS FILE OR A PATH UNDER THE RECOVERY
	// DIRECTORY THIS PROCESS CREATED. Nothing here comes from a manifest, a
	// command line or a node — the archive's contents are extracted elsewhere,
	// under a directory chosen here — so there is no attacker-influenced component
	// to traverse with.
	f, err := os.OpenFile(staging, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW,
		info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("stage %s: %w", to, err)
	}

	closed := false

	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat the staged %s: %w", to, err)
	}

	if !st.Mode().IsRegular() {
		return fmt.Errorf("stage %s: %s is not a regular file", to, staging)
	}

	if _, err := f.Write(body); err != nil {
		return fmt.Errorf("write %s: %w", staging, err)
	}

	// THE MODE IS SET AGAIN, EXPLICITLY, because the create above is subject to the
	// process umask and billet-upgrade.service runs under UMask=0077: a 0755
	// candidate came out as 0700 root:root, and billet-server, which runs as the
	// service account, could not execute the binary the transaction had just
	// installed for it. Every timer-driven upgrade of a control plane ended at
	// "the services did not start" (2026-09-05), and a rollback restored the
	// previous binary the same way. fchmod is not subject to the umask.
	if err := f.Chmod(info.Mode().Perm()); err != nil {
		return fmt.Errorf("set the mode of %s: %w", to, err)
	}

	// AND THE OWNER, because the updater is root and every file it writes would
	// otherwise be root's: the preserved /etc/billet/billet.yaml is root:<service
	// group> 0640 so the unprivileged server can read it, and a rollback that put
	// it back as root:root left a control plane that could not read its own
	// configuration. The source's owner is the owner every copy keeps, unless the
	// caller named another; either way it is set here, BEFORE the sync, so the
	// owner is as durable as the bytes when the rename publishes them.
	if err := fchownLike(f, owner); err != nil {
		return fmt.Errorf("set the owner of %s: %w", to, err)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("flush %s: %w", staging, err)
	}

	closed = true

	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", staging, err)
	}

	if err := os.Rename(staging, to); err != nil {
		return fmt.Errorf("publish %s: %w", to, err)
	}

	// THE DIRECTORY TOO, AND OMITTING IT DEFEATED THE JOURNAL.
	//
	// Syncing the staging file makes its CONTENTS durable; the rename that gives it
	// a name is a directory operation, and an unsynced directory can lose that
	// entry across a power cut. So the journal could record "installed" while the
	// filesystem still had the old binary under that name — and a resume, reading a
	// step it believed complete, would skip the install and start a machine on the
	// release it was supposed to be leaving. Power loss is the exact case the
	// journal exists for, so its ordering has to outlive one.
	return syncUpgradeDir(filepath.Dir(to))
}

// syncUpgradeDir flushes a directory entry, so a rename into it survives a power
// cut.
func syncUpgradeDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s to flush it: %w", dir, err)
	}

	defer func() { _ = f.Close() }()

	if err := f.Sync(); err != nil {
		return fmt.Errorf("flush %s: %w", dir, err)
	}

	return nil
}
