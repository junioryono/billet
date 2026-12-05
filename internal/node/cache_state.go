package node

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
	storecontract "github.com/junioryono/billet/internal/store"
)

const (
	cacheSessionDirectory = "cache-sessions"
	// cacheSessionRecordLimit bounds one custody record read outside the node.
	cacheSessionRecordLimit = 16 << 20
)

// errSessionFinished is what a write to a session's record gets once cleanup
// has removed it: the compute is gone, and a record written now would load on
// the next start as a session for compute that does not exist.
var errSessionFinished = errors.New("node: the cache session has finished and writes no record")

// validateSessionLease checks the lease a session claims to run under.
//
// THE LEASE MUST NAME THIS INSTANCE. Instances are named after their lease
// (provider.InstanceName), so a record whose lease does not produce its own
// instance name attributes what this guest saw to some other job; a record
// from before the session carried a lease names none and carries epoch zero.
// A fresh lease's epoch IS zero, so the epoch is checked for sign, not for
// being positive.
func validateSessionLease(instance, leaseID string, epoch int64) error {
	if leaseID == "" {
		if epoch != 0 {
			return fmt.Errorf("node: cache session for %s carries epoch %d with no lease", instance, epoch)
		}

		return nil
	}

	if provider.InstanceName(leaseID) != instance {
		return fmt.Errorf("node: cache session for %s claims lease %q, which names a different instance",
			instance, leaseID)
	}

	if epoch < 0 {
		return fmt.Errorf("node: cache session for %s carries a negative epoch %d", instance, epoch)
	}

	return nil
}

type durableCacheSession struct {
	Token       string                                `json:"token"`
	PathID      string                                `json:"path_id,omitempty"`
	Instance    string                                `json:"instance"`
	Trust       provider.TrustClass                   `json:"trust"`
	Owner       string                                `json:"owner,omitempty"`
	Repository  string                                `json:"repository,omitempty"`
	WorkflowRef string                                `json:"workflow_ref,omitempty"`
	Intercept   bool                                  `json:"intercept,omitempty"`
	Cache       *config.CacheSpec                     `json:"cache,omitempty"`
	LeaseID     string                                `json:"lease_id,omitempty"`
	Epoch       int64                                 `json:"epoch,omitempty"`
	Observed    cacheObserved                         `json:"observed"`
	Closed      bool                                  `json:"closed"`
	Slots       [provider.MaxVolumes]*cacheAttachment `json:"slots"`
	Actions     map[string]*actionsArchive            `json:"actions,omitempty"`
	Hosts       map[config.CacheKind]*hostVolume      `json:"hosts,omitempty"`
	Receipts    map[string]*actionsReceipt            `json:"actions_receipts,omitempty"`
	// Late is every volume the store came back with after its job stopped waiting.
	Late []storecontract.Volume `json:"late,omitempty"`
	// Candidates are the candidates the session holds for its cleanup to give back.
	Candidates []*heldCandidate `json:"candidates,omitempty"`
}

// CacheSessionRecords is the raw text of every cache custody record a node
// keeps, read without loading a session.
type CacheSessionRecords struct {
	bodies [][]byte
}

// Mentions reports whether any record contains name anywhere, so a name a
// record carries in a field this reader does not know about still counts.
func (r CacheSessionRecords) Mentions(name string) bool {
	if name == "" {
		return true
	}

	for _, body := range r.bodies {
		if bytes.Contains(body, []byte(name)) {
			return true
		}
	}

	return false
}

