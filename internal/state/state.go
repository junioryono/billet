// Package state is billet's durable control-plane store.
//
// The default store is SQLite, deliberately. A billet deployment has one
// authoritative server process, and the data it keeps — the capacity ledger, job
// history, and advisory pointers to node-local volumes — is small and hot.
// SQLite gives that ACID semantics with no daemon to operate.
//
// THE ENGINE IS A SEAM AND THE INVARIANTS ARE NOT. What differs between engines
// lives behind the backend interface in backend.go; everything below is billet's
// own and is enforced here, once, for all of them:
//
//   - ONE authoritative process. An exclusive lock on the state directory is held
//     for the lifetime of DB, so a second server exits immediately instead of
//     taking turns writing conflicting scheduling decisions. A database's own
//     ability to serialize writes prevents simultaneous writes; it does not
//     prevent two control planes.
//   - ONE writer within the process. Mutations go through a single-connection
//     pool so an allocation decision serializes. Reads go through a separate pool
//     exposed only as a query interface, so a caller cannot write through it by
//     accident.
//   - Durability actually verified. The settings that were asked for are read
//     back and the store fails closed on any mismatch — on SQLite that is what
//     catches a state directory on a network filesystem, where WAL cannot work at
//     all because its shared-memory coordination assumes a single host.
//   - Contention is a RACE, not a verdict, and is retried rather than returned,
//     with opposite patience for a control plane and for an operator command.
//
// What this store is NOT: authoritative for cache generation pointers. Those live
// on the node that owns the underlying volume, because a commit here cannot be
// made atomic with a snapshot on a remote machine. What is kept here is advisory
// metadata used for scheduling affinity.
package state

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ErrConflict is returned when a compare-and-swap loses. Callers should re-read
// and decide, never blindly retry — a lost cache publication is correct
// behaviour, not a transient failure.
var ErrConflict = errors.New("state: compare-and-swap conflict")

// ErrLocked means another billet process already owns this state directory.
var ErrLocked = errors.New("state: another billet process holds this state directory")

// ErrMaintenance means a host upgrade fenced the ledger against operator traffic.
var ErrMaintenance = errors.New("state: the ledger is fenced for host maintenance")

const maintenanceFile = "billet.maintenance"

// Querier is the read surface. It is deliberately narrower than *sql.DB: handing
// out the pool would let any caller issue writes on a connection that is supposed
// to be read-only, which is exactly the invariant this package exists to hold.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// DB wraps two connection pools over one ledger: a single-connection writer so
// mutations serialize, and a read-only pool so status reads never queue behind
// an allocation.
type DB struct {
	w    *sql.DB
	r    *sql.DB
	lock *dirLock

	// backend is the engine underneath, and everything in this file that is not
	// about billet's own invariants goes through it. See backend.go for what is
	// deliberately NOT behind it.
	backend backend

	// startupBudget is the budget this handle's open ran under, which a migration
	// at promotion takes for itself and its timeout names. See budget.
	startupBudget time.Duration

	// admin marks a handle belonging to a ONE-SHOT OPERATOR COMMAND, whether or
	// not it managed to take the directory lock. It decides how patient the
	// handle is: a command has a person waiting on it and gives up, a control
	// plane never does.
	admin bool

	// unlocked marks a handle that did NOT take the directory lock, because
	// something else holds it. Such a handle did not migrate and cannot assume
	// the schema it verified at open is still the one it is writing against, so
	// every transaction re-checks. See OpenAdmin and verifySchemaIn.
	//
	// SEPARATE FROM admin, and conflating them was a bug: an operator command on
	// a STOPPED server takes the lock, so a single flag made it a control plane
	// for the purposes of patience — and it would then retry forever against
	// another command that had beaten it to SQLite's writer slot, which is
	// exactly the hang the bound exists to prevent.
	unlocked bool

	// revalidate marks a handle that must re-check the schema inside every
	// transaction, because something else may migrate underneath it.
	//
	// SEPARATE FROM unlocked, AND THE TWO ARE ONLY EQUAL WHILE THE LEDGER IS A
	// FILE. What decides this is whether this handle holds the CONTROLLER
	// EXCLUSION for its lifetime, and on SQLite that is the directory lock — so
	// the two answers coincide and did not need telling apart. On a ledger
	// another machine can reach they come apart in both directions: a command on
	// a second host takes its own directory lock and holds no exclusion at all,
	// and one that took the exclusion only long enough to migrate has given it
	// back by the time it starts writing. Deriving this from `unlocked` there
	// would let a command write against a schema a control plane had migrated
	// underneath it since it looked.
	//
	// ATOMIC because a standby clears it at PROMOTION rather than at open, which
	// is after the handle has been read from — see ClaimController.
	revalidate atomic.Bool

	// unclaimedMove is what this handle migrated, at its open or at a promotion
	// that did not complete, until a claim records this release in the
	// watermark and the move becomes the deployment's: from then on an older
	// billet is refused by the mark anyway. Every claim that fails before that
	// joins it, so a control plane that migrated and was stopped before it held
	// the claim does not report a clean stop. Set by openDir before the handle is
	// returned and touched afterwards only by ClaimController and AwaitController,
	// which one goroutine calls.
	unclaimedMove *SchemaMoved

	// inspect marks a handle opened for a report, whose every write transaction
	// is refused with ErrInspect. See OpenInspect.
	inspect bool

	// standby marks a control plane that is waiting to become the controller, and
	// while it is set every write transaction is refused.
	//
	// THE FENCE PROTECTS A FORMER LEADER, NOT A NEVER-LEADER, and that asymmetry
	// is why this exists at all. checkLeadership exempts a handle whose
	// claimedEpoch is zero — deliberately, because migrate runs before any claim
	// and OpenAdmin holds none — so a standby, which by definition has never
	// claimed, would write completely unfenced.
	//
	// STRUCTURAL RATHER THAN A RULE THE RUNTIME REMEMBERS. The alternative is
	// auditing which goroutines a standby starts, which is a fence with a hole per
	// goroutine and a hole per future edit. This is the one choke point every
	// write crosses, which is the same argument readOnlyDBTX makes one seam over.
	//
	// READS ARE NOT REFUSED. A standby has to be able to see the ledger to report
	// on itself and to decide it could promote; what it may not do is change it.
	standby atomic.Bool

	stateDir          string
	maintenanceBypass bool

	// runningRelease is the billet this handle was opened by, and recordsRelease
	// whether this handle is one that records it: the control plane proper, at
	// the moment it claims. See ClaimController.
	runningRelease string
	recordsRelease bool

	// claimedEpoch is the controller generation this process claimed, or 0 for a
	// handle that is not a controller — a migration, an operator command, the
	// upgrade probe. It is what every write transaction is fenced against.
	//
	// ATOMIC BECAUSE Tx IS CONCURRENT WITH NOTHING ELSE IN PARTICULAR. It is
	// written once, by ClaimController, before the listeners exist; the reads come
	// from every goroutine that writes. A mutex would serialize the fence check
	// behind itself for no benefit.
	claimedEpoch atomic.Int64

	// observer is told how writes went; see Observe. Atomic, because it is set
	// once the metrics endpoint starts, while writers already run.
	observer atomic.Pointer[Observer]

	// fenced latches once a write has been refused because a successor claimed.
	// See LeadershipLost for why it never clears and what reads it.
	fenced atomic.Bool

	// fencedCh is closed exactly once, at the same instant fenced is set.
	//
	// A CHANNEL AS WELL AS A FLAG, BECAUSE THE TWO CONSUMERS ASK DIFFERENT
	// QUESTIONS. A teardown that is already unwinding asks "am I fenced" and a
	// boolean answers it. A control plane that is running normally has to be
	// WOKEN — its listeners are inside a long poll, its heartbeats keep the lease
	// they were told nothing about, and its cleanup loop is on its own clock, so
	// nothing on any of those paths would ever get round to asking. Polling a flag
	// would be a second clock deciding how long a replaced controller keeps
	// touching the fleet.
	//
	// Created by openDir, so a handle built by hand in a test has a nil channel —
	// which blocks forever in a select, and is the right answer for a handle that
	// can never be fenced because it never claimed.
	fencedCh   chan struct{}
	fencedOnce sync.Once
}

// Open prepares the state directory, takes the exclusive process lock, opens the
// database, and verifies that the durability pragmas actually took effect.
//
// The caller's context bounds startup only; it does not own the returned DB.
func Open(ctx context.Context, stateDir string, opts ...OpenOption) (*DB, error) {
	return openDir(ctx, stateDir, newSQLiteBackend(stateDir), openMode{}.with(opts))
}

// OpenMaintenance opens the control-plane store for a quiescent upgrade probe.
// It bypasses a host-upgrade fence without admitting operator or workload writes.
func OpenMaintenance(ctx context.Context, stateDir string, opts ...OpenOption) (*DB, error) {
	return openDir(ctx, stateDir, newSQLiteBackend(stateDir),
		openMode{maintenanceProbe: true}.with(opts))
}

// openMode is what kind of process is opening the ledger.
//
// A STRUCT RATHER THAN A LIST OF BOOLEANS, because the answers are not
// independent and a call site passing four bare `false`s says nothing about
// which question it answered. Every field is a different party with different
// rights, and the zero value is the control plane — the one that may do
// everything.
type openMode struct {
	// admin marks a ONE-SHOT OPERATOR COMMAND rather than a control plane. It
	// may proceed without the exclusive directory lock when a control plane
	// already holds it, and it may migrate only a ledger nothing else holds.
	admin bool

	// maintenanceProbe marks the quiescent upgrade probe, the one caller
	// entitled to cross a host-upgrade fence.
	maintenanceProbe bool

	// standby marks a control plane that is WAITING to become the controller.
	//
	// IT HOLDS NO EXCLUSION, SO IT MAY NOT WRITE, and the refusal is structural
	// rather than a rule the standby runtime has to remember: checkLeadership
	// exempts a handle that never claimed — deliberately, so migrations and
	// operator commands work — which means the fence protects a FORMER leader and
	// not a NEVER-leader. A standby's only protection is that Tx refuses it.
	standby bool

	// inspect marks a handle opened for a REPORT, which may validate everything
	// an open validates and mutate nothing: no directory created or tightened,
	// no lock, no claim, no migration, no watermark write, and no Tx. See
	// OpenInspect.
	inspect bool

	// completion marks a handle that WRITES ONE ROW AND CHANGES NOTHING ELSE
	// about the ledger: no controller claim and no migration, the schema
	// verified as exactly this binary's and the watermark checked, never
	// raised. See OpenPostgresCompletion.
	completion bool

	// existingLocal refuses local preparation and opens only an existing lock.
	existingLocal bool

	// readerConns sizes the reader pool, zero meaning defaultReaderConns, and
	// readerIdle is how long an idle reader stays, zero meaning readerIdleTime.
	readerConns int
	readerIdle  time.Duration

	// release is the billet opening the ledger, for the release watermark, or
	// empty for a caller that named none and gets neither the check nor the
	// record. See WithRunningRelease.
	release string

	// startupBudget replaces startupTimeout for this open when positive. See
	// WithStartupBudget.
	startupBudget time.Duration

	// schemaThrough stops this open's migration after that version when
	// positive. See WithSchemaThrough.
	schemaThrough int
}

