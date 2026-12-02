package alloc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// Workspace secrets (#1008): the declarations an owner, a repository or an
// organisation gives its workspaces, each value sealed through internal/sealing under
// its scope's data key in the workspace-secrets domain (#1024). Every write here
// records its audit event in its own transaction, with names and never a value.
//
// WHO MAY DECLARE IS DECIDED ABOVE THIS FILE, by what the control plane proves about
// the writer before the ledger is touched (a proof asks GitHub, and a write
// transaction holds the single writer slot). What this file holds is what is true
// whoever is writing: the rules of workspacesecret, one standing declaration of a
// name at a scope, and a value recorded only for the row, the version and the data key
// it was sealed for, which the caller sealed before the transaction began.

var (
	// ErrSecretNotFound means no declaration has that id, or it was removed.
	ErrSecretNotFound = errors.New("alloc: workspace secret not found")
	// ErrSecretRefused means a declaration, a value or an access change the rules
	// refuse.
	ErrSecretRefused = errors.New("alloc: the workspace secret refuses that")
	// ErrSecretValueMoved means a value sealed for one version of a declaration, or
	// under one data key, found the ledger holding another by the time it was recorded:
	// nothing was written, and sealing it again against what holds now is the answer.
	ErrSecretValueMoved = errors.New("alloc: the workspace secret changed while its value was sealed; seal it again")
	// ErrSecretReachMoved is a reach replaced only if it was still what its caller
	// proved the change against, and it was not.
	ErrSecretReachMoved = errors.New("alloc: the workspace secret's repositories changed since they were read")
)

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
	SecretEventDeclare  SecretEventKind = "declare"
	SecretEventValueSet SecretEventKind = "value_set"
	SecretEventRemove   SecretEventKind = "remove"
	SecretEventAccess   SecretEventKind = "access"
	SecretEventRefuse   SecretEventKind = "refuse"
	// SecretEventSource is a source registered or removed; SecretEventSync a sync's
	// end, read whole or stale.
	SecretEventSource SecretEventKind = "source"
	SecretEventSync   SecretEventKind = "sync"
	// SecretEventDeliver is a set a workspace's guest was handed and its node answered
	// for (#1008): its workspace, its compute and the names it held, never a value.
	SecretEventDeliver SecretEventKind = "deliver"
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

	var out WorkspaceSecret

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		// A REFERENCE NAMES A STANDING SOURCE OF ITS OWN SCOPE: a repository's admin
		// cannot point a reference at a token another scope registered.
		if req.Source == SecretFromReference {
			if err := sourceOfScopeTx(ctx, q, req.SourceID, req.Scope); err != nil {
				return err
			}
		}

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

		if err := a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventDeclare, Scope: req.Scope, SecretID: id,
			Target: req.Target, Name: req.Name, Actor: req.By, Detail: declarationDetail(req)}); err != nil {
			return err
		}

		// ANSWERED FROM ITS OWN TRANSACTION: a read after the commit could fail for a
		// declaration that is durable, and a retry would find it already declared.
		out, err = readSecretTx(ctx, q, id)

		return err
	})
	if err != nil {
		return WorkspaceSecret{}, err
	}

	return out, nil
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

	// A REPOSITORY'S SECRET NAMES ITS REPOSITORY AS GITHUB WRITES IT: every later
	// proof resolves it by that name and compares GitHub's id with the scope.
	if req.Scope.Kind == workspacesecret.ScopeRepository && !SecretRepositoryName(req.ScopeName) {
		return refuse("a repository's secret names its repository as owner/name, as GitHub writes it")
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
// SecretRepositoryName reports whether name is a repository's owner/name as GitHub
// writes one, within the width a workspace secret records: what a repository's
// secret is named by, and an access list's entries. An owner is at most 39 letters,
// digits and hyphens; a repository's name at most 100 letters, digits, hyphens,
// underscores and dots, and never . or ..
func SecretRepositoryName(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || len(name) > secretRepositoryWidth || owner == "" || len(owner) > 39 || repo == "" ||
		len(repo) > 100 || repo == "." || repo == ".." {
		return false
	}

	for _, c := range owner {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return isRepositoryName(name)
}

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
		case !SecretRepositoryName(r.Name):
			return "", fmt.Errorf("repository %d's name is not owner/name, in GitHub's letters, of at most %d "+
				"characters", r.ID, secretRepositoryWidth)
		}

		seen[r.ID] = true

		fmt.Fprintf(&b, "%0*d%-*s", secretRepositoryIDLen, r.ID, secretRepositoryWidth, r.Name)
	}

	return b.String(), nil
}

