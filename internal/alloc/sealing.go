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
)

// Sealing (#1024): the registry of the key-encryption keys held outside the ledger,
// each owner's data key within its domain, wrapped under one of them, and the audit
// record. Every write here records its audit event in its own transaction.
//
// NO KEY IS READ HERE. The ledger's writers reach no file that holds a key: they are
// handed a Sealer, which wraps and re-wraps with keys already in memory or read by the
// process that holds them, and a key the ledger names is never answered by minting
// another.

var (
	// ErrNoSealingKey means the ledger has no current key-encryption key, so nothing
	// can be sealed until one is made.
	ErrNoSealingKey = errors.New("alloc: this ledger has no current sealing key; make one first")
	// ErrSealingKeyRefused means a key registration, rotation or retirement the
	// registry does not allow.
	ErrSealingKeyRefused = errors.New("alloc: the sealing key registry refuses that")
	// ErrNoDataKey means an owner has no data key: nothing was sealed for it, or its
	// key was shredded.
	ErrNoDataKey = errors.New("alloc: no data key is recorded for that owner")
)

// Sealer wraps data keys under keys this package never holds: a key ring
// (sealing.Ring's LedgerSealer) satisfies it. Every call is computation over keys
// already in memory, or a read of a key file another process wrote; none reaches a
// network. It refuses a domain billet does not seal for, or an owner it cannot bind.
type Sealer interface {
	// WrapNewDataKey draws a data key for the owner and wraps it under keyID.
	WrapNewDataKey(domain, owner, dataKeyID, keyID string) (string, error)
	// RewrapDataKey opens the owner's data key, wrapped under fromKeyID, and wraps it
	// under toKeyID.
	RewrapDataKey(domain, owner, dataKeyID, fromKeyID, wrapped, toKeyID string) (string, error)
}

// SealingKeyState is where a key-encryption key is in its life.
type SealingKeyState string

const (
	// SealingKeyCurrent is the one key new data keys are wrapped under.
	SealingKeyCurrent SealingKeyState = "current"
	// SealingKeyPrevious is a key a rotation replaced; it still opens what it wraps.
	SealingKeyPrevious SealingKeyState = "previous"
	// SealingKeyRetired is a key no data key is wrapped under any more.
	SealingKeyRetired SealingKeyState = "retired"
)

// SealingProvider is where a key-encryption key is held.
type SealingProvider string

const (
	// SealingLocal is a key held in a file under the identity directory.
	SealingLocal SealingProvider = "local"
)

// SealingKey is one key the ledger has named: its id, where it is held and what
// commits to it, and where it is in its life, never the key.
type SealingKey struct {
	ID          string
	Provider    SealingProvider
	Ref         string
	Fingerprint string
	State       SealingKeyState
	CreatedBy   string
	CreatedAt   string
	RetiredAt   string
}

// DataKey is an owner's data key within its domain, still wrapped.
type DataKey struct {
	ID      string
	Domain  string
	Owner   string
	KeyID   string
	Wrapped string
}

// SealingEventKind is what an audit event records.
type SealingEventKind string

const (
	// SealingEventKeyMint is a first key made.
	SealingEventKeyMint SealingEventKind = "key_mint"
	// SealingEventKeyRotate is a rotation.
	SealingEventKeyRotate SealingEventKind = "key_rotate"
	// SealingEventKeyRetire is a retirement.
	SealingEventKeyRetire SealingEventKind = "key_retire"
	// SealingEventShred is an owner's data key destroyed.
	SealingEventShred SealingEventKind = "shred"
)

// SealingEvent is one audit event.
type SealingEvent struct {
	ID     string
	At     string
	Kind   SealingEventKind
	KeyID  string
	Domain string
	Owner  string
	Actor  string
	Detail string
}

// SealingKeys is every key the ledger has named, oldest first.
func (a *Allocator) SealingKeys(ctx context.Context) ([]SealingKey, error) {
	var out []SealingKey

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		for i := range rows {
			r := &rows[i]

			out = append(out, SealingKey{ID: r.ID, Provider: SealingProvider(r.Provider), Ref: r.Ref,
				Fingerprint: r.Fingerprint, State: SealingKeyState(r.State), CreatedBy: r.CreatedBy,
				CreatedAt: r.CreatedAt, RetiredAt: r.RetiredAt})
		}

		return nil
	})

	return out, err
}