// budget is how long this open's startup may take.
func (m openMode) budget() time.Duration {
	if m.startupBudget > 0 {
		return m.startupBudget
	}

	return startupTimeout
}

// records reports whether a handle opened in this mode is the one that moves the
// release watermark forward, which it does in ClaimController and never at open.
//
// THE CONTROL PLANE PROPER AND NOTHING ELSE. An operator command may be a newer
// binary run from a laptop; a standby has not earned a write; the upgrade probe
// proves a candidate can open what it inherited and leaves the recording to the
// service that then serves it, so a rollback that never reaches that service has
// nothing to undo.
func (m openMode) records() bool {
	return !m.admin && !m.maintenanceProbe && !m.standby && !m.inspect && !m.completion
}

// defaultReaderConns is the reader pool of an open that names no size, and
// readerIdleTime how long a reader nothing has borrowed stays connected.
//
// maxIdleReaders is how many of a burst's readers are kept for the next one. KEPT TO
// database/sql's own two: keeping all four raised fifty idle control planes' highest sample
// from 200 PostgreSQL connections to 226 and left what they settled at, four each, unchanged
// (2026-11-04, docs/reference/records/idle-control-plane.md).
const (
	defaultReaderConns = 4
	maxIdleReaders     = 2
	readerIdleTime     = time.Minute
)

// readers is the size of this open's reader pool.
func (m openMode) readers() int {
	if m.readerConns > 0 {
		return m.readerConns
	}

	return defaultReaderConns
}

// idleReaders is how long a reader nothing has borrowed stays connected.
func (m openMode) idleReaders() time.Duration {
	if m.readerIdle > 0 {
		return m.readerIdle
	}

	return readerIdleTime
}

// WithReaderConns sizes the reader pool, which is how a deployment's connection
// budget reaches an open. Never the writer's: one writer within the process is
// what serializes an allocation decision, and no option can widen it.
func WithReaderConns(n int) OpenOption {
	return func(m *openMode) { m.readerConns = n }
}

// with applies the caller's options to a mode.
func (m openMode) with(opts []OpenOption) openMode {
	for _, opt := range opts {
		opt(&m)
	}

	return m
}

// onOpenSideEffect observes every mutation an open can make on the host or the
// ledger, named by operation: "mkdir", "chmod", "lock", "integrity", "claim",
// "migrate" and "watermark". Nil in production; a test sets it to prove an
// inspection makes none of them, which no assertion on the state afterwards
// can, since an implementation that mutated and restored would pass that.
var onOpenSideEffect func(op string)

func noteOpenSideEffect(op string) {
	if onOpenSideEffect != nil {
		onOpenSideEffect(op)
	}
}

