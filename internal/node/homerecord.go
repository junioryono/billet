package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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
	Backend string `json:"backend"`
	Org     int64  `json:"org"`
	User    int64  `json:"user"`
	// Where is the attacher's own account of where its homes are (HomeAttacher.Where).
	Where string `json:"where"`
}

// request is the home the record names.
func (h homeRecord) request() agentauth.HomeRequest {
	return agentauth.HomeRequest{Backend: h.Backend, Owner: agentauth.Owner{Org: h.Org, User: h.User}}
}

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

	want := homeRecord{Compute: compute, Backend: req.Backend, Org: req.Owner.Org, User: req.Owner.User, Where: where}

	if err := r.holdHomeRecords(); err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	have, found, err := r.readHomeRecord(compute)

	switch {
	case err != nil:
		return fmt.Errorf("record %s's home: %w", compute, err)
	case found && have == want:
		return nil
	case found:
		return fmt.Errorf("record %s's home: it was given a home on %s for %d/%d at %s, and is asked for one on %s for "+
			"%d/%d at %s; what the first gave is let go of before another is given", compute, have.Backend, have.Org,
			have.User, have.Where, want.Backend, want.Org, want.User, want.Where)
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

	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", r.homeRecords)
	}

	return os.Chmod(r.homeRecords, 0o700)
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

	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, os.ErrNotExist) {
		return homeRecord{}, false, nil
	}

	if err != nil {
		return homeRecord{}, false, fmt.Errorf("read %s's home record: %w", compute, err)
	}
	defer f.Close()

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

	entries, err := os.ReadDir(r.homeRecords)
	if errors.Is(err, os.ErrNotExist) {
		return
	}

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

	charged, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell which workspace computes the ledger charges this node; no home is let go of "+
			"until it can", "error", err)

		return
	}

	listed := make(map[string]bool, len(instances))
	for _, inst := range instances {
		listed[inst.Name] = true
	}

	for _, compute := range recorded {
		if _, ok := charged[compute]; ok {
			continue
		}

		name, err := instanceOf(compute)
		if err != nil || listed[name] {
			continue
		}

		if err := r.releaseHome(ctx, compute, nil); err != nil {
			r.log.Warn("could not let go of the home of a compute the ledger no longer charges; asked again at "+
				"the next sweep", "compute", compute, "error", err)

			continue
		}

		r.log.Info("let go of the home of a compute whose VMM ended without a destroy", "compute", compute)
	}
}

// releaseHome lets go of what compute was given to a home: what this node's record
// names, or, with no record, hint's on a backend this node has (idempotent, for a
// record lost with its directory). nil only on proof it is let go of or never given:
// a record whose backend this node no longer has, or whose backend is now elsewhere,
// is could-not-tell.
func (r *Runner) releaseHome(ctx context.Context, compute string, hint *agentauth.HomeRequest) error {
	rec, found, err := r.readHomeRecord(compute)
	if err != nil {
		return fmt.Errorf("detach %s's home: %w", compute, err)
	}

	if !found {
		if hint == nil {
			return nil
		}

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

	a, err := r.homeAttacher(rec.request())
	if err != nil {
		return fmt.Errorf("detach %s's home, which it was given on %s: %w", compute, rec.Backend, err)
	}

	where, err := a.Where(ctx)
	if err != nil {
		return fmt.Errorf("detach %s's home: where this node's homes are could not be told: %w", compute, err)
	}

	if where != rec.Where {
		return fmt.Errorf("detach %s's home: it was given on %s and this node's homes are on %s now, so whether "+
			"its key is revoked cannot be told here", compute, rec.Where, where)
	}

	if err := a.Detach(ctx, compute, rec.request()); err != nil {
		return fmt.Errorf("detach %s's home: %w", compute, err)
	}

	return r.forgetHome(compute)
}