// SealedValue is the next version of a declaration's value, sealed before the
// transaction that records it (internal/app's SealSecretValue): the version it was
// sealed against and the one it is, the data key it is sealed under, and the
// ciphertext.
type SealedValue struct {
	// SecretID, Scope, Target and Name are the declaration the value was sealed for,
	// which the row it is recorded in must be.
	SecretID     string
	Scope        workspacesecret.Scope
	Target       workspacesecret.TargetKind
	Name         string
	PriorVersion int64
	Version      int64
	DataKeyID    string
	Sealed       string
}

// PutSecretValue records the next version of a declaration's value, sealed by the
// caller before this transaction, only if the declaration is still at the version it
// was sealed against and its scope's data key is still the one it was sealed under:
// ErrSecretValueMoved otherwise, with nothing written. A declaration whose value comes
// from a reference is refused: its value is the source's to supply.
//
// NO KEY IS USED HERE, so no write holds the single writer slot while a
// key-management service is asked anything (#1058's rule).
func (a *Allocator) PutSecretValue(ctx context.Context, v SealedValue, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a value names who wrote it", ErrSecretRefused)
	}

	if v.Version != v.PriorVersion+1 || v.Sealed == "" || checkHexID(v.DataKeyID) != nil {
		return fmt.Errorf("%w: a value is the next version, sealed under a data key", ErrSecretRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSecretTx(ctx, q, v.SecretID)
		if err != nil {
			return err
		}

		// THE ROW IS THE DECLARATION THE VALUE WAS SEALED FOR: another's of the same
		// scope shares its data key and could share its version, and would be overwritten
		// with a value that never opens there.
		if s.Scope != v.Scope || s.Target != v.Target || s.Name != v.Name {
			return fmt.Errorf("%w: the value was sealed for %s %s at %s, not for %s %s at %s", ErrSecretRefused,
				v.Target, v.Name, v.Scope, s.Target, s.Name, s.Scope)
		}

		if s.Source != SecretFromBillet {
			return fmt.Errorf("%w: %s's value comes from its reference, not from a write", ErrSecretRefused, s.Name)
		}

		if s.Version != v.PriorVersion {
			return fmt.Errorf("%w: %s is at version %d, and the value was sealed against %d", ErrSecretValueMoved,
				s.Name, s.Version, v.PriorVersion)
		}

		// THE DATA KEY IT WAS SEALED UNDER IS STILL THE SCOPE'S: one shredded, or
		// replaced, since the value was sealed would leave a value nothing opens.
		dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{
			Domain: sealingDomainWorkspaceSecrets, Owner: s.Scope.SealingOwner(),
		})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s has no data key any more", ErrSecretValueMoved, s.Scope)
		case err != nil:
			return fmt.Errorf("alloc: read %s's data key: %w", s.Scope, err)
		case dk.ID != v.DataKeyID:
			return fmt.Errorf("%w: %s's data key is %s, and the value was sealed under %s", ErrSecretValueMoved,
				s.Scope, dk.ID, v.DataKeyID)
		}

		rows, err := q.SetWorkspaceSecretValue(ctx, ledgerdb.SetWorkspaceSecretValueParams{
			ID: s.ID, PriorVersion: v.PriorVersion, Version: v.Version, DataKeyID: v.DataKeyID, Sealed: v.Sealed,
			ValueAt: ts(a.now()), UpdatedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: record %s's value: %w", s.Name, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: %s changed while its value was being written", ErrSecretValueMoved, s.Name)
		}

		return a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventValueSet, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by,
			Detail: fmt.Sprintf("version %d", v.Version)})
	})
}

// maxUnionDeclarations bounds how many names one workspace's union may hold, whatever
// their sizes, counted after precedence; maxUnionCandidates the rows weighed for them,
// at most an owner's, a repository's and an organisation's for each name.
const (
	maxUnionDeclarations = workspacesecret.MaxEntries
	maxUnionCandidates   = 3 * maxUnionDeclarations
)

// sealingDomainWorkspaceSecrets is internal/sealing's workspace-secrets domain, as
// the ledger spells it: alloc imports nothing that seals.
const sealingDomainWorkspaceSecrets = "workspace-secrets"

// RemoveSecret removes a declaration and erases its sealed value from the ledger:
// an explicit act, recorded with who made it.
func (a *Allocator) RemoveSecret(ctx context.Context, id, by string) error {
	_, err := a.RemovedSecret(ctx, id, by)

	return err
}