// openDir is the shared body of every entry point.
func openDir(
	ctx context.Context, stateDir string, be backend, mode openMode,
) (*DB, error) {
	admin, maintenanceProbe := mode.admin, mode.maintenanceProbe
	// FIRST, so a binary that cannot read its own migration set leaves no
	// directory, no lock file and no database behind. See timeline.require for
	// why both branches at the bottom of this function would otherwise agree that
	// an empty set is a healthy schema.
	if err := be.timeline().require(); err != nil {
		return nil, err
	}

	// AN INSPECTION CREATES AND TIGHTENS NOTHING: its caller has already proved
	// the directory and the ledger exist (requireLedgerFile), and a report that
	// repaired the directory's mode on its way past would be a report with a
	// side effect on the host it describes.
	if mode.existingLocal {
		if err := validateCompletionDirectory(stateDir); err != nil {
			return nil, err
		}
	} else if !mode.inspect {
		noteOpenSideEffect("mkdir")

		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
		}

		noteOpenSideEffect("chmod")
		// MkdirAll leaves an existing directory's mode alone, and this directory will
		// hold the mTLS CA key. Tighten it rather than inheriting whatever was there.
		if err := os.Chmod(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("tighten state dir %s: %w", stateDir, err)
		}
	}

	// ONLY THE TYPED ENTRY crosses the fence. This used to also honor
	// BILLET_MAINTENANCE=1, which made fence-crossing an ambient property of the
	// process environment: any command that inherited the variable — a shell
	// spawned from the upgrade transaction, a cron job configured with it once
	// and forgotten — silently wrote through a fence that exists to stop
	// exactly that. Authorization must come from code that KNOWS it is the
	// quiescent probe, which is what OpenMaintenance is for; `billet check
	// --maintenance-probe` is its one caller.
	maintenanceBypass := maintenanceProbe
	if !maintenanceBypass {
		if err := refuseMaintenance(stateDir); err != nil {
			return nil, err
		}
	}

	// A NIL LOCK MEANS "SOMEBODY ELSE IS THE CONTROL PLANE HERE", and it is
	// reachable only for an admin caller. Everything downstream branches on this
	// one value rather than re-deriving the situation. AN INSPECTION TAKES NO
	// LOCK AT ALL: it is not a control plane and holds nothing open, so it is
	// the unlocked, revalidating handle whether or not a control plane is here.
	var lock *dirLock

	if !mode.inspect {
		noteOpenSideEffect("lock")

		openLock := lockDir
		if mode.existingLocal {
			openLock = lockExistingCompletionDir
		}
		held, err := openLock(stateDir)

		switch {
		case err == nil:
			lock = held
		case admin && errors.Is(err, ErrLocked):
			lock = nil
		default:
			return nil, err
		}
	}

	pools, err := be.dataSources()
	if mode.inspect {
		pools, err = be.inspectDataSources()
	}

	if err != nil {
		return nil, errors.Join(err, lock.release())
	}

	w, err := sql.Open(be.driverName(), pools.writer)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open state db: %w", err), lock.release())
	}
	// THE SINGLE MOST IMPORTANT LINE IN THIS FILE, and deliberately not a
	// backend's to choose. One writer within the process is what makes an
	// allocation decision — read current usage, decide, record it — serialize,
	// and an engine that could widen this is an engine that could lose that.
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)

	r, err := sql.Open(be.driverName(), pools.reader)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open state db (reader): %w", err), w.Close(), lock.release())
	}
	// AN IDLE DEPLOYMENT HOLDS ONLY THE READERS ITS OWN CADENCE KEEPS IN USE, and a
	// busy one keeps every reader it has between bursts, rather than reconnecting
	// on each. What this saves is measured in
	// docs/reference/records/idle-control-plane.md.
	readers := mode.readers()
	r.SetMaxOpenConns(readers)
	r.SetMaxIdleConns(min(readers, maxIdleReaders))
	r.SetConnMaxIdleTime(mode.idleReaders())

	db := &DB{
		w:                 w,
		r:                 r,
		lock:              lock,
		backend:           be,
		admin:             admin || mode.inspect || mode.completion,
		unlocked:          lock == nil,
		inspect:           mode.inspect,
		stateDir:          stateDir,
		maintenanceBypass: maintenanceBypass,
		runningRelease:    mode.release,
		recordsRelease:    mode.records(),
		startupBudget:     mode.budget(),
		fencedCh:          make(chan struct{}),
	}

	db.revalidate.Store(lock == nil)
	db.standby.Store(mode.standby)

	budget := db.startupBudget
	started := time.Now()

	startupCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// Every failure here closes both pools and releases the lock. The cleanup
	// error is joined rather than dropped: a lock that failed to release turns
	// the next start into a confusing "another billet process holds this state
	// directory", and the reason needs to survive to say otherwise.
	if err := db.PingContext(startupCtx); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	// AFTER THE CONNECTION IS PROVED AND BEFORE ANYTHING USES IT. What a backend
	// learns here is load-bearing for the transactions below — on PostgreSQL it
	// is the key every writer serializes on — so a failure has to stop the open
	// rather than leave a handle whose exclusion is keyed on zero.
	if err := be.prepare(startupCtx, db.w); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	// THE SCAN BELONGS TO THE PROCESS THAT WILL SCHEDULE AGAINST THIS LEDGER.
	//
	// quick_check reads the whole file, and job_history is unbounded, so its cost
	// grows with the deployment's age. Running it on every operator command put
	// that growing scan in front of `nodes approve`, `leases release --force` and
	// `check` — under the shared thirty-second startup budget, so a large or
	// loaded deployment could lose EVERY live administration command, including
	// the emergency one. A control plane opens the ledger once and is about to
	// make scheduling decisions against it; a command is neither, and an
	// inspection is not even that.
	//
	// THE SCAN HAS A BOUND OF ITS OWN, from the ledger's size (integrityScanBound,
	// #1553), because a cold read of a large ledger outlasts the startup budget on
	// a healthy disk, and the startup budget is PAUSED for it rather than
	// restarted: what the scan took is not charged to the rest of startup, and what
	// came before it still is, so the whole open stays inside the scan's bound plus
	// one startup budget. A backend that does not scan resumes with exactly what it
	// had.
	if !admin && !mode.inspect {
		noteOpenSideEffect("integrity")

		spent := time.Since(started)

		scanBound := db.backend.integrityScanBound()
		scanCtx, cancelScan := context.WithTimeout(ctx, scanBound)
		err := db.backend.integrityCheck(scanCtx, db.w)
		// NAMED ONLY WHEN IT WAS THE SCAN'S OWN BOUND that ended it, not the
		// caller's deadline or cancellation.
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("the whole-file read did not finish within its %s bound: %w",
				scanBound, err)
		}
		cancelScan()

		if err != nil {
			return nil, errors.Join(err, db.Close())
		}

		var cancelRest context.CancelFunc

		startupCtx, cancelRest = context.WithTimeout(ctx, budget-spent)
		defer cancelRest()
	}

	// MIGRATING IS AUTHORISED BY THE CONTROLLER EXCLUSION, AND THE DIRECTORY LOCK
	// IS ONLY THAT EXCLUSION WHILE THE LEDGER IS A FILE.
	//
	// Upgrading a schema underneath a process that is mid-transaction against it
	// is the one thing nothing here may do, and the rule used to be "the lock
	// holder migrates". That is exactly right for SQLite, where the ledger is
	// reachable from one machine and holding its directory excludes every
	// controller that could open it. On a ledger another machine can reach it
	// authorises the wrong process: a second host takes its OWN directory's lock
	// happily, so a server about to be refused as a second controller — and an
	// operator command that is not a controller at all — would migrate the shared
	// schema on the way to finding that out.
	//
	// So the exclusion is taken FIRST, and a handle that cannot have it verifies
	// instead. On SQLite claimController takes nothing and answers from the lock
	// already held, so this branch is what already happened; on PostgreSQL it is
	// the session advisory lock, which needs no schema to take — which is what
	// makes this ordering possible at all, since only the RECORD half of a claim
	// needs a table to write to.
	// A STANDBY TAKES NOTHING AND MIGRATES NOTHING, because it is not the
	// controller yet and the whole point of it is to be waiting rather than
	// competing. What it does check is that the schema is not AHEAD of this
	// binary: a process that does not know every applied version could not serve
	// this deployment if it were promoted, and finding that out at startup is
	// worth far more than finding it out at the failover.
	//
	// A SCHEMA BEHIND IT IS FINE AND IS NOT AN ERROR, which is the difference
	// between this and what an operator command asks. A newer standby waiting
	// beside an older leader is the whole shape of a follower-first upgrade, and
	// refusing it would make staging one impossible; the migration is the claim's
	// right, and it happens at promotion.
	if mode.standby {
		if err := verifySchemaNotAhead(startupCtx, be, db.bareReader()); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		db.revalidate.Store(true)

		// A STANDBY IS REFUSED AS A DOWNGRADE TOO, and records nothing. What it
		// would be promoted into is a ledger a newer release has served; that it
		// waits rather than serves changes nothing about which binary is older.
		if err := db.enforceReleaseWatermark(startupCtx, mode.release); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		return db, nil
	}

	// AN INSPECTION VERIFIES AND NEVER MIGRATES, whatever it finds: no claim is
	// taken, the schema must be exactly this binary's (a ledger behind it is
	// ErrSchemaBehind naming the control plane's restart, never a migration the
	// report performed), and the watermark is checked and never raised.
	if mode.inspect {
		if err := db.verifySchema(startupCtx); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		if err := db.enforceReleaseWatermark(startupCtx, mode.release); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		return db, nil
	}

	// A COMPLETION WRITES ONE ROW AND CLAIMS NOTHING. The caller is a host whose
	// controller has been retired: it is not this deployment's control plane and
	// must never become it by opening a ledger, and it must never migrate a
	// schema either — the survivor's binary owns that, and this host's may be
	// frozen at whatever release it retired on. So the schema must be exactly
	// this binary's (ahead or behind is refused, which is what lets the caller
	// hand the write to the survivor instead) and the watermark is checked and
	// never raised.
	if mode.completion {
		db.revalidate.Store(true)

		if err := db.verifySchema(startupCtx); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		if err := db.enforceReleaseWatermark(startupCtx, mode.release); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		return db, nil
	}

	if lock != nil {
		noteOpenSideEffect("claim")

		if err := be.claimController(startupCtx, db); err != nil {
			// AN OPERATOR COMMAND IS NOT A SECOND CONTROLLER, so a held exclusion
			// puts it on the same footing as one that could not take the directory
			// lock: verify, re-verify inside every transaction, and refuse only if
			// it would have had to write. A control plane is refused outright.
			if !admin || !errors.Is(err, ErrControllerHeld) {
				return nil, errors.Join(err, db.Close())
			}

			// THE SESSION IT ASKED ON GOES WITH THE ANSWER. Only a standby asks again.
			if err := be.releaseController(); err != nil {
				return nil, errors.Join(err, db.Close())
			}

			db.revalidate.Store(true)
		}
	}

	if db.revalidate.Load() {
		if err := db.verifySchema(startupCtx); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		if err := db.enforceReleaseWatermark(startupCtx, mode.release); err != nil {
			return nil, errors.Join(err, db.Close())
		}

		return db, nil
	}

	noteOpenSideEffect("migrate")

	// WHAT THE MIGRATION MOVED IS JOINED TO EVERY FAILURE BELOW IT. A process
	// that cannot open has still left the ledger on the newer schema, which an
	// older billet now refuses, and saying only that it failed would hide that.
	moved, err := db.migrate(startupCtx, mode)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("migrate state db: %w", err), moved.orNil(), db.Close())
	}

	// AFTER THE MIGRATION, BECAUSE THE TABLE IT READS ARRIVED IN ONE. A proved
	// downgrade is refused here whichever handle this is. A proved upgrade is
	// recorded by nobody at open: the control plane proper records it in
	// ClaimController, after the deployment binding has agreed these rows are
	// its own. Recorded here, a newer binary pointed at another deployment's
	// ledger would raise that ledger's mark on the way to being refused, and
	// fence its real controller out of its own restart. See openMode.records.
	if err := db.enforceReleaseWatermark(startupCtx, mode.release); err != nil {
		return nil, errors.Join(err, moved.orNil(), db.Close())
	}

	// AND AN OPERATOR COMMAND GIVES THE EXCLUSION BACK THE MOMENT IT HAS FINISHED
	// MIGRATING, on a backend where holding it means something.
	//
	// It is taken because SOMEBODY has to create the schema on a deployment whose
	// server has never started — `billet check` and `billet ca issue` both run
	// before the first `billet server` — and it is released because a command is
	// not the controller and must not spend its lifetime refusing one. Held, it
	// would turn every `billet local backup` into a window in which a control
	// plane cannot start, and the refusal it met would be ErrControllerHeld
	// quoting the last recorded holder: a diagnostic naming a row rather than the
	// process actually in the way, which is worse than no diagnostic.
	//
	// Releasing it is what makes revalidate true from here on: once it is gone a
	// control plane can start and migrate, so nothing this handle verified at open
	// is still guaranteed at the moment it writes.
	if admin && be.sharedLedger() {
		if err := be.releaseController(); err != nil {
			return nil, errors.Join(
				fmt.Errorf("state: release the controller exclusion after migrating: %w", err),
				moved.orNil(), db.Close())
		}

		db.revalidate.Store(true)
	}

	db.unclaimedMove = moved

	return db, nil
}

// startupTimeout bounds an open's pragma verification and migrations together,
// paused for the integrity scan (which has its own bound, integrityScanBound),
// and a migration run at promotion takes the same bound for itself (see migrate).
// Generous, because a first run creates the database; anything slower than this
// is a sick disk, not a slow one — or, on PostgreSQL, another session holding a
// lock the migration is waiting for.
var startupTimeout = defaultStartupTimeout

// defaultStartupTimeout is startupTimeout's production value, named so a test
// that shortens the variable can still check the bound a real start has.
const defaultStartupTimeout = 30 * time.Second

// WithStartupBudget gives one open a startup budget other than startupTimeout,
// for a test's throwaway ledger and nothing else.
//
// THE BUDGET GUARDS A SICK DISK, NOT A SLOW ONE, and a loaded test run is a slow
// one: ledgertest migrates its template from empty once per test binary, and
// under a full gate that missed thirty seconds and failed every test sharing the
// binary (#188). Only internal/state/ledgertest may pass it, which
// TestOnlyTheTestLedgerStretchesTheStartupBudget holds, so no billet process can
// open a production ledger with a longer guard.
func WithStartupBudget(d time.Duration) OpenOption {
	return func(m *openMode) { m.startupBudget = d }
}

// WithSchemaThrough stops one open's migration after version, so the ledger it
// leaves is the schema a binary one or more migrations older would have made,
// for a test's throwaway ledger and nothing else.
//
// A TEST OF WHAT AN OPEN MIGRATED NEEDS A LEDGER BEHIND THE BINARY, and outside
// this package the only other way to get one is to migrate it from empty, the
// whole set inside the production startup budget, which a loaded race run
// missed (#1130). Of the non-test files, only internal/state/ledgertest may
// pass it, which TestOnlyTheTestLedgerMigratesShortOfTheSchema holds, so no
// billet process can leave a production ledger behind the binary serving it.
//
// It bounds the open's own migration and nothing after it: a promotion migrates
// the handle to the newest schema whatever the open was given. A version of
// zero, a negative one or one past the newest applies every migration, and a
// ledger already past the bound is not rewound; the open still verifies the
// checksum of every migration it finds, past the bound included.
func WithSchemaThrough(version int) OpenOption {
	return func(m *openMode) { m.schemaThrough = version }
}

// budget is the startup budget this handle was opened with, or startupTimeout
// for a handle built without an open.
func (db *DB) budget() time.Duration {
	if db.startupBudget > 0 {
		return db.startupBudget
	}

	return startupTimeout
}

// PingContext proves the database is reachable AND configured as promised.
//
// The integrity SCAN is deliberately not part of this. It is a whole-file read
// whose cost grows with job_history, and it answers a question only a control
// plane about to schedule against the ledger has to ask. See IntegrityCheck.
func (db *DB) PingContext(ctx context.Context) error {
	if err := db.w.PingContext(ctx); err != nil {
		return fmt.Errorf("ping state db: %w", err)
	}

	return db.backend.verifyDurability(ctx, db.w, db.inspect)
}

