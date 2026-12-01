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
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// Workspace secrets (#1008): the declarations an owner, a repository or an
// organisation gives its workspaces, each value sealed under its scope's data key and
// each data key wrapped under a key-encryption key held outside the ledger. Every
// write here records its audit event in its own transaction, with names and never a
// value.
//
// WHO MAY DECLARE IS DECIDED ABOVE THIS FILE, by what the control plane proves about
// the writer before the ledger is touched (a proof asks GitHub, and a write
// transaction holds the single writer slot). What this file holds is what is true
// whoever is writing: the rules of workspacesecret, one standing declaration of a
// name at a scope, a value sealed for the row and version it is, and a key the ledger
// names never answered by minting another.

var (
	// ErrSecretNotFound means no declaration has that id, or it was removed.
	ErrSecretNotFound = errors.New("alloc: workspace secret not found")
	// ErrSecretRefused means a declaration, a value or an access change the rules
	// refuse.
	ErrSecretRefused = errors.New("alloc: the workspace secret refuses that")
	// ErrNoSecretKey means the ledger has no current key-encryption key, so nothing
	// can be sealed until one is made (secretkeys.EnsureCurrent).
	ErrNoSecretKey = errors.New("alloc: this ledger has no current secret key; make one first")
	// ErrSecretKeyRefused means a key registration, rotation or retirement the
	// registry does not allow.
	ErrSecretKeyRefused = errors.New("alloc: the secret key registry refuses that")
)

// SecretSealer seals and wraps under keys this package never holds: a key ring
// (secretkeys.Ring) satisfies it. Every call is computation over keys already in
// memory, or a read of a key file another process wrote; none reaches a network.
type SecretSealer interface {
	// WrapNewDataKey draws a data key and wraps it under the key the place names.
	WrapNewDataKey(place workspacesecret.DataKeyPlace) (string, error)
	// RewrapDataKey opens the data key wrapped for place and wraps it under toKeyID.
	RewrapDataKey(place workspacesecret.DataKeyPlace, wrapped, toKeyID string) (string, error)
	// SealValue seals v under the data key wrapped for dataKey, for the place.
	SealValue(dataKey workspacesecret.DataKeyPlace, wrapped string, place workspacesecret.ValuePlace,
		v workspacesecret.Value) (string, error)
}

// SecretKeyState is where a key-encryption key is in its life.
type SecretKeyState string

const (
	// SecretKeyCurrent is the one key new data keys are wrapped under.
	SecretKeyCurrent SecretKeyState = "current"
	// SecretKeyPrevious is a key a rotation replaced; it still opens what it wraps.
	SecretKeyPrevious SecretKeyState = "previous"
	// SecretKeyRetired is a key no data key is wrapped under any more.
	SecretKeyRetired SecretKeyState = "retired"
)

// SecretKey is one key the ledger has named: its id, the fingerprint that commits to
// it, and where it is, never the key.
type SecretKey struct {
	ID          string
	Fingerprint string
	State       SecretKeyState
	CreatedBy   string
	CreatedAt   string
	RetiredAt   string
}

// SecretSource is where a declaration's value comes from.
type SecretSource string

const (
	// SecretFromBillet is a value written through billet itself.
	SecretFromBillet SecretSource = "billet"
	// SecretFromReference is a value an outside source supplies for the reference
	// the declaration names, and nothing else.
	SecretFromReference SecretSource = "reference"
)

// RepositoryPolicy is which of its scope's repositories an owner's or an
// organisation's secret reaches.
type RepositoryPolicy string

const (
	// PolicySelected reaches the repositories its list names, and no other.
	PolicySelected RepositoryPolicy = "selected"
	// PolicyAll reaches every repository of an organisation.
	PolicyAll RepositoryPolicy = "all"
)

// SecretValueState is whether a declaration has a value to deliver.
type SecretValueState string

const (
	// SecretUnset has no value yet, and is delivered to nobody.
	SecretUnset SecretValueState = "unset"
	// SecretCurrent has the value last written.
	SecretCurrent SecretValueState = "current"
	// SecretStale has the last good value, kept because a sync could not tell what
	// the source holds now.
	SecretStale SecretValueState = "stale"
)

// SecretEventKind is what an audit event records.
type SecretEventKind string

// The audit vocabulary, closed in Go.
const (
	SecretEventDeclare   SecretEventKind = "declare"
	SecretEventValueSet  SecretEventKind = "value_set"
	SecretEventRemove    SecretEventKind = "remove"
	SecretEventAccess    SecretEventKind = "access"
	SecretEventKeyMint   SecretEventKind = "key_mint"
	SecretEventKeyRotate SecretEventKind = "key_rotate"
	SecretEventKeyRetire SecretEventKind = "key_retire"
	SecretEventRefuse    SecretEventKind = "refuse"
)

// SecretRepository is one repository an access list names, by GitHub's id, with the
// owner/name it was named by for a person to read.
type SecretRepository struct {
	ID   int64
	Name string
}

// WorkspaceSecret is one declaration as the ledger holds it, without its value.
type WorkspaceSecret struct {
	ID         string
	Scope      workspacesecret.Scope
	ScopeName  string
	Target     workspacesecret.TargetKind
	Name       string
	Confirmed  bool
	Source     SecretSource
	SourceID   string
	Reference  string
	Policy     RepositoryPolicy
	Version    int64
	ValueState SecretValueState
	// StaleReason says why a stale value is kept.
	StaleReason string
	ValueAt     string
	DeclaredBy  string
	DeclaredAt  string
	UpdatedBy   string
	UpdatedAt   string
	RemovedBy   string
	RemovedAt   string
}

