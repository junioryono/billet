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

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/durablefile"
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

// recordHome writes down, durably, what compute is about to be given.
func (r *Runner) recordHome(compute string, req agentauth.HomeRequest, where string) error {
	path, err := r.homeRecordPath(compute)
	if err != nil {
		return err
	}

	raw, err := json.Marshal(homeRecord{Backend: req.Backend, Org: req.Owner.Org, User: req.Owner.User, Where: where})
	if err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	inst := durablefile.Installer{}
	if err := inst.MkdirAll(r.homeRecords, 0o700); err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
	}

	if _, err := inst.Install(r.homeRecords, filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	}); err != nil {
		return fmt.Errorf("record %s's home: %w", compute, err)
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

	if err := dec.Decode(&rec); err != nil || rec.request().Validate() != nil {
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

	if where := a.Where(); where != rec.Where {
		return fmt.Errorf("detach %s's home: it was given on %s and this node's homes are on %s now, so whether "+
			"its key is revoked cannot be told here", compute, rec.Where, where)
	}

	if err := a.Detach(ctx, compute, rec.request()); err != nil {
		return fmt.Errorf("detach %s's home: %w", compute, err)
	}

	return r.forgetHome(compute)
}