// Unreachable reports whether err is a failure to REACH the database rather
// than an answer from it.
//
// IT IS ASKED OF AN ERROR, NEVER INFERRED FROM WHERE THE ERROR CAME FROM. A
// failed ping is the obvious candidate and proves nothing by itself: `file is
// not a database` is positive evidence the ledger answered and is broken, and
// reading that as unreachability would let a caller that waits out an outage
// wait out a corrupt ledger instead.
//
// AND IT IS ASKED OF EVERY INDEPENDENT BRANCH, because `errors.Join` puts
// unrelated failures beside each other: the answer is yes only when each
// subtree the join holds establishes an availability failure of its own. A
// verdict taken from the flags the whole tree set together would read an
// outage joined with this host's pools failing to close as something a caller
// may wait out, and that tree carries a fault the caller must fix.
//
// THE ORDER BELOW IS WHAT THE MEASUREMENT REQUIRES, not a preference (pgx
// v5.10.0 against PostgreSQL 18, 2026-09-13, every case run through
// database/sql as billet runs it):
//
//	refused port         ConnectError  net.Error  —                —
//	wrong password       ConnectError  —          PgError 28P01    —
//	missing database     ConnectError  —          PgError 3D000    —
//	missing relation     —             —          PgError 42P01    —
//	deadline under query —             net.Error  —                DeadlineExceeded
//	terminated mid-query —             —          PgError 57P01    —
//	connection cut       ConnectError  net.Error  —                —
//
// So A SERVER ERROR IS CHECKED FIRST: a wrong password and a database that
// does not exist arrive INSIDE a ConnectError, and a caller that read the
// outer shape would wait for ever on a credential it must be told about. The
// two SQLSTATE classes that are themselves availability answers are the
// exception, and they are named: 08, connection exception, and 57, operator
// intervention, which is what a server shutting down or terminating a backend
// says. THEN THE CALLER'S OWN BOUND: context.DeadlineExceeded satisfies
// net.Error (pgx wraps it in errTimeout), so a slow query would otherwise read
// as an unreachable database. Only then the transport shapes.
//
// The residual, stated: a mid-query drop that database/sql retries onto a
// working connection is not an error at all and never reaches here, and one it
// retries onto a connection it cannot re-establish arrives as a ConnectError,
// which is the measurement's last row.
func Unreachable(err error) bool {
	if err == nil {
		return false
	}

	budget := maxErrorCauses

	out, whole := unreachableBranch(err, reachEvidence{}, &budget)

	return whole && out
}

// unreachableBranch reports whether EVERY INDEPENDENT BRANCH under err
// establishes an availability failure, and whether it saw the whole of the
// tree. `above` is the evidence the nodes between the root and err
// contributed, which belongs to each branch below them: a `ConnectError` and a
// `net.OpError` both unwrap, so a rule that split at a join and then looked
// only at what it found underneath would discard the very shapes the
// measurement reads.
//
// `errors.Join` puts unrelated failures beside each other — billet's own opens
// join a startup failure with their close — and a tree where one branch is an
// outage and another is this host's pools failing to close is NOT an outage a
// caller may wait out: it holds something that caller must fix, and that fault
// is not a survivor's to finish. Asking the whole tree at once said otherwise,
// because a sibling that established nothing set no flag of its own.
func unreachableBranch(err error, above reachEvidence, budget *int) (bool, bool) {
	for err != nil {
		if *budget <= 0 {
			return false, false
		}

		*budget--

		above = above.with(reachEvidenceHere(err))

		switch unwrapped := err.(type) { //nolint:errorlint // this asks what an error IS; the walk reaches the causes itself
		case interface{ Unwrap() []error }:
			causes := unwrapped.Unwrap()
			if len(causes) == 0 {
				break
			}

			every, whole := true, true

			for _, cause := range causes {
				branch, seen := unreachableBranch(cause, above, budget)
				if !seen {
					whole = false
				}

				if !branch {
					every = false
				}
			}

			return every, whole
		case interface{ Unwrap() error }:
			if under := unwrapped.Unwrap(); under != nil {
				err = under

				continue
			}
		}

		break
	}

	return above.unreachable(), true
}

// Describe renders err for a diagnostic, or says it could not be rendered.
//
// `Error()` FOLLOWS THE SAME CAUSES THE WALK DOES, and with no bound of its
// own: `net.OpError`'s formatter prints its cause, so an error whose cause is
// itself exhausts the stack in the very refusal a caller writes ABOUT not
// being able to classify it. A caller that bounded its classification and then
// formatted the error would still die.
func Describe(err error) string {
	if err == nil {
		return ""
	}

	if !walkCauses(err, func(error) {}) {
		return "an error whose causes do not end, which this billet will not render"
	}

	return err.Error()
}

// Matches reports whether target is one of err's causes, over the SAME BOUNDED
// WALK the classifiers use.
//
// `errors.Is` is the ordinary way to ask, and it is the wrong one for a caller
// that has to survive a tree it did not build: it recurses without a bound, so
// an error whose causes form a cycle never returns from it — and a caller that
// bounded its own traversal would still hang on the first `errors.Is` it made
// afterwards. A walk that could not finish answers false, which is the same
// could-not-tell the other classifiers give.
//
// IT MATCHES EACH CAUSE LOCALLY, by identity and by that cause's OWN `Is`
// method — which is how Go's net errors answer for the context sentinels —
// and never by recursing into what a cause wraps, because the walk does that
// itself under its budget.
func Matches(err, target error) bool {
	if err == nil || target == nil {
		return false
	}

	found := false

	whole := walkCauses(err, func(cause error) {
		if matchesHere(cause, target) {
			found = true
		}
	})

	return found && whole
}

// OnlyCause reports whether target is THE WHOLE of err: every cause at the
// bottom of the tree matches it.
//
// `Matches` is not that question, and the difference decides whether a caller
// waits or refuses. An open that fails on the schema returns its refusal
// JOINED WITH ITS OWN CLEANUP — `errors.Join(err, db.Close())` — so a tree can
// carry both "this ledger's schema is not yours to write" and "and the pools
// did not close". The first is something to hand to another host; the second
// is this host's own fault and is not.
func OnlyCause(err, target error) bool {
	if err == nil || target == nil {
		return false
	}

	only := true

	whole := walkCauses(err, func(cause error) {
		if hasCauses(cause) {
			return
		}

		if !matchesHere(cause, target) {
			only = false
		}
	})

	return only && whole
}

// StoppedBy reports whether err is nothing but ctx ending: ctx has ended, and
// every cause at the bottom of err is the reason it did.
//
// WHOSE CLOCK IT WAS DECIDES IT. A process asked to stop has a cancelled
// context, so a deadline among the causes is some inner budget running out,
// which is a fault, and a test that bounds a run with its own deadline still
// sees that deadline as the stop. And a context that is still live is never a
// stop, whatever the error carries: an inner context cancelled for its own
// reason is a failure that happens to wrap context.Canceled.
//
// THE ONE ANSWER to "was this the stop" for the control plane's startup and
// its scheduler alike; a second classifier is one that disagrees with it.
func StoppedBy(ctx context.Context, err error) bool {
	cause := ctx.Err()

	return cause != nil && err != nil && OnlyCause(err, cause)
}

// OnlyCancellation reports whether a context ending is THE WHOLE of err: every
// cause at the bottom of the tree is a deadline or a cancellation.
//
// `errors.Is(err, context.DeadlineExceeded)` is not that question. It is true
// of a tree that also holds a wrong password or a cleanup that failed — a
// shape billet's own opens produce, since one joins its startup failure with
// its close — and a caller that waits out an expiry on that evidence would
// throw the rest away.
func OnlyCancellation(err error) bool {
	if err == nil {
		return false
	}

	only := true

	whole := walkCauses(err, func(cause error) {
		// ONLY THE LEAVES ARE ASKED. Every wrapper and every `errors.Join`
		// above a cancellation matches `errors.Is` for it, so judging nodes
		// would read a join of a deadline and a refusal as a deadline.
		if hasCauses(cause) {
			return
		}

		if !isCancellation(cause) {
			only = false
		}
	})

	return only && whole
}

// matchesHere asks whether THIS cause is target, without looking under it:
// identity, then the node's OWN `Is` method if it has one.
//
// THE `Is` METHOD IS NOT OPTIONAL. Go's net package answers a cancelled or
// timed-out operation with an error that matches `context.Canceled` and
// `context.DeadlineExceeded` THROUGH `Is` and never unwraps to them, so
// identity alone would read an operator's cancelled dial as an outage.
//
// AND IT IS SHALLOW, which is the whole point: `errors.Is` searches the
// subtree recursively, so on an error whose causes form a cycle it does not
// return — and it would do that INSIDE the walk, before the walk's own budget
// could stop anything. The walk reaches every wrapped cause itself. The
// residual, stated: a node whose own `Is` recurses into its causes is outside
// this bound, because that method is the node's own code.
func matchesHere(err, target error) bool {
	if err == target { //nolint:errorlint,err113 // node-local by design; see above
		return true
	}

	// The assertion is on the node itself, not a search of what it wraps.
	if is, ok := err.(interface{ Is(target error) bool }); ok {
		return is.Is(target)
	}

	return false
}

// isCancellation asks whether THIS cause is a context ending.
func isCancellation(err error) bool {
	return matchesHere(err, context.DeadlineExceeded) || matchesHere(err, context.Canceled)
}

func hasCauses(err error) bool {
	switch unwrapped := err.(type) { //nolint:errorlint // this asks what an error IS, not what it wraps: the walk reaches the causes itself
	case interface{ Unwrap() error }:
		return unwrapped.Unwrap() != nil
	case interface{ Unwrap() []error }:
		return len(unwrapped.Unwrap()) > 0
	}

	return false
}

// reachEvidence is what one branch of an error tree says about reaching the
// ledger: positive evidence it could not be reached, an answer the caller must
// act on, and a context that ended under the attempt.
type reachEvidence struct {
	out       bool
	refused   bool
	cancelled bool
}

// with merges what one node said into what its ancestors did.
func (e reachEvidence) with(other reachEvidence) reachEvidence {
	return reachEvidence{
		out:       e.out || other.out,
		refused:   e.refused || other.refused,
		cancelled: e.cancelled || other.cancelled,
	}
}

// unreachable is the verdict a branch's own evidence carries.
//
// A CANCELLATION DOMINATES THE TRANSPORT EVIDENCE, because an attempt cut
// short established nothing: pgx reports a connect that ran out of time as a
// ConnectError, and reading that as "the database could not be reached" would
// turn an operator's own interruption into a fact about the deployment. Whose
// clock it was is the caller's to know, and the caller decides from that; here
// it is could-not-tell.
func (e reachEvidence) unreachable() bool {
	return e.out && !e.refused && !e.cancelled
}