// RemovedSecret is RemoveSecret answering the declaration as its transaction left
// it.
func (a *Allocator) RemovedSecret(ctx context.Context, id, by string) (WorkspaceSecret, error) {
	if strings.TrimSpace(by) == "" {
		return WorkspaceSecret{}, fmt.Errorf("%w: a removal names who made it", ErrSecretRefused)
	}

	var removed WorkspaceSecret

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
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

		// A SOURCE'S DECLARATIONS CHANGED: a sync that read it with this one is not
		// recorded.
		// A REFERENCE WHOSE SOURCE IS GONE IS STILL REMOVED: removal is an explicit act
		// nothing may refuse, and a source no longer standing has no sync to move.
		if s.Source == SecretFromReference {
			src, err := readStandingSourceTx(ctx, q, s.SourceID)

			switch {
			case errors.Is(err, ErrSourceNotFound):
			case err != nil:
				return err
			default:
				if err := bumpSourceTx(ctx, q, src); err != nil {
					return err
				}
			}
		}

		if err := a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventRemove, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by}); err != nil {
			return err
		}

		removed, err = readSecretRow(ctx, q, s.ID)

		return err
	})
	if err != nil {
		return WorkspaceSecret{}, err
	}

	return removed, nil
}

// SetSecretRepositories replaces an owner's or an organisation's reach: its policy
// and the repositories it names.
func (a *Allocator) SetSecretRepositories(ctx context.Context, id string, policy RepositoryPolicy,
	repos []SecretRepository, by string,
) error {
	_, _, err := a.setSecretRepositories(ctx, id, policy, repos, nil, by)

	return err
}

// ReplaceSecretRepositories replaces an owner's reach only while it is still prior,
// what the caller proved the change against: a reach narrowed meanwhile, by another
// request or an operator, is ErrSecretReachMoved, never restored. It answers the
// declaration and its reach as its transaction left them.
func (a *Allocator) ReplaceSecretRepositories(ctx context.Context, id string, prior, repos []SecretRepository,
	by string,
) (WorkspaceSecret, []SecretRepository, error) {
	return a.setSecretRepositories(ctx, id, PolicySelected, repos, &prior, by)
}

// setSecretRepositories is a reach's replacement, checked against prior, each
// repository by its id and the name it was proved under, when prior is given,
// answering the declaration and its reach as it left them.
func (a *Allocator) setSecretRepositories(ctx context.Context, id string, policy RepositoryPolicy,
	repos []SecretRepository, prior *[]SecretRepository, by string,
) (WorkspaceSecret, []SecretRepository, error) {
	if strings.TrimSpace(by) == "" {
		return WorkspaceSecret{}, nil, fmt.Errorf("%w: an access change names who made it", ErrSecretRefused)
	}

	packed, err := packSecretRepositories(repos)
	if err != nil {
		return WorkspaceSecret{}, nil, fmt.Errorf("%w: %w", ErrSecretRefused, err)
	}

	var (
		after   WorkspaceSecret
		reached []SecretRepository
	)

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readSecretTx(ctx, q, id)
		if err != nil {
			return err
		}

		// A REPOSITORY'S SECRET REACHES ITS REPOSITORY BY ITS SCOPE, whatever a list
		// says, so a change to its list would be recorded and change nothing.
		if s.Scope.Kind == workspacesecret.ScopeRepository {
			return fmt.Errorf("%w: a repository's secret reaches that repository, and its reach is not changed",
				ErrSecretRefused)
		}

		if err := checkReach(s.Scope.Kind, policy, repos); err != nil {
			return err
		}

		if prior != nil {
			if err := reachIs(ctx, state.ReadQueries(tx), s.ID, *prior); err != nil {
				return err
			}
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

		if err := a.recordSecretEventTx(ctx, q, secretEvent{Kind: SecretEventAccess, Scope: s.Scope, SecretID: s.ID,
			Target: s.Target, Name: s.Name, Actor: by,
			Detail: fmt.Sprintf("%s repositories (%d named)", policy, len(repos))}); err != nil {
			return err
		}

		if after, err = readSecretRow(ctx, q, s.ID); err != nil {
			return err
		}

		reached, err = secretRepositoriesTx(ctx, q, s.ID)

		return err
	})
	if err != nil {
		return WorkspaceSecret{}, nil, err
	}

	return after, reached, nil
}

// maxDeliveredDetail bounds the names a delivery's audit event lists.
const maxDeliveredDetail = 4096

