package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// Workspace secrets' outside sources (#1008, ADR-043): a scope's token for a service
// that holds values billet syncs one way, so far 1Password through a service account.
// The token is sealed by internal/app under the scope's data key before any
// transaction here, as a value is; this file records it, keeps a declaration from
// naming another scope's source, and records a sync whole or not at all.

var (
	// ErrSourceNotFound is no standing source by that id.
	ErrSourceNotFound = errors.New("alloc: workspace secret source not found")
	// ErrSourceMoved is a source or its declarations changed while a sync read
	// them, or its token while one was sealed: nothing was written, and the caller
	// reads again.
	ErrSourceMoved = errors.New("alloc: the workspace secret source changed while it was read; read it again")
)

// SourceKind is what kind of service a source reads, closed in Go.
type SourceKind string

// SourceOnePassword is 1Password, read through a service account's token.
const SourceOnePassword SourceKind = "onepassword"

// SourceSyncState is how a source's last sync ended.
type SourceSyncState string

// The sync states, closed in Go.
const (
	// SourceNeverSynced has had no sync.
	SourceNeverSynced SourceSyncState = "never"
	// SourceSynced read every value its declarations reference.
	SourceSynced SourceSyncState = "current"
	// SourceStale could not: every last good value is kept, and stale.
	SourceStale SourceSyncState = "stale"
)

// The bounds of a source: its name, its sealed token, and how many standing
// declarations may name it, each of which one sync reads and records in one
// transaction.
const (
	maxSourceName         = 64
	MaxSourceDeclarations = 256
	maxSealedToken        = 16 << 10
)

// SyncFailure is why a sync could not read every value, closed in Go: what the
// ledger keeps as a reason is billet's own words for it, never a word the source or
// its CLI wrote, so nothing a caller passes can carry a value into the audit.
type SyncFailure string

// The reasons a sync fails.
const (
	// SyncTokenUnopened is a token that does not open, or is under a data key its
	// scope no longer has.
	SyncTokenUnopened SyncFailure = "token"
	// SyncBadReference is a reference that is not one its source's kind reads.
	SyncBadReference SyncFailure = "reference"
	// SyncUnread is a read the source's CLI did not answer with a value.
	SyncUnread SyncFailure = "unread"
	// SyncTooLarge is a value past the bound billet reads.
	SyncTooLarge SyncFailure = "too-large"
	// SyncNotTargets is a value its declaration's target does not hold.
	SyncNotTargets SyncFailure = "target"
	// SyncHoldsToken is a value that holds its source's own token, which would deliver
	// the bearer that reads the vault into every workspace receiving the secret.
	SyncHoldsToken SyncFailure = "holds-token"
)

// FailedSync is a sync that could not read every value: the revision of the source
// it read, why, and which declaration, when one did.
type FailedSync struct {
	SourceID string
	Revision int64
	Failure  SyncFailure
	SecretID string
	// DataKeyID is the data key the token opened under, for every failure but
	// SyncTokenUnopened: a failure read with a token whose key was shredded since is
	// not recorded, as a whole sync is not.
	DataKeyID string
}

// words is a failure's reason as the ledger keeps it.
func (f FailedSync) words() (string, error) {
	if f.SecretID != "" && checkHexID(f.SecretID) != nil {
		return "", fmt.Errorf("%w: a sync's failure names a declaration by its id", ErrSecretRefused)
	}

	of := ""
	if f.SecretID != "" {
		of = " (secret " + f.SecretID + ")"
	}

	// EVERY REASON BUT THE TOKEN'S IS ONE DECLARATION'S, which the writing
	// transaction holds to a standing one of the source's.
	if (f.Failure == SyncTokenUnopened) != (f.SecretID == "") {
		return "", fmt.Errorf("%w: a failure names the declaration it was reading, and a token's names none",
			ErrSecretRefused)
	}

	switch f.Failure {
	case SyncTokenUnopened:

		return "the source's token does not open under its scope's data key", nil
	case SyncBadReference:
		return "a reference is not one its source reads" + of, nil
	case SyncUnread:
		return "the source's CLI read no value" + of, nil
	case SyncTooLarge:
		return "a value is past the bound billet reads" + of, nil
	case SyncNotTargets:
		return "a value is not one its target holds" + of, nil
	case SyncHoldsToken:
		return "a value holds its source's own token" + of, nil
	}

	// NOTHING A CALLER WROTE IS QUOTED: an unknown reason could carry anything.
	return "", fmt.Errorf("%w: that is not a reason billet records for a sync", ErrSecretRefused)
}