// reachEvidenceHere is what THIS node says, asked of what it is rather than of
// what it wraps; the recursion above reaches its causes itself.
func reachEvidenceHere(err error) reachEvidence {
	//nolint:errorlint // each node is asked what it IS; the recursion reaches what it wraps
	switch typed := err.(type) {
	case *pgconn.PgError:
		if unreachableSQLState(typed.Code) {
			return reachEvidence{out: true}
		}

		return reachEvidence{refused: true}
	case *pgconn.ConnectError:
		return reachEvidence{out: true}
	}

	if certificateRejectedHere(err) {
		return reachEvidence{refused: true}
	}

	// A CANCELLATION IS ITS OWN EVIDENCE, and it is taken before the transport
	// shapes below because pgx's errTimeout wraps one while satisfying
	// net.Error.
	if isCancellation(err) {
		return reachEvidence{cancelled: true}
	}

	if matchesHere(err, driver.ErrBadConn) || matchesHere(err, io.ErrUnexpectedEOF) {
		return reachEvidence{out: true}
	}

	if _, ok := err.(net.Error); ok { //nolint:errorlint // as above
		return reachEvidence{out: true}
	}

	return reachEvidence{}
}

// maxErrorCauses bounds a walk of an error tree. Nothing in billet builds a
// tree anywhere near this deep, and a cycle — an error whose `Unwrap` returns
// something above it — is the shape a bound exists for: without one the walk
// does not end, and a classifier that hangs is worse than one that says it
// could not tell.
const maxErrorCauses = 256

// walkCauses visits err and every cause under it, through both shapes of
// unwrapping: the single cause `%w` produces and the several `errors.Join`
// does. It reports whether it saw the WHOLE tree; a walk that ran out of
// budget has seen part of one, and a verdict from part of a tree is not one
// its callers may act on.
func walkCauses(err error, visit func(error)) bool {
	budget := maxErrorCauses

	return walkCausesWithin(err, visit, &budget)
}

func walkCausesWithin(err error, visit func(error), budget *int) bool {
	for err != nil {
		if *budget <= 0 {
			return false
		}

		*budget--

		visit(err)

		switch unwrapped := err.(type) { //nolint:errorlint // this IS the unwrapper: it visits every cause rather than searching for one
		case interface{ Unwrap() error }:
			err = unwrapped.Unwrap()
		case interface{ Unwrap() []error }:
			whole := true

			for _, cause := range unwrapped.Unwrap() {
				if !walkCausesWithin(cause, visit, budget) {
					whole = false
				}
			}

			return whole
		default:
			return true
		}
	}

	return true
}

// unreachableSQLStates is the CLOSED LIST of conditions the server itself
// reports that mean "not now" rather than "not like this". A class prefix is
// not that list: 08 holds 08004, the server refusing this client (pg_hba), and
// 08P01, a protocol violation, which are the client's to fix; 57 holds 57014,
// a statement the server cancelled (a statement_timeout is one), and 57P04, a
// database that was dropped.
//
//	08001 the client could not establish the connection
//	08003 the connection does not exist
//	08006 the connection failed
//	08007 the transaction's resolution is unknown — the commit may have landed,
//	      which for a caller that retries idempotently is the same as not now
//	53300 too many connections, a limit that clears on its own
//	57P01 the administrator ended this backend
//	57P02 a crash ended it
//	57P03 the server cannot accept connections yet (starting, or in recovery)
var unreachableSQLStates = map[string]bool{
	"08001": true, "08003": true, "08006": true, "08007": true,
	"53300": true,
	"57P01": true, "57P02": true, "57P03": true,
}

func unreachableSQLState(code string) bool { return unreachableSQLStates[code] }

// certificateRejectedHere reports whether THIS cause is a TLS verification
// failure — the client refusing the server's certificate, by authority, by
// validity or by name — without looking under it, because the walk that calls
// it reaches every cause itself.
func certificateRejectedHere(err error) bool {
	//nolint:errorlint // each cause is asked what it is; see the walk above
	switch err.(type) {
	case *tls.CertificateVerificationError, x509.UnknownAuthorityError,
		x509.CertificateInvalidError, x509.HostnameError:
		return true
	}

	return false
}

// certificateRejected reports whether the chain holds a TLS verification
// failure: the client refusing the server's certificate, by authority, by
// validity or by name.
func certificateRejected(err error) bool {
	//nolint:errcheck // the discarded value is the typed error itself; the bool is the answer.
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}

	//nolint:errcheck // as above.
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}

	//nolint:errcheck // as above.
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}

	//nolint:errcheck // as above.
	_, ok := errors.AsType[x509.HostnameError](err)

	return ok
}

// IntegrityCheck refuses to serve from a corrupt ledger.
//
// EXPORTED so `billet check` can ask for it explicitly, because that command
// exists to prove a deployment is sane and this is most of what that means.
// Nothing else should: it reads the whole file, and doing it on every operator
// command put a growing scan in front of `leases release --force`, which is the
// command an operator runs when capacity is already missing.
func (db *DB) IntegrityCheck(ctx context.Context) error {
	return db.backend.integrityCheck(ctx, db.w)
}

// Close closes both pools, then releases the controller claim and the process
// lock.
//
// THE CLAIM GOES LAST, AND THE ORDER IS THE SAFETY CONTENT. Releasing it first
// lets a REPLACEMENT claim the deployment while this process's writer pool is
// still finishing a transaction — and the caller of that transaction may still
// go on to make the dispatch it recorded. Two controllers, briefly, produced by
// the shutdown of one.
//
// The first version of this had them the other way round, on the argument that
// the claim is the one thing that outlives the handle. It does, which is why it
// must be released — but AFTER the writes it was excluding have stopped.
//
// errors.Join evaluates its arguments in order, so the sequence is the source
// order and not an accident of how the results are combined.
//
// WHAT THIS STILL DOES NOT COVER is a caller that has already read a lease and
// is about to act on it outside any transaction. Closing the store cannot reach
// that; the scheduler's own shutdown is what does, and it runs first.
func (db *DB) Close() error {
	return errors.Join(db.closeDBs(), db.backend.releaseController(), db.lock.release())
}

func (db *DB) closeDBs() error {
	return errors.Join(db.r.Close(), db.w.Close())
}

// Reader returns the query-only pool.
//
// AN INSPECTION HAS NO BARE READER. Its reads are refused here and answered
// only through View, because on PostgreSQL the pool's read-only default is a
// session setting a statement can undo (`set_config('default_transaction_read_only',
// 'off', false)` followed by an UPDATE on the same pooled connection wrote a
// row, measured 2026-09-09), and only a transaction begun READ ONLY refuses a
// write whatever the session says. View begins exactly that for an inspection.
func (db *DB) Reader() Querier {
	if db.inspect {
		return inspectReader{r: db.r}
	}

	return db.bareReader()
}

// bareReader is the read pool with no transaction around it, for the package's
// own reads on the open path and the two accounted readers; every call site is
// listed in TestEveryUntransactedReadIsAccountedFor, because a read outside Tx
// and View owes the cancellation translation nothing makes for it. An
// inspection's open path reads through it too: what Reader refuses is the
// handle's caller, not the open that proves the handle.
func (db *DB) bareReader() Querier { return db.r }

// inspectReader is the querier an inspection's Reader hands out: every call is
// refused with ErrInspect. QueryRowContext cannot return an error directly, so
// the Row it answers with comes from refusalRows, a source that never connects.
type inspectReader struct{ r *sql.DB }

func (inspectReader) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, fmt.Errorf("%w: read through View, whose transaction is read-only on every engine",
		ErrInspect)
}

func (inspectReader) QueryRowContext(ctx context.Context, _ string, _ ...any) *sql.Row {
	return refusedRow(ctx)
}

// errInspectRefusedRow is what a refused QueryRowContext's Scan returns.
var errInspectRefusedRow = fmt.Errorf("%w: an inspection admits only the named reads sqlc generated, through "+
	"View; its bare reader is refused", ErrInspect)

// refusalRows is a database that never connects, so a Row carrying the refusal
// costs no ledger connection: a refused QueryRowContext on a pooled connection
// would wait for a second connection of the same pool while its View held one,
// and four Views refusing at once would wait on each other forever.
var refusalRows = sql.OpenDB(refusingConnector{})

// refusedRow is the Row a refused QueryRowContext answers with; its Scan
// returns errInspectRefusedRow.
func refusedRow(ctx context.Context) *sql.Row {
	//billet:ignore rawsql // not a query: a source that never connects, so the Row the signature demands carries the refusal
	return refusalRows.QueryRowContext(ctx, "")
}

type refusingConnector struct{}

func (refusingConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errInspectRefusedRow
}
func (refusingConnector) Driver() driver.Driver { return refusingDriver{} }

type refusingDriver struct{}

func (refusingDriver) Open(string) (driver.Conn, error) { return nil, errInspectRefusedRow }