// DeclareSecretRequest asks for one declaration.
type DeclareSecretRequest struct {
	Scope workspacesecret.Scope
	// ScopeName is the scope as a person reads it (a login, owner/name), never what
	// identifies it.
	ScopeName string
	Target    workspacesecret.TargetKind
	Name      string
	Confirmed bool
	// Source is where the value comes from; empty is billet itself. A reference
	// names its source and what to read there.
	Source    SecretSource
	SourceID  string
	Reference string
	// Policy and Repositories are an owner's or an organisation's reach: an owner's
	// secret reaches only the repositories it names, and a repository's names none.
	Policy       RepositoryPolicy
	Repositories []SecretRepository
	By           string
}

// The bounds an access list is held to: GitHub's longest owner/name, and as many
// repositories as one declaration may name.
const (
	maxSecretRepositories = 256
	secretRepositoryWidth = 140
	secretRepositoryIDLen = 19
)

// SecretKeys is every key the ledger has named, oldest first.
func (a *Allocator) SecretKeys(ctx context.Context) ([]SecretKey, error) {
	var out []SecretKey

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListSecretKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the secret keys: %w", err)
		}

		for i := range rows {
			r := &rows[i]

			out = append(out, SecretKey{ID: r.ID, Fingerprint: r.Fingerprint, State: SecretKeyState(r.State),
				CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, RetiredAt: r.RetiredAt})
		}

		return nil
	})

	return out, err
}

// CurrentSecretKey is the id of the key new data keys are wrapped under, or
// ErrNoSecretKey.
func (a *Allocator) CurrentSecretKey(ctx context.Context) (string, error) {
	var id string

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		row, err := q.CurrentSecretKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSecretKey
		}

		if err != nil {
			return fmt.Errorf("alloc: read the current secret key: %w", err)
		}

		id = row.ID

		return nil
	})

	return id, err
}

// RegisterSecretKey records the deployment's first key, whose file the caller has
// already written durably, as the current one. It refuses when the registry names any
// key: one current means the caller lost a race to make the first key, and its file
// is left, never removed, for an operator to see; any other key with none current is
// a registry billet never writes, and a first key is never minted past it.
// fingerprint commits to the key (secretkeys.Fingerprint), so a key file is held to it
// before anything reports the key held or seals under it.
func (a *Allocator) RegisterSecretKey(ctx context.Context, id, fingerprint, by string) error {
	if err := checkKeyIdentity(id, fingerprint); err != nil {
		return err
	}

	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a key's registration names who made it", ErrSecretKeyRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		keys, err := q.ListSecretKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the secret keys: %w", err)
		}

		if i := slices.IndexFunc(keys, func(k ledgerdb.SecretKey) bool {
			return k.State == string(SecretKeyCurrent)
		}); i >= 0 {
			return fmt.Errorf("%w: key %s is already current, so %s is not registered", ErrSecretKeyRefused,
				keys[i].ID, id)
		}

		if len(keys) > 0 {
			return fmt.Errorf("%w: the ledger names %d secret keys and none is current, which billet never "+
				"writes; no first key is made past them", ErrSecretKeyRefused, len(keys))
		}

		if err := q.InsertSecretKey(ctx, ledgerdb.InsertSecretKeyParams{
			ID: id, Fingerprint: fingerprint, State: string(SecretKeyCurrent), CreatedBy: by, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record secret key %s: %w", id, err)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventKeyMint, Actor: by,
			Detail: "key " + id + " is current"})
	})
}

// RotateSecretKey makes toID, whose file the caller has already written durably, the
// current key in place of fromID, and re-wraps every data key under it in the same
// transaction; fromID becomes previous. No value is touched. It answers how many data
// keys were re-wrapped. fingerprint commits to the new key, as RegisterSecretKey's
// does.
//
// fromID IS THE KEY THE CALLER PROVED IT HOLDS, and a rotation finding another key
// current is refused: with no data key to unwrap, nothing else would notice that it
// replaced a key the caller never saw.
func (a *Allocator) RotateSecretKey(ctx context.Context, fromID, toID, fingerprint, by string,
	sealer SecretSealer,
) (int, error) {
	if err := checkKeyIdentity(toID, fingerprint); err != nil {
		return 0, err
	}

	if strings.TrimSpace(by) == "" || sealer == nil {
		return 0, fmt.Errorf("%w: a rotation names who asked, and has a sealer", ErrSecretKeyRefused)
	}

	var count int

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		current, err := q.CurrentSecretKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSecretKey
		}

		if err != nil {
			return fmt.Errorf("alloc: read the current secret key: %w", err)
		}

		if current.ID != fromID {
			return fmt.Errorf("%w: key %s is current now, not %s, which this rotation proved held", ErrSecretKeyRefused,
				current.ID, fromID)
		}

		keys, err := q.ListSecretKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the secret keys: %w", err)
		}

		if slices.ContainsFunc(keys, func(k ledgerdb.SecretKey) bool { return k.ID == toID }) {
			return fmt.Errorf("%w: key %s is already registered; a rotation makes a new one", ErrSecretKeyRefused, toID)
		}

		dataKeys, err := q.ListSecretDataKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the data keys: %w", err)
		}

		for _, dk := range dataKeys {
			scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(dk.ScopeKind), dk.ScopeID)
			if err != nil {
				return fmt.Errorf("alloc: data key %s: %w", dk.ID, err)
			}

			rewrapped, err := sealer.RewrapDataKey(workspacesecret.DataKeyPlace{
				DataKeyID: dk.ID, KeyID: dk.KeyID, Scope: scope,
			}, dk.Wrapped, toID)
			if err != nil {
				return fmt.Errorf("alloc: re-wrap data key %s from key %s: %w", dk.ID, dk.KeyID, err)
			}

			rows, err := q.RewrapSecretDataKey(ctx, ledgerdb.RewrapSecretDataKeyParams{
				ID: dk.ID, FromKeyID: dk.KeyID, ToKeyID: toID, Wrapped: rewrapped, RewrappedAt: now,
			})
			if err != nil {
				return fmt.Errorf("alloc: record data key %s re-wrapped: %w", dk.ID, err)
			}

			if rows != 1 {
				return fmt.Errorf("%w: data key %s moved while it was being re-wrapped", ErrSecretKeyRefused, dk.ID)
			}

			count++
		}

		if rows, err := q.SetSecretKeyState(ctx, ledgerdb.SetSecretKeyStateParams{
			ID: current.ID, FromState: string(SecretKeyCurrent), State: string(SecretKeyPrevious),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: make key %s previous (%d rows): %w", current.ID, rows, err)
		}

		if err := q.InsertSecretKey(ctx, ledgerdb.InsertSecretKeyParams{
			ID: toID, Fingerprint: fingerprint, State: string(SecretKeyCurrent), CreatedBy: by, CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("alloc: record secret key %s: %w", toID, err)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventKeyRotate, Actor: by,
			Detail: fmt.Sprintf("key %s replaces %s; %d data keys re-wrapped", toID, current.ID, count)})
	})

	return count, err
}

