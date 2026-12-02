package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
)

// A HOME'S CLEANUP IS OWED TO ITS COMPUTE, AND THIS NODE RECORDS IT (#513). Before a
// compute is given anything of its owner's home, the node writes down which home, on
// which backend and where, under its own state directory; the record is removed only
// once that is let go of. A destroy lets go of what the record names whatever the
// destroy carries, so a control plane whose configuration changed since the start (homes
// turned off, or on) never leaves a key behind or asks for one never given, and a
// backend that moved since (another cluster, volume or group) is could-not-tell, never a
// revocation proved somewhere the key never was.

// homeRecord is what one compute was given to a home.
type homeRecord struct {
	// Compute is the compute the record is for, which its file's name must also say.
	Compute string `json:"compute"`
	// Node is the node that gave it, which alone lets go of it on a sweep: a record copied
	// to another node names a compute that node never held.
	Node    string `json:"node"`
	Backend string `json:"backend"`
	Org     int64  `json:"org"`
	User    int64  `json:"user"`
	// Where is the attacher's own account of where its homes are (HomeAttacher.Where).
	Where string `json:"where"`
	// Given is where the attach said it gave the home when that was not Where. Set once
	// and never cleared: the record is let go of by no release of this node's, since its
	// key may be at either place, and an operator revokes it and removes the record.
	Given string `json:"given,omitempty"`
}

// request is the home the record names.
func (h homeRecord) request() agentauth.HomeRequest {
	return agentauth.HomeRequest{Backend: h.Backend, Owner: agentauth.Owner{Org: h.Org, User: h.User}}
}

// HomeGivenByControlPlane is where a home whose key the control plane provisioned and
// revokes is, in a HomeAttacher's Where terms (a cephfs home, #1157): its record holds
// nothing this node lets go of.
const HomeGivenByControlPlane = "cephfs, provisioned by the control plane"

// releaseSweepBudget bounds one sweep's release of the homes no compute holds.
const releaseSweepBudget = time.Minute

// releaseSweepFailures is how many releases may fail in one sweep before it stops: a store
// whose monitors answer and whose volumes module does not would otherwise cost a timeout
// a record, on the node's loop.
const releaseSweepFailures = 3

// errStoreUnknown is a release whose store could not say where it is: the store did not
// answer, and the sweep asks it nothing more this pass.
var errStoreUnknown = errors.New("where this node's homes are could not be told")

// maxHomeRecord bounds a record's file.
const maxHomeRecord = 4 << 10