// Tx runs fn inside a single write transaction. Every mutation goes through here
// so that an allocation decision — read current usage, decide, record it — is one
// atomic step rather than a read followed by a hopeful write.
func (db *DB) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := db.checkMaintenance(); err != nil {
		return err
	}

	// A STANDBY WRITES NOTHING, AND THE REFUSAL IS HERE BECAUSE THIS IS WHERE
	// EVERY WRITE GOES. The fence below protects a controller that has been
	// REPLACED; it exempts a handle that never claimed, so a standby would be
	// unfenced by construction. Refused before the transaction is even begun, so
	// nothing takes the writer slot on the way to being told no.
	if db.standby.Load() {
		return ErrStandby
	}

	// A REPORT WRITES NOTHING, and the refusal is here for the reason the
	// standby's is: this is the one choke point every write crosses, and the
	// read-only connection underneath is the second line rather than the first.
	if db.inspect {
		return ErrInspect
	}

	obs := db.observing()
	began := time.Now()

	tx, err := db.beginWrite(ctx)
	if err != nil {
		return err
	}

	acquired := time.Now()
	committed := false

	// BOTH ARE TOLD AFTER THE TRANSACTION ENDS, from times taken where each
	// ended: the observer runs while nothing holds the writer slot, and its own
	// time is in neither figure. Registered before the rollback, so it runs
	// after it.
	if obs != nil {
		defer func() {
			held := time.Since(acquired)

			obs.WriteWaited(acquired.Sub(began))
			obs.WriteHeld(held, committed)
		}()
	}

	defer func() {
		// Rollback after a successful Commit is a documented no-op returning
		// sql.ErrTxDone; this only does real work on the error and panic paths,
		// where fn's error is the one worth reporting.
		//nolint:errcheck // see above: no-op after Commit, and fn's error wins otherwise.
		_ = tx.Rollback()
	}()

	// RE-CHECKED INSIDE THE TRANSACTION, for a handle that does not hold the
	// controller exclusion. The check at open time is only true of the control
	// plane that was running then; this one is true of the schema this
	// transaction is actually writing against, because BEGIN IMMEDIATE already
	// holds the write lock a migration would need. The release watermark is
	// re-read for the same reason: a newer control plane can have claimed and
	// recorded since this handle opened, and two releases that share a schema
	// would pass the schema check alone.
	if db.revalidate.Load() {
		if err := db.checkMaintenance(); err != nil {
			return err
		}
		if err := verifySchemaIn(ctx, db.backend, tx); err != nil {
			return db.asCancellation(ctx, err)
		}
		if err := db.checkReleaseWatermarkIn(ctx, tx); err != nil {
			return err
		}
	}

	// THE FENCE, AND ITS POSITION IS THE WHOLE OF IT.
	//
	// Inside the transaction, so the answer cannot change before the commit — the
	// write lock this BEGIN already holds is the same one a successor's claim has
	// to take. Before fn, so a fenced controller's callback never runs at all: a
	// check after it would let a scheduling decision be made and its side effects
	// escape through whatever the caller keeps, with only the COMMIT refused.
	//
	// See checkLeadership. It costs one single-row read per write transaction and
	// nothing at all on a handle that never claimed.
	if err := db.checkLeadership(ctx, tx); err != nil {
		return db.asCancellation(ctx, err)
	}

	if err := fn(tx); err != nil {
		return db.asCancellation(ctx, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write tx: %w", db.asCancellation(ctx, err))
	}

	committed = true

	return nil
}

// View runs fn inside a READ-ONLY transaction on the query-only pool.
//
// THE COMPANION TO Tx, AND NOT AN OPTIMISATION. Every write transaction now
// begins IMMEDIATE, which takes SQLite's single writer slot at BEGIN — so a
// read-only operation routed through Tx reserves the right to write while it
// scans, and can delay a scheduling decision in the control plane. That was
// harmless when one process wrote; it is not now that operator commands share
// the ledger, and `billet leases quarantined` scanning a large table is exactly
// the shape that would do it.
//
// The reader pool is query_only, so a write attempted in here fails rather than
// quietly succeeding on a connection nobody expected to mutate anything — the
// same reason Reader hands back a Querier rather than the pool.
//
// A TRANSACTION rather than bare queries, so a caller issuing several of them
// sees one consistent snapshot instead of rows from either side of a commit.
func (db *DB) View(ctx context.Context, fn func(Querier) error) error {
	if err := db.checkMaintenance(); err != nil {
		return err
	}

	// Deferred, deliberately: the reader takes no write lock, which is the whole
	// point, and nothing here can be promoted.
	tx, err := db.r.BeginTx(ctx, db.readTxOptions())
	if err != nil {
		return fmt.Errorf("begin read tx: %w", db.asCancellation(ctx, err))
	}

	defer func() {
		//nolint:errcheck // a read transaction has nothing to lose on rollback.
		_ = tx.Rollback()
	}()

	// Re-checked for the same reason Tx does it, and it matters here too: a read
	// against a schema a newer billet has since rebuilt would report rows that no
	// longer mean what this binary thinks they mean.
	//
	// UNDER THE POLICY THE HANDLE WAS ADMITTED WITH. A standby (and the upgrade
	// probe, which is one) was admitted by verifySchemaNotAhead: a ledger behind
	// its binary is the follower-first shape it exists for, and the exact check
	// here refused every read of a stamped candidate over a ledger one migration
	// behind, at the watermark check inside the open, before the candidate could
	// claim and migrate. Every other revalidating handle keeps the exact check.
	if db.revalidate.Load() {
		if err := db.checkMaintenance(); err != nil {
			return err
		}

		if db.standby.Load() {
			if err := verifySchemaNotAhead(ctx, db.backend, tx); err != nil {
				return db.asCancellation(ctx, err)
			}
		} else if err := verifySchemaIn(ctx, db.backend, tx); err != nil {
			return db.asCancellation(ctx, err)
		}

		// AN INSPECTION RE-READS THE WATERMARK TOO, as a write transaction does:
		// a newer release that claimed the same-schema ledger after the report's
		// open would otherwise be read past, and the report would describe a
		// ledger a fresh inspection is refused.
		if db.inspect {
			if err := db.checkReleaseWatermarkIn(ctx, tx); err != nil {
				return db.asCancellation(ctx, err)
			}
		}
	}

	var q Querier = tx
	if db.inspect {
		q = inspectQuerier{tx: tx}
	}

	return db.asCancellation(ctx, fn(q))
}

// inspectQuerier is what an inspection's View hands its callback: the
// transaction, admitting ONLY THE NAMED READS sqlc generated.
//
// A READ ONLY transaction refuses a write and refuses nothing else: a callback
// handed the bare transaction could COMMIT it (database/sql would not notice,
// and the deferred rollback would undo nothing after it), turn the session's
// read-only default off, and write in autocommit; or take a session advisory
// lock inside the read-only transaction, which rollback does not release, and
// so exclude the real controller. So a statement reaches the transaction only
// when it is EXACTLY one of the statements sqlc generated for ReadOps
// (generatedReads, learned from the generated code itself), and then, as the
// shape that set is held to: sqlc's `-- name: X :one|:many` header with X a
// method of ReadOps (whose every member is classified from its first keyword
// by TestReadOpsHoldsExactlyTheQueriesThatOnlyRead), a body beginning with
// SELECT or WITH, and no function that acts on the session rather than the
// rows. The exact text is the rule; the shape is what the text is held to. A
// grammar of the text on its own is not enough, because an engine decodes
// spellings a scanner does not (`U&"pg\005ftry_advisory_lock"` is
// pg_try_advisory_lock to PostgreSQL). billet's own code cannot issue anything
// else through this handle without also failing the rawsql gate; this is what
// makes that a guarantee rather than a convention.
//
// A refused QueryRowContext answers with a Row from refusalRows, a source that
// never connects, so the refusal costs no ledger connection and runs no
// statement in the transaction (on PostgreSQL a failed statement aborts the
// transaction it ran in).
type inspectQuerier struct {
	tx *sql.Tx
}

func (q inspectQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := admitInspectRead(ctx, query); err != nil {
		return nil, err
	}

	//billet:ignore rawsql // forwards a statement sqlc generated, after admitInspectRead proved it is one
	return q.tx.QueryContext(ctx, query, args...)
}

func (q inspectQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if err := admitInspectRead(ctx, query); err != nil {
		return refusedRow(ctx)
	}

	//billet:ignore rawsql // forwards a statement sqlc generated, after admitInspectRead proved it is one
	return q.tx.QueryRowContext(ctx, query, args...)
}

// sessionEffectFunctions are what a SELECT can do to a PostgreSQL session
// besides read rows; no generated read names one, which a test in
// queryset_test.go holds.
var sessionEffectFunctions = []string{
	"set_config", "pg_advisory", "pg_try_advisory", "pg_terminate_backend", "pg_cancel_backend",
	"pg_reload_conf", "pg_sleep", "dblink", "lo_import", "lo_export", "pg_rotate_logfile",
}

var readOpsType = reflect.TypeOf((*ReadOps)(nil)).Elem()

// generatedReads is the exact text of every statement a ReadOps method runs,
// learned once by calling each method against a recording adapter: the
// generated code hands its constant to QueryContext or QueryRowContext, the
// adapter keeps the text and answers with an error, and the method returns.
// The context reaches only the adapter's answer, never the recording, so the
// first caller's context decides nothing about the set.
var (
	generatedReadsOnce sync.Once
	generatedReadSet   map[string]bool
)

func generatedReads(ctx context.Context) map[string]bool {
	generatedReadsOnce.Do(func() {
		seen := map[string]bool{}
		q := reflect.ValueOf(ledgerdb.New(recordingDBTX{seen: seen}))

		for i := range readOpsType.NumMethod() {
			fn := q.MethodByName(readOpsType.Method(i).Name)
			args := make([]reflect.Value, fn.Type().NumIn())

			for j := range args {
				args[j] = reflect.Zero(fn.Type().In(j))
			}

			args[0] = reflect.ValueOf(ctx)
			fn.Call(args)
		}

		generatedReadSet = seen
	})

	return generatedReadSet
}

// recordingDBTX keeps every statement text it is handed and answers nothing.
type recordingDBTX struct{ seen map[string]bool }

var errRecording = errors.New("state: recording the generated reads")

func (recordingDBTX) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errRecording
}

func (recordingDBTX) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errRecording
}

func (r recordingDBTX) QueryContext(_ context.Context, query string, _ ...any) (*sql.Rows, error) {
	r.seen[query] = true

	return nil, errRecording
}

func (r recordingDBTX) QueryRowContext(ctx context.Context, query string, _ ...any) *sql.Row {
	r.seen[query] = true

	return refusedRow(ctx)
}