// RetireSecretKey retires a previous key, permitted only by the ledger's proof that no
// data key is wrapped under it. The caller moves its file aside afterwards, never
// deleting it.
func (a *Allocator) RetireSecretKey(ctx context.Context, id, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a retirement names who asked", ErrSecretKeyRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		keys, err := q.ListSecretKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the secret keys: %w", err)
		}

		i := slices.IndexFunc(keys, func(k ledgerdb.SecretKey) bool { return k.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: no key %s is registered", ErrSecretKeyRefused, id)
		}

		switch SecretKeyState(keys[i].State) {
		case SecretKeyRetired, SecretKeyPrevious:
		case SecretKeyCurrent:
			return fmt.Errorf("%w: key %s is current; rotate first", ErrSecretKeyRefused, id)
		default:
			return fmt.Errorf("%w: key %s is in a state billet does not write", ErrSecretKeyRefused, id)
		}

		// THE PROOF COMES FIRST, for a key already retired too: the caller moves the
		// file only on it, and a ledger writer can have put a data key back under it.
		wraps, err := q.CountDataKeysUnder(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: count the data keys under %s: %w", id, err)
		}

		if wraps != 0 {
			return fmt.Errorf("%w: key %s still wraps %d data keys", ErrSecretKeyRefused, id, wraps)
		}

		if keys[i].State == string(SecretKeyRetired) {
			return nil
		}

		if rows, err := q.SetSecretKeyState(ctx, ledgerdb.SetSecretKeyStateParams{
			ID: id, FromState: keys[i].State, State: string(SecretKeyRetired), RetiredAt: ts(a.now()),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: retire key %s (%d rows): %w", id, rows, err)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventKeyRetire, Actor: by,
			Detail: "key " + id + " is retired"})
	})
}

// DeclareSecret records one declaration, with no value yet. A name already declared
// at the scope is refused: its declaration is changed, or removed and declared
// again, never written over.
func (a *Allocator) DeclareSecret(ctx context.Context, req DeclareSecretRequest) (WorkspaceSecret, error) {
	if req.Source == "" {
		req.Source = SecretFromBillet
	}

	if req.Policy == "" {
		req.Policy = PolicySelected
	}

	if err := checkDeclaration(req); err != nil {
		return WorkspaceSecret{}, err
	}

	packed, err := packSecretRepositories(req.Repositories)
	if err != nil {
		return WorkspaceSecret{}, fmt.Errorf("%w: %w", ErrSecretRefused, err)
	}

	id, err := newLeaseID()
	if err != nil {
		return WorkspaceSecret{}, err
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		existing, err := q.FindWorkspaceSecret(ctx, ledgerdb.FindWorkspaceSecretParams{
			ScopeKind: string(req.Scope.Kind), ScopeID: req.Scope.ID(), TargetKind: string(req.Target), Name: req.Name,
		})

		switch {
		case err == nil:
			return fmt.Errorf("%w: %s %s is already declared at %s (secret %s)", ErrSecretRefused, req.Target,
				req.Name, req.Scope, existing)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: look for %s at %s: %w", req.Name, req.Scope, err)
		}

		if err := q.InsertWorkspaceSecret(ctx, ledgerdb.InsertWorkspaceSecretParams{
			ID: id, ScopeKind: string(req.Scope.Kind), ScopeID: req.Scope.ID(), ScopeName: req.ScopeName,
			TargetKind: string(req.Target), Name: req.Name, Confirmed: boolInt(req.Confirmed),
			Source: string(req.Source), SourceID: req.SourceID, Reference: req.Reference,
			RepositoryPolicy: string(req.Policy), DeclaredBy: req.By, DeclaredAt: now,
		}); err != nil {
			return fmt.Errorf("alloc: record the declaration of %s: %w", req.Name, err)
		}

		if packed != "" {
			if err := q.InsertWorkspaceSecretRepositories(ctx, ledgerdb.InsertWorkspaceSecretRepositoriesParams{
				SecretID: id, Packed: packed,
			}); err != nil {
				return fmt.Errorf("alloc: record %s's repositories: %w", req.Name, err)
			}
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventDeclare, Scope: req.Scope, SecretID: id,
			Target: req.Target, Name: req.Name, Actor: req.By, Detail: declarationDetail(req)})
	})
	if err != nil {
		return WorkspaceSecret{}, err
	}

	return a.WorkspaceSecret(ctx, id)
}

// checkDeclaration is the rules a declaration is held to whoever makes it.
func checkDeclaration(req DeclareSecretRequest) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrSecretRefused}, args...)...)
	}

	if err := req.Scope.Validate(); err != nil {
		return refuse("%w", err)
	}

	if err := workspacesecret.CheckTarget(req.Target, req.Name, req.Confirmed); err != nil {
		return refuse("%w", err)
	}

	if strings.TrimSpace(req.By) == "" {
		return refuse("a declaration names who made it")
	}

	switch req.Source {
	case SecretFromBillet:
		if req.SourceID != "" || req.Reference != "" {
			return refuse("a value billet holds names no source or reference")
		}
	case SecretFromReference:
		if req.SourceID == "" || req.Reference == "" || len(req.Reference) > 1024 ||
			strings.ContainsAny(req.Reference, "\x00\r\n") {
			return refuse("a reference names its source and what to read there, on one line of at most 1024 bytes")
		}
	default:
		return refuse("%q is not a source", req.Source)
	}

	return checkReach(req.Scope.Kind, req.Policy, req.Repositories)
}