// WorkspaceSecretSource is a source as the ledger holds it, without its token.
type WorkspaceSecretSource struct {
	ID           string
	Scope        workspacesecret.Scope
	Kind         SourceKind
	Name         string
	TokenVersion int64
	// Revision is what a sync is recorded against: every change of the token, of
	// the declarations naming the source and of a recorded outcome takes it further.
	Revision   int64
	SyncState  SourceSyncState
	SyncReason string
	SyncedAt   string
	CreatedBy  string
	CreatedAt  string
	RemovedBy  string
	RemovedAt  string
}

// SealedSourceToken is a source's token sealed under its scope's data key, by
// internal/app before the transaction that records it, bound to the source's id and
// its token's version.
type SealedSourceToken struct {
	SourceID     string
	Scope        workspacesecret.Scope
	PriorVersion int64
	Version      int64
	DataKeyID    string
	Sealed       string
}

// RegisterSourceRequest registers a source with its token, sealed for the id the
// caller chose before sealing it.
type RegisterSourceRequest struct {
	Kind  SourceKind
	Name  string
	Token SealedSourceToken
	By    string
}

// SourceName reports whether name is a source's name: lowercase letters, digits and
// hyphens, starting with a letter or a digit, at most 64 bytes.
func SourceName(name string) bool {
	if name == "" || len(name) > maxSourceName || name[0] == '-' {
		return false
	}

	for _, c := range []byte(name) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return true
}

// CheckSourceScope refuses a scope a source may not be registered at: one that names
// no one, or an organisation's, whose admin nothing the workspaces App holds proves.
func CheckSourceScope(scope workspacesecret.Scope) error {
	return sourceScope(scope)
}

func sourceScope(scope workspacesecret.Scope) error {
	if err := scope.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrSecretRefused, err)
	}

	if scope.Kind != workspacesecret.ScopeOwner && scope.Kind != workspacesecret.ScopeRepository {
		return fmt.Errorf("%w: a source is an owner's or a repository's, never %s's", ErrSecretRefused, scope.Kind)
	}

	return nil
}

// checkSealedToken holds a sealed token to its shape: the next version of a source
// with an id, sealed under a data key, at an owner's or a repository's scope.
func checkSealedToken(t SealedSourceToken) error {
	if err := sourceScope(t.Scope); err != nil {
		return err
	}

	switch {
	case checkHexID(t.SourceID) != nil:
		return fmt.Errorf("%w: a source's id is 32 lowercase hexadecimal digits", ErrSecretRefused)
	case t.Version != t.PriorVersion+1 || t.PriorVersion < 0:
		return fmt.Errorf("%w: a token is its source's next version", ErrSecretRefused)
	case t.Sealed == "" || len(t.Sealed) > maxSealedToken || checkHexID(t.DataKeyID) != nil:
		return fmt.Errorf("%w: a token is sealed under a data key", ErrSecretRefused)
	}

	return nil
}

// dataKeyIsTx refuses a value or a token sealed under a data key that is no longer
// its scope's: one shredded or replaced since would leave something nothing opens.
func dataKeyIsTx(ctx context.Context, q state.ReadOps, scope workspacesecret.Scope, id string) error {
	dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{
		Domain: sealingDomainWorkspaceSecrets, Owner: scope.SealingOwner(),
	})

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s has no data key any more", ErrSecretValueMoved, scope)
	case err != nil:
		return fmt.Errorf("alloc: read %s's data key: %w", scope, err)
	case dk.ID != id:
		return fmt.Errorf("%w: %s's data key is %s, and it was sealed under %s", ErrSecretValueMoved, scope, dk.ID, id)
	}

	return nil
}