// ReadCacheSessionRecords reads the custody records under a node's state
// directory, staged ones included, for a process other than the node. A
// directory that does not exist wraps fs.ErrNotExist; an entry that cannot be
// read as a regular file is an error, never an empty record.
//
// NO ERROR NAMES A RECORD'S FILE, because an installed record is named by its
// session's bearer; a record is identified by its place in the listing.
func ReadCacheSessionRecords(stateDir string) (CacheSessionRecords, error) {
	directory := filepath.Join(stateDir, cacheSessionDirectory)

	entries, err := os.ReadDir(directory)
	if err != nil {
		return CacheSessionRecords{}, fmt.Errorf("node: read cache custody directory %s: %w",
			directory, err)
	}

	var records CacheSessionRecords
	for i, entry := range entries {
		if entry.IsDir() {
			return CacheSessionRecords{}, fmt.Errorf("node: cache custody entry %d of %d is a directory",
				i+1, len(entries))
		}

		body, err := regularfile.ReadFile(filepath.Join(directory, entry.Name()), cacheSessionRecordLimit,
			regularfile.Options{NoFollow: true})
		// A record that went between the listing and the open was renamed over
		// or removed with its finished session.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return CacheSessionRecords{}, fmt.Errorf("node: read cache custody entry %d of %d: %w",
				i+1, len(entries), withoutPath(err))
		}
		// AN INSTALLED RECORD MUST BE WHOLE, because one that is not may have lost
		// the name it held; the node installed it by rename, so a torn one is
		// damage. A staged one may be partial and only adds names.
		if strings.HasSuffix(entry.Name(), ".json") && !json.Valid(body) {
			return CacheSessionRecords{}, fmt.Errorf("node: cache custody entry %d of %d is not valid json",
				i+1, len(entries))
		}

		records.bodies = append(records.bodies, body)
	}

	return records, nil
}

// withoutPath is a path error's cause without the path.
func withoutPath(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}

	return errors.New("the record could not be read")
}

func (s *CacheService) loadSessions() error {
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return fmt.Errorf("node: create cache custody directory: %w", err)
	}

	entries, err := os.ReadDir(s.stateDir)
	if err != nil {
		return fmt.Errorf("node: read cache custody directory: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		body, err := os.ReadFile(filepath.Join(s.stateDir, entry.Name()))
		if err != nil {
			return fmt.Errorf("node: read cache custody %s: %w", entry.Name(), err)
		}
		var record durableCacheSession
		if err := json.Unmarshal(body, &record); err != nil {
			return fmt.Errorf("node: cache custody %s is not valid json: %w", entry.Name(), err)
		}
		if err := record.valid(entry.Name()); err != nil {
			return err
		}
		if s.tokenExists(record.Token) {
			return fmt.Errorf("node: duplicate cache custody capability in %s", entry.Name())
		}
		if _, duplicate := s.byInstance[record.Instance]; duplicate {
			return fmt.Errorf("node: duplicate cache custody for instance %s", record.Instance)
		}

		session := &cacheSession{
			token: record.Token, instance: record.Instance, trust: record.Trust,
			owner: record.Owner, repository: record.Repository, workflowRef: record.WorkflowRef,
			intercept: record.Intercept, cache: record.Cache,
			leaseID: record.LeaseID, epoch: record.Epoch,
			observed:  record.Observed,
			recovered: true,
			closed:    record.Closed, slots: record.Slots, admit: make(chan struct{}, 1),
			actions:    record.Actions,
			receipts:   record.Receipts,
			hosts:      record.Hosts,
			late:       record.Late,
			candidates: record.Candidates,
			casAdmit:   make(chan struct{}, casConcurrency),
			gitAdmit:   make(chan struct{}, gitSessionWork),
			gitFetch:   make(chan struct{}, 1),
			pathID:     record.PathID,
		}
		if session.pathID == "" {
			session.pathID = record.Token
		}
		if session.hosts == nil {
			session.hosts = make(map[config.CacheKind]*hostVolume)
		}
		session.closing.Store(record.Closed)
		if session.actions == nil {
			session.actions = make(map[string]*actionsArchive)
		}
		if session.receipts == nil {
			session.receipts = make(map[string]*actionsReceipt)
		}
		s.byToken[record.Token] = session
		s.byInstance[record.Instance] = record.Token
	}

	return nil
}