// checkReach holds an access list to its scope: a repository's secret reaches its
// own repository and names none; an owner's reaches the ones it names; an
// organisation's all of them or the ones it names.
func checkReach(kind workspacesecret.ScopeKind, policy RepositoryPolicy, repos []SecretRepository) error {
	switch {
	case policy != PolicySelected && policy != PolicyAll:
		return fmt.Errorf("%w: %q is not a repository policy", ErrSecretRefused, policy)
	case kind == workspacesecret.ScopeRepository && (policy != PolicySelected || len(repos) != 0):
		return fmt.Errorf("%w: a repository's secret reaches that repository and names no others", ErrSecretRefused)
	case kind == workspacesecret.ScopeOwner && policy != PolicySelected:
		return fmt.Errorf("%w: an owner's secret reaches only the repositories it names", ErrSecretRefused)
	case policy == PolicyAll && len(repos) != 0:
		return fmt.Errorf("%w: a secret that reaches every repository names none", ErrSecretRefused)
	case len(repos) > maxSecretRepositories:
		return fmt.Errorf("%w: a secret names at most %d repositories", ErrSecretRefused, maxSecretRepositories)
	}

	return nil
}

func declarationDetail(req DeclareSecretRequest) string {
	detail := "from " + string(req.Source)
	if req.Source == SecretFromReference {
		detail += " " + req.SourceID
	}

	if req.Confirmed {
		detail += ", confirmed"
	}

	if req.Scope.Kind != workspacesecret.ScopeRepository {
		detail += fmt.Sprintf(", %s repositories (%d named)", req.Policy, len(req.Repositories))
	}

	return detail
}

// isRepositoryName reports whether name is owner/name in the letters GitHub allows
// in both: ASCII letters, digits, '-', '_' and '.'. ONE BYTE A CHARACTER, so a record
// packed in Go cuts at the same place in SQL, whose SUBSTR counts characters.
func isRepositoryName(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" {
		return false
	}

	for _, c := range owner + repo {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return false
		}
	}

	return true
}

// packSecretRepositories writes an access list as one string of fixed-width records
// (InsertWorkspaceSecretRepositories): each id zero-padded to 19 digits, then its
// owner/name space-padded to 140 characters.
func packSecretRepositories(repos []SecretRepository) (string, error) {
	var b strings.Builder

	seen := map[int64]bool{}

	for _, r := range repos {
		switch {
		case r.ID <= 0:
			return "", errors.New("a repository is named by GitHub's positive id")
		case seen[r.ID]:
			return "", fmt.Errorf("repository %d is named twice", r.ID)
		case len(r.Name) > secretRepositoryWidth || !isRepositoryName(r.Name):
			return "", fmt.Errorf("repository %d's name is not owner/name, in GitHub's letters, of at most %d "+
				"characters", r.ID, secretRepositoryWidth)
		}

		seen[r.ID] = true

		fmt.Fprintf(&b, "%0*d%-*s", secretRepositoryIDLen, r.ID, secretRepositoryWidth, r.Name)
	}

	return b.String(), nil
}

// PutSecretValue seals the next version of a declaration's value under its scope's
// data key, making the scope's data key under the current key-encryption key if it
// has none, and answers the version written. A declaration whose value comes from a
// reference is refused: its value is the source's to supply.
func (a *Allocator) PutSecretValue(ctx context.Context, id string, v workspacesecret.Value, by string,
	sealer SecretSealer,
) (int64, error) {
	if strings.TrimSpace(by) == "" || sealer == nil {
		return 0, fmt.Errorf("%w: a value names who wrote it, and has a sealer", ErrSecretRefused)
	}

	dataKeyID, err := newLeaseID()
	if err != nil {
		return 0, err
	}

	var version int64

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSecretTx(ctx, q, id)
		if err != nil {
			return err
		}

		if s.Source != SecretFromBillet {
			return fmt.Errorf("%w: %s's value comes from its reference, not from a write", ErrSecretRefused, s.Name)
		}

		if err := v.Check(s.Target); err != nil {
			return fmt.Errorf("%w: %w", ErrSecretRefused, err)
		}

		dataKey, wrapped, err := a.dataKeyTx(ctx, q, s.Scope, dataKeyID, sealer)
		if err != nil {
			return err
		}

		version = s.Version + 1

		sealed, err := sealer.SealValue(dataKey, wrapped, workspacesecret.ValuePlace{
			SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name, Version: version,
			DataKeyID: dataKey.DataKeyID,
		}, v)
		if err != nil {
			return fmt.Errorf("alloc: seal %s's value: %w", s.Name, err)
		}

		rows, err := q.SetWorkspaceSecretValue(ctx, ledgerdb.SetWorkspaceSecretValueParams{
			ID: s.ID, PriorVersion: s.Version, Version: version, DataKeyID: dataKey.DataKeyID, Sealed: sealed,
			ValueAt: ts(a.now()), UpdatedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: record %s's value: %w", s.Name, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: %s changed while its value was being written", ErrSecretRefused, s.Name)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventValueSet, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by,
			Detail: fmt.Sprintf("version %d", version)})
	})

	return version, err
}