// RegisterSource records a source and its sealed token, once by name at its scope,
// only while the scope's data key is still the one the token was sealed under.
func (a *Allocator) RegisterSource(ctx context.Context, req RegisterSourceRequest) (WorkspaceSecretSource, error) {
	switch {
	case req.Kind != SourceOnePassword:
		return WorkspaceSecretSource{}, fmt.Errorf("%w: %q is not a kind of source", ErrSecretRefused, req.Kind)
	case !SourceName(req.Name):
		return WorkspaceSecretSource{}, fmt.Errorf("%w: a source's name is lowercase letters, digits and hyphens, "+
			"at most %d bytes", ErrSecretRefused, maxSourceName)
	case strings.TrimSpace(req.By) == "":
		return WorkspaceSecretSource{}, fmt.Errorf("%w: a source names who registered it", ErrSecretRefused)
	case req.Token.PriorVersion != 0:
		return WorkspaceSecretSource{}, fmt.Errorf("%w: a new source's token is its first", ErrSecretRefused)
	}

	if err := checkSealedToken(req.Token); err != nil {
		return WorkspaceSecretSource{}, err
	}

	t := req.Token

	var out WorkspaceSecretSource

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		existing, err := q.FindWorkspaceSecretSource(ctx, ledgerdb.FindWorkspaceSecretSourceParams{
			ScopeKind: string(t.Scope.Kind), ScopeID: t.Scope.ID(), Name: req.Name,
		})

		switch {
		case err == nil:
			return fmt.Errorf("%w: a source named %s is already registered at %s (source %s)", ErrSecretRefused,
				req.Name, t.Scope, existing)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: look for source %s at %s: %w", req.Name, t.Scope, err)
		}

		if err := dataKeyIsTx(ctx, q, t.Scope, t.DataKeyID); err != nil {
			return err
		}

		if err := q.InsertWorkspaceSecretSource(ctx, ledgerdb.InsertWorkspaceSecretSourceParams{
			ID: t.SourceID, ScopeKind: string(t.Scope.Kind), ScopeID: t.Scope.ID(), Kind: string(req.Kind),
			Name: req.Name, DataKeyID: t.DataKeyID, SealedToken: t.Sealed, CreatedBy: req.By, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record source %s: %w", req.Name, err)
		}

		if err := a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventSource, Scope: t.Scope, Name: req.Name,
			Actor: req.By, Detail: fmt.Sprintf("registered %s source %s", req.Kind, t.SourceID)}); err != nil {
			return err
		}

		out, err = readSourceRow(ctx, q, t.SourceID)

		return err
	})
	if err != nil {
		return WorkspaceSecretSource{}, err
	}

	return out, nil
}

// ReplaceSourceToken records a standing source's next token, only while the source
// is still at the version the token was sealed against and its scope's data key the
// one it was sealed under: ErrSourceMoved otherwise, with nothing written.
func (a *Allocator) ReplaceSourceToken(ctx context.Context, t SealedSourceToken, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a token names who replaced it", ErrSecretRefused)
	}

	if err := checkSealedToken(t); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readStandingSourceTx(ctx, q, t.SourceID)
		if err != nil {
			return err
		}

		if s.Scope != t.Scope {
			return fmt.Errorf("%w: the token was sealed for %s, and source %s is %s's", ErrSecretRefused, t.Scope,
				s.Name, s.Scope)
		}

		if err := dataKeyIsTx(ctx, q, s.Scope, t.DataKeyID); err != nil {
			return err
		}

		rows, err := q.SetWorkspaceSecretSourceToken(ctx, ledgerdb.SetWorkspaceSecretSourceTokenParams{
			ID: s.ID, PriorVersion: t.PriorVersion, TokenVersion: t.Version, DataKeyID: t.DataKeyID,
			SealedToken: t.Sealed,
		})
		if err != nil {
			return fmt.Errorf("alloc: record source %s's token: %w", s.Name, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: source %s's token is at version %d, and the new one was sealed against %d",
				ErrSourceMoved, s.Name, s.TokenVersion, t.PriorVersion)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventSource, Scope: s.Scope, Name: s.Name,
			Actor: by, Detail: fmt.Sprintf("replaced source %s's token, version %d", s.ID, t.Version)})
	})
}

// RemoveSource removes a source and erases its sealed token from the ledger: an
// explicit act, refused while any standing declaration names the source.
func (a *Allocator) RemoveSource(ctx context.Context, id, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a removal names who made it", ErrSecretRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readStandingSourceTx(ctx, q, id)
		if err != nil {
			return err
		}

		n, err := q.CountSourceDeclarations(ctx, s.ID)
		if err != nil {
			return fmt.Errorf("alloc: count source %s's declarations: %w", s.Name, err)
		}

		if n > 0 {
			return fmt.Errorf("%w: %d declarations name source %s; remove them first", ErrSecretRefused, n, s.Name)
		}

		rows, err := q.RemoveWorkspaceSecretSource(ctx, ledgerdb.RemoveWorkspaceSecretSourceParams{
			ID: s.ID, RemovedBy: by, RemovedAt: ts(a.now()),
		})
		if err != nil {
			return fmt.Errorf("alloc: remove source %s: %w", s.Name, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: %s", ErrSourceNotFound, id)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventSource, Scope: s.Scope, Name: s.Name,
			Actor: by, Detail: "removed source " + s.ID})
	})
}

