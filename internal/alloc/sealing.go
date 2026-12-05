package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// Sealing (#1024): the registry of the key-encryption keys held outside the ledger,
// each owner's data key within its domain, wrapped under one of them, and the audit
// record. Every write here records its audit event in its own transaction.
//
// NO KEY IS USED HERE. A data key is wrapped, and re-wrapped, before the transaction
// that records it begins, by a caller holding the key-encryption keys (internal/app),
// which may reach a key-management service; the transaction records the result only
// if nothing it was prepared from has moved since. So no write here holds the single
// writer slot across a key's use, a network's included, and the methods take wrapped
// values, never anything that wraps.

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
	// ErrSealingKeyMoved means the current key, or the data keys, changed between a
	// wrapping prepared outside the ledger and the transaction that would record it:
	// the caller prepares it again from what the ledger holds now.
	ErrSealingKeyMoved = errors.New("alloc: the sealing keys changed since this was prepared")
)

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
	// SealingAWSKMS is a key held in AWS KMS, named by its key ARN; billet never holds
	// its bytes, so the ledger records no fingerprint of it.
	SealingAWSKMS SealingProvider = "aws-kms"
)

// newSealingKey is a key a registration or a rotation names: where it is held and
// what commits to it.
type newSealingKey struct {
	id          string
	provider    SealingProvider
	ref         string
	fingerprint string
}

// check refuses a key whose id, reference or fingerprint is not what its provider
// records.
func (k newSealingKey) check() error {
	switch k.provider {
	case SealingLocal:
		if k.ref != k.id {
			return fmt.Errorf("%w: a local key's reference is its own id", ErrSealingKeyRefused)
		}

		return checkKeyIdentity(k.id, k.fingerprint)
	case SealingAWSKMS:
		if err := checkHexID(k.id); err != nil {
			return fmt.Errorf("%w: %w", ErrSealingKeyRefused, err)
		}

		if k.fingerprint != "" {
			return fmt.Errorf("%w: a key held in KMS has no fingerprint billet could compute", ErrSealingKeyRefused)
		}

		return checkKMSKeyARN(k.ref)
	default:
		return fmt.Errorf("%w: %q is no provider billet holds keys in", ErrSealingKeyRefused, k.provider)
	}
}

// refuseRetiredRef refuses a key in KMS whose ARN a retired key names: retiring it told
// an operator the key in AWS may be disabled or deleted, so it is never named again.
func refuseRetiredRef(keys []ledgerdb.SealingKey, k newSealingKey) error {
	if k.provider != SealingAWSKMS {
		return nil
	}

	if i := slices.IndexFunc(keys, func(r ledgerdb.SealingKey) bool {
		return r.Ref == k.ref && r.State == string(SealingKeyRetired)
	}); i >= 0 {
		return fmt.Errorf("%w: KMS key %s was retired as key %s, which told its operator it may be destroyed; "+
			"it is never named again", ErrSealingKeyRefused, k.ref, keys[i].ID)
	}

	return nil
}

// checkKMSKeyARN refuses a reference that is not one KMS key's literal ARN: never an
// alias or a bare id, because the ARN is what a role's grant names, and never one whose
// region could carry a request elsewhere (config.ValidKMSKeyARN).
func checkKMSKeyARN(ref string) error {
	if !config.ValidKMSKeyARN(ref) {
		return fmt.Errorf("%w: %q is not a KMS key ARN (arn:<partition>:kms:<region>:<account>:key/<id>)",
			ErrSealingKeyRefused, ref)
	}

	return nil
}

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
	// Wraps is how many data keys the ledger holds wrapped under the key, read by
	// SealingKeysInUse with the registry: what decides whether values wait on it,
	// whatever its state says, since a ledger writer can put a data key back under a
	// retired key. Only when UseKnown; SealingKeys does not read it.
	Wraps int
	// UseKnown is a key whose Wraps was read. Its zero value is the safe one: a key
	// whose use was not read is taken to be waited on.
	UseKnown bool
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

		out = sealingKeysOf(rows, nil)

		return nil
	})

	return out, err
}

// sealingKeysOf is rows as SealingKeys, each with its use when wraps is not nil.
func sealingKeysOf(rows []ledgerdb.SealingKey, wraps map[string]int) []SealingKey {
	out := make([]SealingKey, 0, len(rows))

	for i := range rows {
		r := &rows[i]

		out = append(out, SealingKey{ID: r.ID, Provider: SealingProvider(r.Provider), Ref: r.Ref,
			Fingerprint: r.Fingerprint, State: SealingKeyState(r.State), CreatedBy: r.CreatedBy,
			CreatedAt: r.CreatedAt, RetiredAt: r.RetiredAt, Wraps: wraps[r.ID], UseKnown: wraps != nil})
	}

	return out
}