// CurrentSealingKey is the id of the key new data keys are wrapped under, or
// ErrNoSealingKey.
func (a *Allocator) CurrentSealingKey(ctx context.Context) (string, error) {
	var id string

	err := a.db.View(ctx, func(tx querier) error {
		row, err := state.ReadQueries(tx).CurrentSealingKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSealingKey
		}

		if err != nil {
			return fmt.Errorf("alloc: read the current sealing key: %w", err)
		}

		id = row.ID

		return nil
	})

	return id, err
}

// RegisterSealingKey records the deployment's first key, a local one whose file the
// caller has already written durably, as the current one. It refuses when the
// registry names any key: one current means the caller lost a race to make the first
// key, and its file is left, never removed, for an operator to see; any other key
// with none current is a registry billet never writes, and a first key is never made
// past it. fingerprint commits to the key (sealing.Fingerprint), so a key file is
// held to it before anything reports the key held or seals under it.
func (a *Allocator) RegisterSealingKey(ctx context.Context, id, fingerprint, by string) error {
	if err := checkKeyIdentity(id, fingerprint); err != nil {
		return err
	}

	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a key's registration names who made it", ErrSealingKeyRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		keys, err := q.ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		if i := slices.IndexFunc(keys, func(k ledgerdb.SealingKey) bool {
			return k.State == string(SealingKeyCurrent)
		}); i >= 0 {
			return fmt.Errorf("%w: key %s is already current, so %s is not registered", ErrSealingKeyRefused,
				keys[i].ID, id)
		}

		if len(keys) > 0 {
			return fmt.Errorf("%w: the ledger names %d sealing keys and none is current, which billet never "+
				"writes; no first key is made past them", ErrSealingKeyRefused, len(keys))
		}

		if err := q.InsertSealingKey(ctx, ledgerdb.InsertSealingKeyParams{
			ID: id, Provider: string(SealingLocal), Ref: id, Fingerprint: fingerprint,
			State: string(SealingKeyCurrent), CreatedBy: by, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record sealing key %s: %w", id, err)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventKeyMint, KeyID: id, Actor: by,
			Detail: "key " + id + " is current"})
	})
}

// RotateSealingKey makes toID, a local key whose file the caller has already written
// durably, the current key in place of fromID, and re-wraps every data key under it in
// the same transaction; fromID becomes previous. Nothing sealed is touched. It
// answers how many data keys were re-wrapped. fingerprint commits to the new key, as
// RegisterSealingKey's does.
//
// fromID IS THE KEY THE CALLER PROVED IT HOLDS, and a rotation finding another key
// current is refused: with no data key to unwrap, nothing else would notice that it
// replaced a key the caller never saw.
func (a *Allocator) RotateSealingKey(ctx context.Context, fromID, toID, fingerprint, by string,
	sealer Sealer,
) (int, error) {
	if err := checkKeyIdentity(toID, fingerprint); err != nil {
		return 0, err
	}

	if strings.TrimSpace(by) == "" || sealer == nil {
		return 0, fmt.Errorf("%w: a rotation names who asked, and has a sealer", ErrSealingKeyRefused)
	}

	var count int

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		current, err := q.CurrentSealingKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSealingKey
		}

		if err != nil {
			return fmt.Errorf("alloc: read the current sealing key: %w", err)
		}

		if current.ID != fromID {
			return fmt.Errorf("%w: key %s is current now, not %s, which this rotation proved held",
				ErrSealingKeyRefused, current.ID, fromID)
		}

		keys, err := q.ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		if slices.ContainsFunc(keys, func(k ledgerdb.SealingKey) bool { return k.ID == toID }) {
			return fmt.Errorf("%w: key %s is already registered; a rotation makes a new one", ErrSealingKeyRefused,
				toID)
		}

		dataKeys, err := q.ListSealingDataKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the data keys: %w", err)
		}

		for i := range dataKeys {
			dk := &dataKeys[i]

			rewrapped, err := sealer.RewrapDataKey(dk.Domain, dk.Owner, dk.ID, dk.KeyID, dk.Wrapped, toID)
			if err != nil {
				return fmt.Errorf("alloc: re-wrap data key %s from key %s: %w", dk.ID, dk.KeyID, err)
			}

			rows, err := q.RewrapSealingDataKey(ctx, ledgerdb.RewrapSealingDataKeyParams{
				ID: dk.ID, FromKeyID: dk.KeyID, ToKeyID: toID, Wrapped: rewrapped, RewrappedAt: now,
			})
			if err != nil {
				return fmt.Errorf("alloc: record data key %s re-wrapped: %w", dk.ID, err)
			}

			if rows != 1 {
				return fmt.Errorf("%w: data key %s moved while it was being re-wrapped", ErrSealingKeyRefused, dk.ID)
			}

			count++
		}

		if rows, err := q.SetSealingKeyState(ctx, ledgerdb.SetSealingKeyStateParams{
			ID: current.ID, FromState: string(SealingKeyCurrent), State: string(SealingKeyPrevious),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: make key %s previous (%d rows): %w", current.ID, rows, err)
		}

		if err := q.InsertSealingKey(ctx, ledgerdb.InsertSealingKeyParams{
			ID: toID, Provider: string(SealingLocal), Ref: toID, Fingerprint: fingerprint,
			State: string(SealingKeyCurrent), CreatedBy: by, CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("alloc: record sealing key %s: %w", toID, err)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventKeyRotate, KeyID: toID, Actor: by,
			Detail: fmt.Sprintf("key %s replaces %s; %d data keys re-wrapped", toID, current.ID, count)})
	})

	return count, err
}