// WorkspaceSecretSource is one source by its id, removed or not, without its token.
func (a *Allocator) WorkspaceSecretSource(ctx context.Context, id string) (WorkspaceSecretSource, error) {
	var out WorkspaceSecretSource

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		out, err = readSourceRow(ctx, state.ReadQueries(tx), id)

		return err
	})

	return out, err
}

// ListWorkspaceSecretSources is the standing sources at scope, or at every scope
// when scope is nil, without their tokens, at most limit of them.
func (a *Allocator) ListWorkspaceSecretSources(ctx context.Context, scope *workspacesecret.Scope, limit int) (
	[]WorkspaceSecretSource, error,
) {
	params := ledgerdb.ListWorkspaceSecretSourcesParams{MaxRows: int64(max(limit, 1))}
	if scope != nil {
		// A SCOPE THAT NAMES NO ONE IS REFUSED, never read as every scope.
		if err := scope.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSecretRefused, err)
		}

		params.ScopeKind, params.ScopeID = string(scope.Kind), scope.ID()
	}

	var out []WorkspaceSecretSource

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListWorkspaceSecretSources(ctx, params)
		if err != nil {
			return fmt.Errorf("alloc: list the workspace secret sources: %w", err)
		}

		for i := range rows {
			r := &rows[i]

			s, err := sourceFrom(ledgerdb.WorkspaceSecretSource{
				ID: r.ID, ScopeKind: r.ScopeKind, ScopeID: r.ScopeID, Kind: r.Kind, Name: r.Name,
				TokenVersion: r.TokenVersion, Revision: r.Revision, SyncState: r.SyncState, SyncReason: r.SyncReason,
				SyncedAt: r.SyncedAt, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt,
			})
			if err != nil {
				return err
			}

			out = append(out, s)
		}

		return nil
	})

	return out, err
}

// SourceDeclaration is one standing declaration a source's sync reads for: its
// reference, and the version and data key of the value it holds now, without the
// value (SealedSecretValue reads that, one at a time).
type SourceDeclaration struct {
	SecretID   string
	Scope      workspacesecret.Scope
	Target     workspacesecret.TargetKind
	Name       string
	Reference  string
	Version    int64
	DataKeyID  string
	ValueState SecretValueState
}

// SourceSnapshot is what a sync begins from, read in one snapshot: the standing
// source with its sealed token, and every standing declaration naming it.
type SourceSnapshot struct {
	Source       WorkspaceSecretSource
	Token        SealedSourceToken
	Declarations []SourceDeclaration
}

// ReadSourceForSync reads a standing source, its sealed token and its declarations
// to sync from, without their values.
func (a *Allocator) ReadSourceForSync(ctx context.Context, id string) (SourceSnapshot, error) {
	var out SourceSnapshot

	// A READ, which on PostgreSQL sees each statement at its own moment: the source is
	// read again after its declarations, and a revision that moved between the two
	// refuses the snapshot, since every change of the token or of a declaration naming
	// the source moves it. A vault is never read with a token and references that did
	// not stand together. RecordSync reads them again inside its write as well.
	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		var err error

		out, err = sourceSnapshotTx(ctx, q, id)
		if err != nil {
			return err
		}

		again, err := q.ReadWorkspaceSecretSource(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read source %s again: %w", id, err)
		}

		if again.Revision != out.Source.Revision {
			return fmt.Errorf("%w: source %s moved from revision %d to %d while it was read", ErrSourceMoved,
				out.Source.Name, out.Source.Revision, again.Revision)
		}

		return nil
	})

	return out, err
}