// RecordSecretsDelivered records a set a workspace's guest was handed, once its node
// answered for it: the set's identity and the names it held, never a value, the names
// cut at a bound and counted past it. An empty set is the guest's secrets removed.
func (a *Allocator) RecordSecretsDelivered(ctx context.Context, workspaceID, computeID string, epoch, sequence int64,
	names []string,
) error {
	detail := fmt.Sprintf("set %d.%d, %d secrets", epoch, sequence, len(names))

	if len(names) > 0 {
		listed := ""

		for i, name := range names {
			if len(listed)+len(name)+2 > maxDeliveredDetail {
				listed += fmt.Sprintf(" and %d more", len(names)-i)

				break
			}

			if listed != "" {
				listed += ", "
			}

			listed += name
		}

		detail += ": " + listed
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return a.recordSecretEventTx(ctx, state.WriteQueries(tx), secretEvent{Kind: SecretEventDeliver,
			Workspace: workspaceID, Compute: computeID, Actor: "controller", Detail: detail})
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
		s, err := readSecretRow(ctx, state.ReadQueries(tx), id)
		out = s

		return err
	})

	return out, err
}

// WorkspaceSecretAndReach is one declaration and the repositories it reaches, read
// in ONE STATEMENT, so they are one state of the ledger even where a read transaction
// is READ COMMITTED, as PostgreSQL's ordinary one is: a removal between two reads is
// never answered as a standing declaration that reaches nothing.
func (a *Allocator) WorkspaceSecretAndReach(ctx context.Context, id string) (WorkspaceSecret, []SecretRepository,
	error,
) {
	var (
		out   WorkspaceSecret
		reach []SecretRepository
	)

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ReadWorkspaceSecretAndReach(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read workspace secret %s: %w", id, err)
		}

		if len(rows) == 0 {
			return fmt.Errorf("%w: %s", ErrSecretNotFound, id)
		}

		r := &rows[0]
		if out, err = secretFrom(ledgerdb.ReadWorkspaceSecretRow{ID: r.ID, ScopeKind: r.ScopeKind, ScopeID: r.ScopeID,
			ScopeName: r.ScopeName, TargetKind: r.TargetKind, Name: r.Name, Confirmed: r.Confirmed, Source: r.Source,
			SourceID: r.SourceID, Reference: r.Reference, RepositoryPolicy: r.RepositoryPolicy, Version: r.Version,
			DataKeyID: r.DataKeyID, ValueState: r.ValueState, StaleReason: r.StaleReason, ValueAt: r.ValueAt,
			DeclaredBy: r.DeclaredBy, DeclaredAt: r.DeclaredAt, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt,
			RemovedBy: r.RemovedBy, RemovedAt: r.RemovedAt}); err != nil {
			return err
		}

		// A ROW WITH REPOSITORY 0 IS THE JOIN FINDING NONE: ids are positive.
		for i := range rows {
			if rows[i].RepositoryID > 0 {
				reach = append(reach, SecretRepository{ID: rows[i].RepositoryID, Name: rows[i].Repository})
			}
		}

		return nil
	})
	if err != nil {
		return WorkspaceSecret{}, nil, err
	}

	return out, reach, nil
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
		var err error
		out, err = secretRepositoriesTx(ctx, state.ReadQueries(tx), id)

		return err
	})

	return out, err
}

// secretRepositoriesTx is a declaration's reach, read in the transaction q is of.
func secretRepositoriesTx(ctx context.Context, q state.ReadOps, id string) ([]SecretRepository, error) {
	rows, err := q.ListWorkspaceSecretRepositories(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("alloc: list %s's repositories: %w", id, err)
	}

	out := make([]SecretRepository, 0, len(rows))
	for i := range rows {
		out = append(out, SecretRepository{ID: rows[i].RepositoryID, Name: rows[i].Repository})
	}

	return out, nil
}

// reachIs refuses a reach that is not prior's repositories, as a set of ids and the
// names they were proved under: a name another change proved since is a reach that
// moved, never one to write back.
func reachIs(ctx context.Context, q state.ReadOps, id string, prior []SecretRepository) error {
	rows, err := q.ListWorkspaceSecretRepositories(ctx, id)
	if err != nil {
		return fmt.Errorf("alloc: list %s's repositories: %w", id, err)
	}

	have := make([]SecretRepository, 0, len(rows))
	for i := range rows {
		have = append(have, SecretRepository{ID: rows[i].RepositoryID, Name: rows[i].Repository})
	}

	want := slices.Clone(prior)
	byID := func(a, b SecretRepository) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}

		return strings.Compare(a.Name, b.Name)
	}

	slices.SortFunc(have, byID)
	slices.SortFunc(want, byID)

	if !slices.Equal(slices.Compact(have), slices.Compact(want)) {
		return fmt.Errorf("%w: %s", ErrSecretReachMoved, id)
	}

	return nil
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
	// DataKeyID, KeyID and Wrapped are the scope's data key: its id, the
	// key-encryption key it is wrapped under, and its wrapping.
	DataKeyID string
	KeyID     string
	Wrapped   string
	Sealed    string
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