// RetireSealingKey retires a previous key, permitted only by the ledger's proof that
// no data key is wrapped under it. The caller moves its file aside afterwards, never
// deleting it.
func (a *Allocator) RetireSealingKey(ctx context.Context, id, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a retirement names who asked", ErrSealingKeyRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		keys, err := q.ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		i := slices.IndexFunc(keys, func(k ledgerdb.SealingKey) bool { return k.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: no key %s is registered", ErrSealingKeyRefused, id)
		}

		switch SealingKeyState(keys[i].State) {
		case SealingKeyRetired, SealingKeyPrevious:
		case SealingKeyCurrent:
			return fmt.Errorf("%w: key %s is current; rotate first", ErrSealingKeyRefused, id)
		default:
			return fmt.Errorf("%w: key %s is in a state billet does not write", ErrSealingKeyRefused, id)
		}

		// THE PROOF COMES FIRST, for a key already retired too: the caller moves the
		// file only on it, and a ledger writer can have put a data key back under it.
		wraps, err := q.CountDataKeysUnder(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: count the data keys under %s: %w", id, err)
		}

		if wraps != 0 {
			return fmt.Errorf("%w: key %s still wraps %d data keys", ErrSealingKeyRefused, id, wraps)
		}

		if keys[i].State == string(SealingKeyRetired) {
			return nil
		}

		if rows, err := q.SetSealingKeyState(ctx, ledgerdb.SetSealingKeyStateParams{
			ID: id, FromState: keys[i].State, State: string(SealingKeyRetired), RetiredAt: ts(a.now()),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: retire key %s (%d rows): %w", id, rows, err)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventKeyRetire, KeyID: id, Actor: by,
			Detail: "key " + id + " is retired"})
	})
}

// DataKeyFor is the owner's data key within its domain, made and wrapped under the
// current key when the owner has none, in one transaction.
func (a *Allocator) DataKeyFor(ctx context.Context, domain, owner string, sealer Sealer) (DataKey, error) {
	var out DataKey

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		dk, err := a.dataKeyTx(ctx, state.WriteQueries(tx), domain, owner, sealer)
		out = dk

		return err
	})

	return out, err
}