func sourceSnapshotTx(ctx context.Context, q state.ReadOps, id string) (SourceSnapshot, error) {
	r, err := q.ReadWorkspaceSecretSource(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceSnapshot{}, fmt.Errorf("%w: %s", ErrSourceNotFound, id)
	}

	if err != nil {
		return SourceSnapshot{}, fmt.Errorf("alloc: read source %s: %w", id, err)
	}

	s, err := sourceFrom(r)
	if err != nil {
		return SourceSnapshot{}, err
	}

	if s.RemovedAt != "" {
		return SourceSnapshot{}, fmt.Errorf("%w: %s was removed", ErrSourceNotFound, id)
	}

	rows, err := q.ListSourceDeclarations(ctx, ledgerdb.ListSourceDeclarationsParams{
		SourceID: s.ID, MaxRows: MaxSourceDeclarations + 1,
	})
	if err != nil {
		return SourceSnapshot{}, fmt.Errorf("alloc: read source %s's declarations: %w", s.Name, err)
	}

	if len(rows) > MaxSourceDeclarations {
		return SourceSnapshot{}, fmt.Errorf("%w: more than %d declarations name source %s, more than one sync records",
			ErrSecretRefused, MaxSourceDeclarations, s.Name)
	}

	if err := sourceScope(s.Scope); err != nil {
		return SourceSnapshot{}, err
	}

	out := SourceSnapshot{Source: s, Token: SealedSourceToken{
		SourceID: s.ID, Scope: s.Scope, Version: r.TokenVersion, PriorVersion: r.TokenVersion - 1,
		DataKeyID: r.DataKeyID, Sealed: r.SealedToken,
	}}

	for i := range rows {
		d := &rows[i]

		scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(d.ScopeKind), d.ScopeID)
		if err != nil {
			return SourceSnapshot{}, fmt.Errorf("alloc: workspace secret %s: %w", d.ID, err)
		}

		// A DECLARATION NAMES A SOURCE OF ITS OWN SCOPE, as DeclareSecret holds it, and
		// its value is the reference's, in a state billet wrote: one that is not is
		// refused rather than read with another scope's token or made current.
		valueState := SecretValueState(d.ValueState)

		switch {
		case scope != s.Scope:
			return SourceSnapshot{}, fmt.Errorf("%w: secret %s at %s names source %s of %s", ErrSecretRefused, d.ID,
				scope, s.Name, s.Scope)
		case SecretSource(d.Source) != SecretFromReference:
			return SourceSnapshot{}, fmt.Errorf("%w: secret %s names source %s, and its value is not a reference's",
				ErrSecretRefused, d.ID, s.Name)
		case valueState != SecretUnset && valueState != SecretCurrent && valueState != SecretStale:
			return SourceSnapshot{}, fmt.Errorf("%w: secret %s's value is %q, not a state billet writes",
				ErrSecretRefused, d.ID, d.ValueState)
		}

		out.Declarations = append(out.Declarations, SourceDeclaration{
			SecretID: d.ID, Scope: scope, Target: workspacesecret.TargetKind(d.TargetKind), Name: d.Name,
			Reference: d.Reference, Version: d.Version, DataKeyID: d.DataKeyID, ValueState: valueState,
		})
	}

	return out, nil
}

// SyncedSource is what a sync read, recorded whole or not at all: every declaration
// the snapshot it began from held, each either a changed value sealed as its next
// version or unchanged at the version it was compared against.
type SyncedSource struct {
	SourceID string
	Revision int64
	// DataKeyID is the data key the token was opened under, which every changed
	// value is sealed under and every unchanged one holds.
	DataKeyID string
	Changed   []SealedValue
	Unchanged []UnchangedValue
	By        string
}

// UnchangedValue is a declaration a sync read again and found unchanged, at the
// version it compared against.
type UnchangedValue struct {
	SecretID string
	Version  int64
}