// admitInspectRead is the rule above, stated on one statement: the exact
// generated text first, then the shape that text is held to.
func admitInspectRead(ctx context.Context, query string) error {
	if !generatedReads(ctx)[query] {
		return fmt.Errorf("%w: only the named reads sqlc generated are admitted through an inspection's View, "+
			"and this statement is not one of them", ErrInspect)
	}

	first, rest, ok := strings.Cut(query, "\n")
	if !ok || !strings.HasPrefix(first, "-- name: ") {
		return fmt.Errorf("%w: only the named reads sqlc generated are admitted, and this statement carries "+
			"no `-- name:` header", ErrInspect)
	}

	fields := strings.Fields(strings.TrimPrefix(first, "-- name: "))
	if len(fields) != 2 || (fields[1] != ":one" && fields[1] != ":many") {
		return fmt.Errorf("%w: %q is not a `-- name: X :one|:many` header", ErrInspect, first)
	}

	if _, isRead := readOpsType.MethodByName(fields[0]); !isRead {
		return fmt.Errorf("%w: %s is not one of the reads ReadOps holds", ErrInspect, fields[0])
	}

	body := rest
	for strings.HasPrefix(strings.TrimSpace(body), "--") {
		_, body, _ = strings.Cut(body, "\n")
	}

	words := strings.Fields(body)
	if len(words) == 0 {
		return fmt.Errorf("%w: %s has no statement after its header", ErrInspect, fields[0])
	}

	keyword := strings.ToUpper(words[0])
	if keyword != "SELECT" && keyword != "WITH" {
		return fmt.Errorf("%w: %s begins with %s, which is not a read", ErrInspect, fields[0], keyword)
	}

	lowered := strings.ToLower(query)
	for _, fn := range sessionEffectFunctions {
		if strings.Contains(lowered, fn) {
			return fmt.Errorf("%w: %s names %s, which acts on the session rather than the rows", ErrInspect,
				fields[0], fn)
		}
	}

	return nil
}

// readTxOptions is how a read transaction begins: the engine's default for an
// ordinary handle, and for an inspection an EXPLICIT READ ONLY transaction at
// REPEATABLE READ.
//
// READ ONLY BECAUSE THE SESSION DEFAULT CAN BE UNDONE: PostgreSQL's
// default_transaction_read_only is a setting any statement on the connection
// can turn off, and a transaction begun READ ONLY refuses a write whatever the
// session says (measured 2026-09-09: an UPDATE after set_config succeeded on a
// bare connection and was refused with SQLSTATE 25006 inside such a
// transaction). REPEATABLE READ so the several reads of one report are one
// snapshot on PostgreSQL, where READ COMMITTED would let a rollout started
// between two of them appear in one and not the other; SQLite's transaction is
// a snapshot already and accepts both options (measured on the bundled driver).
func (db *DB) readTxOptions() *sql.TxOptions {
	if !db.inspect {
		return nil
	}

	return &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
}

// asCancellation substitutes the caller's context error for a driver's own
// spelling of "this was interrupted", and does nothing whatever else.
//
// ONLY AN INTERRUPT IS CANCELLATION WEARING THE DRIVER'S CLOTHES. modernc can
// interrupt a BEGIN and surface SQLITE_INTERRUPT rather than a context error,
// and PostgreSQL answers a cancelled statement with SQLSTATE 57014 — so a caller
// testing for context.Canceled would see nothing. That one code per engine is
// translated.
//
// NOTHING ELSE IS, and the two rejected alternatives are why. Asking the context
// first and returning its error threw away SQLITE_CORRUPT and SQLITE_IOERR
// whenever cancellation raced the return. Joining the two kept both identities
// structurally and still lost the fault in practice: callers filter on
// errors.Is(err, context.Canceled) and treat a match as a clean shutdown, so a
// joined error is discarded exactly like a pure cancellation — by nodeplane's
// request handler and by the server's own shutdown classifier.
//
// A storage fault must stay a storage fault. It is the actionable half.
//
// IT IS ONE FUNCTION BECAUSE IT WAS ONE BEGIN, AND THAT WAS THE BUG. The rule
// lived inline in beginWrite, so `View`'s begin did not have it: MEASURED in CI,
// the control plane's startup capacity refresh returned "begin read tx:
// interrupted (9)" from a listener whose context had just been cancelled,
// `onlyCancellation` correctly declined to call SQLITE_INTERRUPT a cancellation,
// and a deliberate `systemctl stop` exited non-zero — the clean-stop rule, broken
// through the one begin that had not been taught the driver's spelling. A BEGIN
// is also not the only place it arrives: PostgreSQL cancels the STATEMENT, so
// 57014 reaches the caller from a query inside fn, where nothing was translating
// it at all. Every error leaving Tx and View goes through here.
//
// A CALLER'S OWN ERROR IS SAFE HERE because the classifier matches a driver type
// or a SQLSTATE, never a message or a sentinel — ErrConflict, ErrLeadershipLost
// and every business failure pass through untouched.
//
// THE TEXT SURVIVES AND THE IDENTITY DOES NOT, which is the whole distinction the
// rejected errors.Join blurred. What made a join wrong is that the driver error
// stayed structurally discoverable, so `errors.Is` still matched it and every
// filter still discarded the result; what a bare substitution threw away was the
// only record of WHICH operation was in flight — a cancelled migration became
// "migrate state db: context deadline exceeded" and stopped naming the migration.
// Rendering the original with %s keeps the account and gives up the identity, so
// errors.Is answers exactly one thing: cancellation.
//
// A READ THAT DOES NOT GO THROUGH View OWES THIS CALL ITSELF. DB.Reader hands out
// a Querier with no transaction around it — see ScaleSets, the one production
// caller — so nothing on that path passes through here unless it asks.
func (db *DB) asCancellation(ctx context.Context, err error) error {
	if err == nil || !db.backend.isCancellation(err) {
		return err
	}

	ctxErr := ctx.Err()
	if ctxErr == nil {
		return err
	}

	// err.Error() RATHER THAN err, AND THAT IS THE POINT RATHER THAN A LINT
	// WORKAROUND. Passing the error would wrap it, which restores exactly the
	// structural discoverability the errors.Join shape was rejected for; taking
	// its TEXT keeps the account of what was in flight and leaves errors.Is
	// answering one thing.
	return fmt.Errorf("%s: %w", err.Error(), ctxErr)
}

func (db *DB) checkMaintenance() error {
	if db == nil || db.maintenanceBypass {
		return nil
	}

	return refuseMaintenance(db.stateDir)
}

func refuseMaintenance(stateDir string) error {
	_, err := os.Lstat(filepath.Join(stateDir, maintenanceFile))
	switch {
	case err == nil:
		return fmt.Errorf("%w in %s; wait for the transactional host upgrade to finish before running an operator command",
			ErrMaintenance, stateDir)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("inspect the maintenance fence in %s: %w", stateDir, err)
	}
}

// busyRetryInterval paces re-attempts at starting a write transaction.
//
// Short, because it only ever runs while another process holds the write lock,
// and the point is to be waiting when that process lets go.
const busyRetryInterval = 50 * time.Millisecond

// stallWarnAfter is how long a write may wait for the lock before saying so, and
// stallWarnEvery paces the repeats.
//
// WAITING FOREVER IS THE DESIGN; WAITING SILENTLY IS NOT. A control plane never
// gives up, because an escrow error stops the listener and destroys every job on
// the host — but that means an operator command stalled inside an open
// transaction (a suspended shell, a debugger, a wedged disk) takes every
// scheduling write down with it, indefinitely, with nothing anywhere saying why.
// The plane just goes quiet.
//
// Before this package admitted a second writer that was unreachable. It is the
// new failure mode the capability brought, so it gets the one thing that makes it
// diagnosable.
const (
	stallWarnAfter = time.Second
	stallWarnEvery = 15 * time.Second
)

// onBusyRetry observes a writer about to wait out a busy BEGIN. Nil in
// production; a test sets it to synchronise on the state it needs.
var onBusyRetry func()

// adminBusyLimit bounds how long an OPERATOR COMMAND waits for the write lock
// before reporting that the control plane is busy.
//
// A var so a test can shorten it; nothing outside this package writes it. The
// control plane itself has no such bound — see beginWrite for why the two sides
// are deliberately asymmetric.
var adminBusyLimit = 15 * time.Second