func (r durableCacheSession) valid(filename string) error {
	raw, err := hex.DecodeString(r.Token)
	if err != nil || len(raw) != 32 || filename != r.Token+".json" {
		return fmt.Errorf("node: cache custody file %s has an invalid token identity", filename)
	}
	if strings.TrimSpace(r.Instance) == "" {
		return fmt.Errorf("node: cache custody file %s names no instance", filename)
	}
	if r.Trust != provider.TrustTrusted && r.Trust != provider.TrustUntrusted {
		return fmt.Errorf("node: cache custody file %s has unknown trust %q", filename, r.Trust)
	}
	if err := validateSessionLease(r.Instance, r.LeaseID, r.Epoch); err != nil {
		return fmt.Errorf("node: cache custody file %s: %w", filename, err)
	}
	if err := validateSessionCache(r.Cache); err != nil {
		return fmt.Errorf("node: cache custody file %s: %w", filename, err)
	}
	if r.Intercept && !defaultBranchScope(r.Cache) {
		if err := validateActionsScope(CacheSessionScope{
			Trust: r.Trust, Intercept: true, Owner: r.Owner, Repository: r.Repository,
			WorkflowRef: r.WorkflowRef,
		}); err != nil {
			return fmt.Errorf("node: cache custody file %s has invalid interception scope: %w", filename, err)
		}
	}
	for id, archive := range r.Actions {
		if archive == nil || archive.ID != id || archive.valid() != nil {
			return fmt.Errorf("node: cache custody file %s has an invalid Actions archive %q",
				filename, id)
		}
	}
	for i, held := range r.Candidates {
		if held == nil || strings.TrimSpace(held.Key) == "" {
			return fmt.Errorf("node: cache custody file %s holds an invalid cache candidate %d", filename, i)
		}
	}
	for id, receipt := range r.Receipts {
		if receipt == nil || receipt.ID != id || receipt.valid() != nil {
			return fmt.Errorf("node: cache custody file %s has an invalid Actions receipt %q",
				filename, id)
		}
	}

	return nil
}

// persistSession is called while session.mu is held.
//
// A FINISHED SESSION WRITES NOTHING, whoever asks. Cleanup removes the record
// and the indexes together, and a handler that was still running -- a late
// finalize against a receipt cleanup does not clear -- would otherwise put the
// record back as an orphan. Refusing here, at the one place every write goes
// through, is what makes that impossible rather than merely guarded.
func (s *CacheService) persistSession(session *cacheSession) error {
	if session.finished {
		return errSessionFinished
	}
	// A failure observeActions could not write goes down with any other write of
	// the record, a renewal's included, and is reported when the session next
	// reports.
	absorbActionsFailure(session)

	record := durableCacheSession{
		Token: session.token, PathID: session.pathID, Instance: session.instance, Trust: session.trust,
		Owner: session.owner, Repository: session.repository, WorkflowRef: session.workflowRef,
		Intercept: session.intercept, Cache: session.cache,
		LeaseID: session.leaseID, Epoch: session.epoch,
		Observed: session.observed,
		Closed:   session.closed, Slots: session.slots, Actions: session.actions,
		Receipts: session.receipts, Hosts: session.hosts, Late: session.late, Candidates: session.candidates,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("node: encode cache custody for %s: %w", session.instance, err)
	}

	temporary, err := os.CreateTemp(s.stateDir, ".session-")
	if err != nil {
		return fmt.Errorf("node: stage cache custody for %s: %w", session.instance, err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	workErr := errors.Join(temporary.Chmod(0o600), writeAndSync(temporary, encoded), temporary.Close())
	if workErr != nil {
		return fmt.Errorf("node: write cache custody for %s: %w", session.instance, workErr)
	}

	target := filepath.Join(s.stateDir, session.token+".json")
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("node: install cache custody for %s: %w", session.instance, err)
	}

	return s.syncDir(s.stateDir)
}

func writeAndSync(file *os.File, body []byte) error {
	if _, err := file.Write(body); err != nil {
		return err
	}

	return file.Sync()
}

func (s *CacheService) removeSession(session *cacheSession) error {
	path := filepath.Join(s.stateDir, session.token+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("node: remove cache custody for %s: %w", session.instance, err)
	}

	return syncDirectory(s.stateDir)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("node: open cache custody directory: %w", err)
	}
	defer directory.Close()

	if err := directory.Sync(); err != nil {
		return fmt.Errorf("node: sync cache custody directory: %w", err)
	}

	return nil
}