// dataKeyTx is a scope's data key, made under the current key-encryption key with
// the id the caller drew when the scope has none.
func (a *Allocator) dataKeyTx(ctx context.Context, q state.WriteOps, scope workspacesecret.Scope, newID string,
	sealer SecretSealer,
) (workspacesecret.DataKeyPlace, string, error) {
	dk, err := q.ReadSecretDataKey(ctx, ledgerdb.ReadSecretDataKeyParams{
		ScopeKind: string(scope.Kind), ScopeID: scope.ID(),
	})
	if err == nil {
		return workspacesecret.DataKeyPlace{DataKeyID: dk.ID, KeyID: dk.KeyID, Scope: scope}, dk.Wrapped, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return workspacesecret.DataKeyPlace{}, "", fmt.Errorf("alloc: read %s's data key: %w", scope, err)
	}

	current, err := q.CurrentSecretKey(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return workspacesecret.DataKeyPlace{}, "", ErrNoSecretKey
	}

	if err != nil {
		return workspacesecret.DataKeyPlace{}, "", fmt.Errorf("alloc: read the current secret key: %w", err)
	}

	place := workspacesecret.DataKeyPlace{DataKeyID: newID, KeyID: current.ID, Scope: scope}

	wrapped, err := sealer.WrapNewDataKey(place)
	if err != nil {
		return workspacesecret.DataKeyPlace{}, "", fmt.Errorf("alloc: make %s's data key: %w", scope, err)
	}

	if err := q.InsertSecretDataKey(ctx, ledgerdb.InsertSecretDataKeyParams{
		ID: newID, ScopeKind: string(scope.Kind), ScopeID: scope.ID(), KeyID: current.ID, Wrapped: wrapped,
		CreatedAt: ts(a.now()),
	}); err != nil {
		return workspacesecret.DataKeyPlace{}, "", fmt.Errorf("alloc: record %s's data key: %w", scope, err)
	}

	return place, wrapped, nil
}

// RemoveSecret removes a declaration and erases its sealed value from the ledger:
// an explicit act, recorded with who made it.
func (a *Allocator) RemoveSecret(ctx context.Context, id, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a removal names who made it", ErrSecretRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSecretTx(ctx, q, id)
		if err != nil {
			return err
		}

		rows, err := q.RemoveWorkspaceSecret(ctx, ledgerdb.RemoveWorkspaceSecretParams{
			ID: s.ID, RemovedAt: ts(a.now()), RemovedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: remove %s: %w", s.Name, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: %s", ErrSecretNotFound, id)
		}

		if err := q.DeleteWorkspaceSecretRepositories(ctx, s.ID); err != nil {
			return fmt.Errorf("alloc: forget %s's repositories: %w", s.Name, err)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventRemove, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by})
	})
}

// SetSecretRepositories replaces an owner's or an organisation's reach: its policy
// and the repositories it names.
func (a *Allocator) SetSecretRepositories(ctx context.Context, id string, policy RepositoryPolicy,
	repos []SecretRepository, by string,
) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: an access change names who made it", ErrSecretRefused)
	}

	packed, err := packSecretRepositories(repos)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSecretRefused, err)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSecretTx(ctx, q, id)
		if err != nil {
			return err
		}

		if err := checkReach(s.Scope.Kind, policy, repos); err != nil {
			return err
		}

		if rows, err := q.SetWorkspaceSecretPolicy(ctx, ledgerdb.SetWorkspaceSecretPolicyParams{
			ID: s.ID, RepositoryPolicy: string(policy), UpdatedBy: by, UpdatedAt: ts(a.now()),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: record %s's policy (%d rows): %w", s.Name, rows, err)
		}

		if err := q.DeleteWorkspaceSecretRepositories(ctx, s.ID); err != nil {
			return fmt.Errorf("alloc: replace %s's repositories: %w", s.Name, err)
		}

		if packed != "" {
			if err := q.InsertWorkspaceSecretRepositories(ctx, ledgerdb.InsertWorkspaceSecretRepositoriesParams{
				SecretID: s.ID, Packed: packed,
			}); err != nil {
				return fmt.Errorf("alloc: record %s's repositories: %w", s.Name, err)
			}
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventAccess, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by,
			Detail: fmt.Sprintf("%s repositories (%d named)", policy, len(repos))})
	})
}

// RecordSecretRefusal records a declaration, a value or an access change refused
// before the ledger was asked to make it: who asked, for what, and why, never a
// value.
func (a *Allocator) RecordSecretRefusal(ctx context.Context, scope workspacesecret.Scope,
	target workspacesecret.TargetKind, name, actor, why string,
) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return a.recordSecretEventTx(ctx, state.WriteQueries(tx), secretEvent{Kind: SecretEventRefuse, Scope: scope,
			Target: target, Name: name, Actor: actor, Detail: why})
	})
}

// WorkspaceSecret is one declaration, removed or not, without its value.
func (a *Allocator) WorkspaceSecret(ctx context.Context, id string) (WorkspaceSecret, error) {
	var out WorkspaceSecret

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		s, err := readSecretRow(ctx, q, id)
		out = s

		return err
	})

	return out, err
}