// RecordSync records a sync that read every value its source's declarations
// reference: each changed value as its declaration's next version, each unchanged one
// current again, and the source current. Only while the source is still at the
// revision the sync read, so its token, its declarations and its last outcome are
// what the sync began from, and its scope's data key the one the token opened under:
// ErrSourceMoved or ErrSecretValueMoved otherwise, with nothing written.
func (a *Allocator) RecordSync(ctx context.Context, s SyncedSource) error {
	if strings.TrimSpace(s.By) == "" {
		return fmt.Errorf("%w: a sync names who ran it", ErrSecretRefused)
	}

	for i := range s.Changed {
		v := &s.Changed[i]

		if v.Version != v.PriorVersion+1 || v.Sealed == "" || v.DataKeyID != s.DataKeyID {
			return fmt.Errorf("%w: a value is the next version, sealed under the data key the token opened under",
				ErrSecretRefused)
		}
	}

	if checkHexID(s.DataKeyID) != nil {
		return fmt.Errorf("%w: a sync names the data key its token opened under", ErrSecretRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		snap, err := sourceSnapshotTx(ctx, q, s.SourceID)
		if err != nil {
			return err
		}

		if snap.Source.Revision != s.Revision {
			return fmt.Errorf("%w: source %s is at revision %d, and the sync read it at %d", ErrSourceMoved,
				snap.Source.Name, snap.Source.Revision, s.Revision)
		}

		// THE TOKEN AND EVERY VALUE ARE UNDER THE SCOPE'S DATA KEY NOW: one shredded,
		// or replaced, since the token was opened would leave values nothing opens, or
		// read with a token that no longer stands.
		if snap.Token.DataKeyID != s.DataKeyID {
			return fmt.Errorf("%w: source %s's token is under data key %s, and the sync opened it under %s",
				ErrSecretValueMoved, snap.Source.Name, snap.Token.DataKeyID, s.DataKeyID)
		}

		if err := dataKeyIsTx(ctx, q, snap.Source.Scope, s.DataKeyID); err != nil {
			return err
		}

		if err := syncCovers(snap, s); err != nil {
			return err
		}

		now := ts(a.now())
		actor := "sync " + snap.Source.Name

		for i := range s.Changed {
			v := &s.Changed[i]

			rows, err := q.SetWorkspaceSecretValue(ctx, ledgerdb.SetWorkspaceSecretValueParams{
				ID: v.SecretID, PriorVersion: v.PriorVersion, Version: v.Version, DataKeyID: v.DataKeyID,
				Sealed: v.Sealed, ValueAt: now, UpdatedBy: actor,
			})
			if err != nil {
				return fmt.Errorf("alloc: record %s's value: %w", v.Name, err)
			}

			if rows != 1 {
				return fmt.Errorf("%w: %s changed while it was synced", ErrSourceMoved, v.Name)
			}

			if err := a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventValueSet, Scope: v.Scope,
				SecretID: v.SecretID, Target: v.Target, Name: v.Name, Actor: actor,
				Detail: fmt.Sprintf("version %d", v.Version)}); err != nil {
				return err
			}
		}

		for _, u := range s.Unchanged {
			rows, err := q.MarkWorkspaceSecretCurrent(ctx, ledgerdb.MarkWorkspaceSecretCurrentParams{
				ID: u.SecretID, Version: u.Version, UpdatedAt: now,
			})
			if err != nil {
				return fmt.Errorf("alloc: mark %s current: %w", u.SecretID, err)
			}

			if rows != 1 {
				return fmt.Errorf("%w: %s changed while it was synced", ErrSourceMoved, u.SecretID)
			}
		}

		if err := setSourceSyncTx(ctx, q, snap.Source, s.Revision, SourceSynced, "", now); err != nil {
			return err
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventSync, Scope: snap.Source.Scope,
			Name: snap.Source.Name, Actor: s.By,
			Detail: fmt.Sprintf("read %d, changed %d", len(snap.Declarations), len(s.Changed))})
	})
}

// syncCovers holds a sync to the snapshot it is recorded against: every standing
// declaration exactly once, at the version it now has, and nothing else.
func syncCovers(snap SourceSnapshot, s SyncedSource) error {
	standing := make(map[string]*SourceDeclaration, len(snap.Declarations))
	for i := range snap.Declarations {
		standing[snap.Declarations[i].SecretID] = &snap.Declarations[i]
	}

	seen := make(map[string]bool, len(standing))

	moved := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrSourceMoved}, args...)...)
	}

	for i := range s.Changed {
		v := &s.Changed[i]

		d, ok := standing[v.SecretID]

		switch {
		case !ok || seen[v.SecretID]:
			return moved("secret %s is not one of source %s's declarations once", v.SecretID, snap.Source.Name)
		case d.Scope != v.Scope || d.Target != v.Target || d.Name != v.Name:
			return fmt.Errorf("%w: the value was sealed for %s %s at %s, not for %s %s at %s", ErrSecretRefused,
				v.Target, v.Name, v.Scope, d.Target, d.Name, d.Scope)
		case d.Version != v.PriorVersion:
			return moved("%s is at version %d, and the sync read it at %d", d.Name, d.Version, v.PriorVersion)
		}

		seen[v.SecretID] = true
	}

	for i := range s.Unchanged {
		u := &s.Unchanged[i]

		d, ok := standing[u.SecretID]

		switch {
		case !ok || seen[u.SecretID]:
			return moved("secret %s is not one of source %s's declarations once", u.SecretID, snap.Source.Name)
		case d.Version != u.Version || (d.ValueState != SecretCurrent && d.ValueState != SecretStale):
			return moved("%s is at version %d, and the sync compared it at %d", d.Name, d.Version, u.Version)
		case d.DataKeyID != s.DataKeyID:
			return fmt.Errorf("%w: %s's value is under data key %s, not %s", ErrSecretValueMoved, d.Name, d.DataKeyID,
				s.DataKeyID)
		}

		seen[u.SecretID] = true
	}

	if len(seen) != len(standing) {
		missing := make([]string, 0, len(standing)-len(seen))

		for id, d := range standing {
			if !seen[id] {
				missing = append(missing, d.Name)
			}
		}

		slices.Sort(missing)

		return moved("the sync did not read %s", strings.Join(missing, ", "))
	}

	return nil
}