// homeRecordName is the shape of a compute's id that names its record's file.
var homeRecordName = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]{0,63}$`)

// homeRecordPath is compute's record's file.
func (r *Runner) homeRecordPath(compute string) (string, error) {
	if r.homeRecords == "" {
		return "", errors.New("this node keeps no record of the homes it attaches")
	}

	if !homeRecordName.MatchString(compute) {
		return "", fmt.Errorf("%q is not a compute a home's record is named for", compute)
	}

	return filepath.Join(r.homeRecords, compute+".json"), nil
}

// recordHome writes down, durably, what compute is about to be given. A record already
// there is kept: the same home is given again, and another (another owner, backend or
// store) is could-not-tell, since writing over it would forget what the first gave.
func (r *Runner) recordHome(compute string, req agentauth.HomeRequest, where string) error {
	path, err := r.homeRecordPath(compute)
	if err != nil {
		return err
	}

	want := homeRecord{Compute: compute, Node: r.node, Backend: req.Backend, Org: req.Owner.Org, User: req.Owner.User,
		Where: where}

	if err := r.holdHomeRecords(); err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	// A HOME THIS PROCESS SAW GIVEN ELSEWHERE is never given again, and its record is
	// written so again, should the first write have failed.
	if marked, held := r.heldElsewhere(compute); held {
		return errors.Join(fmt.Errorf("record %s's home: it was given at %s, where its record does not say, and is "+
			"held for an operator", compute, marked.Given), r.markHomeGiven(marked))
	}

	have, found, err := r.readHomeRecord(compute)

	switch {
	case err != nil:
		return fmt.Errorf("record %s's home: %w", compute, err)
	case found && have.Given != "":
		r.rememberHeld(have)

		return fmt.Errorf("record %s's home: it was given at %s, where its record does not say, and is held for an "+
			"operator", compute, have.Given)
	case found && have == want:
		// SYNCED AGAIN, since a process that died between the rename and the directory's
		// sync left a record a crash of the host could still lose.
		if err := (durablefile.Installer{}).SyncDirectory(r.homeRecords); err != nil {
			return fmt.Errorf("record %s's home: %w", compute, err)
		}

		return nil
	case found:
		return fmt.Errorf("record %s's home: it was given a home on %s for %d/%d at %s by node %s, and is asked for one "+
			"on %s for %d/%d at %s by node %s; what the first gave is let go of before another is given", compute,
			have.Backend, have.Org, have.User, have.Where, have.Node, want.Backend, want.Org, want.User, want.Where,
			want.Node)
	}

	raw, err := json.Marshal(want)
	if err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	inst := durablefile.Installer{}

	if _, err := inst.Install(r.homeRecords, filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	}); err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	return nil
}

// homeRecordsAbsent reports whether the records' directory is proved not there; one that
// is a link, or not a directory, or cannot be read, is could-not-tell, never "no record".
func (r *Runner) homeRecordsAbsent() (bool, error) {
	st, err := os.Lstat(r.homeRecords)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("read the homes' records: %w", err)
	case !st.IsDir() || !ownedHere(st) || st.Mode().Perm()&0o022 != 0:
		return false, fmt.Errorf("the homes' records at %s are not a directory of this node's", r.homeRecords)
	}

	return false, nil
}

// ownedHere reports whether st is owned by this process's user.
func ownedHere(st os.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)

	return ok && int(sys.Uid) == os.Geteuid()
}

// holdHomeRecords makes the records' directory, or proves the one there is a directory
// of its own, not a link, held to 0700.
func (r *Runner) holdHomeRecords() error {
	if err := (durablefile.Installer{}).MkdirAll(r.homeRecords, 0o700); err != nil {
		return err
	}

	st, err := os.Lstat(r.homeRecords)
	if err != nil {
		return err
	}

	// REFUSED, NEVER MENDED: a directory another account could write may have lost a record,
	// and a mode changed now cannot prove it never did.
	if !st.IsDir() || !ownedHere(st) || st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is not a directory of this node's alone", r.homeRecords)
	}

	return nil
}

// readHomeRecord reads compute's record: found false only on proof there is none.
func (r *Runner) readHomeRecord(compute string) (homeRecord, bool, error) {
	if r.homeRecords == "" {
		return homeRecord{}, false, nil
	}

	path, err := r.homeRecordPath(compute)
	if err != nil {
		return homeRecord{}, false, err
	}

	if absent, err := r.homeRecordsAbsent(); err != nil || absent {
		return homeRecord{}, false, err
	}

	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, os.ErrNotExist) {
		return homeRecord{}, false, nil
	}

	if err != nil {
		return homeRecord{}, false, fmt.Errorf("read %s's home record: %w", compute, err)
	}
	defer f.Close()

	// THIS NODE'S, AND NO ONE ELSE'S TO WRITE: a record another account could edit could
	// name another owner, and prove that one's key absent in place of the real one.
	if !ownedHere(st) || st.Mode().Perm()&0o022 != 0 {
		return homeRecord{}, false, fmt.Errorf("%s's home record is not this node's alone to write", compute)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxHomeRecord+1))
	if err != nil || len(raw) > maxHomeRecord {
		return homeRecord{}, false, fmt.Errorf("read %s's home record: %w", compute,
			errors.Join(err, errors.New("it is not one record")))
	}

	var rec homeRecord

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	// ONE RECORD, FOR THIS COMPUTE: a record under another's name would pair one owner's
	// home with a compute it was never given to, and forget the wrong obligation.
	if err := dec.Decode(&rec); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF ||
		rec.Compute != compute || rec.request().Validate() != nil {
		return homeRecord{}, false, fmt.Errorf("%s's home record is not one this node wrote", compute)
	}

	return rec, true, nil
}

// homeHeldForOperator refuses compute while its home is held as given elsewhere, by this
// process or by its record, and refuses could-not-tell a record it cannot read.
func (r *Runner) homeHeldForOperator(compute string) error {
	if marked, held := r.heldElsewhere(compute); held {
		return errors.Join(heldForOperator(marked), r.markHomeGiven(marked))
	}

	// A NAME NO RECORD CAN HAVE holds no home; the start's own checks answer it.
	if !homeRecordName.MatchString(compute) {
		return nil
	}

	rec, found, err := r.readHomeRecord(compute)

	switch {
	case err != nil:
		return fmt.Errorf("whether %s's home is held for an operator: %w", compute, err)
	case found && rec.Given != "":
		r.rememberHeld(rec)

		return heldForOperator(rec)
	}

	return nil
}

// heldForOperator is the refusal of a compute whose home is held, naming both places its
// key may be and the recovery in its order.
func heldForOperator(rec homeRecord) error {
	return fmt.Errorf("%s's home was given at %s, and its record says %s, so it is held for an operator: with node "+
		"%s (which wrote the record) and the node holding it stopped, an operator revokes it at both, removes its "+
		"record, then starts them", rec.Compute, rec.Given, rec.Where, rec.Node)
}

// rememberHeld holds rec's compute in this process, from a record read whose Given is set,
// so the hold outlives its file.
func (r *Runner) rememberHeld(rec homeRecord) {
	if rec.Given != "" {
		r.givenElsewhere.LoadOrStore(rec.Compute, rec)
	}
}

// heldElsewhere answers the record this process holds compute's home by as given
// elsewhere, and whether it holds it at all: anything it holds is held.
func (r *Runner) heldElsewhere(compute string) (homeRecord, bool) {
	v, ok := r.givenElsewhere.Load(compute)
	if !ok {
		return homeRecord{}, false
	}

	marked, isRecord := v.(homeRecord)
	if !isRecord {
		marked = homeRecord{Compute: compute, Given: "an unknown place"}
	}

	return marked, true
}

// markHomeGiven writes marked, a record whose Given says where its home was given other
// than its Where, over compute's record, or in place of one that is gone.
func (r *Runner) markHomeGiven(marked homeRecord) error {
	compute := marked.Compute

	// THE DIRECTORY MADE OR PROVED, as a record's first write does: a hold whose directory
	// was lost is written into one made again.
	if err := r.holdHomeRecords(); err != nil {
		return fmt.Errorf("mark where %s's home was given: %w", compute, err)
	}

	rec, found, err := r.readHomeRecord(compute)

	unmarked := rec
	unmarked.Given = marked.Given

	switch {
	case err != nil:
		return fmt.Errorf("mark where %s's home was given: %w", compute, err)
	case found && rec == marked:
		// SYNCED AGAIN, since an install whose directory's sync failed left a mark a crash of
		// the host could still lose.
		if err := (durablefile.Installer{}).SyncDirectory(r.homeRecords); err != nil {
			return fmt.Errorf("mark where %s's home was given: %w", compute, err)
		}

		return nil
	case found && (rec.Given != "" || unmarked != marked):
		// ANOTHER RECORD THAN THE ONE HELD, a mark of another place or another home: neither
		// is written over, and both stay held for an operator.
		r.rememberHeld(rec)

		return fmt.Errorf("mark where %s's home was given: its record names %s at %s (given at %q) by node %s, "+
			"not the home held as given at %s, so both are held for an operator", compute, rec.Backend, rec.Where,
			rec.Given, rec.Node, marked.Given)
	case found:
		rec = unmarked
	default:
		rec = marked
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("mark where %s's home was given: %w", compute, err)
	}

	if _, err := (durablefile.Installer{}).Install(r.homeRecords, compute+".json", 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	}); err != nil {
		return fmt.Errorf("mark where %s's home was given: %w", compute, err)
	}

	return nil
}

// forgetHome removes compute's record, once what it names is let go of.
func (r *Runner) forgetHome(compute string) error {
	path, err := r.homeRecordPath(compute)
	if err != nil {
		return err
	}

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("forget %s's home: %w", compute, err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(r.homeRecords); err != nil {
		return fmt.Errorf("forget %s's home: %w", compute, err)
	}

	return nil
}

// repairHeldMarks writes every home this process holds as given elsewhere into its record
// again, whatever its compute's charge, so a hold whose first write failed, or whose
// record was lost, reaches its record once it can, with no command about that compute to
// carry it. Local files alone, and ended with ctx.
func (r *Runner) repairHeldMarks(ctx context.Context) {
	if r.homeRecords == "" {
		return
	}

	// EVERY RECORD MARKED IN THE DIRECTORY IS HELD FIRST, whatever its compute's charge or
	// its writer: a process that restarted has read none of them, and one lost afterwards
	// would otherwise leave nothing to refuse its compute's start or release.
	entries, err := os.ReadDir(r.homeRecords)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		r.log.Warn("could not read the homes' records for those held for an operator", "error", err)
	}

	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}

		compute, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !homeRecordName.MatchString(compute) {
			continue
		}

		rec, found, err := r.readHomeRecord(compute)

		switch {
		case err != nil:
			// REFUSED COULD-NOT-TELL WHILE IT IS THERE, and said here, since a record nobody
			// can read cannot say whether its compute is held.
			r.log.Warn("could not read a home record to tell whether it is held for an operator",
				"compute", compute, "error", err)
		case found:
			r.rememberHeld(rec)
		}
	}

	r.givenElsewhere.Range(func(key, _ any) bool {
		compute, ok := key.(string)
		if !ok {
			return true
		}

		if marked, held := r.heldElsewhere(compute); held {
			if err := r.markHomeGiven(marked); err != nil {
				r.log.Warn("could not write where a home held for an operator was given", "compute", compute,
					"error", err)
			}
		}

		return ctx.Err() == nil
	})
}

// releaseUnchargedHomes lets go of the homes recorded for computes the ledger no longer
// charges this node and whose instance the provider's whole list does not name: a VMM
// that ended by itself, or with its host, is closed by the plane on two observations of
// its absence and never sent a destroy, so its key would otherwise outlive it on a node
// that is still here. A ledger that cannot be read, or a record that cannot be let go of,
// is left for the next sweep.
func (r *Runner) releaseUnchargedHomes(ctx context.Context, instances []*provider.Instance) {
	if r.homeRecords == "" {
		return
	}

	// BOUNDED FROM THE START, the ledger's read included, and ended by a store that does
	// not answer: the sweep runs on the node's loop, and a cluster that does not answer
	// would hold it a timeout for every record. A record whose own release fails is passed
	// over, never the ones after it, which would otherwise wait behind it at every sweep;
	// what is left is asked at the next.
	ctx, cancel := context.WithTimeout(ctx, releaseSweepBudget)
	defer cancel()

	if absent, err := r.homeRecordsAbsent(); absent || err != nil {
		if err != nil {
			r.log.Warn("could not read the homes this node recorded; none is let go of until it can", "error", err)
		}

		return
	}

	entries, err := os.ReadDir(r.homeRecords)

	if err != nil {
		r.log.Warn("could not read the homes this node recorded; none is let go of until it can", "error", err)

		return
	}

	var recorded []string

	for _, e := range entries {
		if compute, ok := strings.CutSuffix(e.Name(), ".json"); ok && !durablefile.IsStagingName(e.Name()) {
			recorded = append(recorded, compute)
		}
	}

	if len(recorded) == 0 {
		return
	}

	charged, err := r.workspaceComputesOrUnknown(ctx)
	if err != nil {
		r.log.Warn("could not tell which workspace computes the ledger charges this node; no home is let go of "+
			"until it can", "error", err)

		return
	}

	listed := make(map[string]bool, len(instances))
	for _, inst := range instances {
		listed[inst.Name] = true
	}

	// FROM A PLACE OF ITS OWN EACH PASS, so a record that is never let go of is not first
	// at every sweep, ahead of the ones after it.
	if start, err := rand.Int(rand.Reader, big.NewInt(int64(len(recorded)))); err == nil {
		recorded = append(recorded[start.Int64():], recorded[:start.Int64()]...)
	}

	failures := 0

	for _, compute := range recorded {
		if ctx.Err() != nil {
			return
		}

		if _, ok := charged[compute]; ok {
			continue
		}

		name, err := instanceOf(compute)
		if err != nil || listed[name] {
			continue
		}

		rec, found, err := r.readHomeRecord(compute)

		switch {
		case err != nil:
			r.log.Warn("could not read the home record of a compute the ledger no longer charges; its key is let "+
				"go of only once it can be", "compute", compute, "error", err)

			continue
		case !found:
			continue
		case rec.Node != r.node:
			// ANOTHER NODE'S RECORD is that node's to reconcile, or an operator's; a mark in it
			// is held here too.
			r.rememberHeld(rec)
			r.log.Warn("a home record here was written by another node; it is let go of only by that node, "+
				"which gave its key, or by an operator", "compute", compute, "node", rec.Node)

			continue
		}

		// A HOME HELD FOR AN OPERATOR is passed over, and counts as no failure: it is let go of
		// by no sweep, and would otherwise stop every sweep that met three.
		if _, held := r.heldElsewhere(compute); held || rec.Given != "" {
			r.rememberHeld(rec)

			continue
		}

		if err := r.releaseHome(ctx, compute, nil); err != nil {
			r.log.Warn("could not let go of the home of a compute the ledger no longer charges; asked again at the "+
				"next sweep", "compute", compute, "error", err)

			failures++

			if errors.Is(err, errStoreUnknown) || ctx.Err() != nil || failures >= releaseSweepFailures {
				return
			}

			continue
		}

		r.log.Info("let go of the home of a compute whose VMM ended without a destroy", "compute", compute)
	}
}

// releaseHome lets go of what compute was given to a home: what this node's record
// names, or, with no record, hint's on a backend this node has (idempotent, for a
// record lost with its directory or the directory made again). nil only on proof it is let go of or never given:
// a record whose backend this node no longer has, or whose backend is now elsewhere,
// is could-not-tell.
func (r *Runner) releaseHome(ctx context.Context, compute string, hint *agentauth.HomeRequest) error {
	// A HOME THIS PROCESS SAW GIVEN ELSEWHERE is let go of by nothing, whatever its record
	// says or whether it is there, and its record is written so again.
	if marked, held := r.heldElsewhere(compute); held {
		return errors.Join(fmt.Errorf("detach %s's home: %w", compute, heldForOperator(marked)),
			r.markHomeGiven(marked))
	}

	rec, found, err := r.readHomeRecord(compute)
	if err != nil {
		return fmt.Errorf("detach %s's home: %w", compute, err)
	}

	if !found {
		if hint == nil {
			return nil
		}

		// NO RECORD IS NOT PROOF NOTHING WAS GIVEN: a directory there now may have been made
		// again since the key was, so the hint is asked whenever there is no record. Its revoke
		// is idempotent, and one asked again after the record was let go of costs only a wait
		// on the store.
		a, ok := r.homes[hint.Backend]
		if !ok || a == nil {
			// NO RECORD AND NO SUCH BACKEND: this node never gave the compute a home there.
			return nil
		}

		if err := a.Detach(ctx, compute, *hint); err != nil {
			return fmt.Errorf("detach %s's home: %w", compute, err)
		}

		return nil
	}

	// ANOTHER NODE'S RECORD IS NOT THIS ONE'S TO LET GO OF: whatever this node proved of its
	// own VMM says nothing of the one the writer gave a key to.
	if rec.Node != r.node {
		r.rememberHeld(rec)

		return fmt.Errorf("detach %s's home: its record was written by node %s, not this one, so whether its key "+
			"may go cannot be told here", compute, rec.Node)
	}

	if rec.Given != "" {
		r.rememberHeld(rec)

		return fmt.Errorf("detach %s's home: %w", compute, heldForOperator(rec))
	}

	// A HOME WHOSE KEY THE CONTROL PLANE REVOKES HOLDS NOTHING ON THIS NODE (#1157, #1214):
	// its guest held the only copy, so its record is let go of with or without the backend
	// configured now, and a node whose node.ceph.homes was removed never strands it.
	if rec.Where == HomeGivenByControlPlane {
		return r.forgetHome(compute)
	}

	a, err := r.homeAttacher(rec.request())
	if err != nil {
		return fmt.Errorf("detach %s's home, which it was given on %s: %w", compute, rec.Backend, err)
	}

	where, err := a.Where(ctx)
	if err != nil {
		return fmt.Errorf("detach %s's home: %w: %w", compute, errStoreUnknown, err)
	}

	if where != rec.Where {
		return fmt.Errorf("detach %s's home: it was given on %s and this node's homes are on %s now, so whether "+
			"its key is revoked cannot be told here", compute, rec.Where, where)
	}

	if err := a.Detach(ctx, compute, rec.request()); err != nil {
		return fmt.Errorf("detach %s's home: %w", compute, err)
	}

	// STILL THE SAME STORE AFTERWARDS: one whose configuration moved to another cluster
	// while the revoke ran proved its absence somewhere the key may never have been.
	after, err := a.Where(ctx)
	if err != nil {
		return fmt.Errorf("detach %s's home: after its revoke, %w, so the record is kept: %w", compute, errStoreUnknown,
			err)
	}

	if after != rec.Where {
		return fmt.Errorf("detach %s's home: this node's homes moved to %s while it was revoked, so the record is kept",
			compute, after)
	}

	return r.forgetHome(compute)
}