// ListWorkspaceSecrets is the standing declarations at scope, or at every scope when
// scope is nil, without their values, at most limit of them.
func (a *Allocator) ListWorkspaceSecrets(ctx context.Context, scope *workspacesecret.Scope, limit int) (
	[]WorkspaceSecret, error,
) {
	params := ledgerdb.ListWorkspaceSecretsParams{MaxRows: int64(max(limit, 1))}
	if scope != nil {
		// A SCOPE THAT NAMES NO ONE IS REFUSED, never read as every scope: its empty
		// kind is the query's wildcard.
		if err := scope.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSecretRefused, err)
		}

		params.ScopeKind, params.ScopeID = string(scope.Kind), scope.ID()
	}

	var out []WorkspaceSecret

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListWorkspaceSecrets(ctx, params)
		if err != nil {
			return fmt.Errorf("alloc: list the workspace secrets: %w", err)
		}

		for i := range rows {
			r := &rows[i]

			s, err := secretFrom(ledgerdb.ReadWorkspaceSecretRow{
				ID: r.ID, ScopeKind: r.ScopeKind, ScopeID: r.ScopeID, ScopeName: r.ScopeName,
				TargetKind: r.TargetKind, Name: r.Name, Confirmed: r.Confirmed, Source: r.Source,
				SourceID: r.SourceID, Reference: r.Reference, RepositoryPolicy: r.RepositoryPolicy,
				Version: r.Version, ValueState: r.ValueState, StaleReason: r.StaleReason, ValueAt: r.ValueAt,
				DeclaredBy: r.DeclaredBy, DeclaredAt: r.DeclaredAt, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt,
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

// SecretRepositories is the repositories a declaration names.
func (a *Allocator) SecretRepositories(ctx context.Context, id string) ([]SecretRepository, error) {
	var out []SecretRepository

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListWorkspaceSecretRepositories(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: list %s's repositories: %w", id, err)
		}

		for i := range rows {
			r := &rows[i]

			out = append(out, SecretRepository{ID: r.RepositoryID, Name: r.Repository})
		}

		return nil
	})

	return out, err
}

// SecretEvent is one audit event: names, never a value.
type SecretEvent struct {
	ID       string
	At       string
	Kind     SecretEventKind
	Scope    string
	SecretID string
	Target   workspacesecret.TargetKind
	Name     string
	Actor    string
	// Workspace and Compute are the delivery an event is about, when it is one.
	Workspace string
	Compute   string
	Detail    string
}

// SecretEvents is the audit record at scope, or at every scope when scope is nil,
// newest first, at most limit events.
func (a *Allocator) SecretEvents(ctx context.Context, scope *workspacesecret.Scope, limit int) ([]SecretEvent,
	error,
) {
	params := ledgerdb.ListWorkspaceSecretEventsParams{MaxRows: int64(max(limit, 1))}
	if scope != nil {
		if err := scope.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrSecretRefused, err)
		}

		params.ScopeKind, params.ScopeID = string(scope.Kind), scope.ID()
	}

	var out []SecretEvent

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListWorkspaceSecretEvents(ctx, params)
		if err != nil {
			return fmt.Errorf("alloc: read the workspace secrets' audit record: %w", err)
		}

		for i := range rows {
			r := &rows[i]

			e := SecretEvent{ID: r.ID, At: r.At, Kind: SecretEventKind(r.Kind), SecretID: r.SecretID,
				Target: workspacesecret.TargetKind(r.TargetKind), Name: r.Name, Actor: r.Actor,
				Workspace: r.WorkspaceID, Compute: r.ComputeID, Detail: r.Detail}
			if r.ScopeKind != "" {
				e.Scope = r.ScopeKind + " " + r.ScopeID
			}

			out = append(out, e)
		}

		return nil
	})

	return out, err
}

// SealedSecret is one value a workspace receives, still sealed, with the data key it
// is sealed under: what a key ring opens for delivery.
type SealedSecret struct {
	ID         string
	Scope      workspacesecret.Scope
	Target     workspacesecret.TargetKind
	Name       string
	Confirmed  bool
	Version    int64
	ValueState SecretValueState
	// StaleReason says why a stale value is the last good one.
	StaleReason string
	ValueAt     string
	DataKey     workspacesecret.DataKeyPlace
	Wrapped     string
	Sealed      string
}

// Place is what the value was sealed for.
func (s SealedSecret) Place() workspacesecret.ValuePlace {
	return workspacesecret.ValuePlace{SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name,
		Version: s.Version, DataKeyID: s.DataKey.DataKeyID}
}

// RefusedSecret is a declaration a workspace would receive that the rules refuse
// now, at delivery as at declaration: it is delivered to nobody, and reported.
type RefusedSecret struct {
	ID     string
	Scope  string
	Target workspacesecret.TargetKind
	Name   string
	Why    string
}

// WorkspaceSecrets is everything one workspace receives.
type WorkspaceSecrets struct {
	Secrets []SealedSecret
	Refused []RefusedSecret
}

// ErrSecretsMoved is a resolution whose values changed, or whose workspace ended,
// between choosing the values and reading their ciphertexts: nothing was answered,
// and asking again resolves what holds now.
var ErrSecretsMoved = errors.New("alloc: the workspace's secrets changed while they were resolved; ask again")

// ResolveWorkspaceSecrets is the union a workspace receives: its owner's secrets on
// its repository, its repository's, and its organisation's, a narrower scope winning
// by name; each still sealed, and each held again to the rules a declaration is. A
// workspace that has ended, or whose owner was never recorded by GitHub's ids,
// receives nothing. A narrower value billet cannot deliver (the rules refuse it now,
// its data key is missing, its state is one billet does not write) is refused for its
// name, never replaced by a wider scope's, and a union past workspacesecret.MaxUnion
// is refused whole before any ciphertext is read.
func (a *Allocator) ResolveWorkspaceSecrets(ctx context.Context, workspaceID string) (WorkspaceSecrets, error) {
	var out WorkspaceSecrets

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		// THE REFUSALS SAID PRECISELY; what is delivered is decided by the one
		// statement below, which reads the workspace's eligibility again itself.
		row, err := q.ReadWorkspace(ctx, workspaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrWorkspaceNotFound, workspaceID)
		}

		if err != nil {
			return fmt.Errorf("alloc: read workspace %s: %w", workspaceID, err)
		}

		if st := workspace.State(row.State); !st.Valid() || st.Terminal() {
			return fmt.Errorf("%w: workspace %s is %s, and receives no secret", ErrWorkspaceRefused, row.ID, row.State)
		}

		if row.OwnerID <= 0 || row.OrganisationID <= 0 || row.RepositoryID <= 0 {
			return fmt.Errorf("%w: workspace %s's owner was never recorded by GitHub's ids, so no secret "+
				"can be judged to reach it", ErrWorkspaceRefused, row.ID)
		}

		rows, err := q.ResolveWorkspaceSecrets(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("alloc: resolve workspace %s's secrets: %w", row.ID, err)
		}

		chosen, err := narrowest(rows)
		if err != nil {
			return err
		}

		if len(chosen.Secrets) == 0 {
			out = chosen

			return nil
		}

		// IN BATCHES, so no one statement carries an unbounded parameter.
		var sealed []ledgerdb.ReadSealedWorkspaceSecretsRow

		for batch := range slices.Chunk(chosen.Secrets, sealedBatch) {
			rows, err := q.ReadSealedWorkspaceSecrets(ctx, ledgerdb.ReadSealedWorkspaceSecretsParams{
				WorkspaceID: row.ID, Packed: packChosen(batch),
			})
			if err != nil {
				return fmt.Errorf("alloc: read workspace %s's sealed values: %w", row.ID, err)
			}

			sealed = append(sealed, rows...)
		}

		if err := fillSealed(chosen.Secrets, sealed); err != nil {
			return err
		}

		out = chosen

		return nil
	})

	return out, err
}