// SealingKeysInUse is the registry with each key's Wraps, and the ids that data keys
// name and the registry does not: what a report or a backup judges which keys values
// wait on from.
//
// THE COUNTS ARE READ BEFORE THE REGISTRY, so even at READ COMMITTED (an operator's
// PostgreSQL handle) the two reads err only the safe way: a registry only gains keys,
// so an id a counted data key names is in the registry read after it, and a key
// rotated away from or retired between them still shows the use it had.
func (a *Allocator) SealingKeysInUse(ctx context.Context) ([]SealingKey, []string, error) {
	var (
		out      []SealingKey
		dangling []string
	)

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		q := state.ReadQueries(tx)

		counts, err := q.CountDataKeysByKey(ctx)
		if err != nil {
			return fmt.Errorf("alloc: count the data keys: %w", err)
		}

		rows, err := q.ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		var wraps map[string]int

		wraps, dangling = state.UseOf(rows, counts)
		out = sealingKeysOf(rows, wraps)

		return nil
	})

	return out, dangling, err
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
	return a.registerSealingKey(ctx, newSealingKey{id: id, provider: SealingLocal, ref: id, fingerprint: fingerprint},
		by)
}

// RegisterKMSSealingKey records the deployment's first key, one held in AWS KMS under
// keyARN, which the caller has already proved it can use, as the current one, refused
// as RegisterSealingKey's is.
func (a *Allocator) RegisterKMSSealingKey(ctx context.Context, id, keyARN, by string) error {
	return a.registerSealingKey(ctx, newSealingKey{id: id, provider: SealingAWSKMS, ref: keyARN}, by)
}

func (a *Allocator) registerSealingKey(ctx context.Context, k newSealingKey, by string) error {
	if err := k.check(); err != nil {
		return err
	}

	id := k.id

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
			ID: id, Provider: string(k.provider), Ref: k.ref, Fingerprint: k.fingerprint,
			State: string(SealingKeyCurrent), CreatedBy: by, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record sealing key %s: %w", id, err)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventKeyMint, KeyID: id, Actor: by,
			Detail: "key " + id + " is current"})
	})
}

// SealingDataKeys is every data key as the ledger holds it now, oldest first: what a
// rotation re-wraps, outside the ledger, before RotateSealingKey records it.
func (a *Allocator) SealingDataKeys(ctx context.Context) ([]DataKey, error) {
	var out []DataKey

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListSealingDataKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the data keys: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, DataKey{ID: r.ID, Domain: r.Domain, Owner: r.Owner, KeyID: r.KeyID, Wrapped: r.Wrapped})
		}

		return nil
	})

	return out, err
}

// RotateSealingKey makes toID, a local key whose file the caller has already written
// durably, the current key in place of fromID, and records every data key re-wrapped
// under it; fromID becomes previous. Nothing sealed is touched. It answers how many
// data keys were re-wrapped. fingerprint commits to the new key, as
// RegisterSealingKey's does.
//
// THE RE-WRAPPING WAS DONE BEFORE THIS BEGAN, from read (SealingDataKeys), into
// rewrapped by data key id; the transaction records it only if the ledger still holds
// exactly read, every data key under the key and with the bytes it was re-wrapped
// from, and refuses with ErrSealingKeyMoved otherwise, so a data key made, shredded or
// re-wrapped in between is never left under the old key or given another's bytes.
//
// fromID IS THE KEY THE CALLER PROVED IT HOLDS, and a rotation finding another key
// current is refused: with no data key to unwrap, nothing else would notice that it
// replaced a key the caller never saw.
func (a *Allocator) RotateSealingKey(ctx context.Context, fromID, toID, fingerprint, by string, read []DataKey,
	rewrapped map[string]string,
) (int, error) {
	return a.rotateSealingKey(ctx, fromID, newSealingKey{id: toID, provider: SealingLocal, ref: toID,
		fingerprint: fingerprint}, by, read, rewrapped)
}

// RotateToKMSSealingKey is RotateSealingKey to a key held in AWS KMS under keyARN,
// which the caller has already proved it can use.
func (a *Allocator) RotateToKMSSealingKey(ctx context.Context, fromID, toID, keyARN, by string, read []DataKey,
	rewrapped map[string]string,
) (int, error) {
	return a.rotateSealingKey(ctx, fromID, newSealingKey{id: toID, provider: SealingAWSKMS, ref: keyARN}, by, read,
		rewrapped)
}