// RecordSyncFailure records a sync that could not read every value, answering the
// words it recorded: the source stale with billet's words for why, every current
// value of its declarations kept and stale with it, nothing removed and no value
// written. Only while the source is still at the revision the sync read, a failure
// past its token is still under the data key the token opened under, and the
// declaration it names is one of the source's: a late failure never marks stale what
// a newer sync recorded (ErrSourceMoved or ErrSecretValueMoved, nothing written).
func (a *Allocator) RecordSyncFailure(ctx context.Context, f FailedSync, by string) (string, error) {
	if strings.TrimSpace(by) == "" {
		return "", fmt.Errorf("%w: a sync names who ran it", ErrSecretRefused)
	}

	reason, err := f.words()
	if err != nil {
		return "", err
	}

	opened := f.Failure != SyncTokenUnopened
	if opened && checkHexID(f.DataKeyID) != nil {
		return "", fmt.Errorf("%w: a failure past the token names the data key it opened under", ErrSecretRefused)
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		snap, err := sourceSnapshotTx(ctx, q, f.SourceID)
		if err != nil {
			return err
		}

		s := snap.Source

		if s.Revision != f.Revision {
			return fmt.Errorf("%w: source %s is at revision %d, and the sync read it at %d", ErrSourceMoved, s.Name,
				s.Revision, f.Revision)
		}

		if opened {
			if snap.Token.DataKeyID != f.DataKeyID {
				return fmt.Errorf("%w: source %s's token is under data key %s, and the sync opened it under %s",
					ErrSecretValueMoved, s.Name, snap.Token.DataKeyID, f.DataKeyID)
			}

			if err := dataKeyIsTx(ctx, q, s.Scope, f.DataKeyID); err != nil {
				return err
			}
		}

		if f.SecretID != "" && !slices.ContainsFunc(snap.Declarations, func(d SourceDeclaration) bool {
			return d.SecretID == f.SecretID
		}) {
			return fmt.Errorf("%w: secret %s is not one of source %s's declarations", ErrSourceMoved, f.SecretID,
				s.Name)
		}

		now := ts(a.now())

		staled, err := q.StaleSourceDeclarations(ctx, ledgerdb.StaleSourceDeclarationsParams{
			SourceID: s.ID, StaleReason: reason, UpdatedAt: now, ScopeKind: string(s.Scope.Kind), ScopeID: s.Scope.ID(),
		})
		if err != nil {
			return fmt.Errorf("alloc: mark source %s's values stale: %w", s.Name, err)
		}

		if err := setSourceSyncTx(ctx, q, s, f.Revision, SourceStale, reason, now); err != nil {
			return err
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventSync, Scope: s.Scope, Name: s.Name,
			Actor: by, Detail: fmt.Sprintf("stale, %d values kept: %s", staled, reason)})
	})
	if err != nil {
		return "", err
	}

	return reason, nil
}

func setSourceSyncTx(ctx context.Context, q state.WriteOps, s WorkspaceSecretSource, revision int64,
	st SourceSyncState, reason, now string,
) error {
	rows, err := q.SetWorkspaceSecretSourceSync(ctx, ledgerdb.SetWorkspaceSecretSourceSyncParams{
		ID: s.ID, SyncState: string(st), SyncReason: reason, SyncedAt: now, Revision: revision,
	})
	if err != nil {
		return fmt.Errorf("alloc: record source %s's sync: %w", s.Name, err)
	}

	if rows != 1 {
		return fmt.Errorf("%w: source %s moved while it was synced", ErrSourceMoved, s.Name)
	}

	return nil
}