// ControllerEpoch is the controller generation this process claimed, 0 before it
// claimed one: what a workspace's set of secrets is numbered under, so a set this
// controller sends comes after every set an earlier one sent (#1008).
func (a *Allocator) ControllerEpoch() int64 { return a.db.ClaimedEpoch() }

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

		// A COUNT AS WELL AS A SIZE: empty values add nothing to MaxUnion and each still
		// costs a row, a name and a key. The statement reads at most three candidates a
		// name (an owner's, the repository's, the organisation's) past the bound, and the
		// bound is on the names the workspace would receive, counted after precedence.
		rows, err := q.ResolveWorkspaceSecrets(ctx, ledgerdb.ResolveWorkspaceSecretsParams{
			WorkspaceID: row.ID, MaxRows: maxUnionCandidates + 1,
		})
		if err != nil {
			return fmt.Errorf("alloc: resolve workspace %s's secrets: %w", row.ID, err)
		}

		if len(rows) > maxUnionCandidates {
			return fmt.Errorf("%w: the workspace would weigh more than %d declarations", ErrSecretRefused,
				maxUnionCandidates)
		}

		chosen, err := narrowest(rows)
		if err != nil {
			return err
		}

		if n := len(chosen.Secrets) + len(chosen.Refused); n > maxUnionDeclarations {
			return fmt.Errorf("%w: the workspace would receive %d declarations, past %d", ErrSecretRefused, n,
				maxUnionDeclarations)
		}

		if len(chosen.Secrets) == 0 {
			// NOTHING CHOSEN IS ASKED AGAIN OF THE WORKSPACE: under READ COMMITTED the
			// statement above can see a termination the read before it did not, and an
			// ended workspace is refused, never answered as one receiving nothing.
			again, err := q.ReadWorkspace(ctx, row.ID)
			if err != nil {
				return fmt.Errorf("alloc: read workspace %s again: %w", row.ID, err)
			}

			if st := workspace.State(again.State); !st.Valid() || st.Terminal() {
				return fmt.Errorf("%w: workspace %s is %s, and receives no secret", ErrWorkspaceRefused, row.ID,
					again.State)
			}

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
				ValueAt: r.ValueAt, Wrapped: r.Wrapped, DataKeyID: r.DataKeyID, KeyID: r.KeyID},
			length: sealedPlaintext(r.SealedLength, r.SealedPadding),
		}

		switch err := workspacesecret.CheckTarget(target, r.Name, r.Confirmed == 1); {
		case err != nil:
			c.broken = err.Error()
		case r.ValueState != string(SecretCurrent) && r.ValueState != string(SecretStale):
			c.broken = "its value is in a state billet does not write"
		case r.Version <= 0:
			c.broken = "its value is at a version billet never writes"
		case r.KeyID == "" || r.Wrapped == "" || r.SealedLength == 0:
			c.broken = "its value or the data key it is sealed under is missing"
		case !isSecretID(r.ID) || !sealedShape(r.SealedLength, r.SealedPadding, target):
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

	// A FILE THAT WOULD BE ANOTHER'S DIRECTORY cannot be delivered with it: both are
	// refused for their names, whichever scope won each.
	files := map[string]bool{}

	for _, key := range order {
		if c := won[key]; c.broken == "" && c.secret.Target == workspacesecret.TargetFile {
			files[c.secret.Name] = true
		}
	}

	for _, key := range order {
		c := won[key]
		if c.secret.Target != workspacesecret.TargetFile || c.broken != "" {
			continue
		}

		for dir := path.Dir(c.secret.Name); dir != "." && dir != "/" && dir != "~"; dir = path.Dir(dir) {
			if files[dir] {
				c.broken = "it would stand inside " + dir + ", which is a file another declaration delivers"
				won[key] = c

				if parent := won[string(workspacesecret.TargetFile)+"\x00"+dir]; parent.broken == "" {
					parent.broken = "it would be the directory of " + c.secret.Name + ", which another declaration " +
						"delivers"
					won[string(workspacesecret.TargetFile)+"\x00"+dir] = parent
				}

				break
			}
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