func (a *Allocator) rotateSealingKey(ctx context.Context, fromID string, to newSealingKey, by string,
	read []DataKey, rewrapped map[string]string,
) (int, error) {
	if err := to.check(); err != nil {
		return 0, err
	}

	toID := to.id

	if strings.TrimSpace(by) == "" {
		return 0, fmt.Errorf("%w: a rotation names who asked", ErrSealingKeyRefused)
	}

	if len(rewrapped) != len(read) {
		return 0, fmt.Errorf("%w: %d data keys were read and %d re-wrapped", ErrSealingKeyRefused, len(read),
			len(rewrapped))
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
				ErrSealingKeyMoved, current.ID, fromID)
		}

		keys, err := q.ListSealingKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the sealing keys: %w", err)
		}

		if slices.ContainsFunc(keys, func(k ledgerdb.SealingKey) bool { return k.ID == toID }) {
			return fmt.Errorf("%w: key %s is already registered; a rotation makes a new one", ErrSealingKeyRefused,
				toID)
		}

		if err := refuseRetiredRef(keys, to); err != nil {
			return err
		}

		dataKeys, err := q.ListSealingDataKeys(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the data keys: %w", err)
		}

		if len(dataKeys) != len(read) {
			return fmt.Errorf("%w: the ledger holds %d data keys, and %d were re-wrapped", ErrSealingKeyMoved,
				len(dataKeys), len(read))
		}

		was := make(map[string]DataKey, len(read))
		for i := range read {
			was[read[i].ID] = read[i]
		}

		for i := range dataKeys {
			dk := &dataKeys[i]

			before, ok := was[dk.ID]
			if !ok || before.KeyID != dk.KeyID || before.Wrapped != dk.Wrapped || before.Domain != dk.Domain ||
				before.Owner != dk.Owner {
				return fmt.Errorf("%w: data key %s is not as it was re-wrapped from", ErrSealingKeyMoved, dk.ID)
			}

			to, ok := rewrapped[dk.ID]
			if !ok || to == "" {
				return fmt.Errorf("%w: data key %s was not re-wrapped", ErrSealingKeyRefused, dk.ID)
			}

			rows, err := q.RewrapSealingDataKey(ctx, ledgerdb.RewrapSealingDataKeyParams{
				ID: dk.ID, FromKeyID: dk.KeyID, ToKeyID: toID, Wrapped: to, RewrappedAt: now,
			})
			if err != nil {
				return fmt.Errorf("alloc: record data key %s re-wrapped: %w", dk.ID, err)
			}

			if rows != 1 {
				return fmt.Errorf("%w: data key %s moved while it was being re-wrapped", ErrSealingKeyMoved, dk.ID)
			}

			count++
		}

		if rows, err := q.SetSealingKeyState(ctx, ledgerdb.SetSealingKeyStateParams{
			ID: current.ID, FromState: string(SealingKeyCurrent), State: string(SealingKeyPrevious),
		}); err != nil || rows != 1 {
			return fmt.Errorf("alloc: make key %s previous (%d rows): %w", current.ID, rows, err)
		}

		if err := q.InsertSealingKey(ctx, ledgerdb.InsertSealingKeyParams{
			ID: toID, Provider: string(to.provider), Ref: to.ref, Fingerprint: to.fingerprint,
			State: string(SealingKeyCurrent), CreatedBy: by, CreatedAt: now,
		}); err != nil {
			return fmt.Errorf("alloc: record sealing key %s: %w", toID, err)
		}

		return a.recordSealingEventTx(ctx, q, SealingEvent{Kind: SealingEventKeyRotate, KeyID: toID, Actor: by,
			Detail: fmt.Sprintf("key %s replaces %s; %d data keys re-wrapped", toID, current.ID, count)})
	})
	if err != nil {
		return 0, err
	}

	return count, nil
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

		// A KEY HELD WHERE BILLET HOLDS NONE IS NEVER RETIRED: a retirement tells an
		// operator what may be destroyed, and billet cannot say that of a provider it
		// does not know.
		switch SealingProvider(keys[i].Provider) {
		case SealingLocal, SealingAWSKMS:
		default:
			return fmt.Errorf("%w: key %s is held by provider %q, which billet does not hold keys in",
				ErrSealingKeyRefused, id, keys[i].Provider)
		}

		// A KEY IN KMS IS RETIRED ONLY WHEN NO OTHER KEY NAMING ITS ARN IS IN USE: a
		// retirement is what tells an operator the key may be disabled or deleted in AWS,
		// and the same key under another id (a rotation out of KMS and back in) may be
		// current, or still wrap that id's data keys. A retired id is counted too: a
		// ledger writer can have put a data key back under it.
		if keys[i].Provider == string(SealingAWSKMS) {
			for j := range keys {
				k := &keys[j]
				if k.ID == id || k.Ref != keys[i].Ref {
					continue
				}

				wraps, err := q.CountDataKeysUnder(ctx, k.ID)
				if err != nil {
					return fmt.Errorf("alloc: count the data keys under %s: %w", k.ID, err)
				}

				if k.State == string(SealingKeyCurrent) || wraps != 0 {
					return fmt.Errorf("%w: key %s's KMS key is also key %s, which is %s and wraps %d data keys; "+
						"rotate away from it first", ErrSealingKeyRefused, id, k.ID, k.State, wraps)
				}
			}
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

// RecordDataKey records a data key wrapped outside the ledger (p, its id, domain,
// owner, the key it is wrapped under and the wrapping) as its owner's, and answers the
// owner's data key: p, or the one already recorded when another writer's won, whose
// wrapping the caller then uses and p's it drops. The key p is wrapped under must still
// be current, or ErrSealingKeyMoved: a data key is never recorded under a key a
// rotation has replaced, which that rotation did not re-wrap.
//
// A PREPARED DATA KEY IS RECORDED ONCE, and its caller drops it afterwards: recorded
// again after its owner's shred, it would put back the data key the shred destroyed.
// app.DataKeyFor, the one caller, draws a new data key every time it prepares.
func (a *Allocator) RecordDataKey(ctx context.Context, p DataKey) (DataKey, error) {
	if err := checkHexID(p.ID); err != nil {
		return DataKey{}, fmt.Errorf("%w: a data key's id: %w", ErrSealingKeyRefused, err)
	}

	if p.Domain == "" || p.Owner == "" || p.Wrapped == "" {
		return DataKey{}, fmt.Errorf("%w: a data key names its domain, owner and wrapping", ErrSealingKeyRefused)
	}

	// AN APPLICATION'S WEBHOOK'S DATA KEY IS RECORDED ONLY BY ITS OWN PATH
	// (RecordApplicationWebhookDataKey), which reads the application standing, so no other
	// caller gives a removed application one again (#1028).
	if p.Domain == applicationWebhooksDomain {
		return DataKey{}, fmt.Errorf("%w: an application's webhook data key is recorded with its webhook",
			ErrSealingKeyRefused)
	}

	var out DataKey

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		dk, err := q.ReadSealingDataKey(ctx, ledgerdb.ReadSealingDataKeyParams{Domain: p.Domain, Owner: p.Owner})
		if err == nil {
			out = DataKey{ID: dk.ID, Domain: p.Domain, Owner: p.Owner, KeyID: dk.KeyID, Wrapped: dk.Wrapped}

			return nil
		}

		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read %s %s's data key: %w", p.Domain, p.Owner, err)
		}

		current, err := q.CurrentSealingKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSealingKey
		}

		if err != nil {
			return fmt.Errorf("alloc: read the current sealing key: %w", err)
		}

		if current.ID != p.KeyID {
			return fmt.Errorf("%w: key %s is current now, not %s, which %s %s's data key was wrapped under",
				ErrSealingKeyMoved, current.ID, p.KeyID, p.Domain, p.Owner)
		}

		// A WORKSPACE'S GENERATIONS' KEY ONLY FOR ONE NOT BEING DESTROYED (#514), judged in this
		// transaction: FinishDestroy shreds what it has, and a key recorded after would outlive it.
		if p.Domain == workspaceGenerationsDomain {
			ws, err := readWorkspaceTx(ctx, q, p.Owner)
			if err != nil {
				return err
			}

			if ws.State == workspace.StateDestroying || ws.State.Terminal() {
				return fmt.Errorf("%w: workspace %s is %s, and no generation key is made for it", ErrSealingKeyRefused,
					ws.ID, ws.State)
			}
		}

		if err := q.InsertSealingDataKey(ctx, ledgerdb.InsertSealingDataKeyParams{
			ID: p.ID, Domain: p.Domain, Owner: p.Owner, KeyID: p.KeyID, Wrapped: p.Wrapped, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record %s %s's data key: %w", p.Domain, p.Owner, err)
		}

		out = p

		return nil
	})

	return out, err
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
	switch {
	case strings.TrimSpace(by) == "":
		return fmt.Errorf("%w: a shred names who asked", ErrSealingKeyRefused)
	case domain == applicationWebhooksDomain:
		// A WEBHOOK'S DATA KEY IS SHREDDED WITH ITS WEBHOOK, never apart from it, so no
		// webhook names a data key that is gone.
		return fmt.Errorf("%w: an application's webhook data key is shredded with its webhook", ErrSealingKeyRefused)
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