// sourceOfScopeTx refuses a reference that names no standing source of its own
// scope, or one already named by as many declarations as one sync records: a
// repository's admin cannot point a reference at a token another scope registered.
// The source admitted takes its revision further, since its declarations change.
func sourceOfScopeTx(ctx context.Context, q state.WriteOps, id string, scope workspacesecret.Scope) error {
	s, err := readStandingSourceTx(ctx, q, id)
	if errors.Is(err, ErrSourceNotFound) {
		return fmt.Errorf("%w: the reference names no standing source", ErrSecretRefused)
	}

	if err != nil {
		return err
	}

	if s.Scope != scope {
		return fmt.Errorf("%w: a reference at %s names a source of its own scope, and source %s is %s's",
			ErrSecretRefused, scope, s.Name, s.Scope)
	}

	n, err := q.CountSourceDeclarations(ctx, s.ID)
	if err != nil {
		return fmt.Errorf("alloc: count source %s's declarations: %w", s.Name, err)
	}

	if n >= MaxSourceDeclarations {
		return fmt.Errorf("%w: %d declarations name source %s already, as many as one sync records", ErrSecretRefused,
			n, s.Name)
	}

	return bumpSourceTx(ctx, q, s)
}

// bumpSourceTx takes a standing source's revision further: the declarations naming
// it changed, so a sync that read the old set is not recorded.
func bumpSourceTx(ctx context.Context, q state.WriteOps, s WorkspaceSecretSource) error {
	rows, err := q.BumpWorkspaceSecretSource(ctx, s.ID)
	if err != nil {
		return fmt.Errorf("alloc: record source %s's declarations moved: %w", s.Name, err)
	}

	if rows != 1 {
		return fmt.Errorf("%w: source %s was removed", ErrSourceNotFound, s.ID)
	}

	return nil
}

// SealedSecretValue is a standing declaration's sealed value at the version it holds
// now, which a sync compares what it read against, one value at a time: its version,
// its data key, the ciphertext and its state.
func (a *Allocator) SealedSecretValue(ctx context.Context, id string) (int64, string, string, SecretValueState,
	error,
) {
	var r ledgerdb.ReadWorkspaceSecretSealedRow

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		r, err = state.ReadQueries(tx).ReadWorkspaceSecretSealed(ctx, id)

		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", "", fmt.Errorf("%w: %s", ErrSecretNotFound, id)
	}

	if err != nil {
		return 0, "", "", "", fmt.Errorf("alloc: read %s's sealed value: %w", id, err)
	}

	return r.Version, r.DataKeyID, r.Sealed, SecretValueState(r.ValueState), nil
}

func readStandingSourceTx(ctx context.Context, q state.ReadOps, id string) (WorkspaceSecretSource, error) {
	s, err := readSourceRow(ctx, q, id)
	if err != nil {
		return WorkspaceSecretSource{}, err
	}

	if s.RemovedAt != "" {
		return WorkspaceSecretSource{}, fmt.Errorf("%w: %s was removed", ErrSourceNotFound, id)
	}

	return s, nil
}

func readSourceRow(ctx context.Context, q state.ReadOps, id string) (WorkspaceSecretSource, error) {
	r, err := q.ReadWorkspaceSecretSource(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceSecretSource{}, fmt.Errorf("%w: %s", ErrSourceNotFound, id)
	}

	if err != nil {
		return WorkspaceSecretSource{}, fmt.Errorf("alloc: read source %s: %w", id, err)
	}

	return sourceFrom(r)
}

func sourceFrom(r ledgerdb.WorkspaceSecretSource) (WorkspaceSecretSource, error) {
	scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(r.ScopeKind), r.ScopeID)
	if err != nil {
		return WorkspaceSecretSource{}, fmt.Errorf("alloc: source %s: %w", r.ID, err)
	}

	return WorkspaceSecretSource{
		ID: r.ID, Scope: scope, Kind: SourceKind(r.Kind), Name: r.Name, TokenVersion: r.TokenVersion,
		Revision: r.Revision, SyncState: SourceSyncState(r.SyncState), SyncReason: r.SyncReason, SyncedAt: r.SyncedAt,
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, RemovedBy: r.RemovedBy, RemovedAt: r.RemovedAt,
	}, nil
}