// beginWrite starts a write transaction, WAITING OUT a writer in another process
// rather than failing.
//
// CONTENTION IS A RACE, NOT A BROKEN CONTRACT, and this codebase already draws
// that line: an assignment with no escrow behind it declines and carries on,
// while a scale-set response that cannot be true stops the listener. SQLITE_BUSY
// belongs firmly on the first side — it means somebody else is writing right
// now, which is ordinary once operator commands share the ledger.
//
// Treating it as fatal would be severe out of all proportion. Escrow's error
// reaches refillEscrow, which stops the listener, which cancels every other
// listener, whose shutdowns destroy every job on the host — so a `billet leases
// quarantined` that happened to scan for longer than busy_timeout would fail
// every build on the machine. Retrying costs a delay; not retrying costs the
// deployment.
//
// Bounded by the CALLER'S CONTEXT rather than by an attempt count, because there
// is no number of attempts that is right for both a poll loop and a one-shot
// command: each already carries a deadline that says how long it is willing to
// wait.
func (db *DB) beginWrite(ctx context.Context) (*sql.Tx, error) {
	// THE TWO CALLERS DESERVE OPPOSITE ANSWERS, which is why the bound is not a
	// single number. A control plane must never give up — stopping is the
	// catastrophe this retry exists to prevent — so it waits as long as its
	// context allows. An operator command has a HUMAN WAITING AT A TERMINAL, and
	// a command that hangs silently with no output is its own kind of failure, so
	// it gives up and says to try again.
	//
	// Not expressed as a derived context, deliberately: the transaction that
	// BeginTx returns stays bound to the context it was given, so cancelling one
	// here would roll the transaction back the moment this function returned.
	var errBusy error

	var deadline time.Time
	if db.admin {
		deadline = time.Now().Add(adminBusyLimit)
	}

	started := time.Now()
	warned := time.Time{}

	for attempt := 0; ; attempt++ {
		// CHECKED BEFORE STARTING, never only after. An attempt that begins inside
		// the bound can still block for busy_timeout, so testing afterwards let the
		// effective wait run past the number this promises. Refusing to START a
		// late attempt keeps the overshoot to one busy_timeout rather than
		// unbounded — and a transaction that IS won is never thrown away, because
		// having the lock is strictly better than reporting that we could not get
		// it.
		if attempt > 0 {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("begin write tx: %w", err)
			}

			if !deadline.IsZero() && time.Now().After(deadline) {
				// IT DOES NOT PROMISE THAT NOTHING CHANGED, and an earlier draft did.
				// Several commands commit more than one transaction — `nodes revoke`
				// records each legacy serial before withdrawing them, `ca issue`
				// records the serial and the admission separately — so a later one
				// failing leaves the earlier ones committed. Claiming otherwise would
				// send an operator away believing a half-done command was a no-op.
				return nil, fmt.Errorf(
					"another process held this ledger's write lock for longer than %s, so this "+
						"command stopped rather than waiting silently. Anything it had already "+
						"committed stands; run it again in a moment: %w",
					adminBusyLimit, errBusy)
			}
		}

		tx, err := db.w.BeginTx(ctx, db.backend.writeTxOptions())
		if err == nil {
			// TAKING THE WRITE LOCK IS PART OF BEGINNING, on every engine, and it
			// belongs INSIDE this loop rather than after it. SQLite has already
			// done it — _txlock=immediate — and has nothing to do here; an engine
			// that has not must be able to fail the way a busy BEGIN fails, and be
			// retried on the same terms, or its contention would reach the caller
			// as a scheduling error rather than as a wait.
			//
			// THE TRANSACTION IS ROLLED BACK BEFORE RETRYING, or each attempt would
			// leak one and the pool is a single connection: the second attempt
			// would wait for a transaction this loop is still holding open.
			if err = db.backend.beginWrite(ctx, tx); err == nil {
				return tx, nil
			}

			//nolint:errcheck // the transaction never did anything; err is what matters.
			_ = tx.Rollback()
		}

		if !db.backend.isContention(err) {
			// See asCancellation for why exactly one driver code is translated
			// here and nothing else is.
			return nil, fmt.Errorf("begin write tx: %w", db.asCancellation(ctx, err))
		}

		errBusy = err

		// SAID OUT LOUD ONCE IT STOPS LOOKING LIKE CONTENTION AND STARTS LOOKING
		// LIKE A STALL. Rate-limited, because this runs on every writer and a wedged
		// holder would otherwise produce a line per retry.
		if waited := time.Since(started); waited > stallWarnAfter &&
			(warned.IsZero() || time.Since(warned) > stallWarnEvery) {
			warned = time.Now()

			// THE CONSEQUENCE DEPENDS ON WHO IS WAITING, so it is not asserted for
			// both. A stalled control plane really does have scheduling queued
			// behind it; a command waiting its turn proves only that something else
			// is writing, and telling an operator their `ca token` has stopped the
			// deployment would send them after the wrong thing.
			if db.admin {
				slog.Default().Warn("still waiting for the ledger's write lock; another billet "+
					"process is holding it", "waited", waited.Round(time.Second))
			} else {
				slog.Default().Warn("the control plane is still waiting for the ledger's write "+
					"lock, so scheduling writes are queued behind it; an operator command is "+
					"holding it", "waited", waited.Round(time.Second))
			}
		}

		// A TEST HOOK, nil in production. The cancellation branch below is only
		// reachable once a caller is genuinely waiting out a busy BEGIN, and a test
		// that cancels on a guess exercises it on some runs and not others — which
		// is indistinguishable from a test that does not exercise it at all.
		if onBusyRetry != nil {
			onBusyRetry()
		}

		if obs := db.observing(); obs != nil {
			obs.WriteRetried()
		}

		// time.After would leak its timer until it fired, and forbidigo bans it
		// for exactly that reason.
		wait := time.NewTimer(busyRetryInterval)

		select {
		case <-ctx.Done():
			wait.Stop()

			// ctx.Err(), NOT the busy error that happened to be last. Cancellation
			// is what ended this wait, and a caller testing for context.Canceled or
			// DeadlineExceeded has to be able to see it — the guarantee two lines up
			// is worthless if this branch quietly returns something else.
			return nil, fmt.Errorf("begin write tx: %w", ctx.Err())
		case <-wait.C:
		}
	}
}

// appliedMigration is the bookkeeping row for one already-applied migration.
type appliedMigration struct {
	name     string
	checksum string
}

// readAppliedMigrations keys the bookkeeping rows by version, which is what both
// the migrator and the schema verifier ask about.
//
// It takes ReadOps rather than a transaction so the same read serves all three
// callers: migrate, inside the write transaction that is about to apply the rest
// of the set; verifySchemaIn, on a handle that must not write; and
// PeekMigrations, on a bare connection over a ledger file nobody has opened.
func readAppliedMigrations(ctx context.Context, q ReadOps) (map[int]appliedMigration, error) {
	rows, err := q.ListAppliedMigrations(ctx)
	if err != nil {
		// Propagated, not swallowed. A permission, corruption, or locking error must
		// not be mistaken for an empty database and answered by recreating the schema.
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}

	seen := make(map[int]appliedMigration, len(rows))

	for _, r := range rows {
		seen[int(r.Version)] = appliedMigration{name: r.Name, checksum: r.Checksum}
	}

	return seen, nil
}

// migrate applies every migration this binary carries that the ledger has not
// recorded, in one transaction.
//
// BOUNDED BY THE STARTUP BUDGET WHEREVER IT RUNS. The open path already carries
// that deadline and keeps it, because WithTimeout never extends a parent. The
// promotion path does not: ClaimController is handed the server's own context,
// which ends at shutdown and never before, and a migration's statements are
// allowed to WAIT for their locks (see backend.beginMigration) — so a standby
// promoting onto a table another session holds would sit inside PostgreSQL for
// as long as the process lived, with no line anywhere saying so. Bounded, it
// fails with a diagnostic, the claim is given back, and the service manager
// starts it again. Deriving a context is safe here because the transaction
// never leaves this function; the caution in beginWrite is about one that does.
//
// IT SAYS WHAT IT DID TO THE SCHEMA, because the caller's next step can fail and
// a migration does not move back: a non-nil SchemaMoved is a committed move,
// or, beside an error, one whose COMMIT was sent and not answered. The caller
// joins it to any failure after this, so a process that gives up says what it
// left behind.
//
// mode is the open's, whose schemaThrough, when positive, applies no migration
// past that version (WithSchemaThrough). THE MODE AND NOT A NUMBER, so the bound
// can only arrive through the option the structural guard confines; a standby's
// promotion passes an empty mode and migrates to the newest schema whatever its
// open was given.
func (db *DB) migrate(ctx context.Context, mode openMode) (*SchemaMoved, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, db.budget())
		defer cancel()
	}

	var (
		from, to int
		// committing is set once fn has returned nil, so an error from Tx after
		// it is the COMMIT's: rolled back or not, nobody can say.
		committing bool
	)

	err := db.Tx(ctx, func(tx *sql.Tx) error {
		// FIRST, before the bootstrap DDL: that CREATE TABLE IF NOT EXISTS takes
		// locks too, and it is where a contended open failed just as readily as
		// at a numbered migration.
		if err := db.backend.beginMigration(ctx, tx); err != nil {
			return fmt.Errorf("prepare the migration transaction: %w", err)
		}

		// Bootstrapping is idempotent and lives outside the versioned set, so the
		// bookkeeping table's existence is never itself a migration whose absence
		// has to be inferred from a failed query.
		//billet:ignore rawsql // schema, not a query: this creates the table sqlc is told about
		if _, err := tx.ExecContext(ctx, db.backend.bootstrapSchema()); err != nil {
			return fmt.Errorf("bootstrap schema_migrations: %w", err)
		}
		// IF NOT EXISTS leaves an existing table alone, including one written by a
		// billet whose bookkeeping format differed. Detect that explicitly: the
		// alternative is a bare "no such column" from the SELECT below, which
		// gives an operator nothing to act on.
		if err := db.backend.checkBookkeepingSchema(ctx, tx); err != nil {
			return err
		}

		q := WriteQueries(tx)

		seen, err := readAppliedMigrations(ctx, q)
		if err != nil {
			return err
		}

		if err := db.backend.timeline().refuseUnknownVersions(seen); err != nil {
			return err
		}

		for v := range seen {
			from = max(from, v)
		}

		for _, m := range db.backend.timeline().migrations {
			if rec, ok := seen[m.Version]; ok {
				if rec.checksum != m.checksum() {
					return fmt.Errorf(
						"migration %d (%s) was applied with different SQL than this binary contains; "+
							"migrations are append-only and must never be edited",
						m.Version, m.Name)
				}
				continue
			}

			// AFTER THE CHECKSUM, and SKIPPED RATHER THAN STOPPED AT, so a bounded
			// open still verifies every migration it finds, a recorded one past a
			// gap above the bound included. See WithSchemaThrough.
			if mode.schemaThrough > 0 && m.Version > mode.schemaThrough {
				continue
			}
			// THE ONE PLACE THIS PACKAGE STILL EXECUTES SQL IT DID NOT NAME, and it
			// cannot be otherwise: these are the published statement bytes, read from
			// a file at run time. Generating a call for them would mean knowing them
			// at build time, which is the opposite of what a migration is.
			for _, stmt := range m.Stmts {
				//billet:ignore rawsql // a migration's published bytes, read from a file at run time; knowing them at build time is the opposite of what a migration is
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("apply migration %d (%s): %w", m.Version, m.Name, err)
				}
			}
			if err := q.RecordMigration(ctx, ledgerdb.RecordMigrationParams{
				Version:   int64(m.Version),
				Name:      m.Name,
				Checksum:  m.checksum(),
				AppliedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}); err != nil {
				return fmt.Errorf("record migration %d (%s): %w", m.Version, m.Name, err)
			}

			to = m.Version
		}

		// THE CONTEXT IS ASKED LAST, so a stop that arrived during the statements
		// rolls them back here and is reported as the nothing it is. Without it,
		// sql.Tx.Commit answers an ended context with ctx.Err() and never sends
		// the COMMIT, which would read as a commit nobody answered. What is left
		// is the instant between this and Commit's own check, and a stop landing
		// there is reported as could-not-tell: the safe direction.
		if err := ctx.Err(); err != nil {
			return err
		}

		committing = true

		return nil
	})

	var moved *SchemaMoved

	switch {
	case to == 0:
	case err == nil:
		moved = &SchemaMoved{From: from, To: to}
	case committing:
		moved = &SchemaMoved{From: from, To: to, Unknown: true}
	}

	// A DEADLINE, NOT A CANCELLATION. Tx has already translated the engine's
	// spelling of "interrupted" into the context's error, so what arrives here
	// names the migration and carries the deadline's identity; this adds what the
	// number was and where to look. A plain cancellation is a shutdown during
	// startup and not a stall, so it is left alone.
	if errors.Is(err, context.DeadlineExceeded) {
		return moved, fmt.Errorf("%w; the migration did not finish inside the %s startup budget. %s",
			err, db.budget(), db.backend.migrationTimeoutAdvice())
	}

	return moved, err
}