// sealedBatch is how many values one ReadSealedWorkspaceSecrets reads.
const sealedBatch = 256

// packChosen is the (id, version) records ReadSealedWorkspaceSecrets reads: 32
// characters of id and the version in 20 digits, each.
func packChosen(secrets []SealedSecret) string {
	var b strings.Builder

	for i := range secrets {
		fmt.Fprintf(&b, "%s%020d", secrets[i].ID, secrets[i].Version)
	}

	return b.String()
}

// fillSealed gives each chosen value its ciphertext, read at the version chosen; a
// value not read so, or read twice, is a resolution that moved.
func fillSealed(secrets []SealedSecret, sealed []ledgerdb.ReadSealedWorkspaceSecretsRow) error {
	byID := make(map[string]ledgerdb.ReadSealedWorkspaceSecretsRow, len(sealed))

	for _, s := range sealed {
		if _, twice := byID[s.ID]; twice {
			return fmt.Errorf("%w: value %s was read twice", ErrSecretsMoved, s.ID)
		}

		byID[s.ID] = s
	}

	for i := range secrets {
		s := &secrets[i]

		got, ok := byID[s.ID]
		if !ok || got.Version != s.Version || got.Sealed == "" {
			return fmt.Errorf("%w: %s %s", ErrSecretsMoved, s.Target, s.Name)
		}

		s.Sealed = got.Sealed
	}

	return nil
}

// sealOverhead is what sealing adds to a value: the nonce and the tag.
const sealOverhead = 12 + 16

// wrappedDataKeyLen is a wrapped data key's length: the base64 of a nonce, a 32-byte
// key and a tag.
const wrappedDataKeyLen = (12 + 32 + 16 + 2) / 3 * 4

// isSecretID reports whether id is the shape billet draws a declaration's id in: 32
// lowercase hexadecimal digits.
func isSecretID(id string) bool {
	if len(id) != 32 {
		return false
	}

	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// sealedShape reports whether a ciphertext of length characters, padding of them
// '=', is one a value of target seals to: whole base64 quanta, at most two of padding,
// and a plaintext within the target's bound.
func sealedShape(length, padding int64, target workspacesecret.TargetKind) bool {
	bound := int64(workspacesecret.MaxFileValue)
	if target == workspacesecret.TargetEnv {
		bound = workspacesecret.MaxEnvValue
	}

	return length > 0 && length%4 == 0 && padding >= 0 && padding <= 2 && length/4*3-padding >= sealOverhead &&
		sealedPlaintext(length, padding) <= bound
}

// sealedPlaintext is the exact length of the value a base64 ciphertext of length
// characters, padding of them '=', holds.
func sealedPlaintext(length, padding int64) int64 {
	return max(length/4*3-padding-sealOverhead, 0)
}

// narrowest keeps, for each target and name, the narrowest scope's value; refuses a
// winner the rules refuse now, or with no usable data key, or in a state billet does
// not write, for its name and with no wider value in its place; and refuses the whole
// union past workspacesecret.MaxUnion. The values it answers carry no ciphertext yet.
func narrowest(rows []ledgerdb.ResolveWorkspaceSecretsRow) (WorkspaceSecrets, error) {
	var out WorkspaceSecrets

	type candidate struct {
		secret SealedSecret
		length int64
		// broken says why the value cannot be delivered; empty, it can.
		broken string
	}

	won := map[string]candidate{}

	var order []string

	for i := range rows {
		r := &rows[i]

		target := workspacesecret.TargetKind(r.TargetKind)

		// A SCOPE THAT DOES NOT PARSE cannot be ranked against another, so it is refused
		// alone; the statement matched it to this workspace's own ids, so it does not
		// occur but by a writer outside billet.
		scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(r.ScopeKind), r.ScopeID)
		if err != nil {
			out.Refused = append(out.Refused, RefusedSecret{ID: r.ID, Scope: r.ScopeKind + " " + r.ScopeID,
				Target: target, Name: r.Name, Why: err.Error()})

			continue
		}

		c := candidate{
			secret: SealedSecret{ID: r.ID, Scope: scope, Target: target, Name: r.Name, Confirmed: r.Confirmed == 1,
				Version: r.Version, ValueState: SecretValueState(r.ValueState), StaleReason: r.StaleReason,
				ValueAt: r.ValueAt, Wrapped: r.Wrapped,
				DataKey: workspacesecret.DataKeyPlace{DataKeyID: r.DataKeyID, KeyID: r.KeyID, Scope: scope}},
			length: sealedPlaintext(r.SealedLength, r.SealedPadding),
		}

		switch err := workspacesecret.CheckTarget(target, r.Name, r.Confirmed == 1); {
		case err != nil:
			c.broken = err.Error()
		case r.ValueState != string(SecretCurrent) && r.ValueState != string(SecretStale):
			c.broken = "its value is in a state billet does not write"
		case r.KeyID == "" || r.Wrapped == "" || r.SealedLength == 0:
			c.broken = "its value or the data key it is sealed under is missing"
		case !isSecretID(r.ID) || len(r.Wrapped) != wrappedDataKeyLen || !sealedShape(r.SealedLength, r.SealedPadding,
			target):
			// THE SHAPES BILLET WRITES, held before anything is fetched: an id the
			// packed read could not carry, or a ciphertext whose length is not one a
			// value of its target seals to, is refused for its name and never read.
			c.broken = "its row is not in the shape billet writes"
		}

		key := r.TargetKind + "\x00" + r.Name

		held, ok := won[key]

		switch {
		case !ok:
			won[key] = c
			order = append(order, key)
		case c.secret.Scope.Kind.Narrower(held.secret.Scope.Kind):
			won[key] = c
		}
	}

	var total int64

	for _, key := range order {
		c := won[key]

		// A WINNER BILLET CANNOT DELIVER IS REFUSED FOR ITS NAME: a wider scope's value
		// of the same name never stands in for a narrower one.
		if c.broken != "" {
			out.Refused = append(out.Refused, RefusedSecret{ID: c.secret.ID, Scope: c.secret.Scope.String(),
				Target: c.secret.Target, Name: c.secret.Name,
				Why: c.broken + ", and no wider scope's value stands in for it"})

			continue
		}

		total += c.length
		out.Secrets = append(out.Secrets, c.secret)
	}

	if total > workspacesecret.MaxUnion {
		return WorkspaceSecrets{}, fmt.Errorf("%w: %w: the workspace's secrets come to %d bytes together, past %d",
			ErrSecretRefused, workspacesecret.ErrValueTooLarge, total, workspacesecret.MaxUnion)
	}

	return out, nil
}