// dataKeyTx is DataKeyFor inside a write, for a writer sealing in the same
// transaction.
func (a *Allocator) dataKeyTx(ctx context.Context, q state.WriteOps, domain, owner string, sealer Sealer) (
	DataKey, error,
) {
	dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: domain, Owner: owner})
	if err == nil {
		return DataKey{ID: dk.ID, Domain: domain, Owner: owner, KeyID: dk.KeyID, Wrapped: dk.Wrapped}, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return DataKey{}, fmt.Errorf("alloc: read %s %s's data key: %w", domain, owner, err)
	}

	if sealer == nil {
		return DataKey{}, fmt.Errorf("%w: %s %s has no data key, and no sealer was given to make one", ErrNoDataKey,
			domain, owner)
	}

	current, err := q.CurrentSealingKey(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return DataKey{}, ErrNoSealingKey
	}

	if err != nil {
		return DataKey{}, fmt.Errorf("alloc: read the current sealing key: %w", err)
	}

	id, err := newLeaseID()
	if err != nil {
		return DataKey{}, err
	}

	wrapped, err := sealer.WrapNewDataKey(domain, owner, id, current.ID)
	if err != nil {
		return DataKey{}, fmt.Errorf("alloc: make %s %s's data key: %w", domain, owner, err)
	}

	if err := q.InsertSealingDataKey(ctx, ledgerdb.InsertSealingDataKeyParams{
		ID: id, Domain: domain, Owner: owner, KeyID: current.ID, Wrapped: wrapped, CreatedAt: ts(a.now()),
	}); err != nil {
		return DataKey{}, fmt.Errorf("alloc: record %s %s's data key: %w", domain, owner, err)
	}

	return DataKey{ID: id, Domain: domain, Owner: owner, KeyID: current.ID, Wrapped: wrapped}, nil
}

// ExistingDataKey is the owner's data key within its domain, or ErrNoDataKey: what
// opening reads, which never makes one.
func (a *Allocator) ExistingDataKey(ctx context.Context, domain, owner string) (DataKey, error) {
	var out DataKey

	err := a.db.View(ctx, func(tx querier) error {
		dk, err := state.ReadQueries(tx).ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{
			Domain: domain, Owner: owner,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s %s", ErrNoDataKey, domain, owner)
		}

		if err != nil {
			return fmt.Errorf("alloc: read %s %s's data key: %w", domain, owner, err)
		}

		out = DataKey{ID: dk.ID, Domain: domain, Owner: owner, KeyID: dk.KeyID, Wrapped: dk.Wrapped}

		return nil
	})

	return out, err
}

// ShredDataKey destroys the owner's data key within its domain (crypto-shredding):
// nothing sealed under it opens from this ledger again. An owner with none is
// ErrNoDataKey. A copy of the ledger taken before still holds it, which the sealing
// ADR names.
func (a *Allocator) ShredDataKey(ctx context.Context, domain, owner, by string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("%w: a shred names who asked", ErrSealingKeyRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		rows, err := q.ShredSealingDataKey(ctx, ledgerdb.ShredSealingDataKeyParams{Domain: domain, Owner: owner})
		if err != nil {
			return fmt.Errorf("alloc: shred %s %s's data key: %w", domain, owner, err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: %s %s", ErrNoDataKey, domain, owner)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventShred, Domain: domain, Owner: owner,
			Actor: by, Detail: "the data key is destroyed"})
	})
}

// SealingEvents is the audit record, newest first, at most limit events.
func (a *Allocator) SealingEvents(ctx context.Context, limit int) ([]SealingEvent, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}

	var out []SealingEvent

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListSealingEvents(ctx, int64(limit))
		if err != nil {
			return fmt.Errorf("alloc: list the sealing events: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, SealingEvent{ID: r.ID, At: r.At, Kind: SealingEventKind(r.Kind), KeyID: r.KeyID,
				Domain: r.Domain, Owner: r.Owner, Actor: r.Actor, Detail: r.Detail})
		}

		return nil
	})

	return out, err
}

// recordSealingEventTx writes one audit event in the transaction of what it records.
func (a *Allocator) recordSealingEventTx(ctx context.Context, q state.WriteOps, e SealingEvent) error {
	id, err := newLeaseID()
	if err != nil {
		return err
	}

	if err := q.InsertSealingEvent(ctx, ledgerdb.InsertSealingEventParams{
		ID: id, At: ts(a.now()), Kind: string(e.Kind), KeyID: e.KeyID, Domain: e.Domain, Owner: e.Owner,
		Actor: e.Actor, Detail: e.Detail,
	}); err != nil {
		return fmt.Errorf("alloc: record the %s audit event: %w", e.Kind, err)
	}

	return nil
}

// checkKeyIdentity refuses a key's id that is not 32 lowercase hexadecimal digits and
// a fingerprint that is not 64.
func checkKeyIdentity(id, fingerprint string) error {
	if err := checkHexID(id); err != nil {
		return fmt.Errorf("%w: %w", ErrSealingKeyRefused, err)
	}

	if len(fingerprint) != 64 || strings.Trim(fingerprint, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: a key's fingerprint is 64 lowercase hexadecimal digits", ErrSealingKeyRefused)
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