// secretEvent is one audit event to record.
type secretEvent struct {
	Kind      SecretEventKind
	Scope     workspacesecret.Scope
	SecretID  string
	Target    workspacesecret.TargetKind
	Name      string
	Actor     string
	Workspace string
	Compute   string
	Detail    string
}

// recordSecretEventTx writes one audit event in the transaction of what it records.
func (a *Allocator) recordSecretEventTx(ctx context.Context, q state.WriteOps, e secretEvent) error {
	id, err := newLeaseID()
	if err != nil {
		return err
	}

	var scopeKind, scopeID string
	if e.Scope.Kind != "" {
		scopeKind, scopeID = string(e.Scope.Kind), e.Scope.ID()
	}

	if err := q.InsertWorkspaceSecretEvent(ctx, ledgerdb.InsertWorkspaceSecretEventParams{
		ID: id, At: ts(a.now()), Kind: string(e.Kind), ScopeKind: scopeKind, ScopeID: scopeID, SecretID: e.SecretID,
		TargetKind: string(e.Target), Name: e.Name, Actor: e.Actor, WorkspaceID: e.Workspace, ComputeID: e.Compute,
		Detail: e.Detail,
	}); err != nil {
		return fmt.Errorf("alloc: record the %s audit event: %w", e.Kind, err)
	}

	return nil
}

// readSecretTx is a standing declaration, inside a write.
func readSecretTx(ctx context.Context, q state.WriteOps, id string) (WorkspaceSecret, error) {
	s, err := readSecretRow(ctx, q, id)
	if err != nil {
		return WorkspaceSecret{}, err
	}

	if s.RemovedAt != "" {
		return WorkspaceSecret{}, fmt.Errorf("%w: %s was removed at %s", ErrSecretNotFound, id, s.RemovedAt)
	}

	return s, nil
}

func readSecretRow(ctx context.Context, q state.ReadOps, id string) (WorkspaceSecret, error) {
	r, err := q.ReadWorkspaceSecret(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceSecret{}, fmt.Errorf("%w: %s", ErrSecretNotFound, id)
	}

	if err != nil {
		return WorkspaceSecret{}, fmt.Errorf("alloc: read workspace secret %s: %w", id, err)
	}

	return secretFrom(r)
}

func secretFrom(r ledgerdb.ReadWorkspaceSecretRow) (WorkspaceSecret, error) {
	scope, err := workspacesecret.ParseScope(workspacesecret.ScopeKind(r.ScopeKind), r.ScopeID)
	if err != nil {
		return WorkspaceSecret{}, fmt.Errorf("alloc: workspace secret %s: %w", r.ID, err)
	}

	return WorkspaceSecret{
		ID: r.ID, Scope: scope, ScopeName: r.ScopeName, Target: workspacesecret.TargetKind(r.TargetKind),
		Name: r.Name, Confirmed: r.Confirmed == 1, Source: SecretSource(r.Source), SourceID: r.SourceID,
		Reference: r.Reference, Policy: RepositoryPolicy(r.RepositoryPolicy), Version: r.Version,
		ValueState: SecretValueState(r.ValueState), StaleReason: r.StaleReason, ValueAt: r.ValueAt,
		DeclaredBy: r.DeclaredBy, DeclaredAt: r.DeclaredAt, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt,
		RemovedBy: r.RemovedBy, RemovedAt: r.RemovedAt,
	}, nil
}

// checkKeyIdentity refuses a key's id that is not 32 lowercase hexadecimal digits and
// a fingerprint that is not 64.
func checkKeyIdentity(id, fingerprint string) error {
	if err := checkHexID(id); err != nil {
		return fmt.Errorf("%w: %w", ErrSecretKeyRefused, err)
	}

	if len(fingerprint) != 64 || strings.Trim(fingerprint, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: a key's fingerprint is 64 lowercase hexadecimal digits", ErrSecretKeyRefused)
	}

	return nil
}

// checkHexID refuses anything but 32 lowercase hexadecimal digits.
func checkHexID(id string) error {
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return fmt.Errorf("%q is not 32 lowercase hexadecimal digits", id)
	}

	return nil
}
